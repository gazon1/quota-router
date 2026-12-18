# Activating the Bifrost gateway: the checklist and the decision tree

Issues: [gazon1/quota-router#193](https://github.com/gazon1/quota-router/issues/193),
[#189](https://github.com/gazon1/quota-router/issues/189)
Code: [deploy/compose.yaml](../deploy/compose.yaml),
[deploy/bifrost-config.source.yaml](../deploy/bifrost-config.source.yaml),
[docs/bifrost-rollout.md](./bifrost-rollout.md)
Date: **2026-12-15**, rewritten on **2026-12-17**

This page is the short answer to two operator questions: *may I turn this on
yet?* and *what do I do now?* It is a checklist and a decision tree, not a
second runbook: the steps themselves live in
[docs/bifrost-rollout.md](./bifrost-rollout.md), the mode contract lives in
[docs/routing-modes.md](./routing-modes.md) and the verdict of the managed
path lives in [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md).

## The operator decision of 2026-12-17

The deployment of this repository is the **controller and the Bifrost gateway,
and nothing else**. The proxy that used to stand between them was removed with
its runtime, its contract and its documentation. Three consequences are named
here, because they are the risks the change carries:

| | What it means |
|---|---|
| **No in-repo rollback to the old proxy** | There is no second inference path in this repository any more. The rollback of an operator is a **tag of the repository** and a **restore of the backup** of the database and the spool, not a switch of a compose file. |
| **The Codex Router hook is not released** | The hook of the upstream release ([#186](https://github.com/gazon1/quota-router/issues/186)) is the producer of a request-scoped decision for the Codex Router. Until it is released, the **decision injector** ([#275](https://github.com/gazon1/quota-router/issues/275), [docs/agent-integration.md](./agent-integration.md)) is the supported path for every other client. |
| **The managed path is NO-GO for production** | The verdict of the managed path is unchanged: the gates below are evidence, not an authorization. An operator who has every line of the checklist still decides whether to activate. |
| **The non-Codex injector is new** | The injector is a thin transport adapter ([internal/agent](../internal/agent/agent.go)). It selects no route and has no fallback, and it is proved against the real controller. It is not a release of the upstream hook, and it does not change the verdict of the managed path. |

Nothing in this repository claims a production readiness that these gates do
not prove.

## What the deployment is, in one paragraph

The **Go controller owns the decisions**: the route, the quota, the freshness
of the quota, the budgets, the leases and the audit. The **Bifrost gateway
executes the decision** the controller made — it is not a second routing or
quota owner, and it never chooses a provider on its own. The **routing mode is
`manual`** in a fresh install and in an upgrade, and the operator moves it one
step at a time.

## The checklist of the activation

Every line is a gate. A gate that is not met is not a warning — it is the
reason the activation waits. The links name the issue that owns the gate and
the evidence that satisfies it.

| # | The gate | The evidence | The issue |
|---|---|---|---|
| 1 | The **routing semantics** are understood: `manual` is the default, `shadow` is policy-selected live traffic and not a dry run, an override is not a mode, and a fallback is not a controller decision. | [docs/routing-modes.md](./routing-modes.md) | [#29](https://github.com/gazon1/quota-router/issues/29) |
| 2 | The **released** Codex Router hook carries the decision identity, and CI uses that release. | The hook of the upstream release, not a fork revision and not the reference hook of this repository. | [#186](https://github.com/gazon1/quota-router/issues/186) |
| 3 | The **Bifrost image** is the pinned digest, and the proof of the managed path ran against that digest. | [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md) | [#180](https://github.com/gazon1/quota-router/issues/180) |
| 4 | The **request correlation and the no-bypass** are proved: one request-scoped decision per dispatch, a missing or consumed decision is refused before any provider call. | The managed-path proof and the conformance proof, in CI. | [#166](https://github.com/gazon1/quota-router/issues/166) |
| 5 | The **budget admission** is proved: one admission and one usage event per actual attempt, with the identity `(request_id, attempt)`. | The ledger of the controller, read by the managed-path proof. | [#173](https://github.com/gazon1/quota-router/issues/173), [#191](https://github.com/gazon1/quota-router/issues/191) |
| 6 | The **outbox is correct**: the durable spool survives a crash and a restart, the backlog is visible, and a terminal loss is not silent. | The crash matrix of the spool, in CI. | [#192](https://github.com/gazon1/quota-router/issues/192) |
| 7 | The **real-provider benchmark** ran against the paid model of the account and is not blocked by the capacity of a free tier. | The report of the benchmark with its date, its image and its digest. A provider-capacity-blocked run is **BLOCKED**, never a PASS. | [#181](https://github.com/gazon1/quota-router/issues/181) |
| 8 | **Every provider of the catalogue** has its own conformance: a success of Command Code does not establish MiniMax, and a success of MiniMax does not establish Command Code. | [docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md) | [#195](https://github.com/gazon1/quota-router/issues/195) |
| 9 | The **full end-to-end** of the managed path passes: decision → Go decision → gateway → provider, with the accounting and the redaction. | [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md) | [#166](https://github.com/gazon1/quota-router/issues/166) |
| 10 | The **restore** is rehearsed: the backup of the database and of the spool is taken and restored, and the routing returns to `manual` with one edit and one restart. | The rehearsal of [docs/bifrost-rollout.md](./bifrost-rollout.md). | [#182](https://github.com/gazon1/quota-router/issues/182) |

Two lines of this list are not gates of the code and are gates of the
decision: a **shadow `PASS`** is evidence for a review and not an
authorization, and the **publication** of the image is not a use of it. An
operator who has every line above still decides whether to activate; the
checklist says what has to be true first, not that the decision is made.

## The decision tree

Start at the top and follow the first line that fits. The tree names the
state of the installation, not the wish of the operator.

### 1. Is this a fresh install or an upgrade of a running deployment?

**Fresh install** → the deployment runs the shipped Compose file, which brings
up the controller and the gateway, and the routing mode is `manual`. The
bootstrap of a fresh install is the command of
[#224](https://github.com/gazon1/quota-router/issues/224) — it prepares the
deployment in one repeatable command — and the built-in provider definitions
it writes are the ones of
[#225](https://github.com/gazon1/quota-router/issues/225). A fresh install
that never ran the bootstrap has no provider definition and no credential, so
the first step of it is the bootstrap
([#227](https://github.com/gazon1/quota-router/issues/227)).

**Upgrade** → the same, plus a backup of the controller database before the
upgrade ([docs/storage.md](./storage.md)) and a check of the routing mode:
an installation that ran `shadow` keeps running `shadow` until the operator
moves it, and moving it to `manual` is the safe rollback.

### 2. Is the gateway serving?

Yes → the gateway is up, on the loopback, with the virtual key, and the
client is pointed at it explicitly:

```sh
cd deploy
docker compose up -d
curl -fsS http://127.0.0.1:8081/health
```

A request that arrives at the gateway without a decision of the controller is
refused, so a deployment whose gateway answers a request without a decision
has no enforcement at all.

### 3. Is the gateway in `manual` mode, and has it served one request?

The mode of the **controller** is `manual` in a fresh install, and it stays
`manual` until the operator moves it. In `manual` mode the controller selects
nothing: a request is served with the route it named, and a request that names
none is refused with `manual_mode_no_route`. The Bifrost gateway makes no
decision of its own in any mode — it executes the decision the controller made.

The smoke test of the gateway is one request with a decision of the controller
and one without:

- with a decision → the provider is called once, the usage event lands in the
  controller, and the spool stays empty and healthy;
- without a decision → the request is refused and **no provider is called**.

The second half is the important half: a gateway that serves a request
without a decision is a gateway with no enforcement, and it is not a smoke
test that passed.

### 4. Is the model discovery of a provider known?

Model ids are configuration. A provider with a documented model-list API may
have its catalogue verified against it ([#226](https://github.com/gazon1/quota-router/issues/226));
a provider without one keeps the ids the catalogue names, and the catalogue
is then the source of truth ([#228](https://github.com/gazon1/quota-router/issues/228)).
An alias whose discovery state is unknown is not a reason to remove it, and it
is not a reason to serve an id that was never verified: it is a reason to keep
the capability status of the catalogue conservative.

### 5. Do the readiness gates pass, and does the pinned image match the proof?

Two different questions, and the second one is the P1 one:

- The **shadow report** reads `PASS` over a window of real traffic. That is
  evidence for a review. It is not an authorization, and it does not switch the
  mode.
- The **pinned digest** is the digest the proof ran against. A digest whose
  identity does not match the artifact the proof measured blocks the use of
  the deployment: a local build is never release evidence
  ([#222](https://github.com/gazon1/quota-router/issues/222)). When the digest
  in `deploy/bifrost-image.env` and the digest of the proof differ, the answer
  is to republish and to re-prove, not to trust the closer of the two.

### 6. Does something need to go back?

There are two rollbacks and they are **separate operations with separate
owners**:

| | The gateway rollback | The routing rollback |
|---|---|---|
| What it does | Stops the gateway, so no request reaches a provider: the path fails closed. | Moves the controller to `routing.mode: manual`, so the controller selects nothing. |
| The command | `docker compose stop bifrost` | edit `QUOTA_ROUTER_ROUTING__MODE: manual` in `deploy/compose.yaml` and `docker compose up -d --wait quota-controller` |
| The owner | the operator of the gateway | the operator of the controller |
| What it leaves | the spool of the usage events on the volume, undelivered events pending | the decisions, the evaluations, the leases and the usage rows — a mode change deletes nothing |
| What it does not do | it does not change the routing mode, so the controller keeps selecting by policy in `shadow` or `active` | it does not stop the gateway, so a request that is pointed at the gateway keeps going there |

**There is no rollback to the proxy this deployment replaced.** The old
deployment is a tag of the repository and a backup of the volumes: the
operator restores the image of the old tag and the data of the backup
([docs/deployment.md](./deployment.md#backup-and-restore)). The rehearsal of
that procedure is the script of the deployment
([deploy/rehearse-deployment-restore.sh](../deploy/rehearse-deployment-restore.sh)),
and it runs against a deployment of its own.

The coordinated restore — both at once, and the restore of the database —
is described in [docs/bifrost-rollout.md](./bifrost-rollout.md) and in
[docs/deployment.md](./deployment.md#backup-and-restore). It is one
operation with its own order
([#229](https://github.com/gazon1/quota-router/issues/229)), and it is not the
same operation as either rollback above: the gateway rollback and the routing
rollback may be done one at a time, the coordinated restore may not.

## What is not a gate

- A **shadow `PASS`** is not an authorization.
- The **publication** of the image is not a use of it.
- A **one-request canary** is not the end-to-end proof.
- The **success of one provider** is not the conformance of the catalogue.
- A **local build** is not the published digest.
- A **manual → shadow** switch is not a dry run: it changes the live route to
  the policy selection. Read [docs/routing-modes.md](./routing-modes.md) before
  the switch.

## See also

- [docs/bifrost-rollout.md](./bifrost-rollout.md) — the rollout, the canary and
  the rollback steps
- [docs/routing-modes.md](./routing-modes.md) — the mode contract and the
  override semantics
- [docs/shadow-routing.md](./shadow-routing.md) — what the readiness report
  proves and what it does not
- [docs/bifrost-provider-conformance.md](./bifrost-provider-conformance.md) — the
  per-provider matrix
- [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md) — the
  verdict of the managed path
- [docs/agent-integration.md](./agent-integration.md) — the decision injector,
  the headers of the dispatch and the usage of the attempt
