# Spike: Codex Router as a custom OpenAI-compatible endpoint for LiteLLM

Date: **2026-12-10**
Pinned Codex Router: `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`)
Codex client: `0.174.0`
Pinned LiteLLM: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This spike tested the existing capability only. No production routing, provider-selection policy or default deployment path was changed.

## Verdict

| Stage | Verdict | Evidence |
|---|---|---|
| Codex CLI → Codex Router → LiteLLM → upstream | **GO** | Real Codex CLI turn returned an upstream answer; one `POST /v1/chat/completions` reached the configured upstream. |
| Streaming | **GO** | Codex request carried `stream: true`; upstream SSE was translated into Responses events ending in `response.completed`. |
| Tool calls | **GO** | Tool schemas reached the upstream; a Chat Completions tool call was translated back to a Responses `function_call`. |
| Multi-turn | **GO** | `codex exec resume` sent the previous user/assistant history in the next request. |
| Upstream errors | **GO, with retry caveat** | A synthetic HTTP 500 propagated as an error and produced one upstream call in the direct router test. Codex retries fail-closed turns itself (5 reconnect attempts observed). |
| Cancellation | **NO-GO** | A client abort after 1s did not cancel the upstream; the upstream completed after a 10s delay and no disconnect was observed. |
| Reasoning fields | **PARTIAL** | Codex sent `reasoning_effort`; the generic LiteLLM path rejected it unless `drop_params` was enabled, after which it was dropped. |
| Deployment identity contract | **GO** | Controller publishes the `litellm_params.model` deployment identity; tests assert real `fast` and `free-coding` pairs from the production files. |
| quota-controller request-scoped correlation | **NO-GO** | The merged plugin requires `decision_id` + `session_id` in LiteLLM metadata; Codex Router does not forward them. The pre-merge static ticket experiment is superseded and is not part of the contract. |
| Local Ollama/LM Studio | **NOT TESTED** | Neither runtime was installed or listening in this environment. |

## What was actually run

The environment already had ports `8080` and `4202` occupied by other services, so the spike used isolated ports:

- fake upstream: `127.0.0.1:18081`
- fake quota-controller state (early tests): `127.0.0.1:18082`
- Codex Router translation LiteLLM: `127.0.0.1:14000`
- quota-router LiteLLM with alias plugin: `127.0.0.1:14001`
- real provider LiteLLM with alias plugin: `127.0.0.1:14002`
- controller-backed LiteLLM: `127.0.0.1:14004`
- quota-controller: `127.0.0.1:18080`
- isolated Codex CLI `CODEX_HOME`

The final real-provider E2E used a second isolated allocation: central LiteLLM
`14010`, Codex Router translation LiteLLM `14011`, Codex Router `14212`, API
forwarder `14313` and quota-controller `18090`.

The custom provider was registered as:

```json
{
  "id": "quota-router",
  "displayName": "Quota Router LiteLLM",
  "baseUrl": "http://127.0.0.1:14004/v1",
  "adapter": "openai-chat",
  "allowPrivate": true,
  "enabled": true,
  "credentialRef": "cred_spikequota0000000001"
}
```

The Codex model was published as `quota-router/test-alias` with gateway model `quota-router-test-alias` and upstream model `openai/test-alias`.

## Configuration used

The isolated Codex CLI config pointed `wire_api = "responses"` at the router caller capability:

```toml
model = "quota-router/test-alias"
model_provider = "codex-router-spike"
model_catalog_json = "/tmp/quota-router-custom-endpoint-spike/state/merged-models.json"

[model_providers.codex-router-spike]
name = "Codex Router Spike"
base_url = "http://127.0.0.1:14202/_codex-router/<caller-key>/v1"
wire_api = "responses"
experimental_bearer_token = "<caller-key>"
requires_openai_auth = false
```

The Codex Router translation gateway was a normal LiteLLM deployment:

```yaml
model_list:
  - model_name: quota-router-test-alias
    litellm_params:
      model: openai/quota-router-test-alias
      api_base: http://127.0.0.1:14303/v1
      api_key: <internal-key>
      use_chat_completions_api: true
      num_retries: 0

router_settings:
  num_retries: 0
  disable_cooldowns: true

litellm_settings:
  drop_params: true
```

The quota-router LiteLLM used the pinned image, the alias-slice plugin mounted into `/app`, and a model whose candidate identity matched the controller decision:

