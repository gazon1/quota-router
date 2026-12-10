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

The generic `openai-chat` transport is viable. Add a public Codex Router hook that forwards the request-scoped `decision_id` and `session_id` metadata to the merged LiteLLM plugin; without it the path remains fail-closed. Cancellation and reasoning preservation remain open. Try the direct `openai-responses` custom endpoint against quota-router LiteLLM `/v1/responses` to remove Codex Router's translation gateway from the path. Only after those are settled should the work decide between a supported extension point, an upstream change and a custom adapter, then rerun the full bounded matrix.

## Public request-scoped decision-metadata hook (#165)

### Status

The hook is defined here as the quota-router side of the contract. The Codex
Router side remains NO-GO until an upstream public extension point exists; this
document is the specification that point must satisfy. No fork or standalone
gateway is built on the basis of this document alone.

### Hook identity

- **Name:** `quota-router decision metadata` (request-scoped).
- **Version:** `1` (matches `RouteRequestVersionV1` and the alias-slice plugin
  contract version).
- **Owner of route selection:** Go controller only. Codex Router is a protocol
  adapter.
- **Scope:** opt-in, isolated to quota-managed routes (the CommandCode alias
  routed through central LiteLLM). Non-managed providers are untouched.

### Lifecycle

Before every managed outbound LiteLLM inference request Codex Router must:

1. Obtain a fresh Go decision by calling `POST /v1/routing/select` (or its
   alias `POST /v1/route`) with the existing versioned routing request contract:
   `version`, `session_id`, `capabilities`, optional `task_class`, `preference`,
   `override`. Prompts, transcripts, tool arguments, reasoning or provider
   output MUST NOT be sent.
2. Receive `decision_id`, `session_id`, `selected_alias`, `selected_provider`,
   `selected_deployment`.
3. Attach `decision_id` and `session_id` to the exact outbound LiteLLM request
   metadata (the same keys the alias-slice plugin reads). No other correlation
   token is introduced.
4. Preserve the selected alias/deployment through Responses-to-Chat-Completions
   conversion and any other supported transport path. Codex Router may translate
   model identifiers but MUST NOT select a different provider/model.

A tool continuation, retry or second inference call in one Codex turn is a new
managed inference request and therefore requires a new decision (or an explicitly
documented same-decision continuation rule recorded before reuse). Tool
execution itself is not a model request and creates no decision correlation.
Decision correlation is never inherited implicitly from a prior request, a
conversation object or a session-global "latest" state.

### Concurrency

Each outbound request carries exactly one decision identity. Concurrent requests
A and B retain A/B correlation under deliberately interleaved route lookup and
dispatch. There is no global latest-decision fallback and no shared mutable
request state.

### Fail-closed

Missing, malformed, expired, mismatched or unavailable decision correlation
fails closed before any upstream provider call. No retry or failover occurs
after ambiguous dispatch, partial stream or tool side effect.

### Privacy and logging

Ticket values (`decision_id`, `session_id`) are opaque and bounded (at most 256
bytes, matching the controller limit). They are never logged in plaintext. No
prompt, transcript, tool argument, reasoning or provider response reaches the
Controller.

### Transport

The hook is attached to the actual managed LiteLLM dispatch, after the Go
decision is resolved. Direct Responses-native forwarding remains disabled for the
managed route. All managed request paths converge at this hook.

### Gateway neutrality

The hook targets the selected central inference gateway, not LiteLLM forever.
LiteLLM is the current baseline; if #168 selects Bifrost, the same Go decision
lifecycle and privacy rules apply and Bifrost must reject invalid correlation
before upstream I/O.

### Verification

Pinned integration tests must prove Codex CLI -> Codex Router -> LiteLLM metadata
preservation and assert actual upstream identity and call count. Existing
non-managed Codex Router providers continue to work unchanged.
