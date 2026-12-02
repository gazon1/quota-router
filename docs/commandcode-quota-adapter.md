# Command Code quota adapter

Issue: [gazon1/quota-router#11](https://github.com/gazon1/quota-router/issues/11)
Gate: [gazon1/quota-router#4](https://github.com/gazon1/quota-router/issues/4) — **closed, negative on quota visibility**
Code: [internal/provider/commandcode](../internal/provider/commandcode)
Evidence: [compatibility matrix](./litellm-provider-compatibility.md#command-code-quota-alpha-routes)

## Outcome

Command Code subscription quota is **`UNKNOWN`**, reason
`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`. The quota part of the adapter is a
constant answer, not a client: `Fetch` reads no quota, and nothing in this
package turns an answer into a remaining entitlement.

This is the outcome #11 specifies for a negative or inconclusive gate:

> If no such API exists, the correct result is subscription quota UNKNOWN with
> reason `unsupported_no_documented_quota_api`. Do not estimate remaining
> subscription quota from API credits, billing-period usage, token totals, model
> listings, successful inference calls, or local usage.

The adapter also observes the provider's **health**, which is a different
question with a different answer: the documented model listing says whether
the provider is reachable and accepts the credential, never how much
subscription quota is left. The listing is read for reachability only, and no
quota is derived from it — the rule above is not weakened by it. See
[the health probe](#the-health-probe) below.

## Why

The #4 spike established a documented **inference** surface only:

```
Base: https://api.commandcode.ai/provider/v1
POST /chat/completions   POST /responses   POST /messages   GET /models
```

Every one of those is a LiteLLM/inference integration endpoint. None reports
remaining subscription entitlement, so an adapter that called one and inferred
quota from the answer would be inventing the number that routing depends on.

The `/alpha` routes were probed as #4 evidence and did answer `200` with a quota
shape (`windowLimits.fiveHour` / `.weekly` with `used`, `cap`, `resetAt`). They
are recorded in [the matrix](./litellm-provider-compatibility.md#command-code-quota-alpha-routes)
and **deliberately not implemented**:

| Reason | Consequence |
|---|---|
| Undocumented — no published contract | may change or vanish without notice |
| Not confirmed as permitted for automated polling | polling them could breach the terms |
| Only the inference base is documented | nothing binds `/alpha` to a supported schema |

A cleaner response shape is not permission. Schema availability is an argument
for a new gate, not for shipping a client, so this package cannot be pointed at
`/alpha` by editing a config value — the adapter has no quota endpoint, and the
base URL it carries serves the health probe alone.

## What the adapter does

| Field | Value | Why |
|---|---|---|
| `Snapshot` | `UNKNOWN` + `UnsupportedNoQuotaAPI` | no documented source |
| `Windows` | `nil` | never zero remaining, never a partial set |
| `Confidence` | `NONE` | nothing was parsed |
| `Source` | `none: no documented Command Code subscription quota source` | not an inference endpoint, so it cannot read as one |
| `ProviderState` | the health of the provider, or `UNKNOWN` / `NOT_PROBED` when nothing was probed | independence: a health answer is a health answer, and a quota observation never produces one |
| `CooldownUntil` | zero | a quota refusal is not a routing exclusion |

A failed probe is `UNAVAILABLE` with the reason that says which failure it was
(auth refused, plan capped, server error, timeout, unreachable) — never
`DEGRADED`, because the routing policy allows a degraded provider and a
provider that does not answer is not one that answers badly. `UNKNOWN` /
`NOT_PROBED` is the state of a provider that was not probed at all, and it never
becomes healthy by itself.

## The health probe

The probe is `GET https://api.commandcode.ai/provider/v1/models` with the
Provider API key: the documented catalogue endpoint, with no inference, no
completion and no balance read. It is **opt-in by configuration** — without
`QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY` nothing is probed and the
provider's health stays unknown, so a deployment that never names the key
behaves exactly as it did before a probe existed.

The base URL is checked at startup, not at the first request: only the
documented host on `https`, or a loopback address for a test, may receive the
provider key. A base URL that would carry the credential elsewhere is a
startup error, the way the MiniMax adapter's is.

A 2xx is only half of the answer: the body has to be the **listing** itself —
an object of the kind `list` with a list of models, each with an id. An
intermediary that answers 200 with a page of its own says nothing about the
provider, so it must not let the provider into routing: a body that is not a
listing makes the provider `UNAVAILABLE` with the reason `PROVIDER_ERROR`. The
kind of the object is part of the check: an answer that calls itself an error
is not a listing even when it carries models, and an answer with no kind at
all is refused for the same reason. The check is the minimal structure of the
listing and not the whole catalogue, because the listing holds what the
account may call, and that changes.

What a healthy provider means is worth stating plainly: the probe confirms
that the endpoint answers and that the credential is accepted. It does **not**
confirm that every model of the routing catalogue can be called — an empty
listing is a healthy answer (the provider offers nothing), and a model that
the listing does not hold may still fail when it is called. `HEALTHY` is the
availability of the provider's API, not a promise about each configured model
id.

The quota is unaffected by all of it. `Fetch` returns the same
`UNKNOWN`/`UnsupportedNoQuotaAPI` snapshot with or without a credential, and the
unknown-quota opt-in
([docs/unknown-quota-opt-in.md](./unknown-quota-opt-in.md)) still covers this
provider: a health observation is not a quota reading.

## Individual usage is separate

Command Code credits and usage stay available to the *operator* through Studio
Usage and the CLI's `/usage`. They are not part of this adapter and must not be
converted into quota here: credits are a billing balance, and "credits spent" is
a period total, not a remaining rolling entitlement. `quota.Usage` carries that
kind of locally observed accounting with its own `Origin`, and the two types are
never converted.

## When this changes

Reopen only if Command Code publishes a quota interface that #4 can verify:
exact host and path, auth requirements, response semantics, which field is the
remaining subscription entitlement, and its freshness/reset behaviour. Then
record all of it on #11 before writing a line of polling code, and map only that
verified field into the normalized model.

## Tests

`internal/provider/commandcode/quota_test.go` and
`internal/provider/commandcode/health_test.go`:

| Test | Asserts |
|---|---|
| `TestFetchReportsUnsupportedNotZero` | UNKNOWN + reason, no windows, `NONE` confidence, health `UNKNOWN`/`NOT_PROBED`, no cooldown; a `StateAt` freshness bound (positive, zero and negative) cannot convert the refusal into another diagnosis |
| `TestNoQuotaSourceIsEverNamed` | no source of this adapter names a quota endpoint — the model listing is a health source, never a quota one |
| the health tests | a probe that answers reports health and never a quota; a probe that fails excludes the provider; a timeout and an unreachable host are told apart; a provider without a credential is not probed at all; the key can only travel to the documented host; the documented base URL is the default |

The quota part still makes no request, and the health probe is the only
transport in the package: it is aimed by the adapter's own fields and replaced
by the test's own client, so a test never touches the network.

No fixtures are needed and none exist: there is no quota response to parse. The
`/alpha` schemas already captured under `docs/fixtures/smoke/` stay as gate
evidence and are not test input for this package.
