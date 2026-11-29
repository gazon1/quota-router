# Performance analysis and the performance preference

Two things live here, and they are deliberately separate:

- **The report** (issue #24) — a read-only, descriptive aggregation of the
  canonical request/outcome events the controller already stores. It says what
  was observed. It does not predict, and it does not change a route.
- **The preference** (issue #25) — a soft tie-break inside the existing
  routing decision, fed by the same events. It is off by default and it can
  only break a tie the operator's own ordering leaves open.

Neither of them invents a measurement. What was not measured is missing, and
missing is never zero.

## The report

```
quota-controller performance [flags]
```

It reads the database the controller writes to (the configured SQLite path,
`--db` overrides it), aggregates the stored events and prints them. It opens
the database without migrating it, never writes to it and never touches
routing state.

| flag | default | meaning |
| --- | --- | --- |
| `--db PATH` | the configured one | database to read |
| `--window DURATION` | `24h` | observation window |
| `--bucket SIZE` | `hour` | trend buckets: `hour`, `day`, `none` |
| `--provider NAME` | — | only this provider |
| `--model NAME` | — | only this configured alias |
| `--task-class NAME` | — | only this task class |
| `--timezone NAME` | `UTC` | timezone the timestamps are presented in |
| `--min-samples N` | `20` | minimum samples per statistic |
| `--max-age DURATION` | `2h` | how old the newest observation may be |

The output is deterministic: the same events and the same parameters produce
the same text. The buckets are always cut in UTC; `--timezone` only changes
how the timestamps are printed.

### What the report counts

- **One logical request counts once.** A retry is a second attempt of one
  request, not a second request. The outcome and the latency of a request are
  the ones of its last attempt, and the attempt count keeps the retry visible.
- **A missing measurement is missing.** A request whose latency was never
  measured is excluded from the percentile it would belong to and counted as
  `missing=`. It is never counted as 0 ms.
- **Percentiles are nearest-rank, no interpolation.** The reported value is a
  value that was actually observed.
- **Nothing is trimmed.** Every eligible sample is included; there is no
  outlier removal and no winsorizing.
- **Dimensions are provider, model (the configured alias) and task class.** A
  task-class breakdown is only broken out when the class has enough samples to
  say something about it; otherwise the aggregate over all classes covers it.

The report prints these rules with every run, because a number without its
rule cannot be read.

### The states

Every group carries a state that says how much it can be trusted:

| state | meaning |
| --- | --- |
| `ok` | at least one of the group's statistics reached the sample minimum |
| `insufficient_samples` | no statistic reached the minimum, so none of them is reported |
| `stale` | the newest observation is older than the freshness bound |
| `no_data` | the group has no observation at all |

The state describes the **group**, not a single statistic. Every statistic has
its own sample threshold: the latency percentiles need `min_samples` latency
measurements, the TTFT percentiles need `min_samples` TTFT measurements, and the
error rate needs `min_samples` requests whose outcome was decided. One
statistic reaching the minimum says nothing about the others, so a group can
report a latency percentile and no error rate at the same time — 25 requests
with a latency measurement of which 5 completed report their latency
percentiles, and their error rate stays `not reported` because only 5 of them
had a decided outcome.

A group whose percentile is not reported prints `p50=not reported p95=not
reported` — never `p50=0ms`. A configured alias without any observation in the
window is listed with `state=no_data`, so an absence is never mistaken for a
good result.

The error rate is printed with its numerator and denominator, and the
denominator counts only the requests whose outcome was decided (completed or
failed). A cancelled, partial or ambiguous request is neither a success nor a
failure, so it is not in the denominator — and a rate with an empty denominator
is `not reported`, not `0`. The report says which of the two reasons applies:
no request had a decided outcome, or there were fewer decided requests than the
configured minimum.

## The performance preference

The preference is a soft tie-break inside the existing decision flow
([internal/routing](../internal/routing)). It is consulted **after** the hard
constraints, **after** a viable session affinity and **after** the configured
provider and model priorities.

What it never does:

- it never overrides a hard constraint (quota, health, capability, task class,
  unavailability window);
- it never overrides a viable session affinity — while the affinity holds, the
  performance stage is not consulted at all, and the decision says so;
- it never overrides an explicit manual override;
- it never reorders what the operator ordered: only candidates the configured
  order does **not** distinguish (the same provider priority, the same request
  preference rank, and either a different provider or the same model priority)
  are compared at all;
- it never switches mid-stream and never replays or probes a provider.

### When a switch happens

The **base** of a comparison is the route performance currently prefers, as
long as that route is still viable and still among the equivalent candidates;
otherwise the configured-order winner is the base. A **challenger** — a faster
candidate, or a provider that recovered — has to beat that base by **every**
configured threshold (absolute and relative, AND semantics), on evidence that
is:

- **comparable**: the same metric, the same task-class scope, the same
  observation window, at least `min_samples` samples and an observation no
  older than `max_age`. A record that fails any of these is UNKNOWN, never
  zero, and never competes with a real measurement;
- **sustained**: the observations behind the score have to be spread over at
  least `sustained_window` (`span` in the decision explanation). A burst of
  requests in one minute is not a sustained advantage;
- **complete**: the read that produced the evidence has to cover the whole
  window. The routing path asks the store for the biggest read it allows
  (`100000` events). A read that hit that bound describes the newest events of
  the window, not the window itself, so it is reported as truncated and is not
  compared at all: the session keeps the route it holds, the hysteresis is
  left alone, the decision says the evidence was truncated, and the preference
  is not reported as having influenced the decision. A biased subset never
  qualifies as evidence about the configured window.

The analysis also bounds how many groups it holds (`200`). An analysis that hit
that bound dropped the groups that sort after it, so an alias whose group was
cut off is indistinguishable from an alias without data — the evidence set is
not the window either. The routing path treats it like a truncated read and
compares nothing; the report says `groups: truncated at 200` instead of
hiding the missing groups.

An exact tie keeps the configured order. A switch starts the **cooldown**:
for `cooldown` afterwards the session may not switch because of performance
again.

The hysteresis state — `{route, switched_at, cooldown_until}` — is persisted
per session. It holds no measurement: the summary is derived from the events
on every decision, so a stored row cannot make the selector read an old number.
A route that the hard constraints removed is dropped from the candidate set
immediately, and the hysteresis resets — a hard-ineligible route is never kept
because of it.

The state belongs to the session: releasing a session deletes its row together
with its route pin, so a session id that is used again inside the retention
period starts without an inherited preferred route or cooldown. A release that
cannot delete that state is not a release: the API reports the failure instead
of claiming success, and the retried release is safe because both deletes are
idempotent.

### The decision explanation

Every decision carries a `performance` block:

| field | meaning |
| --- | --- |
| `considered` | the preference was consulted at all |
| `influenced` | the preference changed the route in this decision |
| `metric`, `window`, `task_class`, `min_samples` | the scope of the comparison |
| `base`, `candidate` | the two compared summaries: alias, provider, score, samples, observation time, span |
| `improvement_ms`, `improvement_ratio` | the difference, absolute and relative |
| `threshold_ms`, `threshold_ratio` | the thresholds the difference had to reach |
| `reason` | what the comparison concluded |
| `blocked` | the rule that stopped an otherwise warranted switch: `sustained_window`, `cooldown` or `truncated` |
| `hysteresis` | the state the decision left behind |

When the preference was not consulted — a manual override, or a session
affinity that retained the route — the block says `considered: false` and
names the reason. A missing explanation would read like an absent measurement.

A truncated read is not a performance decision: `blocked: truncated` and
`influenced: false` say that the preference did not act, that the session kept
the route it holds, and that the hysteresis was left alone.

## Configuration

```yaml
performance:
  enabled: false
  metric: total_latency   # or ttft
  window: 24h
  min_samples: 20
  max_age: 2h
  min_improvement_ms: 50
  min_improvement_ratio: 0.1
  sustained_window: 15m
  cooldown: 30m
```

| setting | default | meaning |
| --- | --- | --- |
| `enabled` | `false` | turns the preference on |
| `metric` | `total_latency` | `total_latency` or `ttft`; the two are never mixed |
| `window` | `24h` | the observation window the summaries cover |
| `min_samples` | `20` | samples a summary needs before it may influence a decision |
| `max_age` | `2h` | how old the newest observation may be |
| `min_improvement_ms` | `50` | absolute improvement a challenger needs; `0` disables it |
| `min_improvement_ratio` | `0.1` | relative improvement a challenger needs; `0` disables it |
| `sustained_window` | `15m` | how far the evidence has to be spread over time |
| `cooldown` | `30m` | how long a session may not switch because of performance |

The cross-field rules apply only when the preference is enabled: `min_samples`
must be positive, at least one of the two improvement thresholds must be
positive, and `sustained_window` must not exceed `window` — a sustained window
longer than the observation window could never be evidenced.

The environment overrides the file:
`QUOTA_ROUTER_PERFORMANCE__ENABLED`, `…__METRIC`, `…__WINDOW`,
`…__MIN_SAMPLES`, `…__MAX_AGE`, `…__MIN_IMPROVEMENT_MS`,
`…__MIN_IMPROVEMENT_RATIO`, `…__SUSTAINED_WINDOW`, `…__COOLDOWN`.

## Limitations

- The report is **descriptive**. It describes what was observed in the window.
  It does not predict future performance, and a number in it is not a forecast.
- It never infers provider quota or health. Quota and health come from the
  pollers, not from the usage events.
- The events are the canonical ones the agent reported
  ([docs/request-telemetry.md](./request-telemetry.md)). A request that was
  never reported is not in the report; the report covers what the controller
  saw, not what happened.
- The read is bounded: at most `100000` events per read. A report that hit
  the bound says `truncated: yes` and covers the newest events of the window.
  The routing path reads with the same bound and refuses to compare evidence
  from a read that hit it. A read that returned exactly the bound counts as
  truncated: the store cannot say whether more events were left out, and
  evidence that may be incomplete is not compared.
- The group set is bounded: at most `200` groups per analysis. A report that
  hit the bound says `groups: truncated at 200` and is missing the groups that
  sort after the limit; the routing path refuses to compare such an analysis
  too, because a cut-off group is indistinguishable from an alias without data.
- The evidence is one installation's traffic. A low-traffic alias stays
  UNKNOWN rather than being compared on two samples.
- Latency and TTFT are different measurements of different things and are
  never compared with each other, and a task-class breakdown is never
  compared with the aggregate over all classes.

## Rolling back

The preference is off by default and is turned off with one setting:

```yaml
performance:
  enabled: false
```

That restores the behaviour of a deployment that never had the preference: the
selector consults nothing, the decision explanation says the performance
preference was not consulted, and the stored hysteresis rows are ignored (they
are pruned with the other session state after 7 days). Nothing else has to be
undone — the events themselves are ordinary usage records and stay readable by
the report.

## Where the code lives

| piece | package |
| --- | --- |
| the aggregation | [internal/performance](../internal/performance) — pure, stdlib only |
| the read | [internal/store](../internal/store) — `QueryUsageForAnalysis` |
| the policy | [internal/routing](../internal/routing) — the tie-break and the explanation |
| the wiring | [internal/application](../internal/application) — reads the events, persists the hysteresis |
| the report | [cmd/quota-controller](../cmd/quota-controller) — `quota-controller performance` |
