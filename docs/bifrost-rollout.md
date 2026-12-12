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
   pending event, no dead-letter event and no storage error. A gateway with a
   backlog, a dead letter or a broken spool is not healthy, and the health
   check of the service says so as well: a gateway that loses its events must
   not be called healthy.
3. **Point one Codex Router provider at the gateway**, with the virtual key.
   One provider, one alias, one account.
4. **Watch three things** for the first slice:

   | Signal | Where | What a bad value means |
   |---|---|---|
   | The decisions | the Controller, the decision history | a decision that is not consumed means the gateway refused the dispatch |
   | The usage events | the Controller, the usage rows | a missing row for a dispatch means the outbox has a backlog |
   | The backlog | `/app/data/usage-outbox/status.json` | `pending > 0` means the Controller did not accept the events yet |
   | The dead letters | the same file | `dead_letter > 0` means the Controller refused an event for good; it needs an operator |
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
ignored by git) and the key of the provider in the environment. It brings the
overlay up with the production files, asks the Controller for two decisions,
sends one request without the virtual key and one managed request, waits for
the spool of the usage events to drain, stops the gateway and checks that
LiteLLM and the Controller still answer. The result is written to
`docs/fixtures/bifrost/canary-rollback-report.json`; the report holds the
statuses, the counts and the digests, and no prompt, no answer of the
provider and no credential.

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

The gateway writes a usage event into the spool **before** it delivers it, so
a gateway that dies between the attempt and the delivery does not lose the
event, and a Controller that is down when the attempt ends does not turn the
event into a loss.

| Property | Value | Where it is set |
|---|---|---|
| The spool | `/app/data/usage-outbox`, one file per event | `usage_outbox_path` |
| The bound | 1000 events, 8 MiB | `usage_outbox_max_events`, `usage_outbox_max_bytes` |
| The flush | every 15 s | `usage_outbox_flush_seconds` |

The bound is enforced before an event is written: a full spool refuses the
event and says so, so the loss is visible instead of silent. The Controller
stays the only owner of the quota truth; the spool only carries the events to
it.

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

The status file is the operational signal of the spool:

| Field | Meaning | Alarm on |
|---|---|---|
| `pending` | events waiting for the Controller | `> 0` for longer than a few flush cycles |
| `dead_letter` | events refused for good | `> 0` |
| `storage_errors` | failures of the filesystem of the spool | `> 0` |
| `last_error` | the last error of a delivery or of the storage | a change |
| `last_delivery_at` | the time of the last accepted delivery | a stale value |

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
this repository. The workflow:

1. checks out the pinned commit and refuses a source that moved under a moved
   tag;
2. builds the image **once**, runs the tests of the embedded hook during the
   build, and proves that the image carries a static binary and the real UI;
3. publishes that build with provenance and an SBOM and reads its digest;
4. removes the local image from the cache and pulls the **published** image
   back **by digest**;
5. runs the end-to-end test of the gateway against the pulled image: the
   configuration is loaded, the plugin is loaded, `/health` answers, an
   unauthorised request is refused, a request without a decision is refused,
   a request with a valid decision reaches the provider and its usage event
   arrives in the Controller;
6. writes `deploy/bifrost-image.env` and opens a pull request with the digest.

There is no second build. The artifact that is tested is the artifact that is
published: the digest of the test is the digest of the deployment. The
publication happens only on a merge into `main` (or on a manual run that asks
for it explicitly); a pull request and a push into a feature branch build and
test the image and publish nothing: an unreviewed commit must not become a
published artifact. The job that publishes owns the permissions it needs
(`contents: write` and `pull-requests: write` for the pull request,
`packages: write` for the registry, `id-token: write` and
`attestations: write` for the attestation); the other jobs of the workflow
hold less.
