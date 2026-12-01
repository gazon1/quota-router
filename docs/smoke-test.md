# End-to-end deployment smoke test

One command proves that the deployed system works, end to end, against a
deterministic provider:

```sh
deploy/e2e/run-e2e.sh
```

It starts the real deployment - the production controller image and the pinned
LiteLLM image - with a provider double in place of a real provider, drives it
through the scenarios an agent hits in production, asserts what happened, and
tears the deployment down again.

No provider key and no provider subscription are needed: the deployment never
calls a real provider, the double answers instead. The build does need the
network the first time, to pull the base images and the Go modules. The run
takes a few minutes: most of it is building the controller image and waiting
for LiteLLM to become ready.

Nothing here verifies a real provider. The provider contract has its own gate
([docs/minimax-api-verification.md](./minimax-api-verification.md)); the
double only proves that the deployed pieces fit together. A deployment you
configured can be verified with the second mode above
("Verifying the deployment you configured"), which makes one real call but
still proves nothing about the provider's own quota semantics.

## Three separate gates

Each proves a different thing, and none of them substitutes for another. Only
the last needs a credential or a deployment.

| Gate | Command | Needs | Proves |
|---|---|---|---|
| Alias parity | `go test ./deploy/ -run TestCatalogueMatchesLiteLLMConfig` | nothing: two files on disk | Every entry of `deploy/litellm-config.yaml` has a non-empty, unique `model_name`; every catalogue alias names one of those ids; every *enabled* alias is also served under its own alias name, with the upstream model, `api_base` and credential of that entry |
| Deterministic E2E | `deploy/e2e/run-e2e.sh` | Docker, no provider key | The deployed pieces fit together: route, call, report, accounting, outage and network scenarios, the proxy answering the alias |
| Real provider | `deploy/e2e/verify-live.sh` | a running configured deployment, plus the operator's credentials | One real call through that deployment, with the exact alias the controller returned |

The first is an ordinary Go test: it runs in CI with `go test ./...`, reads
only `config.example.yaml` and `deploy/litellm-config.yaml`, and never reaches
the network. It catches the drift a passing E2E run cannot: the E2E
deployment has a config of its own (`deploy/e2e/litellm-config.yaml`), so a
missing alias in the production file would otherwise surface only on the
host that runs it.

The third is the operator action, and it is off unless `QUOTA_ROUTER_LIVE=1`.
It never restarts or reconfigures the deployment
([docs/live-inference-verification.md](./live-inference-verification.md)).

## What it runs

| Scenario | What it asserts |
|---|---|
| The routing request carries metadata only | The controller is asked exactly once, and every request it receives holds nothing but the routing contract: no prompt, no conversation |
| A route, a call and a report | The route names the catalogue alias, the proxy answers with usage, the report is accepted, a repeated report stores one event, and the decision is on record |
| A controller outage fails closed | With the controller stopped, the route fails with `ErrControllerUnavailable` and the proxy keeps serving: the two containers are independent |
| An explicit manual route serves the outage | The operator's manual route answers, is marked manual, carries no decision id, and the call succeeds while the controller is down |
| The controller restarts and keeps its state | Routing works again after the restart, the decision from before the restart is still on record, and the manual attempt is reported once the controller is back |
| An unusable quota does not route | An exhausted quota, an unknown quota and a stale quota observation each produce a policy answer (`ErrNoRoute`), never a route and never the manual fallback; the two unusable observations are told apart by the provider health behind them |
| A provider failure is bounded and is not retried blindly | An auth failure, an unavailable provider, a rate limit and a truncated answer each produce a non-success attempt with its own error class, exactly one upstream call and a stored failure row |
| The network boundary holds | The API and the proxy answer on the host's loopback only, no other host address reaches either of them, the deployment publishes the two API ports and nothing else - so the Prometheus endpoint and the double stay inside the deployment - and from inside the compose network the API answers while neither the metrics endpoint nor the quota surface of the controller does |
| The agent works from inside the compose network | An agent that runs in the compose network and reaches the deployment through the internal service addresses takes a route, calls the proxy with the alias the route returned and reports the attempt; the decision it took is on record |
| No prompt and no key in the logs | Neither the prompt marker nor any test credential appears in the container logs or in the double's call log |
| The call log keeps no untrusted request field | A request whose model field and a request whose path carry the prompt marker are recorded as `unexpected` and `other`, the marker itself never reaches the call log, the path that only ends in the documented path is refused instead of served, and the answer to an unknown path repeats no part of that path back |
| The accounting holds | One row per attempt, the successful row carries its decision id and token counts, the manual row is marked manual without a decision, every failed attempt is stored with its own class and a non-success outcome, and no row carries the prompt |

The scenarios run in order, because each one leaves the deployment in the state
the next one expects. The accounting is checked last, because it reads the
SQLite database after the controller is stopped, so the write-ahead log is
checkpointed before it is read.

