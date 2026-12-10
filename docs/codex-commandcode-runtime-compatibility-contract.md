# Codex-to-CommandCode runtime compatibility contract

Issue: [gazon1/quota-router#167](https://github.com/gazon1/quota-router/issues/167)
Date checked: **2026-12-10**
Status: **Contract locked; full runtime path NO-GO until #165/#166**

This locks the architecture boundary and the evidence-backed compatibility contract for running Codex CLI against CommandCode models through quota-router. It does not implement a protocol gateway, does not change routing defaults, and does not authorize production Codex traffic.

## Pinned components

| Component | Pinned value | Evidence |
|---|---|---|
| Codex Router revision | `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`, 2026-12-02T04:44:41Z) | `docs/fixtures/codex-router/codex-router-spike-report.json` |
| Codex client | `0.174.0` | spike report / custom-endpoint report |
| LiteLLM image | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` | `deploy/compose.yaml`, spike reports |
| quota-router baseline | `main` @ `510ae0dff1f01539316881aba76b8d34783b80c9` (audit snapshot in #168) | issue #168 audit snapshot; local evidence is this repo state |
| Controller config / catalogue | `config.example.yaml`, `cmd/quota-controller/templates/config.example.yaml` | repo files |
| LiteLLM deployment config | `deploy/litellm-config.yaml` | repo file |

Selected managed CommandCode/MiniMax models (the only aliases this contract covers):

| Alias | Provider | Public model ID | LiteLLM deployment identity (`litellm_params.model`) | Upstream base URL / protocol | Evidence |
|---|---|---|---|---|---|
| `fast` | `minimax` | `minimax/MiniMax-M2.7` | `openai/MiniMax-M2.7` | `https://api.minimax.io/v1` (OpenAI-compatible Chat Completions path via LiteLLM `openai/`) | `config.example.yaml`, `deploy/litellm-config.yaml`, `internal/config/deployment_identity_test.go` |
| `free-coding` | `commandcode` | `commandcode/stealth/glyph-cluster:free` | `openai/stealth/glyph-cluster:free` | `https://api.commandcode.ai/provider/v1` (OpenAI-compatible Chat Completions/Responses-capable model, exercised through LiteLLM `openai/`) | same + `docs/litellm-provider-compatibility.md` |

Not covered by this contract: Anthropic-shaped CommandCode routes (`/v1/messages`), Coding Plan `/alpha/generate`, Ollama/LM Studio local runtimes, and any model not listed above.

## Architecture boundary (accepted)

Preferred path:

```text
Codex CLI -> Codex Router (Codex protocol adapter) -> central quota-router LiteLLM -> CommandCode Provider API
```

This boundary is **accepted as the target architecture**, with evidence for the adapter/transport pieces and explicit NO-GO gaps for request-scoped correlation.

| Responsibility | Owner | Must not do |
|---|---|---|
| Route/quota/freshness/lease/audit decision | Go quota-controller (`internal/routing`, `internal/quota`, `internal/store`, `internal/application`) | No protocol translation; no provider prompt/output handling. |
| Protocol adaptation (Responses/Chat translation, tool/reasoning/history/stream shaping) | Codex Router | No managed provider/model selection, no quota/failover truth, no direct provider bypass for managed aliases. |
| Inference gateway + deployment narrowing | Central LiteLLM + alias-slice plugin | No route selection, no quota ownership, no global latest-decision fallback. |
| Provider transport | LiteLLM provider deployment (`litellm_params`) | No undocumented quota inference. |

Rejected for now:

