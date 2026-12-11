# Local daily request budgets

Issue: [gazon1/quota-router#172](https://github.com/gazon1/quota-router/issues/172)
Code: [internal/budget](../internal/budget), [internal/store/budget.go](../internal/store/budget.go),
[internal/config](../internal/config)
Identity rules: [canonical-registry.md](./canonical-registry.md)

## What a budget is

A budget is an operator-configured cap on the requests **this installation**
routes: how many requests per local day may go to one provider and to one
canonical model. It is not a provider subscription quota, not a spend budget and
not a token limit, and it never subtracts anything from a provider's quota.

The ledger of admissions is the authority for the cap. The usage rows are
observational telemetry: the LiteLLM callback is best-effort, it drops reports
when the controller is down, and a missing usage row never means zero
requests.

## Configuration

```yaml
budgets:
  # The IANA zone whose local calendar day is the budget period. UTC by default.
  timezone: Europe/Moscow
  # One cap for every request of a canonical provider, whatever model it uses.
  providers:
    minimax:
      daily_requests: 1000
  # One cap for one canonical provider and upstream model.
  models:
    minimax/MiniMax-M2.7:
      daily_requests: 500
```

| Setting | Meaning |
|---|---|
| `budgets.timezone` | The zone the period runs in. `UTC` by default. `Local` is refused: it would mean the zone of the host. |
| `budgets.providers.<provider>.daily_requests` | The cap of every request of that provider. The key is the canonical provider id. |
| `budgets.models.<provider>/<model>.daily_requests` | The cap of that canonical model. The key is the canonical provider and upstream model id, exactly the model name of the catalogue. |

The semantics of a cap are distinct:

- **absent** — unlimited;
- **0** — every request is refused;
- **positive** — the hard maximum of admitted requests in the period.

A configuration without a `budgets` section changes nothing: nothing is
limited, and no admission is written.

The provider and model caps are conjunctive: a request is admitted only when
every applicable cap has capacity left.

The keys are canonical identities, never client aliases. Two aliases that
reach the same upstream model share one counter, so an alias cannot be used to
get a second budget. A cap that names a provider or a model this installation
does not have is a startup error: a cap that never matches a request would read
as a limit that nothing enforces.

The model keys hold a slash, so they are file-configured only, like the
recurring unavailability windows. The timezone can be set from the environment
(`QUOTA_ROUTER_BUDGETS__TIMEZONE`).

## The period

The period is one local calendar day in the configured zone: it starts at local
midnight and ends at the next local midnight, and the bounds are half-open
(start inclusive, end exclusive). A DST day is therefore 23 or 25 hours long,
and the cap resets at local midnight rather than 24 hours after the first
request. Admission timestamps are stored in UTC.

Where the clock jumps forward at midnight the local midnight does not exist.
The day then starts at the first instant that belongs to it, and the day
before ends exactly there: the periods follow one another, and no request
falls between two of them or into two of them.

Changing the timezone changes the period the cap is counted in, because the
period is computed from the timestamps that are stored, not from a stored day
label.

## The admission

One admission is one upstream attempt:

1. the caller resolves the **canonical identity** of the request through the
   catalogue — the provider id and the upstream model id — and not from a
   caller-supplied alias string;
2. the caller charges the attempt with an opaque attempt identity, before the
   upstream call;
3. the store counts the provider scope and the model scope in the current
   period, applies both caps and records the attempt.

The count and the insert happen in one transaction, and the transaction starts
with `BEGIN IMMEDIATE` (the `_txlock=immediate` DSN parameter), so the write
lock is taken before the count is read. Concurrent requests — in one process and
in another controller process on the same database file — are serialized, and
the cap holds at the boundary.

The rules that make the count trustworthy:

- **One attempt identity consumes at most one slot.** A redelivered attempt is
  refused with `ErrAttemptAdmitted` instead of charging a second slot. A retry
  is a new attempt and carries a new identity, so it consumes a new slot.
- **An admitted attempt stays charged.** A provider error, a cancellation and
  an ambiguous outcome are all charged: the admission is committed before the
  upstream I/O, and an ambiguous outcome is never refunded. No callback is
  needed for the count to stay correct.
- **A failure is a failure.** A locked, corrupt or unreadable database refuses
  the request. A count that cannot be verified is not capacity, so the
  admission fails closed instead of admitting an over-budget request.
- **Only the identity and the instant are stored.** No prompt, response, tool
  payload, credential or provider error reaches the ledger.

The admission itself is a strict contract, checked at the ledger boundary:
the attempt identity and the canonical identity are present, the period is a
non-empty half-open interval, the attempt instant lies inside it and the caps
are not negative. A broken admission is refused with its own error and
charges nothing; it is never repaired silently, because the period is
computed by the service, not by the ledger.

## The contract for the gateway hook (#173)

The hook that admits a request before it is dispatched is
[#173](https://github.com/gazon1/quota-router/issues/173). It has to keep these
invariants:

### The attempt identity is globally unique

`attempt_id` is the primary key of the ledger, so an identity is unique for
every attempt of every provider and model of the installation. The hook must
therefore:

- give a **new** identity to every new attempt;
- keep the **same** identity when the same attempt is delivered again;
- give a **new** identity to a real retry, which is a new attempt and
  consumes a new slot;
- never reuse an identity across requests or across models.

The identity is a UUID from the standard infrastructure of the project, not a
hand-made one. The primary key stays a single column: the contract is a
globally unique identity, so a composite key would only hide a reused
identity instead of refusing it.

### The admission comes before the upstream call

```
Resolve request
      |
      v
Canonical Identity
      |
      v
Generate AttemptID
      |
      v
Budget admission  -- denied --> Reject request
      |
      v
Call upstream
      |
      v
Record outcome / usage
```

- the upstream is never called before a successful admission;
- a slot is never returned after an upstream error or a cancellation;
- the usage callback is never the source of truth for a cap;
- a redelivery of an already admitted attempt does not admit it again.

### The two kinds of quota stay apart

A provider subscription quota is the real quota of the provider; a budget is
a local cap of the installation. They keep their own tables, their own reason
codes and their own accounting, and neither of them is derived from the
other.

## Reading the state

`budget.Status` reports, for the current period: the cap, how many requests
were admitted, how much is left (never negative), the instant the period resets
and the zone it runs in. An unlimited scope reports no cap and no remainder
rather than a number that means nothing.

## Retention

The ledger is pruned by `sqlite.retention.budget_admissions` (30 days by
default). The bound is never shorter than two days, so a record that still
counts towards the running period is never deleted.

## What is not here

- The gateway hook that admits a request before it is dispatched is
  [#173](https://github.com/gazon1/quota-router/issues/173).
- Selector eligibility and session rotation under a cap is
  [#174](https://github.com/gazon1/quota-router/issues/174).
- The management API and the operator UI surface is
  [#158](https://github.com/gazon1/quota-router/issues/158) and
  [#159](https://github.com/gazon1/quota-router/issues/159).
- Provider subscription quota polling, token or cost budgets, per-user or
  per-session budgets, alerts and rolling windows: none of them are here.
