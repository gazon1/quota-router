# Controller HTTP API

Issue: [gazon1/quota-router#18](https://github.com/gazon1/quota-router/issues/18)
Code: [internal/server](../internal/server/server.go)

The controller exposes its local API on the configured server address
(`QUOTA_ROUTER_SERVER__ADDR`, default `:8080`). It is built on the Go standard
library `net/http` and `http.ServeMux` — no web framework.

## Endpoints

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/health` | none | Liveness. Returns `{"status":"ok"}`. |
| GET | `/v1/alias/decisions/{decision_id}?session_id=...` | bearer | Request-scoped alias decision (`DecisionDoc`) for the gateway plugin and the decision injector. 404 when the id does not belong to the session. |
| POST | `/v1/alias/decisions/{decision_id}/consume` | bearer | Consume one request-scoped decision for one dispatch. Body `{"session_id":"..."}`. 200 with the authoritative selection, 404 when the id does not belong to the session, 409 when it was consumed already, is stale or names no deployment identity. |
| GET | `/v1/alias/state` | bearer | Diagnostic latest published alias decision (`DecisionDoc`); not an enforcement source. 503 when none is published or it is stale. |
| GET | `/v1/status` | bearer | Latest quota and provider health per provider. |
| GET | `/v1/discovery` | bearer | State of the model discovery per provider: the last listing, the confirmed, candidate and missing models. |
| POST | `/v1/route` | bearer | Route decision (the issue-named spelling of the decision endpoint). |
| POST | `/v1/routing/select` | bearer | Route decision: versioned request → decision with explanation. |
| GET | `/v1/routing/decisions` | bearer | Recent decision audit records. |
| GET | `/v1/routing/shadow/report` | bearer | Bounded shadow evaluation report and its readiness status. |
| POST | `/v1/usage` | bearer | Record one request attempt (tokens, provenance, outcome). |
| GET | `/v1/usage` | bearer | Recent request attempts and outcomes (bounded, read-only). |
| POST | `/v1/sessions/{id}/release` | bearer | End one session's route use (deletes its route pin); safely repeatable. |

`/v1/route` and `/v1/routing/select` are the same handler: the contract names
the decision boundary `/v1/route`, the repository documents it as
`/v1/routing/select`.

The gateway plugin must call the request-scoped endpoint with the
`decision_id` and `session_id` carried in the headers of the request. It never
falls back to `/v1/alias/state`: that endpoint remains diagnostic so concurrent
sessions cannot inherit another session's last decision.

## Error response shape

One stable error envelope is returned by every error response:

```json
{
  "error": {
    "code": "validation_failed",
    "message": "version must be 1, got 2",
    "request_id": "0f4d1b2a9c8e4f60718293a4b5c6d7e8",
    "retryable": false
  }
}
```

- `code` — machine-readable condition code, stable across releases.
- `message` — safe, caller-readable text. Never a credential, raw provider body
  or internal stack trace.
- `request_id` — per-request correlation id (`X-Request-Id` honoured when bounded,
  otherwise generated). Echoed on errors; returned in responses via the envelope.
- `retryable` — whether a well-behaved client may retry the same request.

## Status-code mapping

| Condition | Status | Code | Retryable |
|---|---|---|---|
| Malformed JSON body | 400 | `invalid_request` | no |
| Validation failure / unsupported version | 400 | `validation_failed` | no |
| Unknown JSON field (closed field sets) | 400 | `invalid_request` | no |
| Trailing content after the JSON object | 400 | `invalid_request` | no |
| Body over the bound (64 KiB on usage and route) | 413 | `payload_too_large` | no |
| Missing / invalid bearer token | 401 | `unauthorized` | no |
| Valid request, no eligible candidate | 409 | decision body (see below) | no |
| Conflicting usage event-id reuse | 409 | `conflict` | no |
| Known path with wrong method | 405 | `method_not_allowed` | no |
| State or persistence temporarily unavailable | 503 | `unavailable` | yes |
| Internal failure | 500 | `internal_error` | no |

Mapping notes:

- Malformed input and validation failures are `400`; an audit/state failure is
  `503`; a conflicting idempotency key is `409`; a busy database is `503` with
  `retryable: true` (the identity makes the retry safe).
- Local authentication: every endpoint except `/health` requires the bearer token
  from `QUOTA_ROUTER_AUTH__TOKEN`; an unset token refuses every request. The
  comparison is constant time.
- No prompt/context fields are accepted or persisted: request bodies use closed
  field sets with unknown-field rejection.

### The 409 no-route answer is a decision, not an error envelope

A route request that cannot be answered with a route answers `409` with the
**decision body** — the same shape a `200` carries — so the caller can read
*why* there is no route:

```json
{
  "decision": {
    "request": { "version": 1, "session_id": "sess-1" },
    "selected_alias": "",
    "decision_id": "…",
    "policy_version": "routing.v1",
    "routing_mode": "manual",
    "override_requested": false,
    "override_applied": false,
    "override_rejected": false,
    "no_route_reason_code": "manual_mode_no_route",
    "no_route_reason": "routing mode is manual: an explicit route is required",
    "reasons": ["routing mode is manual: an explicit route is required"]
  }
}
```

The `{"error":{…}}` envelope is used for the other failures — a malformed body,
a failed validation, a missing token, an unavailable store. A no-route is a
decision about the request, not a failure of the API, so it carries the
decision and its stable reason codes:

- `no_route_reason_code` — why there is no route:
  `manual_mode_no_route` (the controller runs in the manual mode and the
  request named no route), `no_eligible_candidate` (every candidate was
  eliminated) or the elimination code of a refused override.
- `override_requested` / `override_applied` / `override_rejected` — what
  happened to the request's manual override. A refused override refuses the
  request; it is never answered with a different, automatically selected route.
- `override_reason_code` — the stable code of the override's outcome:
  `selected_by_override`, `override_target_unknown`,
  `override_provider_mismatch`, `override_affinity_conflict`, or the
  elimination code of the target (`quota_exhausted`, `model_disabled`,
  `capability_mismatch`, `model_unavailable_window`, `provider_unavailable`, …).
- `routing_mode` — the mode the decision was made under.

See [routing-modes.md](./routing-modes.md) for the mode contract and the
override rules.

## Endpoints in detail

### `GET /health`

No auth. `200` with `{"status":"ok"}`. Any other method is `405` with the
stable error envelope (`method_not_allowed`).

### `GET /v1/status`

Auth required. Reads the latest quota snapshot and provider health per
provider, applies the same freshness bound the selector uses, and returns:

```json
{
  "routing_mode": "manual",
  "providers": [
    {
      "provider": "minimax",
      "quota": { "state": "AVAILABLE", "source": "…", "observed_at": "…", "confidence": "…", "windows": [ … ] },
      "health": { "state": "HEALTHY", "observed_at": "…" }
    }
  ]
}
```

`routing_mode` is the effective routing mode of the controller (`manual`,
`shadow` or `active`), resolved to the safe default when the setting is
absent, so a consumer never has to guess whether automatic routing is on. See
[routing-modes.md](./routing-modes.md).

Quota entries are omitted per provider until an observation exists; `quota.state`
is the actionable state and `unknown_reason` explains `UNKNOWN`. `health.reason`
appears only when there is a reason to report — an omitted key means there is
none, not that the state is unknown.

`models` lists the catalogue, sorted by alias: the routing alias, the provider
behind it and the model id the proxy serves under that name.

```json
{
  "models": [
    { "alias": "fast", "provider": "minimax", "model": "minimax/MiniMax-M2.7" }
  ]
}
```

A consumer that must know which model a route reaches reads it here instead of
guessing from the alias: the decision names the alias and the provider, not the
model id.

### `GET /v1/discovery`

Auth required. Reports the state of the model discovery of every provider that
declares a model listing:

```json
{
  "providers": [
    {
      "provider": "commandcode",
      "state": "ok",
      "last_attempt_at": "2026-01-02T03:04:05Z",
      "last_success_at": "2026-01-02T03:04:05Z",
      "next_attempt_at": "2026-01-02T09:04:05Z",
      "models": ["stealth/glyph-cluster:free"],
      "confirmed": ["stealth/glyph-cluster:free"],
      "candidates": ["brand-new-model"],
      "missing": []
    }
  ]
}
```

`state` is `unknown`, `ok` or `degraded`; `error` carries a closed
reason when the last refresh did not establish a listing. `models` is the
listing of the last good refresh, `confirmed` the catalogue models the
provider lists, `candidates` the discovered models the catalogue does not
name (they are not routable) and `missing` the catalogue models the provider
no longer lists (they stay in the catalogue). A deployment without a
discovery answers an empty snapshot. See
[model-discovery.md](./model-discovery.md).

The `observed` entries of a provider carry the observed catalogue: the
entitlement of the account, its confirmation (`entitlement_confirmed`), the
policy of the operator (`operator_enabled`, `catalogue_eligible`) and the
reason of what is not confirmed. The two policy fields are two answers of two
questions, and neither of them is the answer of the routing (issue #262).

### `POST /v1/route` / `POST /v1/routing/select`

Auth required. Body is the versioned route request (`version: 1`, session id,
capabilities, optional task class / preference / override). Bounded to 64 KiB.
`400` invalid, `409` no eligible candidate, `503` state or audit persistence
unavailable, `200` with the decision otherwise. Decision audit persistence is
mandatory.

The `409` answer carries the decision body, not the error envelope — see
[The 409 no-route answer](#the-409-no-route-answer-is-a-decision-not-an-error-envelope).

### `GET /v1/routing/decisions`

Auth required. Returns recent decisions, newest first. Each record carries the
stored decision payload, which includes the evaluated candidate set: the order
the candidates were considered in, which one was selected, which were rejected
and why — with a stable reason code beside the prose. The selected route has
its own explanation: `selected_reason_code` and `selected_reason` describe the
route that won, not the first reason of the decision, so a rejected request
does not explain the chosen route. The quota and health
values in a candidate are the snapshot the decision was made on, not the
provider's current status. See
[docs/routing-decision-history.md](./routing-decision-history.md).

### `GET /v1/routing/shadow/report`

Auth required. Returns the bounded shadow comparison report: the observation
window (`?since=<RFC3339>&until=<RFC3339>`, both optional and both UTC) and the
span the evaluations in it actually cover, the policy version and configuration
fingerprint the evidence belongs to together with the fingerprint of the
configuration the controller runs now (`current_config_fingerprint`), the
configured thresholds, the evaluation
totals, the recommendation distribution including the no-route bucket,
match/mismatch against the route actually used (an alias and the provider behind
it), outcome summaries grouped only
by the route that was actually used, the quota/health freshness and unknown
coverage at decision time, the mismatches, what the shadow writer wrote, failed
or dropped and how many evaluations are still waiting to be written
(process-local counters that reset on a restart, with the scope and
the time the writer started, and the timestamps of the oldest and the newest
evaluation that
are still waiting to be written), and a readiness status of `PASS`,
`INSUFFICIENT_DATA` or `FAIL` with
the exact gates behind it. The `window` section says when a read was cut short
(`usage_truncated`, `evaluations_truncated`), and the readiness is
`INSUFFICIENT_DATA` whenever the evidence has a hole in it — a dropped or failed
write, an evaluation of the window that has not been written yet, a truncated
read, an evaluation left unread, or a window that opens
before the writer started or that ends after the report was produced. The
dropped and the failed writes are counted since the writer started and not
only inside the window: the writer keeps a process-local count and does not
remember when a loss happened, so one drop in the life of the process keeps
the readiness at `INSUFFICIENT_DATA` until the controller restarts.

`400 invalid_request` for an unreadable window bound, `503 unavailable` when
the store cannot read the shadow evaluations, `200` otherwise. The report is
read-only: it writes nothing and never computes a winner. A suggestion is
counterfactual metadata — the suggested route was never called. The `totals`
section separates the evaluations that are evidence of the policy's own
selection (`policy_evidence`) from the ones whose request named its route with
an explicit override (`override_backed`) and the ones whose payload could not
be read (`unreadable`): the latter two are kept as audit records and excluded
from the readiness evidence. The two reasons overlap — an evaluation that
named its route and whose payload cannot be read is counted in both — so the
number of the excluded evaluations is `completed - policy_evidence`, not the
sum of the two totals. A payload is unreadable when it is missing, when it is
not valid JSON, when it names neither a policy version nor a decision id, when
it holds no result of an evaluation, and when it contradicts the persisted
record it is stored with; the `unreadable_reasons` section of the totals counts
the unreadable evaluations by that reason, so a reader knows what to fix. See
[docs/shadow-routing.md](./shadow-routing.md).

### `POST /v1/usage`

Auth required; with no token configured every report is refused (`401`).
Bounded to 64 KiB. Closed field set (unknown fields rejected, so no prompt or
context field can slip in). Idempotent on `(request_id, attempt)`: an identical
redelivery writes nothing and returns `202`; reusing an event id for different
content returns `409 conflict`.

### `GET /v1/usage`

Auth required. Returns recent request attempts and outcomes, newest observation
first, with bounded pagination. Query parameters:

- `since`, `until` — RFC 3339 observation-time bounds (inclusive; either may be omitted).
- `provider`, `model` (or `alias`), `task_class`.
- `outcome`, `error_class` — normalized enum values; unknown values are rejected.
- `decision_id` (or comma-separated `decision_ids`), `request_id` (or `request_ids`).
- `limit` — page size; defaults to 100 and is capped at 1000.
- `cursor` — opaque keyset token returned by a previous response; pass it back unchanged.

Response: `{"usage":[...], "limit":N}` plus `next_cursor` when another page
exists. There is no offset pagination and no `next_offset`: the cursor is the
only continuation mechanism, and it is ordered by `(observed_at DESC, id DESC)`.
When following `next_cursor`, repeat the same filters as the first request.
Pagination is keyset-based, so rows inserted between HTTP requests do not shift
the pages; a page is not a single snapshot, however, and retention may remove
rows between requests. Missing token counts, decision IDs, timing and error
classes remain absent rather than fabricated.

### `POST /v1/sessions/{id}/release`

Auth required. Ends one session's route use by deleting its persisted route pin.
Returns `{"status":"released"}` and, when a pin was actually there,
`released_alias` naming the route that was let go.

Repeating the release is safe and still returns `200`; the second response simply
omits `released_alias`, because there is nothing left to release. It never touches
quota or health state. `503 unavailable` when the store cannot read or delete;
`400 validation_failed` for an empty session id and `400 invalid_request` for one
over 256 bytes.

Session affinity is applied by `POST /v1/route`: the first decision pins the
session, and later decisions keep that route while it is still viable, so a
released session is the only way to get an unconditional re-selection. See
[docs/session-affinity.md](./session-affinity.md).

## See also

- [routing-modes.md](./routing-modes.md) — the routing mode contract, the
  per-request override and the rollback
- [shadow-routing.md](./shadow-routing.md) — the shadow evaluation report
- [agent-integration.md](./agent-integration.md) — how an agent calls this API

## Out of scope

OpenAPI and code generation are deliberately deferred until endpoint shapes and
error semantics stabilize.
