# ADR: Codex Router compatibility with the quota-router decision and LiteLLM inference path

Issue: [gazon1/quota-router#156](https://github.com/gazon1/quota-router/issues/156)
Date checked: **2026-12-10**
Pinned Codex Router: `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`)
Codex client: `0.174.0`
Pinned LiteLLM image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a bounded compatibility spike. No production routing, credential, Compose, or default mode changed.

## Verdict

**Partial GO.** Codex Router can act as a Codex protocol/client adapter for routes that require translation, and the quota-router decision can remain the sole route-level policy owner. The exact decision ticket is **not** propagated through a public Codex Router hook, so the full request-correlation criterion is **NO-GO** unless that hook is added upstream.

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

Therefore, only Chat, Messages, and Vertex translation routes are forced through the central LiteLLM gateway. HTTP and WebSocket Responses provider routes bypass LiteLLM. The quota-managed LiteLLM aliases are Chat or Messages-shaped, so they use the LiteLLM path. See the external router’s `docs/route-execution-plan.md`.

## Decision ticket

The quota-router side now supports an opaque decision ticket:

- Go creates the ticket with `newDecisionTicket`.
- The alias decision document carries `ticket`.
- The LiteLLM alias-slice plugin accepts `decision_ticket`, `alias_decision_ticket`, or `ticket` in request metadata and fails closed when the request ticket is missing or does not match the published ticket.

The alias-slice plugin tests now cover missing and mismatched tickets as fail-closed. The external Codex Router revision exposes no public hook for that ticket. A search of the pinned revision found no `decision_ticket`, `x-quota-router-decision-id`, or quota-router reference. The smallest upstream change is a public Codex Router to LiteLLM request metadata/header path that forwards the caller-supplied `decision_ticket` to LiteLLM’s routing plugin context.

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
| 3 | Every quota-managed route uses the central LiteLLM; no Responses-native direct upstream bypass remains | **PARTIAL** | Chat/Messages routes require the gateway; Responses routes bypass LiteLLM, so the claim holds only for quota-managed routes |
| 4 | The exact Go decision ticket is propagated and validated for each inference request/turn | **NO-GO** | No public Codex Router hook exists; quota-router plugin support is present but unreachable from Codex Router |
| 5 | Codex Router cannot silently select another provider/model for managed routes | **PARTIAL** | Alias-slice enforcement limits LiteLLM requests to the Go-chosen deployment; no Codex Router path was tested |
| 6 | Codex Router retries/failover are disabled or proven safe only before dispatch | **PARTIAL** | Configuration controls exist, but no full request/turn safety matrix was run |
| 7 | Streaming, tool calls, reasoning fields, cancellation, long context, usage reporting and error propagation are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 8 | 401/403, generic 429, MiniMax business code 2056, 5xx, timeout, Controller outage and LiteLLM outage are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 9 | No loss/duplication of request fields in Responses ↔ Chat Completions translation is confirmed | **NO-GO** | No translation matrix was run |
| 10 | Provider credentials are held by the intended component and are not duplicated unnecessarily | **NO-GO** | No credential topology test was run for the Codex Router path |
| 11 | Tests assert upstream identity and call count, not only successful HTTP status | **NO-GO** | No such assertions were collected for the Codex Router path |
| 12 | Any required public extension/configuration hook is documented as NO-GO with the smallest upstream change | **PASS** | Ticket hook is documented as NO-GO; smallest change is a public Codex Router → LiteLLM metadata/header path for `decision_ticket` |
| 13 | No production routing, credentials, Compose or default mode changes are made | **PASS** | No production files were changed by this spike |

## What is not proven here

- A single request trace from a Codex request through the Go decision, central LiteLLM, and the intended upstream deployment.
- Codex Router propagation of the exact decision ticket.
- Responses-native bypass absence for every Codex Router route class.
- Full protocol/error/stream semantics for every required case.
- Controller outage and LiteLLM outage behaviour for the Codex Router path.

## Follow-up

Add the public Codex Router to LiteLLM metadata/header path for `decision_ticket`, then rerun the request trace and the full bounded matrix.
