# Shadow routing

Shadow routing evaluates the deterministic routing policy on production
traffic, keeps the hypothetical result beside the live decision, and reports
how the two line up. It is the evidence gate for the active-mode decision
(issue #29): a report that says `PASS` is evidence for an operator review, not
an authorization, and nothing here switches the controller into active mode.
The activation procedure and the rollback are in
[routing-modes.md](./routing-modes.md).

Shadow evaluation is part of the routing mode, not a switch of its own. The
controller runs in one of three modes — `manual`, `shadow`, `active` — and the
evaluation branch runs in the `shadow` mode. The default mode is `manual`, so a
deployment that never names a mode makes no automatic selection at all. See
[routing-modes.md](./routing-modes.md) for the mode contract.

## Enabling it

```yaml
routing:
  mode: shadow
shadow:
  min_observation_duration: 24h
  min_correlated_observations: 100
```

The same settings from the environment:

```bash
QUOTA_ROUTER_ROUTING__MODE=shadow
QUOTA_ROUTER_SHADOW__MIN_OBSERVATION_DURATION=24h
QUOTA_ROUTER_SHADOW__MIN_CORRELATED_OBSERVATIONS=100
```

Shadow mode is not a dry run: the policy decision is the live route the agent
receives, and the evaluation records the hypothetical selection beside it. The
evaluation never changes that alias.

**What a `PASS` proves, and what it does not.** A `PASS` proves that the
policy that ran under the configuration that runs now selected the route the
traffic actually used, over a window that is long enough, correlated enough
and free of holes. It does **not** prove:

- that a **suggested but unselected** provider would have performed the same
  way — it was never called, so its latency, its errors and its tokens are
  unknown and are never estimated;
- that the **gateway** is ready for production traffic. The readiness of the
  report is about the routing policy; the readiness of the Bifrost gateway is
  gated by the release checks in
  [bifrost-activation.md](./bifrost-activation.md);
- that the **evidence is complete across restarts**. The counters of the
  writer are process-local, so a window that predates the running process
  cannot be certified complete — the gate says so instead of guessing;
- that the **configuration is the one that will run tomorrow**. The
  fingerprint is the check: after a material change the window has to start
  again.

A `PASS` is evidence for a review. It is not an authorization, and it does
not switch the mode.

Both thresholds are validated at startup: a duration of zero or less, or a
sample count of zero or less, is a startup error. The defaults are
conservative on purpose — a day of traffic and a hundred correlated
observations are evidence a reviewer can read, not a number tuned to make a
report pass. Operators may set them explicitly; the report always shows the
values it applied.

## What it does, and what it does not

Shadow evaluation runs inside the route use case, after the live decision has
been audited and the session pin written. It re-evaluates the *same* selector
with the *same* request and the *same* state snapshot the live decision was
made from. There is no second selection implementation: the shadow branch
calls `routing.Selector.Select` again, and the selector is a pure function of
(request, state).

Because the branch is read-only with respect to live routing:

- the alias returned to the agent is exactly the alias the live path returned;
- no second gateway or provider request is made, no health probe is run, no
  quota is polled and no callback reaches the agent;
- no affinity pin, lease, cooldown, health state, quota state or configured
  priority is written or renewed;
- the evaluation is written **off the response path**: a bounded queue and one
  writer goroutine persist it, so the agent is never delayed by the store. A
  queue that is full drops the evaluation and counts it — a live route is
  never held open for evidence;
- a shadow write that fails is logged and dropped: it cannot fail, delay
  materially or change the live route;
- the operational messages of the branch — a dropped evaluation, a failed
  write — are written by a goroutine of their own, never by the request and
  never by the writer that drains the queue. A logger that blocks holds neither
  the live route nor the drain;
- the loss of an evaluation and its message are coordinated under the lock the
  shutdown takes: a full queue, and an evaluation that arrives after the
  shutdown began. A shutdown therefore cannot slip in between the counter that
  records the loss and the attempt to warn about it. Delivery is still best
  effort — a full message queue or a reporting goroutine that has already
  stopped prevents the warning from being queued, and the counter is what
  remains;
- those messages are best effort and are not durable. They wait in a small
  bounded queue: a message that does not fit is left out, the shutdown does not
  wait for the goroutine that writes them, a message still buffered when the
  process exits is lost, and a logger that blocks for good leaves that goroutine
  behind. The readiness counters are the fact; the log line is the diagnostic;
- no prompt, conversation history, model response, tool argument or secret is
  persisted — only the routing metadata the request contract already carries.

The writer drains its queue on shutdown, before the database closes, so a
queued evaluation is not lost to a closed store.

Shadow evaluations are stored in their own table, `shadow_decisions`, apart
from the live `routing_decisions` and from the affinity tables. They age out
with the routing decisions (`sqlite.retention.routing_decisions`).

Each row carries the shadow decision id, the correlated live decision id, the
session, the timestamp, the policy version and configuration fingerprint, the
requested task class and capabilities, the suggested provider/model/alias (or
none, when the policy found no eligible candidate), the machine-readable reason
code beside its prose — the reason of the selected route, or the reason no
route was found — the rejected candidates with their reasons, and the
state snapshot the evaluation was made from.

When no consistent snapshot can be obtained — the same failure that makes the
live route answer `503` — the evaluation is recorded as `unavailable` with its
reason and **without** a suggestion. A guess without a snapshot would be a
decision dressed as a hypothesis, and it would be compared against decisions
made from unrelated state.

## The report

```
GET /v1/routing/shadow/report
```

The endpoint requires the same bearer token as the other API routes. The
window is bounded by the caller: `?since=<RFC3339>&until=<RFC3339>`. An unset
`since` means one default window (24h) before `until`, an unset `until` means
now. Both bounds are UTC.

The report is read-only and bounded. It reads a window of persisted
evaluations and the request/outcome events of the routes that were actually
used, and aggregates them into fixed sections:

| Section | What it says |
|---|---|
| `window` | The observation window, its length, the span the evaluations actually cover, and how many evaluations and events were read — and whether either read was cut short |
| `policy` | Whether shadow evaluation is running now (`shadow_enabled`), the effective routing mode (`routing_mode`), and the policy versions and configuration fingerprints the evidence belongs to |
| `thresholds` | The configured minimum duration and minimum correlated observations |
| `totals` | Evaluations, completed, unavailable (failures), override backed (excluded), unreadable (excluded, with the reasons why), policy evidence, correlated, uncorrelated, ambiguous |
| `recommendations` | The distribution of the suggestions by alias and provider, including the no-route bucket |
| `comparison` | Matched and mismatched counts against the route actually used, with the reason counts |
| `actual_routes` | Outcomes, error classes, latency, TTFT and tokens, grouped **only** by the route that was actually used |
| `observations` | Quota and health coverage at decision time, with the unknown reasons and the observation timestamps |
| `mismatches` | The disagreements themselves, bounded to 50 entries, with a machine-readable category |
| `writer` | What the shadow writer did: how many evaluations it wrote, how many failed, how many it dropped, how many are still waiting to be written — and the scope of those counters |
| `readiness` | `PASS`, `INSUFFICIENT_DATA` or `FAIL`, with the exact gates and what was observed |

The observed events are read **by decision id**, in bounded batches: an
unrelated request cannot crowd out the events of a decision the report is
about. When a read runs into the store's row cap or the report's event
budget, the `window` section says so (`usage_truncated`), the affected
decisions are counted as ambiguous rather than compared with a partial
evidence, and the `evidence_completeness` gate fails. An incomplete read is
never presented as a complete one. The decisions the report never reached are
ambiguous as well: it did not establish that their requests were uncorrelated,
it stopped reading them.

The evaluations are read with a bound too: the report reads one evaluation
more than it analyses, so a window that holds more evaluations than the limit
is visible instead of being silently cut down to the newest ones. When that
happens the `window` section says so (`evaluations_truncated`) and the
`evidence_completeness` gate fails: the report analysed a sample of the
window, not the window.

The `writer` counters are **process-local**: they cover the writes of the
running process and reset on a restart, so they say nothing about a window
that predates it. The section names its scope (`scope`) and when the writer
started (`started_at`) for that reason. A reset counter is never read as
proof that an earlier window was complete — and the completeness gate holds
the report to it: a window that opens before the writer started cannot be
certified complete, and the gate says how much of the window the writer never
saw. The other end of the window is held to the same rule: a window that ends
after the report was produced asks about evaluations that have not happened
yet, so it cannot be certified complete either. A deployment with no writer at all — a mode other than `shadow` — has no writer
information and cannot certify completeness either.

An evaluation that the writer has accepted but not written yet is counted as
`pending`. It is not a hole — it is on its way to the store — but it is not
evidence either, so the completeness gate holds the report to it as well: a
window that still has an evaluation on its way cannot be certified complete.
The writer timestamps an evaluation when it accepts it, so an evaluation that
belongs to the window is either in the store or counted as pending: the two
cannot come apart.

The report knows *which* window an outstanding evaluation belongs to. It closes
the window before it takes the writer state and before it reads the
evaluations, so an evaluation the writer accepts after that carries a later
timestamp and lies outside the window. The writer reports the timestamp of the
oldest outstanding evaluation (`oldest_pending_at`) and of the newest one
(`newest_pending_at`), and the completeness gate holds a window back only
while an evaluation **of that window** is still being written: an evaluation
that was accepted after the window closed belongs to a later window, and one
that was accepted before the window opened belongs to an earlier one. Neither
says anything about this window.

### Readiness gates

| Gate | Demand | Not met |
|---|---|---|
| `policy_evidence` | The evidence comes from requests the policy routed on its own | `INSUFFICIENT_DATA` |
| `config_consistency` | Every evaluation in the window was made under one configuration, and that configuration is the one the controller runs now | `INSUFFICIENT_DATA` |
| `observation_duration` | The evaluations in the window span at least the configured minimum duration | `INSUFFICIENT_DATA` |
| `correlated_observations` | At least the configured minimum number of evaluations are correlated to an observed request | `INSUFFICIENT_DATA` |
| `evaluation_failures` | No evaluation failed for want of a consistent snapshot | `INSUFFICIENT_DATA` |
| `evidence_completeness` | No evaluation was dropped or failed since the writer started, no evaluation of the window is still waiting to be written, no observed event was truncated, no evaluation was left unread, and the writer covered the whole window | `INSUFFICIENT_DATA` |
| `policy_reproduction` | Every evaluation of policy evidence suggests the same route (alias and provider) its live decision returned | `FAIL` |

The dropped and the failed evaluations are counted since the writer started and
not only inside the window. The writer keeps a process-local count and does not
remember when a loss happened, so one drop in the life of the process keeps the
`evidence_completeness` gate from being met until the controller restarts. The
`writer` section says how much of the life of the process the counts cover: the
scope (`process`) and the time the writer started (`started_at`).

### The gates that state an invariant

The `policy_evidence` gate states an invariant rather than adding a demand of
its own: a correlated evaluation is always an evaluation of policy evidence,
so the gate follows from `correlated_observations` and never refuses a window
that the other gates accept. It is reported because a window without policy
evidence is the first thing to look at when a deployment is refused, and
because it names the denominator every other evidence counter is read from.

### The evidence must describe the running configuration

Every evaluation stores the fingerprint of the configuration it was made under,
and the report names the fingerprint of the configuration the controller runs
now (`policy.current_config_fingerprint`). The `config_consistency` gate is met
only when the window holds exactly one configuration fingerprint and it is that
one.

The reason is that the evidence answers a question about the policy that is
deployed. A window that mixes configurations blends two policies, and a window
collected before a material configuration change describes a policy that is no
longer running — it can look perfect and still say nothing about the policy
that would take over the traffic.

So after every material configuration change — a model added or removed, a
provider priority changed, a quota threshold moved, a performance setting
changed — the observation window has to **start after the change**: the old
evidence does not carry over. The fingerprint makes this checkable from the
outside, without reading the logs: compare `policy.config_fingerprints` with
`policy.current_config_fingerprint`, and read the window bounds against the
time of the change.

### Overridden requests are not evidence
A request that names its route with an explicit override answers no policy
question: the route came from the caller, not from the policy. The shadow
branch still evaluates such a request — the evaluation must reproduce the live
decision — and the record is kept, because it is the audit trail of what the
caller asked for. But it is **not** evidence of what the policy would have
selected.

So an override-backed evaluation is counted in `totals.evaluations`,
`totals.completed` and `totals.override_backed`, and it is excluded from
everything the readiness is read from:

- it is not a correlated observation (`totals.correlated`), and its observed
  attempts are not in the outcome summaries;
- it is not a policy reproduction: it is neither a match nor a mismatch, and
  it never makes the `policy_reproduction` gate fail;
- it is not in the recommendation distribution, and it does not stretch the
  span of the evidence the duration gate is measured on.

The record says so in a column of its own (`override_requested`), beside the
payload and not inside it, so the classification survives a payload that
cannot be decoded. The classification is the union of what the sources say: an
evaluation that any of them calls override-backed is excluded. A record that
contradicts itself about the override is therefore excluded too — the safe
direction, since counting it would be the unsafe choice.

The column is backfilled when the migration that added it runs: the records
written before it existed are classified from their payload, so a legacy record
that carried an override is not counted as policy evidence after the upgrade. A
legacy payload that cannot be read is **not** classified retrospectively — the
marker says nothing about it, and the record is excluded from the evidence as
unreadable anyway.

### An evaluation that cannot be read is not evidence either

An evaluation whose stored payload cannot be decoded says nothing about the
policy: the report cannot know what it observed, what the policy suggested or
how the decision ended. A payload that decodes into nothing counts as unreadable
too: `null` and `{}` are valid JSON that holds no decision, so they say just as
little as a damaged payload. A payload that decodes but holds no result is
unreadable as well: a payload that names a policy version and an id and
nothing else is the identity of a decision, not the decision. And a payload
that contradicts the record it is stored with is unreadable: the suggestion the
record carries and the one the payload holds have to be the same selection, so
a record that disagrees with itself cannot stand in for evidence either.

The reasons are counted in `totals.unreadable_reasons`, so an operator knows
which of them to fix:

| Reason | What it means |
|---|---|
| `missing_payload` | the record carries no payload at all |
| `malformed_payload` | the payload is not valid JSON |
| `no_identity` | the payload names neither a policy version nor a decision id |
| `no_result` | the payload holds no outcome of an evaluation |
| `identity_mismatch` | the payload contradicts the record it is stored with: the policy version, the selected route, the reason, the decision id or the shadow id |

The decision id is compared conditionally: the payload holds the id of the
decision the branch made, and the record names the live decision the evaluation
belongs to. The two are the same id only when the branch reproduced the live
route — a branch that suggested another route has an id of its own, and that is
not a contradiction. The shadow id is the third copy of that identity: it is
built from the live decision id, so a record whose shadow id does not carry the
decision id it names is a record whose copies were changed together, and the
agreement of the other two says nothing about it.

Such an evaluation is counted in
`totals.evaluations` and `totals.completed` and in `totals.unreadable`, and it
is excluded from the evidence exactly like an override-backed one — it is no
correlated observation, no policy reproduction and no recommendation.

The two questions are independent: an evaluation that is override-backed *and*
unreadable is counted in `totals.unreadable` as well as in
`totals.override_backed`. Naming the route does not make the record readable,
and a record that cannot be read is a hole in the window whatever else it says.

The `evidence_completeness` gate is not met while a single evaluation is
unread, and it says how many there were. A window with a hole in it cannot
certify the policy.

`totals.policy_evidence` is what is left of the completed evaluations once
the override-backed ones and the unreadable ones are removed, and it is the
number every count above is computed on. A deployment whose traffic is
entirely made of overridden requests therefore reports `policy_evidence: 0`,
the `policy_evidence` gate is not met, and the report cannot read `PASS` —
however consistently the overrides matched the routes that were used.

The totals of the window relate to each other like this:

- `evaluations = completed + unavailable`;
- `completed = policy_evidence + excluded`, where the excluded evaluations are
  the completed ones that are no policy evidence; their number is
  `completed - policy_evidence`;
- `correlated + uncorrelated + ambiguous = policy_evidence`;
- the recommendation distribution sums to `policy_evidence`, and every share
  is a fraction of it.

`override_backed` and `unreadable` are the two reasons a completed evaluation
is excluded, and they may overlap: an evaluation that named its route *and*
whose payload cannot be read is counted in both. The two totals together are
therefore not the number of excluded evaluations, and the excluded number is
the one the report states in the gate.

The duration gate is measured on the **evaluations**, not on the requested
window: a day-long window that holds ten minutes of evaluations is ten
minutes of evidence, and the report says so in `window.observation_span_seconds`
however wide the window was. The span is the span of the evaluations that
carry evidence: a failed evaluation observed nothing, an override-backed
evaluation says nothing about the policy and an evaluation that cannot be
read cannot be judged, so none of them stretches the evidence the gate is
measured on.

A threshold is never treated as satisfied by records that are missing,
uncorrelated, stale or failed: only evaluations that completed and correlated
count towards the correlated-sample gate.

Leaving the shadow mode stops the collection, not the reading. The report always
works, and a window whose evidence was collected in the shadow mode still shows
that evidence; the `policy` section says whether shadow evaluation is running
now. A window with no evaluations at all says so — and if the mode is not
`shadow` and the window holds no evaluations, the readiness says
`INSUFFICIENT_DATA`: "shadow evaluation is not running: the routing mode is not
shadow".

## How to read it

The report compares two different things and keeps them apart.

**The suggestion is counterfactual metadata.** The suggested route was never
called. The report therefore never attributes the actual request's latency,
tokens or success to a suggested provider when it differs from the route that
was used, and it never computes a winner from the suggestion distribution.

**The outcomes belong to the route that was actually used.** A route is an
alias *and* the provider behind it: the same alias served by two providers is
two routes, and the report never merges them. `actual_routes` is grouped by
that pair. A request that cannot be tied to an evaluation is `uncorrelated` and
is excluded from the matched comparison; a request whose attempts used more
than one route is `ambiguous` and is excluded too, because the route actually
used cannot be named — and its observed attempts are excluded from the outcome
summaries as well, because an attempt whose route cannot be named belongs to no
route. The suggestion is compared against the route that was used the same
way: the same alias behind another provider is a different route and a
mismatch, not a match.

**Unknown is unknown.** A missing, stale, unsupported or ambiguous observation
is counted as unknown, with its reason. It is never turned into a zero, a
success or a healthy provider. The `observations` section labels the timing
difference between the decision-time snapshot and the report, so a snapshot
taken before the request is never read as a post-request one.

**Sparse data says so.** Every aggregate carries its sample count, and the
`confidence` field of a route is `insufficient_data` until it has as many
attempts as the configured sample threshold. `INSUFFICIENT_DATA` is the honest
answer for a thin window; it is not a failure of the policy.

## Limitations

- Shadow mode measures the *policy*, not the providers. It says what the policy
  would have selected and whether the traffic that ran matches it. It says
  nothing about how a suggested provider would have performed — the system did
  not call it.
- The correlation is only as good as the reports that arrive. A request whose
  usage report arrives late, is duplicated or names no decision stays
  uncorrelated.
- The evidence can have holes. An evaluation the writer could not store — a
  full queue, or a write the store refused — an observed event the report
  could not read and an evaluation the report never read are holes in the
  window. All are counted, all are shown, and the `evidence_completeness`
  gate fails while they are there.
- The writer counters are process-local. They cover the writes of the running
  process and reset on a restart, so they cannot show that a window that
  predates the process was complete. The report names their scope instead of
  pretending they cover the window, and the completeness gate holds a window
  that the writer did not cover to `INSUFFICIENT_DATA`.
- The shadow policy is the deployed policy. The report re-evaluates the same
  selector on the same snapshot, so `policy_reproduction` is a self-consistency
  check: it proves the shadow branch still behaves like the live path. It does
  not measure how an alternative routing policy would behave — a second,
  independently configured shadow policy is not implemented, and the report
  never invents one.
- The evidence is per configuration. The report names the policy version and
  the configuration fingerprint the evaluations were made under, so a window
  that mixes configurations is visible rather than blended.
- A `PASS` report is evidence for an operator review. Enabling the active mode,
  overriding a route manually and rolling back are documented in
  [routing-modes.md](./routing-modes.md).

## See also

- [routing-decision-history.md](./routing-decision-history.md) — the live
  decision history the shadow evaluations are compared against
- [routing-modes.md](./routing-modes.md) — the routing mode contract, the
  activation procedure and the rollback
- [request-usage.md](./request-usage.md) — the request/outcome events that
  carry the observed outcomes
- [api.md](./api.md) — the HTTP surface
