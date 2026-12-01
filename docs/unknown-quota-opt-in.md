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

### The health stage still refuses Command Code today

The opt-in relaxes the **quota** stage and nothing else, and one other stage
refuses Command Code before the opt-in can matter:

| Stage | Command Code, 2026-12-01 |
|---|---|
| `quota` | `UNKNOWN` — relaxed by `routing.unknown_quota_opt_in: [commandcode]` |
| `provider_health` | **`health_not_observed`** — the candidate is eliminated |

A provider gets a health row only from a **quota adapter**, and this build
wires exactly one: `minimax`. A `providers.commandcode` entry is refused at
startup ("no quota adapter for this provider"), so Command Code is never
polled, never has a health row, and the health stage eliminates its candidates
as transient. The opt-in does not override it, and it should not: a provider
nobody observes is not one the policy can route to.

So with the opt-in in place the controller still answers `409` with
`health_not_observed` for a Command Code request, and a Command Code leg runs
as a **direct MCode → LiteLLM call with the alias named by hand** — outside the
controller's policy. That is a gap, not a pass, and it is recorded as one in
[docs/mcode-byok-verification.md](./mcode-byok-verification.md).

Wiring a Command Code health source (a documented quota API, or a health probe
that is not a quota reading) is a separate change; the opt-in does not stand in
for it.

No undocumented endpoint, scraping, billing inference or quota estimation is
used to obtain a quota reading for Command Code, and none may be added to
replace this opt-in.

## Enabling it

1. Add the provider or model id to `routing.unknown_quota_opt_in` and restart
   the controller. The startup log names the mode; the status endpoint lists
   the opt-in.
2. Watch the decision explanations: a route that rests on the opt-in carries
   `quota_unknown_opt_in` and `quota_state: UNKNOWN`.
3. Revert the entry to return to the conservative default. The change is a
   configuration change, not a state change: nothing has to be migrated.

## Tests

- `internal/routing/unknown_quota_test.go` — default deny, provider-level and
  model-level opt-in, the hard-constraint precedence, exhausted quota, the
  override path and the decision id.
- `internal/config/unknown_quota_test.go` — the configuration shape, the
  comma-separated environment form and the startup error for an unknown name.
- `internal/server/unknown_quota_test.go` — the opt-in in the operator status.
