# Unknown subscription quota and the explicit opt-in

A provider whose subscription quota cannot be established is **UNKNOWN**, not
available and not exhausted. The selector excludes such a candidate by default:
routing to a provider whose remaining quota nobody knows is not a decision the
policy can make on evidence.

Some providers have no documented, permitted quota API at all. Command Code is
the case this repository knows: its quota adapter reports `UNKNOWN` with the
reason `UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`, and it stays that way. This
document describes the one supported way to use such a provider anyway.

## The policy

`routing.unknown_quota_opt_in` is a list of names the operator accepts:

```yaml
routing:
  unknown_quota_opt_in:
    - commandcode                                  # every model of the provider
    - commandcode/stealth/glyph-cluster:free      # one model only
```

- The list is **empty by default**. An unknown quota is then ineligible, and
  the decision says `quota_unknown`.
- An entry names a provider or one model id (`<provider>/<model>`, exactly the
  id the catalogue holds). An entry that names neither is a startup error.
- An opted-in candidate is eligible when **every other hard constraint** passes:
  the catalogue entry is enabled, the required capabilities are verified, the
  provider is healthy, no cooldown is active, no unavailability window is
  open, and the session-affinity rules hold. The opt-in never overrides any of
  them.
- An explicit route (`override.model_alias`) follows the same policy. There is
  no bypass for a named route: without the opt-in, an override of a provider
  with an unknown quota is refused by the quota stage.

### What the opt-in accepts, and what it does not

The opt-in accepts **one situation only**: a provider that documents no quota
source at all, whose observation therefore carries the reason
`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`. That is what the operator accepted — a
subscription limit nobody can read.

Every other unknown quota is a **missing measurement**, not an accepted one, and
the opt-in does not cover it:

| The observation | The opt-in covers it? | The decision says |
|---|---|---|
| `UNSUPPORTED_NO_DOCUMENTED_QUOTA_API` — the provider documents no quota source | **yes** | `quota_unknown_opt_in` |
| The snapshot is stale | no | `quota_unknown` |
| The last poll failed (transient) | no | `quota_unknown` |
| The snapshot is malformed | no | `quota_unknown` |
| The provider was never polled at all | no | `quota_not_observed` |

The distinction matters: an operator who opted a provider in accepted an
*unknown subscription limit*, not an *unchecked quota*. A provider that nobody
observed is not a provider with an unsupported quota — it is a provider nobody
looked at, and the fail-closed default is right for it.

One rule owns this, and every path reads it: the ordinary selection, the manual
override and the session affinity cannot disagree about whether the opt-in
applies.

**The opt-in never carries an affinity route of its own.** A session that is
pinned to an alias is held there through *transient* eliminations — that is
the affinity's own rule, and it predates the opt-in. A pinned alias whose quota
is stale or failed therefore stays pinned even though the quota stage would
not select it anew. The opt-in does not widen that: it only decides whether a
candidate may pass the quota stage in the first place, so a pinned alias is
never *promoted* by the opt-in either.

## What it does not do

The opt-in is an acceptance, not a measurement.

- The quota state stays `UNKNOWN` in every snapshot, decision, status and
  diagnostic. No remaining fraction, no reset time and no `AVAILABLE` state is
  synthesized.
- The selected route carries the caveat: the decision reports
  `unknown_quota_opt_in_code: quota_unknown_opt_in` and a prose reason naming
  the accepted provider or model, and the candidate evaluation still reports
  `quota_state: UNKNOWN` with its unknown reason.
- `GET /v1/status` lists the configured opt-in under `unknown_quota_opt_in`,
  so an operator can see that a provider is routed with an unknown quota
  because they said so.
- A provider-side HTTP 429 or a daily request cap is a request or provider
  failure signal. It is never read as "the subscription has N left" and never
  as a reset schedule.

## The operational trade-off

Opting in means accepting that the provider's subscription limits are unknown:
the provider may answer 429 (rate limit, daily request cap) at any time, and
the controller cannot tell that apart from any other rate limit before the
provider says so. The controller does not retry a failed request against
another provider after generation or a tool call may have begun.

