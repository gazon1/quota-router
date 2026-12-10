# Codex-to-CommandCode runtime compatibility investigation

Issue: [gazon1/quota-router#167](https://github.com/gazon1/quota-router/issues/167)
Date checked: **2026-12-10**
Status: **Investigation / contract locked; adapter and gateway decisions TBD; production NO-GO**

This PR closes the #167 investigation: it records compatibility evidence, locks architecture invariants, and defines the decision gates for what to implement next. It does **not** select Codex Router as the target adapter, does **not** implement a gateway/protocol adapter, and does **not** authorize production Codex traffic.

## Questions this investigation answers

1. **Can a ready adapter be used without changing its internal architecture?** No ready adapter is proven compatible with the full Go-controller integration contract. Codex Router is the only candidate with measured protocol evidence here, and it is blocked by request-scoped decision propagation.
2. **If not, what existing libraries/components allow a minimal own adapter?** No implementation choice is made in #167. The evidence shows the missing piece is request-scoped decision propagation / gateway enforcement integration, not missing protocol-translation libraries alone; a minimal own adapter is justified only if no candidate passes the full integration contract.
3. **How to guarantee compatibility with Go Controller and the selected inference gateway without a second routing system?** By keeping Go as the only route/quota/lease/audit owner, making each real provider inference dispatch carry the existing `decision_id + session_id` contract, and requiring the selected gateway to fail closed before upstream dispatch.

## Pinned components

| Component | Pinned value | Evidence |
|---|---|---|
| Codex Router revision | `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`, 2026-12-02T04:44:41Z) | `docs/fixtures/codex-router/codex-router-spike-report.json` |
| Codex client | `0.174.0` | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` |
| LiteLLM image | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` | `deploy/compose.yaml`, spike reports |
| quota-router baseline | `main` @ `510ae0dff1f01539316881aba76b8d34783b80c9` (audit snapshot in #168) | issue #168 audit snapshot; local evidence is this repo state |
| Controller config / catalogue | `config.example.yaml`, `cmd/quota-controller/templates/config.example.yaml` | repo files |
| LiteLLM deployment config | `deploy/litellm-config.yaml` | repo file |

Selected managed models (the only models this matrix covers):

| Alias | Provider | Public model ID | LiteLLM deployment identity (`litellm_params.model`) | Upstream base URL / protocol | Evidence |
|---|---|---|---|---|---|
| `fast` | `minimax` | `minimax/MiniMax-M2.7` | `openai/MiniMax-M2.7` | `https://api.minimax.io/v1` (OpenAI-compatible path via LiteLLM `openai/`) | `config.example.yaml`, `deploy/litellm-config.yaml`, `internal/config/deployment_identity_test.go` |
| `free-coding` | `commandcode` | `commandcode/stealth/glyph-cluster:free` | `openai/stealth/glyph-cluster:free` | `https://api.commandcode.ai/provider/v1` (OpenAI-compatible path via LiteLLM `openai/`) | same + `docs/litellm-provider-compatibility.md` |

Not covered: Anthropic-shaped CommandCode routes (`/v1/messages`), Coding Plan `/alpha/generate`, Ollama/LM Studio local runtimes, and any model not listed above.

## Gateway-neutral target architecture (TBD choices)

```text
Codex CLI
    |
Codex-compatible adapter (TBD)
    |
Go Controller
    |
Selected inference gateway (TBD)
    |
Provider
```

Go Controller is **not** required to proxy the full inference payload. It owns the routing decision; the adapter obtains that decision and passes exact decision correlation to the selected gateway. The gateway enforces the Go-selected deployment before any upstream provider call.

## Request lifecycle (required)

For each actual provider inference dispatch (not once per Codex turn, and not once per session):

1. Adapter receives the request and extracts only routing metadata allowed by the existing contract (session/capability/task metadata needed by Go; no prompt, transcript, tool args, reasoning, or provider output).
2. Adapter obtains a Go decision using the existing versioned routing contract.
3. Adapter stores the decision identity in the context of **that** inference request.
4. Adapter forwards the request to the selected gateway with exact decision correlation.
5. Gateway verifies the decision and narrows/validates the deployment to the Go-selected one.
6. Gateway rejects missing/unknown/expired/malformed/cross-session/mismatched correlation before contacting the provider.

The existing request-scoped correlation contract remains `decision_id` + `session_id` (#154) unless a separate versioned contract change is approved. Do not add a second ticket format, a second decision store, or a new identifier system.

Required semantics:

| Case | Required behavior |
|---|---|
| Multiple inference requests in one Codex turn | Each dispatch gets an explicit decision/correlation rule; no implicit reuse. |
| Tool-result continuation | Treated as a new provider inference dispatch unless an explicit, audited reuse rule is defined; never "latest decision" fallback. |
| Retries | No retry/failover after ambiguous dispatch, partial stream, or tool side effect. Pre-dispatch retry only with explicit proof. |
| Concurrent requests | A/B requests keep A/B correlation under interleaving. |
| Cancellation | Propagates to owned upstream request where supported; never causes unsafe replay. |
| Stale/expired decision | Fail closed before upstream call. |
| Missing decision correlation | Fail closed before upstream call. |

## Two independent decisions

| Decision | Question | Current status | Why independent |
|---|---|---|---|
| Codex adapter | Which component translates Codex protocol and can carry Go decision correlation per inference dispatch? | TBD | A gateway can be good while the adapter is incompatible, and vice versa. |
| Inference gateway | Which gateway can enforce Go-selected deployment, expose request hooks/identity, and preserve streaming/cancellation/usage safely? | TBD (#168) | Gateway choice does not prove Codex protocol compatibility. |

Common contract: Go owns route/quota/lease/audit; one managed inference gateway; request-scoped `decision_id + session_id`; no direct provider bypass; no silent semantic loss; no unsafe replay.

## Adapter candidates (evaluated / to evaluate)

| Candidate | Protocol translation evidence | Go decision integration | Decision propagation hook | Cancellation/retry control | Upstream shape | Status | Notes |
|---|---|---|---|---|---|---|---|
| Codex Router (`openai-chat` custom endpoint) | Partial: Responses->Chat, streaming, tool call translation, multi-turn observed on synthetic upstream | Not proven | No public request-scoped `decision_id/session_id` hook found | Cancellation NO-GO; Codex-side retries observed | Extra translation hop (Codex Router LiteLLM gateway + API forwarder) before central gateway | **Evaluated: NO-GO as-is** | Keep as evaluated candidate only. Do not call reusable/selected. |
| LiteLLM native `/v1/responses` path | Not evaluated in this contract | Not evaluated | Depends on LiteLLM/gateway path; #164 only if LiteLLM remains candidate | Not evaluated | Could remove Codex Router translation hop | Not evaluated (conditional on gateway decision) | #164 only if LiteLLM is selected. |
| Bifrost HTTP gateway as Codex-facing endpoint | Not evaluated | Not evaluated | Unknown; Bifrost gateway/plugin hooks are #168 scope | Not evaluated | Would still need Codex protocol compatibility proof | Not evaluated | Gateway candidate != Codex adapter. |
| OpenAI Agents SDK | Not evaluated | Not evaluated | Not evaluated | Not evaluated | SDK/runtime for building agents, not a drop-in proxy for existing Codex CLI | **Not a candidate for drop-in adapter** | May be useful for other tooling, but does not solve existing Codex CLI compatibility. |
| Minimal own thin adapter | Not implemented/evaluated | Design target only | Design target only | Design target only | Could be smallest path if it reuses existing protocol libs and keeps Go/gateway contracts | Not evaluated (fallback if no ready candidate passes) | Only after decision gate; no implementation in #167. |

Codex Router evidence details (pinned):

- Protocol translation: partially confirmed (`custom-endpoint-spike-report.json`: transport/streaming/tool/multi-turn GO).
- Go Controller integration: not confirmed for managed path.
- Request-scoped decision propagation: blocker (`codex-router-spike-report.json`: no public hook; request-scoped plugin fails closed without metadata).
- Production suitability: NO-GO given current evidence.

## Compatibility matrix (separated evidence classes)

Statuses are per evidence class. Do not read a protocol result as provider/go-path/production readiness.

### 1. Protocol compatibility

| Feature ID | Feature | fast | free-coding | Upstream | Evidence | Limitations / not checked |
|---|---|---|---|---|---|---|
| `proto_responses_to_chat` | Responses -> Chat Completions translation | supported | supported | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | Same synthetic adapter path; no per-provider semantic diff beyond transport shape. |
| `proto_multi_turn_history` | Multi-turn history | supported | supported | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | No long/complex tool-history matrix. |
| `proto_stream_text` | Streaming text / terminal events | supported | supported | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | No reasoning-delta/tool-arg delta matrix. |
| `proto_tool_call_translation` | Tool declaration/call translation | supported | supported | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | No full tool execution continuation on managed path. |
| `proto_tool_lifecycle_managed` | Full tool lifecycle on managed path | blocked | blocked | none | `#165`, `#166` | Needs request correlation + E2E. |
| `proto_reasoning_fields` | Reasoning/thinking fields | lossy | lossy | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | `reasoning_effort` rejected/dropped by generic LiteLLM path. |
| `proto_cancellation` | Cancellation propagation | unsupported | unsupported | synthetic | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | Client abort did not cancel upstream. |
| `proto_parallel_tool_calls` | Parallel tool calls | unknown | unknown | none | none | Not measured. |
| `proto_json_schema` | JSON schema / refs / composition | unknown | unknown | none | none | Not measured. |
| `proto_multimodal` | Images/multimodal input | unknown | unknown | none | none | Not measured; do not infer. |

### 2. Provider/model compatibility

| Feature ID | Feature | fast | free-coding | Upstream | Evidence | Limitations / not checked |
|---|---|---|---|---|---|---|
| `provider_fast_chat_transport` | MiniMax fast alias transport through central LiteLLM | partial | unknown | real provider | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | Transport leg verified before request-scoped plugin merge; not full managed Codex path. |
| `provider_freecoding_chat_transport` | CommandCode free-coding alias transport through central LiteLLM | unknown | partial | real provider | `docs/fixtures/codex-router/custom-endpoint-spike-report.json` | First attempt 429, retry 200; provider-leg only; not managed Codex path. |
| `provider_deployment_identity` | Deployment identity mapping (`chosen_deployment` == LiteLLM candidate) | supported | supported | config/test | `internal/config/deployment_identity_test.go`, `config.example.yaml`, `deploy/litellm-config.yaml` | Re-verify on config/model changes. |
| `provider_model_catalogue` | Model IDs / endpoints selected for contract | supported | supported | config/docs | `config.example.yaml`, `docs/litellm-provider-compatibility.md` | Only these two aliases covered. |

### 3. Go decision integration

| Feature ID | Feature | fast | free-coding | Upstream | Evidence | Limitations / not checked |
|---|---|---|---|---|---|---|
| `go_decision_request_scoped` | Go issues request-scoped `decision_id + session_id` and serves exact decision | supported | supported | local tests/e2e | `internal/agent/agent.go`, `deploy/litellm-alias-slice/e2e/request_scope_test.go` | Proves Go/LiteLLM path, not Codex Router propagation. |
| `go_alias_slice_fail_closed` | LiteLLM alias-slice fails closed on missing/mismatched decision | supported | supported | local tests/e2e | `deploy/litellm-alias-slice/plugin/alias_slice_plugin.py`, `deploy/litellm-alias-slice/e2e/request_scope_test.go` | No Codex Router-managed E2E. |
| `go_codex_router_metadata_propagation` | Codex Router propagates `decision_id + session_id` to gateway | blocked | blocked | none | `docs/fixtures/codex-router/codex-router-spike-report.json`, `#165` | Missing public hook; no full managed path. |
| `go_no_global_latest_fallback` | No global latest/session-only mutable fallback | supported | supported | code/tests | `docs/litellm-alias-slice-handoff.md`, alias-slice plugin/tests | Must remain true in adapter integration. |

### 4. Full managed-path compatibility

| Feature ID | Feature | fast | free-coding | Upstream | Evidence | Limitations / not checked |
|---|---|---|---|---|---|---|
| `full_codex_managed_path` | Codex CLI -> adapter -> Go decision -> gateway -> provider | blocked | blocked | none | `#165`, `#166` | No end-to-end request-scoped proof. |
| `full_no_direct_bypass` | No direct provider bypass / raw deployment escape | blocked | blocked | none | `#166` | Needs negative E2E with upstream identity/call count. |
| `full_concurrency_isolation` | A/B concurrent requests keep isolated decisions | blocked | blocked | none | `#166` | Needs interleaved dispatch test. |
| `full_cancel_no_unsafe_replay` | Cancellation/no unsafe replay on managed path | blocked | blocked | none | `#166` | Current cancellation evidence is NO-GO at protocol layer. |

## Invariants (locked)

1. Go is the only route/quota/lease/audit owner.
2. One managed inference gateway per request; no direct provider bypass.
3. Request-scoped correlation uses existing `decision_id + session_id` per actual inference dispatch unless separately versioned.
4. No global latest/session-only mutable fallback.
5. No unsafe retry/failover after ambiguous dispatch, partial output, or tool side effects.
6. Codex executes tools; adapter/gateway only translate/enforce.
7. No silent semantic loss.
8. No content leakage to controller/log fixtures.
9. No second routing/quota/model registry authority.

## Dependency graph (fixed)

| Issue | Role | Depends on | Notes |
|---|---|---|---|
| #167 | Compatibility contract / investigation (this PR) | existing evidence (#145/#154/#156/#168 context) | No implementation. |
| #168 | Gateway decision (LiteLLM vs Bifrost vs keep current) | #145, #154, #156, #157, #167 evidence | **Not** blocked by #165/#166. #165/#166 are follow-up validations after a decision. |
| Adapter decision (new issue or extension of #165) | Select ready adapter or minimal own thin adapter | #167, #168 | Must pass full integration contract, not only protocol smoke. |
| #164 | LiteLLM native Responses comparison | #167 and LiteLLM selected | Conditional only; skip/close as not-planned if LiteLLM not selected. |
| #165 | Adapter integration: request-scoped decision propagation | adapter decision, #154, #145 | Implement hook/propagation; no routing move. |
| #166 | Final E2E gate (concurrency/cancel/no-bypass/no-replay) | #165, selected gateway decision, #167 matrix | Production-readiness gate. |

## What this PR does not do

- No runtime dependencies.
- No new HTTP gateway.
- No Codex Router fork.
- No existing Go agent rewrite.
- No changes to `internal/routing`, `internal/quota`, `internal/store`.
- No routing decisions moved into LiteLLM or Bifrost.
- No new decision ticket model.
- No new model registry.
- No production Compose/credential changes.
- No Responses-to-Chat Completions implementation.

## Definition of done

After this PR we can answer without guessing:

- Why Codex Router is unsuitable as-is: no proven request-scoped decision propagation hook; cancellation/retry gaps.
- Can it be fixed by a public extension? Possibly, but unproven; that is the #165/adapter-decision gate.
- Which alternatives support needed protocol? Only Codex Router has partial protocol evidence here; others are not evaluated / not drop-in.
- What must be written ourselves if none fit? A minimal thin adapter only after adapter decision proves no ready candidate passes the full contract.
- How adapter gets Go decision per inference request? Request lifecycle above, one dispatch = one explicit correlation rule, `decision_id + session_id`.
- How gateway guarantees selected Go deployment? Verify decision correlation and narrow to Go-selected deployment; fail closed before upstream.
- What is proven vs blocked? See four matrix sections and blockers in JSON fixture.