```yaml
model_list:
  - model_name: openai/test-alias
    litellm_params:
      model: openai/test-alias
      api_base: http://127.0.0.1:18081/v1
      api_key: not-needed
      num_retries: 0

router_settings:
  plugins:
    - "alias_slice_plugin.plugin"
  num_retries: 0
  disable_cooldowns: true

litellm_settings:
  drop_params: true
```

No real credentials appear in this report; the run supplied them through environment variables or protected files.

### Final real E2E configuration

The final run used the production LiteLLM config and the controller catalogue
with the deployment identity field:

```text
fast:
  model: minimax/MiniMax-M2.7
  deployment: openai/MiniMax-M2.7

free-coding:
  model: commandcode/stealth/glyph-cluster:free
  deployment: openai/stealth/glyph-cluster:free
```

The Codex Router generic provider was pointed at the central LiteLLM. The
pre-merge spike also tried a static `X-Decision-Ticket` header against an
earlier ticket-based plugin. That experiment is **superseded** and is not part
of the merged contract. The merged plugin requires `decision_id` and
`session_id` in the request metadata on every outbound inference request; a
static header must not be used as a substitute.

## Basic transport

A real `codex exec` through the isolated router returned:

```json
{"type":"item.completed","item":{"type":"agent_message","text":"hello from upstream"}}
{"type":"turn.completed","usage":{"input_tokens":26190,"cached_input_tokens":0,"output_tokens":3}}
```

The upstream observed one `POST /v1/chat/completions` with:

- `model: test-alias` (the configured upstream model)
- `stream: true`
- 27 tool declarations
- the Codex system/user history

This proves Codex Router translated the Codex Responses request into a Chat Completions request and delivered the upstream answer back as a Responses message.

## Streaming and tools

Streaming produced `response.created`, multiple `response.output_text.delta` events, `response.output_text.done` and `response.completed`. The upstream saw `stream: true`.

A direct Responses request with a function tool produced:

```json
{"type":"function_call","call_id":"call_spike_tool","name":"exec_command"}
```

The upstream received the function schema and returned a Chat Completions tool call; Codex Router translated it back to the Responses wire shape.

## Multi-turn

`codex exec resume <thread-id>` succeeded. The second upstream request contained eight messages:

```text
system, system, system, system, user, user, assistant, user
```

The previous assistant answer and the new user turn were both present, so the router did not flatten the conversation to a single turn.

## Errors and retries

A synthetic upstream `500` returned to the caller as a `server_error`. In the direct router request, the upstream was called once. In the full Codex CLI failure path, Codex itself retried the turn five times; the alias plugin recorded 30 rejected attempts. Retry policy must therefore be treated as part of the contract, not as an implementation detail.

## Cancellation

The fake upstream delayed the first streaming byte for 10s. The client aborted with `curl --max-time 1`; the upstream recorded `slow_stream_wait` but no disconnect, and LiteLLM completed the request with HTTP 200 after the delay. The abort did not cancel the in-flight upstream work through this chain.

## Deployment identity contract

LiteLLM builds `RoutingContext.candidate_models` from each deployment's
`litellm_params.model`. The controller catalogue names the public model id and
the routing alias separately, so publishing the public model id as
`chosen_deployment` produced a namespace mismatch.

The contract is now explicit:

- the controller catalogue entry carries `deployment`;
- `chosen_deployment` is the deployment identity, not the public `model`;
- the publisher fails closed if an enabled alias has no deployment identity;
- the production files declare `fast -> openai/MiniMax-M2.7` and
  `free-coding -> openai/stealth/glyph-cluster:free`;
- a test reads `config.example.yaml`, the controller template and
  `deploy/litellm-config.yaml` and asserts those exact pairs, including both
  the alias entry and the public model_id entry.

## Request-scoped alias handoff

The merged quota-router plugin is request-scoped. It requires `decision_id` and
`session_id` in the LiteLLM request metadata, fetches
`GET /v1/alias/decisions/<decision_id>?session_id=<session_id>`, and fails
closed when either identifier is missing, unknown, stale, or belongs to another
session.

The deployment identity contract was verified against the real catalogue:

```text
fast        -> minimax/MiniMax-M2.7                 -> openai/MiniMax-M2.7
free-coding -> commandcode/stealth/glyph-cluster:free -> openai/stealth/glyph-cluster:free
```

The real Codex CLI → Codex Router → central LiteLLM → MiniMax/CommandCode
transport was exercised before the request-scoped plugin merge. After the merge,
the full chain still fails closed: Codex Router does not forward
`decision_id`/`session_id` to LiteLLM, so the request-scoped plugin has no
decision to fetch.