## Command Code specifically

Command Code's subscription quota is **unverified and UNKNOWN** in this
repository, with or without the opt-in:

- the quota adapter reports `UNKNOWN`
  (`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`), because no documented, permitted
  quota API was established;
- the free-tier models additionally carry a provider-side daily request cap
  (see [litellm-provider-compatibility.md](./litellm-provider-compatibility.md)),
  which is a provider limit, not a subscription quota reading;
- opting `commandcode` in makes `free-coding` eligible **at the quota stage**.
  The alias is then served by LiteLLM directly until the controller can route
  it, and it is selected by the controller only if every other hard constraint
  passes too.

### The health stage observes Command Code separately

The opt-in relaxes the **quota** stage and nothing else. The health stage is a
separate observation, and it is no longer empty for Command Code:

| Stage | Command Code |
|---|---|
| `quota` | `UNKNOWN` (`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`) — relaxed by `routing.unknown_quota_opt_in: [commandcode]` |
| `provider_health` | observed by the documented model listing: `HEALTHY` when the provider answers, `UNAVAILABLE` when it does not |

The probe is `GET https://api.commandcode.ai/provider/v1/models` with the
Provider API key: the catalogue endpoint, with no inference, no model call and
no balance read
([docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md#command-code-health-probe)).
It is **opt-in by configuration**. Without
`QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY` nothing is probed, the health
stays `UNKNOWN` (`NOT_PROBED`) and the candidate is eliminated as before:

```yaml
providers:
  # no base_url: the quota adapter calls nothing for it
  commandcode: {}
```

A failed probe is `UNAVAILABLE` — the credential refused, the plan capped, the
provider failing, the answer lost to a timeout — and the provider is excluded.
It is never `DEGRADED`: the routing policy allows a degraded provider, and a
provider that does not answer is not one that answers badly. The observation
goes stale on its own (three polling intervals), so a provider that stopped
answering stops being routed to.

The health answer never becomes a quota. Command Code's quota stays `UNKNOWN`
(`UNVERIFIED`) in every snapshot, decision and status, and no probe can turn it
into a number — the opt-in and the probe are two different facts about two
different things.

Without the entry under `providers` the provider is *not observed* rather than
*unsupported*, and no opt-in can cover it — the two are different facts, and
only the second one is a documented absence of a quota source.

A provider whose health nobody observed is still not one the policy can route
to, so the opt-in does not override the health stage, and it should not.

No undocumented endpoint, scraping, billing inference or quota estimation is
used to obtain a quota reading for Command Code, and none may be added to
replace this opt-in.

## Enabling it

1. Add the provider or model id to `routing.unknown_quota_opt_in` and restart
   the controller. The startup log names the mode; the status endpoint lists
   the opt-in. A provider that documents no quota API must also be listed under
   `providers` (with no base URL), or its quota stays unobserved and the opt-in
   has nothing to cover. Its health is observed separately: a credential
   (`QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY`) enables the probe, and
   without one the provider is excluded as unobserved.
2. Watch the decision explanations: a route that rests on the opt-in carries
   `quota_unknown_opt_in` and `quota_state: UNKNOWN`.
3. Revert the entry to return to the conservative default. The change is a
   configuration change, not a state change: nothing has to be migrated.

## Tests

- `internal/routing/unknown_quota_test.go` — default deny, provider-level and
  model-level opt-in, the hard-constraint precedence, exhausted quota, the
  override path and the decision id. It also covers what the opt-in does *not*
  accept: a stale, transient or malformed quota, a provider nobody observed,
  and the fact that the opt-in never carries an affinity route of its own.
- `cmd/quota-controller/main_test.go` — a provider without a quota API is
  polled and observed as `UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`, with the health
  state `UNKNOWN`.
- `internal/config/config_test.go` — a provider that documents no quota API
  loads without a base URL, and a provider that does need one is refused at
  startup by its own adapter.
- `internal/config/unknown_quota_test.go` — the configuration shape, the
  comma-separated environment form and the startup error for an unknown name.
- `internal/server/unknown_quota_test.go` — the opt-in in the operator status.
