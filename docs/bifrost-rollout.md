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

**Bifrost is not production-ready yet.** The gates that have to pass before
the traffic moves, and the decision tree of a fresh install, an upgrade and a
rollback, are in [bifrost-activation.md](./bifrost-activation.md). The
verdict of the managed path, with the gates that are still open, is in
[bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md). This
page is the how; those two pages are the whether.

## What the deployment is

The gateway is an **overlay**, not a replacement:

```text
docker compose -f compose.yaml -f compose.bifrost.override.yaml up -d
```

The base Compose file keeps LiteLLM and the Controller exactly as they are.
The overlay adds one service, `bifrost`, and mounts a generated configuration:

| Part | Where it comes from | Who owns it |
|---|---|---|
| The image | the `BIFROST_IMAGE` line of `deploy/bifrost-image.env`: a tag and a digest, e.g. `ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded@sha256:6db00cc…` | the publication workflow of #180 |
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

The overlay reads three credentials from the environment of Compose, and
Compose reads them from `deploy/.env`:

| Variable | What it is |
|---|---|
| `BIFROST_VIRTUAL_KEY` | the key the inference endpoint of the gateway is authenticated with |
| `COMMANDCODE_API_KEY_A` | the key of the Command Code instance of the catalogue |
| `MINIMAX_API_KEY_A` | the key of the MiniMax instance of the catalogue |

They are the keys of the **gateway**, not the keys of LiteLLM: LiteLLM reads
`COMMAND_CODE_API_KEY` and `MINIMAX_TOKEN_PLAN_KEY`. One instance is one
account and one key, so the names of the gateway carry the suffix `_A`. The
placeholders are in [deploy/.env.example](../deploy/.env.example); a gateway
without a virtual key refuses every request, and a refusal of an
unauthenticated request must not look like a refusal of an authenticated one.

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

   The delivery is **at-least-once**, and the Controller handles it
   **idempotently**: the identity of an attempt is `request_id` +
   `attempt`, the `attempt_id` is checked, a repeated delivery of one event
   is one stored observation, and a repeated identity with another content is
   refused as a conflict instead of overwriting what is stored. The
   guarantee is therefore the pair, and not an exactly-once HTTP delivery:
   the spool delivers an event again when it cannot prove that the Controller
   took it, and the Controller counts it once.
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
12. **Every provider of the catalogue is proved on its own.** A success of
    Command Code says nothing about MiniMax, and the other way round. The
    conformance of every instance is a separate proof with a separate double
    and a separate credential
    ([docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md)),
    and a provider-capacity-blocked benchmark is **BLOCKED**, never a PASS of
    the gateway.
13. **The decision is request-scoped and single use.** Every managed dispatch
    carries its own decision of the controller, the decision is consumed
    before the dispatch, and a request without a decision — or with a
    consumed, foreign or expired one — is refused before any provider is
    called. There is no direct provider route, no raw deployment id and no
    alternate path around the gateway.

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

The same counters are written as a Prometheus textfile collector next to the
status file, as `status.prom`: `usage_outbox_pending`,
`usage_outbox_dead_letter`, `usage_outbox_corrupt`,
`usage_outbox_storage_errors`, `usage_outbox_recovery_errors` and the rest.
Alert when `usage_outbox_dead_letter > 0`, `usage_outbox_corrupt > 0`,
`usage_outbox_storage_errors > 0` or `usage_outbox_healthy == 0`.

5. **Grow the slice** only while the four rules above hold. A failure stops
   the growth, it does not change the shape of the deployment.

## The rollback

The rollback has two levels, and both are cheap because the gateway is an
overlay:

