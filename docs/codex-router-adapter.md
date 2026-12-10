# ADR: Codex Router compatibility with the quota-router decision and LiteLLM inference path

Issue: [gazon1/quota-router#156](https://github.com/gazon1/quota-router/issues/156)
Date checked: **2026-12-10**
Pinned Codex Router: `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`)
Codex client: `0.174.0`
Pinned LiteLLM image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a bounded compatibility spike. The production routing mode stays manual and no provider-selection default is switched.

## Verdict

**Compatibility: Partial GO.** Codex Router can act as a Codex protocol/client adapter for routes that require translation, and the quota-router decision can remain the sole route-level policy owner for the quota-managed CommandCode alias routed through central LiteLLM.

**Production integration: NO-GO.** The generic `openai-chat` custom endpoint was exercised with a real Codex CLI and a real LiteLLM process. Basic transport, streaming, tool calls and multi-turn work. A single real `fast` request also reached MiniMax with the alias-slice plugin accepting the controller's decision, using a static ticket header as a test transport. The exact decision ticket is still **not** propagated through a public request-scoped Codex Router hook, client cancellation did not propagate to the upstream, and the current publisher is not request-scoped. The full request-correlation criterion therefore remains NO-GO.

The transport evidence is in [`codex-router-custom-endpoint-spike.md`](./codex-router-custom-endpoint-spike.md) and its [JSON fixture](./fixtures/codex-router/custom-endpoint-spike-report.json).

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

It did **not** verify a production request-scoped ticket path. Codex Router still has no public request-scoped hook for `decision_ticket`. A **single-request test transport** can carry the ticket in a static provider header; LiteLLM exposes that header in request metadata and the plugin accepts an exact match. Without it, the real Codex CLI requests are rejected with `invalid_ticket` and the upstream is never called.

The deployment identity contract was also corrected. LiteLLM builds `RoutingContext.candidate_models` from each deployment's `litellm_params.model`; the controller catalogue now carries an explicit `deployment` field, publishes that identity as `chosen_deployment`, and fails closed when an enabled alias lacks it. Tests read the real `fast` and `free-coding` entries from the production files and assert both deployments.

`openai-chat` is a translation route, so Codex Router's own LiteLLM gateway and API forwarder sit before the custom endpoint. Pointing the custom endpoint at another LiteLLM therefore creates a second LiteLLM hop. The generic `openai-responses` provider is a direct Responses path (`api` only, no Codex Router gateway) and is the better candidate if the target supports `/v1/responses`; that path was not tested.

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
| 14 | A generic custom OpenAI-compatible endpoint reaches LiteLLM with protocol and model ID preserved | **PASS** | Real Codex CLI → Codex Router → LiteLLM → upstream turn returned an answer; upstream received `POST /v1/chat/completions`. |
| 15 | Streaming, tool calls, multi-turn, reasoning and cancellation survive the path | **PARTIAL** | Streaming, tool calls and multi-turn passed; reasoning was dropped or rejected; cancellation did not abort the upstream. |
| 16 | A local Ollama or LM Studio runtime works through the same Codex Router → LiteLLM chain | **NO-GO** | Neither runtime was installed or listening; not tested. |
| 17 | The controller's `chosen_deployment` matches LiteLLM's candidate deployment identity | **PASS** | Explicit `deployment` field; `fast` and `free-coding` are cross-checked against `deploy/litellm-config.yaml`; publisher fails closed without it. |
| 18 | One real alias reaches its real upstream and the plugin accepts the decision | **PASS for a single request with a static ticket header** | Real Codex CLI → Codex Router → central LiteLLM → controller → MiniMax `fast`; plugin selected `openai/MiniMax-M2.7`. |

## What is not proven here

- A single trace from Codex through the full router, quota decision and a real provider with a valid request-scoped ticket.
- Request-scoped correlation for more than one in-flight request; the publisher exposes only the latest global document.
- Cancellation propagation through the full chain; a client abort did not cancel the upstream.
- Reasoning preservation through the generic LiteLLM path; `reasoning_effort` was rejected or dropped by default.
- Local Ollama or LM Studio through LiteLLM; neither runtime was available.
- Codex Router propagation of the exact decision ticket.
- Responses-native bypass absence for every Codex Router route class.
- Full protocol/error/stream semantics for every required case.
- Controller outage and LiteLLM outage behaviour for the Codex Router path.

## Follow-up

The generic `openai-chat` transport is viable, but a static provider header is not request-scoped correlation. Replace it with a public per-request Codex Router ticket hook, then design ticket lookup with bounded TTL and reuse rules. Cancellation and reasoning preservation remain open. Try the direct `openai-responses` custom endpoint against quota-router LiteLLM `/v1/responses` to remove Codex Router's translation gateway from the path. Only after those are settled should the work decide between a supported extension point, an upstream change and a custom adapter, then rerun the full bounded matrix.
