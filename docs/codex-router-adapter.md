# ADR: Codex Router compatibility with the quota-router decision and LiteLLM inference path

Issue: [gazon1/quota-router#156](https://github.com/gazon1/quota-router/issues/156)
Date checked: **2026-12-10**
Pinned Codex Router: `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`)
Codex client: `0.174.0`
Pinned LiteLLM image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a bounded compatibility spike. The production routing mode stays manual and no provider-selection default is switched.

## Verdict

**Compatibility: Partial GO.** Codex Router can act as a Codex protocol/client adapter for routes that require translation, and the quota-router decision can remain the sole route-level policy owner for the quota-managed CommandCode alias routed through central LiteLLM.

**Production integration: NO-GO.** The generic `openai-chat` custom endpoint was exercised with a real Codex CLI and a real LiteLLM process. Basic transport, streaming, tool calls and multi-turn work. The deployment identity contract is fixed, and the real MiniMax and CommandCode provider legs were verified through central LiteLLM. The merged alias-slice plugin is request-scoped and requires `decision_id` plus `session_id` in request metadata; Codex Router does not propagate those fields. The full Codex Router → request-scoped LiteLLM path therefore remains NO-GO. Client cancellation also did not propagate to the upstream.

The transport evidence is in [`codex-router-custom-endpoint-spike.md`](./codex-router-custom-endpoint-spike.md) and its [JSON fixture](./fixtures/codex-router/custom-endpoint-spike-report.json).

