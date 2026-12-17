# quota-router

Minimal Go quota controller bootstrap.

## Prerequisites

- Go **1.24** or newer to build (`go.mod` says `go 1.24.0`, toolchain
  `go1.27.5`).
- Docker Engine **28.0.0** or newer with Compose v2 for the deployment. On an
  older Engine a port published to `127.0.0.1` can still be reached from the
  LAN — see [docs/deployment.md](./docs/deployment.md#prerequisites).
- A LiteLLM proxy and at least one provider credential for a deployment that
  routes traffic. A fresh checkout builds and runs without either: the
  controller starts on defaults with no provider configured.

The **target managed gateway is Bifrost**, and LiteLLM is the **baseline and
the rollback target**. The base Compose file still runs LiteLLM beside the
controller; the Bifrost gateway is an **opt-in overlay** that adds one
service ([docs/bifrost-rollout.md](./docs/bifrost-rollout.md)). The
controller owns the route, the quota, the freshness, the budgets, the leases
and the audit; the gateway executes the decision the controller made and is
not a second routing or quota owner. Nothing in this repository turns the
Bifrost traffic on by itself: the routing mode is `manual` in a fresh
install, and the activation gates are in
[docs/bifrost-activation.md](./docs/bifrost-activation.md).

## Build

```sh
go build ./cmd/quota-controller
```

## Run

```sh
go run ./cmd/quota-controller
```

The server listens on `:8080` by default and exposes:

| Route | Auth | Purpose |
|---|---|---|
| `GET /health` | none | Liveness, `{"status":"ok"}` |
| `GET /v1/alias/decisions/{id}?session_id=...` | `QUOTA_ROUTER_AUTH__TOKEN` | Request-scoped alias decision for the LiteLLM alias-slice plugin; bound to the session. See [docs/litellm-alias-slice-handoff.md](./docs/litellm-alias-slice-handoff.md) |
| `POST /v1/alias/decisions/{id}/consume` | `QUOTA_ROUTER_AUTH__TOKEN` | Consume one request-scoped decision for one dispatch; the decision is used once. See [docs/litellm-alias-slice-handoff.md](./docs/litellm-alias-slice-handoff.md) |
| `GET /v1/alias/state` | `QUOTA_ROUTER_AUTH__TOKEN` | Diagnostic latest alias decision; not used for plugin enforcement. |
| `GET /v1/status` | `QUOTA_ROUTER_AUTH__TOKEN` | Latest quota and provider health per provider. See [docs/api.md](./docs/api.md) |
| `GET /v1/discovery` | `QUOTA_ROUTER_AUTH__TOKEN` | State of the model discovery per provider: the last listing, the models the catalogue confirms and the models that are missing. See [docs/model-discovery.md](./docs/model-discovery.md) |
| `POST /v1/route` | `QUOTA_ROUTER_AUTH__TOKEN` | Route decision (the issue-named alias of `POST /v1/routing/select`). |
| `POST /v1/routing/select` | `QUOTA_ROUTER_AUTH__TOKEN` | Route decision: versioned request → decision with explanation. See [docs/routing-request.md](./docs/routing-request.md) |
| `GET /v1/routing/decisions` | `QUOTA_ROUTER_AUTH__TOKEN` | Recent decision audit records, with the evaluated candidate set. See [docs/routing-decision-history.md](./docs/routing-decision-history.md) |
| `GET /v1/routing/shadow/report` | `QUOTA_ROUTER_AUTH__TOKEN` | Bounded shadow evaluation report and its readiness status. See [docs/shadow-routing.md](./docs/shadow-routing.md) |
| `POST /v1/usage` | `QUOTA_ROUTER_AUTH__TOKEN` | Record one request attempt (tokens, provenance, outcome). See [docs/request-usage.md](./docs/request-usage.md) and the canonical event contract in [docs/request-telemetry.md](./docs/request-telemetry.md) |
| `POST /v1/sessions/{id}/release` | `QUOTA_ROUTER_AUTH__TOKEN` | End one session's route use: deletes its route pin; safely repeatable. See [docs/session-affinity.md](./docs/session-affinity.md) |

The full controller API contract — endpoints, error envelope, status-code
mapping — lives in [docs/api.md](./docs/api.md).

[internal/agent](./internal/agent) is the agent-side client for the same
contract: ask for a route, call LiteLLM directly with the returned alias, report
the attempt. Only task metadata and a session id reach the controller; the prompt
and the stream go straight to the proxy. A controller outage fails closed unless
an operator-configured manual route is set. See
[docs/agent-integration.md](./docs/agent-integration.md).

## Domain model

[internal/quota](./internal/quota) defines three signals that are deliberately
separate types, because none can be derived from another:

| Signal | Type | Meaning |
|---|---|---|
| Subscription quota | `Snapshot` | Windows from a documented provider quota source, with observed-at, source, confidence and raw-field provenance |
| Local usage | `Usage` | Requests and tokens this installation saw; `Origin` records provider-reported vs locally observed vs estimated. Persisted per attempt by `POST /v1/usage` ([docs/request-usage.md](./docs/request-usage.md)) |
| Provider health | `ProviderState` | Healthy, degraded, unavailable or unknown, plus an optional routing cooldown and a closed `HealthReason` code |

Unusable quota is `UNKNOWN` with an `UnknownReason` (`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`,
`TRANSIENT_FETCH_FAILURE`, `STALE_OBSERVATION`, `MALFORMED_RESPONSE`,
`AUTHENTICATION_OR_PERMISSION_FAILURE`, `NOT_YET_OBSERVED`) and no window values,
never zero remaining. A last-known-good snapshot kept after a failed refresh is
marked `Stale` and reads as `UNKNOWN` through `StateAt`. A cooldown is a routing
policy exclusion and never changes quota or health.

[internal/provider/minimax](./internal/provider/minimax) implements the MiniMax
Token Plan adapter that produces these observations; see
[docs/minimax-quota-adapter.md](./docs/minimax-quota-adapter.md) for the key
type, endpoint, response semantics and limitations.

[internal/provider/commandcode](./internal/provider/commandcode) is the mirror
case: the #4 gate found no documented Command Code quota interface, so it reports
`UNKNOWN`/`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API` without making a request. See
[docs/commandcode-quota-adapter.md](./docs/commandcode-quota-adapter.md) for why
the undocumented `/alpha` routes are deliberately not implemented.


Three details worth knowing before using the model:

- Any unusable window makes the whole snapshot `UNKNOWN`. A known-low 5-hour
  window next to a weekly window with no reported remaining is not `LOW_QUOTA`,
  because the issue requires missing or unparseable quota to become `UNKNOWN`
  and a consumer cannot otherwise tell a partial snapshot from a complete one.
- `StateAt` takes a freshness bound and fails closed: a non-positive `maxAge`
  is `UNKNOWN`, not "any age". Pass the bound the caller actually intends.
- `Observed` copies its windows (and normalizes reset times to UTC), so mutating
  the values you passed cannot change a `Snapshot`. Non-finite numbers (NaN,
  infinities) are `MALFORMED_RESPONSE`.
- There is no stored state to disagree with the windows: `Snapshot.State()`
  derives the state from `Windows` on every read.
- Both reason vocabularies are enforced, not just documented: `Failed` and
  `NewProviderState` replace an undeclared reason with a safe code, so turning
  a raw provider error into a reason cannot smuggle a credential into the model.

## Model catalogue

[internal/config](./internal/config) holds the configured model catalogue:
`litellm.model_aliases` maps a routing alias to the model LiteLLM serves under
that name, with the verification status of its context limit, streaming, tool and
structured-output capabilities, and the task classes it suits. Model ids are
configuration: the catalogue is the source of truth, and with
`litellm.api_key` set, startup rejects an alias `GET /v1/models` does not serve.

Runtime discovery is not a property of the installation; it is a property of
the **provider**. A provider with a documented model-list API may have its
catalogue reconciled against it
([#226](https://github.com/gazon1/quota-router/issues/226)); a provider
without one keeps its explicit local entries
([#228](https://github.com/gazon1/quota-router/issues/228)). Both providers of
the catalogue serve a model listing upstream today, and neither of them is
allowed to make an unverified id routable: an alias nobody measured keeps the
conservative capability status of the catalogue.

Capabilities are tri-state and **only an explicit `supported` satisfies a
request**, so a model nobody measured is never selected for a job it cannot prove
it does. Full field table, conservative matching rule and the fatal-versus-warn
split of the startup check: [docs/model-catalogue.md](./docs/model-catalogue.md).

An entry may also declare `unavailable`: recurring weekly local-time windows in a
configured IANA zone during which routing must not select it. The window is a hard
constraint applied before affinity and override, evaluated at each decision's own
instant, so a model returns to normal selection as soon as its window ends with no
scheduler or restart. It is file-configured only.
[docs/model-catalogue.md](./docs/model-catalogue.md#recurring-unavailability-windows)
has the fields, the overnight and DST rules, and the decision explanation.

## Canonical provider and model registry

The typed configuration is the only source of a provider or model identity.
`litellm.model_aliases` names every model, the provider id is the prefix of
its model name and the upstream model id is the rest; the client alias, the
LiteLLM model name and the LiteLLM deployment identity are three different
names for the same model and are kept apart. No second catalogue exists — the
proxy `model_list` is a projection of the Go catalogue, checked by a
deterministic parity test.

There is **one authoritative file per deployment mode**, and they are not two
editable registries:

| The deployment mode | The authoritative file | What it is |
|---|---|---|
| The LiteLLM baseline (and the rollback target) | `config.yaml` / `config.example.yaml`, the typed configuration of the controller | the catalogue the controller routes with and the proxy `model_list` is projected from |
| The Bifrost overlay | `deploy/bifrost-config.source.yaml`, projected into `deploy/bifrost-config.json` by `go run ./cmd/bifrost-config` | the same catalogue, projected for the gateway; the file is **generated**, and CI fails when it differs from the projection |

The Go catalogue is the source of both. The Bifrost configuration is a
projection of it, never a second place to edit a model.

[docs/canonical-registry.md](./docs/canonical-registry.md) has the identity
table, the disabled-state rules, what fails at startup and where the boundary
to the other consumers (Codex Router, Bifrost) lies.

The definitions of the built-in providers — Command Code and MiniMax Token
Plan — are public metadata in the canonical source: the inference endpoint, the
quota endpoint where one is documented, the protocol and the requests the
provider may serve. Their credentials stay local. A provider of your own is
added through a local configuration file or the environment, without editing
a tracked file: [docs/provider-catalogue.md](./docs/provider-catalogue.md).

## Model discovery

A provider that documents a model listing can be asked for it: the controller
refreshes the listing on a slow cadence, compares it with the catalogue and
reports the difference. Discovery is metadata synchronization, never a routing
decision — a discovered model is a candidate, not a routable model, and the
Controller stays the only authority for quota and routing. A provider outage
keeps the listing of the last good refresh.

[docs/model-discovery.md](./docs/model-discovery.md) has the configuration, the
status endpoint, the stale and grace policy and what the discovery never does.

## Local request budgets

`budgets` caps the requests this installation routes, per local day, for a
canonical provider and for a canonical provider and model:

```yaml
budgets:
  timezone: Europe/Moscow
  providers:
    minimax:
      daily_requests: 1000
  models:
    minimax/MiniMax-M2.7:
      daily_requests: 500
```

A cap is absent (unlimited), `0` (every request is refused) or a positive
maximum, and the provider and the model cap are checked together. The keys are
canonical identities, never client aliases, so two aliases that reach the same
upstream model share one counter. The period is one local calendar day in the
configured zone, so the cap resets at local midnight and a DST day is 23 or 25
hours long.

The admission ledger is durable and authoritative for the cap: it is written
before the upstream call, a failed or cancelled attempt stays charged, and a
database that cannot be read refuses the request instead of admitting an
over-budget one. Usage telemetry stays observational. The gateway hook that
admits a request is [#173](https://github.com/gazon1/quota-router/issues/173);
the domain and the persistence layer are
[docs/daily-request-budgets.md](./docs/daily-request-budgets.md).

## MiniMax Code (MCode)

MCode is the client an operator actually runs, and it is not a Go program: it
cannot speak the route request and it cannot report usage. Two pieces bridge
that gap:

- **A launcher**, [deploy/mcode/run-mcode-route.sh](./deploy/mcode/run-mcode-route.sh):
  asks the controller for one route, writes MCode a private configuration that
  points at the proxy with the chosen alias, and runs `mcode exec --model`. It
  fails closed on a controller outage, a `409` and a malformed answer, and the
  model is chosen once per run, so a run cannot switch routes in the middle.
  The configuration declares no context limit: the launcher has no verified
  number to declare, and the catalogue holds the verified ones.
- **The proxy-origin usage channel**, opened by
  `QUOTA_ROUTER_PROXY_ORIGIN=fast=minimax,free-coding=commandcode`: one usage
  row per request MCode makes, with the decision relayed from the
  `x-quota-router-decision-id` header the launcher sets.

The launcher writes a **usage correlation** header, not an enforcement
contract: it lets the usage row of the attempt name the decision that led to
it. It does not make the LiteLLM path enforce the decision, and it does not
make the launcher compatible with the enforced Bifrost path — the gateway
that enforces a decision reads the identity of the decision from its own
headers and refuses a request that carries none. The compatibility of the
launcher with the enforced path is a separate finding
([#196](https://github.com/gazon1/quota-router/issues/196)).

The measured capabilities, the acceptance matrix, the verdict and the runbook:
[docs/mcode-byok-verification.md](./docs/mcode-byok-verification.md).

## Routing request contract

[internal/routing](./internal/routing) defines the versioned agent-to-router
request contract: required capabilities, session ID, optional task class,
optional request-level preference, and optional explicit manual override with
bounded semantics. A routing request is an explicit decision boundary, not an
instruction to switch models after every agent message. Selection/eligibility
lives in #17; operator-configured priority lives in #53.

HTTP endpoints: `POST /v1/routing/select` and `GET /v1/routing/decisions`
require the configured bearer token. Invalid requests return `400`; valid requests
with no eligible model return `409`; audit persistence or state failures return
`503`. See [docs/routing-request.md](./docs/routing-request.md).

## Routing decision history

Every completed decision is persisted with the candidate set it was made from:
which alias was selected, which alternatives were rejected, in which order, and
with a stable reason code beside the prose. Outcomes correlate back to the
decision through `decision_id`.

The history is **observational**: routing never reads it. Selection reads quota,
health and the session's route pin, never a previous decision or an outcome.
Decision and candidates are written in one transaction, so a partially persisted
decision does not exist. See
[docs/routing-decision-history.md](./docs/routing-decision-history.md).

## Routing modes

The controller runs in exactly one routing mode, set with `routing.mode` (env
`QUOTA_ROUTER_ROUTING__MODE`). It is one setting, not a set of booleans:

| Mode | What the controller does |
|---|---|
| `manual` (default) | No policy-driven selection. A route comes only from an explicit per-request override; a request without one is refused with the no-route answer (`manual_mode_no_route`). |
| `shadow` | The policy decision is the live route, and the policy is evaluated on a second branch that records the hypothetical selection beside it. |
| `active` | The policy decision is the route the agent is told to use. No shadow evaluation. |

An unknown mode is a startup error, never a silent fallback, and the mode is
read at startup — there is no hot reload. `GET /v1/status` reports the
effective mode as `routing_mode`, and the startup log names it:

```
routing mode in effect mode=manual effective_since=2026-11-26T09:15:00Z
```

The old `shadow.enabled` setting is gone: a configuration that still carries it
fails to start with a message naming the replacement. Rollout is
manual → shadow → active, and the rollback is a configuration edit back to
`manual` plus a restart; it deletes nothing. See
[docs/routing-modes.md](./docs/routing-modes.md) for the mode contract, the
per-request override, the activation checklist and the rollback.

## Shadow routing

Shadow routing evaluates the deterministic routing policy on the same request
and the same state snapshot the live decision was made from, keeps the
hypothetical result in its own table, and reports how it lines up with the
route that was actually used. It runs in the `shadow` routing mode, and it
never changes the alias the agent receives: the
branch calls the same selector again, makes no provider request, polls no
quota, probes no health, and touches no affinity, cooldown or quota state. The
evaluation is written off the response path, by a bounded writer, so a slow
store cannot delay a live route: a shadow write that fails is logged and
dropped — it cannot fail or change the live route.

`GET /v1/routing/shadow/report` (bearer token) returns the bounded report:
the observation window and the span the evaluations actually cover, the policy
version and configuration fingerprint the evidence belongs to, the configured
thresholds, the totals, the recommendation distribution including the no-route
bucket, match/mismatch against the route actually used, outcome summaries
grouped only by the route that was actually used, quota/health freshness and
unknown coverage at decision time, what the shadow writer wrote, failed or
dropped, and
a readiness status of `PASS`, `INSUFFICIENT_DATA` or `FAIL` with the exact
gates behind it. A window whose evidence has a hole — a dropped or failed write,
a truncated read, an evaluation left unread, or a period that predates the
writer — is never `PASS`. A suggestion is counterfactual metadata: the suggested route
was never called, so no outcome is ever attributed to it. See
[docs/shadow-routing.md](./docs/shadow-routing.md).

## Routing priorities

`routing.providers` configures static provider and per-provider model preference
order (issue #53). Lower positive integer means higher preference; model priority
is scoped to its provider. When configured, every enabled catalogue alias must be
listed. Hard constraints, request-level overrides, and decision explanations are
owned by #16/#17/#29; this config supplies the static default order. Session
affinity is applied before this order and is persisted per session
([docs/session-affinity.md](./docs/session-affinity.md)); the performance
preference is applied last and only among candidates this order does not
distinguish ([docs/performance-analysis.md](./docs/performance-analysis.md)).
See
[docs/routing-priorities.md](./docs/routing-priorities.md).

## Unknown subscription quota

A provider whose subscription quota cannot be established is `UNKNOWN`, and the
selector excludes it by default: routing on a quota nobody can read is not a
decision the policy can make on evidence. `routing.unknown_quota_opt_in` is the
operator's explicit exception — a list of provider names (`commandcode`) or
model ids (`commandcode/stealth/glyph-cluster:free`). An opted-in candidate is
eligible only when every other hard constraint passes, and the quota state
stays `UNKNOWN` everywhere: the decision reports the code
`quota_unknown_opt_in` next to `quota_state: UNKNOWN`, and `GET /v1/status`
lists the opt-in. Command Code's subscription quota stays unverified and
UNKNOWN with or without the opt-in; opting in means accepting unknown
subscription limits and provider-side 429s. See
[docs/unknown-quota-opt-in.md](./docs/unknown-quota-opt-in.md).

## Performance analysis and the performance preference

`quota-controller performance` prints a read-only report over the canonical
request/outcome events the controller already stores: request and outcome
counts, latency and TTFT percentiles, the error rate with its numerator and
denominator, a time-bucket trend and how fresh the newest observation is. It
opens the database without migrating it, writes nothing and never changes a
route. It is descriptive only: it does not predict future performance, it does
not infer provider quota, and a statistic that was not measured is printed as
`not reported`, never as zero.

The same events feed a routing preference, which is **off by default**
(`performance.enabled`). When it is on, it is a soft tie-break inside the
existing decision: it is consulted after the hard constraints, after a viable
session affinity and after the configured provider/model priorities, it only
compares candidates that order does not distinguish, and it never overrides a
hard constraint, a viable affinity or an explicit override. A challenger has to
beat the current route by every configured threshold, on fresh, sample-sufficient
evidence that is spread over the sustained window; a switch starts a cooldown.
The routing path reads the evidence with the store's largest read (`100000`
events): a read that hit that bound describes the newest events of the window
rather than the window, so it is not compared at all and the session keeps the
route it holds. The analysis bounds how many groups it holds as well (`200`),
and a group set that hit that bound is not the window either, so it is not
compared either. The decision carries the whole comparison — the two summaries,
the difference, the thresholds, the reason and the rule that blocked a switch.
Turning the setting off restores the previous behaviour completely. See
[docs/performance-analysis.md](./docs/performance-analysis.md).

## Session affinity

A session's route is persisted, so the model it settled on is kept while it is
viable — across sessions, restarts and transient exclusions such as a stale or
missing quota observation. A durable exclusion moves it: exhausted quota, an
unavailable provider, a disabled alias, or a provider cooldown — a cooldown is an
explicit "no traffic" decision, not missing information, so a new request respects
it. Expiry moves it too, and so does an explicit act:
`POST /v1/sessions/{id}/release` or a manual override in the request. Releasing a
session drops its performance hysteresis with it, so a reused session id starts
without an inherited routing preference; a release that cannot delete that state
fails instead of claiming success, and both deletes are idempotent, so the
retry is safe. See
[docs/session-affinity.md](./docs/session-affinity.md).

## Turn boundaries

[internal/turn](./internal/turn) is where one model's turn ends and another may
start: a stopped attempt is `SURFACE`d, never retried, unless it was
`NOT_DISPATCHED`; executed tool results travel in a `Checkpoint` across the
boundary, built through `CompletedResult`/`FailedResult` and checked by
`Validate` so a raw error, a credential shape or a whole file cannot cross it; and
a migration is refused without an estimated input-token cost within a configured
budget, and a full-transcript replay without a named decision. See
[docs/turn-boundary-migration.md](./docs/turn-boundary-migration.md)
for the stage table and why a model switch is a context rebuild, not a
continuation.

## Polling

[internal/poll](./internal/poll) polls every configured provider on its own
supervised loop: one goroutine per provider, `polling.interval` between polls of
the same provider, and `polling.request_timeout` bounding each attempt inside the
adapter.

- A failing or hung provider never delays another provider's polls or writes.
- One poll at a time per provider: the interval is a wait *after* a poll, not a
  ticker, so a slow poll cannot overlap the next one and an outage resumes with
  one poll rather than a burst of catch-up polls.
- Transient failures (timeout, unreachable, 5xx, 429) are retried up to three
  attempts with exponential, jittered, capped backoff. Permanent failures — a
  rejected credential or an unusable body — are persisted and not retried.
- Each attempt persists the observation, its health and `poll_state`: last
  attempt always moves, last success only on an attempt that established quota.
- A cycle commits its last-attempt anchor only when the snapshot, health and
  poll-state writes all succeed; a failed write marks the cycle unsuccessful and
  leaves the prior anchor in place, so partial writes are not read as a
  successful poll.
- The persisted state comes from `Snapshot.StateAt`, so a success is not
  `AVAILABLE` by default: an exhausted provider stays `EXHAUSTED`, and an
  observation older than three intervals becomes `UNKNOWN` / `stale` with its
  windows kept for diagnostics.

The freshness policy is explicit rather than configurable yet. The actionable
bound is three polling intervals (90s at the default 30s interval), and it is a
local conservative policy rather than a statement about the provider's own
freshness guarantee. A retry delay, a request timeout and a polling interval are
operational scheduling values, not proof of how current a reported figure is;
the provider may refresh, reset or lag independently of them. Until that trade-off
is measured, the bound stays fixed at three intervals and a row left in place by
a process crash or polling stop is judged stale through the persisted
`poll_state.last_attempt_at` at read time.

A configured provider this build has no adapter for, or one with no `api_key`,
is a startup error rather than a silently unmonitored provider. Polling is
unrelated to local usage accounting, which is event or report driven.

## Metrics

[internal/metrics](./internal/metrics) exposes the controller's operational
state as Prometheus metrics on its own listener, separate from the API the
proxy talks to: `GET /metrics` on `observability.metrics_addr`, which is
`127.0.0.1:9100` by default and empty when the endpoint is disabled. The
listener binds the loopback interface by default and carries no bearer token,
so it must not be published as it is.

The metric names keep the three signals apart, as the domain model does:
subscription quota (`quota_router_provider_quota_*`), provider health
(`quota_router_provider_health_*`) and local usage
(`quota_router_local_usage_*`). A locally counted token is never presented as
provider subscription quota.

An unusable observation reads as `state="UNKNOWN"` and publishes no quota
number at all, so an unknown quota cannot be mistaken for a provider that is
out of quota: that one reads as `state="EXHAUSTED"` with a remaining of zero.
Every label comes from a closed vocabulary — provider, configured alias, task
class, outcome, error class, state, reason — and a value outside it is reduced
to `other`, so a session id, a request id or an API key never reaches the
exposition. See [docs/metrics.md](./docs/metrics.md) for the metric list, the
label vocabulary and example queries.

## Configuration

Configuration is loaded by [koanf v2](https://github.com/knadh/koanf) into typed
structs ([internal/config](./internal/config/config.go)) and validated once at
startup. Precedence, applied in this order:

1. built-in defaults ([`config.Default`](./internal/config/config.go));
2. an optional YAML file — `QUOTA_ROUTER_CONFIG_FILE` if set, otherwise the
   user-level file described below;
3. environment variables, which override the file.

The file is optional: with no file and no variables the service starts on
defaults. A file that is set but unreadable or unparsable is a startup error
that names the path. Unknown settings are startup errors, so a typo cannot
silently fall back to a default. Invalid values are reported together, and
errors name the setting without printing its value.

### Where the file lives

With no `QUOTA_ROUTER_CONFIG_FILE`, the controller reads:

```
~/.config/quota-router/config.yaml
```

([`os.UserConfigDir`](https://pkg.go.dev/os#UserConfigDir): `$XDG_CONFIG_HOME`
is honored when set; on macOS `~/Library/Application Support`; on Windows
`%AppData%`). The path is outside the install directory, so **reinstalling or
upgrading the binary does not touch it** — settings and secrets survive.
An absent file is not an error; an explicit `QUOTA_ROUTER_CONFIG_FILE` must
exist, so a typo stays visible instead of silently falling back to the
default file.

Create it with the binary itself, which writes the shipped example to exactly
the path the daemon reads — the `QUOTA_ROUTER_CONFIG_FILE` path when that
variable is set, otherwise the user-level one:

```bash
quota-controller init-config          # the path the daemon reads
quota-controller init-config /path/custom.yaml   # an explicit path instead
```

`init-config -h` prints the path it would use. It creates a `0700` directory and
a `0600` file, prints where it went, and
**never overwrites an existing file** — a second run fails rather than
clobbering the values (and secrets) an operator has since put there. The file
holds placeholders only; credentials stay in the environment
(`QUOTA_ROUTER_AUTH__TOKEN`, `QUOTA_ROUTER_PROVIDERS__<NAME>__API_KEY`) or a
mounted secret file, because a `Secret` field in the file is rejected at startup.

A container with no `HOME` has no default path and starts on defaults and the
environment, which is how [deploy/compose.yaml](./deploy/compose.yaml) runs it.

### Environment variables

Prefix `QUOTA_ROUTER_`; `__` separates YAML nesting levels, so a single
underscore stays available inside a field name. A hyphen inside one level is
written as `_H_`, so `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL`
declares the alias `free-coding`. Names are lowercased, and `_H_` is the one
reserved sequence, so an alias that itself contains `_H_` can only be set from
a file.

The environment is decoded and normalized before it is merged with the file, so
a variable reaches the same configuration key a file key does and wins over it.
File keys are literal: a file names an alias exactly as the catalogue does.

A routing alias in the environment may also be written with underscores
(`FREE_CODING`); it then addresses the catalogue alias `free-coding`, but only
when that alias exists and `free_coding` is not an alias itself. Two or more
variables that address one key are a startup error that names all of them, so
no winner is picked by environment order. A name that appears twice in the
environment is a startup error too.

| Variable | Default | Description |
|---|---|---|
| `QUOTA_ROUTER_CONFIG_FILE` | `~/.config/quota-router/config.yaml` when it exists | Path to the optional YAML config file; overrides the user-level default |
| `QUOTA_ROUTER_SERVER__ADDR` | `:8080` | HTTP listen address (must not be empty) |
| `QUOTA_ROUTER_SERVER__SHUTDOWN_TIMEOUT` | `10s` | Graceful shutdown timeout |
| `QUOTA_ROUTER_SERVER__READ_HEADER_TIMEOUT` | `5s` | HTTP read header timeout |
| `QUOTA_ROUTER_SERVER__READ_TIMEOUT` | `5s` | HTTP read timeout |
| `QUOTA_ROUTER_SERVER__WRITE_TIMEOUT` | `10s` | HTTP write timeout |
| `QUOTA_ROUTER_SERVER__IDLE_TIMEOUT` | `60s` | HTTP idle timeout |
| `QUOTA_ROUTER_LITELLM__BASE_URL` | `http://127.0.0.1:4000` | LiteLLM proxy URL |
| `QUOTA_ROUTER_LITELLM__API_KEY` | unset | LiteLLM master key, used to verify the catalogue (secret) |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__MODEL` | unset | Routing alias → `<provider>/<model>` id. A hyphen in the alias is written as `_H_` (`FREE_H_CODING` for alias `free-coding`). |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__ENABLED` | `true` | `false` keeps the entry out of routing |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__CONTEXT_LIMIT` | `0` | Verified input window in tokens (`0` unverified) |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__CAPABILITIES__STREAMING` | unverified | `supported` or `unsupported` |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__CAPABILITIES__TOOL_CALLING` | unverified | `supported` or `unsupported` |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__CAPABILITIES__STRUCTURED_OUTPUT` | unverified | `supported` or `unsupported` |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__TASKS` | unset | Comma-separated task classes the model suits |
| `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__<ALIAS>__UNAVAILABLE` | — | **File only.** Recurring unavailability windows nest a list inside a list, so no variable sets it; see [model-catalogue.md](./docs/model-catalogue.md#recurring-unavailability-windows). |
| `QUOTA_ROUTER_PROVIDERS__<NAME>__BASE_URL` | unset | Provider API URL |
| `QUOTA_ROUTER_PROVIDERS__<NAME>__API_KEY` | unset | Provider credential (secret) |
| `QUOTA_ROUTER_POLLING__INTERVAL` | `30s` | Quota polling interval |
| `QUOTA_ROUTER_POLLING__REQUEST_TIMEOUT` | `10s` | Per-poll request timeout |
| `QUOTA_ROUTER_ROUTING__MODE` | `manual` | Routing mode: `manual` (no automatic selection), `shadow` (policy route plus shadow evaluation) or `active` (policy route only). An unknown mode is a startup error. See [routing-modes.md](./docs/routing-modes.md) |
| `QUOTA_ROUTER_ROUTING__LOW_QUOTA_THRESHOLD` | `0.1` | Scarce-quota fraction, in `(0, 1]` |
| `QUOTA_ROUTER_ROUTING__RESERVE_FRACTION` | `0` | Remaining-quota fraction reserved for reasoning/coding workloads, in `[0, 1]`; `0` disables it. Must be `0` or `>= low_quota_threshold`. |
| `QUOTA_ROUTER_ROUTING__PROVIDERS__<PROVIDER>__PRIORITY` | unset | Static provider preference rank; lower positive integer means higher preference |
| `QUOTA_ROUTER_ROUTING__PROVIDERS__<PROVIDER>__MODELS__<ALIAS>` | unset | Per-provider model alias preference rank; lower positive integer means higher preference, scoped to that provider. The alias may be written with literal hyphens, with the `_H_` escape (`FREE_H_CODING` for alias `free-coding`) or with underscores (`FREE_CODING`), which the loader maps to the hyphenated catalogue alias only when unambiguous. Two variables that address one alias are rejected at startup. |
| `QUOTA_ROUTER_ROUTING__UNKNOWN_QUOTA_OPT_IN` | unset | Comma-separated providers, or single `<provider>/<model>` ids, whose unknown subscription quota the operator accepts. Empty (the default) keeps an unknown quota ineligible. See [unknown-quota-opt-in.md](./docs/unknown-quota-opt-in.md). |
| `QUOTA_ROUTER_SHADOW__MIN_OBSERVATION_DURATION` | `24h` | Minimum span the observations must cover before the report may call the evidence sufficient |
| `QUOTA_ROUTER_SHADOW__MIN_CORRELATED_OBSERVATIONS` | `100` | Minimum number of evaluations correlated to an observed request before the report may call the evidence sufficient |
| `QUOTA_ROUTER_PERFORMANCE__ENABLED` | `false` | Let measured performance break a tie the configured order leaves open (#25) |
| `QUOTA_ROUTER_PERFORMANCE__METRIC` | `total_latency` | Measurement the comparison uses: `total_latency` or `ttft`; the two are never mixed |
| `QUOTA_ROUTER_PERFORMANCE__WINDOW` | `24h` | Observation window the compared summaries cover |
| `QUOTA_ROUTER_PERFORMANCE__MIN_SAMPLES` | `20` | Samples a summary needs before it may influence a decision |
| `QUOTA_ROUTER_PERFORMANCE__MAX_AGE` | `2h` | How old the newest observation of a summary may be |
| `QUOTA_ROUTER_PERFORMANCE__MIN_IMPROVEMENT_MS` | `50` | Absolute improvement (ms) a challenger needs over the current route; `0` disables it |
| `QUOTA_ROUTER_PERFORMANCE__MIN_IMPROVEMENT_RATIO` | `0.1` | Relative improvement a challenger needs over the current route; `0` disables it |
| `QUOTA_ROUTER_PERFORMANCE__SUSTAINED_WINDOW` | `15m` | How far the evidence has to be spread over time; a burst of requests is not a sustained advantage |
| `QUOTA_ROUTER_PERFORMANCE__COOLDOWN` | `30m` | How long a session may not switch because of performance after it did |
| `QUOTA_ROUTER_SQLITE__PATH` | `quota-router.db` | SQLite file path |
| `QUOTA_ROUTER_SQLITE__BUSY_TIMEOUT` | `5s` | SQLite busy timeout |
| `QUOTA_ROUTER_SQLITE__RETENTION__QUOTA_SNAPSHOTS` | `720h` | Keep quota snapshots this long (`0` keeps all) |
| `QUOTA_ROUTER_SQLITE__RETENTION__PROVIDER_HEALTH` | `720h` | Keep health observations this long (`0` keeps all) |
| `QUOTA_ROUTER_SQLITE__RETENTION__USAGE_RECORDS` | `2160h` | Keep usage records this long (`0` keeps all) |
| `QUOTA_ROUTER_SQLITE__RETENTION__ROUTING_DECISIONS` | `720h` | Keep routing decisions and their candidates this long (`0` keeps all) |
| `QUOTA_ROUTER_AUTH__TOKEN` | unset | Bearer token for the controller API (secret) |
| `QUOTA_ROUTER_OBSERVABILITY__LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `QUOTA_ROUTER_OBSERVABILITY__METRICS_ADDR` | `127.0.0.1:9100` | Address of the Prometheus endpoint (`GET /metrics`); empty disables it. Loopback only by default — see [metrics.md](./docs/metrics.md) |

Durations use Go syntax (`5s`, `1m30s`). An empty variable counts as unset, so
it falls through to the file and then the default. The matching YAML structure
and every default are in [config.example.yaml](./config.example.yaml).

A `base_url` must be an absolute `http://` or `https://` URL with no embedded
credentials: `https://user:password@host` is a startup error, because the base
URL is an ordinary string that a log line or a JSON dump prints in full. Put the
credential in `api_key` or `auth.token` instead. It must also have no query
string and no fragment, because the controller appends its own endpoint path to
the base URL and would otherwise place it inside the query or fragment. A base
path is allowed: `https://host/litellm` sends model requests to
`https://host/litellm/v1/models`.

The six flat server variables this service used before the nested model
(`QUOTA_ROUTER_ADDR`, `QUOTA_ROUTER_SHUTDOWN_TIMEOUT`,
`QUOTA_ROUTER_READ_HEADER_TIMEOUT`, `QUOTA_ROUTER_READ_TIMEOUT`,
`QUOTA_ROUTER_WRITE_TIMEOUT`, `QUOTA_ROUTER_IDLE_TIMEOUT`) still work as
deprecated aliases for their `QUOTA_ROUTER_SERVER__*` equivalents, so an
existing deployment keeps starting. The nested name wins when both are set.
Migrate and drop the flat names; they are removed in a later change.

### Secrets

Secrets are injected at runtime and never committed: they are read from an
environment variable or, in containers, from a mounted secret file. A `_FILE`
variable names a file whose trimmed contents become the setting; it works only
for secret settings (`auth.token`, `litellm.api_key`, `providers.<name>.api_key`),
and any other
`_FILE` is a startup error rather than a silently read path:

```sh
QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE=/run/secrets/minimax_api_key
QUOTA_ROUTER_AUTH__TOKEN_FILE=/run/secrets/controller_token
```

The file must exist and be readable, or startup fails and names it; the path is
never used as the value. A `_FILE` variable loads with the same precedence as
its plain counterpart: when `QUOTA_ROUTER_AUTH__TOKEN` is set, the token file is
not read at all, so an unreadable file cannot fail a configured value. The name
of a `_FILE` variable is normalized like any other environment name, so a
hyphen in a provider name is written as `_H_`
(`QUOTA_ROUTER_PROVIDERS__MY_H_PROVIDER__API_KEY_FILE` sets
`providers.my-provider.api_key`).
The id of a provider is a segment of that name, so it holds lowercase letters,
digits and a hyphen and nothing else: an id the environment cannot address —
an uppercase letter, a slash, a space or the reserved `_h_` — is refused at
startup, before the services run. See
[docs/provider-catalogue.md](./docs/provider-catalogue.md#the-id-of-a-provider).
Credentials print as `[REDACTED]` through `%s`, `%v`, `%#v`, `slog` text and
JSON logs, and `json.Marshal`; an invalid URL is reported without echoing it, so
a `user:password@host` cannot reach a log. `.env` is loaded only by Docker
Compose for local development, never by the service.

The config file accepts no credentials: a `Secret` there (`auth.token`,
`litellm.api_key`, `providers.<name>.api_key`) is a startup error naming the
setting, because the
file is meant to be copied into a deployment or a repository. Use the
environment or a mounted secret file.

Permissions on mounted secret files are the operator's responsibility, and the
controller only requires the file to be readable by the process — it does not
inspect the mode. Mount them `0644` or stricter, owned by the container user
(`65532` in [deploy/Dockerfile.controller](./deploy/Dockerfile.controller)); `0600` is
the safe choice. A
world-readable secret is accepted silently, so check it in the deployment, not
here.

Local files: `config.yaml` and `.env` are git-ignored; keep real ones
`chmod 600` (`install -m 600`). Only the `*.example.*` files are tracked, and
they contain placeholders only.

## Storage

The controller persists subscription quota snapshots, local usage, provider
health and controller state in a local SQLite database
(`QUOTA_ROUTER_SQLITE__PATH`). Migrations are embedded in the binary and run
before the listener starts; a database this build cannot migrate fails startup.

**Run one controller per database file, on a local filesystem.** Retention,
WAL, the backup procedure and the failure behaviour are in
[docs/storage.md](./docs/storage.md).

The backup is one command, and it verifies what it wrote:

```sh
cd deploy
sh ./backup.sh                                   # consistent snapshot + integrity check
sh ./restore.sh ./backups/quota-router-<YYYYMMDD-HHMMSS>-<pid>.db   # restore into the volume
```

The snapshot is taken with `VACUUM INTO`, so it is consistent while the
controller keeps serving and the file needs no `-wal`/`-shm` sidecar to restore.

## Deploy

`quota-controller setup` prepares a deployment in one command: it provisions
the internal credentials into the ignored secrets file, reports the missing
provider credentials by name without echoing them, and generates the gateway
configuration from the canonical source. A rerun changes nothing.

```sh
go run ./cmd/quota-controller setup
$EDITOR deploy/.env                            # fill in the provider credentials
cd deploy
docker compose up -d --build --wait
```

LiteLLM listens on `127.0.0.1:4000` and the controller API on `127.0.0.1:8080`;
both are bound to the loopback, so neither is on the LAN. The routing mode of
the deployment is named in `deploy/compose.yaml`
(`QUOTA_ROUTER_ROUTING__MODE: manual`) — the safe mode. See
[docs/deployment.md](./docs/deployment.md) for the first install, the ports, the
limits, the health checks, the day-to-day commands, the troubleshooting matrix
and the upgrade and rollback procedures, and
[docs/routing-modes.md](./docs/routing-modes.md) for the routing mode contract,
the per-request override, the activation checklist and the rollback.
[docs/deployment.md](./docs/deployment.md#bootstrap) has the bootstrap in
detail: the fresh install, the rerun, the smoke check, the rotation, the
backup and the teardown.

### The Bifrost overlay (opt-in)

```sh
cd deploy
docker compose -f compose.yaml -f compose.bifrost.override.yaml up -d
```

The overlay adds the Bifrost gateway beside the baseline: the image pinned by
digest, the generated configuration mounted read-only, the loopback binding
and the virtual key of the inference endpoint. It changes no routing mode and
no traffic of its own — a request reaches it only when the Codex Router is
pointed at it explicitly, and the controller still owns the choice of the
account. The runbook is
[docs/bifrost-rollout.md](./docs/bifrost-rollout.md); the gates that have to
pass before the traffic moves, and the decision tree of a fresh install, are
in [docs/bifrost-activation.md](./docs/bifrost-activation.md).

**Bifrost is not production-ready yet.** The verdict of the managed path, with
the gates that are still open, is
[docs/bifrost-managed-path-go-nogo.md](./docs/bifrost-managed-path-go-nogo.md).

## Smoke test

```sh
deploy/e2e/run-e2e.sh
```

One command starts the real deployment - the production controller image and the
pinned LiteLLM image - with a deterministic provider double, drives it through
the scenarios an agent hits in production (a route, a call and a report, a
controller outage, a manual route, a restart with persisted state, the quota
and provider failure states, the network boundary) and asserts what happened.
No provider key is needed. See [docs/smoke-test.md](./docs/smoke-test.md).

A deployment that is already configured can be verified the same way, without
changing its configuration or restarting anything - one route, one call to the
proxy, one usage report. The verification writes those two records and spends
the provider's quota:

```sh
QUOTA_ROUTER_LIVE_TOKEN=... QUOTA_ROUTER_LIVE_PROXY_KEY=... \
  deploy/e2e/verify-live.sh
```

## Development

```sh
gofmt -l .        # should print nothing
go vet ./...
go test ./...
go test -race ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
CGO_ENABLED=0 go build ./...
```

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs these on every push and every pull request and fails when any of them fails; that run is the authoritative check.

### The local verification

```sh
scripts/verify.sh
```

One entry point runs the gates of the CI in the order the CI runs them: the
job `build`, the job `checks` (gofmt, go vet, sqlc, the tests, the race
detector, the module of the gateway, staticcheck, govulncheck), the job
`proofs` (the locked environment of the proofs and the tests of the proofs),
the job `shim` (the tests of the Python of the deployment), the local gates
of the job `bifrost-contract` (the contract of the two sides of the boundary,
the harness of the proofs of the image and the agreement of the reports of the
proofs with the fixtures) and the job `bifrost-path` (shellcheck and the
rendered deployment).

The jobs that need something a machine does not have are the jobs of the CI,
and the reason is named:

| job of the CI | why it stays in the CI |
| --- | --- |
| `deployment-filter` | the pinned image of LiteLLM (`docker pull`) |
| `alias-slice-request-scope` | the pinned image of LiteLLM (`docker pull`) |
| `deployment-backup` | the image of the controller and the pinned image of the gateway (`docker build`, `docker pull`) |
| `codex-router-hook` | the checkout of the pinned revision of the Codex Router and the pinned image of LiteLLM |
| `ui` | the browser of the smoke test (playwright) |

Two gates of the job `bifrost-contract` are the gates of the CI as well: the
race detector of the embedded module runs in the job `checks` already, and the
pinned revision of the Codex Router is a checkout of another repository. The CI
pins the version of the linter (v0.10.0) and downloads it; the local run uses
the linter of the machine, so a finding of another version is a finding of the
local run and not of the CI.

The exit code of every step is printed when the step is over and is written to
`verify-results.txt` (one line per step: the name of the step, a tab and the
exit code). The file is written as the run goes, so a run that is interrupted
still leaves the result of the steps that were done on disk. A step that failed
does not stop the other steps, the run fails as a whole when a step failed, and
it names the steps that failed. The summary is the result of the run: when it
cannot be created or cannot be written, the run stops with a non-zero exit
code instead of reporting a success it cannot prove.

### Typed queries (sqlc)

The routine SQL lives in [`internal/store/queries`](./internal/store/queries) and the
typed Go code it generates is checked in under
[`internal/store/sqlc`](./internal/store/sqlc). The schema comes from the same
Goose migration directory goose applies, so there is no second schema to keep in
sync and Goose stays the only migration runner.

Regenerate after changing a query or a migration:

```sh
go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
```

The generator version is pinned because the generated code is committed: CI
regenerates it with the same pinned version and fails when the result differs
from what is checked in.

