# ADR: the admission of an attempt and the usage of an attempt are two streams

Issue: [gazon1/quota-router#187](https://github.com/gazon1/quota-router/issues/187)
Date checked: **2026-12-13**
Status: **Accepted.** The budget policy of the Bifrost path is unchanged; this
document fixes the meaning of the two streams so that neither of them is
read as the other one.

The hook of the Bifrost gateway lives in
[`deploy/bifrost-spike/embedded`](../deploy/bifrost-spike/embedded) and the
Controller that owns the quota lives in this repository. This document is the
contract between them.

## The question

The gateway asks the Controller for the admission of an attempt before it
calls a provider. The admission is the unit the daily request budget of the
account is counted in, and the Controller never undoes it.

The gateway also reports the usage of the attempt when the attempt ends. The
usage event is the observation of what a provider did: the tokens, the
outcome and the latency.

The two are not the same thing, and the sequence of the hook makes them
diverge:

1. the attempt is reserved in the durable spool of the gateway;
2. the Controller admits the attempt, and the budget is charged;
3. the reservation is armed, which is the durable proof that the attempt may
   reach a provider;
4. the attempt is dispatched, and the provider is called;
5. the terminal outcome of the attempt is committed to the spool and
   delivered to the Controller.

Between steps 2 and 3 the budget is charged and no provider has been called.
The gateway may also die between steps 3 and 5, and then the outcome of the
attempt is unknown.

## The decision

**The admission is the unit of the budget, and it is not compensated.** A
successful admission stays charged when the dispatch that follows it does
not happen: the arming fails, the gateway dies, or the provider is never
reached. The Controller counts admitted attempts, not provider calls.

**The usage telemetry is an observation of the provider, not a second
ledger.** An attempt that never reached a provider has no usage event, and
an attempt with an unknown outcome is reported as `AMBIGUOUS`. The
telemetry never charges anything and never undoes a charge.

The consequence is stated plainly, because the opposite would be a false
claim: **not every successful admission has a usage record.** The two streams
are in correspondence for the attempts that were dispatched, and they are
not in correspondence for the attempts that were admitted and never
dispatched. Neither stream is a substitute for the other, and no
reconciliation of the two may assume a one-to-one relation.

If the product contract ever requires every admission to appear in the usage
of the account, that is a different decision with a different shape: it needs
a durable record of the admission itself, written before the dispatch and
delivered like any other observation. It cannot be derived from the
reservation, because the reservation is dropped exactly in the cases where
the admission happened and the provider was not called. That change is not
made here: it changes the meaning of the usage stream and of the recovery.

## What the recovery does with the window

The recovery of the spool follows the durable facts and nothing else:

| The durable facts of the attempt | What the recovery does | Why |
|---|---|---|
| The event of the attempt is on the disk | The event wins, the reservation is dropped | The terminal commit finished, so the real outcome is known |
| The reservation was armed and the arming was confirmed | The attempt becomes an `AMBIGUOUS` event | The provider may have been called |
| The arming began and was never confirmed | The reservation stays uncertain and needs an operator | The armed content may have survived a failed transition |
| The reservation was never armed | The reservation is dropped, no event is created | The attempt never reached a provider, so there is nothing to report |
| The reservation was released | The reservation is dropped, no event is created | The attempt was refused before the dispatch |

The second row is the only one that turns a reservation into a usage event,
and it is the only one that may report an attempt whose provider call is
unknown. A reservation that was never armed belongs to an attempt that never
reached a provider, even when the Controller had already admitted it: the
admission is charged, and the telemetry of that attempt does not exist.

## The identity of an attempt

The identity travels from the reservation to the row of the Controller and is
never rebuilt on the way:

| The identity | What it names | Where it lives |
|---|---|---|
| `request_id` and `attempt` | The attempt of one request | The name of the file of the spool, the identity of the row of the Controller |
| `attempt_id` | The admission that the Controller charged | The reservation, the event and the `admission_attempt_id` of the row |
| `decision_id` | The decision that the request was bound to | The reservation, the event and the row |

The rules that follow from it:

- the `attempt_id` of an attempt is the same from the reservation to the
  admission, to the event and to the row of the Controller;
- two attempts of one request are two records of the spool and two rows of
  the Controller: they never overwrite each other;
- an event whose identity does not belong to the reservation it replaces is
  not committed, so the Controller never receives an observation of an
  attempt nobody charged;
- a repeated delivery of the same attempt is a success that writes nothing:
  the Controller holds the identity already;
- a `409` of the Controller means that the pair of the request and the
  attempt is on record with a different content: that pair is the key the
  Controller derives from the report itself, so a `409` can only be about
  the identity of the report that asked. The Controller keeps the row it has
  and writes the disagreement as a conflict record, and the gateway treats
  the answer as "this identity is accounted for" and leaves the spool. The
  gateway never resolves the disagreement itself: it has no second copy of
  the truth of the Controller, and the answer of the Controller carries no
  row to compare the attempt id of;
- an attempt with an unknown outcome is never dispatched again: there is no
  retry and no fallback, and the provider is not called a second time.

The wire form of the event is a contract of the repository:
[`deploy/bifrost-spike/usage-event.contract.json`](../deploy/bifrost-spike/usage-event.contract.json).
The gateway writes it, the Controller reads it, and both sides are proved
against the same file.

## The durability of the spool

The two streams meet in the durable spool of the gateway, and the spool has
a level: it survives the crash of the gateway process, and it survives the
crash of the host when the filesystem of the volume honours the flush of the
file and of the directory and the volume is a local filesystem or a block
device whose cache is flushed. The level is named, the assumptions of the
filesystem are named, the check the operator runs and the decision of the
operator when the check fails are written down in the runbook:
[`The durability level of the spool`](./bifrost-rollout.md#the-durability-level-of-the-spool).

Two properties of this contract depend on that level and not on the
sequence of the calls. The evidence of a lost attempt is never deleted by a
later successful cycle: an ambiguous event is on the disk before it is
delivered, and a dead letter or a quarantined file stays visible across the
restarts. And a durable event survives the crash of the gateway and is
delivered later, exactly once: the crash matrix of the spool is proven
against the published image, not only against the package.

## What is out of scope

- The budget policy itself: the admission is charged and is not compensated.
- The routing of the gateway: the Controller stays the only owner of the
  quota, the admission and the routing.
- The storage of the spool: the file based spool stays, it is bounded, and
  the recovery of the transitions stays as it is.
- The production rollout: this document changes no routing mode, no
  credential and no traffic. Issue #181 and issue #182 keep their own
  acceptance gates.