The decision and session identifiers that this path lacks travel over the
per-dispatch hook of [codex-router-hook.md](./codex-router-hook.md) (issue
[#179](https://github.com/gazon1/quota-router/issues/179)), a public extension
point of Codex Router that is still an open upstream pull request
([duolahypercho/codex-router#1230](https://github.com/duolahypercho/codex-router/pull/1230)).

## Pinned versions

| Component | Value |
|---|---|
| Codex Router revision | `eb47686d2a7304232b3a74913eeec271ee19beb7` |
| Codex Router version | `0.6.0` |
| Codex client version | `0.174.0` |
| LiteLLM image | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` |

Evidence is recorded in `docs/fixtures/codex-router/codex-router-spike-report.json`.

## Route classes

The selected-route execution plan distinguishes:

| Route | Required downstream services |
|---|---|
| Unregistered native GPT | none |
| HTTP or WebSocket Responses provider | API forwarder only |
| Chat, Messages or Vertex translation | API forwarder plus gateway |
| Supported OAuth | OAuth listener plus gateway |
| Native Ollama | Ollama listener plus gateway |
| Quota-managed CommandCode alias | API forwarder plus central LiteLLM gateway |

Therefore, only Chat, Messages, and Vertex translation routes are forced through the central LiteLLM gateway. HTTP and WebSocket Responses provider routes bypass LiteLLM. The quota-managed CommandCode alias is Chat or Messages-shaped, so its intended path is through the central LiteLLM gateway. See the external router’s `docs/route-execution-plan.md`.

This scope is deliberately narrow: it does **not** claim that every Codex Router route is controlled by quota-controller. It only requires the quota-managed alias route to use central LiteLLM, where the controller decision can be enforced.

## Candidate path: generic custom OpenAI-compatible endpoint

Codex Router's [PROVIDERS.md](https://github.com/duolahypercho/codex-router/blob/eb47686d2a7304232b3a74913eeec271ee19beb7/docs/PROVIDERS.md) documents a custom provider model of "one provider, many endpoints": an arbitrary OpenAI-compatible base URL, a selectable protocol (Chat Completions or Responses), an API key and model discovery through `/models`. Its [LOCAL-MODELS.md](https://github.com/duolahypercho/codex-router/blob/eb47686d2a7304232b3a74913eeec271ee19beb7/docs/LOCAL-MODELS.md) also documents direct Ollama and LM Studio discovery/management, but that is a separate path from routing a local runtime through LiteLLM.

The documented custom-endpoint registration has this shape. A real Codex CLI and a real LiteLLM process were run for this spike:

```bash
./bin/model-router codex providers generic add quota-router \
  --name "Quota Router" \
  --base-url http://127.0.0.1:4000/v1 \
  --adapter openai-chat
```

This suggests a possible integration without a custom protocol adapter:

```text
Codex CLI → Codex Router (openai-chat adapter) → LiteLLM :4000/v1
         → quota-controller decision → CommandCode or MiniMax
```

The intended downstream is one LiteLLM gateway alias, not an independent Codex Router provider choice. The generic `openai-chat` endpoint is the candidate transport; quota-controller remains the owner of the provider decision. Routing a local Ollama/LM Studio runtime through LiteLLM could put local models into the same gateway policy, but that is a separate, unverified integration and is not part of this PR.

The spike verified the first three transport points:

- Codex Router converted Responses requests to Chat Completions for a generic `openai-chat` endpoint.
- The configured model ID reached LiteLLM and the upstream without silent renaming.
- Streaming, tool calls and multi-turn history survived the path.

It did **not** verify the merged request-scoped plugin path. That plugin fetches `GET /v1/alias/decisions/<decision_id>?session_id=<session_id>` and requires both identifiers in the LiteLLM request metadata. Codex Router has no public hook that forwards them, so the full chain fails closed before the upstream.

The deployment identity contract was also corrected. LiteLLM builds `RoutingContext.candidate_models` from each deployment's `litellm_params.model`; the controller catalogue now carries an explicit `deployment` field, publishes that identity as `chosen_deployment`, and fails closed when an enabled alias lacks it. Tests read the real `fast` and `free-coding` entries from the production files and assert both deployments.

`openai-chat` is a translation route, so Codex Router's own LiteLLM gateway and API forwarder sit before the custom endpoint. Pointing the custom endpoint at another LiteLLM therefore creates a second LiteLLM hop. The generic `openai-responses` provider is a direct Responses path (`api` only, no Codex Router gateway) and is the better candidate if the target supports `/v1/responses`; that path was not tested.

## Decision identity

The merged quota-router alias-slice contract is request-scoped:

- the Go decision carries `decision_id` and `session_id`;
- the caller puts both in LiteLLM request metadata;
- the plugin calls `GET /v1/alias/decisions/<decision_id>?session_id=<session_id>`;
- the controller returns no decision for an unknown id, a stale decision, or a cross-session id;
- missing or mismatched metadata fails closed.

The external Codex Router revision exposes no public hook that forwards those identifiers. A search of the pinned revision found no `decision_id`, `session_id`, or quota-router metadata path for the routed turn. The smallest upstream change is a public Codex Router to LiteLLM metadata path that forwards the caller-supplied `decision_id` and `session_id` on **every outbound inference request** for the managed route.

The pre-merge static `X-Decision-Ticket` experiment is **not** part of this contract and must not be implemented in #165. It was a single-request test against an earlier plugin and does not solve concurrent inference requests. Do not introduce a second opaque-ticket abstraction unless a concrete requirement defines its format, issuer, lifetime, validation, propagation and logging policy.

The extension must be exercised with a concurrency test: request A and request B must carry different decision identities, and A must fail closed rather than consume B's decision.

## Diagnostic latest state

`GET /v1/alias/state` still exposes one global latest `DecisionDoc` for diagnostics and compatibility, but it is **not** the enforcement source. The plugin does not use it; each request fetches the exact decision named by `decision_id` and `session_id`. The single-latest state therefore cannot leak a concurrent request's decision into this one.

The remaining limitation is purely at the Codex Router boundary: without the request-scoped identifiers in LiteLLM metadata, the merged plugin fails closed before the upstream is called.

## Failover and retries

- Codex Router has model failover and retry behaviour on some route classes.
- A model can opt out of failover selection with `failoverCandidate: false`.
- Native retry behaviour can be disabled with `CODEX_ROUTER_NATIVE_RETRIES=0`.
- LiteLLM can be configured with `num_retries: 0` and `disable_cooldowns: true` for the managed path.
- The quota-router alias-slice configuration already uses `num_retries: 0` and `disable_cooldowns: true`.

These controls are configuration-level, not proof that no retry occurs after dispatch for every route class. The full request/turn safety matrix remains open.

## Acceptance criteria

| # | Criterion | Status | Evidence |
|---|---|---|---|
| 1 | Exact Codex Router commit/version, Codex client version and LiteLLM image digest are recorded | **PASS** | Pinned versions table and `docs/fixtures/codex-router/codex-router-spike-report.json` |
| 2 | A request trace proves Codex request → Go decision → central LiteLLM → intended upstream deployment | **NO-GO** | No end-to-end Codex Router request trace was run |
| 3 | Every quota-managed route uses the central LiteLLM; no Responses-native direct upstream bypass remains | **PARTIAL** | The quota-managed CommandCode alias is intended to use central LiteLLM; Responses-native routes still bypass LiteLLM and are outside the controlled set |
| 4 | The exact Go decision identity (`decision_id` + `session_id`) is propagated and validated for each inference request/turn | **NO-GO** | No public Codex Router hook exists for the request-scoped metadata; the merged plugin fails closed without it |
| 5 | Codex Router cannot silently select another provider/model for managed routes | **PARTIAL** | Alias-slice enforcement limits LiteLLM requests to the Go-chosen deployment; no Codex Router path was tested |
| 6 | Codex Router retries/failover are disabled or proven safe only before dispatch | **PARTIAL** | Configuration controls exist, but no full request/turn safety matrix was run |
| 7 | Streaming, tool calls, reasoning fields, cancellation, long context, usage reporting and error propagation are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 8 | 401/403, generic 429, MiniMax business code 2056, 5xx, timeout, Controller outage and LiteLLM outage are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 9 | No loss/duplication of request fields in Responses ↔ Chat Completions translation is confirmed | **NO-GO** | No translation matrix was run |
| 10 | Provider credentials are held by the intended component and are not duplicated unnecessarily | **NO-GO** | No credential topology test was run for the Codex Router path |
| 11 | Tests assert upstream identity and call count, not only successful HTTP status | **NO-GO** | No such assertions were collected for the Codex Router path |
| 12 | Any required public extension/configuration hook is documented as NO-GO with the smallest upstream change | **PASS** | The hook is documented as NO-GO: a public Codex Router → LiteLLM metadata path must forward `decision_id` and `session_id` on every outbound inference request. It is the same contract as criterion 4; no ticket abstraction is introduced. |
| 13 | No production routing mode, provider-selection policy or active rollout is changed | **PASS** | `routing.mode` remains `manual`; the spike adds compatibility evidence and deployment/request-identity plumbing, not a routing-default change |
| 14 | A generic custom OpenAI-compatible endpoint reaches LiteLLM with protocol and model ID preserved | **PASS** | Real Codex CLI → Codex Router → LiteLLM → upstream turn returned an answer; upstream received `POST /v1/chat/completions`. |
| 15 | Streaming, tool calls, multi-turn, reasoning and cancellation survive the path | **PARTIAL** | Streaming, tool calls and multi-turn passed; reasoning was dropped or rejected; cancellation did not abort the upstream. |
| 16 | A local Ollama or LM Studio runtime works through the same Codex Router → LiteLLM chain | **NO-GO** | Neither runtime was installed or listening; not tested. |
| 17 | The controller's `chosen_deployment` matches LiteLLM's candidate deployment identity | **PASS** | Explicit `deployment` field; `fast` and `free-coding` are cross-checked against `deploy/litellm-config.yaml`; publisher fails closed without it. |
| 18 | One real alias reaches its real upstream and the request-scoped plugin accepts the decision | **NO-GO** | The transport and real provider legs were verified, but Codex Router does not forward `decision_id`/`session_id` metadata to the merged request-scoped plugin. |

## What is not proven here

- A single trace from Codex through the full router, quota decision and a real provider with a valid `decision_id` + `session_id`.
- A/B concurrency through Codex Router: request A must not consume request B's decision. The metadata is not propagated yet, so this test has not run.
- Cancellation propagation through the full chain; a client abort did not cancel the upstream.
- Reasoning preservation through the generic LiteLLM path; `reasoning_effort` was rejected or dropped by default.
- Local Ollama or LM Studio through LiteLLM; neither runtime was available.
- Codex Router propagation of the exact request-scoped decision identity (`decision_id` + `session_id`).
- Responses-native bypass absence for every Codex Router route class.
- Full protocol/error/stream semantics for every required case.
- Controller outage and LiteLLM outage behaviour for the Codex Router path.

## Follow-up

The generic `openai-chat` transport is viable. The managed route is gateway-neutral
and keeps direct Responses-native forwarding disabled (#165). Cancellation and
reasoning preservation remain open follow-ups.

## Public request-scoped decision-metadata hook (#165)

### Status

The hook is defined here as the quota-router side of the contract. The Codex
Router side remains NO-GO until an upstream public extension point exists; this
document is the specification that point must satisfy. No fork or standalone
gateway is built on the basis of this document alone. #168 is an architectural
gate: gateway-specific enforcement details are only finalized after it decides
LiteLLM vs Bifrost.

### Two contracts, not one

1. **Codex Router adapter contract (gateway-neutral):** pass the Go decision to
   the exact outbound request of the selected central inference gateway.
2. **Gateway enforcement contract (gateway-specific):** the gateway accepts the
   decision identity, validates it, and constrains the actual upstream
   deployment before any upstream I/O.

Common rules (one decision per inference request, privacy, fail-closed, no
global latest state) are identical for LiteLLM and Bifrost. The metadata
transport and enforcement mechanism are implementation-specific and live with
the chosen gateway.

### Canonical metadata envelope (V1)

Every managed outbound inference request carries exactly this metadata object:

```json
{
  "version": 1,
  "decision_id": "opaque-decision-id",
  "session_id": "opaque-session-id"
}
```

- `version`, `decision_id` and `session_id` are all required.
- `decision_id` and `session_id` are non-empty opaque strings.
- An unknown `version` fails closed.
- The metadata is scoped to one outbound inference request.
- The envelope is preserved unchanged through Responses-to-Chat-Completions
  conversion and any other supported transport path.
- No session-global latest decision, inherited previous decision, or second
  ticket is used.

### Hook identity

- **Hook version:** `1` (independent of the routing request schema version and
  the gateway metadata contract version; changes only on an incompatible change
  to this hook API).
- **Routing request schema version:** `RouteRequestVersionV1` (`1`).
- **Gateway-neutral metadata envelope version:** `1` (common metadata keys).
- **Gateway-specific enforcement contract version:** `1` (alias-slice plugin contract for the LiteLLM baseline).
- **Owner of route selection:** Go controller only. Codex Router is a protocol
  adapter.
- **Scope:** opt-in, isolated to quota-managed routes (the CommandCode alias
  routed through the selected central gateway). Non-managed providers are
  untouched.

### Canonical routing endpoint

Codex Router obtains a Go decision by calling exactly one canonical endpoint:
`POST /v1/routing/select`. `POST /v1/route` is a documented backward-compatible
alias of the same contract and must not be treated as a second, possibly
different route. Request/response schema is `RouteRequestVersionV1`; unknown
versions are rejected.

### Atomic consumption HTTP contract

The gateway obtains atomic consumption through an authenticated Controller
operation. The existing `GET /v1/alias/decisions/{decision_id}?session_id=...`
lookup remains read-only and is not sufficient for single-winner consumption.

- **Method/endpoint:** `POST /v1/alias/decisions/{decision_id}/consume`
- **Auth:** `QUOTA_ROUTER_AUTH__TOKEN` bearer token, same as other controller
  endpoints.
- **Request body:** `{"session_id":"..."}` (JSON). `decision_id` comes from the
  path.
- **Success (200):** `{"decision_id":"...","session_id":"...","consumed":true,
  "selected_alias":"...","selected_provider":"...","selected_deployment":"..."}`
  (or an equivalent explicit success marker). The response proves the caller won
  the single consumption and returns the authoritative selected alias, provider
  and deployment the gateway must use for dispatch.
- **Fail-closed responses:**
  - `400` — missing/malformed `decision_id` or `session_id`.
  - `401` — missing/invalid bearer token.
  - `404` — decision unknown or session mismatch.
  - `409` — decision already consumed, expired, or otherwise not consumable.
  - `503` or any `5xx`/transport failure — ambiguous result. The Controller may
    have committed consumption before the response was lost; the gateway cannot
    tell. Treat the decision as potentially consumed: fail closed, no upstream
    call, and obtain a new decision for any later attempt.

Ambiguous outcome: for any result where the Controller may have committed
consumption (lost response, timeout, connection drop, or a `5xx` that arrives
after commit), the gateway cannot determine whether consumption happened. It must
fail closed, treat the decision as potentially consumed, make no upstream call,
and obtain a new decision for any later attempt. A `5xx` before commit and a
`5xx` after commit are indistinguishable to the client; therefore no `5xx` may
be treated as a guaranteed non-consumption. Retrying the same consume call is not
a way to resolve the ambiguity: a subsequent `409` does not prove what happened
to the original request.

- The gateway must distinguish a validation failure (`4xx`) from Controller
  unavailability (`5xx`/transport error): only the former is a definitive
  rejection; the latter fails closed without an upstream call; consumption may or may not
  have been recorded.
- Controller-side validation is limited to what the consume request carries:
  existence of the durable decision, session binding, TTL/freshness and atomic
  consumption of the correlation record. The Controller does not receive the
  gateway's intended upstream deployment, so it cannot validate a deployment
  mismatch here.
- Gateway-side enforcement is separate: the gateway reads the authoritative
  selected deployment from the decision and guarantees that the final upstream
  deployment equals it. A mismatch is rejected at the gateway before upstream I/O.

The order of the calls is fixed, because a wrong order burns a decision that
another dispatch may still use:

1. the gateway reads the decision (the read-only endpoint above),
2. it checks the freshness of the decision, the session binding and the
   deployment the decision names against the candidates of the request,
3. it consumes the decision,
4. it narrows the candidates to the deployment of the answer,
5. LiteLLM calls the provider.

The consumption of step 3 is the only write. A request whose candidates do
not hold the deployment of the decision fails closed before it, so it consumes
nothing.

### Atomic consumption result table

| Result | Meaning | Gateway action |
|---|---|---|
| `200` | Decision atomically consumed | Use returned `selected_alias`/`selected_provider`/`selected_deployment` |
| `400` | Malformed request | Fail closed |
| `401` | Unauthorized | Fail closed |
| `404` | Unknown decision or session mismatch | Fail closed |
| `409` | Expired, already consumed, or not consumable | Fail closed; obtain a new decision |
| `5xx` / timeout / connection loss | Ambiguous (may be post-commit) | Fail closed; treat as potentially consumed; no upstream call; obtain a new decision |

No repeated consume with the same `decision_id` after an ambiguous result. A new
inference request requires a new routing decision.

### Alias / model / deployment binding (P1)

Go is the sole owner of the managed `selected_alias`, `selected_provider` and
`selected_deployment`. Define the aliases explicitly:

- **Requested managed alias:** the alias named in `RouteRequest.Preference.ModelAlias`
  or `RouteRequest.Override.ModelAlias`, if any. It is a preference/input, not a
  hard result.
- **Selected managed alias:** `Decision.SelectedAlias` returned by Go. Go may
  select a different managed alias from the requested one based on quota, health
  and policy unless an override pins it.
- **Gateway dispatch alias:** MUST equal the selected managed alias.

The contract is strict:

- Codex Router receives the Go decision before dispatch.
- The outbound `model` MUST equal the Go-selected managed alias. Codex Router
  may translate model identifiers for protocol shape but MUST NOT choose a
  different provider/model.
- The adapter does not compare the requested alias to the selected alias; a
  different selection by Go is valid and expected. Fail closed only when the
  adapter cannot determine the selected alias or attempts to use any alias other
  than the selected one.
- The gateway MUST constrain the actual upstream deployment to the
  Go-selected deployment and reject any mismatch.
- Verification MUST inspect the actual upstream host/model/deployment and call
  count, not only the inbound JSON or HTTP status.

`decision_id` + `session_id` are the only correlation identifiers; no second
ticket abstraction is introduced. `decision_id` identifies a decision, it is
not by itself an authentication mechanism; the gateway-to-Controller lookup
remains authenticated.

### Deployment identity at the enforcement point

The alias-slice plugin narrows `candidate_models` using the selected deployment
identity, but two deployments sharing the same provider-model identity may not
be distinguishable at that layer (#168). Therefore:

- Define a deployment identity that is unique at the enforcement point, or reject
  ambiguous candidate sets.
- Prove that the chosen identity survives the gateway's routing/catalog layers.
- Assert the actual upstream URL/provider/model/key in integration tests, not
  only the filtered candidate list.

This is a gateway GO/NO-GO criterion, not a reason to build a parallel router.

### Decision lifecycle and identity

Reuse the existing #154 contract for expiry, replay, restart and concurrency
semantics; do not create a new ticket system. In particular:

- One decision per actual outbound inference request. No implicit inheritance
  from a prior request, conversation object or session-global latest state.
- A decision's lifetime, expiry, replay and post-restart acceptance are defined
  by #154 and applied unchanged here.
- Parallel receipt of the same decision is governed by #154.

Decision identity events:

| Event | Decision |
|---|---|
| First inference request | New |
| Next inference after tool result | New |
| Second inference in the same turn | New |
| New independent request | New |
| Tool execution without a model call | None |
| Retry before any possible dispatch | Only under a separately proven safe rule |
| Retry after possible dispatch | Forbidden |
| Continuation after partial stream | Forbidden |

Same-decision continuation is NOT part of V1. Every managed inference request
obtains a fresh decision unless a continuation rule is documented and proven
first.

### Replay semantics

No-replay is the required contract: a decision correlation that has already been
consumed, or is presented again, fails closed. This is consistent with #154,
#166 and #168. Freshness and session binding alone are not sufficient: repeated
use of the same `decision_id` + `session_id` must not allow decisions to leak
between requests.

Implementation must provide atomic consumption of a decision at the gateway
enforcement boundary, with defined duplicate and concurrent presentation
behavior and defined restart semantics. A repeated or concurrently presented
decision fails closed with zero upstream calls. Do not use "replay protection"
as a synonym for freshness or session binding.

If the architecture genuinely requires reusable decisions, that must be a
separate review of #154, #166 and #168 and their acceptance criteria; it is not
something #169 can change by wording alone.

### Atomic consumption

No-replay requires an authoritative consumption mechanism owned by the Go
Controller. Two lifecycles must stay separate:

- **Durable routing decision history** (`routing_decisions`): the long-lived
  audit/diagnostic record of a route choice. It is not consumed and is not
  deleted by request correlation.
- **Time-bounded request correlation state**: a separate, TTL-bounded record in
  the same store (not a separate database or service) that tracks whether a
  particular decision identity has been consumed. The record is written by the
  consumption operation and removed when its TTL expires; a decision without
  such a record is a decision nobody consumed yet.

The atomic operation acts on the time-bounded correlation record, not on the
durable history:

- Operation: given `decision_id` + `session_id`, validate existence, session
  binding and freshness against the durable decision, then write the
  correlation record in the same transaction. The decision id is the primary
  key of that record, so the database itself refuses the second write: the
  single-winner guarantee does not depend on the memory of one gateway
  process. The Controller returns the authoritative `selected_deployment`
  from the durable decision; it does not receive or compare the gateway's
  intended deployment.
- Issuance consistency: the durable routing decision is written when it is
  issued, and the correlation record is written by the consumption operation
  only after the existence, session binding and freshness checks passed. A
  refused consumption writes no record, so it cannot take the decision of
  another dispatch away.
- Concurrency: exactly one presenter succeeds; every other presentation fails
  closed before any upstream I/O.
- Restart: the consumed state is persisted, so a Controller or gateway restart
  cannot resurrect a consumed decision.
- TTL and cleanup: correlation records expire and are removed on TTL without
  touching the durable audit history.
- Post-consumption failure: if an error occurs after consumption but before
  actual upstream dispatch, the correlation record remains consumed. The caller
  must obtain a new decision rather than retry the same one; partial or
  ambiguous reuse is never allowed.
- Bounded timeout: the gateway's call to the consumption operation has a bounded
  timeout; if the Controller is unavailable, the request fails closed with no
  upstream call.
- If the gateway performs the consumption check at its enforcement boundary, it
  must call the Controller's atomic consumption operation; checking locally in
  the plugin does not provide atomicity.

### Concurrency

Each outbound request carries exactly one decision identity. Concurrent requests
A and B retain A/B correlation under deliberately interleaved route lookup and
dispatch. There is no global latest-decision fallback and no shared mutable
request state.

### Retry and failover boundary

- The managed route does not use independent provider/model failover.
- Retry must never silently change the Go-selected alias.
- Before dispatch, only a separately proven safe retry is allowed.
- After a possible dispatch, retry is forbidden.
- Actual provider call count must be asserted in tests.
- If Codex Router's public configuration cannot express this, the managed
  route is NO-GO rather than re-implementing its retry engine.

### Fail-closed

Missing, malformed, expired, mismatched, replayed or unavailable decision
correlation fails closed before any upstream provider call. No retry or failover
occurs after ambiguous dispatch, partial stream or tool side effect.

### Privacy and logging

Prompts, transcripts, tool arguments, reasoning and provider output MUST NOT
reach the Controller; the Go request carries only the allowed routing metadata
(session ID and declared capability/task metadata).

Ticket values are opaque, bounded and never logged in plaintext (#165). Storage,
audit visibility and lookup semantics for decision identifiers are governed by
#154 and are not redefined here. #169 keeps the single existing correlation
mechanism and does not introduce a second ticket abstraction or alter #154's
privacy and storage contract.

### Transport

The hook is attached to the actual managed gateway dispatch, after the Go
decision is resolved. Direct Responses-native forwarding remains disabled for
the managed route. All managed request paths converge at this hook. Protocol
translation (including Responses-to-Chat-Completions) preserves the correlation
metadata.

### Gateway neutrality

The hook targets the selected central inference gateway, not LiteLLM forever.
LiteLLM is the current baseline until #168 reaches a GO decision. If Bifrost is
selected, the same Go decision lifecycle and privacy rules apply and Bifrost
must reject invalid correlation before upstream I/O. Do not finalize
LiteLLM-specific mechanisms as irreversible public contract; treat them as the
current implementation.

### Verification

Pinned integration tests must prove Codex CLI -> Codex Router -> gateway metadata
preservation and assert actual upstream identity and call count. Required
checks include:

1. A and B with different decisions, interleaved dispatch.
2. Two parallel inferences in one session.
3. Two inferences in one Codex turn.
4. Tool continuation.
5. Wrong inbound alias.
6. Wrong deployment.
7. Expired/unknown decision.
8. Replayed or concurrently presented decision (fail closed, zero upstream calls).
9. Controller unavailable.
10. Gateway unavailable.
11. Retry after ambiguous dispatch.
12. Streaming cancellation.
13. Non-managed provider unchanged.
14. Multiple gateway workers where applicable.

For every negative case, assert zero upstream calls, not only HTTP status.

### What not to create

- No second Go routing service.
- No global decision cache or session-global latest decision.
- No separate ticket database.
- No second quota/freshness system.
- No new Codex protocol gateway.
- No custom retry/failover engine.
- No universal plugin framework.
- No mandatory Bifrost dependency before #168.
