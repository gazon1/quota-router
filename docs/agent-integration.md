# Agent integration: route, call, report

Issue: [gazon1/quota-router#20](https://github.com/gazon1/quota-router/issues/20)
Code: [internal/agent](../internal/agent/agent.go)

This is the agent-side half of the routing contract. The agent asks the
controller which model to use, calls **LiteLLM directly** with the alias it got
back, and reports what happened. The controller is a decision point, never a data
path.

Three hops, one request:

```
agent ──POST /v1/route (metadata only)──▶ controller
agent ──POST /v1/chat/completions──────▶ LiteLLM  (prompt, stream)
agent ──POST /v1/usage────────────────▶ controller (tokens, outcome)
```

The prompt, the conversation and the stream never reach the controller. Neither
does the controller proxy the model call: if it is down, the agent's stream is
unaffected — only new routing decisions stop.

## What the agent sends to the controller

Only the versioned route request of
[docs/routing-request.md](./routing-request.md): `version`, `session_id`,
`capabilities`, and optionally `task_class`, `preference`, `override`. The body
is a closed field set on the controller side, so a request carrying `messages` or
a transcript is rejected with `400 invalid_request` rather than having the
content quietly dropped.

The client mints a **request id** and sends it as `X-Request-Id` on the route
call, so the decision the controller persists is joined to the agent's own log
line even before a decision id exists.

## The three-correlation-ids rule

| Id | Minted by | Travels as |
|---|---|---|
| `request_id` | agent, once per request | `X-Request-Id` on `/v1/route`, then `request_id` in the usage report |
| `decision_id` | controller, in the route response | `decision_id` in the usage report |
| `attempt` | agent, 1-based per request | `attempt` in the usage report |

The proxy hop is **not** correlated by `X-Request-Id`. Measured on the pinned
`v1.110.0` image: a client-supplied `X-Request-Id` is neither echoed in the
response nor forwarded upstream, and LiteLLM mints its own
`x-litellm-call-id` per call. `ProxyRequest` still sets the header (it is
harmless and some gateways honour it), but do not rely on it to join a proxy
call to a report. Join on `request_id` + `attempt`, which the agent controls on
both ends, and read `x-litellm-call-id` from the proxy response if a call id is
needed in the agent's own logs.

The proxy hop also carries `X-Quota-Router-Self-Reported: <secret>`. It tells the
usage shim that this client reports the attempt itself, so the proxy-origin
channel of [docs/request-usage.md](./request-usage.md) keeps silent for it: a
row of the proxy's own would be a second row for one attempt.

The header carries a **credential, not a flag**. The proxy trusts it only when
it names the secret the deployment configured in
`QUOTA_ROUTER_SELF_REPORTED_SECRET`, so a client that does not know the secret
cannot silence the proxy's accounting — and a client that forges the header is
still counted. Set `Client.SelfReportedSecret` to the same value the proxy
holds:

```go
client := agent.Client{
    ControllerURL:      "http://127.0.0.1:8080",
    ProxyURL:           "http://127.0.0.1:4000",
    Token:              settings.Secret(controllerToken),
    ProxyKey:           settings.Secret(proxyKey),
    SelfReportedSecret: settings.Secret(selfReportedSecret),
}
```

An empty `SelfReportedSecret` sends no header at all: the proxy then accounts
the attempt like any other one, and the attempt is on record twice — once by
the agent's own channel and once by the proxy-origin channel. That is the
safe direction to fail in, so an empty secret is not an error.

`request_id` is what makes a usage report idempotent: `(request_id, attempt)` is
unique in the usage store, so a redelivery writes nothing and a retry is a new
attempt rather than a duplicate. `decision_id` is what joins the attempt to the
routing decision that chose the model; the usage row references the decision, it
does not copy it.

A retry after a failed attempt is **attempt 2**: the failed attempt keeps its own
outcome and counts, and the successful one keeps its own. No row copies another's
token counts.

## The model call

```go
req, _ := client.ProxyRequest(ctx, routed, body)   // "model" replaced with routed.Alias
resp, _ := http.DefaultClient.Do(req)              // or read the SSE body yourself
```

The alias must be the alias the controller returned, not one the caller decided
on: `ProxyRequest` overwrites `model` with it so a caller cannot drift. The
stream is read by the agent — the controller is not a hop in it.

`ProxyRequest` also merges `metadata.decision_id` and `metadata.session_id` into
the proxy body from the verified `Routed` value. Those two keys are the
request-scoped handoff the alias-slice plugin uses; existing metadata is kept,
and a manual route carries neither key because it has no controller decision.

The body must be a JSON **object**. Anything else — `null`, `[]`, a bare string
or number, an empty body, malformed JSON — is an ordinary error; `null` in
particular unmarshals into a nil map without complaint, so the check is explicit
rather than relying on the decoder.

A decision whose `selected_alias` arrives with no `selected_provider` is rejected
at `Route`: the provider is required by the usage report and cannot be derived
from an alias, so failing there says what is wrong instead of deferring it to a
report that cannot be sent.

Non-streaming callers can use `Client.Chat`, which performs the call and maps the
response to an outcome: `SUCCESS` for a 2xx, `FAILED_BEFORE_FIRST_TOKEN`
otherwise. A complete response cannot be a partial stream, so those are the only
two outcomes that path reports.

A response that stops before its end is the third case, and it is not a
`FAILED_BEFORE_FIRST_TOKEN`: the provider answered, so the attempt is
`PARTIAL_STREAM` with the stream state `interrupted`. The reply also knows that
nothing was streamed, so `Reply.Attempt` fills the state in as `not_streamed`
rather than leaving it empty; an empty state stays reserved for reporters that
really do not know it.

A streaming caller finishes the stream and reports its own outcome:

| What happened | Outcome |
|---|---|
| stream completed | `SUCCESS` |
| nothing arrived | `FAILED_BEFORE_FIRST_TOKEN` |
| some output, then it stopped | `PARTIAL_STREAM` |
| caller walked away | `CANCELLED` |

A cancelled stream yields **no** `usage` object. That is a missing count, not
zero: leave `InputTokens`/`OutputTokens` nil. Each count names the channel that
produced it: `proxy_reported` for a count the proxy returned, `agent_reported`
for a count the agent itself observed, `estimated` for a count this
installation derived. The two are never promoted into each other, and a count
without a provenance is refused — see
[docs/request-telemetry.md](./request-telemetry.md).

The agent's `Attempt` carries that per count: `Provenance` names the channel of
the whole attempt, and `InputProvenance` / `OutputProvenance` name the channel
of one count each. A count's own value wins; the common one is the fallback, so
a reporter that cannot tell the two apart names one channel and stays simple,
while one that can — a provider count beside a locally counted one — names
both.

## The two usage channels

An attempt reaches the usage store on one of two channels, and a deployment
that runs both has to decide which one counts.

| Channel | Who writes the row | How it is opened |
|---|---|---|
| **agent-origin** | the client itself, with `POST /v1/usage` | always available; the client reports what it did |
| **proxy-origin** | the proxy's callback shim, `deploy/custom_callbacks.py` | closed by default; opened by naming the served aliases in `QUOTA_ROUTER_PROXY_ORIGIN` |

Both are described in
[docs/request-usage.md](./request-usage.md#the-proxy-origin-channel). The short
version: the agent-origin row names the decision that routed the attempt, and
the proxy-origin row cannot — the proxy never saw the routing decision, so it
reports the attempt under the proxy's own call id, with attempt 1 and no
decision.

The Go agent in `internal/agent` sends only the routing handoff in
`metadata` — `ProxyRequest` rewrites `model`, adds `decision_id` and
`session_id`, and keeps any caller metadata it was given. It reports its own
attempts, so it is an agent-origin client. Whether the proxy also writes a row
for it depends on the proxy-origin channel and on the self-reported secret.

### What the agent's attempt is on record as

| Proxy-origin channel | `Client.SelfReportedSecret` | Rows for the agent's attempt |
|---|---|---|
| closed | unset | **one** — the agent's own row |
| closed | set | **one** — the agent's own row; the channel is closed, so the header has nothing to silence |
| open | unset | **two** — the agent's row and a proxy-origin row; the attempt is on record twice |
| open | set to the deployment's secret | **one** — the agent's own row; the proxy stays silent for that request |
| open | set to another value | **two** — a forged header is not a promise, so the proxy counts the request like any other |

The double row is the safe direction to fail in, which is why an empty secret
is not an error: it costs a duplicate, not a missing attempt. A deployment that
opens the proxy-origin channel **and** runs the Go agent sets the same secret
on both sides.

MCode is the other half of this table: it cannot report usage at all, so with
the proxy-origin channel closed its attempts are missing from the accounting
altogether. That is the reason the channel exists — the launcher, not the
proxy, is what accounts for an MCode run.

## When the controller is unavailable

The rule is **fail closed, with one explicit and auditable exception**:

| Condition | Result |
|---|---|
| Connection refused, DNS/TLS failure, `5xx` | `ErrControllerUnavailable` — **no route, no call**, unless `Manual` is configured |
| Caller's context cancelled or deadline exceeded | the caller's own error, unchanged — **never** a manual route |
| `409` no eligible model | `ErrNoRoute` — never replaced by the manual route |
| `400` invalid request, `401` bad token | surfaced as an error — a bug or a misconfiguration, not an outage |

Cancellation is deliberately not an outage. The route exists to serve *this*
request; if the caller abandoned it, substituting a manual route would let the
abandoned work continue down another path. The returned error satisfies
`errors.Is(err, context.Canceled)` / `errors.Is(err, context.DeadlineExceeded)`,
and it does **not** also match `ErrControllerUnavailable`. Note that an
`http.Client` timeout expires the same way, so a client-level `Timeout` below the
controller's own response time surfaces as a deadline, not as a fallback.

The manual route is set by the operator in the agent's configuration, never
invented by the agent at call time:

```go
client.Manual = agent.ManualRoute{Alias: "free-coding", Provider: "commandcode"}
```

When it applies, `Routed.Manual` is true and `Routed.DecisionID` is empty. The
usage report it produces therefore names no decision — and that gap is the audit
trail: a `manual: true` route is a request the router did not choose. An empty
`Manual` (the zero value) fails closed, which is the default.

Manual fallback is **not compatible with alias-slice enforcement**. The plugin
requires `metadata.decision_id` and `metadata.session_id`, and a manual route has
neither. If the alias-slice plugin is enabled on LiteLLM, a manual route is
rejected with no upstream call. Use manual fallback only when that enforcement is
disabled, or obtain a real controller decision before calling the proxy.

Why `409` is not an outage: the controller answered. It said no model is eligible
right now. Falling back there would make the agent overrule the policy that
existed to stop exactly that.

### Three different "manual"s

They are easy to confuse and they are not the same thing:

| | Where it lives | What it means |
|---|---|---|
| **Controller manual mode** | `routing.mode: manual` in the controller's configuration | The controller selects nothing on its own. Every route has to be named by a request. |
| **Per-request override** | `override` in the route request | The request names the route it wants. It is validated and audited by the controller and it works in every mode. A refused override refuses the request — it is never answered with another route. |
| **Agent manual route** | `agent.ManualRoute` in the agent's configuration | The agent's own fallback, used when the controller cannot be reached at all. It is not a controller decision and it is not recorded as one. |

See [routing-modes.md](./routing-modes.md) for the mode contract, the override
rules and the refusal codes.

## End-to-end example

Two containers, as in [docs/deployment.md](./deployment.md): `quota-controller`
on `:8080`, `litellm` on `:4000`.

```go
client := &agent.Client{
    ControllerURL: "http://127.0.0.1:8080",
    ProxyURL:      "http://127.0.0.1:4000",
    Token:         config.Secret(os.Getenv("QUOTA_ROUTER_AUTH__TOKEN")),
    ProxyKey:      config.Secret(os.Getenv("LITELLM_MASTER_KEY")),
    Manual:        agent.ManualRoute{Alias: "free-coding", Provider: "commandcode"},
}

routed, err := client.Route(ctx, routing.RouteRequest{
    Version:      routing.RouteRequestVersionV1,
    SessionID:    sessionID,
    Capabilities: &routing.RequiredCapabilities{ToolCalling: true},
    TaskClass:    routing.TaskCoding,
})
if err != nil {
    return err // fail closed: there is nothing to call
}

reply, err := client.Chat(ctx, routed, body)
if err != nil {
    return err // nothing reached the model; no usage row to report
}
// Use reply.Body (the proxy's response) at the exact alias in routed.Alias.

// Reporting is best-effort: the response is already delivered. Retry it if you
// want the row; the endpoint is idempotent on (request_id, attempt).
_ = client.Report(ctx, routed, reply.Attempt(1))
```

### A failed call is an attempt too

`Chat` returns the error and nothing else. When the failed call must also be
reported — a timeout after the request was dispatched, for example — use
`ChatAttempt`, which returns the attempt to report next to the error:

```go
reply, attempt, err := client.ChatAttempt(ctx, routed, body)
if err != nil {
    // attempt says how far the call got:
    //   FAILED_BEFORE_FIRST_TOKEN — the request never left the agent
    //   AMBIGUOUS                  — it did, and nothing says whether the
    //                                provider served it
    //   PARTIAL_STREAM             — the provider answered, but the answer
    //                                stopped before its end
    //   CANCELLED                  — the caller abandoned it
    //
    // A failed report never replaces the proxy error: ReportAttempt returns
    // both, so the caller learns why the call failed and that the telemetry
    // did not land.
    return client.ReportAttempt(ctx, routed, attempt, err)
}
_ = client.Report(ctx, routed, reply.Attempt(1))
```

The attempt carries no attempt number: only the caller knows which attempt of
the request this is.

A provider that **answers with an error status** is a failed attempt with a
known reason. The status alone decides the class — the provider's own message
is never read and never reported, because a class is what an operator
aggregates on and a message is where a credential would end up:

| Status | `ErrorClass` |
|---|---|
| `429` | `rate_limited` |
| `401`, `403` | `auth` |
| `408` | `timeout` |
| `5xx` | `provider_error` |
| other `4xx` | `invalid_request` |
| other | `unknown` |

The **outcome** does not change: a complete response cannot end in a partial
stream, so a refused call stays `FAILED_BEFORE_FIRST_TOKEN`. The class is what
tells apart a provider that refused from one that failed.

The exchange on the wire, controller first:

```sh
curl -fsS -X POST http://127.0.0.1:8080/v1/route \
  -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  -H "X-Request-Id: 4c1f…" \
  -d '{"version":1,"session_id":"s-1","capabilities":{"tool_calling":true},"task_class":"coding"}'
```

```json
{"decision":{"request":{"version":1,"session_id":"s-1","capabilities":{"tool_calling":true},"task_class":"coding"},
 "selected_alias":"free-coding","selected_provider":"commandcode","decision_id":"dec-…",
 "policy_version":"routing.v1","reasons":["…"],"override_requested":false,"override_applied":false}}
```

then the proxy with that alias, then:

```sh
curl -fsS -X POST http://127.0.0.1:8080/v1/usage \
  -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  -d '{"request_id":"4c1f…","attempt":1,"provider":"commandcode","model":"free-coding",
       "task_class":"coding","route_source":"controller",
       "input_tokens":1200,"input_provenance":"proxy_reported",
       "output_tokens":34,"output_provenance":"proxy_reported",
       "source":"agent.usage_report","outcome":"SUCCESS","latency_ms":1900,
       "decision_id":"dec-…"}'
```

`model` is the routing alias, not the provider's model id: it is what the agent
knows and what the decision names, so the row joins the decision without the
agent having to resolve the alias to `commandcode/stealth/glyph-cluster:free`.

## Timeouts and reporting after a transport failure

`Client.HTTP` is the caller's transport; when nil, one shared client with a 60s
timeout is used. A streaming agent should set its own `HTTP` and budget beyond the
longest stream it expects, since a non-streaming completion on a large model can
easily outlive a short cap — and that cap expiring reads as a deadline (no
fallback), not as an outage.

A `Report` that fails on transport is ambiguous: the row may or may not have been
stored. Redelivery is safe because `(request_id, attempt)` deduplicates, so retry
with the same ids rather than minting new ones — a fresh `request_id` would store
a second row for the same attempt.

The same is true of the *call* that failed. A timeout after the request was
dispatched is reported as `AMBIGUOUS`: the provider may well have served it, and
the failure says nothing about that. A failure before the request was written
never reached the provider and is reported as `FAILED_BEFORE_FIRST_TOKEN`.

The line between the two is drawn where the bytes went: once the request line
and the headers are on the wire, the provider has seen the request and may
have acted on it, so a failure from then on is `AMBIGUOUS` — including a
request whose body never arrived.

A response that *arrived* and then broke is not that case. The provider
answered, so nothing is unknown about whether the request was served, and the
attempt is `PARTIAL_STREAM` with the stream state `interrupted`: what is
missing is the rest of the body. `AMBIGUOUS` keeps its one meaning — the
attempt may or may not have been served.

What stopped the body is a separate question, and the attempt answers it:

| What stopped the body | Outcome | `error_class` |
|---|---|---|
| the provider's connection broke | `PARTIAL_STREAM` | `network` |
| the caller cancelled the call | `CANCELLED` | absent |
| the caller's deadline expired | `PARTIAL_STREAM` | `timeout` |
| the response was too big to keep | `FAILED_BEFORE_FIRST_TOKEN` | `unknown` |

A cancelled call is not an interrupted response: the caller stopped it, so no
failure class applies. A response this client refuses to read is not an
interrupted upstream response either — the provider answered, the attempt
produced no output, and the refusal is ours, so it carries no class of its own.
The client stopped reading at its own limit, so whether the upstream response
ended is unknown.

## Testing your integration

[agent_test.go](../internal/agent/agent_test.go) is the contract test: a real
controller with a real SQLite store, a stub proxy, and the properties this
document relies on —

1. the decision the agent used is the decision the controller persisted;
2. the proxy is called with the returned alias, and no prompt content ever
   reaches the controller;
3. the usage row joins both ids, keeps the reported counts and provenance, and a
   repeated report does not double-count;
4. a controller outage fails closed, or uses the manual route visibly — while a
   `409` does not fall back at all;
5. a cancelled or expired caller never falls back, and a non-object chat body is
   an error rather than a panic.

It is worth copying this shape for any non-Go agent: a fake proxy, a real
controller, and an assertion that the bytes reaching the controller contain no
prompt.

### Verified against the pinned image

The usage field names above are not taken from the OpenAI spec. They were
measured on `ghcr.io/berriai/litellm:v1.110.0` (digest `4295b06…`) with an
OpenAI-shaped upstream behind it, and the captured response bodies live in
[internal/agent/testdata](../internal/agent/testdata) where the Go tests parse
them. `deploy/interop/run-interop.sh` reproduces the capture: it starts the
pinned image, asserts it reports version `1.110.0`, drives a non-streaming call
and an SSE call with `stream_options.include_usage`, and fails if
`usage.prompt_tokens` / `usage.completion_tokens` are absent or renamed.

Two measured behaviours worth knowing:

- Usage arrives in a non-streaming response as `usage.prompt_tokens` /
  `usage.completion_tokens`, and in a stream on a **final chunk with an empty
  `choices` array** — so a stream reader must keep reading after `finish_reason`
  to find it. Without `include_usage` there is no usage chunk at all.
- What this proves is LiteLLM's serialization, since the upstream is local. A
  real provider's *numbers* are its own; this check says nothing about them.


## A client that is not this agent: MiniMax Code

MiniMax Code (MCode) is the client an operator actually runs, and it is not a
Go program: it cannot speak the controller's route request and it cannot report
usage. Issue [#122](https://github.com/gazon1/quota-router/issues/122) therefore
adds a **launcher**, not a client library:
[deploy/mcode/run-mcode-route.sh](../deploy/mcode/run-mcode-route.sh).

The launcher is a POSIX shell script that does four things and stops:

1. asks the controller for one route (`POST /v1/route`), with the session id,
   the capabilities the run needs and the task class;
2. writes an MCode configuration that points MCode at the **LiteLLM proxy** —
   not at the controller — with the alias the controller chose as the model;
3. runs `mcode exec --model custom_provider:litellm/<alias>`, so the model is
   chosen **once per run** and never re-asked;
4. exits with its own codes: `0` MCode's own, `2` a usage or environment
   problem, `3` no route (`409`), `4` the controller unreachable or
   unexpected, `5` an answer that is not a decision.

It fails closed at every step: an unreachable controller, a `409` no-route and
a malformed answer each stop the run before MCode starts. No mid-run switch is
possible, because the model is in the configuration MCode was started with.

**The correlation is possible.** The launcher puts the decision id into the
MCode configuration's `options.headers`, so every request of the run carries an
`x-quota-router-decision-id` header. The proxy's callback shim relays that claim
into the usage row, and the row can be found from the decision
([docs/request-usage.md](./request-usage.md#a-client-may-name-the-decision-that-routed-it)).
The claim is relayed, never checked: the proxy cannot know whether the id is
real, so the trust level is the same as the `decision_id` the Go agent sends in
its request metadata. It is a diagnostic correlation, never evidence that this
decision routed this request, and it feeds no routing or policy judgement
([docs/request-usage.md](./request-usage.md#the-trust-contract-of-a-proxy-origin-decision_id)).

**The accounting is the proxy's.** MCode cannot report usage, so the rows of
its requests come from the proxy-origin channel — the deployment opts into it
by naming the aliases the proxy serves
([docs/request-usage.md](./request-usage.md#the-proxy-origin-channel)).

What the launcher is not: an SDK for MCode's runtime (which is not public), and
not an ACP client (which would add a daemon and a second protocol for one
decision per run). The measurements and the gaps are in
[docs/mcode-byok-verification.md](./mcode-byok-verification.md).

## What is deliberately not here

- **Session affinity and lease lifecycle** — [#19](https://github.com/gazon1/quota-router/issues/19).
  The route request carries a session id, and the HTTP endpoint applies affinity:
  the first decision pins the session and later requests reuse the pin while it
  is still viable. A released session (`POST /v1/sessions/{id}/release`) is
  honoured, and releasing is a request the agent sends itself. See
  [session-affinity.md](./session-affinity.md).
- **Turn-boundary migration** — [#21](https://github.com/gazon1/quota-router/issues/21).
  Switching models mid-turn is a context rebuild from a checkpoint, not a retry,
  and it is the agent's decision.
- **A LiteLLM callback shim** — [#69](https://github.com/gazon1/quota-router/issues/69).
  It exists, as a deployment file (`deploy/custom_callbacks.py`), and it is
  opt-in: per request through the request metadata, and per deployment through
  the proxy-origin channel. The two channels above describe when it writes a
  row and when it stays silent.
- **Prometheus metrics and telemetry** — [#23](https://github.com/gazon1/quota-router/issues/23),
  [#26](https://github.com/gazon1/quota-router/issues/26). The controller's own
  Prometheus endpoint is a separate surface
  ([docs/metrics.md](./metrics.md)); the usage rows are accounting, not a metrics
  source.
