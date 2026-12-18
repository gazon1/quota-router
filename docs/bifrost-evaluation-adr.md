# ADR: Bifrost as the managed HTTP inference gateway

Issue: [gazon1/quota-router#168](https://github.com/gazon1/quota-router/issues/168)
Date checked: **2026-12-12**
Status: **GO with constraints for the Bifrost HTTP gateway.** Production rollout is still gated.

> **History note (2026-12-17, #189).** The baseline proxy this evaluation
> measured Bifrost against, and the in-repo rollback it offered, were removed
> with the operator decision of 2026-12-17. The decision of this record — Bifrost
> as the gateway (#168) — and the NO-GO verdict for the managed path in
> production stand. The mentions of the baseline below are the record of the
> evaluation, not a part of the deployment; the rollback of a deployment is a git
> tag and a backup restore. See [bifrost-activation.md](./bifrost-activation.md).

This is an architecture decision plus a spike, not a production migration. No
Compose file, default routing mode, credential or production traffic is changed.
The spike code is under [`deploy/bifrost-spike`](../deploy/bifrost-spike).

## Verdict

Bifrost's HTTP gateway is the primary candidate for the target integration:

- Codex Router keeps the Codex protocol adapter and forwards the request-scoped
  `decision_id` + `session_id`.
- Bifrost is a statically compiled HTTP gateway with the quota-router
  enforcement hook embedded in the binary.
- One Bifrost provider instance represents one account and contains exactly one
  key. Go selects the instance through the deployment identity.
- The baseline proxy was the working baseline and the rollback path of the
  evaluation. It was removed on 2026-12-17 with it, so the rollback of a
  deployment is now a git tag and a backup restore (#189).

The earlier NO-GO was based on two limitations that now have simpler engineering
answers:

1. **Dynamic `.so` plugins are not required.** The spike builds a custom static
   Bifrost binary with the hook compiled in. The official static image remains
   the upstream baseline; the custom build is the delivery mechanism, not a
   blocker.
2. **Key rotation is not required.** Key rotation was a consequence of putting
   multiple keys in one provider pool. In the target shape each provider instance
   has exactly one key, so there is no key pool to rotate. Go selects the
   instance, not Bifrost.

Bifrost Go SDK embedded in quota-controller is **not** the target path. It is not
an HTTP gateway for Codex Router; serving Codex Router through it would require
a new HTTP transport/adapter owned by quota-router.

## Pinned versions

| Component | Pinned value |
|---|---|
| quota-router worktree | `09d506f3d3acfd12433f92e85b2c05ea81efffd4` (includes merged #156/#163) |
| Bifrost HTTP tag | `transports/v2.9.0`, commit `0b3f2a6bef7a6fe52f31fd7a7bde524d96a9492e` |
| Bifrost core module | `core/v1.19.0`, commit `9a5ee4ced43c6d1b1f7c2629826c67ad09b6a0c1` |
| Bifrost UI | built from the same `transports/v2.9.0` checkout |
| Go toolchain | `go1.27.5` |
| Platform | linux/amd64 |
| LiteLLM baseline | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` |
| Codex Router | `eb47686d2a7304232b3a74913eeec271ee19beb7` (`0.6.0`, from #156) |
| Codex CLI | `0.174.0` |
| Static Bifrost spike image (stream lifecycle build) | local build, manifest list `sha256:a75a6f99a96e383a4df9d896cb15389a096b355b5f3435ccfb33e85e3ecbe9f6` |
| Node builder base | `node:25-alpine3.23@sha256:bdf2cca6fe3dabd014ea60163eca3f0f7015fbd5c7ee1b0e9ccb4ced6eb02ef4` |
| Go builder base | `golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868` |
| Runtime base | `alpine:3.23.7@sha256:ff7f0c727dd796aa36787bfcd9a64bf35a6ce72a73451b3359fde849b6703d63` |

The static spike image is a local build; the manifest digest above identifies
the build of the source of this pull request. A production image must be
published with its own immutable digest.

## Target architecture

```text
Codex CLI
  -> Codex Router (protocol adapter; decision_id + session_id)
  -> Bifrost HTTP gateway (static binary; embedded Go hook)
  -> provider instance A (one key) / provider instance B (one key) / ...
  -> CommandCode or another selected provider
```

Go quota-controller remains the only owner of:

- account/provider/deployment selection;
- quota snapshots and per-signal freshness;
- budgets and routing policy;
- durable session leases;
- decision audit and usage accounting.

Bifrost only executes the Go decision. It does not poll quota, choose an
account, own a lease, run a second routing policy or retain a global latest
decision.

Bifrost provider/model configuration must be generated or checked as a
projection of the canonical Go catalogue (#157). It is not a second editable
source of truth.

## Integration shapes

| Shape | Decision | Why |
|---|---|---|
| Bifrost HTTP gateway + embedded hook | **GO with constraints** | Preserves the HTTP inference endpoint, supports streaming and provider instances, and can apply the exact Go decision without dynamic plugin loading. |
| Bifrost Go SDK embedded in quota-controller | **NO-GO** | Not an HTTP gateway for Codex Router. Serving Codex Router would require a new HTTP transport/adapter owned by quota-router. |
| Keep the baseline proxy | **Removed 2026-12-17** | It was the safe production path while the Bifrost gates passed. The gates did not pass, and the proxy was removed with the baseline (#189). |

Bifrost Relays are for non-LLM HTTP APIs and are not an LLM protocol adapter.
Bifrost custom providers are configurations over supported base protocols, not a
new protocol implementation.

## Embedded hook, not `.so`

The spike patch adds one embedded plugin to the Bifrost HTTP server:

- [`deploy/bifrost-spike/embedded/quota_decision/plugin.go`](../deploy/bifrost-spike/embedded/quota_decision/plugin.go)
- [`deploy/bifrost-spike/embedded/plugins.patch`](../deploy/bifrost-spike/embedded/plugins.patch)
- [`deploy/bifrost-spike/Dockerfile.embedded`](../deploy/bifrost-spike/Dockerfile.embedded)

The patch registers `quota-decision` through the existing built-in plugin switch.
The plugin is compiled into the gateway. No `.so` is loaded, no dynamic plugin
loader is used, and the gateway does not need the native-plugin ABI.

The hook flow:

1. Read the decision/session headers. The pair is `x-qr-did` / `x-qr-sid`:
   the embedded plugin defaults, which the reference Codex Router hook also
   emits. There is one identity contract on both sides of the transport, the
   example gateway configs do not rename the headers, and a contract test
   fails if the hook, the patch or a config drifts apart. The short names are
   required by the transport itself: the Codex Router refuses to forward a
   header whose name looks like a credential (`session`, `token`, `key`,
   `auth`), so a longer name for the session identity never reaches the
   gateway.
2. Call `GET /v1/alias/decisions/{id}?session_id=...` on quota-controller with a
   bounded timeout and no retry.
3. Verify `document_version`, `decision_id`, `session_id`, `version`,
   `observed_at`, `max_age_seconds` and `chosen_deployment`. The document
   schema version is `1`: the Controller states it in every decision document
   and the hook refuses any other one, because a document whose fields may
   have changed is not half-understood. The separate `version` field is the
   monotonic state version the Controller publishes as the id of the routing
   decision; it is bounded to a positive int32. The `observed_at` stamp
   of a decision is never accepted from the future, without a skew allowance:
   the Controller stamps the document when it issues the decision and the
   gateway reads it a moment later, so a future stamp means the two clocks
   disagree. The hosts must be synchronised; a decision that cannot be trusted
   is not used.
4. Rewrite the Bifrost request to the Go-selected provider instance/model and
   clear request fallbacks.
5. Fail closed before dispatch if anything is missing, invalid, stale,
   mismatched, or naming a provider instance the deployment does not manage.
   The managed instances are named exactly (`provider_instances`), one name
   per instance: the check of a decision is an exact one and not a guess on
   the name of a provider. An empty list is a deployment that manages no
   provider — every decision is refused and the gateway serves nothing.

The dynamic hook classifies every provider explicitly. A provider in the
managed list gets a Controller decision per dispatch and fails closed when
that list, the Controller URL/token/alias, or the real request session is
missing. A provider in the unmanaged list keeps the ordinary Codex Router
path without calling the Controller. A provider in neither list is refused
before the dispatch, so a configuration typo cannot open the managed path. The
hook does not use a static session fallback: the session id comes from the
request, so two concurrent sessions keep their own Controller decisions.

The hook does not maintain quota snapshots, route leases, selector state or a
latest-decision cache.

### Why not `KeySelector` / `KeyPoolFilter`?

`KeySelector` and `KeyPoolFilter` exist in the Bifrost core API, but the HTTP
server in the researched `v2.9.0` does not pass them through its bootstrap path.
They are not needed for the target shape: one provider instance has exactly one
key, so there is no key-selection policy to own. Do not build a second
key-routing subsystem before proving that the one-instance/one-key model is
insufficient.

## Multi-instance / one-key proof

The spike uses two custom provider instances with the same base provider type,
the same upstream model ID and different credentials:

```json
{
  "providers": {
    "stub-account-a": {
      "keys": [{"name": "stub-key-a", "value": "stub-secret-a", "models": ["*"], "weight": 1.0}],
      "network_config": {"base_url": "http://127.0.0.1:19090/a"},
      "custom_provider_config": {"base_provider_type": "openai"}
    },
    "stub-account-b": {
      "keys": [{"name": "stub-key-b", "value": "stub-secret-b", "models": ["*"], "weight": 1.0}],
      "network_config": {"base_url": "http://127.0.0.1:19090/b"},
      "custom_provider_config": {"base_provider_type": "openai"}
    }
  }
}
```

The controller returns `stub-account-a/anything` or `stub-account-b/anything`.
The hook rewrites the request to that instance; the upstream model string is
identical (`anything`) for both. The provider instance, not the upstream model
ID, is the routing identity.

Measured:

| Case | Result |
|---|---|
| Decision A | 200; instance A called; `Authorization: Bearer stub-secret-a` |
| Decision B | 200; instance B called; `Authorization: Bearer stub-secret-b` |
| 20 concurrent A/B requests | all 200; 10 A and 10 B; both used model `anything` |
| 10 concurrent turns in one session | all 200; all instance A |
| Shared key pool between instances | none observed |

This proves the gateway can execute a Go-selected account/instance without
Bifrost inventing a second route.

## No hidden dispatch

The error matrix uses a valid decision for instance A and one key per instance:

| Upstream result | Client result | Upstream calls | Instance B called |
|---|---|---|---|
| 401 | 401 | 1 | no |
| 402 | 402 | 1 | no |
| 403 | 403 | 1 | no |
| 429 | 429 | 1 | no |
| 500 | 500 | 1 | no |
| timeout | 504 | 1 | no |
| stream error after partial output | partial stream + error event | 1 | no |
| request fallback configured | original error | 1 | no |

The managed request configuration is:

- `max_retries: 0`;
- exactly one key in each provider instance;
- request `fallbacks` cleared by the hook;
- no cross-instance fallback configured;
- no separate Bifrost routing rule or model router for the managed path.

The earlier key-rotation concern is a property of a multi-key provider pool, not
of the one-instance/one-key architecture. If a future deployment wants multiple
keys in one instance, it must re-run this proof and explicitly decide how to
prevent post-dispatch rotation.

## Decision reuse semantics

A decision is a **one-shot authorization**: it authorizes exactly one dispatch.

The Controller owns the consumption record, so the single-winner guarantee does
not depend on the memory of the gateway: a restarted gateway forgets its
claims, two gateway replicas keep two independent lists, and the database
refuses the second consumption either way. The gateway therefore reads the
decision, checks it, consumes it and only then dispatches:

1. `GET /v1/alias/decisions/{id}?session_id=...` - the identity, the version
   and the freshness of the decision are checked before anything is written, so
   a decision that could never be dispatched is not burned. A decision stamped
   in the future is refused here, without a skew allowance.
2. `POST /v1/alias/decisions/{id}/consume` with `{"session_id":"..."}` - the
   atomic consumption of the decision. The answer carries the authoritative
   `selected_deployment`, and the request is bound to that deployment and not
   to a newer mapping of the alias.
3. the dispatch to the provider.

The answers of the consumption are read as
[`docs/codex-router-hook.md`](./codex-router-hook.md) states them:

| Answer of the Controller | Meaning | The gateway |
|---|---|---|
| `200` | the decision is consumed | the request is dispatched to the returned `selected_deployment` |
| `409` | the decision was consumed already, is stale or is not consumable | the request is refused before any provider is called |
| `404` and the other `4xx` | the decision is unknown, belongs to another session or the request is malformed | the request is refused before any provider is called |
| `5xx`, a timeout, a lost connection | ambiguous: the consumption may have been written before the answer was lost | the request is refused before any provider is called, and the decision is **not** consumed again |

An ambiguous answer is not resolved by a second call with the same decision id:
such a call can only prove that the decision is gone, not what the first call
did. A new dispatch therefore needs a new decision, and the Codex Router hook
already acquires one per dispatch.

The proof is the behaviour of the gateway:

- the first dispatch of a decision reaches the provider, the replay is refused
  and the provider is called exactly once;
- the concurrent dispatches of one decision have exactly one winner, the
  losers are refused before any provider is called;
- an ambiguous consumption is refused, no provider is called, and the
  consumption is made exactly once;
- a fresh decision is dispatched normally after a refused replay.

The usage and audit rows keep the decision id, so a refused dispatch stays
attributable to the decision it presented.

The proof runs against the real Controller and the real provider: the first
dispatch of a decision is answered by the provider, the replay of the same
decision is refused with `403` and reaches no provider, and the next dispatch
with a new decision is answered normally. The usage rows of that run are the
two dispatched requests only. Evidence:
[`consumption-e2e-report.json`](./fixtures/bifrost/consumption-e2e-report.json).
The local double proves the same contract under concurrency and under an
ambiguous consumption:
[`spike-report.json`](./fixtures/bifrost/spike-report.json).

## CommandCode compatibility

The existing Chat/Responses/stream/tool results remain the compatibility
baseline. The static embedded gateway was separately checked for the new gates
(parallel tools, split streaming arguments, long request, timeout and
cancellation), plus a basic chat/tool smoke check through the embedded hook. The
sanitized real-provider evidence is
[`commandcode-compatibility.json`](./fixtures/bifrost/commandcode-compatibility.json).

| Operation | Result |
|---|---|
| Chat Completions, non-streaming | Supported |
| Chat Completions, streaming | Supported; incremental SSE; `[DONE]`; usage |
| Tool calls, non-streaming | Supported |
| Parallel tool calls | Supported; 2 tool calls returned |
| Tool arguments split across stream chunks | Supported; 5 argument fragments across 10 chunks |
| Responses, non-streaming | Supported |
| Responses, streaming | Supported for ordinary requests; the real Codex CLI tool echo exposes a provider framing defect, so the managed Codex route uses the Bifrost Responses-to-Chat stream adapter |
| Long request | Supported; HTTP 200 |
| Real provider timeout | 504 after the configured 1s timeout |
| Client cancellation | Bifrost logged HTTP 499 and closed the request |
| Real 429 envelope | Existing LiteLLM baseline captured `429 RATE_LIMITED` (free-tier cap); Bifrost local 429 matrix passed |
| Real partial-stream failure | Not triggered; local stream-error matrix passed |
| Anthropic Messages | Not measured; not in the selected Codex managed route |

The commands were executed through the static embedded gateway with the
controller double and `commandcode-account-a/stealth/glyph-cluster:free`. No
prompts, tool payloads, reasoning text or credentials are stored in the fixture.

The real Codex CLI request sends a large tool schema, and CommandCode's native
Responses stream corrupts the event that echoes it: the JSON is cut and the
next `event:` begins inside it. Bifrost correctly rejects that incomplete
event. The managed route therefore disables `responses_stream` and uses
Bifrost's Responses-to-Chat stream adapter, which sends the same request to the
provider's working Chat Completions endpoint and re-emits a complete Responses
stream to the CLI. The fallback is part of the provider configuration, not a
second routing layer, retry policy or hidden provider switch. Native
non-streaming Responses stays enabled.

## Usage, budgets and single source of truth

- Go remains the owner of usage accounting, budgets and quota snapshots.
- Bifrost logging/telemetry is observational, not quota truth.
- Bifrost's default logging stores prompt/output content. The spike sets
  `client.disable_content_logging: true`; the tested row had `content_hidden: 1`
  and empty content fields.
- The two request paths have one writer each and never overlap: the Go agent
  writes the events of the direct agent path, the Bifrost reporter writes the
  events of the Codex Router path. A request of one path never produces an
  event of the other path.
- Bifrost logs are not forwarded to the Controller.
- Bifrost provider/model configuration must be a generated projection of the Go
  catalogue (#157), not an independently edited registry.

The current no-double-accounting gate is satisfied by a single-writer rule and
a working gateway reporter:

- For the Codex Router path, the embedded hook posts one event per actual
  provider attempt to `POST /v1/usage` with `source: bifrost.quota_decision`.
- For the direct Go-agent path, the agent remains the only writer and the
  gateway reporter must be disabled for those requests.
- `request_id` is the Bifrost request identity and `attempt` is the Bifrost
  attempt number; the Controller's `(request_id, attempt)` identity prevents a
  retry of the same report from creating a second row.
- Token counts retain `provider_reported` provenance; absent counts stay absent.
- Every provider attempt is recorded. Tokens are extracted from Chat
  Completions and Responses (non-streaming and streaming) response types; a
  successful attempt with absent usage still records the attempt with missing
  counts rather than inventing zeros.
- Delivery is bounded to three attempts with short backoff and a detached
  timeout, so client cancellation does not cancel the usage write. A delivered
  attempt is not reported again; a failed or conflicting delivery is recorded
  as failed and is not presented as success.
- A duplicate (`409`) is a success of the accounting: the Controller already
  holds that `(request_id, attempt)`, so the event leaves the spool and is not
  reported as a loss.
- The delivery of one event is **durable** (#182): the event is written into
  a spool on a volume before it is delivered, so a gateway that dies between
  the attempt and the delivery does not lose the event, and a Controller that
  is down when the attempt ends does not turn the event into a loss. The
  spool is bounded (1000 events, 8 MiB) and a full spool refuses the event
  and says so: the loss is visible instead of silent. The proven properties
  are the single delivery, the idempotency of a confirmed event, the
  recovery of the backlog after the restart of the gateway and of the
  Controller, and the refusal of an event that does not fit.
- A refusal of the request is recorded as `FAILED_BEFORE_FIRST_TOKEN` only
  when the contract of the provider proves it: for the provider of the spike
  these are 400, 401 and 403, the statuses with which the provider rejects a
  request before any work, so the attempt cost nothing. The list is explicit,
  because an HTTP status alone is no proof: every other status is recorded as
  `AMBIGUOUS`, a client error the contract does not name may follow work that
  was already done, and a server error of the provider may have worked on the
  request before it failed. A rate limit (429) is `AMBIGUOUS` as well: the
  documentation of the provider calls it a rate limit of the upstream and
  asks for a retry with a backoff, but it does not say that the request was
  refused before it was billed. Timeouts are `AMBIGUOUS` as well, and
  interrupted streams are `PARTIAL_STREAM`. `stream_state` is independent of
  the outcome and follows actual delivery: a cancellation or timeout before the
  first chunk is `not_streamed`, the same failure after a chunk is
  `interrupted`, and a network failure is `PARTIAL_STREAM` only after the first
  chunk.

The real Controller accepted the gateway event (one row, correct provider/model/
usage/decision ID). Re-posting `request_id + attempt` with different content is
rejected as `409` and does not add a row. Evidence:
[`usage-report.json`](./fixtures/bifrost/usage-report.json).

## Operations and build

The static spike image:

- builds the real Bifrost UI from the pinned source;
- embeds the quota-decision hook;
- uses `CGO_ENABLED=1`, `-tags sqlite_static` and static link flags;
- does not use the dynamic plugin loader;
- serves the real Bifrost UI at `/`;
- reports `/app/main` as a non-dynamic program under `ldd`.

Measured build facts:

- static binary: 168 MB;
- image size: about 503 MB uncompressed;
- real UI: served from `/` with the built assets;
- hook: `plugin status: quota-decision - active`;
- governance, logging, routing and telemetry plugins loaded normally.

The embedded patch is a build-time integration seam until Bifrost exposes a
supported embedded-hook registration API. A production implementation should
either upstream that seam or carry the pinned patch and rebuild the gateway on
every Bifrost upgrade.

## Codex E2E evidence

A real Codex CLI `0.174.0` request reached CommandCode through the running
Codex Router `0.6.0` and the static embedded Bifrost gateway:

```text
Codex CLI -> Codex Router -> Bifrost (commandcode-account-a)
          -> CommandCode /provider/v1
```

The Go controller issued a real manual `free-coding` decision selecting
`commandcode-account-a/stealth/glyph-cluster:free`. The sanitized evidence is in
[`codex-e2e-report.json`](./fixtures/bifrost/codex-e2e-report.json).

- gateway response: `200`;
- gateway user agent: `codex-router/0.6.0`;
- Codex CLI response marker: `codex-bifrost-e2e-ok`.

The transport uses the `x-qr-did` / `x-qr-sid` headers, the same pair the
embedded gateway plugin reads. The automated contract tests cover that pair.
This is a **single-dispatch proof with a
pre-issued decision**. It proves the full transport and enforcement path, but
it does not
prove dynamic Codex Router decision acquisition: the merged #165 change is a
specification, not an upstream hook. A production integration still needs the
public per-dispatch hook to obtain a fresh Go decision and attach it to every
managed outbound inference request.

### Dynamic decision acquisition reference

The missing Codex Router hook was implemented as a reference patch and exercised
end to end:

[`deploy/bifrost-spike/codex-router-dynamic-hook.patch`](../deploy/bifrost-spike/codex-router-dynamic-hook.patch)

At the generic-provider outbound boundary the hook makes one call for that
dispatch, `POST /v1/routing/select`, and attaches the returned decision id and
the session id as `x-qr-did` / `x-qr-sid`. The hook does not read the decision
document and does not rewrite the model: the gateway plugin reads the
authoritative decision document itself, verifies it and installs the provider
and the model of the chosen deployment. The deployment is therefore resolved
in exactly one place, and the hook cannot disagree with it. No pre-issued
decision header is used.

The decision is acquired before the dispatch reaches an upstream, and the
websocket transport of a managed provider is refused before the connection to
the upstream is opened: the identity of the decision travels in the headers
of an HTTP request, and a websocket handshake has no place for it yet. A
managed websocket request is therefore refused instead of reaching an
upstream without a decision, and the websocket transport of an unmanaged
provider is untouched. The deadline of the hook covers the whole answer of
the Controller, the body included, so a Controller that sends the headers and
then hangs on the body does not hold the dispatch either.

The complete Codex CLI run passed on the current image
`sha256:a7f1facf199b1090554d5c5d71b43df56016be0eeb438ac88ffd2acd104df167`.
Codex CLI `0.174.0` exited 0, received `PONG`, and the gateway returned HTTP
200 to the Router. The Controller issued exactly one decision for the session,
consumed it once, and recorded exactly one usage event for the decision:
`SUCCESS`, `complete`, 7260 input tokens and 15 output tokens, both
`provider_reported`. Bifrost dispatched to the selected provider exactly once.

CommandCode's native Responses stream still corrupts the large tool echo sent by
the real Codex CLI: it cuts an event's JSON and begins the next event inside it.
The managed streaming configuration therefore sets `responses_stream: false`
and uses Bifrost's existing Responses-to-Chat stream adapter. The adapter sends
the request to CommandCode's working Chat Completions endpoint and emits a
complete Responses stream to Codex. This is a static provider capability, not a
second router or a cross-provider fallback.

The pinned Codex Router drops the session and the thread headers of the Codex
CLI on the hop to the credential-owning forwarder, so the forwarder has no
session to ask the Controller about. The patch forwards them on that hop only,
and the generic provider boundary keeps them off the upstream request of a
managed dispatch. An unmanaged provider keeps its headers and is not asked
anything. Evidence:
[`codex-dynamic-e2e-report.json`](./fixtures/bifrost/codex-dynamic-e2e-report.json).

The patch is a reference implementation, not yet an upstream Codex Router
release. Production must carry the patch or merge the equivalent public hook
before rollout.

## Partial-stream and operational gates

**Real provider partial-stream failure.** A transparent HTTP CONNECT proxy cut
the real CommandCode TLS stream after 4096 upstream bytes. Bifrost returned
`502 provider_connection_failed` (`unexpected EOF`) after the partial stream,
made no retry, and marked the stream truncated. Evidence:
[`partial-stream-report.json`](./fixtures/bifrost/partial-stream-report.json).

A second real case has the same shape on the side of the provider: a large
event of the native Responses stream is cut in the middle of its JSON and the
header of the next event is written into the incomplete event. Bifrost
correctly rejects that event instead of fabricating a completion. The managed
Codex route avoids the defect through the Responses-to-Chat adapter described
above; native non-streaming Responses remains enabled.

**Performance and graceful shutdown.** With the local two-instance stub and the
embedded hook, 200 requests at concurrency 20 completed with zero errors at
291.5 req/s; p50 82.72 ms, p95 85.7 ms, p99 90.2 ms. During an active stream,
`SIGTERM` drained the request: the client received `[DONE]`, the container
exited 0, and it was not OOM-killed. Evidence:
[`performance-report.json`](./fixtures/bifrost/performance-report.json).

**Tested images.** The complete routing and dispatch E2E ran on
`bifrost-static-spike:v2.9.0-168f`, digest
`sha256:a7f1facf199b1090554d5c5d71b43df56016be0eeb438ac88ffd2acd104df167`.
After the independent stream-classification fix, the current source was rebuilt
as `bifrost-static-spike:v2.9.0-168g`, digest
`sha256:a75a6f99a96e383a4df9d896cb15389a096b355b5f3435ccfb33e85e3ecbe9f6`.
The embedded hook tests ran in both builds. The full E2E was not repeated on
the latter digest because the hook, headers, decision and dispatch path did not
change; its evidence remains tied to the digest that actually ran it. Evidence:
[`image-publish.json`](./fixtures/bifrost/image-publish.json) and
[`usage-report.json`](./fixtures/bifrost/usage-report.json).

The image of this section is a local build. The published artifact of the
current source, with its provenance and its pull-by-digest contract, is the
subject of the next section.

## The publication, the measurement and the deployment (#180, #181, #182)

### The publication (#180)

The image is published by [`.github/workflows/bifrost-image.yml`](../.github/workflows/bifrost-image.yml)
from the pinned upstream commit of `deploy/bifrost-spike/bifrost-source.lock`
and from the hook sources of this repository. The workflow:

1. checks out the pinned commit and refuses a source that moved under a moved
   tag;
2. builds the image **once**, runs the tests of the embedded hook during the
   build and proves that the image carries a static binary and the real UI;
3. publishes that build with provenance and an SBOM and reads its digest;
4. drops the local image from the cache and pulls the **published** image back
   **by digest**;
5. runs the end-to-end test of the gateway against the pulled image
   (`deploy/bifrost-spike/e2e-published.py`): the configuration is loaded, the
   plugin is loaded, `/health` answers, an unauthorised request is refused, a
   request without a decision is refused, a request with a valid decision
   reaches the provider and its usage event arrives in the Controller;
6. writes the digest into `deploy/bifrost-image.env` and opens a pull request
   with it.

There is no second build: the artifact that is tested is the artifact that is
published. The publication happens only on a merge into `main` (or on a manual
run that asks for it); a pull request and a push into a feature branch build
and test the image and publish nothing: an unreviewed commit must not become a
published artifact. The job that publishes owns the permissions it needs
(`contents: write` and `pull-requests: write` for the pull request,
`packages: write` for the registry, `id-token: write` and
`attestations: write` for the attestation); the other jobs hold less. Every
external action is pinned to a full commit SHA and the workflow is checked by
`actionlint`.

### The race of the cancellation proof (#257)

The proof of the cancellation failed intermittently on the three checks of the
usage and of the admission of `cancelled_after_the_first_event`, and the
mechanism is an ordering, not a fault of the gateway.

The answer of the provider and the event of its usage are two different
moments. The gateway writes the event of the usage **after** the answer of
the provider, and its outbox delivers the event to the Controller **after
that**. The proof read the state of the Controller right after the last
client of the load was done: the answers of the clients were there, and the
events of their usage were not.

The state that was read too early held no usage event of the load, and the
proof failed on `every load request produced one successful usage event` and
on `every load attempt was admitted once and matches its usage identity`. In
the other direction, the events of the *previous* case of the proof are
delivered late: they arrive after the reset between the cases, and the
decision of the case that is running knows nothing about them. The check
`no usage event belongs to an unknown decision` failed on an event that was
correct and that arrived too late.

The proof waits now for the terminal state of the case instead of reading the
state at a moment it does not measure: the events of the decision of the
case and of the decisions of its load are all delivered, all `SUCCESS`, one
admission per load decision and no event of another case. The wait is
bounded, and a run that does not settle fails with `the usage events of the
run were not delivered`.

No check was removed, weakened or turned into a warning, and the committed
fixture of the cancellation is unchanged. A stress loop of twenty runs of the
proof against the published digest passes.

### The proof domains of the CI (#250, #251, #252, #253, #254, #255, #256, #257)

The image is proved by one job per proof domain, and the name of the job is
the name of the domain that failed:

| Job | What it proves |
| --- | --- |
| `freshness` | The branch of the run is not behind its base |
| `contract` | The reports of the proofs and the committed fixtures agree |
| `image` | The image of the run is built once and shared as an artifact |
| `image-check` | The promises of the gateway and the proof of the cancellation |
| `spool` | The durability of the events of the usage on the disk |
| `crash` | The crash matrix of the spool |
| `conformance` | The conformance of every provider of the catalogue |
| `managed-path` | The path of a managed request |
| `overlay` | The deployment overlay of the image |
| `reports` | The reports of the run match the committed fixtures |

The contract is checked before the image is built: the preflight
(`deploy/bifrost-spike/preflight.py`) builds the reports through the code of
the proofs themselves and reads them with the contract of
`deploy/bifrost-spike/compare-report.py`, so a report that lost its status
or a fixture that lost a check fails in seconds and not after a build of the
image and a proof of a provider. The same preflight runs in the cheap
`bifrost-contract` job of the continuous integration.

Every proof of the run is one command of one script:
[`deploy/run-bifrost-ci.sh`](../deploy/run-bifrost-ci.sh). The workflow and
the operator run the same command, in the same locked environment, with the
same report paths and with the same comparison with the committed fixtures.
The script prints every command it runs, stops at the first failure and
names the step and the exit code of the failure:

```
bash deploy/run-bifrost-ci.sh conformance
bash deploy/run-bifrost-ci.sh managed-path
bash deploy/run-bifrost-ci.sh overlay
bash deploy/run-bifrost-ci.sh reports
bash deploy/run-bifrost-ci.sh all
```

The image of the run is `BIFROST_IMAGE`, the directory of the reports is
`REPORT_DIR` and the python of the proofs is `PYTHON`; the pinned image of
`deploy/bifrost-image.env` and the locked environment of
`deploy/bifrost_proofs` are the defaults.

A failed proof logs the complete redacted output of the command, and the
report of the proof keeps a bounded detail of it. The redaction of the
credentials is the rule of `deploy/bifrost_proofs/failure.py` and it is
mandatory in the logs, in the reports and in the annotations of the run. The
redaction reads the output once and does not backtrack on it, so the log of a
failed Docker command is redacted in milliseconds and the proof answers while
the operator waits.

Every report of a run is uploaded even when the proof failed
(`if: always()`), and the summary of the run names every domain, its
verdict, the check that failed, the artifact of the report, the commit and
the merge that were tested and the command that reproduces the proof.

A pull request has one authoritative result: a new run cancels the older run
of the same pull request, and the run proves that the tested merge ref
contains the current base of the branch. **A rerun of an old run is not
evidence**: when `main` has moved, the branch has to be updated from
`main` and a fresh run has to prove it. The guard of the freshness fails
the run with the message `update the branch from main` instead of showing a
failure of a state of the repository that nobody runs any more.

### The measurement (#181)

[`deploy/bifrost-bench`](../deploy/bifrost-bench) drives both gateways with the
same workload, the same provider and the same credentials: the non-streaming
and the streaming path at the concurrency 1, 10 and 50, a stream that is
consumed only in part, a stream the client cancels, and a stream that is in
flight when the gateway is stopped. The managed path acquires its decision the
way the Codex Router hook does, and the lookup is measured separately from the
request, so the overhead of the hook is visible. No prompt, no answer, no tool
payload and no credential is stored.

The measurement is against the real provider, so the end-to-end latency of both
gateways is mostly the latency of the provider: what the run measures on top of
that is the overhead the gateway adds (the decision lookup, the durable spool
of the usage events), the memory and the CPU of both gateways and the behaviour
under load and under a cancelled or a truncated stream. The model of the run is
an environment variable of the harness, so the same harness measures the free
tier and a paid model without a second implementation, and the report names the
model it measured.

The free tier of the provider is spent: it answers `429` (the rate limit of the
free tier) and `503` (the provider overloaded) in both gateways alike, so a run
against it measures the refusal and not the gateway. Those runs are on record
and they are a NO-GO with the blocker written down, not a pass:
[`benchmark-report-free-tier-no-go.json`](./fixtures/bifrost/benchmark-report-free-tier-no-go.json)
is the run of the current harness against the free tier, and
[`benchmark-report-free-tier-run.json`](./fixtures/bifrost/benchmark-report-free-tier-run.json)
is the earlier run, when the free tier still served requests (it holds the drain
of a stream in flight and the resources of both gateways).

The harness counts every planned request: an exception of a worker thread is
recorded as a failed measurement of that request instead of vanishing, and a
workload that did not complete is a NO-GO on its own. The percentile is a real
nearest-rank one.

The measurement against a paid tier is the one that decides the issue. It runs
the same workload, the same provider, the same credentials and the same
LiteLLM baseline against the published Bifrost digest, with the paid model of
CommandCode (`deepseek/deepseek-v4.1-flash`, the Anthropic-shaped route of the
provider) instead of the free one. The configuration of that run is
[`deploy/bifrost-bench/config.paid.yaml`](../deploy/bifrost-bench/config.paid.yaml)
- a benchmark file, not a deployment: the overlay keeps the free tier. The
evidence is
[`benchmark-report.json`](./fixtures/bifrost/benchmark-report.json), the run
against the published digest
`sha256:eb0768e27ac2b56d947b9f5400fe661ed4c39315fdbd12ae83511ee4621cd109`.

What the run measured:

- every planned request of every case answered `200`: 128 requests through the
  Bifrost gateway and 126 through the LiteLLM baseline, with no error and no
  incomplete workload;
- the decision lookup of the managed path stays in the low tens of
  milliseconds: p95 5.96 ms at the concurrency 1 and 50.24 ms at the
  concurrency 50;
- the drain of a stream in flight passed on the first attempt: the client
  received the whole answer and the container exited `0` without being killed;
- the Controller recorded one usage row per attempt: 129 rows for the 129
  attempts of the run, 127 of them `SUCCESS` and 2 `CANCELLED` (the cancelled
  stream and the stream that was consumed only in part);
- the gateway uses a third of the memory of the baseline: 235.3 MiB against
  749.8 MiB, and 13.15 % of a CPU against 21.44 %.

The verdict of the run is a GO. The honest reading of the latencies: the
provider answers the same prompt in seconds, so the end-to-end numbers are the
provider's latency, not the gateways'. What they show is that the Bifrost
gateway does not make the provider faster: at the concurrency 50 its p95 is
10.6 s against 4.9 s of the baseline, which is the price of the managed path
(a decision lookup and a durable spool write per attempt) and of the provider
queueing behind fifty concurrent calls. What the gateway wins is the memory,
the CPU and the accounting: one attempt, one usage row, one writer.

The same workload was also run against the local build of the tree of this
branch, with the same verdict and the same numbers:
[`benchmark-report-local-build-run.json`](./fixtures/bifrost/benchmark-report-local-build-run.json).
Its usage query used the default limit of the endpoint (100 rows), which is
why its `usage_outcomes` counts 100 rows instead of the whole history; the
published-digest run asks for the whole history.

One caveat is written down instead of hidden: the digest that is pinned today
was published before the spool of this branch was hardened, so the gateway of
that digest is not the gateway of this tree. The end-to-end proof of the
gateway (`deploy/bifrost-spike/e2e-published.py`) passes every check against
the image built from the tree of this branch and fails two of them against the
published digest: the status file of the spool of that image carries neither
the aggregated `healthy` field nor the count of the dead letters, because the
spool of that image predates them. The request path, which is what the
measurement compares, is the same in both. The publication of this tree (a
merge into `main` publishes it and opens the pull request with the new digest)
replaces the digest, and the proof of the published digest runs again there.

The cancellation is proved on the side of the upstream, not only on the side of
the client: the client parses the HTTP headers first and then the SSE frames,
and only then does it break the connection - after the first real `data:`
event in one case, before any event in the other. The report checks the
conditions and fails when one of them does not hold: exactly one provider call
for the cancelled request, an opened-then-disconnected stream lifecycle on
that call, named load streams open at the provider barrier during the
cancellation and exactly one usage event with the outcome `CANCELLED`.

The graceful shutdown is measured with a real stream: the gateway is stopped
while the stream is in flight, the stream is drained, the client receives the
whole answer and the container exits 0.

### The deployment (#182)

The production overlay became
[`deploy/compose.yaml`](../deploy/compose.yaml): the Controller and the
gateway, and nothing else. The routing mode stays manual, the catalogue stays
the only source of truth and the traffic that is not managed has no second
gateway behind it any more. The rules the deployment holds:

| Rule | How the overlay holds it |
|---|---|
| The image is the artifact | the image is pinned by tag and digest |
| The configuration is generated | the file is mounted read-only and is a projection of the catalogue |
| The gateway is not exposed | the port is published on the loopback only, and the inference endpoint requires the virtual key |
| The gateway does not decide | it waits for a healthy Controller and asks it for one decision per dispatch |
| The gateway does not lose events | the spool of the usage events lives on a volume and the health check fails while the backlog is not empty |
| A stream is not truncated | the container has a grace period for the streams in flight |

The virtual key must carry the prefix Bifrost uses for its own keys (`sk-bf-`):
a value without it is not a virtual key, and the gateway replaces it with a
generated one, which would leave the Codex Router with a key that does not
work.

The overlay is kept as an **opt-in** configuration in the repository. It does
not switch the traffic, and the production acceptance of #182 stays
**BLOCKED** until the released Codex Router hook (#179) and the final
end-to-end against the release artifacts (#166) are done. A local reference
patch of the hook is not a substitute for the released one in the production
path.

The operator's runbook is [bifrost-rollout.md](./bifrost-rollout.md).

#### The durable spool after the review (#182)

The spool is the part of the gateway that carries the accounting, so it was
hardened before the overlay could be called production ready:

| Property | Decision | Why |
|---|---|---|
| The identity of an event | a typed `usageEvent` with `RequestID string` and `Attempt int`, used by the writer, the spool, the recovery and the delivery | the previous version read the attempt as a `float64` out of an untyped map, so every attempt became `0` and the second attempt overwrote the first: a silent loss of accounting |
| The write of an event | temp file -> `fsync` of the file -> rename -> `fsync` of the directory | an atomic rename alone does not survive a crash of the OS: the event counts as stored only when the whole sequence succeeded |
| The removal of an event | the file first, the counters afterwards | the opposite order removed the event from the memory while the file stayed on the disk: the flusher never saw it again and the health check reported an empty spool |
| The bound of the spool | `bytes - oldSize + newSize <= maxBytes` | the bound ignored the difference of a rewrite, so a growing event could pass the limit |
| The recovery | only the files of the strict form `event-...json`; the temp files use a separate prefix; an unreadable file is quarantined as `corrupt-...` | a temp file of a crashed write was taken for an event; a damaged file was deleted without a trace |
| The refusal of the Controller | a dead letter: `dead-<request_id>-<attempt>.json` with the reason | a terminal failure used to delete the only copy of the event, and the next cycle cleared the error, so the health check turned green again |
| The health of the spool | one aggregated `healthy` field in the status file | `"pending":0` alone cannot see a dead letter, a delivery error or a storage error |
| The moment of the attempt | a **reservation** written to the spool before the dispatch, replaced by the event after it | the event was written after the attempt, so a gateway that died between the dispatch and the report left no trace of the attempt at all, and a full spool did not stop the request |
| A reservation that survived a crash | an **ambiguous** event with the metadata of the reservation | the provider may have served the attempt and the report was lost: the attempt is reported as unknown and is never dispatched again |
| A full spool | the request is refused before the dispatch | an attempt that cannot be recorded is a spend nobody knows |
| A quarantined file | a permanent state of the spool: `corrupt` counts it and the state is unhealthy | the count of the storage errors is reset by the restart, so a lost event became invisible the moment the gateway came back |
| A failed write of the state | the marker `status.json.failed` and the freshness of the state file | the old state file says `healthy: true`, and the health check would read the state of an earlier moment |
| The bound of the spool | the pending events, the reservations, the dead letters and the quarantined files all count | a spool that moved its events to the dead letters one by one grew past the size it promised |

The state machine of the delivery keeps its three states apart: `pending`
waits for the Controller, `delivered` is accepted (a duplicate counts as
accepted), and the dead letter is refused for good. The spool owns the
survival and the retry, the in-memory state owns only the suppression of a
parallel send of the same attempt, and the Controller owns the deduplication
and the final accounting.

The operational signal of the spool is the status file, and the alerting is
the property of the monitoring of the deployment: a non-zero backlog, a
non-zero dead letter, a non-zero count of the quarantined files and a
non-zero count of the errors of the file system are the conditions that need
an operator, and the moment of the last accepted delivery is another one. The
repository brings no monitoring system of its own for the gateway, so the
runbook names the signals and the conditions; a monitoring system that reads
the status file is enough.

The health check of the container reads the aggregated field, refuses a state
file that is older than two minutes and refuses a gateway whose state could
not be written at all. The state is written once when the gateway starts, so
the state of a previous run never survives the restart as a proof.

#### SQLite for the spool? No - and why

The review proposed replacing the file spool with SQLite. The pinned upstream
module carries `gorm.io/driver/sqlite` and `mattn/go-sqlite3`, but the hook is
compiled **inside** the pinned upstream Bifrost module: a direct dependency of
the hook would have to be added to that module, which breaks the pinned
source contract that the publication refuses to violate. The corrected file
spool with a proper `fsync` sequence keeps the same guarantees for 1000
events and 8 MiB, without a second database and without a broker.

## Rollout

Production is not changed by this ADR. The rollout sequence is:

1. **The baseline gateway was the production gateway.** (History: it was
   removed on 2026-12-17, so the rollback path is a git tag and a backup
   restore, not a second gateway in the repository.)
2. **Full Codex E2E gate.** The per-dispatch hook and the complete streaming
   Codex path are proven. The remaining rollout work is to upstream the hook,
   then exercise parallel sessions, tool continuation, cancellation, no direct
   bypass, no hidden retries/fallback and a performance/resource comparison
   against the baseline of the evaluation.
3. **Generated configuration.** Generate/check Bifrost provider/model instances
   from the Go catalogue (#157). Do not let the Bifrost UI/API become a second
   editable routing truth.
4. **Usage/telemetry integration.** The writer of every request path is fixed:
   the Go agent writes the direct agent path, the Bifrost reporter writes the
   Codex Router path, and the attempt-level identity `(request_id, attempt)`
   makes a repeated delivery idempotent. The delivery of the events of the
   gateway path is durable: a spool on a volume, a bounded backlog, a flush
   that retries until the Controller accepts the event, and a health check
   that fails while the backlog is not empty (#182).
5. **Canary and rollback.** Move managed traffic to Bifrost only after the E2E
   gate; keep the rollback of the deployment available for immediate restore.

## Acceptance criteria

| Criterion | Status | Evidence |
|---|---|---|
| Bifrost builds as a custom static HTTP gateway without `.so` | **PASS** | `Dockerfile.embedded`; `ldd` reports non-dynamic; plugin active |
| Real UI is included | **PASS** | `/` serves the built Bifrost UI |
| Multiple custom provider instances with the same base type work independently | **PASS** | A/B paths and distinct credentials |
| Each instance uses exactly one key | **PASS** | `config.stub.example.json` |
| Go can select the instance unambiguously | **PASS** | Deployment identity selects A or B |
| No shared key pool between instances | **PASS** | Distinct auth headers; no cross-instance calls |
| No hidden retry after 401/402/403/429/500/timeout/stream error | **PASS** | Error matrix: one upstream call each |
| Cross-provider fallback disabled for managed requests | **PASS** | Fallback request reaches only instance A; upstream saw `fallbacks: null` |
| Decision reuse semantics defined | **PASS** | The decision is consumed by the Controller before the dispatch: the replay of a decision is refused and the provider is called exactly once, the concurrent dispatches of one decision have exactly one winner, and an ambiguous consumption is refused without a provider call |
| Remaining CommandCode compatibility tests | **PASS with baseline reuse** | Parallel tools, split stream args, long request, timeout, cancellation and real partial-stream failure passed; real 429 uses the existing baseline fixture |
| Full Codex CLI -> Codex Router -> Bifrost -> CommandCode E2E | **PASS** | Codex CLI exited 0 and received `PONG`; one Controller decision and consumption, one provider call, one `SUCCESS/complete` usage row, and a refused replay with no additional provider call |
| Performance and graceful shutdown | **PASS for the local double, PASS for the drain on the real provider** | 291.5 req/s at concurrency 20, zero errors; active stream drained on SIGTERM with exit 0. Against the published image and the real provider the drain also passed: the client received the whole stream and the container exited 0 |
| Tested immutable image digests | **PASS** | The publication workflow builds the image from the pinned upstream commit, publishes it with provenance and an SBOM, pulls it by its digest and proves that the tag and the digest name the same image. The digest is recorded in `docs/fixtures/bifrost/image-publish.json` and pinned in `deploy/bifrost-image.env`. The earlier local builds remain the evidence of the E2E runs: `sha256:a7f1facf199b1090554d5c5d71b43df56016be0eeb438ac88ffd2acd104df167` ran the passing full E2E, `sha256:a75a6f99a96e383a4df9d896cb15389a096b355b5f3435ccfb33e85e3ecbe9f6` is the stream-lifecycle build |
| Go owns usage, budgets, quota and registry | **PASS for single-writer** | One writer per request path: the Go agent writes the direct agent path, the Bifrost reporter writes the Codex Router path; Bifrost content logging is disabled |
| Gateway usage reporting for Codex Router traffic | **PASS** | One event per attempt with `request_id + attempt`; real Controller row; error/stream outcomes; duplicate conflict adds no row. The delivery is durable (#182): the event is written into a spool on a volume before it is delivered, the backlog survives the restart of the gateway and of the Controller, and a bounded spool refuses an event and says so |
| The gateway image is published, immutable and pullable by its digest (#180) | **PASS** | `.github/workflows/bifrost-image.yml`: one build, provenance and SBOM, the local image is dropped and the **published** image is pulled back by its digest, the end-to-end test runs against that pulled image, the digest is pinned in `deploy/bifrost-image.env` and in the overlay. The publication runs only on `main`; a pull request and a feature branch publish nothing |
| The published image is a working gateway (#180) | **PASS** | `deploy/bifrost-spike/e2e-published.py` runs the image the way a deployment runs it: the generated configuration, the plugin, the virtual key, a decision of the Controller and the provider double. The proof covers the stream, the burst of concurrent requests and the bounded shutdown as well, and the summary of the report is compared with the committed fixture `docs/fixtures/bifrost/e2e-image-summary.json`. The report of the run against the local build of the source of this branch is `docs/fixtures/bifrost/e2e-image-report.json` (111 checks, all true). The supported dispatch identity is matched across provider, admission and usage, so the aggregate dispatch count is not presented as per-request correlation by itself. The run also proves the recovery of the spool: the Controller refuses the usage, the event stays on the volume, the gateway restarts, the Controller accepts it and the event is delivered exactly once. The workflow runs the same proof against the published digest and records its report as the artifact of the run |
| The gateway is compared with the LiteLLM baseline on the same workload (#181) | **manual observation** | `docs/fixtures/bifrost/benchmark-report.json` is the report of a manual run of **2026-12-12**: the same workload, the same provider, the same credentials and the same paid model (`commandcode/deepseek/deepseek-v4.1-flash`) through both gateways, against the published Bifrost digest `sha256:eb0768e27ac2b56d947b9f5400fe661ed4c39315fdbd12ae83511ee4621cd109` and the pinned LiteLLM digest. Every planned request answered `200` (128 through Bifrost, 126 through LiteLLM), no incomplete workload, the drain of a stream in flight passed (the client received the whole answer, the container exited `0`), one usage row per attempt (129 rows for 129 attempts, 127 `SUCCESS` and 2 `CANCELLED`), the decision lookup at p95 5.96 ms (concurrency 1) and 50.24 ms (concurrency 50), 235.3 MiB and 13.15 % CPU for Bifrost against 749.8 MiB and 21.44 % for the baseline. The end-to-end latency is the latency of the provider, and it is read as such: at the concurrency 50 the p95 of Bifrost is 10.6 s against 4.9 s of the baseline, which is the price of the managed path. The runs against the spent free tier are on record and are a NO-GO with the provider as the blocker: `docs/fixtures/bifrost/benchmark-report-free-tier-no-go.json` and `docs/fixtures/bifrost/benchmark-report-free-tier-run.json`. The run against the local build of the tree of this branch is `docs/fixtures/bifrost/benchmark-report-local-build-run.json`. The harness counts every planned request and fails an incomplete workload; the percentile is nearest-rank. **This row is an observation and not a gate**: the harness needs a credential of the provider and spends the quota of the account, so no workflow runs it and only one manual run reproduces it. The cancellation of a client is measured on the side of the provider as well, and *that* proof is in CI: `deploy/bifrost-spike/check-image.sh` runs `deploy/bifrost-bench/cancel-check.sh` itself, and the report is compared with the committed fixture `docs/fixtures/bifrost/cancellation-summary.json` |
| The image proves the stream, the cancellation and the shutdown (#197) | **PASS** | `deploy/bifrost-spike/check-image.sh` is the single entry point of the proof of the image and it runs `deploy/bifrost-bench/cancel-check.sh` itself: named load streams are held at the provider barrier while the caller goes away before the first event or after a complete `data:` event. The cancelled request has exactly one provider call, its own opened-then-disconnected stream lifecycle and exactly one `CANCELLED` usage event; every load client then completes and its provider stream finishes. The image proof (`deploy/bifrost-spike/e2e-published.py`) adds the streaming case (the answer reaches the client event by event and the terminal event is delivered), the shutdown case (SIGTERM, the container exits inside the grace period, the stream in flight is drained or ends cleanly and the undelivered events survive on the volume and are delivered after the restart) and the concurrency case. The workflow runs the proof on the built image and on the published digest, publishes the reports as the artifacts of the run and compares them with the committed fixtures `docs/fixtures/bifrost/e2e-image-summary.json` and `docs/fixtures/bifrost/cancellation-summary.json` |
| The concurrent managed requests keep their own identity (#199) | **PASS** | The burst of the image proof: eight concurrent managed requests in two rounds, every request with its own decision, produce exactly sixteen provider calls, sixteen usage events, sixteen admissions and sixteen distinct `(request_id, attempt)` identities; the foreign, the already consumed and the mismatched decision are refused with zero provider calls and no usage event, and the cancellation of one request of the burst does not change the outcome of the others. The report names the counts and holds no prompt, no answer of the provider and no credential |
| The overlay of the deployment is proved in CI (#198) | **PASS** | `deploy/bifrost-rollout/overlay-check.py` brings the real overlay up on a fresh compose project with the upstream double as the provider, without a credential of a provider and without `deploy/.env`: the gateway and the Controller are healthy, the spool is healthy and empty, a request without the virtual key is refused with zero provider calls from the host and from a second container of the network, a managed request is dispatched once and produces exactly one usage event, the spool drains, every published service port is loopback-only in both the resolved Compose configuration and Docker runtime bindings, and the rollback (stop the gateway) leaves the baseline answering, the Controller healthy and the records of the spool on the volume, recovered by identity and delivered exactly once after the restart. The committed fixture is `docs/fixtures/bifrost/overlay-summary.json`. The virtual key is the authentication boundary; the loopback binding and the Compose network are not, and the runbook says so |
| The gateway runs next to the Controller in a production overlay (#182) | **BLOCKED for production, PASS for the overlay itself** | `deploy/compose.bifrost.override.yaml`: the image pinned by digest, the configuration mounted read-only, the loopback only, the virtual key, the dependency on a healthy Controller, the aggregated spool health in the health check, the grace period for the streams in flight. The overlay changes no routing mode and no traffic. The production acceptance waits for the released hook (#179) and the final end-to-end (#166) |
| The usage spool survives a crash, a restart and a refusal of the Controller (#182) | **PASS** | `deploy/bifrost-spike/embedded/quota_decision`: one event per `(request_id, attempt)`, `fsync` of the file and of the directory before the rename, the removal of the file before the counters, the bound that counts the difference of a rewrite, the recovery that ignores the temp files and quarantines a damaged file, the dead letter that keeps the only copy of a refused event, the aggregated `healthy` field of the status file. The tests of the hook cover the attempts apart, the recovery of both attempts, the delivery of both attempts, the broken filesystem and the dead letter |
| The canary is a test with a verdict, not only a collector (#182) | **manual observation** | `deploy/bifrost-rollout/canary-rollback.sh` and `report.py`: every acceptance condition is checked explicitly (401 without the virtual key, the managed dispatch reaches the provider, exactly one usage row for the decision of the canary with the attempt `1`, an empty and healthy spool, the gateway gone after the stop, LiteLLM and the Controller still answering, the spool on the volume after the rollback), and the script ends with a non-zero exit code when a condition fails. The script needs the keys of the deployment in `deploy/.env` and a credential of the provider, so **no workflow runs it**: the row is an observation of a manual run and not a CI gate |
| The canary and the rollback are demonstrated, not only described (#182) | **manual observation** | `deploy/bifrost-rollout/canary-rollback.sh` and `docs/fixtures/bifrost/canary-rollback-report.json`, the report of the manual run of **2026-12-12** against the image `quota-router-bifrost:fix-187` (the report names its image; its `digest` field is empty, so that run is **not** evidence of a published digest): the real overlay comes up, the request without the virtual key is refused with `401`, the managed request reaches the provider and its usage event lands in the Controller (exactly one row for the decision of the canary, the attempt `1`, the spool empty and healthy), the stop of the gateway costs one command and leaves the Controller, LiteLLM and the spool untouched. The report carries a verdict (`status`, `verdict`, `failed_conditions`) and the script exits non-zero when a condition fails. The provider refuses the managed request with `429` (the free tier of the account is spent), so the attempt is recorded as a refusal of the provider, not as a fault of the gateway. The answers of the canary are a closed list: the managed request counts only when it is `served` or `refused_by_the_provider`, and the baseline of LiteLLM only when its answer is `served`, `refused_by_the_provider` or `refused_by_the_routing_contract` (the alias slice plugin of issue #146 refuses a request whose published decision names the instance of the gateway instead of a deployment of LiteLLM). Every other answer - an authentication error, an unknown model, a server error of the proxy - is a NO-GO. The demonstration also found a real fault of the overlay: with `read_only: true` and without a writable `/tmp` the gateway does not start at all (the migration of the config store needs a temporary file). The overlay now mounts a bounded `tmpfs` on `/tmp`, and the test of the overlay asserts it. The **deterministic** proof of the same rollback is in CI and is a gate: `deploy/bifrost-rollout/overlay-check.py` brings the real overlay up, refuses a request without the virtual key with zero provider calls, dispatches a managed request once, stops the gateway and checks that the baseline answers and that the spool survives, and its report is compared with the committed fixture `docs/fixtures/bifrost/overlay-summary.json` |
| The gateway configuration is generated, not a second registry | **PASS** | `cmd/bifrost-config` projects the catalogue; `--check` compares the committed file with the projection and the CI runs it |
| Every provider of the catalogue has its own conformance, and a success of one does not establish the other (#195) | **PASS** | `deploy/bifrost-conformance/conformance.py` gives every instance of the catalogue its own upstream double, with its own path and its own credential, and proves per provider: the dispatch, the upstream path and model, the key of the account, the absence of a fallback, the admission, the usage identity, the stream and the terminal event, the tool call, the request the provider does not serve, and the refusal of a missing, a foreign and a consumed decision. The report is compared with the committed fixture `docs/fixtures/bifrost/conformance-summary.json`. The matrix is in [docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md) |
| The managed path of a request is proved end to end, and the release has a verdict (#166) | **PASS for the path and the published image, BLOCKED for the release** | `deploy/bifrost-e2e/managed-path.py` runs the reference hook, the real Controller, the image of the run and a double of the provider, with six concurrent dispatches over four sessions (two of them the turns of one session), and proves that every dispatch carries its own decision, reaches the deployment of the decision with the key of the account, is accounted once, and cannot be replayed, exchanged or bypassed. A second pair of dispatches proves the cancellation of the managed path: the caller of one dispatch walks away in the middle of the answer, the gateway closes the upstream request it owns, the dispatch of another session is served and completes at the provider, and the two are accounted apart. A cycle of two turns proves the tool continuation: the answer of the provider carries the tool call, the next turn sends the history - the tool call and its result - back to the provider, the identity of the tool call arrives unchanged and the two turns are accounted apart. The Responses surface is refused without a decision as well, and a dispatch over it carries its own decision, reaches the Responses path of the deployment and is accounted once, so it is not a way around the decision. The report is compared with the committed fixture `docs/fixtures/bifrost/managed-path-summary.json`. The **release** is blocked on one gate: the upstream hook is not released (#186). The published digest `sha256:6db00cc0ea3016de15a77e7866c0d0b82188045fbf34d9dd2d63f9d53f76d4af` carries the current plugin and the publish job re-proved the managed path against that digest. The verdict, criterion by criterion, is in [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md) |
| ADR has GO with constraints, rollout and rollback | **PASS** | This ADR |
| No production Compose, credentials, default routing mode or traffic changed | **PASS** | The overlay is a file, not an applied change: the running deployment is untouched, the routing mode stays manual and the credentials stay outside the repository |

## What this ADR does not prove

- Upstream adoption of the reference Codex Router dynamic hook. The hook itself
  is proven in the pinned checkout; the patch is not yet a released upstream
  API.
- The real `429` of the compatibility matrix was not re-triggered; the matrix
  uses the existing LiteLLM baseline fixture. The real rate limit was seen in
  the benchmark of #181 against the free tier, where both gateways got `429`
  from the provider.
- The capacity of the gateways themselves. The measurement against the real
  provider is recorded on a paid tier, but the provider answers the same
  prompt in seconds, so the end-to-end latency is the latency of the provider
  and what the run proves about the gateways is their overhead, their memory,
  their CPU and their accounting - not the throughput they can sustain.
- A rollout on the free tier of the provider: the free tier of the account is
  spent, so the free model is not a deployment candidate of this ADR.
- A published image that a third party can trust without reading the workflow.
  The provenance and the SBOM are attached to the image in the registry, but
  the signing of the image is not part of the publication.
- A supported upstream Bifrost embedded-hook API (the current spike uses a small
  build-time patch).
- A combined deployment where both the Go agent and the gateway report for the same attempt. The single-writer rule keeps the two paths disjoint.
- A gateway that is the only source of the quota truth. The Controller stays
  the owner of the quota truth; the spool of the gateway only carries the
  events to it, and a full spool refuses an event instead of pretending to
  have delivered it.
- The Bifrost configuration of a deployment that carries a provider the
  catalogue does not know. The generator refuses an entry it cannot project,
  so an operator cannot add a provider to the gateway alone.
- The released Codex Router hook (#179) and the final end-to-end against the
  release artifacts (#166). Until they are done, the production acceptance of
  #182 is **BLOCKED** and the overlay stays opt-in.

These are rollout gates, not reasons to return to the earlier NO-GO. The
architecture is viable; the remaining work is integration proof and operational
hardening.
