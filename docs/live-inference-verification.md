# Authorized live inference verification — MiniMax Token Plan

Issue: [gazon1/quota-router#111 — [P2] Run authorized live inference verification against MiniMax](https://github.com/gazon1/quota-router/issues/111)
Date of the run: **2026-12-01** (UTC 14:49–14:52)
Result: **PASS** — a real inference call completed against the operator's
MiniMax Token Plan deployment, and the usage report was accepted and
correlated with the routing decision.

This is the operator gate of issue #76 and #111: the same verification the
deterministic smoke run performs against a provider double, executed against
the real MiniMax provider with the operator's own credentials. No provider
double was involved, and no credential, prompt or raw provider payload is
recorded here.

## What was verified

| Acceptance criterion | Result | Evidence |
|---|---|---|
| The operator authorized the configured credentials | PASS | The Token Plan key from the operator's own environment was used; it was never written to the repository, to an issue comment or to a log line. |
| Credentials only through the existing secret mechanism | PASS | The proxy read it from `deploy/.env` (git-ignored, mode 600) as `MINIMAX_TOKEN_PLAN_KEY`; the controller read it from the documented environment variable `QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY`. The controller's configuration file carries no credential. |
| The live check targets MiniMax, not a provider double | PASS | The controller polled `GET https://www.minimax.io/v1/token_plan/remains` and reported `quota AVAILABLE`, `health HEALTHY`; the proxy answered `POST /v1/chat/completions` with `200 OK` for the MiniMax model. |
| The exact alias returned by the Controller is accepted by LiteLLM | PASS | The route returned `minimax/fast`; the proxy served that alias (`200 OK`); the recorded usage row carries `model: "fast"`, the alias and not the model id `minimax/MiniMax-M2.7`. |
| No fallback to the underlying model id masks an alias mismatch | PASS | The proxy resolves strictly by name: an unknown name is answered with `400 invalid_request_error "Invalid model name"`, so a `200` on the alias can only come from the alias entry itself. |
| A real inference call completes without changing the deployment | PASS | One `POST /v1/chat/completions` returned `200 OK` in 1.9 s (203 input tokens, 8 output tokens, proxy-reported). No container was started, stopped or reconfigured by the run; the only state it left behind is one routing decision and one usage row. |
| Usage/outcome reporting succeeds and is correlated | PASS | The usage row carries `decision_id 22aa128312c25af6b457d05b`, `request_id 4bc189c4f31068967a9bebfde163cde3`, `provider minimax`, `model fast`, `outcome SUCCESS`, `route_source controller`. The same decision id is on record in the routing decision history, and the repeated report was accepted as a duplicate. |
| The evidence names the deployment/config revision and outcome | PASS | See [Tested deployment](#tested-deployment) and [The run](#the-run). |
| The deployment was not disrupted | PASS | The run only read the status, asked for one route, called the proxy once and reported one attempt. The temporary session was released again, so the deployment holds no session of the run. |

## Tested deployment

| What | Value |
|---|---|
| Repository revision | `f92e39ee47317755bb31b2928969b533b4989ed7` (2026-12-01T00:10:57+03:00) |
| Controller image | `quota-controller:local`, built from this checkout (`e73788d5f988`, 2026-12-01 17:47 MSK) |
| Proxy image | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` |
| Compose stack | `deploy/compose.yaml` plus a local port override: the host's `8080` and `4000` belong to other services, so this stack published the controller on `127.0.0.1:18080` and the proxy on `127.0.0.1:14000` |
| Controller configuration | The shipped `manual` routing mode, one catalogue entry — `fast` → `minimax/MiniMax-M2.7`, `tasks: [routine]` — and the provider's quota base URL `https://www.minimax.io/v1`. The file carries no credential. |
| Routing mode in effect | `manual` (the shipped safe default; the run named the route per request instead of changing the rollout) |
| Provider credential | MiniMax Token Plan subscription key (`sk-cp-…`), supplied by the operator |
| Model / alias | Routing alias `fast`, served by LiteLLM as `minimax/MiniMax-M2.7` |
| Timestamp | 2026-12-01T14:50:10Z (route) → 2026-12-01T14:50:12Z (usage report) |

The deployment was a fresh, local stack of this repository's compose file: it
is the verification deployment, not a change to any running deployment. The
run itself changed nothing — it started no container, stopped none, rewrote no
configuration and restarted nothing.

## The run

```sh
# The deployment's own credentials; neither is printed.
export QUOTA_ROUTER_LIVE_TOKEN="$(sed -n 's/^QUOTA_ROUTER_AUTH__TOKEN=//p' deploy/.env)"
export QUOTA_ROUTER_LIVE_PROXY_KEY="$(sed -n 's/^LITELLM_MASTER_KEY=//p' deploy/.env)"

QUOTA_ROUTER_LIVE_URL=http://127.0.0.1:18080 \
QUOTA_ROUTER_LIVE_PROXY_URL=http://127.0.0.1:14000 \
QUOTA_ROUTER_LIVE_OVERRIDE_ALIAS=fast \
QUOTA_ROUTER_LIVE_OVERRIDE_PROVIDER=minimax \
  deploy/e2e/verify-live.sh
```

The run's own output, with the parts that carry no credential and no prompt:

```
=== RUN   TestLiveConfiguredDeployment
    live_test.go:159: provider minimax: quota AVAILABLE, health HEALTHY
    live_test.go:215: the controller routed the request to minimax/fast
=== RUN   TestLiveConfiguredDeployment/the_usage_report_is_accepted
=== RUN   TestLiveConfiguredDeployment/the_decision_is_on_record
=== RUN   TestLiveConfiguredDeployment/the_temporary_session_is_released
--- PASS: TestLiveConfiguredDeployment (1.91s)
```

The routing decision on record (`GET /v1/routing/decisions`):

```json
{
  "decision_id": "22aa128312c25af6b457d05b",
  "session_id": "live-smoke-dn9hafpf1m9y",
  "selected_alias": "fast",
  "selected_provider": "minimax",
  "selected_reason_code": "selected_by_override",
  "task_class": "routine"
}
```

The usage row the controller stored, correlated with that decision:

```json
{
  "request_id": "4bc189c4f31068967a9bebfde163cde3",
  "attempt": 1,
  "provider": "minimax",
  "model": "fast",
  "task_class": "routine",
  "route_source": "controller",
  "input_tokens": 203,
  "output_tokens": 8,
  "input_provenance": "proxy_reported",
  "output_provenance": "proxy_reported",
  "outcome": "SUCCESS",
  "latency_ms": 1902,
  "decision_id": "22aa128312c25af6b457d05b"
}
```

## The provider's own view

The controller polls the documented quota surface with the same Token Plan
credential, so the run's effect on the subscription is visible in the
controller's status (`GET /v1/status`):

| Window | Before the run | After the run |
|---|---|---|
| `general-5h` (remaining of 100) | 14 | 13 |
| `general-weekly` (remaining of 100) | 31 | 31 |

The 5-hour window moved by one request: the run reached the real MiniMax
plan and consumed one unit of it. The weekly window did not move at that
scale, which is consistent with the documented window semantics.

## What this run did not cover

- **Streaming and tool calls** were not exercised: the verification makes one
  plain chat completion.
- **The Anthropic-shaped surface** (`/anthropic/v1/messages`) was not
  exercised; the deployment routes the OpenAI-shaped one.
- **Rate limiting (429), timeouts and provider-side failures** were not
  reproduced; they need pressure the verification must not create.
- **The commandcode provider** of the shipped catalogue was not part of the
  route; the run named the MiniMax alias.
- The verification deployment is a scratch stack on the local ports
  `18080`/`14000`; it is not the operator's production deployment, and its
  database holds the one decision and one usage row of this run.

## Reproducing

The verification is off by default and the script is the only thing that
turns it on:

```sh
QUOTA_ROUTER_LIVE_TOKEN=... QUOTA_ROUTER_LIVE_PROXY_KEY=... \
  deploy/e2e/verify-live.sh
```

A deployment in `manual` mode makes no automatic selection, so the run names
the route it wants with `QUOTA_ROUTER_LIVE_OVERRIDE_ALIAS` (and optionally
`QUOTA_ROUTER_LIVE_OVERRIDE_PROVIDER`). A deployment in `shadow` or `active`
mode needs neither: it answers a policy route on its own. The alias the
Controller returns is used unchanged in either case, and the run fails if the
returned route does not answer the request — a different alias, or the right
alias under another provider.

The check is a pure comparison (`routeMismatch` in `deploy/e2e/live_route.go`),
so it is covered by a test that needs neither a deployment nor credentials:
`go test ./deploy/e2e/ -run TestRouteMismatch`.
