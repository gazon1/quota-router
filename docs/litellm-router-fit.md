# LiteLLM v1.110.0 Router fit gate

Issue: [gazon1/quota-router#135](https://github.com/gazon1/quota-router/issues/135)
Date checked: **2026-12-07**
Pinned image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is an architecture and compatibility gate, not a migration. No production
Compose file, credential, database, Redis, proxy callback or runtime dependency
changes. Every probe below starts from a temporary config against the pinned
image.

Reproduce:

```sh
sh deploy/litellm-fit/run-fit.sh
```

The probe writes `docs/fixtures/litellm-fit/probe-report.json`. It uses a
deterministic local OpenAI-shaped double and needs no provider key.

## Verdict

**NO-GO for moving the deterministic subscription-aware selector out of the Go
Controller in v1.110.0.** The public routing-plugin surface exists, imports on
this image, runs before selection for ordinary Chat Completions aliases, and can
only *narrow* candidates. That is not enough to preserve the current contract:

- it cannot consume the Controller's quota/health snapshot without adding state
  and a second selector inside the proxy;
- it does not carry the Controller's route-lease and explanation contract;
- proxy-native retries/fallbacks, including the implicit priority-group
  failover seen with inference retries at zero,
  can turn an undecided failure into a different route;
- proxy-native cooldowns can hide the original authentication/rate-limit cause;
- the native routing surface does not expose the Controller's stable reason
  codes or per-candidate audit.

**GO for a narrower phase:** keep the Controller as the owner of quota, health,
lease and deterministic selection for now. The only safe LiteLLM-owned pieces
are transport and the already-measured usage callback. Do not enable inference
retries, cross-model fallbacks, cooldowns or DB-backed model management for
agent traffic.

## Exact image and surfaces checked

| Check | Result |
|---|---|
| Tag and digest | `v1.110.0` resolved to `sha256:4295b064…b883c3`; probe exits if the image differs |
| Version header | `x-litellm-version: 1.110.0` on a successful Chat Completions call |
| Endpoint used by this deployment | `POST /v1/chat/completions` |
| Request path | Python host for Chat Completions; the Rust core is the router, and the Python host is the only place the public plugin API runs |
| Public plugin import | `router_settings.plugins: ["module.instance"]` resolves a file next to `/app/config.yaml`; v1.110.0 requires an async `run(context)` |
| Public plugin reach for an ordinary alias | Invoked before deployment selection for `model: fit/fast`; the probe recorded the real candidate `openai/fit-upstream` and session metadata |
| Candidate mutation | `RoutingContext.candidate_models` is a list of `litellm_params.model` values; the probe emptied it and got `500 No deployments left after routing-plugin filtering`, with 0 upstream calls |
| Prompt/metadata exposure | `raw_messages`, `structured_messages` and `metadata` are exposed to the plugin; a production plugin would have to avoid reading or copying them |
| Plugin with session metadata | `metadata.session_id` reached the plugin; serializing all proxy metadata failed on the non-JSON `UserAPIKeyAuth`, so a plugin must read only named keys. Native session affinity alongside the plugin remains unproven |

The ordinary-alias plugin probe is part of the committed
`probe-report.json`. The failure matrix below deliberately runs without a plugin
so its failure semantics are those of the production config.

The plugin probe used this temporary config and plugin:

```yaml
router_settings:
  plugins: ["fitmod.plugin"]
```

```python
from litellm.types.router import RoutingContext
import json
from pathlib import Path

class FitPlugin:
    async def run(self, context: RoutingContext) -> RoutingContext:
        metadata = context.metadata
        record = {
            "candidates": list(context.candidate_models),
            "session_id": metadata.get("session_id") if isinstance(metadata, dict) else None,
            "filter_all": bool(metadata.get("filter_all")) if isinstance(metadata, dict) else False,
        }
        Path("/fit-out/seen.json").write_text(json.dumps(record), encoding="utf-8")
        if record["filter_all"]:
            context.candidate_models = []
        return context

plugin = FitPlugin()
```

The module was mounted next to `/app/config.yaml`. A normal request answered
`200`; a request with `metadata.filter_all` answered `500` and made no upstream
call. This proves invocation, restriction and fail-closed behavior, not parity.

The plugin import is a **supported public interface in this release**, not an
internal monkey-patch. The important limit is not importability: the hook can
filter deployments but cannot create deployments, choose a header value, write
the Controller's decision record or own its route lease.

`complexity_router_config.plugins` is a second, narrower placement for
complexity-router marker models. It is not required for ordinary aliases here,
because `router_settings.plugins` was exercised on `fit/fast`.

## Failure semantics measured on the pinned image

The probe uses `disable_cooldowns: true`, `num_retries: 0`, a 1 s timeout and
one deployment unless the case says otherwise. Every case records the upstream
call count; a non-zero call is a dispatched request even when the caller sees a
failure.

| Case | Proxy result | Upstream calls | Retried / fell back |
|---|---|---|---|
| Provider `401` | `401 authentication_error` | 1 | no |
| Provider `403` | `403 permission_error` | 1 | no |
| Generic `429` | `429 throttling_error` | 1 | no |
| MiniMax `429` business code `2056` | `429 throttling_error`; code remains only in the message | 1 | no |
| Provider `503` | `503 internal_server_error` | 1 | no |
| Timeout | `408 invalid_request_error`, message names the timeout | 1 | no |
| Invalid model alias | `400` | 0 | no |
| Truncated non-stream response | `500 internal_server_error` | 1 | no |
| Stream fails after content | `200` SSE: chunks, then an SSE `error`, then `[DONE]` | 1 | no |
| Stream fails after a tool-call chunk | `200` SSE: chunks, then an SSE `error`, then `[DONE]` | 1 | no |

The `2056` business code is not classified separately: the pinned callback's
`error_class` is generic `RateLimitError` and the normalized usage class is
`rate_limited`. Keeping the event generic is correct; inferring quota from a
429, or parsing free-form error text, is not.

The partial stream is especially important: the HTTP status is already `200`
when the failure arrives. A retry/fallback policy that decides on status alone
cannot tell a first-chunk failure from a complete answer, and a fallback after
content/tool output would replay work the caller already saw.

## Cooldown and fallback behaviour

Measured with two priority deployments (`fit-a` primary, `fit-b` backup):

| Configuration | Observation |
|---|---|
| `disable_cooldowns: true`, `num_retries: 0` | three `401`s stay three `401`s; the original auth cause is preserved |
| `disable_cooldowns: false`, one deployment | first call `401`, next call `429 all_deployments_in_cooldown`; the auth cause is hidden |
| `disable_cooldowns: false`, two priority deployments, `num_retries: 0` | primary `429`, proxy's own priority failover answers from backup; the client saw a `200`, not the `429` |

The last row is the safety break: even with inference retries at zero, a 429 in
a priority group moved the same request to another deployment. That is a model
switch outside the agent's safe turn boundary. Do not enable priority failover
or fallbacks for dispatched agent turns merely for availability.

`Retry-After: 1` participates in cooldown duration. The probe's first response
is the fallback answer, so it records that a fallback happened rather than
pretending the caller saw the upstream 429. A one-deployment alias with
cooldowns enabled risks temporarily making the only deployment unavailable;
without an actionable recovery path this is not an acceptable default.

## Responsibility fit/gap

| Controller responsibility | Native LiteLLM equivalent | Can consume required state without a custom callback/second selector? | Preserves current semantics and auditability? | Recommended owner |
|---|---|---|---|---|
| Subscription quota polling and freshness/UNKNOWN semantics | no provider-subscription quota model | no | no | Controller (later in-process quota module) |
| Independent provider health and cooldown observations | cooldown, background health checks | only as proxy-local deployment health, not the Controller's reason vocabulary or quota proof | no | Controller |
| Enabled/capability/task/schedule hard filters | deployment availability, tags, context/parameter checks | partially; task/capability/schedule policy is not native | no | Controller |
| Quota/reserve hard filter | no subscription-quota filter | no | no | Controller |
| Explicit UNKNOWN-quota opt-in | no | no | no | Controller |
| Session affinity/route leases | `optional_pre_call_checks: ["session_affinity"]` with a cache | needs a cache and does not share the Controller's lease/audit table; no DB-free cross-process durability | no | Controller |
| Provider/model priority | `routing_groups` priority and deployment `order` | yes, for deployment selection within a group | partially; no Controller reason codes | LiteLLM only after parity for static order |
| Performance preference/hysteresis | native latency/cost strategies | no equivalent to the Controller's tie-only hysteresis and evidence rules | no | Controller |
| Manual override | request model + tag/deployment pinning | not the same validation/refusal contract | no | Controller |
| Deterministic decision, explanations, audit | logging/routing decision metadata | no stable Controller reason codes or candidate audit | no | Controller |
| Streaming transport | native | yes | yes | LiteLLM |
| Usage callback | callback shim | yes, already measured | mostly; business code stays generic | LiteLLM + Controller |
| Model management UI | DB-backed model management | requires PostgreSQL; not this stateless deployment | out of scope | neither now |

## In-process plugin feasibility

The public `RoutingPlugin` API can be imported from `router_settings.plugins`
and runs for `POST /v1/chat/completions` on ordinary aliases. A probe plugin that
raises proves it is on that path. A probe that returned the context unchanged
served the request; a candidate list narrowed to empty is a hard failure, not a
default-model escape.

That is a useful extension point for a future #137 spike, but it does not prove
#138. To port the Controller policy, the plugin would need an immutable snapshot
of quota, health, catalogue and lease state; a place to perform atomic lease
updates; bounded decision explanations; and parity with every Go selector test.
Those are new subsystems inside the proxy, not a LiteLLM feature already
present on the pinned image. #137 should test that specific design, including
concurrency, process restart and the `session_affinity` interaction, before
#138 moves policy.

## Config keys accepted by v1.110.0

The probe started a temporary proxy with all of these together and served a
request successfully:

- `disable_cooldowns`, `num_retries`, `retry_policy`, `allowed_fails`,
  `allowed_fails_policy`, `cooldown_time`, `fallbacks` in `router_settings`;
- `health_check_interval` and `health_check_concurrency` in `general_settings`.

Acceptance is not endorsement. The production config continues to set only
`disable_cooldowns: true` and `num_retries: 0`.

## Minimal ownership split and phased recommendation

1. **Now:** Controller remains the source of truth for subscription quota,
   health, candidate filtering, leases, explanations and audit. LiteLLM stays
   transport plus the usage callback. Keep `disable_cooldowns: true`,
   `num_retries: 0`, no fallbacks, no mid-stream continuation and no DB.
2. **Before #137:** build the supported routing-plugin proof only in a temporary
   proxy config: invocation on every endpoint/alias used, empty-candidate
   fail-closed, filter state not read from I/O, and cancellation/restart tests.
3. **Before #138:** port the selector only if #137 proves a versioned, atomic
   snapshot and lease API. Run the existing Go selector corpus against the
   Python implementation. No cross-model fallback or mid-stream migration.
4. **After parity and soak:** remove Controller code only in a separate cleanup
   issue. Keep a rollback to the current Controller-selected alias path.

## Code removable only after parity

No code is removed by this issue. The candidates for later removal, for #141
and only after #137/#138 parity evidence, are the Go selector candidate ranking
and explanation machinery, session affinity persistence, and the Controller's
route HTTP surface. Quota polling, snapshots and health observations remain
required regardless of owner. The LiteLLM native priority/order feature can
replace only the static deployment order, not the full Controller selector.

## Non-findings and boundaries

- Local usage and LiteLLM spend are not subscription quota. Nothing here uses
  them as one.
- MiniMax quota remains sourced only from the documented Token Plan quota
  endpoint; Command Code quota remains UNKNOWN.
- No provider key, prompt, arbitrary provider error body or credential enters
  the committed report.
- No campaign for DB-backed model management: `STORE_MODEL_IN_DB=True` needs
  PostgreSQL and introduces a second source of truth for aliases.
