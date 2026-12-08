# ADR: the public LiteLLM Proxy extension points for the route-level choice

Issue: [gazon1/quota-router#144](https://github.com/gazon1/quota-router/issues/144)
Date checked: **2026-12-08**
Pinned image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This is a bounded research spike, not a migration. No production Compose file,
credential, config, dependency or routing behaviour changed. Every experiment
below ran against a temporary config on the pinned image with a deterministic
local provider double.

Reproduce:

```sh
sh deploy/litellm-alt/run-alt.sh
```

The probe writes `docs/fixtures/litellm-alt/alt-report.json`. The plugins are
unit tested without Docker by `deploy/litellm-alt/test_alt_plugins.py`, and a
partial run (`ALT_ONLY=...`) writes `alt-report-partial.json` and never
overwrites the committed fixture. The control of this spike is the proof of
#137: its evidence is `docs/fixtures/litellm-spike/spike-report.json` and
`docs/litellm-inprocess-routing-adr.md`.

## Verdict: KEEP RoutingPlugin

The **custom routing strategy is rejected at the public-API gate**: it cannot
be configured through a `config.yaml` key of the pinned Proxy, and no private
API was used to force it.

The **complexity router** (`auto_router/complexity_router`, the supported
sub-router) is the only candidate that really closes the route-level gap: it
does make the route-level choice, and it does it before LiteLLM's own
preferences. But it cannot hold that choice safely. Two escapes were measured,
and both are escapes of exactly the kind #137 refused:

| Escape | Measured |
|---|---|
| The request names a deployment or a route group instead of the router | `200`, **one upstream call**, **no decision at all** - the policy never ran |
| The classifier fails | `200`, the request was served on the built-in fallback tier - the route was chosen by LiteLLM, not by the policy |

The control refuses the deployment-name request outright: `500` with **zero**
upstream calls. On a request that names a route group it still applies the
policy - inside that group, which is the boundary of #137.

The alternative would move the route-level
choice from Go - which is authoritative, audited and cannot be named around -
to a mechanism a client bypasses by naming a group. So the answer is the same
as the exit rule of #144 asks for: **no supported alternative materially
improves the proven boundary**; the Go Controller keeps the route-level
choice, the quota state, the lease and the audit, and the migration program
stops here.

Two statements carry the decision:

- **The `RoutingPlugin` remains the only proven mechanism for the limited
  deployment filtering** - the per-deployment hard constraints, the
  deterministic selection and the override validation inside the model group
  the caller named. It is the only mechanism of this release that filters
  deployments **and** fails closed on every path (measured below).
- **No mechanism examined here is suitable for moving the route-level
  selection out of Go.** The custom routing strategy cannot be configured
  through a public surface at all; the complexity router makes the route-level
  choice but serves the requests that bypass it; the priority routing group
  replays the request. The Go Controller keeps the route-level selection, and
  with it the quota state, the lease and the audit.

| Area | Verdict | Basis |
|---|---|---|
| Route-level choice (between the route aliases) inside the Proxy | **NO-GO** | only the complexity router does it, and it does it with two unguarded escapes (table above) |
| Hard constraints before LiteLLM's preferences | **GO** (both) | measured: the exhausted route was never called, by either mechanism |
| Fail-closed behaviour | **GO** for the control, **NO-GO** for the alternative | the alternative serves the bypass paths and the classifier failure; the control refuses them |
| Deployment identity (two deployments of one provider model) | **NO-GO** for both | the candidate identity is the provider model in both mechanisms; one excluded identity takes out both deployments |
| Custom routing strategy | **rejected** | no public configuration surface in the pinned release |
| Durable route lease (#19) | **NO-GO** for both | no mechanism of the image offers a durable lease; the complexity router's plugin instances are copies of the loaded deployment, so they cannot hold process-wide state at all |
| Full Controller replacement | **NO-GO** | the route-level choice, the lease and the audit stay in Go |

## The candidates and the public-API gate

| Candidate | Public surface on the pinned image | Result |
|---|---|---|
| `RoutingPlugin` | `litellm.types.router.RoutingPlugin` (a `Protocol` with `async run(context) -> context`), configured as `router_settings.plugins: ["<module>.<object>"]` | **usable** - the control of this spike and the proof of #137 |
| `CustomRoutingStrategyBase` | the class exists (`litellm.types.router`), and `Router.register_plugin()` / `Router.set_custom_routing_strategy()` install one - but that is a **Python call**, not a `config.yaml` key | **rejected**: `router_settings.routing_strategy` is a plain string that the Router validates against the built-in strategy names; a dotted path to a custom class is rejected and the Proxy exits (measured: exit status 3, `Invalid routing_strategy`) |
| Complexity router (sub-router) | a deployment with `litellm_params.model: auto_router/complexity_router` and a public `complexity_router_config`, a public `ClassifierPlugin` protocol and public tier `plugins` | **usable** - probed below |
| Priority routing group | `router_settings.routing_groups` with `routing_strategy: "priority"` | **measured in #137**, not re-probed here: it hands the plugin the deployments of several model groups at once, so the plugin *can* make the route-level choice - but the group's failover **replays the request** (two upstream calls to the same deployment), so it breaks the no-replay contract, and the identity gap of the plugin stays |

Source locations in the pinned image (v1.110.0):

| Fact | Location |
|---|---|
| The `RoutingPlugin` protocol | `litellm/types/router.py:1493` |
| The `ClassifierPlugin` protocol and its contract | `litellm/types/router.py:1500` |
| `CustomRoutingStrategyBase` | `litellm/types/router.py:1170` |
| `routing_strategy` is a string in the init arguments | `litellm/router_api.py:257` (`ROUTER_INIT_ARGS`), `litellm/router_api.py:1228` |
| A custom strategy is installed by a Python call | `litellm/router_api.py:1639` (`register_plugin`), `litellm/router_rust/core.py:2022` |
| Only the built-in strategy names are accepted | `litellm/litellm_core_utils/routing_groups.py:20` (`VALID_ROUTING_STRATEGIES`), `:23` (`validate_routing_strategy`), `litellm/types/litellm_params.py:46` (`RoutingStrategyName`) |
| The complexity router's tier, classifier and plugin config | `litellm/router_strategy/complexity_router/config.py:1040` (`tier_definitions`), `:1296` (`classifier_fallback`), `:1655` (`plugins`) |
| A custom tier set forbids routing plugins | `litellm/router_strategy/complexity_router/config.py:2109` (`_tier_definition_conflicts`: *"plugins cannot be combined with tier_definitions"*) |
| `fallback_tier` needs a custom tier set | `litellm/router_strategy/complexity_router/config.py:2189` (*"fallback_tier requires tier_definitions"*) |
| The deployment (and its plugin objects) is copied when it is loaded | `litellm/router_rust/surface/registry.py:853` (`copy.deepcopy(list(model_list))`) |

## The comparison matrix (the checklist of #137)

Measured on the pinned image with the same fixture set for both mechanisms.
The control is the `RoutingPlugin` of #137, the alternative is the complexity
router with a custom classifier and the same policy inside its tiers.

| # | Question | Control: `RoutingPlugin` | Alternative: complexity router |
|---|---|---|---|
| 1 | Choose between the route aliases? | **No** - it decides inside the group the caller named | **Yes** - the classifier picks the tier, i.e. the route |
| 2 | Read the request metadata (task class, override)? | **Yes** - `metadata.task_class`, `metadata.session_id` | **Yes** - the classifier reads the same fields |
| 3 | Choose a concrete deployment **by id**? | **No** - the identity is `litellm_params.model` | **No** - the candidate list carries provider models only, the deployment id never appears |
| 4 | Honour every hard constraint before LiteLLM's preferences? | **Yes** | **Yes** - but the tier plugin only sees the pool of its tier, the classifier sees the whole route set |
| 5 | Verify that the chosen deployment is in the registry? | **Yes** - the selection is one of the group's candidates | **Yes** - the tier pool resolves to deployments of the model list |
| 6 | Bypass an auth or access check? | **No** | **No** |
| 7 | A default or fallback escape? | **No** - empty candidates, a broken snapshot and an exception all give `500` with zero upstream calls | **Yes** - the bypass paths and the classifier failure are served (`200`) |
| 8 | Ever replay the request? | **No** | **No** |
| 9 | Streaming and tool calls? | **Yes** - the payload reaches the provider unchanged | **Yes** |

## The measured fixtures

Both mechanisms ran the same fixture set: two routes (`alt/routeA` ->
`openai/alt-upstream-a`, `alt/routeB` -> `openai/alt-upstream-b`), a policy that
prefers routeB, `num_retries: 0`, no cooldowns, no fallbacks.

| Fixture | Control (`RoutingPlugin`) | Alternative (complexity router) |
|---|---|---|
| The policy prefers routeB | `200`, lane **a** - it cannot leave the group the caller named | `200`, lane **b** - the policy made the route-level choice |
| routeB is exhausted | `500`, **0** upstream calls | `200`, lane **a** - it moved to the eligible route and never called routeB |
| every route is exhausted | `500`, **0** upstream calls | `500`, **0** upstream calls (*"No candidate models left for tier SIMPLE after routing-plugin filtering"*) |
| the request names a deployment | `500`, **0** upstream calls - refused | **`200`, 1 upstream call, no decision - BYPASS** |
| the request names a route group | `200`, the plugin applied | **`200`, 1 upstream call, no decision - BYPASS** |
| the provider answers `503` | `503`, 1 upstream call | `503`, 1 upstream call (*"No fallback was attempted"*) |
| a streaming request with tools | the payload reaches the provider unchanged | the same |
| two deployments share one provider model | **one** candidate for the two deployments; the excluded identity takes out both: `500`, 0 upstream calls | the candidates are the provider models `[A, B]`, the deployment id `alt/routeB2` never appears; the exhausted one is skipped, lane **a** |
| the classifier raises | n/a | `200`, lane **a** - served on the built-in fallback tier, the policy chose nothing; with the fallback tier exhausted: `500`, 0 upstream calls |
| a custom routing strategy in `router_settings.routing_strategy` | n/a | the Proxy **exits** (status 3): the name is not a built-in strategy |
| a plugin that holds a lock inside the router | n/a | the Proxy **exits** (status 3): *"TypeError: cannot pickle '_thread.lock' object"* - the deployment is copied when it is loaded |
| request paths | the plugin decided on `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/messages`, `/v1/responses` and `/v1/rerank` | the classifier and the tier plugin decided on the same paths **except `/v1/rerank`**, which the router refuses with `400` before any decision |

## What the alternative cannot do, and why the escapes cannot be closed

The escapes are not an accident of the probe; the public configuration surface
of the pinned image closes them off:

- **The bypass paths.** The tiers of the complexity router name the models of
  the model list, so the route groups have to stay in the model list - and a
  client that names such a group (or the provider model behind it) is served by
  the Router directly, without the router and without the policy. Removing the
  groups from the model list leaves the tiers empty. There is no config key
  that says *a request naming a group is refused*.
- **The classifier failure.** The fallback that serves a failed classifier is
  built in: `classifier_fallback` is `heuristic` by default and
  `default_model` is the other option - and `default_model` **requires a
  custom tier set** (`tier_definitions`), which in turn **forbids the routing
  plugins** of the tiers. A router that filters its tiers and fails closed on
  a broken classifier does not exist in the public surface of this release.
- **The tier names.** With the built-in tier names only (`SIMPLE`, `MEDIUM`,
  `COMPLEX`, `REASONING` - four routes at most), because a custom tier set
  cannot carry routing plugins. The route-level choice of a production
  catalogue with more than four routes does not fit this mechanism as it is.
- **The state.** The classifier's candidate list is *informational* (the
  `ClassifierPlugin` contract says so): mutating it changes nothing, the
  returned tier decides the pool. And the plugin instances inside the router
  are copies of the loaded deployment, so they cannot hold a lease or any
  other process-wide state: the snapshot has to be read from the outside on
  every request, exactly as the control's plugin does.

## Residual risks

- The complexity router's own decision order is LiteLLM's: the tiers carry a
  severity order, and the router picks inside a tier. The probe only shows
  that the *classifier* can choose the tier; the order **inside** a tier is
  LiteLLM's unless a tier plugin narrows the pool, and a tier plugin sees only
  its own tier.
- The identity gap is the same for both mechanisms: the candidate identity is
  the provider model. Two deployments of one provider model are one identity,
  and one excluded identity takes out both. The shipped catalogue satisfies
  this today; a catalogue that does not would need distinct provider models.
- The snapshot contract of #137 (one observation time for the whole document,
  one scalar priority per deployment) is unchanged by this spike. This spike
  compares mechanisms, not the policy's parity with the Go selector.
