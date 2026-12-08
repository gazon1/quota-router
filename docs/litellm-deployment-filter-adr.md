# ADR: per-deployment filtering inside the Go-selected alias

Issue: [gazon1/quota-router#138](https://github.com/gazon1/quota-router/issues/138)
Date checked: **2026-12-08**
Pinned image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a decision record for the narrowed scope of #138. **No production
Compose file, credential, config, dependency or routing behaviour changed.**
Everything below ran against a temporary config on the pinned image with a
deterministic local provider double.

Reproduce:

```sh
go test ./internal/deployment/ -count=1        # the corpus is the oracle
python3 deploy/litellm-filter/test_filter_policy.py   # the differential test
sh deploy/litellm-filter/run-filter.sh         # the pinned-image E2E
```

The E2E writes `docs/fixtures/litellm-filter/probe-report.json`.

The same script is a **CI gate**: the `deployment-filter` job of
`.github/workflows/ci.yml` runs it on `ubuntu-latest` on every change, so the
integration with the real proxy is not only a saved report. The job pulls the
pinned digest the script names, and a pull that fails fails the job - an image
that cannot be fetched is never a silent pass. The report of the run is kept as
a CI artifact for the diagnosis of a failure.

## Verdict: GO for the narrowed scope, with the wiring still open

The public `RoutingPlugin` boundary on the pinned image can filter the
deployments **inside** the model group Go selected, without touching alias
selection, the durable lease, the quota polling or the freshness semantics.
The Python policy reproduces the Go selector's answer exactly on the supported
subset, and every failure closes the door instead of widening the candidate set.

Two things are **not** settled here, and both are properties of the shipped
configuration, not of the mechanism:

| Open condition | Why it matters |
|---|---|
| The deployments of a model group must carry **distinct** `litellm_params.model` values | that string is the identity the plugin sees. Two deployments that share it are one candidate to the plugin, so the plugin **refuses** the group instead of collapsing it (measured, see the probe) |
| Go's state is per **provider**, not per deployment | one provider is polled once, for one account, so every deployment of that provider carries one verdict. The contract is per deployment, but today's state cannot separate two deployments of one provider - see *What this does not prove* |

Two conditions are settled here, and both are contracts the operator keeps:

| Condition | Where it is proved |
|---|---|
| One proxy instance serves **one task class and one set of capability requirements** | the profile is server-owned configuration the proxy refuses to start without - see *The instance profile* |
| The agent's **fallback** is a model group Go does not manage | the group boundary, the guard and the E2E - see *The fallback boundary* |

## The boundary on the pinned image

| Check | Result |
|---|---|
| Extension point | `litellm.types.router.RoutingPlugin`, `async run(context) -> context`; installed with `router_settings.plugins: ["filter_plugin.plugin"]` |
| Public API only | no monkey patching, no fork, no private hook, no new dependency |
| What the plugin sees | `candidate_models`: the `litellm_params.model` of every deployment of the group the caller named |
| What the plugin may do | narrow `candidate_models`. It cannot add a candidate, and it cannot name another group |
| What the plugin cannot see | the catalogue alias, the deployment id, the Go decision, the per-request capability requirements, the lease. It sees the group the router resolved (`metadata["model_group"]`), which the router stamps |
| Client-controlled input | `metadata` and the messages. **They are not used for the task class or the capability requirements**: a client could otherwise evade the reserve rule by calling itself routine |
| Fail-closed surface | a missing, corrupt, stale or rolled-back snapshot, a snapshot of an unknown schema, a snapshot with a non-finite number, a snapshot that is missing a required field, a snapshot whose window names a zone that cannot be resolved, a version that changed its content, an unknown task class, a group the snapshot does not know, a group with two deployments of one model, an excluded group Go manages, and an empty eligible set: all end the request with `500` and **zero** upstream calls |

## The instance profile

The plugin cannot see the requirements of an individual request. The request
metadata is client-controlled, and the pinned image puts the client's own
metadata under `requester_metadata` while the router stamps the group it
resolved into `metadata["model_group"]` - measured on the pinned image, so a
client cannot name its own group either. There is no trusted per-request
context on this boundary, so the requirements of the traffic are the
configuration of the instance that serves it:

| Variable | Meaning |
|---|---|
| `FILTER_TASK_CLASS` | **required**. The class of the traffic this instance serves. The proxy refuses to start without it, and refuses to start with a class it does not know |
| `FILTER_REQUIRED_CAPABILITIES` | the capabilities this instance requires. Empty means none |
| `FILTER_EXCLUDED_GROUPS` | the model groups Go does not manage - the agent's own fallback. See *The fallback boundary* |

One instance, one profile: every request of that instance is filtered with
the same class and the same capability requirements. A deployment whose alias
does not serve **exactly** that class is left out with `capability_mismatch`.
The Go selector accepts an alias that serves the requested class among
others; the plugin does not, and the difference is deliberate: an alias that
serves several classes could be asked for a class this instance does not
describe, and the filter would then apply the rule of the wrong class to it.
Leaving the deployment out is the safe direction, and the corpus covers the
single-class aliases the shipped catalogue has.

**The proof for the shipped configuration.** Every enabled alias of the
shipped catalogue serves exactly one class, and the shipped client asks for
that class:

| Alias | Model | Tasks | Source |
|---|---|---|---|
| `fast` | `minimax/MiniMax-M2.7` | `[coding]` | `cmd/quota-controller/templates/config.example.yaml` |
| `free-coding` | `commandcode/stealth/glyph-cluster:free` | `[coding]` | the same file, and `deploy/mcode/acceptance-controller-config.yaml` |

`deploy/mcode/run-mcode-route.sh` asks for `TASK_CLASS="coding"` and
`CAPABILITIES="streaming,tool_calling"` - one class and one capability set,
which is the profile of that traffic. An instance for it is therefore
`FILTER_TASK_CLASS=coding` and
`FILTER_REQUIRED_CAPABILITIES=streaming,tool_calling`, and every alias it may
route to serves exactly that class.

This is a property of the configuration, not of the code: an alias that
serves two classes, or a second instance for another class, changes it. The
plugin makes the change visible instead of silent - the deployment is left
out - and the proxy refuses to start without a profile at all (measured: the
pinned image exits with the `FILTER_TASK_CLASS is required` error).

## The contract Go publishes

`internal/deployment` publishes a versioned snapshot of the state Go owns, per
deployment: the quota verdict, the health verdict, the catalogue claims
(capabilities, tasks), the recurring unavailable window, and the operator's
unknown-quota opt-in. Every verdict in it was computed by Go - the freshness
check is already folded in, so the plugin never recomputes a quota state or a
freshness bound.

```json
{
  "snapshot_version": 1,
  "producer_epoch": "...", "version": 7, "observed_at": "...",
  "reserve_fraction": 0.1, "low_quota_threshold": 0.1,
  "quota_max_age_seconds": 900, "health_max_age_seconds": 900,
  "deployments": [{
    "identity": "openai/filter-upstream-b", "alias": "commandcode/glyph", "provider": "commandcode",
    "quota": {"state": "AVAILABLE", "observed_at": "...", "windows": [{"name": "5h", "limit": 100, "remaining": 42}]},
    "health": {"verdict": "HEALTHY", "observed_at": "..."},
    "capabilities": {"streaming": "supported", "tool_calling": "supported", "structured_output": "unsupported"},
    "tasks": ["coding"], "unknown_quota_opt_in": false
  }]
}
```

`snapshot_version` is the version of the **schema**, and `version` is the
counter of the publications inside one producer epoch. They are different
facts: a consumer that does not know the schema must refuse the document
instead of reading it with the meaning it would give the fields it knows. A
document without `snapshot_version`, or with one the consumer does not know,
is refused (measured on the pinned image).

The plugin reads it in the background and filters with the cached copy: the
request path opens no socket. A fetch that fails **drops** the cache, so the
plugin serves no snapshot it cannot vouch for. A retired producer epoch may not
come back, and a version may not roll back inside one epoch.

**One revision, one version.** A version names one immutable document. The
consumer keeps the fingerprint of the document it accepted and refuses a
document that carries the same version and a different content: that is a
producer that broke the contract, and filtering with whichever copy arrived
last would be filtering with an unknown state. The same version with the same
content is a republication and is accepted. Both are covered by the unit
tests and by the E2E.

**Only finite numbers.** `json.loads` accepts `NaN` and `Infinity` by
default, and a bound that is not finite compares like a real number. The
consumer refuses such a document, and it refuses the non-finite literals
before the fields are read.

**Required fields.** Every field the producer always publishes is **required**
of the consumer, and a field that is missing is a broken document rather than a
value the consumer may invent. The rule is simple: a default is a value nobody
said, and a value nobody said is not a constraint - it is the absence of one.
The `reserve_fraction` is the sharpest example: a missing one read as `0` would
switch the reserve rule off, so the coding traffic would pass the quota filter
exactly when Go had reserved the rest of the quota. The same holds for the
`low_quota_threshold`, the two freshness bounds, the quota `windows` (an empty
list would skip the reserve comparison) and the capabilities, the tasks and the
opt-in of every deployment. The parser is the only way into the policy, so a
document that does not match the contract never reaches a routing decision:
the plugin refuses it and the request ends with zero upstream calls (measured on
the pinned image: the same deployment is refused as `quota_reserved` with the
field and the whole snapshot is refused without it).

**The recurring window.** The window is configuration, evaluated at the instant
of the request, so it is published as configuration - and it is read strictly
when the document is read, not on the request path. The zone is resolved then,
the bounds are parsed then, and the weekday names are checked then: an unknown
zone, an unknown weekday and a bound that is not a time of day are refused with
the document. A schedule that cannot be evaluated is never ignored - an ignored
schedule is a deployment that is served inside the window it must not receive
traffic in.

The zone is an IANA name, so the runtime must carry the database. Go embeds it
(`time/tzdata`), and the pinned image carries the system database - measured on
the pinned digest: 598 zones, `Europe/Moscow` among them. A runtime **without**
the database does not become more permissive: the zone cannot be resolved, the
document is refused, and the plugin serves nothing it cannot vouch for. The E2E
checks both halves of it: the schedule is honoured on the pinned image (the
deployment is served outside its window and refused inside it, with the Go
oracle naming the same reason), and a document whose zone cannot be resolved
closes the door.

The policy itself (`deploy/litellm-filter/plugin/filter_policy.py`) is pure: it
reads no file, opens no socket and imports nothing from LiteLLM, so the
differential test can load it directly. It applies the stages in the Go
selector's order - capabilities, availability window, health, quota, cooldown -
and returns the Go reason codes.

## Differential parity against the Go oracle

`internal/deployment/corpus_test.go` writes `deploy/litellm-filter/corpus.json`:
20 cases, each with the inputs, the published snapshot and the answer the Go
selector gave. `go test ./internal/deployment/` fails when the corpus and the
implementation drift apart, so the corpus is the specification and the Go code
is the oracle.

`deploy/litellm-filter/test_filter_policy.py` reads the same corpus and fails
when the Python policy answers differently: another eligible deployment, another
rejection reason, or another answer to the no-eligible case. It also refuses
malformed snapshots (unknown field, unknown state, unknown verdict, a version
that is not a number, a timestamp without a zone, a duplicated identity, a
missing or unknown `snapshot_version`, a non-finite number) and an unknown task
class. It covers the acceptance of a snapshot (a newer version, the same
version with the same content, the same version with another content, a
rollback, a retired epoch, an older document after a fetch fault) and the group
boundary.

**The required fields are tested one by one.** Every field the producer always
publishes is removed in turn - at the level of the snapshot, of a deployment, of
a quota, of a health, of a capability claim, of a quota window, of the
unavailable window and of its slot - and every removal must be refused. The
same holds for the values: a boolean `snapshot_version` (`True == 1` in Python,
so the check has to be about the integer), a fractional or negative freshness
bound, an unknown quota state without a reason, a task class that is not a
string, an unknown timezone, an unreadable bound, a day that is not a weekday.
The missing timezone database is tested the same way: with the zone resolver
broken, the document is refused, not evaluated without a schedule.

```
$ python3 deploy/litellm-filter/test_filter_policy.py
Ran 33 tests in 0.031s
OK
```

The supported subset is exactly what the corpus covers: the per-deployment
quota verdict (available, low, exhausted, unknown, not observed, stale), the
operator's unknown-quota opt-in for a provider that documents no quota source,
the reserve rule for coding and reasoning, the health verdict (healthy,
degraded, unavailable, unknown, stale, not observed), the provider cooldown, the
capability claims, the task class, the recurring unavailable window, and the
no-eligible outcome. Every alias of the corpus serves exactly one task class,
which is the subset the plugin filters with.

## The fallback boundary

The agent asks the Controller for a route and uses the alias it gets. When the
Controller is unreachable, the agent has a fallback of its own: a model group
Go does not manage, with no quota state, no health verdict and no hard
constraint of Go behind it. There is nothing for the filter to enforce on that
group, and nothing to filter it with - the snapshot is unreachable exactly
when the fallback is used.

The boundary is therefore the **model group**, and it is static:

| Group | What the plugin does |
|---|---|
| A group Go manages | filtered with the snapshot, fail-closed when there is none |
| A group in `FILTER_EXCLUDED_GROUPS` that Go does not manage | passed through unfiltered, with a `passthrough` record in the audit |
| A group in `FILTER_EXCLUDED_GROUPS` that Go **does** manage | refused as `excluded_group_is_managed` |
| Any other group | filtered with the snapshot; without one, refused |

The exclusion does not depend on the Controller being up: there is no
"controller down, skip the filter" rule, because that would turn the
resilience of the fallback into a bypass of the hard constraints. The list is
the operator's trust boundary, and the guard makes a wrong entry visible: a
group whose deployments the snapshot knows, or whose name is an alias Go
publishes, is refused instead of served. The plugin also remembers the groups
it saw Go manage, so the mistake is caught during an outage too.

The E2E drives both sides of the boundary: the fallback group is served while
the Controller is down, and the managed group is refused at the same moment
with `no_snapshot` and zero upstream calls.

## End-to-end evidence on the pinned image

`deploy/litellm-filter/probe.py` runs the pinned image with the plugin mounted,
a provider double behind the deployments and the Go service that publishes the
state. The Go service answers the same question with the Go selector, so the
probe compares the plugin against the oracle and not against a second copy of
the policy.

| Case | Result |
|---|---|
| The group has one eligible and one exhausted deployment | `200`, **one** upstream call, on the eligible deployment. The exhausted deployment was never called |
| The plugin against the Go oracle | identical eligible list and identical reason codes (`quota_exhausted`) |
| Streaming request | `200`, complete SSE stream, one upstream call |
| Tool request | `200`, one upstream call |
| A group of another task class | `500`, **zero** upstream calls, refused as `capability_mismatch`: the instance serves one class and the deployment does not serve it |
| A deployment that does not claim the required capability | `500`, **zero** upstream calls, refused as `capability_mismatch` |
| A direct request for a deployment Go refuses | `500`, **zero** upstream calls, refused by the plugin on the published verdict (`quota_not_observed`) - not by LiteLLM's model lookup |
| Two deployments of one model in a group | `500`, **zero** upstream calls, refused as `duplicate_identity`. They are not collapsed |
| An excluded group Go manages | `500`, **zero** upstream calls, refused as `excluded_group_is_managed` |
| The eligible provider fails | `503`, **one** upstream call. The failure is not replayed onto the ineligible deployment |
| No eligible deployment | `500`, **zero** upstream calls |
| The snapshot is unavailable | `500`, **zero** upstream calls, refused as `no_snapshot` |
| The snapshot is corrupt | `500`, **zero** upstream calls, refused as `no_snapshot` |
| The snapshot carries an unknown schema version | `500`, **zero** upstream calls, refused as `no_snapshot` |
| The snapshot carries a non-finite number | `500`, **zero** upstream calls, refused as `no_snapshot` |
| The snapshot is missing a required field (the reserve fraction) | the same deployment is refused as `quota_reserved` with the field, and the whole snapshot is refused without it: **zero** upstream calls either way, and the reserve rule is never switched off by a default |
| The snapshot names a zone that cannot be resolved | `500`, **zero** upstream calls, refused as `no_snapshot`: a schedule that cannot be evaluated is not ignored |
| The recurring window of a deployment | the deployment is served (`200`, one call) outside its window and refused (`500`, **zero** calls) inside it; the Go oracle names the same reason (`model_unavailable_window`) |
| The pinned image carries the IANA database | measured on the pinned digest: 598 zones, `Europe/Moscow` among them |
| The same version with another content | `500`, **zero** upstream calls, refused as `no_snapshot` |
| The Controller is down and the agent uses its fallback | `200`, **one** upstream call on the fallback deployment, while the managed group is refused with `no_snapshot` and **zero** upstream calls |
| A request outside chat completions (`/v1/completions`) | `200`, **one** upstream call, on the eligible deployment only; a group of another class is refused with **zero** calls |
| A proxy without a task class | the pinned image **exits**: the profile is not optional |

The probe asserts the upstream call count, not only the status: every refusal
case must show zero calls, and every served case exactly one - including the
failed provider, which is not replayed onto another deployment. The LiteLLM
router runs with `num_retries: 0`, and no case replays a request.

The endpoint coverage is what the table says: `/v1/chat/completions` with
streaming and with tools, and `/v1/completions`. The plugin stage runs for the
other endpoints of the pinned image as well - measured - but their request and
response transformations are not exercised here, so this record claims no
support for them.

## Acceptance criteria and their evidence

| Criterion | Evidence |
|---|---|
| Go remains the only component selecting route aliases | the plugin narrows `candidate_models` and can only remove from it; the snapshot it reads carries no alias choice. `filter_policy.py` has no selection code |
| Go remains the only owner of durable route leases | no lease code was touched: the change adds `internal/deployment` (read-only over the existing state) and test-only files under `deploy/litellm-filter/` |
| Go remains the only owner of quota polling, quota state, snapshots and freshness | the snapshot carries Go's **verdicts**; the Python side has no poller, no cache of quota numbers of its own and no freshness bound - it only reads `FILTER_SNAPSHOT_MAX_AGE_SECONDS` for the age of the published document itself |
| Filtering is bounded to the selected alias; no direct path bypasses mandatory constraints | the plugin only removes candidates of the group it was given; the direct-request case above is refused by the plugin on the published verdict |
| The Python policy passes differential tests against Go before use | the corpus (20 cases) plus the E2E parity check against the Go selector's answer |
| Deterministic results, hard constraints, fail-closed behaviour | the corpus asserts the eligible set and the reason code per case; the probe asserts the status and the zero-call behaviour for every failure input |
| Deployment identity is preserved; collisions cannot collapse distinct deployments | the corpus compares identity strings; the duplicate-identity case is refused rather than collapsed |
| No route-level selection, lease migration, quota polling, duplicate state, replay or cross-alias fallback | the plugin adds no candidate and names no other group; the probe asserts exactly one upstream call per served request with `num_retries: 0` |
| Manual aliases continue to work without quota polling | the filter applies Go's own verdict, so it cannot change what Go decided: a manual route Go accepted has eligible deployments in the snapshot, and a manual route Go refused never reaches the proxy. The agent's own fallback is the group boundary above, and the E2E serves it while the Controller is down |
| The requirements of the traffic are the ones the filter applies | one instance, one profile: `FILTER_TASK_CLASS` is required and the proxy refuses to start without it. The E2E refuses a group of another class and a deployment without the required capability, with zero upstream calls |
| A snapshot of an unknown schema, a non-finite number or a version that changed its content is refused | the schema version is separate from the update counter, the numbers must be finite, and one version names one document - each of them is a refusal in the unit tests and in the E2E |
| A snapshot with a missing required field is never more permissive | every required field is removed one by one in the unit tests and refused; the E2E refuses a snapshot without the reserve fraction, which is the field that would switch the reserve rule off |
| The recurring window is honoured, and an unreadable schedule cannot allow a deployment | the window is read strictly when the document is read; the E2E serves the deployment outside its window and refuses it inside it, and refuses a document whose zone cannot be resolved. A runtime without the IANA database refuses the document instead of ignoring the schedule |
| Pinned-image E2E covers chat completions, streaming, tools and a path outside chat completions | the probe cases above, all on the pinned digest |
| No new service, datastore, dependency, fork, monkey-patching or private API | the plugin uses the public `RoutingPlugin` type; the Go service is a test-only fixture under `deploy/`, and `go.mod` is unchanged |
| The Go Controller remains in place | nothing in `internal/server`, `internal/routing`, `internal/poll` or `internal/store` changed |

## What this does not prove

- **The production wiring.** There is no Controller endpoint that serves the
  snapshot: `deploy/litellm-filter/goservice` is a fixture that publishes a
  posted fixture state. The Controller publishes the same document through its
  own endpoint when the wiring is done; nothing in the shipped deployment
  reads it yet, and the shipped configuration is unchanged.
- **Per-deployment state.** Go's state is per provider, so two deployments of
  one provider share one verdict. The contract is per deployment, but a state
  finer than the provider (per-account polling) does not exist yet, so inside
  one alias the filter is coarse today.
- **A manual alias end to end.** The claim rests on the parity and on Go being
  unchanged: the filter applies Go's verdict, so it cannot change a manual
  route Go accepted. The probe does not drive a manual request through the
  Controller, because there is no Controller endpoint yet.
- **The trust boundary of the fallback list.** `FILTER_EXCLUDED_GROUPS` is the
  operator's word about which groups Go does not manage. The guard catches a
  wrong entry whenever a snapshot is available, and the plugin remembers the
  groups it saw Go manage, so it catches it during an outage too. A group
  that was never seen as managed and is excluded by mistake is served
  unfiltered: the list is the boundary, and the wiring has to keep it
  truthful.
- **Per-request capability requirements.** The plugin cannot see the request's
  own requirements: the request metadata is client-controlled, so using it for
  the task class or the capabilities would let a client evade the reserve rule.
  The requirements are the profile of the instance
  (`FILTER_REQUIRED_CAPABILITIES`, `FILTER_TASK_CLASS`), and a request that
  needs another class is filtered by the class of the instance, not by the
  request. An instance for another class is another instance.
- **The other inference surfaces.** The probe drives `/v1/chat/completions`
  (streaming and tools) and `/v1/completions`. The other endpoints reach the
  same plugin stage - measured - but they are not exercised here, so no claim
  is made for them.

## Non-goals, unchanged

Route-level alias selection, durable lease migration, MiniMax quota polling,
removing the Go Controller, cross-model fallback, a generic plugin framework:
all out of scope, all untouched.
