# Review log — PR #143 (issue #137)

Reviews of this pull request by an independent model (ChatGPT, via `10x-chat`),
in two isolated roles per round. This file records what each round found and
what the coding agent did about it, so the adjudication is auditable rather
than implied. It is not a substitute for the review: the raw answers are quoted
or summarised with their severity, and a finding is only closed when the current
code proves it.

Roles: **A** = correctness, regressions, security, edge cases. **B** =
architecture, maintainability, compatibility, scope discipline. Each role runs in
a fresh conversation and never sees the other's answers.

> **History note (2026-12-17, #189).** This log is the record of a past review
> of the spike of the proxy baseline. The spike, the harness it names and the
> decision record it cites were removed with the operator decision of 2026-12-17;
> see the git history and #189. The names below are the record of that review,
> not a part of the deployment.

Target: PR #143 - `https://github.com/gazon1/quota-router/pull/143`, base
`efc1568` (`main`), branch `137`. Each round below names the head it
reviewed. The rounds are cumulative: a round that produced findings was folded
into the next commit, so the head the pull request carries is the head of the
last round plus that round's fixes. The change is an architecture spike: a
throwaway Docker/LiteLLM harness under `deploy/litellm-spike/` and the
decision record `docs/litellm-inprocess-routing-adr.md`. No production Compose
file, config, credential, dependency or routing behaviour changes.

## Round 1 — head `c90f1c3`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 18 (1 BLOCKING, 9 MAJOR, 8 MINOR) |
| B | not run | — |

Role A's verdict box: **1 BLOCKING, 9 MAJOR, 8 MINOR**. Its summary of what it
would fix, in its own order:

1. the rollback deadlock,
2. empty candidates must fail closed unconditionally,
3. affinity candidate membership and per-session concurrency,
4. state schema validation and version immutability,
5. every important probe claim must be an actual assertion,
6. the committed report must be protected from partial runs.

Findings 17 and 18 were captured verbatim; the CLI printed only the tail of the
answer, so findings 1–16 were not captured in full. They are covered by the
six items above, each of which was checked against the code and fixed.

| Finding | Severity | Resolution |
|---|---|---|
| The rollback branch published the version while holding the store lock; the lock is not reentrant, so the poller deadlocked and every request that read the snapshot hung | BLOCKING (A) | fixed — the version is published outside the lock; `deploy/litellm-spike/test_spike_plugin.py` reproduces the deadlock and fails without the fix |
| Empty candidates were served unless `SPIKE_REJECT_EMPTY=1` was set, so the default configuration left the bypass open | MAJOR (A) | fixed — the refusal is the default; the probe asserts the default (500, zero upstream calls) and the guardrail-disabled case (200, one upstream call) separately |
| A session pin was keyed by the session id alone, so a request for another model group could drop or inherit it | MAJOR (A) | fixed — a pin belongs to the session **and** the candidate set (the model group) it was made in; round 6 sharpens what "the model group" means for the plugin |
| The read-decide-write of the pin was not atomic; two concurrent turns of one session could both read "no pin" | MAJOR (A) | fixed — one lock covers the whole read-decide-write |
| An unknown quota window was accepted by the state validation | MAJOR (A) | fixed — an unknown window key is rejected |
| The same version could carry different content under the request path | MAJOR (A) | fixed — the store keeps a digest; a changed document under the same version drops the snapshot |
| The probe recorded outcomes instead of asserting them: endpoint invocation, every fail-closed status, the default-model escape, the retry lanes, the bypass lanes, the coherence counters, the restart, the invalid override and the SSE sequence | MAJOR (A) | fixed — every one of them is an assertion now; the probe exits non-zero when one does not hold |
| The failing stream emits three chunks, not two | MINOR (self) | fixed — the ADR and the fit probe agree |
| The poller read the state file 18 times, not 16 | MINOR (self) | fixed |
| Acceptance criterion 7 names an UNKNOWN quota, but no end-to-end case existed | MINOR (self) | fixed — the `unknown_quota_moves_route` case |
| A partial run (`SPIKE_ONLY`) wrote `status: PASS` and overwrote the committed fixture | MINOR (A17) | fixed — a partial run writes `spike-report-partial.json` with `status: PARTIAL` and never touches the canonical fixture |
| Expired pins were only removed when that session id was queried again, so the dict grew without bound | MINOR (A18) | fixed — the expired pins are pruned on every update |

## Round 2 — head `a72750e`

Both roles ran, in separate conversations, on the same head.

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 4 (4 MINOR) |
| B | changes requested | 3 (2 MAJOR, 1 MINOR) |

| Finding | Severity | Resolution |
|---|---|---|
| `PARTIAL_REPORT` was referenced in `probe.py` but never defined, so every `SPIKE_ONLY` run died with a NameError instead of writing the partial report | MINOR (A) | fixed — the constant is defined next to `REPORT`; a partial run writes `spike-report-partial.json` with `status: PARTIAL` |
| The state validation accepted an UNKNOWN quota that carried window values, contradicting its own invariant | MINOR (A) | fixed — an unknown quota must carry no window values; a unit test covers it |
| The ADR claimed that every number is asserted, but the poller's read count is observed, not asserted | MINOR (A) | fixed — the ADR says so: what the probe asserts is that the request path never reads the file |
| The concurrent-affinity case submitted 8 turns but only checked that the observed lanes agreed; it never proved that all 8 turns reached the upstream | MINOR (A) | fixed — every turn must answer `200` and exactly 8 upstream calls must be observed |
| The responsibility matrix assigned task compatibility to the plugin without disclosing that the spike uses one process-wide task class (`SPIKE_TASK_CLASS`), so a request-specific task class is not proved | MAJOR (B) | fixed — the matrix entry says so and "Not proved here" names the open contract |
| The responsibility matrix assigned the manual override to the plugin without disclosing that the spike's override arrives in the snapshot, not in the request, so the request-level override of #17 is not proved | MAJOR (B) | fixed — the matrix entry says so and "Not proved here" names the open contract |
| The freshness check rejected old observations but accepted arbitrarily future-dated ones | MINOR (B) | fixed — an observation more than 60 seconds in the future fails closed, the same bound as the #142 policy; the probe asserts the case and the unit test covers the boundary |

## Round 3 - head `9ed55c7`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 3 (1 BLOCKING, 1 MAJOR, 1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The plugin chooses by `litellm_params.model`, so two deployments of one model group that share a provider model are one identity to it; the spike used distinct identities and did not establish that per-deployment filtering works for the shipped catalogue | BLOCKING (A) | fixed - a new probe scenario puts two deployments with the same provider model into one group and measures it: the plugin received **2 candidate entries and 1 distinct identity**, and the plugin cannot choose between them. The ADR verdict row now says **GO** when the deployments of a group carry distinct provider models and **NO-GO** when they share one, and a guardrail forbids a group that holds two deployments with the same `litellm_params.model` |
| The endpoint-coverage check compared the length of the asynchronously flushed audit file, so a record of an earlier request could arrive during the next one and prove nothing | MAJOR (A) | fixed - the audit record carries the start time of the decision, and the probe now waits for a record that started after the request was sent |
| The review log named `c90f1c3` as the target head while the pull request carried another one | MINOR (A) | fixed - the log names the head of every round and says that the rounds are cumulative |

## Round 4 - head `6a60f47`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 2 (1 MAJOR, 1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The snapshot was read before the pin lock was taken, so read-decide-write was not atomic with respect to the snapshot: an older snapshot could drop a pin that a newer snapshot had established | MAJOR (A) | fixed - the snapshot is read inside the pin lock, so the snapshot, the pin and the decision are one critical section; a unit test fails without the fix |
| The pins had a TTL but no maximum cardinality, so a stream of new session ids could grow the process without limit | MINOR (A) | fixed - the number of live pins is bounded; a new pin evicts the one that expires first, and a unit test covers it |

## Round 5 - head `d19e49b`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 2 (2 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The pin key is the candidate set, which is a proxy for the model group: two groups with the same deployments would share one pin, and the public `RoutingContext` carries no model-group field to key on | MINOR (A) | fixed by disclosure - the pin is scoped to the **candidate set**, the plugin's comment says so, the ADR guardrail says so and names the catalogue rule that keeps each group's deployment set distinct, and a unit test documents that two groups with the same candidate set share the pin |
| `SPIKE_ONLY` accepted an unknown scenario name and exited `0`, so a typo in the scenario list looked like a successful partial run | MINOR (A) | fixed - an unknown scenario name is rejected with a message on stderr and exit code `2`, before the probe starts anything |

## Round 6 - head `1558fec`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 2 (2 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The rollback guard is process-local: the version high-water mark starts at zero on every plugin start, so a restart accepts an older document again | MINOR (A) | fixed by disclosure - the plugin comment says the mark is process memory, the guardrail says the guard holds for the lifetime of one plugin process, and "Not proved here" names the limit and the requirement (a production implementation must persist the mark; a spike may not add a datastore) |
| Some report values were recorded but not asserted: the endpoint statuses and the number of candidate entries of the shared-identity group, while the ADR claims that every number is asserted | MINOR (A) | fixed - the probe now asserts the expected status of every endpoint (`200` for chat, `404` for the OpenAI-shaped ones, `500` for rerank and for the deployment-id request), asserts that the shared-identity group reaches the plugin as **2 candidate entries** and that it is served with **one** upstream call, and the ADR names the two values that stay observations (the poller's read count and the lane that served the shared identity) |

## Round 7 - head `e75bac3`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 2 (1 MAJOR, 1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The endpoint coverage proved invocation, not the decision: the probe never checked that the plugin saw the real candidates and applied its decision on `/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/responses` and `/v1/rerank`, so acceptance criterion 2 was incomplete | MAJOR (A) | fixed - on every endpoint the probe now reads the audit record of that request and asserts the candidates the plugin saw and the deployment it chose; the deployment-id request is asserted to arrive with no candidates and no selection, and the ADR says that the decision (not only the invocation) was checked on every surface while the harness fails the request afterwards |
| Two reported values were derived but not asserted: the versions the decisions used and the deployment the restarted proxy chose | MINOR (A) | fixed - the coherence scenario asserts that every published version took at least one decision and that no decision used a version that was never published, and the restart case asserts that the restarted proxy chose the eligible deployment again |

## Round 8 - head `ed1004a`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MAJOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The pinned branch of the policy checks only durable failures, so a pin can select a deployment whose quota observation went UNKNOWN, although the ordinary eligibility calculation excludes it | MAJOR (A) | not a defect but an unstated rule - the spike keeps the #19 contract the Go selector already implements: the pin is held while the pinned route was eliminated only by **transient** stages (`heldThroughTransient` in `internal/routing/affinity.go`, an unknown quota is transient in `internal/routing/filter.go`, and `TestSelectAffinityHeldThroughTransientExclusions` expects the pinned route for its "unknown quota" case). The rule is now stated in the ADR (evidence table, guardrail), the probe measures it (a new case: the pinned deployment's quota becomes UNKNOWN and the pin is held), and a unit test pins the behaviour |

## Round 9 - head `911f711`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The ADR says an UNKNOWN quota is refused, but the Go selector has an explicit opt-in: an operator can accept a provider that documents no quota source at all (`routing.unknown_quota_opt_in`), and the spike has no equivalent | MINOR (A) | fixed by disclosure - the responsibility matrix row for the UNKNOWN policy names the opt-in as a parity requirement for #138, and "Not proved here" states that the spike refuses every UNKNOWN quota and does not claim the opt-in |

## Round 10 - head `a201d7d`

| Role | Verdict | Findings |
|---|---|---|
| A | **approve** | 0 |
| B | changes requested | 1 (1 MINOR) |

| Finding | Severity | Resolution |
|---|---|---|
| The responsibility matrix overstates what the spike establishes for capabilities and for the priority order: the policy models one task class and one scalar priority per deployment, while #17 filters on the catalogue capabilities (streaming, tool calling, structured output) and orders by provider priority first and model priority inside a provider | MINOR (B) | fixed by disclosure - the two matrix rows name what the spike does not model (capabilities, the two-level priority order), and "Not proved here" states both as parity work for #138; the implementation and the differential tests stay out of this spike |

## Round 11 - head `cdbbf4e`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The spike applies a valid manual override before it looks at the session pin, so an override can replace a viable lease; the Go selector refuses an override that conflicts with the session's lease (`overrideAffinityConflict` in `internal/routing/override.go`) | MINOR (A) | fixed - the policy now refuses an override that names another route than the session's viable lease, with the stable reason code `override_affinity_conflict`; a unit test covers the conflict, the cases that must still apply the override (no lease, the lease names the same route, the lease is gone for a durable reason) and the probe measures it (`override_conflicts_with_the_lease`: `500`, zero upstream calls) |

The same round also re-read the architecture notes that followed the ADR: the
pinned image exposes a second public extension point
(`CustomRoutingStrategyBase` in `litellm.types.router`) that could choose a
deployment by id and lift the shared-identity NO-GO of the plugin path, and
several workers would each hold their own snapshot version and pins. Both are
now stated in the ADR - the first as a follow-up that needs its own spike, the
second as the concrete reason the lease needs a shared store.

## Round 12 - head `46f5198`

| Role | Verdict | Findings |
|---|---|---|
| A | **approve** | 0 |
| B | changes requested | 2 (2 MINOR) |

| Finding | Severity | Resolution |
|---|---|---|
| The global stale-snapshot check returns before the session pin, so a pinned session cannot keep its route when the observation goes stale; the Go selector treats a stale observation as transient and holds the lease (`docs/session-affinity.md`, `heldThroughTransient` in `internal/routing/affinity.go`) | MINOR (B) | fixed by narrowing - the spike's snapshot carries one observation time for the whole document, so a stale document is an unusable global state and fails closed for every session. The ADR now says that the in-process pin is a lease equivalent for the transient eliminations the snapshot can express, **not** for a stale observation, and that closing that gap needs the per-signal timestamps of a production snapshot (#138). A unit test (`test_a_stale_snapshot_fails_closed_even_for_a_pinned_session`) pins the behaviour |
| The introduction claimed that the last recorded round is the head the pull request carries, but the last round was `cdbbf4e` while the head was `46f5198` | MINOR (B) | fixed - the introduction now says what a round means (a round names the head it reviewed, and a round with findings is folded into the next commit), so the log cannot claim a head it does not review |

The same round carried the architecture notes that followed the ADR into the
record: **#140 is not resolved** by this verdict (the poller may move only
together with a proven mechanism that hands the snapshots to the owner of the
routing decision; if the Go selector keeps the route-level choice, it keeps the
quota state too), the plugin decides **inside** the model group the caller named
and cannot choose between the route aliases, the pin table's bound is a memory
bound and not a lease guarantee (a live pin can be evicted), the snapshot's
freshness model is a condition of #138 rather than a proved fact, and the next
spike has to compare `RoutingPlugin`, `CustomRoutingStrategyBase` and the
sub-router on the pinned digest before anything is moved.

## Round 13 - head `3966404`

| Role | Verdict | Findings |
|---|---|---|
| A | **approve** | 0 |
| B | changes requested | 1 (1 MAJOR) |

| Finding | Severity | Resolution |
|---|---|---|
| The probe does not exercise LiteLLM's fallback or its own priority order, so acceptance criterion 6 (retries, fallbacks, priority failover, streaming) was only half demonstrated: the "no cross-group fallbacks" guardrail was a configuration recommendation, not a measured behaviour | MAJOR (B) | fixed - the probe grew a `fallbacks` scenario: with a cross-group fallback configured, the request is **replayed** to the other group (two upstream calls, one per group, and the plugin decides the fallback group as well), and when the fallback group is not eligible the fallback fails closed in the plugin (`No deployments left after routing-plugin filtering`, zero calls to the other group, the client sees the original `429`). The probe also asks the pinned image for its routing strategies and asserts that **none** of them is priority-based, so the priority order of #17 can only live in the plugin. The ADR carries the three cases, and the guardrail now cites the measurement instead of recommending it |

## Round 14 - head `1d75bbb`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MAJOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The new routing-strategy assertion only enumerates `RoutingStrategyName` and rejects the names containing "priorit", so it does not establish that LiteLLM lacks native priority routing: the image has priority routing groups (`routing_groups` with `routing_strategy: "priority"` and `model_priorities`) and a deployment `order` field, which are separate from the strategy names. The ADR's conclusion about the priority ownership was therefore not established | MAJOR (A) | fixed by measurement - the probe grew a `priority` scenario that runs the native priority routing group of the pinned image: the group hands the plugin **one** candidate set holding the deployments of both model groups, the plugin's own order decides (swapping LiteLLM's priority numbers changed nothing), the group's failover **replays the request** to the same deployment (two upstream calls, `503` to the client), and an excluded deployment is never called. The ADR now carries the three cases, the verdict table names the routing group as a route-level mechanism that does not satisfy the no-replay contract, the guardrail keeps routing groups out of the production config, and the follow-up compares the remaining mechanisms (`CustomRoutingStrategyBase`, sub-router) against the two that are measured now |

## Round 15 - head `d518f41`

| Role | Verdict | Findings |
|---|---|---|
| A | **approve** | 1 (1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The priority replay scenario asserts only that at least two upstream calls happened and that every lane was `b`; it does not assert exactly two calls and exactly two plugin decisions, while the fixture and the ADR present two calls as a measured result | MINOR (A) | fixed - the scenario now asserts exactly two upstream calls, exactly two plugin decisions and that both decisions selected the same deployment; the same holds for the excluded-deployment case |

The round also verified the previous round's finding: the native priority routing
group of the pinned image hands the plugin one candidate set over two model
groups, the plugin's own order decides (swapping LiteLLM's priority numbers
changed nothing), the group's failover replays the request to the same
deployment, and an excluded deployment is never called.

## Round 16 - head `b077e85`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The excluded-deployment priority failover case asserts exactly two upstream calls but never reads the plugin audit, so the requirement of the previous round (exactly two plugin decisions, both selecting the same deployment) is still open for that case | MINOR (A) | fixed - the case now waits for the two audit records, asserts that there are exactly two and that both selected the same deployment, and the report carries the decisions |

## Round 17 - head `97d6f40`

| Role | Verdict | Findings |
|---|---|---|
| A | changes requested | 1 (1 MINOR) |
| B | not run | - |

| Finding | Severity | Resolution |
|---|---|---|
| The coherence scenario does not prove the ADR's claim that every published version took a decision: version 1 is published but excluded from the required set, and `wait_audit(22)` only checks a minimum, so the probe could pass with a different decision count | MINOR (A) | fixed - the scenario now insists on exactly 22 decisions after the audit has settled, names version 1 as the baseline published before the concurrent experiment and keeps the coverage requirement on the versions of the experiment (2 through 11); the ADR now states the same |

## Round 18 - head `ebdb9f0`

| Role | Verdict | Findings |
|---|---|---|
| A | **approve** | 0 |
| B | **approve** | 0 |

Both roles reviewed the head `ebdb9f0` and approved it: the coherence finding
of round 17 is closed, the spike is still isolated from production, and the
responsibility matrix, the guardrails and the "not proved" list answer the
governing issue. The head that carries this entry differs from the reviewed
head only by this paragraph.