- The provider double answers the chat shape only, so the non-chat paths are
  checked for the **decision**, not for a completed inference.
- The `routing_groups` mechanism was not re-probed here; its evidence is the
  measurement of #137 (the group can carry the route-level choice, and its
  failover replays the request).

## Follow-ups

- **#138 (move the route policy into LiteLLM): unchanged and still narrowed.**
  The per-deployment hard constraints, the deterministic selection and the
  override validation can move into the Proxy; the lease and the route-level
  choice stay in Go. This spike does not widen that boundary: the only
  mechanism that could widen it serves the requests that bypass it.
- **#140 (port the MiniMax quota poller into the Proxy): not resolved.** The
  snapshot contract of #145 (#145 waits for this result) must assume the
  variant of this verdict: the Go Controller owns the quota state, the
  route-level choice and the lease; the Proxy extension may filter the
  deployments of the group the caller named, and nothing else.
- **Do not expand the spike.** The exit rule of #144 applies: the result is
  recorded and the current Go/LiteLLM split is preserved. A future attempt to
  move the route-level choice into the Proxy needs a public mechanism that
  (a) refuses a request that names a group or a deployment, and (b) fails
  closed when the classifier fails, with the filtering plugin still installed.
  Neither exists in the pinned release, so such an attempt would have to
  reach into private APIs - which this issue forbids.

## The final verdict

**KEEP RoutingPlugin.** The `RoutingPlugin` of #137 stays the extension point
of the Proxy, with the boundary it already has: it filters the deployments of
the model group the caller named, it fails closed on every path, and it does
not make the route-level selection. No alternative of the pinned release can
take that selection over, so the Go Controller keeps it - and with it the
quota state, the durable lease of #19 and the audit trail.

This closes #144: the migration program stops here, as the exit rule of the
issue asks. The result is reproducible with `sh deploy/litellm-alt/run-alt.sh`;
the committed evidence is `docs/fixtures/litellm-alt/alt-report.json` (status
PASS). The probe asserts the two escapes exactly - a **bypass** is a served
request with **no decision**, a **fallback** is a served request whose
classifier **chose nothing** - and it classifies a start fault instead of
reporting an exit code (`invalid_routing_strategy`, `unpicklable_plugin`).
