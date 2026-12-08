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

## Verdict: PARTIAL

The architecture is feasible for quota eligibility and candidate selection, but
the evidence is not sufficient to remove Go's durable lease and audit ownership.

Proven on the pinned image:

- the public plugin runs for an ordinary alias and sees real deployment candidates;
- a background cache reads the Go snapshot, so the request path has no Go or
  disk I/O; diagnostics are written outside the snapshot lock;
- the plugin makes the quota decision itself and narrows candidates;
- UNKNOWN, stale, corrupt and unavailable state fail closed with no upstream call;
- fallback runs the plugin again and cannot bypass the quota filter;
- partial content/tool streams surface an SSE error after delivered chunks;
- concurrent requests saw one immutable cached version;
- exact mode narrows to one candidate and one fixture matches the Go quota
  reference decision;
- a same-epoch version rollback and a same-version content change both fail
  closed, and a new producer epoch may restart version numbering;
- a producer replaying an older version while the number is still accepted
  makes the cache unhealthy; requests fail closed until a newer version arrives;
- a connection reset before any response is surfaced as a provider `500` with
  exactly one upstream attempt.

Not proven:

- LiteLLM session affinity is not an equivalent durable route lease: quota
  transition, restart and multi-instance persistence were not shown;
- fail-closed errors are generic `500` routing-plugin errors, not an actionable
  controller vocabulary;
- parity covers only the quota filter, priority and reserve rule, not the full
  Go selector corpus (the Go side is still a fixture selector, not the
  production `routing.v1` selector);
- full selector parity (affinity, performance hysteresis, overrides, manual and
  shadow mode) was not tested.
- plugin lifecycle under a LiteLLM reload has no supported public hook here;
  module-level imports and duplicate cache threads are recorded, not solved;
- routing mode and task class are server-owned environment inputs in this
  spike, not a proven production way to classify an individual request.

