# Metrics

The controller exposes its operational state as Prometheus metrics on its own
listener, separate from the API the proxy talks to.

```yaml
observability:
  metrics_addr: "127.0.0.1:9100"   # the default; empty disables the endpoint
```

The endpoint is `GET /metrics` and serves the Prometheus text exposition. Every
other path and method is refused with not-found and method-not-allowed, so the
listener answers scrapes and nothing else. It binds the loopback interface by
default, so it is reachable from the machine that runs the controller and not
from the network the API is on. It carries no bearer token, because the routes
it serves need none — which is exactly why it must not be published. In a
container, where `127.0.0.1` is the container's own loopback, set
`QUOTA_ROUTER_OBSERVABILITY__METRICS_ADDR=0.0.0.0:9100` and publish the port to
the internal network only. The controller logs a warning when the configured
address is not loopback, because the endpoint carries no authentication of its
own.

Nothing on this endpoint is a credential, a session id, a request id, a prompt
or a provider payload. The values are states, counts and durations.

## Three signals, three metric families

The names keep the signals apart, as the domain model does:

| family | what it is |
|---|---|
| `quota_router_provider_quota_*` | subscription quota, as the provider reports it |
| `quota_router_provider_health_*` | whether the provider answers |
| `quota_router_local_usage_*` | what this installation counted of its own requests |

A locally counted token is **not** provider subscription quota. The quota
family carries the provider's own windows; the local usage family carries the
reports this installation received. Neither is derived from the other.

## Quota and health

| metric | labels | meaning |
|---|---|---|
| `quota_router_provider_quota_state` | `provider`, `source`, `state` | the derived quota state, one series per state: `AVAILABLE`, `LOW_QUOTA`, `EXHAUSTED`, `UNKNOWN` |
| `quota_router_provider_quota_unknown_reason` | `provider`, `reason` | why the quota is `UNKNOWN`: `unsupported`, `fetch_failed`, `stale`, `malformed`, `auth`, `not_observed` |
| `quota_router_provider_quota_remaining` | `provider`, `window` | remaining quota of a window, in the provider's own unit |
| `quota_router_provider_quota_limit` | `provider`, `window` | granted quota of a window |
| `quota_router_provider_quota_snapshot_age_seconds` | `provider` | age of the observation the state was derived from; absent when there is no observation to age |
| `quota_router_provider_health_state` | `provider`, `state` | `HEALTHY`, `DEGRADED`, `UNAVAILABLE`, `UNKNOWN` |
| `quota_router_provider_health_reason` | `provider`, `reason` | `auth`, `timeout`, `rate_limited`, `provider_error`, `network`, `not_probed` |
| `quota_router_provider_health_age_seconds` | `provider` | age of the health observation; absent when there is no observation to age |
| `quota_router_provider_cooldown_active` | `provider` | `1` while the provider is excluded from routing |
| `quota_router_state_collection_errors_total` | — | scrapes that could not read the persisted poll state |

**Unknown is not zero.** An unusable observation reads as
`quota_router_provider_quota_state{state="UNKNOWN"} 1` and publishes **no**
`provider_quota_remaining` series at all: there is no number to report. A
provider that is out of quota reads as `state="EXHAUSTED"` with
`provider_quota_remaining … 0`. The two cannot be confused by a dashboard.

The state is the *actionable* one: it is judged at scrape time against the same
freshness bound the selector and `GET /v1/status` apply (three polling
intervals, anchored to the last poll attempt). A snapshot that is stale, dated
in the future or never observed reads as `UNKNOWN`, never as current quota.

The age series is published only for an observation that has one. A provider
that was never observed and an observation dated in the future publish **no**
age: a negative age would be invalid operational information, so the absence
is the signal. An `UNKNOWN` quota still publishes the age of the observation it
was derived from — that age is what tells a slightly stale provider from one
that stopped answering hours ago — while it publishes no remaining quota.

If the persisted state cannot be read, the endpoint keeps the state it
published last and counts the failure in
`quota_router_state_collection_errors_total`: a temporary database error must
not look like "no provider was ever observed". The retained state is still the
last state that was read, so its freshness has to be read from
`quota_router_provider_quota_snapshot_age_seconds` — a rising failure counter
is the signal that those ages no longer move.

## Polling, routing and local usage