Every request a scenario makes on its own carries a deadline: a deployment
that accepts the connection and then stalls fails that scenario and does not
hold the run until the global test timeout.

## The provider double

`deploy/e2e/stub_provider.py` answers both sides the deployment talks to on one
port:

- the MiniMax quota surface the controller polls (`GET /v1/token_plan/remains`),
- the OpenAI-shaped inference endpoint LiteLLM calls
  (`POST /v1/chat/completions`).

It is a [Litestar](https://litestar.dev) application served by uvicorn. Its
dependencies are declared in `deploy/e2e/pyproject.toml` and locked in
`deploy/e2e/uv.lock`; the smoke image installs them with uv
(`uv sync --frozen`), so every run builds the same environment. To run the
double outside the image:

```sh
cd deploy/e2e
uv sync
uv run stub_provider.py 8081
```

The routes are matched exactly: a path that merely ends in a documented path is
a different path, and it is refused with a fixed message that repeats no part
of the path back.

It runs in two places, and the placement is not a convenience:

- The quota surface runs inside the controller container, on the controller's own
  `127.0.0.1`: the double binds the loopback of that container, so the network
  of the deployment cannot reach it. The quota adapter accepts the documented
  quota host or a loopback address and nothing else
  ([docs/minimax-quota-adapter.md](./minimax-quota-adapter.md)).
- The inference surface runs in a container of its own, `provider-double`. The
  proxy has to keep serving while the controller is stopped, so the provider it
  calls may not live in the controller's container.

Both instances read the same mode file, so a scenario changes the behaviour of
the whole deployment at once. The mode comes from a file the test writes between
scenarios:

| Mode | The quota endpoint | The inference endpoint |
|---|---|---|
| `ok` | 100% remaining | 200 with usage |
| `exhausted` | 0% remaining | 200 with usage |
| `unknown` | a business error, so the quota stays `UNKNOWN` | 200 with usage |
| `stale` | 500, so the last observation goes stale | 200 with usage |
| `auth` | 100% remaining | 401 |
| `down` | 100% remaining | 503 |
| `rate` | 100% remaining | 429 |
| `truncated` | 100% remaining | a 200 whose body stops short |

The `truncated` mode injects a transport fault on purpose: the answer declares
a length it does not deliver, so the client sees a response that began and did
not arrive whole. The server's protocol error for that fault is the scenario,
not a defect, so the double filters it out of its log; every other error the
server reports still gets through. The filter recognises that one error by its
type and its exact message, so an unrelated error that happens to mention the
message is not filtered away.

Every upstream request is recorded in the call log of the provider double
without its body: the record proves how many calls happened and with which
model, and it never holds a prompt, a key or a conversation. The log lives in
the volume of the smoke deployment (`/state/calls.jsonl` in the containers),
and the scenarios read it through the container that writes it, so the run
leaves nothing behind on the host. The model and the path of a request are
untrusted input, so only a model the deployment expects
(`STUB_EXPECTED_MODELS` in `deploy/e2e/compose.e2e.yaml`) and a path the
double answers are written down; anything else is recorded as `unexpected` and
`other`. The paths are matched exactly, so a path that merely ends in a
documented path is a different path and is refused rather than served. The
answers follow the same rule: an unknown path is refused with a fixed message
that repeats no part of the path back, so the marker cannot travel from the
request into the client logs. The server's own access log is off for the same
reason: it writes the request path back, and a path is untrusted input.

The published ports of the compose project are the only authority on what the
deployment publishes on the host: a fixed port would answer about whatever
else runs on the machine, not about the deployment.

An unusable quota and a stale observation both read as `UNKNOWN` in the quota
state, so the scenarios tell them apart by the provider health behind the
observation: a business error leaves the provider `DEGRADED` with the reason
`RATE_LIMITED`, while a failing quota endpoint leaves it `UNAVAILABLE` with
the reason `PROVIDER_ERROR`. The health reason only changes after a poll in
the new mode, so the scenario waits for it and proves the mode was really
exercised.

## The deployment under test

`deploy/e2e/compose.e2e.yaml` overrides the production compose file, so the
topology is the production one:

| Service | Image | Published on the host |
|---|---|---|
| `quota-controller` | the production controller image plus the quota double | `127.0.0.1:18080` |
| `litellm` | the pinned LiteLLM image | `127.0.0.1:14000` |
| `provider-double` | the same image as the controller, running only the double | nothing |

The smoke deployment publishes on its own loopback ports, so a run never
collides with the production deployment on the same host. The binding is the
production one: loopback only.

The smoke run builds the controller image under its own tags
(`quota-controller:e2e-base` for the production image, `quota-controller:e2e`
for the one with the double). It never writes `quota-controller:local`, the
tag the production deployment uses: the running production container keeps its
image, but the tag behind it would otherwise change under the next production
deployment.

The differences from production are deliberate and named: the provider double
stands in for the provider, the catalogue is reduced to the one provider and
the one alias the scenarios need, the polling interval is three seconds
instead of the production thirty, and the proxy points at the double. The
topology - the two services, their independence and the loopback binding - is
the production one. The inherited `deploy/.env` is cleared
(`env_file: !reset []`), so the run never reads a real provider key, and the
credentials it uses are fixed dummies: `e2e-controller-token`,
`sk-e2e-master-key`, `sk-e2e-stub-key`.

The deployment runs under its own compose project, `quota-router-e2e`, so it
never touches the production deployment's containers, network or volume. Its
own volume and containers are removed at the end of the run.

One detail of the contract is worth naming, because a deployment that gets it
wrong fails at request time and not at startup: the agent calls the proxy with
the routing alias (`fast`), while the catalogue names the model id
(`minimax/MiniMax-M2.7`). LiteLLM resolves requests by model name only, so the
proxy serves both names, and the controller's startup check finds the model id
in `GET /v1/models`.

## The agent topology under test

Issue #76 names two agent topologies, and the run covers both:

- The **host agent**: the agent runs on the host and reaches the deployment
  through the published loopback ports, which is how
  [docs/agent-integration.md](./agent-integration.md) describes the integration.
  The smoke test drives the whole agent lifecycle - route, call, report - from
  the host against the published `127.0.0.1:18080` and `127.0.0.1:14000` ports.
- The **agent on the compose network**: the agent runs in the compose network
  and reaches the deployment through the internal service addresses
  (`http://quota-controller:8080` and `http://litellm:4000`). A container
  service name does not resolve on the host, so this path needs a client inside
  the network: the run starts a one-shot container that carries the same agent
  client (`deploy/e2e/agentprobe`) and drives the same lifecycle there.

Both paths run the same contract, so both are worth the same assertions: the
route names the catalogue alias, the proxy answers, the report is accepted and
the decision is on record.

The compose-network path does not widen the deployment: the agent container
publishes no port, and the deployment under test still consists of the
controller, the proxy and the provider double.

## Running it

```sh
deploy/e2e/run-e2e.sh          # build, run, tear down
deploy/e2e/run-e2e.sh --keep   # leave the deployment running for inspection
```

The run needs Go, Docker Engine **28.0.0 or newer** (the same requirement as the
deployment itself, [docs/deployment.md](./deployment.md)), `flock` (the runner
serializes the runs with it) and a Docker Compose
plugin that understands the `!override` and `!reset` tags of
`deploy/e2e/compose.e2e.yaml`. The run is verified with Compose **v5.6.0**;
`!reset` alone needs v2.24.0 or newer. An older plugin fails to parse the
override file, and the script says so before it starts anything.

The run writes the container logs to
`build/diagnostics/e2e-smoke-<timestamp>.log` and prints the path.

One run at a time: the compose project, the published ports and the state
directory are shared by every checkout on the machine - and by every user of
one Docker daemon - so the runner takes a machine-wide lock
(`/tmp/quota-router-e2e.lock`, overridable with `QUOTA_ROUTER_E2E_LOCK`) and
refuses a second run instead of letting it tear down the deployment of the
first one.

Every run recreates the deployment's containers, even the ones whose image did
not change. The proxy keeps its own connections to the provider double, and a
double that was recreated under it leaves those connections pointing at a
container that is gone, so the proxy hangs instead of answering.

The scenarios live in `deploy/e2e` behind the `e2e` build tag - the ordered
lifecycle, written as the phases of the run, in `e2e_test.go`, the scenarios in
the files named after their responsibility (`routing_scenarios_test.go`,
`provider_scenarios_test.go`, `callback_scenarios_test.go`,
`network_scenarios_test.go`, `accounting_test.go`) and the shared helpers in
`helpers_test.go`. The ordinary `go test ./...` run does not need Docker and
does not run them:

```sh
go test -tags e2e -count=1 ./deploy/e2e/
```

The test reads the endpoints and the compose project from the environment
(`E2E_CONTROLLER_URL`, `E2E_PROXY_URL`, `E2E_TOKEN`, `E2E_PROXY_KEY`,
`E2E_COMPOSE_PROJECT`), which `run-e2e.sh` sets.

## Verifying the deployment you configured

The deterministic run above proves that the deployment fits together. The same
verification against the deployment you actually configured - your provider,
your credentials, your catalogue - is a second, separate mode:

```sh
QUOTA_ROUTER_LIVE_TOKEN=... QUOTA_ROUTER_LIVE_PROXY_KEY=... \
  deploy/e2e/verify-live.sh
```

It asks the controller for one route, calls the proxy once with the alias that
route returned, reports one usage attempt with the decision and request ids,
and checks that the decision is on record. The controller's status is read and
printed, so the run also shows what the deployment currently believes about
each provider.

What it does **not** do is change the deployment's configuration or its
container lifecycle: it starts no container, stops no container, rewrites no
configuration and restarts nothing. The deployment keeps serving exactly as it
did. What the run does leave behind is one routing decision and one usage row,
the same rows a working agent produces, and they stay in the database. The
session the route pins
is one the run made up, and its pin is deleted again at the end of the run, so
the run leaves no session behind either - and the deletion is registered as a
cleanup before the route is even asked for, so a run that fails later (a proxy
that answers an error, a timeout) releases the pin too, and so does a route
whose answer never arrives: the controller can create the pin and lose the
reply on the way back. Releasing a session that has no pin is safe, so that
cleanup can always run. The run never uses a
session of the operator's own: a route renews or replaces the pin of the
session it names, so a session of the operator's would not come back the way
it was.

Every request the live mode makes on its own - the status read, the decision
history and the session release - carries a deadline, so a deployment that
accepts the connection and then stalls fails the run instead of hanging it.

What it does do is spend the provider's quota: the proxy call is a real model
call. The mode is therefore off by default and only the script turns it on, so
an ordinary smoke run never reaches a real provider. The deterministic runner
sets `QUOTA_ROUTER_LIVE=0` for its own run, so an exported variable in the
shell cannot turn an ordinary smoke run into a real one.

| Variable | What it is | Default |
|---|---|---|
| `QUOTA_ROUTER_LIVE_TOKEN` | the deployment's controller token (`QUOTA_ROUTER_AUTH__TOKEN`) | required - the controller has no unauthenticated mode |
| `QUOTA_ROUTER_LIVE_PROXY_KEY` | the proxy's master key | empty, if the proxy has none |
| `QUOTA_ROUTER_LIVE_URL` | the controller's base URL | `http://127.0.0.1:8080` |
| `QUOTA_ROUTER_LIVE_PROXY_URL` | the proxy's base URL | `http://127.0.0.1:4000` |
| `QUOTA_ROUTER_LIVE_TASK_CLASS` | the task class the routing request names | `routine` |
| `QUOTA_ROUTER_LIVE_PROMPT` | the prompt the model call carries | `ping` |
| `QUOTA_ROUTER_LIVE_OVERRIDE_ALIAS` | the routing alias the run asks for, for a deployment in `manual` mode | empty - the run asks for a policy route instead |
| `QUOTA_ROUTER_LIVE_OVERRIDE_PROVIDER` | the provider that serves that alias | empty - the catalogue maps the alias to exactly one provider |

The two override variables exist because a deployment in the shipped `manual`
mode makes no automatic selection: a route comes only from an explicit
per-request override. A deployment in `shadow` or `active` mode needs
neither - it answers a policy route on its own. The alias the Controller
returns is used unchanged in either case, and the run fails when the returned
route does not answer the request: a route that names the underlying model id
instead of the routing alias, or one that answers with the right alias under
another provider, cannot pass unnoticed.

The defaults are the ports the production compose file publishes
([docs/deployment.md](./deployment.md)), so on the host deployment the script
needs nothing but the two credentials.

The run stops at the first step that fails, and the step that failed is named:
a routing decision that cannot be acquired, an alias the proxy does not serve
(the proxy resolves by model name, so every alias needs an entry of its own
there), a usage report the controller does not accept, a decision
that is not on record. Nothing is printed that could carry a credential or a
prompt.

A rejected alias is explained rather than reported as a bare status code: the
proxy resolves requests by model name, so it needs an entry of its own for
every alias the catalogue names. The shipped `deploy/litellm-config.yaml`
serves the aliases of the shipped catalogue; an operator who names other
aliases adds an entry per alias
([docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md)).

The scenarios live in `deploy/e2e/live_test.go` behind the same `e2e` build
tag, so `go test ./...` does not run them and no Docker is needed for the
ordinary test run.

## What it does not cover

- It proves nothing about a real provider: the double answers deterministically,
  so a subscription, a provider key and the provider's own quota semantics are
  out of scope. The provider contract has its own gate
  ([docs/minimax-api-verification.md](./minimax-api-verification.md)) and the
  proxy's provider compatibility has
  [docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md).
  The live mode makes one real call, so it shows that the configured deployment
  reaches its provider; it does not turn into a provider compatibility test.
- It does not replace the unit tests: those cover the routing and quota logic
  in isolation, and this run only shows that the deployed pieces fit together.
- It does not measure performance. The resource limits in
  [docs/deployment.md](./deployment.md) were measured separately.
- The live mode does not repeat the scenarios: the quota and provider failure
  states, the controller outage, the restart and the network boundary need a
  deployment the test may reshape, and the configured deployment is not one.
  They stay in the deterministic run.