The questions this gate left open were answered by the later spike
[ADR: in-process route selection](./litellm-inprocess-routing-adr.md)
([#137](https://github.com/gazon1/quota-router/issues/137)): the native
session affinity conflicts with a filtering plugin, a request that names a
deployment bypasses the plugin's decision, and the durable lease of #19 does
not survive a process restart.

The public extension points were compared later, on the same digest, by
[ADR: the public extension points](./litellm-extension-comparison-adr.md)
([#144](https://github.com/gazon1/quota-router/issues/144)): a custom routing
strategy cannot be configured through a public surface, and the only
candidate that makes the route-level choice inside the Proxy serves the
requests that bypass it. The verdict is KEEP RoutingPlugin.

Keep the Controller as the durable lease/audit owner for now. Do not enable
inference retries, cross-model fallbacks, cooldowns or DB-backed model
management for agent traffic.

The three decisions are separate:

| Area | Verdict | Basis |
|---|---|---|
| Quota eligibility through the public plugin | **GO** | ordinary alias, real candidates, reserve parity, fail closed |
| Python selector as the full Go replacement | **NO-GO for now** | one parity fixture and the reserve rule are not the full selector corpus |
| Durable route lease and audit | **NO-GO for now** | in-memory affinity is not SQLite lease semantics; restart/multi-instance unproven |

## Exact image and surfaces checked

| Check | Result |
|---|---|
| Tag and digest | `v1.110.0` resolved to `sha256:4295b064…b883c3`; probe exits if the image differs |
| Version header | `x-litellm-version: 1.110.0` on a successful Chat Completions call |
| Endpoint used by this deployment | `POST /v1/chat/completions` |
| Request path | Python host for Chat Completions; the Rust core is the router, and the Python host is the only place the public plugin API runs |
| Public plugin import | `router_settings.plugins: ["module.instance"]` resolves a file next to `/app/config.yaml`; v1.110.0 requires an async `run(context)` |
| Public plugin reach for an ordinary alias | Invoked before deployment selection for `model: fit/pool`; the probe recorded real `openai/fit-upstream-*` candidates and session metadata |
| Candidate mutation | `RoutingContext.candidate_models` is a list of `litellm_params.model` values; an empty list gives `500 No deployments left after routing-plugin filtering`, with 0 upstream calls |
| Prompt/metadata exposure | `raw_messages`, `structured_messages` and `metadata` are exposed to the plugin; a production plugin would have to avoid reading or copying them |
| Plugin with session metadata | `metadata.session_id` reaches the plugin, but this spike takes routing mode and task class from server-owned environment inputs and does not read client metadata. Serializing all proxy metadata failed on the non-JSON `UserAPIKeyAuth`, so any future reader must read only named keys. Native session affinity alongside the plugin remains unproven |
| Poller outage | A fresh cached snapshot is not used after the refresh fails; the request fails closed immediately. This is stricter than serving last-known-good until TTL expiry |
| Plugin lifecycle | One module import and one cache instance; `close()` is registered with `atexit`. The pinned Proxy exposes no public reload hook in this probe, so reload duplication is not claimed solved |
| Request immutability | Provider double received identical `messages` and `tools`; streaming stayed off. Proxy metadata is not forwarded by this provider adapter, so the check is limited to the payload the provider sees |

The quota matrix also runs 20 snapshot versions against concurrent requests. A
decision is accepted only when it names one version and its chosen deployment
matches that full snapshot; stale or empty snapshots fail closed. The report
records `published_versions` and whether enough versioned decisions were
observed to prove no mixed versions; it does not claim every published version
was observed. No request saw a mixture of two versions.

Reserve is part of both implementations. The parity fixture compares the full
eligible set for `routine`, `coding` and `reasoning`: both implementations leave
`a` eligible for routine and exclude its reserved 8% window for coding and
reasoning. The plugin does not outsource this rule to LiteLLM's pool selector.
Each task class runs in its own proxy with `FIT_TASK_CLASS` set by the harness;
the request cannot choose a different class through metadata.

The ordinary-alias plugin probe and the quota-policy matrix are part of the
committed `probe-report.json`. The failure matrix below deliberately runs without
a plugin so its failure semantics are those of the production config. The
plugin probe does not enable `session_affinity`: a Routing Plugin replaces the
shortcut affinity path, so pairing them would not prove lease behaviour.

The quota-policy probe uses this temporary config. The plugin lives in
`deploy/litellm-fit/plugin/fit_plugin.py`; the pure validation and eligibility
functions live in `deploy/litellm-fit/plugin/quota_policy.py` and are unit
tested without Docker by `deploy/litellm-fit/test_quota_policy.py`:

```yaml
router_settings:
  plugins: ["fit_plugin.plugin"]
  num_retries: 0
  disable_cooldowns: true
```

```python
async def run(self, context: RoutingContext) -> RoutingContext:
    snapshot = self.cache.current()      # in-memory; no request-path I/O
    eligible = quota_policy.eligible(snapshot, context.candidate_models, TASK_CLASS)
    context.candidate_models = eligible[:1] if POLICY_MODE == "exact" else eligible
    return context
```

`POLICY_MODE` and `TASK_CLASS` are server-owned environment inputs. The cache is
filled by a background thread before requests. The request path performs no Go
call, no disk read and holds the snapshot lock only to read one immutable
snapshot. `probe.py` mounts every `plugin/*.py` file next to the Proxy config;
nothing is written into `probe.py` as a string.

The snapshot contract is `producer_epoch + version + content`. The plugin
recomputes a canonical hash from the parsed fields and uses that identity; the
producer's own `content_hash` field is advisory and is never trusted for
same-version conflict detection. Within one epoch, a lower version or a changed
payload under the same version makes the cache unhealthy and requests fail
closed, even if the producer reuses its old hash. A new epoch is allowed to
restart version numbering, which is what a producer restart does. Once an epoch
is replaced it is retired: a later snapshot carrying a retired epoch is treated
as a stale-instance replay and fails closed. This assumes a single writer per
epoch; multiple producers would need a fencing token rather than an epoch alone.

The snapshot schema is strict: unknown top-level fields, unknown account fields
and unknown quota-window names are rejected, so a contract change cannot pass
silently.

`probe.py` stores only a stable report: volatile headers, timestamps, elapsed
times and stub call traces are stripped, so re-running the probe diffs only on
behaviour changes. Full traces stay in the temporary run directory.

The plugin import is a **supported public interface in this release**, not an
internal monkey-patch. The important limit is not importability: the hook can
filter deployments but cannot create deployments, choose a header value, write
the Controller's decision record or own its route lease.

`complexity_router_config.plugins` is a second, narrower placement for
complexity-router marker models. It is not required for ordinary aliases here,
because `router_settings.plugins` was exercised on the ordinary `fit/pool` alias.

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
| Connection reset before response | `500 internal_server_error` naming a connection error | 1 | no |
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

The current evidence is therefore split by area: quota eligibility is **GO**,
the Python selector is **NO-GO for now** because only the quota/priority/reserve
fixture has been compared, and durable leases/audit are **NO-GO for now**.

## Config keys accepted by v1.110.0

The probe started a temporary proxy with all of these together and served a
request successfully:

- `disable_cooldowns`, `num_retries`, `retry_policy`, `allowed_fails`,
  `allowed_fails_policy`, `cooldown_time`, `fallbacks` in `router_settings`;
- `health_check_interval` and `health_check_concurrency` in `general_settings`.

Acceptance is not endorsement. The production config continues to set only
`disable_cooldowns: true` and `num_retries: 0`.

## Ownership split and next step

1. **Now:** Controller remains the source of truth for subscription quota,
   health, candidate filtering, leases, explanations and audit. LiteLLM stays
   transport plus the usage callback. Keep `disable_cooldowns: true`,
   `num_retries: 0`, no fallbacks, no mid-stream continuation and no DB.
2. **After this gate:** keep the durable lease in Go. A migration PR may move
   only quota eligibility and selector parity into the plugin after the full Go
   selector corpus, restart and snapshot-update tests pass.
3. **Before production:** define a bounded plugin error vocabulary and prove
   fallback/stream/tool-call safety with multiple candidates.
4. **After parity and soak:** remove Controller code in a separate cleanup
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
