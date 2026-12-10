# ADR: Codex Router compatibility with the quota-router decision and LiteLLM inference path

Issue: [gazon1/quota-router#156](https://github.com/gazon1/quota-router/issues/156)
Date checked: **2026-12-10**
Pinned Codex Router: `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`)
Codex client: `0.174.0`
Pinned LiteLLM image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a bounded compatibility spike. The production routing mode stays manual and no provider-selection default is switched.

## Verdict

**Compatibility: Partial GO.** Codex Router can act as a Codex protocol/client adapter for routes that require translation, and the quota-router decision can remain the sole route-level policy owner for the quota-managed CommandCode alias routed through central LiteLLM.

**Production integration: NO-GO.** The exact decision ticket is **not** propagated through a public Codex Router hook, and the current publisher is not request-scoped. The full request-correlation criterion therefore remains NO-GO unless both are addressed upstream.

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

## Decision ticket

The quota-router side now supports an opaque decision ticket:

- Go creates the ticket with `newDecisionTicket`.
- The alias decision document carries `ticket`.
- The LiteLLM alias-slice plugin accepts `decision_ticket`, `alias_decision_ticket`, or `ticket` in request metadata and fails closed when the request ticket is missing or does not match the published ticket.

The alias-slice plugin tests now cover missing and mismatched tickets as fail-closed. The external Codex Router revision exposes no public hook for that ticket. A search of the pinned revision found no `decision_ticket`, `x-quota-router-decision-id`, or quota-router reference. The smallest upstream change is a public Codex Router to LiteLLM request metadata/header path that forwards the caller-supplied `decision_ticket` to LiteLLM’s routing plugin context.

## Single-document publisher is not request-scoped

The current `Publisher` stores exactly one global latest `DecisionDoc`. That is enough for a sequential flow where the next inference request consumes the decision that was just published, but it is not a request-scoped correlation mechanism:

```text
Request A → controller → ticket A → state A
Request B → controller → ticket B → state B
Request A → LiteLLM → ticket A
                         latest state is B
                         → reject (correct fail-closed behavior)
```

Request A is not served B's decision; it fails closed. The limitation is that the publisher cannot retain state A for request A once B has replaced it. No fallback to the latest document, ticket bypass, or weakened mismatch check is acceptable here.

Request-scoped correlation is a separate architectural task. It needs a contract for lookup by unique ticket, a bounded TTL, and rules for ticket reuse and concurrent in-flight decisions. Until that exists, this ADR treats the single-latest publisher as suitable only for sequential or explicitly serialized traffic, not for production concurrency.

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
| 4 | The exact Go decision ticket is propagated and validated for each inference request/turn | **NO-GO** | No public Codex Router hook exists; quota-router plugin support is present but unreachable from Codex Router |
| 5 | Codex Router cannot silently select another provider/model for managed routes | **PARTIAL** | Alias-slice enforcement limits LiteLLM requests to the Go-chosen deployment; no Codex Router path was tested |
| 6 | Codex Router retries/failover are disabled or proven safe only before dispatch | **PARTIAL** | Configuration controls exist, but no full request/turn safety matrix was run |
| 7 | Streaming, tool calls, reasoning fields, cancellation, long context, usage reporting and error propagation are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 8 | 401/403, generic 429, MiniMax business code 2056, 5xx, timeout, Controller outage and LiteLLM outage are tested | **NO-GO** | No such matrix was run for the Codex Router path |
| 9 | No loss/duplication of request fields in Responses ↔ Chat Completions translation is confirmed | **NO-GO** | No translation matrix was run |
| 10 | Provider credentials are held by the intended component and are not duplicated unnecessarily | **NO-GO** | No credential topology test was run for the Codex Router path |
| 11 | Tests assert upstream identity and call count, not only successful HTTP status | **NO-GO** | No such assertions were collected for the Codex Router path |
| 12 | Any required public extension/configuration hook is documented as NO-GO with the smallest upstream change | **PASS** | Ticket hook is documented as NO-GO; smallest change is a public Codex Router → LiteLLM metadata/header path for `decision_ticket` |
| 13 | No production routing mode, provider-selection policy or active rollout is changed | **PASS** | `routing.mode` remains `manual`; the spike adds compatibility evidence and ticket plumbing, not a routing-default change |

## What is not proven here

- A single request trace from a Codex request through the Go decision, central LiteLLM, and the intended upstream deployment.
- Request-scoped correlation for more than one in-flight request; the publisher exposes only the latest global document.
- Codex Router propagation of the exact decision ticket.
- Responses-native bypass absence for every Codex Router route class.
- Full protocol/error/stream semantics for every required case.
- Controller outage and LiteLLM outage behaviour for the Codex Router path.

## Follow-up

First design and implement request-scoped decision correlation (lookup by unique ticket, bounded TTL, reuse rules). Then add the public Codex Router to LiteLLM metadata/header path for `decision_ticket`, and only after that rerun the request trace and the full bounded matrix.
