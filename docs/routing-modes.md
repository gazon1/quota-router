# Routing modes

Issue: [gazon1/quota-router#29](https://github.com/gazon1/quota-router/issues/29)
Code: [internal/settings/routing.go](../internal/settings/routing.go),
[internal/routing](../internal/routing),
[internal/application/route.go](../internal/application/route.go)

The controller has one routing mode setting. The mode says what the controller
is allowed to decide; every other behaviour follows from it. It is one setting,
not a set of booleans, because a set of booleans has more than one
combination and only some of them are meaningful.

| Mode | What the controller does |
|---|---|
| `manual` | Makes **no** policy-driven selection. A route comes only from an explicit per-request override. A request without one is refused with the no-route answer (`manual_mode_no_route`). |
| `shadow` | The policy decision **is** the live route, and the policy is evaluated on a second branch that records the hypothetical selection beside it. The evaluation never changes the alias the agent receives. |
| `active` | The policy decision is the route the agent is told to use. No shadow evaluation is recorded. |

**The default is `manual`.** A fresh installation, an upgraded installation and
a configuration that never mentions a mode all make no automatic selection. An
unknown mode is a startup error, never a silent fallback to a mode nobody asked
for.

## Setting the mode

In the configuration file:

```yaml
routing:
  mode: manual   # manual | shadow | active
```

From the environment:

```bash
QUOTA_ROUTER_ROUTING__MODE=manual
```

The mode is validated at startup: an unknown value fails with
`routing.mode must be manual, shadow or active, got "…"`. The mode is read once
at startup — there is no hot reload, so a change takes effect on the next
restart. The controller logs the mode it is running in, and when it started:

```
routing mode in effect mode=manual effective_since=2026-11-26T09:15:00Z
```

`GET /v1/status` reports the same mode as `routing_mode`.

The old `shadow.enabled` / `QUOTA_ROUTER_SHADOW__ENABLED` setting is **gone**.
A configuration that still carries it fails to start with an explicit message
naming the replacement, rather than silently running a mode the operator did
not choose:

```
configuration: shadow.enabled was replaced by routing.mode; set routing.mode to
"shadow" to keep the shadow evaluation, to "active" to keep the policy route
without the evaluation, or to "manual" to make no automatic selection
```

The old switch had two states and the mode has three, so the message names all
three: a deployment that ran with the shadow evaluation on becomes `shadow`, one
that ran without it becomes `active`, and `manual` is the new safe default that
makes no automatic selection.

The Compose deployment names the mode in `deploy/compose.yaml`
(`QUOTA_ROUTER_ROUTING__MODE`), so the mode of a deployment is visible in the
deployment file and not only in a code default. The shipped deployment runs in
`manual`.

## Three different kinds of "manual"

They look alike and are not the same thing. Confusing them is the most common
misreading of this page.

| | Where it lives | What it does |
|---|---|---|
| **Controller manual mode** | `routing.mode: manual` | The controller selects nothing on its own. Every route must be named by a request. |
| **Per-request override** | `"override": {"provider": …, "model_alias": …}` in the route request | One request names the route it wants. It is validated and audited; it is not a mode. It works in every mode. |
| **Agent manual route** | The agent's own fallback, used when the controller is unreachable | The agent picks a route because there is no controller to ask. It is not a controller decision and is not recorded as one. |

A controller `409` (no route) is **not** a controller outage: the agent fails
closed and reports the no-route reason. Only a connection failure or a 5xx
triggers the agent's own manual fallback. See
[agent-integration.md](./agent-integration.md).

## The per-request override

```json
{
  "version": 1,
  "session_id": "sess-1",
  "capabilities": {},
  "override": { "provider": "minimax", "model_alias": "mm-fast" }
}
```

`model_alias` is required and must be a catalogue alias. `provider` is
optional; when it is given it must be the provider that serves the alias.

What the override **cannot** do:

- it cannot select a model that is disabled in the catalogue (`model_disabled`);
- it cannot select a model that lacks a required capability or task class
  (`capability_mismatch`);
- it cannot select a model inside its configured recurring unavailable window
  (`model_unavailable_window`);
- it cannot select a provider that is unavailable, exhausted, unknown or on
  cooldown (`provider_unavailable`, `quota_exhausted`, `quota_unknown`,
  `provider_cooldown`);
- it cannot break the session's route lease to another alias
  (`override_affinity_conflict`).

**A refused override refuses the request.** The controller never answers a
refused override with a different, automatically selected route: a caller that
asked for one specific route must not silently be given another one. The
answer is `409` with the decision body:

```json
{
  "decision": {
    "override_requested": true,
    "override_rejected": true,
    "override_reason_code": "override_affinity_conflict",
    "override_reason": "manual override rejected: …",
    "no_route_reason_code": "override_affinity_conflict",
    "routing_mode": "manual",
    "decision_id": "…"
  }
}
```

A refused override selects nothing: `selected_alias` and `selected_provider` are
absent from the body, because a decision that chose nothing names no route.

The refusal codes are stable:

| Code | Meaning | What the operator can do |
|---|---|---|
| `override_target_unknown` | The alias is not in the catalogue. | Fix the request; check the alias spelling against the catalogue. |
| `override_provider_mismatch` | The provider does not serve that alias. | Fix the request, or drop `provider` and let the catalogue decide. |
| `override_affinity_conflict` | The session holds a viable lease on another alias. | Release the session at a safe turn boundary: `POST /v1/sessions/{id}/release`. |
| the elimination code of the target | The target exists but a hard constraint removed it (`quota_exhausted`, `model_disabled`, `capability_mismatch`, `model_unavailable_window`, `provider_unavailable`, …). | The candidate list in the decision names the stage that eliminated it. |

An applied override records `override_applied: true` and
`override_reason_code: "selected_by_override"`. Every decision carries the
mode it was made under (`routing_mode`) and, when nothing was selected, a
`no_route_reason_code` — `manual_mode_no_route` in manual mode without an
override, `no_eligible_candidate` when every candidate was eliminated.

## Rolling the mode out

The rollout is manual → shadow → active, one step at a time, with the evidence
of the previous step in hand.

### 1. Manual (the baseline)

The controller selects nothing. Requests that name a route are served; requests
that do not are refused with `manual_mode_no_route`. This is the safe state to
stop in: it cannot send traffic to a route nobody chose.

### 2. Shadow (collect the evidence)

```yaml
routing:
  mode: shadow
shadow:
  min_observation_duration: 24h
  min_correlated_observations: 100
```

Shadow mode serves the policy decision *and* records the hypothetical
selection beside it. The live alias the agent receives is the policy's choice,
so shadow mode already routes by policy — it is not a dry run.

**Switching from `manual` to `shadow` changes the live routing.** The manual
baseline selects nothing: a request is served with the route it named, and a
request that names none is refused. Shadow mode answers with the policy's
choice instead. Shadow mode collects the evidence for the policy, it does not
keep the live traffic where it was — the deployment that routes by policy
already does, and the deployment that does not changes its traffic when it
switches. Read the mode table above before the switch, and read
[the report](#2-shadow-collect-the-evidence) before the traffic moves.

**What "the existing live route behavior" means.** Before the mode existed, the
controller answered *every* route request with the policy decision:
`internal/application/route.go` called the selector for every request and
returned its answer as the route. The shadow branch was a second evaluation on
top of that, switched on by the old `shadow.enabled` boolean. Shadow mode
preserves exactly that behaviour — the live route is still the policy decision
— and changes only how the branch is switched on: by the mode instead of by the
old boolean. The evaluation never changes the alias the agent receives, so the
live route is the same with the branch on and with the branch off.

Read the report:

```bash
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  "http://127.0.0.1:8080/v1/routing/shadow/report" | jq .readiness
```

| Readiness | Meaning |
|---|---|
| `PASS` | The gates are met: the evidence comes from requests the policy routed on its own, it was collected under one configuration and that configuration is the one the controller runs now, it spans the configured duration, the correlated sample is large enough, no evaluation failed for want of a consistent snapshot, no write failed or was dropped (the writer's counters cover the whole process, and a restart of the controller resets them), no evaluation could not be read (an evaluation that contradicts its own record — `identity_mismatch` — is one of them), no read was truncated, no evaluation of the window is still waiting to be written, and every evaluation of policy evidence reproduced the live route. |
| `INSUFFICIENT_DATA` | Not enough evidence yet, or the evidence has a hole (a dropped write, a failed write, an evaluation that could not be read (`identity_mismatch` is one of the reasons), a truncated read, an evaluation of the window that has not been written yet, a window that predates the writer or that ends after the report was produced), or the window mixes configurations, or it was collected under a configuration that has changed since, or the window holds no policy evidence at all: every evaluation named its route with an explicit override. |
| `FAIL` | The evidence contradicts the policy: an evaluation suggested a different route than the one that was used. |

`PASS` is evidence for a review, not an authorization. Shadow mode cannot
measure how a provider that was not selected would have performed: the
suggestion is counterfactual metadata. See
[shadow-routing.md](./shadow-routing.md).

**A shadow `PASS` does not authorize the production activation of the
gateway.** It is evidence about the *policy*, collected under the *routing*
contract. The activation of the Bifrost path is gated by the release checks
of [bifrost-activation.md](./bifrost-activation.md), and the verdict of the
managed path is in
[bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md). The two
are independent: the policy can be right while the gateway is not ready, and
the gateway can be ready while the policy has no evidence.

### 3. Active (policy routes the traffic)

```yaml
routing:
  mode: active
```

Only after all of the following hold:

- the shadow report reads `PASS` over a window of real traffic, and the
  mismatch count is zero;
- that traffic is evidence of the policy's own selection: requests that named
  their route with an explicit override are kept as audit records but are
  excluded from the evidence, so they never count towards the thresholds — a
  window whose every evaluation named its route holds no evidence at all and
  cannot reach `PASS` (see
  [shadow-routing.md](./shadow-routing.md));
- the evidence was collected under the configuration that is running now: the
  report's `config_consistency` gate has to be met, and after a material
  configuration change the observation window has to start after the change
  (see [shadow-routing.md](./shadow-routing.md));
- the smoke deployment runs the routing path end to end
  ([docs/smoke-test.md](./smoke-test.md), `deploy/e2e/`): that deployment uses
  its own configuration and a provider double, not the operator's, so it proves
  the code path, not the operator's configuration;
- every provider the policy may select has a documented, permitted quota
  source — a provider whose quota cannot be read stays `UNKNOWN` and is not
  selectable as if it were healthy
  ([docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md));
- the catalogue lists every alias the policy may choose, with its tasks and
  capabilities ([docs/model-catalogue.md](./model-catalogue.md));
- the operator knows what the fail-closed answer looks like: when no
  candidate is eligible the controller answers `409` with
  `no_route_reason_code: "no_eligible_candidate"`. It does not fall back to
  another provider on its own.

### Rolling back

Rollback is a configuration edit and a restart. It deletes nothing.

This is the **routing rollback**, and it is not the same operation as the
**gateway rollback**. The routing rollback moves the controller back to
`manual`; the gateway rollback stops the Bifrost gateway so the traffic goes
back to LiteLLM. They are separate operations, they have separate owners, and
neither one does the other: stopping the gateway does not change the routing
mode, and moving the mode to `manual` does not stop the gateway. Both are in
[bifrost-activation.md](./bifrost-activation.md#6-does-something-need-to-go-back).

In the Compose deployment the mode lives in `deploy/compose.yaml`:

```yaml
      QUOTA_ROUTER_ROUTING__MODE: manual
```

```bash
cd deploy
docker compose up -d --wait quota-controller   # restarts with the new mode
docker compose logs quota-controller | grep "routing mode in effect"
```

After a rollback:

- the decision history, the shadow evaluations, the quota snapshots, the usage
  records and the session leases are all still there — the mode change deletes
  nothing;
- the leases stay but decide nothing: in manual mode the route comes from the
  request, not from the pin. A lease that contradicts a request is refused
  with `override_affinity_conflict`, so release the session at a safe turn
  boundary if the traffic must move;
- the running agent keeps working: it gets `409` and the no-route reason, or
  its own manual fallback when the controller is unreachable.

Rolling back from shadow to manual stops the collection of evaluations. The
report still reads the evidence that was collected.

## Session affinity and in-flight turns

A mode change does not switch a model in the middle of a turn. The controller
answers a route request; the agent calls the gateway directly — LiteLLM on the
baseline path, the Bifrost gateway on the managed path. The controller is
not in the streaming path, so nothing it decides can interrupt bytes that are
already being streamed.

The rules that bound a switch:

- no mid-stream switch — a turn that has started finishes on the route it
  started on;
- no blind replay of a partially streamed answer;
- no implicit retry of a tool call — a tool may already have executed
  ([docs/turn-boundary-migration.md](./turn-boundary-migration.md)).

A change of mode applies to the **next** request. An in-flight turn keeps its
route.

## When no route is available

The controller fails closed. There is no implicit third-party fallback and no
automatic retry of a refused request.

| Situation | Answer |
|---|---|
| Manual mode, no override | `409`, `no_route_reason_code: "manual_mode_no_route"` |
| Manual mode, refused override | `409`, `override_reason_code` names the cause |
| Every candidate eliminated | `409`, `no_route_reason_code: "no_eligible_candidate"`; the decision lists each candidate with the stage that eliminated it |
| Both providers unavailable | The same as above — the provider states are in the candidate list (`provider_unavailable`, `quota_exhausted`, `health_unknown`) |
| Controller unreachable | The agent's own manual fallback or a hard failure — the agent's choice, not the controller's ([docs/agent-integration.md](./agent-integration.md)) |

Inspect what happened:

```bash
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  "http://127.0.0.1:8080/v1/routing/decisions" | jq '.decisions[0].decision'
```

## Troubleshooting

| Symptom | What to check |
|---|---|
| Controller does not start after a mode change | The mode spelling: `routing.mode must be manual, shadow or active, got "…"` names the offending value. |
| Controller does not start after upgrading from a pre-mode release | `shadow.enabled` was removed. Remove it and set `routing.mode`. |
| Every request answers `409 manual_mode_no_route` | The controller is in manual mode and the request names no route. Either send an override or move the mode to shadow/active. |
| A request answers `409 override_target_unknown` | The alias is not in the catalogue. Compare with `litellm.model_aliases` in the configuration. |
| A request answers `409 override_provider_mismatch` | The provider does not serve that alias. Drop `provider` from the override. |
| A request answers `409 override_affinity_conflict` | The session holds a viable lease on another alias. Release it at a safe turn boundary: `POST /v1/sessions/{id}/release`. |
| The wrong route was selected | Read the decision: `selected_reason_code`, the `rejected` list with its stage and code, `configured_priority`, `affinity_influenced` and `routing_mode` say why. |
| The shadow report reads `INSUFFICIENT_DATA` | The evidence is too thin or has a hole. The `window` and `writer` sections say which. |
| The shadow report reads `FAIL` | A completed evaluation disagreed with the live route. The `mismatches` section names the category. |
| After the rollback the traffic still goes to the old route | The route came from the agent's own fallback, or the session still holds a lease. Check the decision's `routing_mode` and the agent's logs. |

The wider matrix — the services, the store and the network — lives in
[deployment.md](./deployment.md).

## See also

- [shadow-routing.md](./shadow-routing.md) — the shadow evaluation and its
  readiness report
- [routing-request.md](./routing-request.md) — the versioned request contract
- [routing-decision-history.md](./routing-decision-history.md) — the decision
  audit trail
- [session-affinity.md](./session-affinity.md) — the session route lease
- [deployment.md](./deployment.md) — the deployment, the logs and the recovery
  procedures
