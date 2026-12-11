# Alias-slice handoff contract (Go decision -> LiteLLM plugin)

Status: **locked for this slice** (issue #146).
Scope: narrow alias/deployment enforcement only. Go remains the source of truth for routing, leases, affinity and audit; LiteLLM applies one request's decision.

## Contract

The request-scoped endpoint is:

```text
GET /v1/alias/decisions/<decision_id>?session_id=<session_id>
Authorization: Bearer <controller token>
```

It returns one `DecisionDoc` only when `decision_id` belongs to `session_id`. An unknown id, a decision from another session, or a malformed request is not served. The plugin uses no global latest-state fallback.

The caller puts both identifiers in the LiteLLM request body metadata:

```json
{
  "model": "free-coding",
  "messages": [],
  "metadata": {
    "decision_id": "4e671ebad739281040dbe4a8",
    "session_id": "session-1"
  }
}
```

The shipped Go agent does this automatically in `ProxyRequest`: it copies the verified route's decision id and session id into request metadata. An external client that drives LiteLLM directly must do the same.

`DecisionDoc` fields:
- `version` (positive integer; the stored decision row id)
- `observed_at` (RFC3339 timestamp with timezone)
- `max_age_seconds` (positive integer)
- `chosen_deployment` (the selected deployment's `litellm_params.model`; `__no_route__` when the decision selected nothing). The controller catalogue's `deployment` field supplies this value. It is stored on the routing decision at decision time, so a later catalogue edit cannot change what the request is allowed to use.
- `decision_id` and `session_id` (the request-scoped identity the plugin verifies)
- optional `selected_reason_code` and `no_route_reason_code`

The plugin fetches this document on the request path, verifies that the returned ids equal the request metadata, then narrows `candidate_models` to exactly `chosen_deployment`. It never chooses a route, polls quota, or owns a lease.

Diagnostics are best-effort. `audit.jsonl` records the decision id, session id
and outcome of each request and is written under one writer lock. `current.json`
is only the last completed diagnostic snapshot, not a request history. A failed
audit batch is retained (bounded) for the next flush instead of being silently
discarded.

## Why request-scoped

Routing decisions and affinity are per session. A single global "last decision" cannot isolate concurrent sessions: session A's request could be filtered by session B's later decision. The decision endpoint therefore requires both ids and matches the session in SQLite. Polling or caching one global document is not the enforcement source.

`GET /v1/alias/state` remains available for diagnostics and compatibility, but it is not used by the plugin. Its document is only the latest published diagnostic snapshot.

## Atomic write and restart

`CommitRouteOutcome` writes the decision (including the chosen deployment identity), session affinity, optional performance hysteresis, and diagnostic alias state in one SQLite transaction. A failed commit changes neither SQLite nor the in-memory publisher; a successful retry advances the publisher version exactly once.

The request-scoped decision is durable in `routing_decisions`. The controller does not need a process-local cache for enforcement: each LiteLLM request asks for the one decision it names. A controller restart therefore does not lose a decision that is still within its freshness bound. A stale, unknown, cross-session, or unavailable decision fails closed.

## Failure semantics

- Missing or malformed `decision_id`/`session_id` metadata: no candidates, fail closed.
- A manual fallback route has no controller decision id and is therefore not
  usable through the enforced proxy; use it only when alias-slice is disabled.
- Decision unknown, from another session, unreadable, or outside `max_age_seconds`: no candidates, fail closed.
- Returned identity does not match the requested ids: no candidates, fail closed.
- `chosen_deployment` is absent from the request's candidate set: no candidates, fail closed.
- The controller catalogue entry has no `deployment` identity: the routing decision cannot be persisted or published; fail closed.
- No global or last-known decision is used as a fallback.

## The single use of a decision

`ALIAS_CONSUME_DECISION=1` makes the plugin consume a decision in the
controller when it resolves the decision and the decision can serve the
request. The controller writes the consumption in one transaction, and the
decision id is the primary key of that record, so exactly one caller of many
wins: the losers are refused and fail closed before a provider is called.
The record lives in the controller database, not in the gateway, so a
restarted gateway and several workers or replicas of the gateway share the
one winner. A request that the decision does not serve fails closed without
consuming the decision, so it cannot take the decision of another dispatch
away. The consumption of a stale decision is refused by the controller.

The consumption is off by default, because the session-scoped path of the
plugin serves several requests of one session with one decision. The
request-scoped path of the Codex Router hook
([codex-router-hook.md](./codex-router-hook.md)) gives every dispatch its own
decision and therefore asks for the consumption.

## Authentication and operations

`GET /v1/alias/decisions/{id}` requires the same bearer token as the rest of the controller API. The plugin sends `ALIAS_GO_TOKEN` or the value read from `ALIAS_GO_TOKEN_FILE`; the file is used only when the environment token is empty.

The token is read once at plugin startup. Rotating it requires restarting both the controller and LiteLLM. There is intentionally no file watcher or hot-rotation path.

The controller read is bounded by `ALIAS_GO_TIMEOUT_SECONDS` (default 5s).
There are no automatic retries: a timeout fails the request closed and is
reported in that request's audit record.

The offline `ALIAS_STATE_FILE` mode remains a local test fallback. Its document
must also carry the requested `decision_id` and `session_id`; the plugin applies
the same identity and freshness checks as the HTTP path.

For the controller path, set `ALIAS_GO_URL=http://quota-controller:8080`. The plugin calls the request-scoped endpoint under that root. The opt-in harness sidecar is auxiliary; production enforcement is the controller path.

## What this proves and does not prove

The Go tests cover the real `RouteService -> Publisher.PublishWith -> Store.CommitRouteOutcome -> SQLite` path, transaction rollback, publisher versioning, and session-scoped endpoint reads. Python tests cover request-scoped fetching, missing identity, cross-session mismatch, chosen-only filtering, and two sessions receiving different decisions.

This does not prove distributed multi-host state, mid-request alias mutation, or a production LiteLLM end-to-end run unless that run is recorded separately.