A real controller decision published with the fixed identity was also checked:
the controller selected `fast` and stored `selected_deployment =
openai/MiniMax-M2.7`. The request-scoped plugin path itself is covered by the
pinned-image request-scoped E2E in `deploy/litellm-alias-slice/e2e/`.

## Translation path and a second LiteLLM

`openai-chat` is a **translation route** in Codex Router. Its execution plan requires Codex Router's own LiteLLM gateway plus the API forwarder:

```text
Codex CLI → Codex Router router → Codex Router LiteLLM (Responses → Chat)
          → Codex Router API forwarder → custom endpoint (quota-router LiteLLM)
```

Pointing that custom endpoint at another LiteLLM therefore creates a second LiteLLM hop. The generic `openai-responses` provider is a direct Responses path (`api` only, no Codex Router gateway) and is the better candidate if the target supports `/v1/responses`; it was not tested here.

## Real providers

With the alias plugin and the pinned LiteLLM image, both configured providers
were exercised:

- **MiniMax** (`fast` → `openai/MiniMax-M2.7`): the real Codex CLI →
  Codex Router → central LiteLLM → MiniMax transport returned `e2e-fast-ok`
  before the request-scoped plugin merge.
- **CommandCode** (`free-coding` → `openai/stealth/glyph-cluster:free`): the
  central LiteLLM/provider leg returned HTTP 200 on retry; the first attempt
  returned a transient 429.

These prove the transport and provider legs. They do not prove the merged
request-scoped plugin path through Codex Router, which still lacks the
`decision_id`/`session_id` metadata hook.

## Configuration finding

The alias-slice plugin compares `chosen_deployment` against LiteLLM's candidate
model string, which includes the provider prefix and is the deployment's
`litellm_params.model`. The controller catalogue must therefore set `deployment`
to that exact value. The shipped `fast` and `free-coding` entries now do, and a
test verifies both against `deploy/litellm-config.yaml`.

## Local models

Ollama was not installed, `127.0.0.1:11434` was not listening and LM Studio was not running. No local-runtime test was performed. A local runtime through LiteLLM is a separate follow-up from Codex Router's native local-model support, and the full Codex Router chain is already blocked by missing request-scoped decision metadata independently of the local runtime.

## Architecture invariants and remaining production blockers

The responsibility boundary stays as follows:

- **quota-controller / Go** owns route selection, quota, freshness, leases and audit.
- **Codex Router** is a protocol adapter for managed routes, not a provider selector.
- **central LiteLLM** is the inference gateway and alias-slice enforcement boundary.
- Every inference request needs its own Go decision and correlation identity;
  one Codex turn may contain several inference requests after tool calls.
- No global latest-decision fallback, independent Codex Router provider failover,
  or automatic replay after ambiguous dispatch, partial stream or tool side effect.

The spike also exposes production blockers that are not fixed by the custom
endpoint alone:

- **Retries/failover:** Codex CLI retried a failing turn five times; LiteLLM
  `num_retries: 0` does not stop Codex-side retries. Retry before dispatch is
  acceptable only when proven safe; a different provider must not be selected
  after ambiguous dispatch, a partial stream or a tool side effect.
- **Cancellation:** a client abort did not cancel the upstream request. The
  required matrix is cancellation before dispatch, while waiting, during
  streaming, after partial output, and an A/B isolation check.
- **Reasoning/parameters:** `reasoning_effort` is rejected or silently dropped
  by the generic LiteLLM path. Each supported model needs an explicit
  supported/converted/unsupported/lossy field policy; silent loss is not
  compatibility.
- **No-bypass evidence:** a successful Codex answer is not enough. The E2E must
  also prove that direct provider forwarding is impossible for a managed alias,
  an unknown alias cannot bypass enforcement, a raw deployment ID cannot be used
  as an escape, and a missing or wrong decision never calls the upstream.

## Decision

- **Custom endpoint transport: GO** for the tested `openai-chat` path.
- **Deployment identity contract: GO** for the real `fast` and `free-coding` deployments.
- **Streaming/tools/multi-turn: GO**.
- **Single-request quota-controller E2E through Codex Router: NO-GO** because the merged plugin requires `decision_id`/`session_id` metadata that Codex Router does not forward; a static ticket header is not an acceptable substitute.
- **Cancellation: NO-GO** until abort propagation is verified across all hops.
- **Identity contract: GO** for the real `fast` and `free-coding` deployments.
- **Local models: NOT TESTED**.

The custom endpoint does not require a new protocol adapter for the basic transport. It still needs a Codex Router metadata hook for the request-scoped decision identity.
