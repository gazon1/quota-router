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

   The status file must show `"pending":0`. A gateway with a backlog is not
   healthy, and the health check of the service says so as well: a gateway
   that loses its events must not be called healthy.
3. **Point one Codex Router provider at the gateway**, with the virtual key.
   One provider, one alias, one account.
4. **Watch three things** for the first slice:

   | Signal | Where | What a bad value means |
   |---|---|---|
   | The decisions | the Controller, the decision history | a decision that is not consumed means the gateway refused the dispatch |
   | The usage events | the Controller, the usage rows | a missing row for a dispatch means the outbox has a backlog |
   | The backlog | `/app/data/usage-outbox/status.json` | `pending > 0` means the Controller did not accept the events yet |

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
Every push of the branch republishes the same sources under a new digest, so
the table grows while the pin names one of them: the pin is what a deployment
runs, and every other published digest is a valid rollback target.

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
`(request_id, attempt)`, so nothing is lost. An event the Controller refuses
as it is leaves the spool too, and the refusal is written into the status
file: it will never be accepted in that shape, and an operator has to look at
it. An event whose delivery failed in a way that may succeed later stays in
the spool and is tried again in the next cycle.

## The publication

The image is built and published by
`.github/workflows/bifrost-image.yml` from the pinned upstream commit named
in `deploy/bifrost-spike/bifrost-source.lock` and from the hook sources of
this repository. The workflow:

1. checks out the pinned commit and refuses a source that moved under a moved
   tag;
2. builds the image, runs the tests of the embedded hook during the build,
   and proves that the image carries a static binary and the real UI;
3. publishes with provenance and an SBOM;
4. pulls the image **by digest** and proves that the tag and the digest name
   the same image;
5. pulls the image **without a credential**, because the deployment carries no
   registry credential;
6. writes `deploy/bifrost-image.env` and opens a pull request with the digest.

A pull request builds the image and publishes nothing: an unreviewed commit
must not become a published artifact.
