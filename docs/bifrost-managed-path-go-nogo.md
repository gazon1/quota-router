# The managed path of a request: the GO/NO-GO of the Bifrost release

Issue: [gazon1/quota-router#166](https://github.com/gazon1/quota-router/issues/166)
Proof: [deploy/bifrost-e2e/managed-path.py](../deploy/bifrost-e2e/managed-path.py),
[deploy/bifrost-conformance/conformance.py](../deploy/bifrost-conformance/conformance.py)
Date: **2026-12-15**

## The verdict

**NO-GO for production activation.** The managed path and the published image
are proved, but one release gate of the issue is not met and cannot be met
from this repository at all:

| | Verdict | Why |
|---|---|---|
| The managed path (hook → Go decision → gateway → provider) | **PASS** | 47 deterministic checks, in CI, against the image of the run and the published digest. The publish job proved the pinned digest and the deployment pin records it. |
| The per-provider conformance of the catalogue | **PASS** | 83 deterministic checks, in CI: one set per provider/model combination, one set per provider instance, and the checks of the run itself. |
| The released upstream Codex Router hook (#186) | **BLOCKED** | No release carries the hook: it is not on the `main` branch of the router and not in any of its tags. The hook of this repository is the reference implementation, not a release. |
| The exact published Bifrost image | **PASS** | The pinned digest `sha256:6db00cc0ea3016de15a77e7866c0d0b82188045fbf34d9dd2d63f9d53f76d4af` carries the current plugin (`provider_instances`) and the publish job proved the conformance and managed path against that digest. |
| A live provider run | **NOT RUN** | It needs a credential of the account and spends the quota of the account. A run blocked by the capacity of a free tier is **BLOCKED**, never a PASS. |

The path and the published image are ready. The release is not ready to be
declared: the released hook is not available yet.

**The issue stays open.** The release gates of the issue are part of the
issue, and they are not all met: the proof of this repository is the evidence
of the path, not the evidence of the released hook. The issue is closed when
the released hook carries the decision of the Controller; the published
digest of the deployment is already proved against that digest.

## What is proved, and how

The proof of the managed path is
[deploy/bifrost-e2e/managed-path.py](../deploy/bifrost-e2e/managed-path.py). It
runs four real things and no doubles of them:

- the **reference hook** of the upstream extension point
  ([deploy/bifrost-spike/codex-router-hook.mjs](../deploy/bifrost-spike/codex-router-hook.mjs)),
  driven by [deploy/bifrost-e2e/hook-client.mjs](../deploy/bifrost-e2e/hook-client.mjs);
- the **real Controller**, built from the sources of this commit
  ([deploy/bifrost-spike/e2e/controller](../deploy/bifrost-spike/e2e/controller/main.go));
- the **gateway image** of the run, with the generated configuration of the
  deployment (`deploy/bifrost-config.json`);
- a **double of the provider**, with its own path and its own credential.

Six dispatches run at the same time: the requests of four sessions, and two
more turns of one of them. Every turn asks for its own decision of its own
session and dispatches with the identity of that decision.
A second pair runs after them: the caller of one dispatch walks away in the
middle of the answer, while the dispatch of another session is served.
A cycle runs after the pair: the answer of the provider carries a tool call,
and the next turn of the cycle sends the history of the conversation - the
tool call and the result of the tool - back to the provider.
One dispatch runs over the **Responses** surface of the gateway, the surface
the Codex Router speaks natively.

| The check | What it proves |
|---|---|
| Every dispatch was served (4 of 4) | The chain of the four hops answers. |
| Every dispatch carries its own decision | The identity is request-scoped: no global, latest or session-only correlation. |
| The provider was called once per dispatch | One dispatch is one upstream call. |
| Every call reached the deployment of the decision | The gateway dispatches to the deployment the Go decision named, with the model of the catalogue. |
| Every call carried the key of the account | The credential of the instance is the credential of the call. |
| No call carried a fallback | The resolution, the retries and the fallbacks of the gateway did not change the Go-selected deployment. |
| Every dispatch has its own attempt identity | `(request_id, attempt)` is distinct per attempt. |
| The turns of one session have their own decisions | Two turns of one session that run at the same time do not share a decision: the decision is the identity of the turn, not of the session. |
| The turns of one session are accounted apart | The usage events of the turns of one session carry distinct `(request_id, attempt)` identities. |
| The decision of another session is refused, and calls no provider | There is no decision exchange: the decision of one session does not serve the turn of another one. |
| One usage event and one admission per attempt | The accounting of #173 and #191: one attempt is one admission and one usage event. |
| Every usage event names the decision of its dispatch | The trace of the attempt leads back to the decision of the hook. |
| A consumed decision is refused, and calls no provider | The decision is single use: a replay fails closed. |
| A request without a decision is refused, and calls no provider | There is no bypass: the gateway serves nothing without a decision of the Controller. |
| A Responses request without a decision is refused, and calls no provider | The Responses surface is the same managed path: it is not a way around the decision. |
| The cancelled dispatch left in the middle of the answer | The caller of a managed request is allowed to walk away. |
| The upstream of the cancelled dispatch was closed | The gateway closes the upstream request it owns when the caller leaves. |
| The dispatch of the other session was served and completed at the provider | The cancellation of one dispatch touches no other one. |
| The cancelled dispatch and the other one are accounted apart | The cancellation does not take the attempt or the usage of another dispatch. |
| The answer of the stream arrives event by event, and the terminal event reaches the client | The stream of a managed dispatch is not buffered into one answer. |
| The first turn of the cycle was served and its answer carries the tool call | The provider answers a request that asks for a tool with the tool call. |
| The history of the cycle carries the tool call and its result | The identity of the tool call and the result of the tool survive the round trip to the provider. |
| The second turn of the cycle was served, and the two turns are accounted apart | The continuation is a dispatch of its own: it has its own decision and its own attempt. |
| The dispatch of the Responses surface was served, and it reached the Responses path of the deployment | The Responses surface is the managed path as well: the decision of the dispatch reaches the provider on its own path. |
| The dispatch of the Responses surface is accounted once | The surface carries its own admission and its own usage event. |
| The report holds no credential | The evidence of the run carries no secret. |

The conformance proof of the catalogue is the second half of the evidence of
the managed path: it proves that the gateway dispatches to the deployment the
decision names, with the model and the credential of the catalogue, and that
the decisions it refuses never reach a provider. The run of this repository
is 83 checks: one set per provider/model combination (the dispatch, the
upstream path, the upstream model, the credential, the absence of a fallback,
the stream and its terminal event, the tool call, the request the provider
does not serve, and the per-attempt call, admission, usage and identity
checks), one set per provider instance (the single key, the refused request
that produces no usage event, the missing, the foreign, the consumed, the
expired and the malformed decision, the caller without the virtual key, and
the credential of another instance), and the checks of the run itself (the
configuration of the run, the identity of the upstream of every instance, the
unknown instance, the health check of the gateway, the cleanup of the run and
the redaction of the report).

The report of the run is compared with the committed fixture
[docs/fixtures/bifrost/managed-path-summary.json](./fixtures/bifrost/managed-path-summary.json).
The fixture is never written by a run: a run that lost a check fails, and a
check the fixture does not know is a failure too.

## The acceptance criteria of the issue, one by one

| The criterion | Verdict | The evidence |
|---|---|---|
| Exact component revisions/digests, models, fixtures and reproduction commands are checked in | **PASS** | `deploy/bifrost-spike/bifrost-source.lock` pins the upstream commit; `deploy/bifrost-image.env` pins the digest; the fixture is the report of the run; the command is a step of the CI job. |
| Upstream Codex Router hook is released and CI uses it (#186) | **BLOCKED** | No release carries the hook: it is on a branch of the router and in no tag, and the revision that CI pins does not have it. The proof runs the reference hook of this repository. See the section below. |
| Exact published Bifrost image is used; no local-only image or moving tag | **PASS** | `deploy/bifrost-image.env` and `deploy/compose.bifrost.override.yaml` pin `ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded@sha256:6db00cc0ea3016de15a77e7866c0d0b82188045fbf34d9dd2d63f9d53f76d4af`, published from the merge commit `59e9842`. The publish job proved the image, spool, crash matrix, overlay, conformance and managed path against that digest, verified provenance and SBOM, and pulled it anonymously. |
| Every managed dispatch has one request-scoped Go decision and reaches the selected deployment | **PASS** | The managed-path proof, 10 dispatches: 6 concurrent over 4 sessions, a cancellation pair and a continuation cycle, and one dispatch over the Responses surface. |
| Missing, expired, malformed, replayed, consumed, foreign or mismatched decisions fail closed with zero provider calls | **PASS** (partial) | Missing, replayed and consumed are proved by the managed-path proof; foreign, expired and malformed are proved by the conformance proof per provider instance: every one of them is refused before any provider is called. **Mismatched** (a decision whose identity does not match the request) is covered by the unit suite of the plugin (`deploy/bifrost-spike/embedded/quota_decision`), not by the end-to-end proof. |
| No direct provider, raw deployment ID, Responses-native or alternate route bypass exists | **PASS** | A request without a decision is refused and calls no provider; the deployment identity is not routable without a decision. The **Responses-native** surface is not a bypass: a Responses request without a decision is refused and calls no provider, and a Responses request with a decision is served, reaches the Responses path of the deployment and is accounted once - it goes through the same plugin and the same decision. |
| Concurrent requests and same-session concurrent turns cannot exchange decisions, attempts, cancellation or usage | **PASS** | Concurrent requests are proved (4 sessions, distinct decisions, distinct attempts, distinct usage rows), and so are the **same-session concurrent turns**: the turns of one session run at the same time as the other sessions and keep their own decisions, their own attempts and their own usage rows, and the decision of one session is refused in another one. The **cancellation** is proved on the managed path too: the caller of one dispatch walks away in the middle of the answer, the gateway closes the upstream request it owns, the dispatch of another session is served and completes at the provider, and the two are accounted apart. |
| Retries/fallbacks/key rotation/hidden routing cannot affect managed traffic; no retry after ambiguous dispatch | **PASS** (partial) | No call carried a fallback, and the retries of the catalogue are zero. **Key rotation** and the **no-retry-after-ambiguous-dispatch** rule are covered by the plugin suite and the spool proof, not by the managed-path proof. |
| Every actual provider attempt has exactly one Go budget admission and one idempotent usage identity `(request_id, attempt)` | **PASS** | The managed-path proof reads the ledger of the Controller: one admission row and one usage row per attempt, with the attempt identity, and every usage row is linked to its admission. |
| Usage survives the documented restart/crash guarantee; terminal loss/backlog is visible (#192) | **PASS** | The crash matrix of the spool: [deploy/bifrost-spike/e2e-crash.py](../deploy/bifrost-spike/e2e-crash.py), run in CI against the image of the run and against the published digest. Its report is an artifact of the run, and a crash that loses a terminal event fails the matrix. |
| Tool IDs/names/namespaces/arguments/results and history survive full continuation cycles | **PASS** (partial) | The conformance proof proves that the id, the name and the arguments of a tool call survive one request, and the managed-path proof proves the **continuation cycle** of the managed path: the answer of the provider carries the tool call, the next turn of the cycle sends the history of the conversation - the tool call and the result of the tool - back to the provider, the identity of the tool call arrives unchanged and the two turns of the cycle are accounted apart. The **execution of the tool by Codex** itself is **NOT RUN**: the proof runs the tool cycle of the router, not the agent. |
| Streaming remains incremental and cancellation closes the owned upstream request where supported | **PASS** (gateway) / **NOT RUN** (live provider) | The conformance proof proves that the answer of the stream arrives event by event and that the terminal event reaches the client, and the managed-path proof proves it on the managed path as well. The **cancellation** of a managed dispatch closes the upstream request the gateway owns, and the cancellation of a request of a provider that is busy is proved apart (`docs/fixtures/bifrost/cancellation-summary.json`). The cancellation against a live provider is **NOT RUN**. |
| Unsupported provider/model/adapter features are rejected or explicitly reported unsupported | **PASS** | The catalogue names the capabilities; the conformance proof proves that a request the provider does not serve never reaches it in that form, and that the structured output of both models is unsupported. |
| Logs/evidence contain no prompts, transcripts, reasoning, tool payloads, credentials, response bodies or plaintext secrets | **PASS** | The report of the managed path holds no credential; the proofs write only identities and verdicts. |
| Deterministic CI covers concurrency, correlation, no-bypass, admission, retries, streaming and cancellation | **PASS** | The workflow `.github/workflows/bifrost-image.yml` runs the managed-path proof, the conformance proof, the spool proof, the crash matrix and the overlay proof, one job per proof domain and once more in the publish job against the published digest. |
| Final report gives GO/NO-GO with exact per-model and operational limitations | **PASS** | This page. The per-model surface is in [docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md). |

## The release gates

### The released upstream hook (#186)

The hook of this repository is the reference implementation of the extension
point. It is not the release. The hook of the router lives on its
`feat/quota-router-hook` branch (commit `06c8490`, 2026-12-11) and in no tag:
the `main` branch of the router is at `eb47686`, the revision that CI pins
([.github/workflows/ci.yml](../.github/workflows/ci.yml)), and that revision
does not carry the hook at all. CI therefore uses a fork revision of the
router, not an upstream release.

**The fork revision does not speak the header names of the plugin.** The
pinned revision `c2b3713` of `gazon1/codex-router` carries the decision
identity under `x-quota-decision-id` and the session under
`x-quota-conversation-id`. The plugin of the gateway is configured with
`x-qr-did` and `x-qr-sid`
([internal/bifrostconfig/projection.go](../internal/bifrostconfig/projection.go)),
and the reference hook of this repository emits the same pair. The two do not
meet, so the fork revision and the gateway of this repository do not form a
managed path until the names agree. This is a fact about the two sides, and
not a defect of either one. It is the reason the release gate is a release
gate and not a merge.

### The published digest

The deployment pins
`ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded@sha256:6db00cc0ea3016de15a77e7866c0d0b82188045fbf34d9dd2d63f9d53f76d4af`,
the image published from the merge commit `59e9842`. The image carries the
current plugin (`provider_instances`), its provenance and its SBOM.

The publish job of the workflow proved **the digest of this run**: the image
and cancellation proofs, the spool, the crash matrix, the deployment overlay,
the conformance proof and the managed path. It then pulled the digest without
a credential and wrote the pin from that digest. The pin PR is merged, so the
pin and the overlay name the proved artifact.

## The limitations

- The proof runs a **double** of the provider. It proves the gateway, the
  Controller and the contract of the hook. It proves nothing about the
  behaviour of Command Code or MiniMax themselves.
- The proof drives the **reference hook** of this repository. It is not the
  released hook, and the release is blocked.
- The proof covers the **chat-completion** surface and the **Responses**
  surface of the managed path, and not a third surface of the gateway.
- The proof covers **concurrent requests** and the **concurrent turns of one
  session**, and the **tool cycle of a continuation** - the history and the
  identity of the tool call. The execution of the tool by the agent is not
  part of it.
- The **cancellation** of a managed dispatch is proved against the double of
  the provider, and not against a live provider. The cancellation of a
  request of a provider that is busy is proved apart
  ([docs/fixtures/bifrost/cancellation-summary.json](./fixtures/bifrost/cancellation-summary.json)).
- The report holds the **verdict of every check** and no other secret. The
  raw traces of a run are not committed.

## How to reproduce

```sh
uv sync --frozen --project deploy/bifrost_proofs
bash deploy/run-bifrost-ci.sh managed-path
```

The script is the shared entry point of the proofs of the image: it runs the
proof of the managed path, writes the report of the run and compares it with
the committed fixture `docs/fixtures/bifrost/managed-path-summary.json`, and
it is the same command the CI job of the domain runs.

The proof builds the Controller from the sources of the commit, so it measures
this commit and not a binary of the machine it runs on. It needs Docker and
Node; both are the tools of the CI job of the same name.

## See also

- [docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md) —
  the per-provider matrix of the catalogue
- [docs/bifrost-rollout.md](./bifrost-rollout.md) — the rollout, the canary and
  the rollback
- [docs/bifrost-evaluation-adr.md](./bifrost-evaluation-adr.md) — the
  evaluation of the gateway and the evidence table
