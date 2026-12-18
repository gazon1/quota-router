# Agent integration: decide, then dispatch

Issues: [gazon1/quota-router#20](https://github.com/gazon1/quota-router/issues/20),
[#275](https://github.com/gazon1/quota-router/issues/275)
Code: [internal/agent](../internal/agent/agent.go),
[cmd/quota-inject](../cmd/quota-inject/main.go)

This is the agent-side half of the routing contract of the Bifrost path. A
generic OpenAI-compatible client cannot decide anything: it names a model and
sends the request. The **decision injector** asks the controller for one
request-scoped decision, reads that decision back, and hands the request to the
gateway with the identity of the decision and the virtual key of the
deployment.

Three hops, one request:

```
client ──POST /v1/routing/select──▶ controller   (metadata only)
injector ──GET  /v1/alias/decisions/{id}──▶ controller
client ──POST /v1/chat/completions────▶ gateway    (prompt, stream, x-qr-did, x-qr-sid, x-bf-vk)
```

The prompt, the conversation and the stream never reach the controller. The
controller is a decision point, never a data path.

## The injector is a transport adapter and nothing else

The injector has no selector, no quota knowledge, no key pool and no fallback:

| It does | It does not |
|---|---|
| ask the controller for one decision of a request | choose a model |
| read that decision back and learn the deployment identity | know a quota or a budget |
| put the decision id, the session id and the virtual key on the request | hold a credential of a provider |
| forward the answer of the gateway | retry a dispatch or repair a failure |

Everything it does not decide, the controller decides, and everything it does
not enforce, the gateway enforces. A request that cannot carry a decision of
the controller never reaches a provider: the injector refuses it before the
gateway sees it.

## The decision of the request

The injector asks the controller with the versioned route request of
[docs/routing-request.md](./routing-request.md) — `version`, `session_id`,
`capabilities`, and the explicit route the client named:

```json
{"version":1,"session_id":"s-1","capabilities":{"tool_calling":true},
 "override":{"model_alias":"fast"}}
```

The body is a closed field set on the controller side, so a request carrying
`messages` or a transcript is rejected with `400 invalid_request` rather than
having the content quietly dropped. The prompt never leaves the client.

The answer names the decision:

```json
{"decision":{"decision_id":"dec-…","selected_alias":"fast","selected_provider":"commandcode"}}
```

The injector then reads the decision back, because the deployment identity is
what the gateway resolves the model by, and the injector has no registry of its
own that could answer it:

```sh
curl -fsS "http://127.0.0.1:8080/v1/alias/decisions/dec-…?session_id=s-1" \
  -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN"
```

```json
{"document_version":1,"chosen_deployment":"commandcode-account-a/stealth/glyph-cluster:free",
 "decision_id":"dec-…","session_id":"s-1"}
```

The readback is bound to the session: a decision of another session is not
found, so a foreign decision can never be dispatched.

The document carries the version of its schema, and the injector understands
one version of it: a document of another version describes fields whose
meaning may have changed, so it is refused before the request for the gateway
is built.

The capabilities the injector asks the controller for are the ones the client
described. The `stream` of a request is a boolean or it is absent, and a
value of another shape is refused before the controller is asked: a request
that asks for a stream the injector could not read is a request whose
requirements the controller could not be told about.

## The headers of the dispatch

The request the client sent is handed to the gateway with three headers:

| Header | Carries | Who reads it |
|---|---|---|
| `x-qr-did` | the decision id of the request | the plugin of the gateway |
| `x-qr-sid` | the session the decision belongs to | the plugin of the gateway |
| `x-bf-vk` | the virtual key of the deployment | the gateway itself |

The model of the request is replaced by the deployment identity of the
decision, so the gateway resolves the provider instance and the model of the
decision and nothing else.

A client may name its own session with `x-qr-session`. The injector reads it,
uses it as the session of the request and never forwards it: the session of a
decision is the identity of the request, not a header of the provider.

## What the gateway enforces

The plugin of the gateway is the second half of the contract, and it is
strict:

1. the decision is read back from the controller and checked against the
   session of the request;
2. the decision is **consumed** — one decision, one dispatch. A decision that
   was consumed, that belongs to another session or that is too old is refused
   before the provider is called;
3. the attempt is **admitted** against the daily request budget of the
   provider;
4. the attempt is armed in the durable spool, so a crash of the gateway cannot
   lose the accounting of a request that was dispatched.

Every step of that chain fails closed: a missing, stale, foreign or consumed
decision, a controller that answers `409` or `5xx`, and a cancelled request
all end with **zero provider calls**. There is no path around the decision in
the managed deployment.

## The usage of the attempt

The usage of a managed dispatch is written by the **gateway**, not by the
client: the plugin writes the record into the durable outbox of the gateway
and the outbox delivers it to `POST /v1/usage` of the controller. The record
is idempotent on `(request_id, attempt)`, so a redelivery writes nothing.

There is no second writer. A client that reports its own usage as well would
write a second row for the same attempt, so the managed path has exactly one
channel.

## Using the injector

### The command

```sh
go build ./cmd/quota-inject

QUOTA_ROUTER_AUTH__TOKEN=… BIFROST_VIRTUAL_KEY=… \
  ./quota-inject -config deploy/injector.example.yaml
```

The configuration file names the addresses of the deployment and the session of
the injector; the credentials are read from the environment, so the file holds
no secret. The example is [deploy/injector.example.yaml](../deploy/injector.example.yaml).

The injector answers on the loopback of the host and on nothing else. The
default is `127.0.0.1:8082`, and the value of `listen` is checked before the
listener is opened: the host of the address must be the literal of a
loopback IP (`127.0.0.1` or `::1`), and any other address — `0.0.0.0`, a LAN
address, an empty host or a hostname — is refused and the injector does not
start.

The rule is not a recommendation. The injector holds the token of the
controller and the virtual key of the gateway, it asks the controller for a
decision on its own, and it dispatches with the credentials of the
deployment. A client that reaches it from the network would spend the quota
of the deployment without presenting a credential of its own, so the
injector is a local sidecar: a client that reaches it reaches it from the
same host.

### The client

A generic client talks to the injector instead of to the gateway:

```sh
curl -fsS http://127.0.0.1:8082/v1/chat/completions \
  -H 'content-type: application/json' \
  -d '{"model":"fast","messages":[{"role":"user","content":"ping"}]}'
```

The `model` of the body is the **alias** the client wants (`fast`), not the
model id of the catalogue. The injector asks the controller for a decision of
that alias, and the controller checks it against the catalogue.

### In Go

```go
injector := &agent.Injector{
    ControllerURL: "http://127.0.0.1:8080",
    Token:         settings.Secret(os.Getenv("QUOTA_ROUTER_AUTH__TOKEN")),
    GatewayURL:    "http://127.0.0.1:8081",
    VirtualKey:    settings.Secret(os.Getenv("BIFROST_VIRTUAL_KEY")),
    SessionID:     "local-injector",
}

req, err := injector.Inject(ctx, body, "s-1")
if err != nil {
    return err // fail closed: nothing was dispatched
}
resp, err := http.DefaultClient.Do(req)
```

`ServeHTTP` is the same thing as an HTTP handler, for a client that speaks
HTTP to the injector.

## When the controller is unavailable

The rule is **fail closed**:

| Condition | Result |
|---|---|
| Connection refused, DNS/TLS failure, `5xx` | `ErrControllerUnavailable` — no route, no call |
| `409` no eligible model | `ErrNoDecision` — a policy answer, never a fallback |
| The decision cannot be read back for this session | refused — no call |
| The caller's context cancelled | the caller's own error, unchanged — never a fallback |

Cancellation is deliberately not an outage. The decision exists to serve *this*
request; if the caller abandoned it, substituting another route would let the
abandoned work continue down a path nobody chose.

There is no manual fallback in the managed path. The injector has no fallback
to fall back to, and the gateway refuses a request without a decision.

## The Codex Router hook

The Codex Router is the other supported producer of a request-scoped decision:
its per-dispatch hook asks the controller for the decision of the request and
hands the identity of that decision to the dispatch
([docs/codex-router-hook.md](./codex-router-hook.md)). The hook is the reference
of the upstream extension point and it is not released yet
([#186](https://github.com/gazon1/quota-router/issues/186)), so the injector is
the supported path for every other client.

Both producers send the same three headers and both are bound by the same
enforcement, so a deployment does not choose between them: it runs the one that
fits its client.

## Testing your integration

[internal/agent/agent_test.go](../internal/agent/agent_test.go) is the contract
test of the injector: a stub controller and a stub gateway, and the properties
this document relies on —

1. the request the gateway receives carries the decision id, the session id
   and the virtual key;
2. the model of that request is the deployment identity of the decision;
3. a controller that refuses, and a decision that cannot be read back, produce
   no call at all;
4. a request without a model is refused.

[internal/agent/controller_integration_test.go](../internal/agent/controller_integration_test.go)
runs the same injector against the **real** controller of the repository: the
decision, its readback and its record are made by the code that ships.

## What is deliberately not here

- **Session affinity and lease lifecycle** — [#19](https://github.com/gazon1/quota-router/issues/19).
  The route request carries a session id, and the HTTP endpoint applies affinity:
  the first decision pins the session and later requests reuse the pin while it
  is still viable. A released session (`POST /v1/sessions/{id}/release`) is
  honoured. See [session-affinity.md](./session-affinity.md).
- **Turn-boundary migration** — [#21](https://github.com/gazon1/quota-router/issues/21).
  Switching models mid-turn is a context rebuild from a checkpoint, not a retry.
- **Prometheus metrics and telemetry** — [#23](https://github.com/gazon1/quota-router/issues/23),
  [#26](https://github.com/gazon1/quota-router/issues/26). The controller's own
  Prometheus endpoint is a separate surface
  ([docs/metrics.md](./metrics.md)); the usage rows are accounting, not a metrics
  source.
