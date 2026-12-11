# The Codex Router hook proof

This directory holds the dynamic end-to-end proof of the Codex Router
per-dispatch decision hook ([#179](../../docs/codex-router-hook.md)).

The proof runs three real pieces against each other:

- the Codex Router revision that carries the public hook, started as the
  forwarder process it is in production;
- the Go controller, with its real store and its real HTTP API;
- an upstream that plays the gateway's role: it reads the decision the
  request carries and refuses a request whose decision names another
  deployment.

It proves that one dispatch produces exactly one controller decision, that
the decision identity reaches the upstream request, that concurrent requests
and concurrent turns of one session keep their own decisions, that the
chosen deployment is the one enforced at the upstream, and that a refused
decision stops the dispatch before the upstream is called.

## Running it

The router revision is a checkout, not a patch: the hook is a public
extension point of the router, so the proof runs against a router that
carries it.

~~~sh
git clone --filter=blob:none https://github.com/gazon1/codex-router.git /tmp/codex-router
git -C /tmp/codex-router checkout c2b371388acb9d77850087407863bde19254a427
npm --prefix /tmp/codex-router ci
CODEX_ROUTER_SRC=/tmp/codex-router go test ./deploy/codex-router-hook/ -count=1 -v
~~~

Without `CODEX_ROUTER_SRC` the test skips: the ordinary test run has no
router checkout.

The commit above is the revision that carries the hook while the upstream
pull request
([duolahypercho/codex-router#1230](https://github.com/duolahypercho/codex-router/pull/1230))
is open. Once the hook is part of a released Codex Router version, the
checkout becomes that release and no local patch is needed.

The report of the run is written when `QUOTA_ROUTER_HOOK_REPORT` names a path:

~~~sh
QUOTA_ROUTER_HOOK_REPORT=docs/fixtures/codex-router/hook-e2e-report.json \
CODEX_ROUTER_SRC=/tmp/codex-router \
go test ./deploy/codex-router-hook/ -count=1
~~~

## The gateway proof

This proof shows the decision on the request. It is not a proof of the
gateway: the upstream here plays the gateway's role and reads the decision
itself.

The real gateway is proved in
[../litellm-alias-slice/e2e/codex_router_hook_test.go](../litellm-alias-slice/e2e/codex_router_hook_test.go):
the real router, the real controller and the pinned LiteLLM image with the
alias-slice plugin. It proves that the gateway uses the deployment the
decision names and that a substituted decision, a foreign session and a
replayed decision are refused before the provider is called. The gateway
runs with `ALIAS_CONSUME_DECISION=1`, so the controller records the
consumption of a decision and a decision of one dispatch cannot be used by
another request — not by a replay, not by a restarted gateway and not by a
second gateway process.

~~~sh
CODEX_ROUTER_SRC=/tmp/codex-router \
go test -tags e2e ./deploy/litellm-alias-slice/e2e/ \
  -run TestCodexRouterHookEnforcesTheDecisionAtTheGateway -count=1 -v
~~~

## The hook configuration

`quota-router-hook.example.json` is the configuration the router reads from
its state directory. The token stays in the environment.
