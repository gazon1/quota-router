# Home-host deployment (Docker Compose)

Issue: [gazon1/quota-router#6](https://github.com/gazon1/quota-router/issues/6)

Two containers on one host: the **LiteLLM Proxy** serves model traffic, the **Go
Quota Controller** is a separate service that owns the quota state, polls the
providers and answers the routing decisions. There is no
`depends_on` edge between them — LiteLLM starts and serves on its own, and keeps
serving when the Controller is stopped.

The **target managed gateway is Bifrost**, and it is an **opt-in overlay**
that adds a third container beside these two
([deploy/compose.bifrost.override.yaml](../deploy/compose.bifrost.override.yaml)).
LiteLLM
stays the **baseline and the rollback target**: the overlay changes no
routing mode and no traffic of its own, and a request that is not pointed at
the gateway goes to LiteLLM exactly as before. The controller owns the route,
the quota, the freshness, the budgets, the leases and the audit in both
deployments; the gateway executes the decision the controller made. The
runbook is [bifrost-rollout.md](./bifrost-rollout.md), the activation gates
and the decision tree are [bifrost-activation.md](./bifrost-activation.md),
and the verdict of the managed path is
[bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md).

## Files

| Path | Purpose |
|---|---|
| `compose.yaml` | Compose stack: `litellm`, `quota-controller` |
| `compose.bifrost.override.yaml` | The **opt-in** overlay of the Bifrost gateway; the target managed gateway. It adds one service and changes nothing else. See [bifrost-rollout.md](./bifrost-rollout.md) |
| `bifrost-config.source.yaml` | The canonical catalogue of the controller, in the shape the Bifrost projection reads |
| `bifrost-config.json` | The **generated** configuration of the gateway; a projection of the catalogue, never edited by hand |
| `Dockerfile.controller` | Builds the controller (static Go binary on Alpine, non-root) |
| `litellm-config.yaml` | LiteLLM model list and master key |
| `custom_callbacks.py` | LiteLLM callback shim: reports the proxy's attempts to `/v1/usage` (issue #69) |
| `test_custom_callbacks.py` | Unit tests for the shim (stdlib `unittest`, no dependencies) |
| `.env.example` | Template for `.env` (secrets; `deploy/.gitignore` excludes it) |
| `backup.sh` | Takes a consistent snapshot of the controller database and verifies it |
| `restore.sh` | Restores a backup into the `controller-db` volume with the controller stopped |
| `compose_test.go` | Contract test for the acceptance criteria below |
| `../.dockerignore` | Keeps `.git`, `deploy/.env` and `config.yaml` out of the controller's build context |
| `../config.example.yaml` | Placeholder controller config; see [Configuration](../README.md#configuration) |

## Controller configuration in containers

The controller takes no config file here, so none is baked into the image; the
compose stack overrides two defaults explicitly: the SQLite path
(`QUOTA_ROUTER_SQLITE__PATH`) and the routing mode
(`QUOTA_ROUTER_ROUTING__MODE`). To change a setting, pass it as an environment
variable and to inject a credential, mount it as a secret file:

```yaml
  quota-controller:
    environment:
      QUOTA_ROUTER_OBSERVABILITY__LEVEL: debug
      QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY_FILE: /run/secrets/minimax_api_key
    secrets:
      - minimax_api_key
```

Secrets reach the container at runtime and never enter the image or the build
context. `.env` is loaded by Compose for LiteLLM only; the controller ignores it.

A secret file must be readable by the container user (`65532:65532`, `nonroot`)
and should be owned by it with mode `0600`; `0644` root-owned is the loosest
setting to use. The controller checks only readability, not the mode, so the
permission is a deployment responsibility — a world-readable secret is accepted
without a warning. Compose bind-mounted files inherit host permissions, so
`install -m 600 -o 65532` the file before `up`. An explicit
`QUOTA_ROUTER_..._API_KEY` wins over its `..._API_KEY_FILE` counterpart.

## Prerequisites

Docker Engine **28.0.0 or newer**. Docker documents that in releases older than
28.0.0, hosts on the same L2 segment can reach ports published to localhost — so
the `127.0.0.1:4000:4000` and `127.0.0.1:8080:8080` bindings in `compose.yaml`
are only loopback-only on 28+. See
[port publishing](https://docs.docker.com/engine/network/port-publishing/)
and [moby/moby#45610](https://github.com/moby/moby/issues/45610). On an older
Engine, do not rely on the binding: keep the host off untrusted networks or add a
host firewall rule that drops inbound `tcp/4000` and `tcp/8080` — the second
one carries the routing API, so it must not stay open.

## Bootstrap

One command prepares a deployment (issue
[gazon1/quota-router#224](https://github.com/gazon1/quota-router/issues/224)).
It runs from the repository root, because it reads the canonical source of the
gateway configuration:

```sh
go run ./cmd/quota-controller setup
```

The command does four things, and each of them is safe to repeat:

1. **It provisions the internal credentials.** `QUOTA_ROUTER_AUTH__TOKEN`
   (the bearer token of the Controller API) and `BIFROST_VIRTUAL_KEY` (the
   virtual key of the gateway) are generated on the machine — 32 random bytes
   each — and written to `deploy/.env`, which is created `0600`. An existing
   value is never overwritten: a rerun keeps it, and a rotated credential stays
   rotated. The values are never printed.
2. **It checks that the secrets file cannot be committed.** The file is
   refused when `git check-ignore` says Git would track it. A credential in a
   tracked file is a credential in the history of the repository. The check
   runs on every run, not only on the run that generates a value: a file that
   already holds both credentials is refused as well. A file outside a
   repository is fine — there is no history to leak into — but a Git that
   cannot answer inside a repository is an error, not a pass: the setup stops
   instead of writing a credential into a file it could not prove to be safe.
   The file is also checked against symlinks and against the permissions it
   has: a symlink is refused, and an existing file that is readable by others
   is narrowed to `0600`. The file is written atomically — the new content is
   prepared in a temporary file of the same directory and put in place with a
   rename — so a write that fails leaves the credentials that were there
   alone. Two setup runs at the same time are refused: the second one finds
   the lock of the first one.
3. **It reports the missing provider credentials by name** — the key of every
   account instance of the generated configuration
   (`COMMANDCODE_API_KEY_A`) and the key of every provider of the canonical
   configuration (`QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY`,
   `QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY`) — without echoing a value.
   The list is derived from the configuration, so a provider the operator
   adds is reported like a built-in one. The command fails when one is
   missing: a deployment with a missing credential is not ready.
   `--allow-missing` reports them and succeeds, for a deployment that is
   prepared in two steps. The id of a provider is a segment of the name of
   that variable, so it holds lowercase letters, digits and a hyphen and
   nothing else; a provider whose id the environment cannot address is
   refused before the report, because the report would name a variable that
   can never be set. See
   [docs/provider-catalogue.md](./provider-catalogue.md#the-id-of-a-provider).
4. **It generates the gateway configuration** from the canonical source
   (`deploy/bifrost-config.source.yaml` → `deploy/bifrost-config.json`).
   `--check` compares the committed file with the projection instead of
   writing it, which is what the CI does. The generated configuration is the
   only thing `--check` writes nothing for: the credentials of the deployment
   are still provisioned, because they are the state of the deployment and
   not its generated output.

The credentials of the providers are not generated: only the operator has
them. Add them to `deploy/.env` and run the command again.

### A fresh install

```sh
git clone https://github.com/gazon1/quota-router.git
cd quota-router
go run ./cmd/quota-controller setup          # provisions the internal credentials
$EDITOR deploy/.env                           # set the provider credentials
go run ./cmd/quota-controller setup          # reports nothing missing
cd deploy && docker compose up -d --build --wait
```

### A rerun

A rerun changes nothing: the internal credentials are kept, the provider
credentials are reported again, and the generated configuration is rewritten
with the same bytes. The setup never rotates a credential and never destroys
the state of the gateway.

### The smoke check

With the deployment running, the command verifies both authentications:

```sh
go run ./cmd/quota-controller setup --smoke
```

It asks the Controller for its status with the provisioned token (and expects
a wrong token to be refused), and asks the gateway for a chat completion with
and without the provisioned virtual key (and expects the request without the
key to be refused). The request it sends carries a fixed `ping` message and
no traffic of a client. The check is fail-closed: a deployment that refuses the
credential it was provisioned with is not ready, and the command says which of
the two refused. A gateway that has no model in the scope of its virtual key
fails the check as well: a check that did not verify the virtual key verified
half of the deployment, and half a check that reports success is not a check.

The check uses the credential the deployment really uses: a value that is set
in the environment wins over the value of the secrets file, the same way the
configuration is loaded (`defaults → file → environment`). A credential that
is in neither of them fails the check: an authentication the check has no
credential for is not verified.

### Rotating a credential

The setup never rotates anything. To rotate, edit the value in
`deploy/.env` yourself and restart the services:

- `QUOTA_ROUTER_AUTH__TOKEN` is read by the Controller and by the LiteLLM
  plugin, so both sides change together. The clients that call the API need
  the new value.
- `BIFROST_VIRTUAL_KEY` is the key the gateway is reached with. The clients
  of the gateway need the new value.

### Backup and restore

The database is backed up with `quota-controller backup` and restored with
`deploy/restore.sh`; see [Backup and recovery](#backup-and-recovery). The
secrets file is not part of that backup: it holds the credentials, so keep it
with the backup of the host, or keep the credentials in a secret store and
write them into `deploy/.env` after a restore.

The managed deployment has a second store — the usage spool of the gateway —
and the backup of both, with one manifest and one procedure, is in
[deployment-backup-restore.md](./deployment-backup-restore.md):
`deploy/backup-deployment.sh` and `deploy/restore-deployment.sh`.

The procedure is rehearsed, not only described: `sh deploy/rehearse-deployment-restore.sh`
runs both scripts against a deployment of its own, with deterministic data, and
CI runs the same script on every change. The rehearsal is the release
rehearsal of the procedure.

### Teardown

`docker compose down -v` removes the containers and the database volume. The
secrets file stays on the host: delete `deploy/.env` by hand when the
credentials should go with it.

## Setup

The commands run from the `deploy/` directory of a checkout. Docker Compose
builds the controller from this checkout, so the working directory is the
repository root's `deploy/`.

```sh
cd deploy
test -f .env || install -m 600 .env.example .env   # only on first setup
grep -q '^LITELLM_MASTER_KEY=.\+' .env || \
  sed -i "s/^LITELLM_MASTER_KEY=/LITELLM_MASTER_KEY=$(openssl rand -hex 24)/" .env
grep -q '^QUOTA_ROUTER_AUTH__TOKEN=.\+' .env || \
  sed -i "s/^QUOTA_ROUTER_AUTH__TOKEN=/QUOTA_ROUTER_AUTH__TOKEN=$(openssl rand -hex 24)/" .env
$EDITOR .env                            # set MINIMAX_TOKEN_PLAN_KEY and COMMAND_CODE_API_KEY
docker compose up -d --build --wait
```

Both commands are idempotent on purpose: re-running setup must not overwrite an
existing `.env`. A plain copy would blank the provider keys and rotate the master
key, breaking every client that already holds it.

The API examples in this file call the controller with a bearer token. The
token is generated into `.env` above, and the shell of the operator does not
have it yet: a request without it is refused with `401`. Load it into the
current shell without printing it:

```sh
export QUOTA_ROUTER_AUTH__TOKEN="$(sed -n 's/^QUOTA_ROUTER_AUTH__TOKEN=//p' .env)"
test -n "$QUOTA_ROUTER_AUTH__TOKEN" && echo "controller token loaded"
```

The token never reaches the terminal: the command reads the file, the variable
holds the value, and only its presence is checked. The history of the shell
holds the command, not the token.

`LITELLM_MASTER_KEY` must not be empty: LiteLLM refuses to start without it
rather than accept unauthenticated requests. `.env.example` ships it empty on
purpose — a placeholder like `sk-change-me` is a *working* credential, so a
forgotten replacement would silently authenticate anyone who guessed it.

`.env` holds secrets only and is git-ignored (`deploy/.gitignore`); it is read
by LiteLLM, not by the controller. The provider keys in it are placeholders
until they are replaced with real ones — the controller's own credentials come
from the environment or from a mounted secret file.

### Controller configuration

The controller takes no configuration file in this deployment; every setting
comes from the environment or from the built-in defaults. Precedence is
defaults < YAML file < environment, and the full list of keys, defaults and
the `QUOTA_ROUTER_…` naming is in
[README.md](../README.md#configuration). A configuration file can be created
with `quota-controller init-config`, which never overwrites an existing file.

The credentials belong in the environment or in a mounted secret file, never in
the YAML file: a `Secret` in the file is a startup error.

### First verification

`docker compose up -d --wait` returns when both services are healthy. Check
that:

```sh
docker compose ps                                # both services "healthy"
curl -sS http://127.0.0.1:8080/health            # {"status":"ok"}
curl -sS http://127.0.0.1:4000/health/liveliness # the proxy answers
docker compose logs quota-controller | grep "routing mode in effect"
```

The controller logs the routing mode it started in. Without a bearer token
every `/v1/*` endpoint refuses the request, so set
`QUOTA_ROUTER_AUTH__TOKEN` before using the API.

## The routing mode in this deployment

The mode is named in `compose.yaml`, not left to a code default:

```yaml
      QUOTA_ROUTER_ROUTING__MODE: manual
```

`manual` is the safe mode: the controller selects nothing on its own, and a
request has to name the route it wants. The rollout to `shadow` and then to
`active` is an operator action — edit the value, then
`docker compose up -d --wait quota-controller`. The mode is read at startup;
there is no hot reload. The full mode contract, the activation checklist and
the rollback are in [routing-modes.md](./routing-modes.md).

Check the mode that is actually running:

```sh
curl -sS http://127.0.0.1:8080/v1/status -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  | jq -r .routing_mode
docker compose logs quota-controller | grep "routing mode in effect"
```

## Day-to-day operation

```sh
# Status and health
docker compose ps                                   # services, state, health
curl -sS http://127.0.0.1:8080/health               # controller liveness, no auth
curl -sS http://127.0.0.1:4000/health/liveliness    # proxy liveness
curl -sS http://127.0.0.1:4000/health/readiness     # proxy readiness
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  http://127.0.0.1:8080/v1/status | jq .            # mode, quota and health per provider

# Logs
docker compose logs -f quota-controller
docker compose logs -f litellm
docker compose logs --since 1h quota-controller     # the last hour

# Restart one service without touching the other
docker compose restart quota-controller
docker compose stop litellm                        # the controller keeps routing state
```

The `/v1/status` payload is the quota and health view: `routing_mode`, and per
provider the quota `state` (`AVAILABLE`, `LOW_QUOTA`, `EXHAUSTED`, `UNKNOWN`),
its `unknown_reason`, its `source` and `observed_at`, and the health `state`
with its `reason` and `observed_at`. A quota row that is stale reads as
`UNKNOWN` with `STALE_OBSERVATION` — the controller never serves a stale
number as a fresh one. The Prometheus endpoint carries the same picture as
counters (`quota_router_provider_quota_state`,
`quota_router_poll_errors_total`, `quota_router_route_decisions_total`); it
serves `GET /metrics` without a bearer token and is not published
([metrics.md](./metrics.md)).

Inspect decisions and usage through the API, not the database file:

```sh
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  http://127.0.0.1:8080/v1/routing/decisions | jq '.decisions[0].decision'
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  http://127.0.0.1:8080/v1/routing/shadow/report | jq .readiness
```

Validate a credential without printing it — a `grep -c` on the variable, never
the value:

```sh
test -n "$QUOTA_ROUTER_AUTH__TOKEN" && echo "controller token set"
test -n "$(sed -n 's/^MINIMAX_TOKEN_PLAN_KEY=//p' .env)" && echo "provider key set"
grep -c '^LITELLM_MASTER_KEY=.\+' .env            # 1 = a key is present
```

A diagnostic bundle for a bug report: the version, the status view, the
routing configuration fingerprint and the recent logs. The **controller's** log
carries no prompt, transcript, tool argument or credential — the controller logs
request metadata and reason codes only. The **proxy's** log is written by
LiteLLM, not by the controller: the controller's guarantees do not extend to
it, so the bundle as a whole is not sanitized. Read both logs before
attaching them, and redact what you did not expect to see.

The bundle does **not** contain the configuration file: the controller exports
no configuration, because a configuration dump is a secret-leak risk. The
configuration is identified instead by its fingerprint
(`policy.current_config_fingerprint` of the shadow report), which names the
running configuration without revealing a key, a URL or a password. State the
routing mode and the settings you changed in the report itself.

```sh
{
  echo "== versions =="
  docker compose version
  docker compose images
  echo "== controller log (last 200 lines) =="
  docker compose logs --tail 200 quota-controller
  echo "== proxy log (last 100 lines) =="
  docker compose logs --tail 100 litellm
  echo "== status =="
  curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
    http://127.0.0.1:8080/v1/status
  echo "== routing configuration =="
  curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
    http://127.0.0.1:8080/v1/routing/shadow/report \
    | jq '{policy: .policy, readiness: .readiness.status}'
} > ~/quota-router-diagnostics-$(date +%F).txt
```

Redact the `Authorization` header values and the `.env` file before sharing
anything.

## Startup, shutdown, logs

```sh
docker compose up -d --wait           # start both and block until healthy
docker compose ps                     # status incl. health
docker compose logs -f litellm        # follow proxy logs
docker compose logs -f quota-controller
docker compose restart quota-controller
docker compose stop quota-controller  # proxy keeps serving; this is intentional
docker compose down                   # stop and remove containers + network
```

Both containers run with `restart: unless-stopped`, so they come back after a
host reboot or a Docker daemon restart until you explicitly stop them.

## Ports and networking

| Service | Published | Notes |
|---|---|---|
| `litellm` | `127.0.0.1:4000` | The proxy's inference API port. `127.0.0.1` prefix keeps it off the LAN; use `"4000:4000"` to serve the LAN, and put a TLS terminator in front before you do. |
| `quota-controller` | `127.0.0.1:8080` | The routing API, for an agent that runs on the host (issue #76). `127.0.0.1` keeps it off the LAN; inside the network it is `http://quota-controller:8080`. `/health` needs no auth; the `/v1/*` API requires `QUOTA_ROUTER_AUTH__TOKEN` ([docs/api.md](./api.md)). |

The controller API now exists: `/health`, `/v1/status`, `/v1/route`,
`/v1/routing/select`, `/v1/routing/decisions`, `/v1/routing/shadow/report`,
`/v1/usage` and `/v1/sessions/{id}/release` all require the bearer token except
`/health`.

A usage reporter running on the same compose network posts to
`http://quota-controller:8080/v1/usage`; that reporter needs no published
port, the compose service address is enough. Set
`QUOTA_ROUTER_AUTH__TOKEN` (or its `_FILE` form) before enabling reports:
with no token the route refuses every report, which is the intended default.

An agent on the host posts to `http://127.0.0.1:8080` instead. The binding is
loopback only, so the API stays off the LAN; a consumer that needs it from
another machine needs a TLS terminator in front of it, exactly like the proxy.

LiteLLM's admin UI lives on the same port under `/ui`. It is not a separate
port, so the `127.0.0.1` binding covers it too.

### Security boundaries

| Surface | Protection |
|---|---|
| `/v1/*` on the controller | Bearer token (`QUOTA_ROUTER_AUTH__TOKEN` or its `_FILE` form). An unset token refuses every request — the intended default. The comparison is constant time. |
| `GET /health` on the controller | Unauthenticated on purpose: it is the container health check. It returns `{"status":"ok"}` and nothing else — no quota, no provider names, no configuration. |
| `GET /metrics` | Unauthenticated on purpose, and therefore bound to the container's loopback. A non-loopback address is logged as a warning at startup. |
| LiteLLM inference and admin ports | The proxy's master key. `LITELLM_MASTER_KEY` must not be empty. |

The routing API answers route decisions and takes usage reports, so publishing
it beyond loopback means exposing an API that can steer traffic. If it has to
be reachable from another machine, put a TLS terminator in front of it and
restrict it with a firewall rule — the bearer token is a shared secret, not a
transport. The same applies to the proxy's port: `127.0.0.1` keeps it off the
LAN, and `"4000:4000"` serves the LAN, so a TLS terminator and a firewall rule
come with it.

The controller's own logs and diagnostic output carry operational metadata
only — provider names, reason codes, error text — never prompts, conversation
history, model responses, tool arguments, authorization headers or raw
provider payloads. Credentials print as `[REDACTED]`. LiteLLM writes its own
proxy log, and that log is not covered by these guarantees: it has its own
redaction behaviour, so read it before you share it — and read a diagnostic
bundle, which carries it, before you attach the bundle to a bug report.

The Prometheus endpoint is a second listener, on `observability.metrics_addr`
(`127.0.0.1:9100` by default). It serves only `GET /metrics`, needs no bearer
token and is not published. A scraper inside the container reaches it through
`0.0.0.0:9100` with
`QUOTA_ROUTER_OBSERVABILITY__METRICS_ADDR=0.0.0.0:9100`; keep that port on the
internal network. See [docs/metrics.md](./metrics.md).

## The proxy reports its own attempts

The proxy can be a usage reporter itself: `custom_callbacks.py` is mounted into
it as `/app/custom_callbacks.py` and named by `litellm-config.yaml`
(`litellm_settings.callbacks: ["custom_callbacks.quota_router_usage"]`), so the
proxy posts one usage row per attempt to the controller. The contract, the
outcome mapping and the privacy boundary are in
[docs/request-usage.md](./request-usage.md#the-proxy-channel-the-litellm-callback-shim).

Two settings make it work, and both are already in `compose.yaml`:

| Setting | Where | Meaning |
|---|---|---|
| `QUOTA_ROUTER_AUTH__TOKEN` | both services, from `.env` | The controller's bearer token. The controller refuses a report without it, and the shim sends no report without it. |
| `QUOTA_ROUTER_USAGE_URL` | the proxy | Where the shim posts. Defaults to `http://quota-controller:8080/v1/usage`, the controller service of this deployment. |

So both services read the same token from the same `.env` — the setup above
generates it.

The shim is **opt-in per request**: it reports only a request whose `metadata`
carries a `request_id`. A request without one is served normally and reported
by nobody — the agent channel and the proxy channel are alternatives for the
same attempt, never both.

The report leaves the request path (a background task, five second timeout),
so a controller that is down, slow or busy delays nothing and breaks nothing:
the proxied request is answered as usual and the failure is logged in the
proxy. That is the same reason there is no `depends_on` edge between the two
services.

## Health checks

| Service | Probe | Start period |
|---|---|---|
| `quota-controller` | `wget -qO- http://127.0.0.1:8080/health` | 5s |
| `litellm` | `GET /health/liveliness` via `urllib` | 40s |

LiteLLM's probe calls `/health/liveliness`, not `/health`: the latter sends a real
request to every configured model and would spend tokens on each probe.

## Resource limits (measured, not assumed)

Measured on this host with `docker stats` and `/proc/1/status` `VmHWM`:

| Service | Limit | Measured |
|---|---:|---|
| `quota-controller` | 128 MiB | 10.2 MiB idle with SQLite persistence (5.8 MiB before it), 14 MiB peak after 5000 `/health` requests at 5.5k req/s |
| `litellm` | 1 GiB | 666 MiB idle (VmHWM), one model configured; started fine under a 512 MiB cap but sat at the cap |

The 128 MiB controller limit is the measurement target from issue #6. SQLite
persistence (issue #12) raised idle VmHWM from 5.8 to **10.2 MiB**, so the limit
keeps ~12x headroom for the `/health`-only workload. **The 128 MiB figure was
measured without quota polling enabled** — polling adds in-memory state and a
request path, so re-measure before relying on the number. Likewise, 1 GiB is a starting point for LiteLLM,
not a measurement of it under model load.

Check current values with:

```sh
docker stats --no-stream
```

## Upgrading

### The controller

The controller is built locally from this checkout, so upgrading it is
`git pull && docker compose up -d --build --wait quota-controller`.

**Take a verified backup first.** The schema is migrated forward at startup
and the migrations are embedded in the binary — there are no down migrations —
so a controller that has run a newer migration may not be readable by an older
binary. When a release may migrate the schema, a rollback is
*restore the pre-upgrade backup*, not *restart the old image*.

```sh
cd deploy
# 1. Back up and verify (see storage.md#backup-and-restore)
sh ./backup.sh                        # writes quota-router-<YYYYMMDD-HHMMSS>-<pid>.db and checks it

# 2. Upgrade
git pull
docker compose up -d --build --wait quota-controller
docker compose logs --tail 50 quota-controller   # "routing mode in effect …"

# 3. Verify
curl -sS http://127.0.0.1:8080/health
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  http://127.0.0.1:8080/v1/status | jq .
```

Rollback:

```sh
git checkout <previous-tag-or-commit>
docker compose up -d --build --wait quota-controller   # may fail: the old
# binary may not read the migrated schema
# If it does fail, restore the backup taken in step 1:
sh ./restore.sh ./backups/quota-router-<YYYYMMDD-HHMMSS>-<pid>.db
docker compose up -d --wait quota-controller
```

A migration failure is fatal at startup and is not retried in-process: the
controller logs `database migration failed` and exits. The database is left as
it was, so the backup is the way back.

### Budget provider keys

The provider id contract — lowercase letters, digits and hyphens, with no
reserved `_h_` escape — also applies to the keys of `budgets.providers`,
because they name the same canonical providers as the `providers` map. A
budget key spelled `FooBar`, `a_h_b`, `foo/bar` or `foo bar` that an earlier
release accepted is now refused at startup:

```text
budgets.providers.<key> must be a provider id of lowercase letters, digits and hyphens ...
```

To upgrade, rename the key in `budgets.providers` to the canonical id of the
provider — the same spelling as its `providers.<id>` entry; for a built-in
provider, see [the provider catalogue](./provider-catalogue.md#the-id-of-a-provider).
The daily cap itself does not change. A key that fails this contract cannot be
set from an environment variable, so it lives in the configuration file and
the error names the budget field to edit rather than an environment variable.
See [daily-request-budgets.md](./daily-request-budgets.md).

### LiteLLM

LiteLLM is pinned by tag **and** digest:

```
ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3
```

Never switch that to `latest` or `stable`. Bumping it is a deliberate edit:

```sh
# 1. Read the release notes and confirm the new digest
curl -s https://api.github.com/repos/BerriAI/litellm/releases/tags/vX.Y.Z | head -20
docker buildx imagetools inspect ghcr.io/berriai/litellm:vX.Y.Z

# 2. Edit the image line in deploy/compose.yaml (tag + digest)

# 3. Pull, restart, verify
docker compose pull litellm
docker compose up -d --wait litellm
curl -s http://127.0.0.1:4000/health/readiness

# 4. Roll back by restoring the previous image line and re-running step 3
```

The controller is built locally from this checkout, so upgrading it is
`git pull && docker compose up -d --build --wait quota-controller`.

## Compatibility note: what is Rust in v1.110.0, and what is not

Issue #6 asks for the Rust Router candidate to be evaluated rather than assumed.
Measured in the pinned image `@sha256:4295b064…b883c3` (2026-11-26):

- The proxy is **Python 3.13.18** (`/app/.venv/bin/litellm --version` → `1.110.0`).
- It **does** ship compiled Rust: `litellm/rust_bridge/_native.abi3.so`, a 45 MB
  native extension (1100+ `rustc`/`/rust/` symbols) importing cleanly and
  exporting `RouterCoreHandle`, `NativeDatabase`, `NativeRedisClient`,
  `NativeRateLimits`, `TokenCounter` and `acompletion`/`amessages`/`aresponses`.
- **Which route runs on Rust is a per-route decision**, not a global switch.
  `litellm.rust_bridge.catalog.RULES` in this image:

  | Route | Rollout | Meaning |
  |---|---|---|
  | `chat_completions` | `PYTHON_ONLY` | always Python |
  | `embeddings`, `responses`, `token_counter`, `tokenizer` | `PYTHON_ONLY` | always Python |
  | `messages` (non-Anthropic) | `PYTHON_ONLY` | always Python |
  | `messages` (provider `anthropic`) | `RUST_OPT_IN` | Rust if enabled |
  | `ocr` | `RUST_REQUIRED` | always Rust |
  | `transcription` (provider `bedrock`) | `RUST_REQUIRED` | always Rust |

- `RUST_OPT_IN` is driven by `LITELLM_RUST`, measured in the image:

  | `LITELLM_RUST` | `rust_enabled()` | decision |
  |---|---|---|
  | unset | `False` | `PYTHON` |
  | `true` | `True` | `RUST_WITH_FALLBACK` |
  | `false` | `False` | `PYTHON` |

  `RUST_WITH_FALLBACK` still falls back to Python when the native call declines.

So for **this** deployment — chat completions through `openai/MiniMax-M2.7` —
the request path is **Python regardless of `LITELLM_RUST`**, because the route is
`PYTHON_ONLY`. Rust is load-bearing only for `ocr` and Bedrock `transcription`.
Setting `LITELLM_RUST=true` adds Rust to Anthropic `messages`; that is untested
here and should be measured before adoption.

`Dockerfile.controller` builds against the `go 1.24.0` / `toolchain go1.27.5`
directive in `go.mod` and pins `golang:1.27.5-alpine`.

## Backup and recovery

The only stateful data is the controller's SQLite database, in the
`controller-db` named volume. LiteLLM has no database here. Recovering the stack
means pulling the pinned LiteLLM image, rebuilding the controller from this
checkout, restoring `.env`, and restoring the database volume.

A backup must be taken with `VACUUM INTO` — a plain copy of the file misses
rows still in `-wal`. The controller ships the procedure, so no `sqlite3` CLI
is needed on the host:

```sh
cd deploy
sh ./backup.sh            # snapshot into ./backups, verified
sh ./restore.sh ./backups/quota-router-<YYYYMMDD-HHMMSS>-<pid>.db
```

`backup.sh` takes the snapshot with `VACUUM INTO` while the controller keeps
serving, copies it out of the volume and verifies the copy (integrity check and
schema version). It never overwrites an existing backup: the copy is published
with a hard link, which fails if the name is taken. The snapshot is removed from
the volume only after the backup has been published, so a failed run leaves the
snapshot in the volume instead of leaving no copy of the backup at all.

`restore.sh` verifies the file, stops the controller, stages the backup inside
the volume, verifies the staged copy there and only then replaces the database
with one atomic move. A copy that fails half-way leaves the live database as it
was. It removes the stale `-wal`/`-shm` sidecars, hands the file back to the
container user and starts the controller again.

The full procedure, the sidecar rules and the manual equivalents are in
[storage.md](./storage.md#backup-and-restore).

## Troubleshooting

| Symptom | What to check |
|---|---|
| **Controller does not start** | Read the first log line: `configuration error` names the setting (`invalid configuration: …`), `storage unavailable` names the SQLite path and its permissions, `database migration failed` means the schema could not be migrated — restore a backup, because a migration failure is fatal at startup and is not retried. A port that cannot be bound shows up as `http server failed`; the shipped binding is `127.0.0.1:8080`. |
| **LiteLLM does not start** | `LITELLM_MASTER_KEY` must be non-empty — the proxy refuses to start without it. A syntax error in `litellm-config.yaml` is reported by the proxy itself. The image is pinned by tag **and** digest; a changed digest means the deployment file and the tested version disagree. A missing provider credential is reported by the proxy when it loads the model list. |
| **Provider authentication failure** | Distinguish it from an exhausted quota: the quota row reads `UNKNOWN` with `AUTHENTICATION_OR_PERMISSION_FAILURE`, while an exhausted plan reads `EXHAUSTED` with a remaining of zero. Rotate the key in the environment (or its `_FILE` secret) and restart the controller; never put the key in the configuration file — a `Secret` there is a startup error. |
| **HTTP 429 from a provider** | A 429 is rate limiting, not proof that the subscription quota is gone. Two of the Command Code models are free-tier with a daily request cap, so a 429 there is the plan signal. The routing policy treats a rate-limited provider as cooled down (`provider_cooldown`) and routes around it; the controller never retries a request on its own. |
| **Quota is UNKNOWN or stale** | `/v1/status` shows the source, `observed_at` and the `unknown_reason` (`UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`, `TRANSIENT_FETCH_FAILURE`, `STALE_OBSERVATION`, `MALFORMED_RESPONSE`, `AUTHENTICATION_OR_PERMISSION_FAILURE`, `NOT_YET_OBSERVED`). A provider without a documented, permitted quota source stays UNKNOWN — local usage, a successful inference request and provider health never prove subscription quota. |
| **Both providers unavailable / no route** | The controller fails closed: the route request answers `409` with `no_route_reason_code: "no_eligible_candidate"` and the decision lists every candidate with the stage that eliminated it. There is no implicit third-party fallback. The way out is an explicit route: a per-request override, or the agent's own manual route. |
| **Controller unavailable** | LiteLLM keeps serving — there is no dependency edge. An agent that cannot reach the controller uses its operator-configured manual route, or fails closed if none is configured ([agent-integration.md](./agent-integration.md)). A controller `409` is *not* an outage: it is a no-route answer, and it never triggers the manual fallback. |
| **LiteLLM unavailable** | A proxy transport outage is separate from route selection: the controller still answers route requests, but the agent's call to the proxy fails. Check `docker compose logs litellm` and the proxy's `/health/liveliness`. |
| **SQLite busy / full disk / corruption** | `ErrBusy` is retryable and changes nothing; `ErrFull` means the disk or the database is full and the write did not happen — free space, then the retention bounds (`sqlite.retention.*`). A corrupt file is not repairable in place: restore the last verified backup. Stop the writes (stop the controller) before restoring. |
| **Wrong model or route selected** | Read the decision: `selected_reason_code`, the `rejected` list with its stage and code, `configured_priority`, `affinity_influenced` and `routing_mode` say why the route was chosen. Check the mode first: in `manual` mode the controller selects nothing. |
| **Active routing regression** | Switch back to the safe mode (`routing.mode: manual`) and restart — nothing is deleted, and the decisions, evaluations and leases stay. Release a session lease only at a safe turn boundary (`POST /v1/sessions/{id}/release`); never switch a model mid-stream and never replay a partially streamed answer ([turn-boundary-migration.md](./turn-boundary-migration.md), [routing-modes.md](./routing-modes.md)). |

The routing-specific failures — the modes, the override refusals, the shadow
readiness — have their own matrix in
[routing-modes.md](./routing-modes.md#troubleshooting).

## Known gaps

- The controller API now exists (issue #18 added `/v1/status`, `/v1/route`,
  `/v1/routing/select`, `/v1/routing/decisions`, `/v1/usage` and
  `/v1/sessions/{id}/release`); the stack exercises the full local contract.
  The proxy does not call the controller and is not meant to: a client asks the
  controller for a route and then calls the gateway or the proxy itself, so
  the controller stays outside the streaming path
  ([docs/agent-integration.md](./agent-integration.md)). What is left for the
  operator is running such a client and pointing it at the routing API and at
  the proxy.
- Four models configured: MiniMax `MiniMax-M2.7` and three Command Code
  models. Two of the Command Code models are free-tier and hit a daily request
  cap, so a `429` from them is the plan signal, not a routing fault. Quota
  polling and routing are wired: the controller polls the provider quotas and
  answers the route requests, and the quota of a provider stays `UNKNOWN`
  until its adapter can read it.
- Command Code subscription quota has no documented source: the adapter makes
  no request and reports `UNKNOWN` with
  `UNSUPPORTED_NO_DOCUMENTED_QUOTA_API`, so it is never selectable as if its
  quota were known. See
  [docs/commandcode-quota-adapter.md](./commandcode-quota-adapter.md) and
  [docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md).
- The **Bifrost gateway** is an opt-in overlay and it is **not
  production-ready yet**: the verdict of the managed path is a NO-GO with two
  gates still open, and the gates of the activation are in
  [bifrost-activation.md](./bifrost-activation.md) and the verdict in
  [bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md). The
  supported state of a deployment today is the base Compose file, with the
  routing mode `manual` and LiteLLM serving the traffic. That is a supported
  state, not a fault.