Both levels are the **gateway rollback**. It is not the **routing rollback**:
the routing rollback moves the controller to `routing.mode: manual` and is a
separate operation with a separate owner
([docs/routing-modes.md](./routing-modes.md#rolling-back)). Stopping the
gateway does not change the routing mode, and moving the mode does not stop
the gateway. Both together are in
[docs/bifrost-activation.md](./bifrost-activation.md#6-does-something-need-to-go-back).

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

## The fixtures of the proofs

The proofs of the image and of the overlay leave a fixture behind:

| Fixture | The proof it describes |
|---|---|
| `docs/fixtures/bifrost/e2e-image-summary.json` | the checks of the image |
| `docs/fixtures/bifrost/cancellation-summary.json` | the checks of the cancellation |
| `docs/fixtures/bifrost/overlay-summary.json` | the checks of the overlay of the deployment |

A fixture is the **contract** of a proof: the set of its checks and the
verdict of each one. The CI compares the report of a run with the fixture in
both directions - a check of the fixture that the report does not have is a
failure, and a check of the report that the fixture does not know is a
failure too - and it never rewrites the fixture. A stale fixture is a
failure, not a proof.

**When a fixture may change.** Only when the behaviour of the proof changed:
a check that was added, a check that was removed, or a check whose verdict
changed. A change of the implementation that leaves the set of the checks
alone does not change the fixture - the fixture describes the contract, not
the implementation.

**The contract is checked before the run.** The preflight of the proofs
(`deploy/bifrost-spike/preflight.py`) reads every committed fixture with the
contract of `deploy/bifrost-spike/compare-report.py` and builds the report of
every proof through the code of the proof itself. A fixture that lost its
status, a report that lost a check and a summary that grew a field the
fixture does not know fail in seconds and without Docker, before the image is
built and before a provider is called.

**What has to be proven first.** The new fixture is written from the report
of a run that passed, and the difference between the committed fixture and
that report must be read before the fixture is accepted: every added,
removed and changed check is a change of the behaviour, and a check that
disappeared without a word in the commit is a proof that lost something.

**The procedure.** The report of a run is the artifact of the CI job (and of
a local run of the proof), and the two commands of
`deploy/bifrost-spike/compare-report.py` make the change deliberate:

```sh
# What changed between the committed fixture and the report of the run.
python3 deploy/bifrost-spike/compare-report.py --diff \
  e2e-report.json docs/fixtures/bifrost/e2e-image-summary.json

# The new fixture, written from the report of the run.
python3 deploy/bifrost-spike/compare-report.py --write \
  e2e-report.json docs/fixtures/bifrost/e2e-image-summary.json
```

The written fixture is the summary of the report and nothing else: the
fields of the report that the summary does not name are the evidence of one
run, and a summary with a field the fixture does not know is refused rather
than written with the field dropped.

The write is deliberate in three more ways, so a mistake of the command
cannot become a change of the repository:

* only a report that passed and whose summary holds the contract of a
  fixture can be written - the checks are a mapping of a name to a boolean
  verdict, the status says the proof passed, and the verdict is the name of
  the gate;
* every check of the summary has to be true. A fixture describes a proof
  that passed, so a check that did not pass is a failure, and a failure
  written as a contract is a promise of the next run that the proof will
  fail. The write refuses such a report and names the check that did not
  pass, and the comparison refuses it too: a fixture and a report that hold
  the same failed check are not a proof of anything;
* the fixture is replaced in one step, so a write that fails leaves the old
  fixture as it was: a fixture is never half written;
* the report is never written over itself, not by its own name and not
  through a link or a hard link: the report is the evidence of the run and
  the fixture is its contract, and one file cannot be both.

**What the commit says.** The commit of a fixture states the change of the
behaviour, not the change of the bytes: which check was added, which check
was removed, which verdict changed and why the proof of that behaviour is
true now. A commit that only says "the fixture was refreshed" is not
reviewed, and the CI of the next run will say so again.

## Operator recovery

The embedded module also builds `cmd/outbox-admin`:

```sh
docker compose -f compose.yaml -f compose.bifrost.override.yaml exec bifrost /app/outbox-admin list --dir /app/data/usage-outbox
docker compose -f compose.yaml -f compose.bifrost.override.yaml exec bifrost /app/outbox-admin export --dir /app/data/usage-outbox --name dead-req-1-1-0123abcd.json --out /tmp/record.json
docker compose -f compose.yaml -f compose.bifrost.override.yaml exec bifrost /app/outbox-admin archive --dir /app/data/usage-outbox --name resv-req-1-1-0123abcd.json
```

Host-side operation without a shell in the container runs the shipped
binary from the image against the Docker volume:

```sh
docker run --rm --entrypoint /app/outbox-admin \
  -v quota-router_bifrost-data:/data \
  "$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)" \
  list --dir /data/usage-outbox
```

The image reference is the **pinned digest** of the deployment, read from
`deploy/bifrost-image.env`, and the volume name is the one Compose created
(`<project>_<volume>`, here `quota-router_bifrost-data`). The same invocation
works for `export` and `archive` by changing the subcommand and its flags.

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
| 2026-12-15 | `sha256:6db00cc0ea3016de15a77e7866c0d0b82188045fbf34d9dd2d63f9d53f76d4af` | the published image of the merge commit `59e9842` (`ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded`) | the artifact the overlay pins; the publish job proved the image, spool, crash matrix, overlay, conformance and managed path against the digest, verified its provenance and SBOM, and pulled it anonymously |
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
| `reason` | the stable code of the state of the spool: `ok`, `max_events`, `max_bytes`, `refused`, `backlog`, `dead_letter`, `corrupt`, `uncertain`, `storage_error`, `recovery_error` or `delivery_error` | a code that is not `ok` |
| `refused` | the records the spool refused to write because a bound was reached | `> 0` |
| `refused_reason` | the bound that refused the last record: `max_events` or `max_bytes` | a code that is not empty |

The codes are codes and not messages: an alert names `reason` and it does not
parse a text that changes with the wording of the code that produced it. The
count of the refusals is never reset by a later success, so a spool that was
full once says so for good.

The code of the state is the first thing that needs an operator, in the order
of what an operator has to look at first: a refusal (`max_events`,
`max_bytes`, and `refused` when the bound is not known) comes before a dead
letter, a dead letter before a quarantined file, a quarantined file before an
uncertain reservation, and a backlog is the last of them. A refusal comes
first because a record that was never written is a usage event that was lost,
and a loss is worse than an event that waits.

The count of the refusals is durable. It is written into the state file right
after the refusal, and the gateway takes it from there when it opens the
spool: the history of the lost events survives the restart of the gateway.
The state file that cannot be read is not the state of the spool, so a
damaged or incomplete state file is an error of the recovery and the spool
does not claim to be healthy. The usage events themselves are never restored
from the state file: they are restored from the records of the spool.

The upgrade of the gateway reads the state file of the previous version. The
state file of a version that did not know the count of the refusals carries
the fields of the state of the spool and none of the new ones: it is the
state of the spool and not a damaged file, so the upgrade goes on. The count
of the refusals starts at zero there and nothing is invented: the file of the
old version carries no evidence of a lost usage event. The counters of the
errors of the previous run are the counters of that run, and the gateway
counts the errors of its own run from the start. A state file that carries
only one of the two new fields, a count that is not a number or a code that
is not known is a damaged file: the spool says so and does not claim to be
healthy.

The publication of the state is one operation and it is serialized. The state
of the spool is read, the state file is written, the marker of a failed write
is withdrawn and the metrics are written under one lock, and the state is
read after the lock is taken. Two refusals that happen at the same time
publish the state of the spool twice, and the state file carries the bigger
count of the refusals: a publication that waits for the lock never writes a
state that is older than the one that is on the disk. The lock of the spool
is not held while the files are written, so a slow disk does not stop the
spool from serving.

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

## The crash matrix of the spool

A record of the spool is written in five steps, and every one of them can be
interrupted by a crash of the process or of the host:

| The step | What the crash leaves behind | What the operator sees |
|---|---|---|
| the temporary file is created | nothing | nothing: the attempt was never recorded |
| the content is written | a temporary file with a part of the record | an unfinished operation: the spool is unhealthy and the file is removed by the recovery |
| the content is flushed (`fsync`) | a temporary file with the whole record | an unfinished operation, the same way |
| the file is closed | a temporary file with the whole record | the same |
| the file is renamed | the record under its name | a pending event: it waits for the delivery |
| the directory is flushed | the record under its name, and the name is not durable yet | the recovery sees the record or the temporary file, never half of an event |
| the record is removed | nothing: the record was delivered | nothing |

Two rules hold at every one of the points:

- **a half record is never a record.** The temporary file of an unfinished
  write is never delivered, and the recovery of the next run removes it. A
  write that breaks in the middle leaves the spool without the event of the
  attempt, and the attempt stays a reservation.
- **a record that was never named is a visible loss.** The attempt it
  belonged to is still a reservation on the disk. A reservation that was
  armed becomes an ambiguous event after the restart, so the attempt is
  reported once and the provider is never called again for it.
- **a refused record is a visible loss.** A spool that reached one of its
  bounds refuses the record instead of writing it, and the count of the
  refusals goes up. The count is written into the state file right after the
  refusal and the gateway takes it from there when it opens the spool, so the
  refusal survives the restart of the gateway. The operator sees `refused`,
  the code of the bound (`max_events` or `max_bytes`) and a spool that is not
  healthy: a usage event was lost, and a later delivery does not make it
  whole again.

The matrix is proven in two places, and neither of them is a manual run:

- the operations of the file system are proven by the tests of the package,
  which break one operation of one record at a time and read the state of
  the spool right after the failure and after the restart
  (`deploy/bifrost-spike/embedded/quota_decision/outbox_fault_test.go`);
- the seams of the state machine are proven against the image the
  deployment runs by `deploy/bifrost-spike/e2e-crash.py`, which kills the
  gateway of the image at each seam - before the dispatch, after the
  arming, inside the write of the event, after the write of the event and
  while the Controller is away - and looks at the state of the spool after
  the restart. The proof runs in the build of the image and against the
  published digest.

## The durability level of the spool

The spool writes every record the way a database would: the record is
written to a temporary file, the file is flushed (`fsync`), closed, renamed
to its name, and the directory of the spool is flushed (`fsync`). The level
that buys is named here, so that nobody has to read the code to know what the
deployment can promise.

**The supported level.** The spool survives:

- the crash of the gateway process: the records that were flushed are on the
  disk, and the recovery of the next run takes them over. This level is
  proven against the published image by
  `deploy/bifrost-spike/e2e-crash.py`, which kills the gateway at the points
  of the state machine where a crash changes what the spool holds;
- the crash of the host, **when the filesystem of the volume honours the
  flush of the file and of the directory** and the volume is a local
  filesystem or a block device whose cache is flushed. The flush of the file
  makes the content of the record durable, and the flush of the directory
  makes its name durable: a record that was not renamed is not a record, and a
  record whose directory entry was not flushed can disappear with the host.

**The level that is not promised.** The spool promises nothing when:

- the filesystem lies about the flush: a network filesystem with a write-back
  cache (NFS, CIFS, 9p, a FUSE filesystem over an object store) can
  acknowledge a write that is still in the cache of the client, and a crash
  of the host loses it;
- the device has a volatile cache that is never flushed: the flush reaches
  the cache of the device and not the platter;
- the volume itself is lost: a deleted volume, a replaced disk or a
  recreated container without its volume takes the records with it.

The spool is not a backup and it is not a replica. The Controller stays the
only owner of the quota truth, and the records of the spool are the events
that did not reach it yet.

**The check the operator runs.** On the host of the deployment:

```sh
# The filesystem of the volume of the gateway. The level needs a local
# filesystem: ext4, xfs, btrfs, zfs. A network filesystem (nfs, cifs, 9p,
# fuse) does not keep the promise.
findmnt -no SOURCE,FSTYPE --target /var/lib/docker/volumes/<volume>/_data

# The cache of the device of that filesystem. "write back" is fine when the
# device honours the flush (FLUSH/FUA); a device that acknowledges a write
# it has not flushed does not keep the promise.
cat /sys/block/<device>/queue/write_cache
```

On Kubernetes the same question is asked of the storage class of the
persistent volume: a `hostPath`, a local SSD or a block device with a
flushed cache keeps the promise; a network storage class (NFS, CIFS, an
object store through a FUSE driver) does not.

**The decision when the check fails.** The operator chooses one of the two,
and the choice is written down in the deployment:

1. the spool moves to a volume that keeps the promise (a named volume or a
   local disk of the host, a local storage class), and the gateway is
   restarted against it; or
2. the deployment does not claim the level: the events that were on the
   volume when the host died are lost, the Controller keeps the truth, and
   the operator reconciles the budget of the account with the Controller
   after every crash of the host.

**The rule.** The spool lives on the volume of the gateway and nowhere else:
not in the filesystem of the container, not in a `tmpfs`, not in a directory
of the image. A gateway that starts with a spool that is not on the volume
keeps nothing.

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

### The permission of the deployment pin

The deployment pin is a pull request, and the pull request is opened by the
token of the run. The token of a run may not open one: the repository
setting **"Allow GitHub Actions to create and approve pull requests"**
(Settings -> Actions -> General -> Workflow permissions) can be off. The
publication asks the repository before it pushes anything:
`deploy/bifrost-spike/pin-permission.sh` probes the permission with the
token of the run and with no secret of its own.

A refusal names the setting, the place to enable it and the fact that
nothing was published: no image, no digest, no change of the pin. The probe
leaves nothing behind either, and the next publication opens the pin of its
own digest.

The probe owns nothing of the repository. The head branch of the probe is a
random ref that the run invented, and the probe checks that the ref does not
exist before it asks the API about it: a ref that exists stops the probe
without a word to the API, and nothing of somebody else is touched. The
probe never deletes a branch - it never created one. The API may open a pull
request anyway, and then the probe closes **that** pull request, proves that
it is closed and stops: a pull request that could not be closed is reported
as an unclean repository with its number, and the probe never claims that the
repository is clean when it is not.

The probe reads the status and the body of the answer of the API, and it
tells the refusals apart, because they are not the same fault:

* `422` with an error of the resource `PullRequest`, of the field `head` and
  of the code `invalid`, and with nothing else - the API was reached and the
  only thing it refused is the branch of the probe, which does not exist: the
  token may open the pin. A `422` with another error, or with an error of
  another kind beside it, is a refusal of another kind and proves nothing;
* `403` *"GitHub Actions is not permitted to create or approve pull
  requests"* - the setting of the repository is off, and only that answer
  names the setting;
* `403` *"Resource not accessible by integration"* - the token of the
  job does not hold the right `pull-requests: write`; the answer says
  nothing about the setting of the repository, so the setting is not
  named;
* anything else - a `422` of another field, a `5xx`, a network error, an
  answer that is not understood: the permission is *unknown*, and an
  unknown permission is no permission: the publication stops before it
  pushes anything.

The operator who sees a refusal enables the setting or the right and runs
the publication again. Nothing else is needed: the workflow needs no secret
beyond the token of the run. A refusal of an unknown kind is a question
for the operator, not a guess about the settings of the repository.

### When a publication is expected

Two questions decide what a run publishes, and both are answered by scripts
of the repository before anything is built:

1. may this run publish? (`deploy/bifrost-spike/publish-gate.sh`) Only a
   merge into `main` publishes. A pull request, a push into a feature branch
   and a manual run that asks for nothing publish nothing.
2. can the artifact of this run differ from the published one?
   (`deploy/bifrost-spike/publish-decision.sh`) The inputs of the image are
   the files that `deploy/bifrost-spike/image-inputs.txt` names. The list
   is a file of the repository, so it can be read and proven instead of being
   described, and the files fall into three groups:

   - the bytes of the image: the pinned upstream commit
     (`deploy/bifrost-spike/bifrost-source.lock`), the checkout of that
     source (`deploy/bifrost-spike/checkout-upstream.sh`), the build of the
     gateway (`deploy/bifrost-spike/Dockerfile.embedded`) and the hook
     sources the build copies (`deploy/bifrost-spike/embedded`);
   - the proof of the image: the generated configuration of the gateway
     (`deploy/bifrost-config.json`). It does not change the bytes of the
     image, and a change of it republishes because the proof of the published
     digest was made with the other one;
   - the parameters of the build: the workflow of the build
     (`.github/workflows/bifrost-image.yml`): the context, the arguments, the
     platforms, the settings of BuildKit, the provenance and the SBOM of the
     build are all read from it, so a change of the workflow can change the
     bytes of the artifact even when no file of the build changes.

   The scripts of the publication are none of the three: a change of them
   changes how the publication decides and proves, and not what the image is.
   The tests of the hook are a part of `deploy/bifrost-spike/embedded`: the
   build runs them, so a change of them is a change of an input of the
   build and not a decoration of it.
   The published artifact names the commit it was built from in
   `deploy/bifrost-image.env`, and the run compares the inputs of that
   commit with the inputs of its own commit.

   The comparison is a comparison of the trees of the two commits, so a
   change that cancels another change is seen for what it is: no change of
   the artifact. A pin that names no commit, a commit that cannot be read
   here, a checkout without a commit of its own, a failed comparison and a
   missing list are all unknown states, and an unknown state publishes. Only
   a proven identity of every input publishes nothing.

So a publication is expected when the merge changes one of those sources,
and **no publication is expected** when the merge changes none of them: a
merge of the pin itself, a merge of a document, a merge of a test that the
build never runs. Such a
merge publishes nothing and opens no pull request, and the published digest
and its proof stay as they are. A missing publication after such a merge is
not a mystery: it is the decision, and the run of the gate job says so in
its log ("the sources of the image are the ones of the published artifact").

The pin of the deployment therefore converges: after the pull request of the
pin is merged, no further pull request of the pin appears until the artifact
can really change. A manual run on `main` that asks for a publication of a
commit that changes nothing of the image publishes nothing as well: the
decision is the same one, and the operator reads it in the log of the run.

### Rebuilding a published digest

The image is a function of its source, so a published digest can be rebuilt
from the commit that published it:

```sh
git clone https://github.com/gazon1/quota-router.git
cd quota-router
git checkout <the commit of the published image>

# The pinned upstream source of the image.
bash deploy/bifrost-spike/checkout-upstream.sh /tmp/bifrost

# The build of the image, with the epoch of the build.
docker buildx build \
  --output type=oci,dest=/tmp/rebuilt.tar,rewrite-timestamp=true \
  --build-context quota="$PWD/deploy/bifrost-spike" \
  -f deploy/bifrost-spike/Dockerfile.embedded \
  /tmp/bifrost

# The digest of the manifest of the image: the identity of the artifact.
tar -xOf /tmp/rebuilt.tar index.json \
  | python3 deploy/bifrost-spike/manifest-digest.py
```

The parser of the repository is the only parser of the index of an OCI
archive: it reads the index, refuses an index that does not hold exactly
one manifest of the image, ignores the attestations and refuses an index
it does not understand. `deploy/bifrost-spike/check-reproducible.sh` uses
the same parser, so the digest of the check and the digest of the rebuild
are read the same way.

The rebuild above writes an archive without attestations, and the index of
such an archive names the manifest of the image directly. An archive *with*
attestations (a build with `--provenance`) nests the index of the image in
the index of the archive, and the parser refuses that shape on purpose: an
index it does not understand must not yield a digest that was never proven.
The registry, not the archive, is where the attestations live: the index of
the published image names the manifest of the image and the attestations
side by side, and the parser reads the manifest of the image out of it.

The digest of the manifest of the image is the identity of the artifact: it
is what `deploy/bifrost-image.env` pins and what the proof of the published
digest runs against. The index that the registry holds also carries the
attestations of the build (the provenance and the SBOM), and the
attestations carry the moment of the build, so the digest of the *index*
moves for a source that did not change - two publications of one commit
would be two different indexes. The manifest of the image does not move.

The build is reproducible because of three things in the Dockerfile: the
epoch of the build (`SOURCE_DATE_EPOCH`) with the rewriting of the
timestamps of the layers (`rewrite-timestamp`), the build of Go without a
stamp of the checkout (`-buildvcs=false`), and the removal of the log of
the package installation, which carries the moment of the installation.
`SOURCE_DATE_EPOCH` stands before the first `FROM`, so it is a build
argument and not an environment variable of the stages: the exporter of the
layers reads it, and no stage of the build reads it. The check of the
property is in the continuous integration:
`deploy/bifrost-spike/check-reproducible.sh` builds the image twice, without
a cache, and compares the two digests. The check runs outside the path of
the publication, so the publication still builds the image once per run. The
check reads the digest of the manifest of the image out of the index of the
archive **and** hashes the bytes of that manifest in the archive: the digest
of the index is the digest of the image, and not the digest of something
else that the index names beside it.

One input of the build is not pinned and cannot be: the index of the
package manager of the build (Alpine) is read from the network, so a
rebuild years after the publication may install a newer build of a
dependency of a pinned package. The two builds that the check compares are
consecutive, and they see the same index.
