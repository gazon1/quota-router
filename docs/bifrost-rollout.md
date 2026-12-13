# The Bifrost rollout and rollback runbook

Issues: [gazon1/quota-router#180](https://github.com/gazon1/quota-router/issues/180),
[#181](https://github.com/gazon1/quota-router/issues/181),
[#182](https://github.com/gazon1/quota-router/issues/182)
Code: [deploy/compose.bifrost.override.yaml](../deploy/compose.bifrost.override.yaml),
[internal/bifrostconfig](../internal/bifrostconfig),
[deploy/bifrost-spike/embedded/quota_decision](../deploy/bifrost-spike/embedded/quota_decision)
Decision: [bifrost-evaluation-adr.md](./bifrost-evaluation-adr.md)

This is the operator's runbook for the Bifrost gateway. It describes what the
deployment is, how traffic moves to it, how it comes back, and what to look at
when it misbehaves.

## What the deployment is

The gateway is an **overlay**, not a replacement:

```text
docker compose -f compose.yaml -f compose.bifrost.override.yaml up -d
```

The base Compose file keeps LiteLLM and the Controller exactly as they are.
The overlay adds one service, `bifrost`, and mounts a generated configuration:

| Part | Where it comes from | Who owns it |
|---|---|---|
| The image | `ghcr.io/gazon1/quota-router-bifrost:sha-<commit>@sha256:...` in `deploy/bifrost-image.env` | the publication workflow of #180 |
| The configuration | `deploy/bifrost-config.json`, generated from `deploy/bifrost-config.source.yaml` | the canonical catalogue of Go (#157) |
| The spool of the usage events | the volume `bifrost-data`, `/app/data/usage-outbox` | the gateway; the Controller stays the owner of the quota truth |
| The decision | `GET /v1/alias/decisions/{id}` on the Controller | Go |

The image is pinned **by digest**. The tag names the release, the digest names
the bytes. A rebuilt tag never changes what a deployment runs.

The configuration is generated, never edited by hand:

```sh
go run ./cmd/bifrost-config \
  --config deploy/bifrost-config.source.yaml \
  --out deploy/bifrost-config.json
```

`--check` compares the committed file with the projection of the source and
fails when they differ. The CI runs exactly that check, so a hand-edited
gateway configuration cannot reach a deployment.

## The rules that are not negotiable

1. **Manual routing stays the default.** The overlay does not change
   `routing.mode`. A request reaches the Bifrost path only when the Codex
   Router is pointed at it explicitly, and the Go controller still makes the
   choice of the account. The gateway never chooses a provider itself.
2. **One writer per request path.** The Go agent writes the usage events of
   the direct agent path; the Bifrost reporter writes the events of the Codex
   Router path. A request of one path never produces an event of the other,
   and the `(request_id, attempt)` identity makes a repeated delivery
   idempotent.
3. **One key per provider instance.** A provider instance is one account and
   holds exactly one key. There is no key pool to rotate and no fallback to
   another account.
4. **No retries in the gateway.** `max_retries` is 0. A failed attempt is one
   attempt; the decision is not spent twice.
5. **A successful admission is the budget unit.** The Controller charges the
   daily request budget when it admits the attempt, before the gateway arms
   its durable usage reservation. The ledger counts admitted attempts, not
   provider calls, and there is no compensating undo. If arming fails after
   admission, the gateway still refuses the dispatch, but that admitted
   attempt remains charged by policy. This is visible in the refusal and is
   covered by the embedded-plugin tests.
6. **Arming is asymmetric on filesystem errors.** A durable arm-intent marker
   is written before the armed reservation. If it cannot be written or
   flushed, the gateway does not call the provider. After the intent is
   durably removed, a separate `arm-confirmed` marker is written and flushed
   before dispatch. Recovery only promotes a reservation when that
   confirmation is valid; armed content alone is uncertain. A filesystem that
   loses data after acknowledging its own `fsync` cannot be repaired from the
   spool alone; that case is surfaced as a storage fault, not claimed as
   durable success.
7. **Usage delivery is asynchronous.** `PostLLMHook` only commits the event to
   the durable outbox and returns. One background flusher owns delivery,
   retries and dead-letter transitions, so a Controller outage never delays a
   completed inference response. An event leaves the spool only after a 2xx or
   a confirmed duplicate.
8. **Production cannot fall back to memory.** `Init` requires both
   `usage_outbox_path` and `usage_url`, and it fails when the initial status
   cannot be written. A failed runtime status write removes the stale healthy
   status and keeps `status.json.failed` until a new status is durable.
9. **The byte bound covers the whole spool directory.** Pending events, dead
   letters, reservations, quarantined files, temporary files and service
   markers are measured from the filesystem. A spool already above the bound
   refuses new records and never deletes old evidence.
10. **Shutdown is bounded.** The flusher stops accepting new work and cancels
    an active delivery after at most 20 seconds, below the Compose
    `stop_grace_period: 60s`. Unfinished durable events remain on the volume.
11. **The virtual key is the authentication boundary.** The inference
    endpoint of the gateway is closed to a caller without the virtual key,
    and a refused request never reaches a provider. The published port and
    the network of the deployment are **not** boundaries: the port is
    published on the loopback of the host, and the network named `internal`
    is a plain bridge network, so every container of the deployment can
    reach the gateway and talk to its port. The proof of the overlay
    measures both at runtime: the binding of the port, and the refusal of a
    request from a second container of the network without the key.

## The canary

The canary is a slice of the Codex Router traffic, not a slice of the
deployment. The steps are deliberately small:

1. **Bring the gateway up** with the overlay. It publishes itself on the
   loopback only (`127.0.0.1:8081`) and requires the virtual key. It depends
   on a healthy Controller, so it cannot serve a request before the Controller
   can answer a decision.
2. **Check the health** before any traffic:

   ```sh
   curl -fsS http://127.0.0.1:8081/health
   docker compose -f compose.yaml -f compose.bifrost.override.yaml exec bifrost \
     cat /app/data/usage-outbox/status.json
   ```

   The status file must show `"healthy":true`. That single field is the
   aggregated contract of the spool: it is true only when there is no
   pending event, no dead-letter event, no quarantined file, no storage
   error and no unfinished recovery. A gateway with a backlog, a dead letter,
   a lost event or a broken spool is not healthy, and the health check of
   the service says so as well: a gateway that loses its events must not be
   called healthy.

   The file must also be **fresh**. The spool writes it on every cycle and
   once more when the gateway starts, and the health check refuses a file
   that is older than two minutes: a state that stopped being written is
   not a proof that the accounting works. A write that failed leaves the
   marker `status.json.failed` on the volume, and the health check refuses
   the gateway while the marker is there: the state file on the disk is then
   the state of an earlier moment, and reading it as the state of the spool
   would call a gateway that lost its accounting healthy.
3. **Point one Codex Router provider at the gateway**, with the virtual key.
   One provider, one alias, one account.
4. **Watch three things** for the first slice:

   | Signal | Where | What a bad value means |
   |---|---|---|
   | The decisions | the Controller, the decision history | a decision that is not consumed means the gateway refused the dispatch |
   | The usage events | the Controller, the usage rows | a missing row for a dispatch means the outbox has a backlog |
   | The backlog | `/app/data/usage-outbox/status.json` | `pending > 0` means the Controller did not accept the events yet |
   | The dead letters | the same file | `dead_letter > 0` means the Controller refused an event for good; it needs an operator |
   | The quarantined files | the same file | `corrupt > 0` means the spool holds a file it could not read; the loss needs an operator |
   | The storage | the same file | `storage_errors > 0` means the spool itself is broken; the events cannot be trusted |

5. **Grow the slice** only while the four rules above hold. A failure stops
   the growth, it does not change the shape of the deployment.

## The rollback

The rollback has two levels, and both are cheap because the gateway is an
overlay:

**Level 1 - stop the gateway.** The Codex Router path goes back to LiteLLM
without a change of the deployment:

```sh
docker compose -f compose.yaml -f compose.bifrost.override.yaml stop bifrost
```

Nothing else changes: the Controller, the catalogue, the routing mode and
LiteLLM are untouched. The spool of the usage events stays on the volume, and
the events that were not delivered are still there after the restart.

**Level 2 - go back to the previous digest.** Pin the previous digest in
`deploy/bifrost-image.env` and in the overlay, then:

```sh
docker compose -f compose.yaml -f compose.bifrost.override.yaml up -d bifrost
```

The image is pulled by digest, so the previous bytes are what runs. The
digest history below names every published digest.

## The demonstration of the canary and of the rollback

The steps above are a runbook; the demonstration is a script that runs them
against the real overlay and writes down what it saw:

```sh
COMMANDCODE_API_KEY=... sh deploy/bifrost-rollout/canary-rollback.sh
```

The script needs the keys of the deployment in `deploy/.env` (the file is
ignored by git) and the key of the provider in the environment. Every run
gets a compose project of its own, so two runs on one host never fight over
the same containers and the cleanup of one run never removes the volume of
another run. It brings the
overlay up with the production files, asks the Controller for two decisions,
sends one request without the virtual key and one managed request, waits for
the spool of the usage events to drain, stops the gateway and checks that
LiteLLM and the Controller still answer. The result is written to
`docs/fixtures/bifrost/canary-rollback-report.json`; the report holds the
statuses, the counts and the digests, and no prompt, no answer of the
provider and no credential.

Before the stop the script builds and runs the small
`embedded/cmd/outbox-probe` binary. The binary imports the same
`quota_decision` package as the gateway and calls the production `reserve()`
and `arm()` path, so there is no second writer of the outbox format. The
report compares the resulting `resv-*` record's name, payload identity and
SHA-256 before and after the stop. The set of records is required to be
non-empty, so two empty sets cannot pass as a rollback proof. After the checks
against the stopped gateway, the script starts the gateway again on the same
volume and waits for recovery to turn the reservation into exactly one
`AMBIGUOUS` usage event for its recovery decision. The plain volume probe
remains a separate check for the volume itself.

## The proof of the overlay in CI

The demonstration above is the operator's proof of the real path: it needs a
credential of the provider and the keys of the deployment. The proof in CI is
the deterministic one, and it needs neither:

```sh
python3 deploy/bifrost-rollout/overlay-check.py   "$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)" --report overlay-report.json
```

The proof brings the **real** overlay of the repository up on a compose
project of its own, with a fresh volume and no leftover container of an
earlier run, and with the upstream double of the spike
(`deploy/bifrost-spike/stub.py`) as the provider. It needs no `deploy/.env`
and no credential of a provider: the keys of the run are generated and the
`.env` of the run is generated with them. It proves, and it fails the job
when a condition does not hold:

- the gateway starts next to a healthy Controller, and the spool of the
  usage events is healthy and empty;
- a request without the virtual key is refused with **zero** provider calls,
  from the host and from a second container of the deployment network;
- a managed request is dispatched exactly once, reaches the provider once and
  produces exactly one usage event with the attempt `1` in the Controller,
  and the spool drains afterwards;
- the published port of the gateway is bound to the loopback of the host
  (`docker inspect`, at runtime, not in the text of the overlay);
- the rollback is one stop: the gateway is gone, the baseline of LiteLLM
  answers, the Controller stays healthy, the records of the spool survive on
  the volume, and the gateway that starts again on the same volume recovers
  them and delivers them to the Controller exactly once.

The report is `docs/fixtures/bifrost/overlay-summary.json` next to the
summary of the run: the committed fixture is compared with the report of the
run, and a stale fixture fails the job. The proof names the image it ran
against, and it stores no prompt, no answer of the provider and no
credential.

The two proofs answer two different questions and neither replaces the other:
the CI proof proves that the overlay behaves, and the canary proves that the
real path works with the real provider.

## Operator recovery

The embedded module also builds `cmd/outbox-admin`:

```sh
go run ./cmd/outbox-admin list --dir /app/data/usage-outbox
go run ./cmd/outbox-admin export --dir /app/data/usage-outbox \
  --name dead-req-1-1-0123abcd.json --out /tmp/record.json
go run ./cmd/outbox-admin archive --dir /app/data/usage-outbox \
  --name resv-req-1-1-0123abcd.json
```

`list` reports names, kinds, sizes, request/attempt identities and dead-letter
reasons without payloads. `export` is an explicit diagnostic copy. `archive`
moves a dead letter, corrupt record or explicitly uncertain reservation to the
sibling `usage-outbox-archive` directory. Pending events and confirmed armed
reservations cannot be archived. The archive never overwrites an earlier
archive: the name of the destination is created by the kernel itself, and a
name that is taken is suffixed (`.archived`, `.archived.2`, ...) until a free
one is found. The record leaves the spool only after the archive holds it and
the archive directory is flushed, so a failed move leaves the only copy of the
record in place. Nothing is cleaned by TTL or by a successful flush.
Readiness returns only after the operator resolves retained errors and a new
process writes a healthy status without the old fault counters.

The script is a test, not only a collector. Every acceptance condition of the
canary is checked explicitly - the unauthorised request is refused with
`401`, the managed request reaches the provider, exactly one usage row lands
in the Controller for the decision of the canary with the attempt `1`, the
spool is empty and healthy, the gateway is gone after the stop and LiteLLM and
the Controller still answer - and the script ends with a non-zero exit code
when a condition fails. The report says so as well: `status` is `passed` or
`failed`, `verdict` names the outcome and `failed_conditions` lists what
broke. A failed report is written too: the diagnosis is worth more than a
silent failure.

The answers that count as a proof are closed. The managed request must be
`served` or `refused_by_the_provider`; every other answer - a refusal of
the gateway, an unknown error, an empty answer - is a NO-GO, because an
answer the deployment does not know is not evidence of a working path. The
LiteLLM baseline is asked with the metadata of a decision of the Controller,
and its answer is classified the same way: `served`,
`refused_by_the_provider` (the documented rate limit of the free tier) or
`refused_by_the_routing_contract`. The last one is the refusal of the alias
slice plugin of issue #146: the plugin lets a request through only with a
published decision whose deployment names a deployment of LiteLLM, while
the catalogue of a Bifrost deployment names the instance of the gateway, so
the baseline refuses the alias request by its own contract. LiteLLM names
that refusal itself, so it is told apart from a fault of the proxy: an
authentication error, an unknown model and a server error of the proxy stay
faults of the deployment and fail the demonstration.

The image of the demonstration is the pinned digest, or the image the caller
names with `CANARY_BIFROST_IMAGE`. The report names the image that ran, and
a demonstration of a local build carries no digest: a proof of a local build
is never presented as a proof of the published artifact.

The demonstration is also the place where the overlay is proved: it found
that a gateway with `read_only: true` and without a writable `/tmp` does not
start at all, because the migration of the config store of the gateway needs
a temporary file. The overlay mounts a bounded `tmpfs` on `/tmp` now, and the
test of the overlay asserts it, so the fault cannot come back unnoticed.

## The digest history

| Date | Digest | Source | What it proves |
|---|---|---|---|
| 2026-12-12 | `sha256:eb0768e27ac2b56d947b9f5400fe661ed4c39315fdbd12ae83511ee4621cd109` | the published image of the branch `180-181-182` (`ghcr.io/gazon1/quota-router-bifrost:sha-48e9e6b7b17e63652d7ed1548bfe278c3e382299`) | the artifact the overlay pins; it was pulled by its digest without a credential and carries its provenance and its SBOM |
| 2026-12-12 | `sha256:1d97c6bc23c15da0b1a8a1cf983b05b3cfa8082fbbabd455b13714d10817b5a9` | an earlier publication of the same branch | the publication itself; superseded by the digest above |
| 2026-12-12 | `sha256:a75a6f99a96e383a4df9d896cb15389a096b355b5f3435ccfb33e85e3ecbe9f6` | a local build | the stream-lifecycle classification; not a published artifact |

The published digest of the current source is written by the publication
workflow into `deploy/bifrost-image.env` and into the pull request it opens.
The table above is updated with it. The digest of the current deployment is
the first row: it is the one in `deploy/bifrost-image.env` and in the overlay.
The workflow publishes on a merge into `main`, so every published digest
belongs to a reviewed commit: the table grows with the merges and the pin
names one of them. The pin is what a deployment runs, and every other
published digest is a valid rollback target.

## The durable usage spool

The gateway **reserves** the attempt in the spool **before** it dispatches
it, and it replaces the reservation with the usage event **before** it
delivers the event. Three things follow from that order:

- a gateway that dies between the dispatch and the report still leaves a
  trace of the attempt on the disk: the reservation that survived the crash
  becomes an **ambiguous** event, because an attempt that was billed and an
  attempt that was not look alike from there, and the provider is never
  called again for it;
- an attempt that cannot be reserved is never dispatched: the reservation
  takes a place in the bound of the spool, so a gateway that cannot account
  for a request does not spend it;
- a Controller that is down when the attempt ends does not turn the event
  into a loss: the event stays in the spool and is delivered again.

The reservation and the admission of the attempt happen in the hook that
runs right before the dispatch, not in the hook of the request. A request
that the gateway refuses before the dispatch - a missing virtual key, a
malformed request, a decision the Controller does not confirm - therefore
leaves no reservation behind, and no attempt is ever reported for a request
that never reached a provider.

The reservation carries one more piece of evidence: it is **armed** when the
attempt is about to reach a provider, and the arming is written to the disk
before the dispatch. Only an armed reservation becomes an ambiguous event
after a crash, because only an armed one may have reached the provider. A
reservation that was never armed - the crash happened before the dispatch, or
the admission of the attempt was refused and the release of the reservation
did not finish - belongs to an attempt that never happened, and the recovery
drops it instead of billing it to the Controller.

| Property | Value | Where it is set |
|---|---|---|
| The spool | `/app/data/usage-outbox`, one file per event | `usage_outbox_path` |
| The bound | 1000 events, 8 MiB when omitted | `usage_outbox_max_events`, `usage_outbox_max_bytes` |
| The flush | every 15 s | `usage_outbox_flush_seconds` |

The bound is enforced before a reservation or an event is written: a full
spool refuses it and says so, so the loss is visible instead of silent. The
byte bound measures every regular file in the spool directory, including
pending events, reservations, dead letters, quarantined files, temporary files
and service/status markers. An omitted limit takes the documented default; an
explicit zero or negative limit is a startup error and never means unlimited.
The Controller stays the only owner of the quota truth; the spool
only carries the events to it.

An event the Controller accepts leaves the spool, and so does an event it
reports as a duplicate (`409`): the Controller already holds that
`(request_id, attempt)`, so nothing is lost and the duplicate is a success of
the accounting, not a failed delivery.

An event whose delivery failed in a way that may succeed later (a network
fault, a timeout, `429`, `5xx`) stays in the spool and is tried again in the
next cycle. The spool is never emptied by a failure of the Controller.

An event the Controller refuses for good (a wrong token, a malformed event)
does **not** disappear. It moves into a dead letter:

```text
/app/data/usage-outbox/dead-<request_id>-<attempt>.json
```

The file holds the event itself and the reason of the refusal, so the only
copy of the event survives a restart. The dead letter counts in the status
file, the health check turns unhealthy, and the reason is remembered across
the following successful cycles: a later success does not erase the trace of
a terminal failure.

The recovery is a manual one, because the payload cannot be made acceptable
by waiting:

1. read `dead_letter_reasons` and the dead letter files of the volume;
2. fix the cause (a wrong token of the Controller, a shape of the event the
   Controller does not accept);
3. move the event back into `event-<request_id>-<attempt>.json` of the same
   volume, or delete it when the attempt must not be accounted at all;
4. restart the gateway and check that `dead_letter` is `0` again.

A file the spool cannot read is **quarantined**, not deleted: it is renamed
to `corrupt-<name>` and it keeps the spool unhealthy until an operator
looks at it. The count of the quarantined files survives the restart of the
gateway, so a lost event does not become invisible the moment the gateway
comes back. The recovery of the spool is also part of the state: a temporary
file of a crash that could not be removed is an unfinished operation, and an
unfinished operation is not a healthy spool.

The status file is the operational signal of the spool:

| Field | Meaning | Alarm on |
|---|---|---|
| `pending` | events waiting for the Controller | `> 0` for longer than a few flush cycles |
| `dead_letter` | events refused for good | `> 0` |
| `corrupt` | files the spool could not read | `> 0` |
| `reservations` | attempts that were reserved and did not end yet | a value that does not fall back to `0` |
| `storage_errors` | failures of the filesystem of the spool | `> 0` |
| `recovery_errors` | operations of the recovery that did not finish | `> 0` |
| `last_error` | the last error of a delivery or of the storage | a change |
| `last_delivery_at` | the time of the last accepted delivery | a stale value |
| `updated_at` | the moment the state was written | a stale value |

The health check of the container reads the aggregated `healthy` field of that
file; an unhealthy container is a signal for the operator, but the operator
has to be told - the alerting is a property of the monitoring of the
deployment, not of the gateway.

The two questions stay apart. The liveness of the gateway is `/health` of the
gateway itself; the readiness of the usage path is the aggregated state of
the spool. The health check of the container asks both, but the operator can
tell them apart: a gateway that answers `/health` and a spool with a backlog
is a gateway whose Controller is not answering, and a gateway that does not
answer `/health` at all is a gateway that is down.

## The publication

The image is built and published by
`.github/workflows/bifrost-image.yml` from the pinned upstream commit named
in `deploy/bifrost-spike/bifrost-source.lock` and from the hook sources of
this repository. The decision to publish is one decision, made by
`deploy/bifrost-spike/publish-gate.sh`: only a merge into `main` publishes,
and the jobs that build and that publish follow that one answer. The
workflow:

1. decides whether the run may publish, and refuses a manual run that asks
   for the publication of a branch that was never merged;
2. checks out the pinned commit and refuses a source that moved under a moved
   tag;
3. builds the image **once**, runs the tests of the embedded hook during the
   build, and runs the checks of the image (`deploy/bifrost-spike/check-image.sh`
   is the single entry point of the proof: the static binary, the UI, the
   health, the authentication, the refusal of a request without a decision,
   the dispatch of a request with a decision and the arrival of the usage
   event, a stream that reaches the client event by event, a burst of
   concurrent requests that keeps its own identity, a bounded shutdown that
   keeps the undelivered events on the volume, and the cancellation of a
   caller that goes away in the middle of a stream);
4. publishes that build with provenance and an SBOM and reads its digest;
5. removes the local image from the cache and pulls the **published** image
   back **by digest**;
6. runs the same checks against the pulled image: the configuration is
   loaded, the plugin is loaded, `/health` answers, an unauthorised request is
   refused, a request without a decision is refused, a request with a valid
   decision reaches the provider and its usage event arrives in the
   Controller;
7. compares the reports of the run with the committed fixtures
   (`docs/fixtures/bifrost/e2e-image-summary.json` and
   `docs/fixtures/bifrost/cancellation-summary.json`) and publishes the
   reports as the artifacts of the run;
8. proves the overlay of the deployment against the pinned digest, and
   against the digest of the run before the pin is written;
9. writes `deploy/bifrost-image.env` and opens a pull request with the digest.

There is no second build. The artifact that is tested is the artifact that is
published: the digest of the test is the digest of the deployment. The
publication happens only on a merge into `main` (or on a manual run on `main`
that asks for it explicitly); a pull request, a push into a feature branch and
a manual run without a publication build and test the image and publish
nothing: an unreviewed commit must not become a published artifact, and it
must not reach the deployment pin either. A manual run that asks for the
publication of such a ref fails with an error that names the reason, so the
operator knows that the artifact was not published. The digest is written into the pin only after the
checks passed for the published digest itself; a failure of a check leaves the
registry without a pin and the deployment pin as it was. The job that
publishes owns the permissions it needs
(`contents: write` and `pull-requests: write` for the pull request,
`packages: write` for the registry, `id-token: write` and
`attestations: write` for the attestation); the other jobs of the workflow
hold less.
