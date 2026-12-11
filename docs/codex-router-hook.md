# The Codex Router per-dispatch decision hook

Issue: [gazon1/quota-router#179](https://github.com/gazon1/quota-router/issues/179)

The Go controller owns route selection, quota, leases and audit. The Codex
Router owns protocol adaptation. A managed request must therefore carry the
decision of the controller that chose its route, and it must carry the
decision of *that* request: never a global latest decision, never a decision
of the session before it.

This page is the contract of the public extension point that carries the
decision across that boundary.

## The upstream extension point

The hook is a public feature of Codex Router, not a patch of it:

- Upstream pull request:
  [duolahypercho/codex-router#1230](https://github.com/duolahypercho/codex-router/pull/1230)
- Upstream documentation of the hook:
  [docs/QUOTA-ROUTER-HOOK.md](https://github.com/duolahypercho/codex-router/blob/main/docs/QUOTA-ROUTER-HOOK.md)

The router reads its hook configuration from the router state directory
(`~/.codex/codex-router/quota-router-hook.json` by default):

~~~json
{
  "version": 1,
  "controllerUrl": "http://127.0.0.1:8080",
  "alias": "commandcode",
  "managedProviders": ["managed-gateway"],
  "unmanagedProviders": ["local-vllm"],
  "tokenEnv": "QUOTA_ROUTER_TOKEN",
  "timeoutMs": 5000
}
~~~

The controller token stays in the environment. The configuration file holds no
credential, and the hook is off until the file exists.

A provider that is in neither list is refused before its dispatch: a typo in
`managedProviders` must not open an unmanaged path for a provider the
controller owns.

## The controller contract

The hook makes two calls per managed dispatch.

### 1. The route request

~~~http
POST /v1/routing/select
Authorization: Bearer <token>
Content-Type: application/json

{
  "version": 1,
  "session_id": "<conversation id of the request>",
  "capabilities": { "streaming": true, "tool_calling": true, "structured_output": false },
  "override": { "model_alias": "commandcode" }
}
~~~

The request carries routing metadata only. The controller rejects a route
request that carries anything else, so a prompt, a transcript or a tool
argument cannot reach the controller through the hook.

The answer is the decision of that request:

~~~json
{
  "decision": {
    "decision_id": "3cf05e5e2b636c5dfa4573f4",
    "selected_alias": "commandcode",
    "selected_provider": "commandcode"
  }
}
~~~

The controller answers `409` when no route can be chosen and `503` when the
decision cannot be persisted. Both are refusals: the hook stops the dispatch.

### 2. The decision readback

~~~http
GET /v1/alias/decisions/3cf05e5e2b636c5dfa4573f4?session_id=<conversation id>
Authorization: Bearer <token>
~~~

~~~json
{
  "version": 3,
  "observed_at": "2026-12-11T08:20:45.974185853Z",
  "max_age_seconds": 90,
  "chosen_deployment": "openai/glyph:free",
  "decision_id": "3cf05e5e2b636c5dfa4573f4",
  "session_id": "<conversation id>"
}
~~~

The readback is bound to the session that asked for the decision. The same
decision id with another session is `404`, so a hook cannot attach the
decision of another session.

The hook refuses the dispatch when the readback answers with another decision
id, another session, the `__no_route__` marker, or a document that is older
than its own freshness bound.

## The transport of the decision

The decision identity travels on the outbound request of the router:

| Header | Value |
|---|---|
| `x-quota-decision-id` | The decision id of this request. |
| `x-quota-conversation-id` | The session id the decision belongs to. |

The router refuses to forward outbound headers whose names look like a
credential, and `session` is one of those words, so the session identity
travels under the name of the conversation it belongs to.

The same identity also travels in the body of the request, where a gateway
that enforces the decision reads it:

| Field | Value |
|---|---|
| `metadata.decision_id` | The decision id of this request. |
| `metadata.session_id` | The session id the decision belongs to. |

The gateway that receives the request resolves the deployment from the
decision the request carries: the alias-slice plugin reads the decision id
and the session id from the request metadata and refuses a request whose
decision names another deployment.

## The single use of a decision

Every dispatch of this path owns its decision: the router asks the controller
for one decision per dispatch, so no decision serves two dispatches. The
gateway therefore refuses a decision that another request already used:

~~~sh
ALIAS_CONSUME_DECISION=1
~~~

The alias-slice plugin resolves the decision and, when the decision can serve
the request, consumes it in the controller before it calls a provider. The
consumption is a row in the controller database whose primary key is the
decision id, so the controller itself refuses the second consumption: exactly
one caller of many wins and the others fail closed before a provider is
called. The record does not live in the memory of a gateway, so a restarted
gateway and another worker or replica of it cannot consume a decision a
second time.

A request the decision does not serve fails closed without consuming the
decision, so it cannot take the decision of another dispatch away. The
consumption is made after the decision was checked against the candidates of
the request, and the decision is only consumed when it can serve the request.

The consumption of a decision that is stale is refused by the controller, and
a stale decision fails closed on its own freshness check in any case.

The session-scoped path of the same plugin keeps its own contract, where one
decision of a session may serve several requests of that session, so the
consumption is off unless the deployment asks for it.

The plugin's own suite runs in CI in the pinned LiteLLM image, because
the routing context of LiteLLM is its own type: the unit tests must pass
against the image the gateway runs, not against a stand-in of it.

### What is still open

The durable single-winner guarantee that
[codex-router-adapter.md](./codex-router-adapter.md) describes is implemented:
the controller keeps a time-bounded consumption record whose primary key is
the decision id, `POST /v1/alias/decisions/{decision_id}/consume` writes it in
one transaction and answers `409` for a decision that was already consumed,
is stale or names no deployment identity (the gateway could not enforce it,
so it is not consumed at all),
and the plugin consumes the decision before it dispatches. The read-only
lookup of `GET /v1/alias/decisions/{decision_id}` stays the contract of the
gateway.

The release of the upstream hook is still open: the hook of this path is
still in the pull request
[duolahypercho/codex-router#1230](https://github.com/duolahypercho/codex-router/pull/1230)
and is not part of a released upstream version. The proof runs against the
pinned fork commit that carries the hook, so the integration is proven but
not released: the production rollout of this path waits for the upstream
release, and the pinned commit is replaced by a released tag or commit then.

## What is proved here

| Proof | What it proves | Where |
|---|---|---|
| The controller answers the two calls of the hook, binds the decision to its session and refuses a route request that carries content | The contract of the controller side | [internal/server/codex_router_hook_test.go](../internal/server/codex_router_hook_test.go) |
| The transport proof | The decision identity travels on the outbound request, one decision per dispatch, concurrent dispatches and concurrent turns of one session keep their own decisions, a refused decision stops the dispatch before the upstream | [deploy/codex-router-hook](../deploy/codex-router-hook) |
| The gateway proof | The real gateway resolves the deployment the decision names, and a substituted decision, a foreign session or a replayed decision is refused before the provider is called | [deploy/litellm-alias-slice/e2e/codex_router_hook_test.go](../deploy/litellm-alias-slice/e2e/codex_router_hook_test.go) |

The transport proof is not a proof of the gateway. Its upstream plays the
role of the gateway and reads the decision from the request; only the gateway
proof runs the real alias-slice plugin on the pinned LiteLLM image.

The evidence of that run is recorded in
[fixtures/codex-router/hook-e2e-report.json](./fixtures/codex-router/hook-e2e-report.json).
CI writes the report of its own run, checks it against the committed fixture
and keeps it as a job artifact; it never rewrites the fixture. The fixture is
regenerated with:

~~~sh
QUOTA_ROUTER_HOOK_REPORT=docs/fixtures/codex-router/hook-e2e-report.json \
CODEX_ROUTER_SRC=/path/to/codex-router \
go test ./deploy/codex-router-hook/ -count=1
~~~

## The release gate

Production must not depend on a fork-only patch. The hook is production
ready when it is part of a released Codex Router version, and the dynamic
end-to-end proof runs against that release without a local patch.

Until then the proof runs against the router revision that carries the hook
(`CODEX_ROUTER_SRC`), and the reference patch of
[#168](https://github.com/gazon1/quota-router/issues/168) stays a spike, not a
deployment.

## The checked router revision

The proof runs against one pinned Codex Router commit:

~~~text
c2b371388acb9d77850087407863bde19254a427
~~~

CI checks that commit out by its sha, so the run is reproducible from the sha
of the pull request alone, and it fails when the checkout does not carry the
hook. The sha is changed on purpose when the upstream contract changes and
is replaced by a released upstream tag once the hook ships there.
