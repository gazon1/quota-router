# ADR: in-process route selection in the LiteLLM Proxy

Issue: [gazon1/quota-router#137](https://github.com/gazon1/quota-router/issues/137)
Date checked: **2026-12-07**
Pinned image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is an architecture decision, not a migration. No production Compose file,
credential, config, dependency or routing behaviour changed. Every experiment
below ran against a temporary config on the pinned image with a deterministic
local provider double.

Reproduce:

```sh
sh deploy/litellm-spike/run-spike.sh
```

The probe writes `docs/fixtures/litellm-spike/spike-report.json`. The pure
policy is unit tested without Docker by
`deploy/litellm-spike/test_spike_policy.py`, the plugin itself by
`deploy/litellm-spike/test_spike_plugin.py`. A partial run
(`SPIKE_ONLY=...`) writes `spike-report-partial.json` and never overwrites
the committed fixture.

## Verdict: PARTIAL GO

The public `RoutingPlugin` extension point on the pinned image can own the
per-request **hard constraints and the deterministic selection** without
LiteLLM bypassing the decision. It cannot own the **durable route lease** of
#19, and LiteLLM's own `session_affinity` cannot be combined with it at all.

| Area | Verdict | Basis |
|---|---|---|
| Quota, health, schedule and reserve filtering inside the Proxy | **GO**, conditional on the snapshot contract | plugin narrows the candidate set; an exhausted route is never called - but the spike's snapshot carries one observation time for the whole document, while #17 dates every signal separately; the per-signal freshness contract is a condition of #138, not a proved fact |
| Deterministic selection and manual override inside the Proxy | **GO** | priority order applied; an invalid override, and one that conflicts with the session's lease, are refused, not rerouted |
| Choosing between two deployments **of one model group** | **GO** when the deployments carry distinct `litellm_params.model` values, **NO-GO** when they share one | two deployments that share a provider model are one candidate identity to the plugin: it cannot choose between them, and an excluded identity takes out both |
| Fail-closed behaviour (plugin error, empty, stale, corrupt, missing state) | **GO** | every case: `500`, zero upstream calls |
| Durable route lease and session pin (#19) | **NO-GO in-process** | the pin is in-memory and dies with the process; LiteLLM's native affinity conflicts with the plugin |
| The route-level choice inside the Proxy | **not proved, not needed for this verdict** | a routing group hands the plugin the deployments of several model groups (measured), so it is not structurally impossible - but the group's failover replays the request, so it does not satisfy the no-replay contract |
| Full Controller replacement | **NO-GO for now** | the lease, the route-level choice and the audit trail are still Go's |

So the Controller keeps the lease and the route-level choice; the Proxy gains
the per-route decision - as long as the deployments of a model group carry
distinct provider models, because that is the identity the plugin decides on.
The decision happens **inside** the model group the caller named: the plugin
cannot choose between the route aliases (`fast`, `free-coding`, `minimax`,
`cmd`), only between the deployments of that group.

**#140 is not resolved by this verdict.** The spike proved that a background
poller can feed an in-process snapshot without touching the request path; it
did not prove that the MiniMax adapter can be moved, and it did not answer
who owns the quota state once the poller moves. The Go Controller therefore
remains the owner of the quota observation, the route-level choice, the lease
and the audit. Moving the poller alone is allowed only together with a proven
mechanism that gives the owner of the routing decision the snapshots it
needs: if the Go selector keeps the route-level choice, it keeps the quota
state too. #138 is justified only in the narrowed form described below, and
only after the lease question is settled explicitly.

## The extension contract on the pinned image

| Check | Result |
|---|---|
| Image | `v1.110.0` resolved to `sha256:4295b064...b883c3`; the probe exits if the digest differs |
| Public API | `litellm.types.router.RoutingContext` and the `RoutingPlugin` protocol (`async run(context) -> context`) |
| Configuration | `router_settings.plugins: ["spike_plugin.plugin"]`; the module is imported from a file next to `/app/config.yaml` |
| Context fields | `raw_messages`, `structured_messages`, `candidate_models`, `metadata`, `signals` |
| Candidate identity | `litellm_params.model` of the deployments in the model group, `openai/spike-upstream-a` and `openai/spike-upstream-b` in the probe. It is **not** the catalogue alias and **not** the deployment id: two deployments that share a provider model are indistinguishable to the plugin - measured below: a group of two deployments that share it gave the plugin **2 candidate entries and 1 distinct identity** |
| Decision surface | the plugin narrows `candidate_models`; LiteLLM then selects only among the survivors |
| Session identity | `metadata.session_id` reaches the plugin |
| No internal API | the plugin uses only the public types; no monkey patching, no fork, no private hook |

### Which request paths reach the plugin

Every inference endpoint of the pinned proxy invoked the plugin:
`POST /v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`,
`/v1/responses` and `/v1/rerank`. On every one of them the probe asserted the
**decision**, not only the invocation: the plugin saw the real candidates of
the group and selected the same deployment as on `/v1/chat/completions`. What
the request does afterwards is a property of the harness, not of the plugin:
the provider double only answers the chat shape, so the other surfaces fail
(`404` for the OpenAI-shaped ones, `500` for `/v1/rerank`) *after* the plugin
has already narrowed the candidate set. The shipped catalogue also serves
`/v1/responses` (the OpenAI-shaped models) and `/v1/messages` (the
Anthropic-shaped ones), so those two are intended paths; the decision was
checked on them too.

One path can bypass the decision: a request that names a **deployment** instead
of a model group (`model: "openai/spike-upstream-a"`). The plugin is invoked
but receives no candidates, so it cannot filter that request. The guardrail is
on **by default**: the plugin refuses a request it cannot filter, and the
request ends as `500` with zero upstream calls. With the guardrail switched
off (`SPIKE_REJECT_EMPTY=0`, only the probe uses it) the bypass is visible:
the plugin's decision is ignored, LiteLLM serves the deployment anyway and the
provider is called (`200`, one upstream call). Both cases are asserted. The
production catalogue has the model groups `minimax/MiniMax-M2.7` and `fast`,
and both of their deployments carry `litellm_params.model: openai/MiniMax-M2.7`.
The spike proved that LiteLLM serves a request that names that deployment
value, so the same bypass exists in the shipped catalogue under
`openai/MiniMax-M2.7`. Therefore **clients must address the model-group names
only**, and the plugin must refuse empty candidate sets by default. The spike
does not build the client-side restriction; it names it.

## Evidence

Every number below is asserted by the probe: the probe exits non-zero when one
of them does not hold, so the report cannot publish a claim the run did not
prove. Two values in the report are observations, and no claim rests on them:
the poller's read count (what the probe asserts is that the request path never
reads the file) and the lane that served the shared-identity request (either
lane is possible, because the plugin cannot tell the two deployments apart).
The probe writes `docs/fixtures/litellm-spike/spike-report.json`.

### Hard constraints run before preferences, and nothing escapes

| Case | Result |
|---|---|
| Policy prefers the second deployment | the provider was called for that deployment only |
| The preferred deployment's quota is exhausted | the route moved to the other deployment; one upstream call |
| The preferred deployment's quota is UNKNOWN | the route moved to the other deployment; one upstream call - an unobserved quota is not an eligible one |
| Both deployments are exhausted | `500 No deployments left after routing-plugin filtering`, **zero** upstream calls |
| `router_settings.default_model` set, all candidates excluded | `500`, **zero** upstream calls - the default model is not an escape |
| `num_retries: 0`, the allowed deployment fails with `503` | one upstream call, `503` to the client |
| `num_retries: 1`, the allowed deployment fails with `503` | two upstream calls, **both to the same deployment**: the retry stays inside the narrowed set, but the request is replayed |

The last row is why `num_retries: 0` stays in the production config: the plugin
keeps the retry inside the decision, but a retry is still a replay of a request
that may already have reached the provider.

### LiteLLM's own order and fallbacks cannot bypass the decision

The plugin narrows the group to **one** deployment, so the Router has no second
candidate of that group to fail over to. The escape that is left is a
cross-group fallback, and it replays the request to another provider - so it
has to stay switched off in the config.

| Case | Result |
|---|---|
| A cross-group fallback is configured (`fallbacks: [{spike/fast: [spike/other]}]`) and the first group answers `429` | the request is **replayed** to the other group: two upstream calls, one per group, `200` to the client; the plugin decided twice, the second time over the fallback group's candidates |
| The same fallback, but the fallback group is not eligible | the fallback fails closed in the plugin (`No deployments left after routing-plugin filtering`): **zero** calls to the other group; the client sees the original `429` |
| LiteLLM's own order inside the group | the plugin leaves one candidate, so the Router has nothing of that group to fail over to; the Router's own strategies are `simple-shuffle`, `least-busy`, `usage-based-routing`, `latency-based-routing`, `cost-based-routing`, `usage-based-routing-v2`, `lar1` - none of them is priority-based, but the image has a **priority routing group**, measured below |

So a fallback cannot bypass the decision - the plugin decides the fallback
group as well - but it does replay the request to a second provider. That is
why `num_retries: 0` and no cross-group fallbacks stay in the config.

### The priority routing group of the image

The pinned image has a public mechanism that the Router's strategy names do
not show: a **routing group** with `routing_strategy: "priority"` and
`model_priorities` (the group writes those priorities into the `order` field of
its members' deployments). The group puts the deployments of several model
groups into **one** candidate set, so the plugin sees them together and its
own order decides between them.

| Case | Result |
|---|---|
| A priority group over `spike/fast` (priority 1) and `spike/other` (priority 2), both eligible | the plugin saw **one candidate set holding both deployments** and chose the one its own policy prefers; that deployment was called, `200` |
| The same group with the priorities swapped | the same choice: LiteLLM's priority numbers did not decide, the plugin's order did |
| The decided deployment answers `503` | LiteLLM fails over inside the group and **replays the request**: two upstream calls, both to the same deployment, `503` to the client |
| The same, but the other member is excluded by the policy | the excluded deployment is never called: the failover replays to the same deployment |

Two consequences. First, the route-level choice is **not** structurally
impossible in the Proxy: a routing group hands the plugin the deployments of
several model groups at once, and the plugin's decision then spans the groups.
That is a route-level mechanism, and the Go selector owns that job today, so
the spike claims nothing about moving it. Second, the price is a replay: the
group's failover calls the plugin again, the plugin decides the same
deployment, and the request reaches the same provider twice. A routing group
therefore does not satisfy the no-replay contract either.

### One identity can hide two deployments

A model group may hold several deployments. The plugin sees their
`litellm_params.model`, so two deployments that share a provider model are one
candidate identity to it - the shipped catalogue maps two aliases
(`minimax/MiniMax-M2.7` and `fast`) to the same provider model, and a group
that holds two keys for the same model would collapse the same way.

| Case | Result |
|---|---|
| A group of **two** deployments with the same provider model | the plugin received **2 candidate entries and 1 distinct identity**; the request was served (one upstream call) and the plugin could not say which of the two deployments it wanted |
| That one identity is exhausted | the whole group is refused: `500`, **zero** upstream calls - both deployments are out, because the plugin cannot keep one of them |

So the plugin's decision is **per identity, not per deployment**, inside a
model group. Per-deployment filtering works only when the deployments of a
group have distinct provider models. The shipped catalogue satisfies that
today (every group holds one deployment), and it is a catalogue rule, not a
plugin feature: the plugin cannot invent the distinction.

### Failure closes the door

| Case | Result |
|---|---|
| The plugin raises | `500`, **zero** upstream calls |
| The state document is corrupt | `500`, **zero** upstream calls |
| The state document is stale | `500`, **zero** upstream calls |
| The state document is missing | `500`, **zero** upstream calls |
| The state document is rolled back (an older version) | `500`, **zero** upstream calls - the snapshot is dropped, not served (inside the lifetime of one plugin process, see the guardrail) |
| The state document changes under the same version | `500`, **zero** upstream calls - a version is immutable |
| The state document is dated in the future | `500`, **zero** upstream calls - a clock skew is not a fresh observation |
| An invalid manual override (the target is exhausted) | `500`, **zero** upstream calls, reason `manual_override_rejected` |
| A manual override that names another route than the session's lease | `500`, **zero** upstream calls, reason `override_affinity_conflict` - a session is migrated at a turn boundary, not by an override |

### One coherent snapshot per decision, no request-path I/O

22 decisions were taken (12 concurrent turns and 10 sequential ones) while 11
state versions were published, version 1 being the baseline that is published
before the concurrent experiment starts: every decision named exactly one
version, every version of the experiment (2 through 11) took at least one
decision, no decision named a version that was never published, and every
decision matched the rule of its own version (0 mixed decisions). The plugin counted its own file reads on the
request path: **0**. The state file was read 17 times in the committed run, all
by the background poller (an observed count, not an acceptance criterion). The plugin module imports no HTTP client, so the request path cannot
make a quota call even by accident.

### Affinity and leases

| Case | Result |
|---|---|
| 8 concurrent turns of one session | all 8 went to the same deployment |
| The pinned deployment's quota became exhausted (durable) | the pin was dropped and the session moved; `affinity_dropped: true` |
| The pinned deployment's health became unknown (transient) | the pin was held; `affinity_influenced: true` - the #19 transient/durable split is implementable |
| The pinned deployment's quota became unknown (transient) | the pin was held; `affinity_influenced: true` - a session is not moved for missing information |
| LiteLLM's native `session_affinity` together with the plugin | `500`, zero upstream calls: the native pin and the plugin's narrowed set do not intersect, so the request fails instead of being served |
| The Proxy process restarts | the pin is gone; the session re-selects from the policy (the probe asserts that the restarted proxy chose the eligible deployment again) |

Two conclusions follow. First, the plugin **can** implement the #19 lease
semantics - viable pin, durable drop, transient hold - deterministically and
without a second state machine, but only as process memory. Second, LiteLLM's
own affinity must stay **off**: it is not an equivalent lease, it has no
durable/transient split, and it collides with the plugin.

The transient hold is the existing contract, not a new one: the Go selector
keeps the session when the pinned route was eliminated only by transient
stages (`heldThroughTransient` in `internal/routing/affinity.go`), and an
unknown quota is transient there (`internal/routing/filter.go`); its test
`TestSelectAffinityHeldThroughTransientExclusions` expects the pinned route
for the "unknown quota" case. The spike keeps that rule, so a session pinned
to a deployment whose quota observation went UNKNOWN stays there instead of
being moved for a missing measurement - and the ordinary path still refuses
an UNKNOWN quota, because a session without a pin has no lease to hold.

The transient hold above covers the eliminations the policy can see. It does
not cover a stale snapshot: the spike's document carries one observation time
for everything, so a stale document is an unusable global state and fails
closed for every session, pinned or not (`stale_state`). The Go selector dates
quota and health separately and treats a stale observation as transient, so it
keeps the lease in that case. The in-process pin is therefore a lease
equivalent for the transient eliminations the snapshot can express, **not** for
a stale observation; closing that gap needs the per-signal timestamps of a
production snapshot (#138).

A durable lease needs a store the Proxy owns (a SQLite file is enough for a
single host); this spike did not build one, and #19's 24-hour expiry, renewal
and explicit release still belong to Go.

### Inference safety

A streaming request whose provider fails after three chunks produced exactly
one upstream call, the client saw the three chunks and then an SSE error, and
the provider received the `messages` and `tools` the client sent, unchanged. The plugin
never rewrites the payload, the prompt or the stream; it only narrows the
candidate list.

## Responsibility matrix

| #17 selector responsibility | Owner after a PARTIAL GO |
|---|---|
| Configuration (configured, enabled) | **Plugin** (the policy snapshot), with LiteLLM's own config as the floor |
| Capabilities and task compatibility | **Plugin** (needs the catalogue; LiteLLM has no task notion) - but the spike classifies every request as one process-wide task class, so a request-specific task class is not proved, and the capability requirements (streaming, tool calling, structured output) are not modelled at all: parity work for #138 |
| Provider health | **Plugin** (the health observation). The shipped config sets `disable_cooldowns: true`, so there is no second layer to collide with today |
| Subscription quota, reserve, UNKNOWN policy | **Plugin** (the in-process snapshot) - but the spike refuses every UNKNOWN quota, while the Go selector lets an operator accept a provider that documents no quota source at all (`routing.unknown_quota_opt_in`); the opt-in is a parity requirement for #138, not a proved fact |
| Temporary exclusions (cooldown, schedule windows) | **Plugin** (the catalogue schedule) |
| Session affinity / route lease | **Go Controller** for now - an in-process pin is process memory, and LiteLLM's native affinity is incompatible |
| Route-level choice (which alias/route) | **Go Controller** - on the plain path a model group cannot name another group, and the plugin decides inside the group the caller named: it cannot choose between `fast`, `free-coding`, `minimax` and `cmd`. A **routing group** hands the plugin the deployments of several groups at once (measured above), so the route-level choice is not structurally impossible in the Proxy - but the group's failover replays the request, so it is no substitute yet |
| Provider/model priority | **Plugin** (LiteLLM's own order must not decide) - measured: with a priority routing group the plugin's order decided and LiteLLM's priority numbers did not. But the spike carries one scalar priority per deployment, while #17 orders by provider priority first and by model priority inside a provider; the two-level order is not proved (parity work for #138) |
| Performance preference and hysteresis | **Go Controller** - the measurements live there; the plugin may consume a bounded summary |
| Deterministic tie-break | **Plugin** (stable order; identical inputs give identical output) |
| Manual override | **Plugin**, validated against every hard constraint; an invalid one is refused, not rerouted, and one that conflicts with the session's viable lease is refused as well (`override_affinity_conflict`, the rule the Go selector implements) - the spike proves a snapshot-level override; the request-level override of #17 is not proved |
| Reason codes and bounded explanations | **Plugin** produces them; the audit sink is still open |
| No-route behaviour | **Plugin** empties the candidate set; LiteLLM answers `500` with no upstream call |
| Picking the deployment inside the narrowed set | **LiteLLM** - the plugin has already decided; LiteLLM only chooses among the survivors. When several deployments of the group share the survivor's identity, LiteLLM picks one of them and the plugin cannot choose |
| Inference transport, streaming, provider error mapping | **LiteLLM** |
| No replay, no mid-stream switch | **LiteLLM config** (`num_retries: 0`, no cross-group fallbacks) plus the **agent**'s turn boundary - a cross-group fallback replays the request to a second provider, and the plugin decides that group as well |
| Conversation history, tools, checkpoints | **Agent** |

## The smallest viable design

1. The Proxy image carries two Python modules: a pure `quota_policy` (validation
   and the decision order, unit tested without Docker) and the public
   `RoutingPlugin` that applies it.
2. One background poller per Proxy process publishes an immutable, versioned
   snapshot (quota, health, catalogue, policy) into memory. The request path
   reads that snapshot and nothing else.
3. The plugin narrows the model group to the one chosen deployment and records
   a bounded decision (version, candidates, reason codes).
4. The model group of a route must contain **all** candidate deployments of
   that route, because a group is the plugin's entire candidate pool and the
   plugin cannot move a request to another group. The deployments of that group
   must carry **distinct** `litellm_params.model` values: the plugin decides
   per identity, so two deployments that share one are one candidate to it.
5. The Controller keeps the session to route pin, the route-level choice and
   the audit trail, and the agent keeps asking it for the route.

That is the whole design. It needs no internal LiteLLM API, no monkey patch,
no fork, no new service and no external datastore.

## Required guardrails

- The plugin must refuse a request it cannot filter (empty candidate set), and
  it must do so **by default**: a client can otherwise bypass the decision by
  naming a provider model.
- The snapshot is versioned and immutable: a version that goes backwards or
  that changes under the same version empties the candidate set. The version
  high-water mark is process memory, so the rollback guard holds for the
  lifetime of one plugin process; a production implementation must persist it
  (a durable store is out of scope for a spike, see "Not proved here").
- An observation dated more than 60 seconds in the future is rejected like a
  stale one - the same bound as the #142 policy.
- A session pin belongs to the session **and** to the candidate set it was
  made in, is written under one lock (read-snapshot-decide-write: the snapshot
  and the pin are taken together, so an older snapshot cannot drop a pin that a
  newer one established), and expires.
- The pin is scoped to the **candidate set**, not to a model-group name: the
  public `RoutingContext` of the pinned image carries no model-group field, so
  the set of candidate deployments is the group's identity as the plugin sees
  it. Two model groups with the same deployment set therefore share one pin -
  harmless, because the decision is computed from that very set, but the
  catalogue must keep each group's deployment set distinct so a pin is never
  attributed to a group it was not made in.
- The pins are process memory, so their number is bounded: a new pin evicts
  the one that expires first. That bound is a **memory bound, not a lease
  guarantee** - a session with an active lease loses it when the table is
  full. A durable lease must not evict an active lease silently: it has to
  refuse to create a new lease or keep the leases in a durable store.
- A pin is held through a **transient** elimination - an unknown health or an
  unknown quota - and dropped only by a **durable** one (exhausted quota,
  cooldown, unavailability, exclusion). This is the #19 rule the Go selector
  already implements: a session is not moved for missing information. A
  request without a pin has no lease to hold, so an UNKNOWN quota is refused
  there as before.
- Clients may only address model-group aliases; provider model names are not
  routes.
- A manual override that names another route than the session's viable lease is
  refused (`override_affinity_conflict`), and so is one that breaks a hard
  constraint (`manual_override_rejected`). The Go selector refuses both the
  same way (`overrideAffinityConflict` in `internal/routing/override.go`): a
  session is migrated at a turn boundary, never by an override.
- A model group must not hold two deployments with the same
  `litellm_params.model`: the plugin cannot tell them apart, so its decision
  is per identity - an excluded identity takes out every deployment that
  carries it, and an eligible one leaves the choice to LiteLLM.
- `num_retries: 0` and no cross-group fallbacks stay in the config: the plugin
  keeps a retry inside the decision, but a retry is a replay, and a cross-group
  fallback is a replay to a second provider (measured above).
- No **routing group** in the production config: the group hands the plugin the
  deployments of several model groups, and its failover replays the request to
  the same deployment (measured above). It is a candidate for the route-level
  choice (#138), not for the current config.
- LiteLLM's native `session_affinity` stays off while a filtering plugin is
  configured; the two together fail closed.

## Not proved here

- Request-specific task class: the spike's plugin reads **one** task class for
  the whole process (`SPIKE_TASK_CLASS`, `routine` in the probe), so the
  request-level classification of #17 is not proved. The plugin owns the
  responsibility in the matrix, but the contract that carries the class to the
  plugin is still open.
- Request-level manual override: the spike's override arrives in the snapshot,
  not in the request, so the request-level override contract of #17 is not
  proved. Only the validation of an override against every hard constraint is.
- Multi-process or multi-instance behaviour: one Proxy process only, so the
  lease question is not answered by evidence. Each worker has its own router,
  so each worker would hold its own snapshot version and its own pins: with
  more than one worker the versions and the leases of two workers diverge, and
  the lease has to live in a store the workers share.
- The rollback guard is process-local: the version high-water mark lives in
  the plugin process, so a restart accepts an older document again. A
  production implementation must persist that mark; a spike may not add a
  datastore, so the limit is stated here instead of claimed away.
- The unknown-quota opt-in: the Go selector lets an operator accept a provider
  that documents no quota source at all (`routing.unknown_quota_opt_in`,
  `internal/routing/filter.go`), and that opt-in reaches every stage of the
  decision. The spike refuses **every** UNKNOWN quota, so a plugin that
  replaces the selector has to implement the opt-in before it can be called
  equivalent (parity, #138). The spike does not claim it.
- Plugin lifecycle under a LiteLLM reload: no public reload hook exists in this
  image, so the module is imported once per process and the spike does not
  claim a solution. The poller starts with the module, so a production
  implementation has to check its shutdown and its reload separately.
- Parity with the Go selector: the spike's policy is a reference implementation
  of the #17 order, not a port of the Go code. Parity is #138's work.
- The capability requirements of the catalogue (streaming, tool calling,
  structured output): the spike models the **task class** only, so it proves
  that the plugin can filter on a task class, not that it filters on
  capabilities. A plugin that replaces the selector has to read the catalogue
  capabilities (#138).
- The two-level priority order of #17: provider priority first, model priority
  inside a provider (`docs/routing-priorities.md`). The spike carries one
  scalar priority per deployment, so it proves a deterministic order, not the
  order the shipped configuration defines (#138).
- The performance preference and hysteresis stage: no measurements were fed to
  the plugin.
- The freshness model of the snapshot: the spike's document carries one
  `observed_at` and one `max_age_seconds` for everything, while #17 keeps a
  timestamp and a bound per signal (quota, health) and the MiniMax adapter
  keeps the last successful observation when a poll fails. The spike therefore
  does not prove the freshness contract a production snapshot needs: quota and
  health must be dated separately, a failed poll must not refresh the last
  successful observation, and a stale quota must not become routable again.
  That contract is a condition of #138 (and of #140), not a fact this spike
  established.
- Alias-level identity: two aliases that map to one provider model are two
  model groups, so the plugin sees them one at a time. The limit is *inside* one
  group: two deployments that share a provider model are one identity to the
  plugin, and the spike measured exactly that.
- The audit sink: the harness writes its decisions to a file and drops a
  record whose write fails. The production audit stays in Go.
- The routing group as the route-level mechanism: the spike measured that the
  plugin decides across the groups and that the group's failover replays the
  request. It did not measure the group with the shipped catalogue, with a
  lease, or with several workers.
- The Anthropic, Responses, rerank and embeddings surfaces were checked for
  the plugin's **decision** (the candidates it saw and the deployment it
  chose), but not for a completed inference: the provider double answers the
  chat shape only, so those requests fail after the decision was taken.

## Follow-ups

- **#140 (port the MiniMax quota poller into the Proxy): not resolved.** The
  spike showed that a background poller can feed an in-process snapshot
  without touching the request path, and nothing more: it did not exercise the
  MiniMax adapter, and it did not decide who owns the quota state once the
  poller moves. The Go Controller keeps the quota observation, the route-level
  choice, the lease and the audit. Porting the poller is allowed only together
  with a proven mechanism that hands the snapshots to the owner of the routing
  decision - if the Go selector keeps the route-level choice, it keeps the
  quota state too. That mechanism has to be decided first; no second service
  and no new HTTP endpoint are needed for it.
- **#138 (move the route policy into LiteLLM): justified only in a narrowed
  form** - the per-deployment hard constraints, the deterministic selection and
  the override validation, with the lease and the route-level choice kept in Go
  until a durable Proxy-side store exists. If the intent is to retire the Go
  Controller entirely, the lease must first be moved to a durable store that the
  Proxy owns; the in-process pin proved here does not survive a restart. The
  source of truth stays the Go selector and its test corpus: the criterion for
  a migration is a differential test over that corpus (the same request, the
  same configuration and the same snapshot on both sides, comparing the chosen
  alias, the rejected candidates, the reason codes, the override, the affinity,
  the no-route case and the quota, reserve and freshness edges). The spike's
  policy is a reference implementation, not a port of the Go code, and must not
  become the specification.
- **The other public extension points are not ruled out, and they are the next
  experiment.** The pinned image also exposes `CustomRoutingStrategyBase`
  (`litellm.types.router`): a strategy receives the request and returns one
  deployment, so it could choose a deployment **by id** and lift the
  shared-identity NO-GO of the plugin path (the plugin only narrows a candidate
  list, so two deployments with one `litellm_params.model` are one identity to
  it). The price of the strategy is that it replaces the router's own
  selection, so the filtering and the fail-closed behaviour would be ours to
  guarantee; the price of a sub-router is that it is a routing configuration,
  not a filter of the group the caller named. The **routing group** of the
  image is measured above: it is a route-level mechanism, but its failover
  replays the request. This spike used neither the strategy nor a sub-router
  and claims nothing about them. The next spike runs the
  remaining mechanisms on this digest - `CustomRoutingStrategyBase` and the
  sub-router, next to the `RoutingPlugin` and the **routing group** that this
  spike measured - and checks, for each of them: the choice between the route
  aliases, the access to the request metadata, the choice of a deployment by
  id, the hard constraints, the membership of the deployment in the registry,
  the absence of a default or fallback escape, the absence of a replay, and
  the behaviour of streaming and tool calls. If none of them can pick the
  route without bypassing the mandatory checks, the migration into the Proxy
  stops here and the Go Controller stays.
- **The lease needs a shared store if the Proxy runs several workers.** A
  SQLite file is enough for one host; the Redis that some installations
  already run could hold the lease (create with `NX`, renew with an expiry,
  release by delete), but then the request path reads a datastore and the
  failure mode has to be chosen: LiteLLM keeps working from memory when Redis
  is down, while a lease wants fail-closed. Both are open until #138.
