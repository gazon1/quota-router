# Smoke test

Issues: [gazon1/quota-router#274](https://github.com/gazon1/quota-router/issues/274),
[#8](https://github.com/gazon1/quota-router/issues/8)

The deployment is **two containers**: the controller and the Bifrost gateway.
This page says how to check that they work, and what each check proves. It
proves nothing about a real provider: the provider contract has its own gate
([docs/minimax-api-verification.md](./minimax-api-verification.md)).

## The three gates

Each proves a different thing, and none substitutes for another.

| Gate | Command | Needs | Proves |
|---|---|---|---|
| Catalogue parity | `go run ./cmd/bifrost-config --config deploy/bifrost-config.source.yaml --out deploy/bifrost-config.json --check` | nothing: two files on disk | The generated gateway configuration is the projection of the catalogue, so every alias is served with the deployment identity the gateway resolves the model by |
| Deterministic proof | `deploy/bifrost-spike/run-spike.sh` | Docker, no provider key | The deployed pieces fit together: a request without a decision never reaches a provider, a request with one is dispatched and accounted once |
| Real provider | `python3 docs/fixtures/smoke/probe_providers.py` | the operator's provider credentials | The live providers answer the endpoints the adapters read |

The first reads only the catalogue and the generated gateway configuration, and
never reaches the network. CI runs it on every change.

The second is the proof of the managed path. It starts the real controller and
the published gateway image with a provider double in place of a provider, so
the run spends no quota of the operator and needs no credential. The proof of
the whole chain - hook, decision, gateway, provider - is
`deploy/bifrost-e2e/managed-path.py`.

The third is the provider compatibility gate. It drives the live providers and
writes sanitized fixtures:

```sh
MINIMAX_TOKEN_PLAN_KEY=... COMMAND_CODE_API_KEY=... \
  python3 docs/fixtures/smoke/probe_providers.py --out docs/fixtures/smoke
```

The script exits non-zero when a case that must hold regresses, so it doubles
as a gate. Authenticated cases are **skipped**, not failed, when their key is
unset. A paid model is never driven unless the operator opts in with
`QUOTA_ROUTER_ALLOW_PAID_MODELS=1`; the cases that would drive one are recorded
as `SKIPPED`, with the reason, instead of spending the subscription quota.

## Verifying the deployment you configured

A deployment that is already configured is verified without changing its
configuration and without restarting anything:

```sh
curl -fsS http://127.0.0.1:8080/health      # the controller answers
curl -fsS http://127.0.0.1:8081/health      # the gateway answers
curl -fsS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  http://127.0.0.1:8080/v1/status | jq .    # the mode, the quota and the health per provider
```

A dispatch is verified with the **decision injector**, which is the supported
path for every client that is not the Codex Router
([docs/agent-integration.md](./agent-integration.md)):

```sh
QUOTA_ROUTER_AUTH__TOKEN=... BIFROST_VIRTUAL_KEY=... \
  go run ./cmd/quota-inject -config deploy/injector.example.yaml
```

The injector asks the controller for one decision, reads it back and hands the
request to the gateway with the decision id, the session id and the virtual
key. The usage of the attempt is written by the **gateway** through its durable
outbox, so a managed dispatch has exactly one usage writer.

## What the deterministic proof proves

The scenarios run in order, because each one leaves the deployment in the state
the next one expects.

| Scenario | What it asserts |
|---|---|
| A request without a decision is refused | The gateway refuses it before the provider is called: zero provider calls, and the refusal names the missing decision |
| A request with a valid decision is dispatched | The gateway resolves the deployment identity of the decision, the provider is called once, and the usage event of the attempt reaches the controller |
| The decision is consumed once | A replayed decision, a foreign session and a stale decision are refused before the provider is called |
| The attempt is admitted against the budget | An attempt beyond the daily cap of the provider is refused with no provider call |
| The usage event is written once | The outbox of the gateway delivers the event exactly once, and a redelivery writes nothing |
| The spool survives a restart | An event the controller did not accept is still delivered when the controller answers again |
| The network boundary holds | The controller and the gateway answer on the loopback only; the virtual key is required by the gateway |
| No prompt and no key in the logs | Neither the prompt marker nor any test credential appears in the logs of the containers or in the call log of the double |

Every request a scenario makes on its own carries a deadline, so a deployment
that accepts the connection and then stalls fails that scenario instead of
holding the run.

## The provider double

The double answers the provider surface the deployment calls, and it answers it
deterministically. The quota surface the controller polls and the inference
surface the gateway calls are two instances of it:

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

Every upstream request is recorded in the call log of the double **without its
body**: the record proves how many calls happened and with which model, and it
never holds a prompt, a key or a conversation. The model and the path of a
request are untrusted input, so only a model the deployment expects and a path
the double answers are written down; anything else is recorded as `unexpected`
and `other`. An unknown path is refused with a fixed message that repeats no
part of the path back, so the marker cannot travel from the request into the
client logs.

An unusable quota and a stale observation both read as `UNKNOWN` in the quota
state, so the scenarios tell them apart by the provider health behind the
observation: a business error leaves the provider `DEGRADED` with the reason
`RATE_LIMITED`, while a failing quota endpoint leaves it `UNAVAILABLE` with the
reason `PROVIDER_ERROR`.

## What it does not cover

- It proves nothing about a real provider: the double answers deterministically,
  so a subscription, a provider key and the provider's own quota semantics are
  out of scope. The provider contract has its own gate
  ([docs/minimax-api-verification.md](./minimax-api-verification.md)).
- It does not replace the unit tests: those cover the routing and quota logic
  in isolation, and the proof only shows that the deployed pieces fit together.
- It does not measure performance. The resource limits in
  [docs/deployment.md](./deployment.md) were measured separately.
- The Codex Router path is not covered by the deterministic proof of the
  injector: the per-dispatch hook of the upstream release
  ([#186](https://github.com/gazon1/quota-router/issues/186)) is not released,
  so the injector is the supported path for every other client.
- The managed path is **NO-GO for production**. The open gates are in
  [docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md).