| metric | labels | meaning |
|---|---|---|
| `quota_router_poll_attempts_total` | `provider` | poll attempts, retries included |
| `quota_router_poll_errors_total` | `provider`, `error_class` | attempts that established no usable quota; the error class is the polling vocabulary below |
| `quota_router_poll_duration_seconds` | `provider` | duration of one attempt, including the persistence of its result |
| `quota_router_route_decisions_total` | `provider`, `alias`, `task_class`, `outcome` | routing decisions; `outcome` is `selected`, `no_route` or `error` |
| `quota_router_route_switches_total` | `from_provider`, `to_provider` | sessions that moved from one provider to another |
| `quota_router_route_duration_seconds` | `provider`, `alias` | duration of one routing decision |
| `quota_router_local_usage_reports_total` | `provider`, `task_class`, `outcome`, `error_class` | locally observed usage reports |
| `quota_router_local_usage_tokens_total` | `provider`, `kind` | locally observed tokens, `input` or `output` |
| `quota_router_local_usage_latency_seconds` | `provider` | reported request latency |
| `quota_router_db_migrations_applied_at_startup` | — | migrations this process applied at startup; `0` when the schema was already current |

### Poll error classes

`quota_router_poll_errors_total` has its own error vocabulary, because a poll
that established no quota says something different from a failed request:

| error class | meaning |
|---|---|
| `unsupported` | the provider has no quota API |
| `fetch_failed` | the quota could not be fetched |
| `stale` | the last observation is older than the freshness bound |
| `malformed` | the provider answered something unusable |
| `not_observed` | the provider was never observed |
| `auth` | the provider refused the credentials |
| `timeout` | the health probe timed out |
| `rate_limited` | the provider rate-limited the poll |
| `provider_error` | the provider answered with an error |
| `network` | the provider could not be reached |
| `not_probed` | the health of the provider was not probed |
| `other` | anything else |

The `error_class` of `quota_router_local_usage_reports_total` keeps the shared
usage vocabulary (`timeout`, `rate_limited`, `auth`, `invalid_request`,
`provider_error`, `network`, `unknown`, `none`, `other`): a report describes a
request, a poll error describes an observation.

A provider switch is a session that was pinned to one provider and was routed
to another; a session that kept its provider is not one — not even when the
model alias changed — and a session that was not pinned yet is not one either.
A pin whose alias is no longer in the catalogue names no provider, so there is
no source to report and no switch to count.

The local usage counters count what the database holds: a repeated report of an
attempt that is already stored is accepted, but it wrote nothing, so it is not
counted twice.

The counters reset when the process restarts, as Prometheus counters do. The
gauge family is rebuilt from the persisted poll state on every scrape, so it
survives a restart.

## Labels

Every label comes from a closed vocabulary, so the series count is bounded by
the configuration and not by the traffic:

| label | vocabulary |
|---|---|
| `provider` | a configured provider name; anything else is `other` |
| `alias` | a configured catalogue alias; anything else is `other` |
| `task_class` | `routine`, `coding`, `reasoning`, `none`, `other` |
| `outcome` | `selected`, `no_route`, `error`, the documented usage outcomes, `none`, `other` |
| `error_class` | on a usage report: `timeout`, `rate_limited`, `auth`, `invalid_request`, `provider_error`, `network`, `unknown`, `none`, `other`; on a poll error: the polling vocabulary above |
| `state` | the quota states or the health states |
| `reason` | the closed reason codes listed above |
| `source`, `window` | a short provider-defined token; anything longer or stranger is `other` |

A value outside a vocabulary is reduced to `other` instead of becoming a label:
a session id, a request id, an API key or an error message never reaches the
exposition. `none` means the value was not reported, `other` means it was
reported but is not part of the vocabulary.

The series count is bounded by the configuration — the configured providers and
their quota windows — and not by the traffic: no label carries anything that
grows with the number of requests.

## Queries

Providers that are out of quota:

```promql
quota_router_provider_quota_state{state="EXHAUSTED"} == 1
```

Providers whose quota is unknown, with the reason:

```promql
quota_router_provider_quota_state{state="UNKNOWN"} == 1
and on (provider) quota_router_provider_quota_unknown_reason == 1
```

Providers that stopped being polled:

```promql
quota_router_provider_quota_snapshot_age_seconds > 90
```

Poll failures per provider and class:

```promql
sum by (provider, error_class) (rate(quota_router_poll_errors_total[5m]))
```

Routing outcomes:

```promql
sum by (outcome) (rate(quota_router_route_decisions_total[5m]))
```

Local tokens, per provider — local accounting, not subscription quota:

```promql
sum by (provider, kind) (rate(quota_router_local_usage_tokens_total[15m]))
```

## What is not exposed

- Turn checkpoints and turn migrations. The turn contract
  ([internal/turn](../internal/turn)) is not wired into the controller's runtime
  yet, so there is nothing to count; the migration counters of the routing
  path are the route switches above.
- The API's request log. `quota_router_route_decisions_total` counts decisions,
  not HTTP requests: a rejected request that never reached the selector is not
  a decision.
