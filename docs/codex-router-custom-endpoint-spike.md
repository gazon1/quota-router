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
| quota-controller ticket correlation | **NO-GO** | Real controller published a 32-hex ticket; Codex Router did not forward it; the pinned LiteLLM plugin rejected every attempt with `invalid_ticket`. |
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

## quota-controller correlation

A real quota-controller route call selected `test-alias` and published:

```json
{
  "version": 3,
  "chosen_deployment": "openai/test-alias",
  "ticket": "693b91c497ed1c7a77c0152c2d0caa83",
  "max_age_seconds": 90
}
```

A direct LiteLLM request carrying that ticket in `metadata.decision_ticket` succeeded and called the upstream once. The plugin audit showed `selected: "openai/test-alias"` and no rejection.

The same request through Codex Router failed closed:

- Codex CLI exited 1 after 5 reconnect attempts;
- the pinned LiteLLM plugin recorded `invalid_ticket` for every attempt;
- the upstream was never called.

The reason is structural: Codex Router has no public request-scoped hook for `decision_ticket`. A static provider header or a global latest document cannot solve it.

The single-latest publisher limitation was also reproduced directly. After state B (`ticket-b`) replaced state A (`ticket-a`), a request carrying ticket A was rejected with no upstream call, while ticket B succeeded. This is correct fail-closed behavior, but it is not request-scoped correlation.

## Translation path and a second LiteLLM

`openai-chat` is a **translation route** in Codex Router. Its execution plan requires Codex Router's own LiteLLM gateway plus the API forwarder:

```text
Codex CLI → Codex Router router → Codex Router LiteLLM (Responses → Chat)
          → Codex Router API forwarder → custom endpoint (quota-router LiteLLM)
```

Pointing that custom endpoint at another LiteLLM therefore creates a second LiteLLM hop. The generic `openai-responses` provider is a direct Responses path (`api` only, no Codex Router gateway) and is the better candidate if the target supports `/v1/responses`; it was not tested here.

## Real providers

With the alias plugin and the pinned LiteLLM image, one short request succeeded for each configured provider:

- **CommandCode** (`openai/stealth/glyph-cluster:free`): HTTP 200, plugin selected the chosen deployment.
- **MiniMax** (`openai/MiniMax-M2.7`): HTTP 200, plugin selected the chosen deployment and returned a short answer.

These prove the LiteLLM/provider leg, not the Codex Router ticket leg.

## Configuration finding

The alias-slice plugin compares `chosen_deployment` against LiteLLM's candidate model string, which includes the provider prefix in the tested image. For example, LiteLLM reported the candidate as `openai/test-alias`, not `test-alias`. The controller catalogue must therefore publish the exact candidate string (`openai/test-alias`), or the plugin rejects the request as `chosen_not_in_candidates` even when the ticket matches. The shipped examples with unprefixed `model_aliases` values should be rechecked against this behavior before production.

## Local models

Ollama was not installed, `127.0.0.1:11434` was not listening and LM Studio was not running. No local-runtime test was performed. A local runtime through LiteLLM is a separate follow-up from Codex Router's native local-model support, and the full Codex Router chain is already blocked by ticket correlation independently of the local runtime.

## Decision

- **Custom endpoint transport: GO** for the tested `openai-chat` path.
- **Streaming/tools/multi-turn: GO**.
- **Cancellation: NO-GO** until abort propagation is verified across all hops.
- **quota-controller correlation: NO-GO** until a request-scoped ticket hook exists and the single-latest publisher is replaced by ticket lookup with TTL.
- **Local models: NOT TESTED**.

The custom endpoint does not require a new protocol adapter for the basic transport. It also does not remove the request-scoped correlation blocker.