- A new Go Codex protocol gateway or copied Codex Router internals. No evidence of a gap that requires it; the gap is request correlation propagation (#165), not protocol translation.
- Moving routing/quota/lease/model selection into LiteLLM or Codex Router.
- Direct Codex Router -> provider bypass for managed aliases.
- Replacing the current Go agent integration.

The Bifrost gateway decision (#168) is separate. It may replace LiteLLM under Codex Router only after its own GO decision; it does not change Codex Router's role as protocol adapter and does not make the Bifrost Go SDK a substitute for an HTTP gateway.

## Evidence (reused, not re-run)

| Area | Result | Evidence | Gap |
|---|---|---|---|
| Codex Router route classes / adapter role | PASS (doc-level) | `docs/codex-router-adapter.md` route table; pinned Codex Router docs/source map | Must be rechecked when Codex Router revision changes. |
| Responses -> Chat Completions transport through custom `openai-chat` endpoint | GO | `docs/codex-router-custom-endpoint-spike.md`, `docs/fixtures/codex-router/custom-endpoint-spike-report.json` (`basic_transport.result=PASS`) | Double LiteLLM hop (Codex Router translation gateway + central LiteLLM). |
| Streaming text / SSE translation | GO | custom-endpoint spike (`streaming.result=PASS`) | Only synthetic upstream + limited real transport evidence; no full Codex semantic matrix. |
| Tool calls (declaration/call translation) | GO | custom-endpoint spike (`tool_calls.result=PASS`) | No full tool lifecycle with Codex tool execution continuation across managed request-scoped path. |
| Multi-turn history | GO | custom-endpoint spike (`multi_turn.result=PASS`) | No reasoning/tool-result continuation matrix per model. |
| Upstream errors | GO with retry caveat | custom-endpoint spike (`upstream_errors.result=PASS_WITH_RETRY_CAVEAT`); Codex retried 5 times in full CLI failure path | Retry ownership is unsafe until #165/#166 define/verify no-replay rules. |
| Cancellation propagation | NO-GO | custom-endpoint spike (`cancellation.result=NO_GO`) | Client abort did not cancel upstream after 10s delay. |
| Reasoning fields | PARTIAL / lossy | custom-endpoint spike (`reasoning.result=PARTIAL`, `reasoning_effort` rejected or dropped) | Per-model/field policy required; no silent loss. |
| Deployment identity (`chosen_deployment` == LiteLLM candidate) | GO | `docs/codex-router-adapter.md`, `internal/config/deployment_identity_test.go`, spike report | Keep parity test on config changes. |
| Request-scoped decision correlation (`decision_id` + `session_id`) in Go/LiteLLM | GO | `internal/agent/agent.go`, `internal/server/*alias*`, `deploy/litellm-alias-slice/plugin/*`, `deploy/litellm-alias-slice/e2e/request_scope_test.go` | Codex Router does not forward metadata. |
| Codex Router -> LiteLLM request-scoped metadata propagation | NO-GO | #156 spike, `docs/fixtures/codex-router/codex-router-spike-report.json` (`decision_identity.codex_router_public_hook=false`) | Blocker #165. |
| Full Codex CLI -> Codex Router -> request-scoped LiteLLM -> CommandCode managed path | NO-GO | spike reports: transport/provider legs verified, request-scoped plugin acceptance path blocked | Blocker #165, then #166. |
| Direct provider bypass impossible | PARTIAL | architecture/config require central LiteLLM; no Codex-managed E2E proof | #166 must assert actual upstream identity/call count and no bypass. |

## Feature compatibility matrix (selected models)

Statuses: `supported` = exercised with evidence for this path; `partial` = works with caveat; `lossy` = accepted but semantics/fields lost; `unsupported` = known not supported; `unknown` = not measured; `blocked` = cannot be proven because #165/#166 gate is open.

| Feature | `fast` (MiniMax M2.7, OpenAI-compatible) | `free-coding` (CommandCode glyph-cluster:free, OpenAI-compatible) | Evidence / note |
|---|---|---|---|
| Responses request -> Chat Completions translation (Codex Router adapter) | supported | supported | #156 custom-endpoint spike used synthetic upstream; transport shape is adapter-owned. |
| Multi-turn history | supported | supported | custom-endpoint spike. |
| Streaming text deltas / terminal completion | supported | supported | custom-endpoint spike. |
| Tool declaration/call translation | supported | supported | custom-endpoint spike. |
| Tool result continuation / full tool lifecycle across managed path | blocked | blocked | Needs #165 + #166 real multi-turn tool-cycle E2E. |
| Parallel tool calls | unknown | unknown | No Codex matrix run. |
| Namespace/deferred tools / tool search / collisions | unknown | unknown | Codex Router owns behavior; not exercised against managed CommandCode route. |
| JSON schema / root+recursive refs / composition | unknown | unknown | No matrix run. |
| Reasoning/thinking fields | lossy | lossy | `reasoning_effort` rejected or dropped in generic LiteLLM path. |
| Reasoning replay on follow-up turns | unknown | unknown | No matrix run. |
| Streaming tool-call argument deltas | unknown | unknown | No matrix run. |
| Streaming reasoning deltas | unknown | unknown | No matrix run. |
| Cancellation before dispatch | unknown | unknown | #166 required. |
| Cancellation during upstream wait/stream | unsupported (current path) | unsupported (current path) | custom-endpoint spike: abort did not cancel upstream. |
| Error propagation | partial | partial | 500 propagated; Codex-side retries observed. |
| Timeout propagation | unknown | unknown | No matrix run. |
| Usage propagation | partial | partial | usage seen in basic transport; no full per-model/per-path accounting proof. |
| Images/multimodal input | unknown | unknown | No evidence; do not infer from endpoint acceptance. |
| Request-scoped decision metadata (`decision_id`,`session_id`) preserved by Codex Router | blocked | blocked | Missing Codex Router hook (#165). |
| Central LiteLLM alias-slice fail-closed enforcement | supported (direct/proxy path) / blocked (Codex Router path) | supported (direct/proxy path) / blocked (Codex Router path) | plugin/request-scope tests pass; Codex Router cannot supply metadata. |
| Direct provider bypass prevented on managed Codex path | blocked | blocked | Needs #166 E2E negative assertions. |

Conservative rule: `unknown` stays unknown. A provider/model must not be marked supported from endpoint acceptance, a 200 response, or LiteLLM param acceptance.

## Invariants (must remain true)

1. **One route owner.** Go selects alias/deployment; Codex Router/LiteLLM never select a different managed route.
2. **One inference gateway.** Managed inference goes through central LiteLLM and alias-slice enforcement.
3. **Request-scoped correlation.** Every managed inference request carries the exact `decision_id` + `session_id` issued for that request; no global latest/session-only mutable fallback.
4. **No unsafe replay.** No automatic retry/failover after ambiguous dispatch, partial streaming, or tool side effects.
5. **Tools are data, not adapter actions.** Codex executes tools; adapter translates declarations/calls/results only.
6. **No silent semantic loss.** Unsupported/lossy features are rejected or explicitly marked per model.
7. **Streaming remains streaming.** No full-response buffering for convenience; cancellation must propagate.
8. **No content leakage.** Controller correlation/logs carry bounded metadata only, never prompt/transcript/reasoning/tool payload/credential/account identity.
9. **Conservative capability claims.** Unknown != supported.

## No-bypass / safety checklist for follow-up implementation

The implementation issues must prove these negative cases with actual upstream identity and call count:

- missing `decision_id` or `session_id` metadata => no upstream call;
- unknown/expired/malformed/cross-session decision identity => no upstream call;
- wrong alias/deployment for a valid decision => no upstream call;
- unknown alias / raw deployment ID escape attempt => no upstream call;
- direct Codex Router/provider path disabled for managed alias;
- A/B concurrent requests keep A/B decision identities and never cross-consume;
- cancellation before dispatch/while waiting/during stream/after partial output does not replay unsafely;
- no retry after ambiguous dispatch, partial output, or tool side effect.

## Follow-up implementation issues (concrete)

| Issue | Scope | Depends on | Exit criteria |
|---|---|---|---|
| [#165](https://github.com/gazon1/quota-router/issues/165) | Add a public, versioned Codex Router hook that propagates exact per-request `decision_id` + `session_id` metadata to LiteLLM on every managed inference dispatch. | #145 #154 #156 #167 | Metadata present on every outbound managed request; A/B concurrency proven; no prompt/tool leakage. |
| [#164](https://github.com/gazon1/quota-router/issues/164) | Optional LiteLLM native `/v1/responses` comparison. | #156 #167 #165 #154 #145 | Explicit GO/NO-GO with same behavior/correlation/no-bypass matrix; default remains unchanged. |
| [#166](https://github.com/gazon1/quota-router/issues/166) | Final concurrent/cancellation E2E gate with real Codex CLI and pinned components. | #145 #154 #156 #165 #167 #164 | Proves no bypass/cross-request leakage/unsafe replay; per-model matrix completed; explicit GO/NO-GO. |
| [#168](https://github.com/gazon1/quota-router/issues/168) | Evaluate Bifrost as LiteLLM replacement under same invariants. | #145 #154 #156 #157 #165 #166 #167 #164 | Separate ADR; no production change; only GO with full enforcement/compat evidence. |

## Acceptance criteria status

- [x] Exact component versions/digests and model IDs are recorded and reproducible.
- [x] Architecture boundary accepted with evidence; blocked gaps are explicit (no Codex Router hook, no cancellation propagation proof, no full E2E).
- [ ] Every quota-managed Codex inference request is proven to traverse the central LiteLLM instance; no direct CommandCode/provider bypass exists. **Blocked by #165/#166.**
- [x] Go remains the only route-level decision, quota-state, freshness, lease and audit owner.
- [x] Codex Router must not silently fail over or change Go-selected managed alias; retry semantics are explicit and currently unsafe/unproven (blocker).
- [x] Compatibility matrix distinguishes supported/partial/lossy/unsupported/unknown/blocked per model and feature.
- [x] Existing spike fixtures/tests cover transport translation/tool/multi-turn/streaming/error evidence; this contract adds a machine-readable matrix fixture and invariant test. Full lifecycle/cancellation/concurrency remains #166.
- [x] Tests assert actual upstream identity and call count where executed (existing request-scope E2E / spike evidence). #166 extends this to full Codex path.
- [x] Fixtures/logs contain no prompt, transcript, reasoning content, tool payload, credential or account identity (sanitized fixtures only).
- [x] Existing Go -> LiteLLM alias-slice request-scoped enforcement remains unchanged and fail-closed.
- [x] No new protocol gateway, model registry, quota store, route selector or runtime dependency introduced.
- [x] Follow-up implementation issues have concrete scope, dependencies and acceptance criteria.

The unchecked items are external/runtime-blocked and are tracked by #165/#166; this contract does not claim them as proven.
