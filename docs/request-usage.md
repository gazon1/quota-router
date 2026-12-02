# Request usage and outcomes

Issue: [gazon1/quota-router#14](https://github.com/gazon1/quota-router/issues/14),
extended by [gazon1/quota-router#23](https://github.com/gazon1/quota-router/issues/23)
Code: [internal/server/usage.go](../internal/server/usage.go),
[internal/store/types.go](../internal/store/types.go),
[internal/store/usage_write.go](../internal/store/usage_write.go)

The controller records what it was told about requests it routed: one row per
**attempt**, with token counts only when a reporter supplied them, and an outcome
that is never guessed.

This is **observational data about this installation**. It is not a replica of a
provider's subscription quota or dashboard counter, and it is not a second
telemetry or routing-history system — request telemetry and routing decisions own
their own records, and this one only references them.

**Never compute remaining subscription quota as provider quota minus locally
accumulated usage.** Reported token counts describe what the provider reported
for one request; they do not prove what that request consumed from a
subscription. Tokenization, reasoning/cache/multimodal accounting and quota
dimensions can all differ.

The event contract itself — every field, the provenance rules, the identity and
deduplication rules, the privacy boundary and the retention — is
[docs/request-telemetry.md](./request-telemetry.md). This document is the wire
form of it.

## Endpoint

`POST /v1/usage`, bearer token from `QUOTA_ROUTER_AUTH__TOKEN`. With no token
configured the route refuses every report (`401`): there is no unauthenticated
mode.

```sh
curl -fsS -X POST http://127.0.0.1:8080/v1/usage \
  -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  -d '{
        "request_id": "req-abc",
        "attempt": 1,
        "provider": "minimax",
        "model": "MiniMax-M2.7",
        "task_class": "coding",
        "route_source": "controller",
        "input_tokens": 1200,
        "input_provenance": "provider_reported",
        "output_tokens": 340,
        "output_provenance": "provider_reported",
        "source": "litellm.callback",
        "outcome": "SUCCESS",
        "stream_state": "not_streamed",
        "ttft_ms": 320,
        "latency_ms": 1900,
        "decision_id": "dec-7"
      }'
```

| Field | Required | Meaning |
|---|---|---|
| `request_id` | no | Stable request identity. Empty means the source supplied none, and duplicates cannot be detected. |
| `attempt` | no | 1-based attempt within the request. Absent or `0` means the first attempt. Retries are separate attempts, not duplicates. |
| `provider` | yes | Provider that served the attempt. |
| `model` | no | Model or configured alias that served the attempt. |
| `task_class` | no | Bounded class of work: `routine`, `coding` or `reasoning`. An unknown value is rejected. |
| `route_source` | no | `controller` (the controller selected the route) or `manual` (the agent used its manual fallback). |
| `input_tokens` | no | Prompt tokens, only if supplied. Absent stays unknown, never `0`. |
| `output_tokens` | no | Completion tokens, only if supplied. Absent stays unknown, never `0`. |
| `input_provenance` | no | Channel that produced `input_tokens`: `provider_reported`, `proxy_reported`, `agent_reported` or `estimated`. `reported` is accepted for rows written before the per-count fields existed. |
| `output_provenance` | no | Channel that produced `output_tokens`. The two counts may come from different channels. `reported` is accepted for rows written before the per-count fields existed. |
| `provenance` | no | Row-level fallback (`reported`/`estimated`) for reporters that do not name a channel per count. The per-count fields win. |
| `source` | yes | Channel that reported the row, for example `litellm.callback` or `agent.usage_report`. |
| `outcome` | no | `SUCCESS`, `FAILED_BEFORE_FIRST_TOKEN`, `PARTIAL_STREAM`, `CANCELLED`, `AMBIGUOUS`, or `UNKNOWN` when absent. |
| `error_class` | no | Normalized failure reason: `timeout`, `rate_limited`, `auth`, `invalid_request`, `provider_error`, `network`, `unknown`. A raw provider message is not one of these and is rejected. |
| `stream_state` | no | `not_streamed`, `complete` or `interrupted`. |
| `ttft_ms` | no | Time to first token in milliseconds, when the reporting boundary measured it. Absent is not `0`. A whole answer has no first token, so the shim reports it only for a stream that delivered one. |
| `latency_ms` | no | Total duration in milliseconds, when the reporting boundary measured it. Absent is not `0`. |
| `decision_id` | no | Routing decision that routed the attempt. Routing history owns that record; this only references it. |
| `observed_at` | no | RFC 3339. Absent means the time the report arrived. |

A count and its provenance travel together: a count without a provenance is
rejected (`400`), and a provenance without a count is dropped rather than
stored, because it would name the channel of a number nobody observed.

Responses: `202` for a stored or already-stored report, `400` for a malformed or
unrepresentable one, `401` for a bad token, `409` when an event id is reused for
different content, `413` for a body over 64 KiB, `503` when the database is busy
(retry: the identity makes it safe) or when ingestion is not wired.

## Guarantees

- **Idempotent.** `(request_id, attempt)` is unique. A repeated report of an
  already-stored attempt writes nothing and still returns `202`, so a client
  retry does not double-count.
- **Conflicting reuse is a conflict.** The same event id delivered again with
  different content is not a retry: the store returns a conflict and the API
  answers `409` with the stable error envelope, instead of silently overwriting
  the stored attempt. A changed token count, outcome or provenance is such a
  conflict. The stored attempt keeps its first observation, and the store also
  records the disagreement itself, so the conflict stays visible to a consumer
  after the reporter has been told about it.
- **Retries are separate.** A retry is attempt 2 of the same request: the failed
  attempt keeps its outcome and no usage, the successful one keeps its own. No
  row copies another's token counts.
- **Missing stays missing.** No tokenizer runs here, and nothing is estimated to
  zero. A reported `0` is stored as `0`.
- **An absent row is not a zero.** Reporting is best-effort
  ([below](#what-happens-when-the-controller-is-down)): a report lost to an
  outage, a refused answer or a full queue leaves **no row**, and the request it
  described was served and did spend tokens. A sum over these rows is a floor of
  what was measured, never a count of what was consumed.
- **Unknown outcomes are UNKNOWN.** The store does not guess between a broken
  stream and a cancellation.
- **Provenance is never merged or promoted.** An estimate stays an estimate, and
  two counts from two channels keep two provenances.
- **No prompt content.** The body is a closed field set: unknown JSON fields are
  rejected, so a report carrying messages or a conversation fails rather than
  having that content dropped silently. Nothing in the body is logged or echoed.

## Outcome correlation with routing decisions

`decision_id` correlates an attempt with the routing decision that routed it.
The decision record and its evaluated candidate set live in the routing history
([docs/routing-decision-history.md](./routing-decision-history.md)); this table
only references that id.

The correlation is deliberately one-directional and soft:

- A decision may have **no outcome yet** — the attempt is still running, or
  nobody reported it. Nothing is inferred from the absence.
- The `decision_id` reference has **no foreign key**. A usage row may outlive the
  decision it references, because the two tables have separate retention bounds
  (90 days for usage, 30 days for decisions).
- The outcome is **observational**. Nothing in the usage table is read by the
  selector: routing reads quota, health and the session pin, never a previous
  outcome.

## Wiring a reporter

**The reporter is not part of this route.** Issue #14 owns the ingestion side —
identity, provenance, outcomes and idempotency, which is what this endpoint is.
Turning a channel into actual reports is a deployment integration, and there
are two of them: the proxy's own callback shim, which the deployment already
carries ([deploy/custom_callbacks.py](../deploy/custom_callbacks.py), see
below), and the agent report channel, whose contract belongs to
[#20](https://github.com/gazon1/quota-router/issues/20). The callback channel
([#69](https://github.com/gazon1/quota-router/issues/69)) is deployed and
active: the shim reports every terminal event whose request carries the
metadata it reads. A request without a `request_id` in the metadata reports
nothing through that channel and has to be reported by the agent.

What any reporter must do:

1. Report each **attempt** once, with the request id and attempt number it used.
2. Name the channel that produced each count: `input_provenance` and
   `output_provenance` are `provider_reported` for counts the upstream response
   returned (`usage.prompt_tokens`/`completion_tokens`, or the final stream chunk
   with `stream_options.include_usage`), `proxy_reported` for counts the proxy
   reported, `agent_reported` for counts the agent itself observed, and
   `estimated` for a count this installation derived. The row-level
   `provenance` stays as the fallback for reporters that do not name a channel
   per count.
3. Report a cancellation as `CANCELLED` and a broken stream as `PARTIAL_STREAM`
   rather than a success. A cancelled stream yields no usage object at all; that
   is a missing count, not zero. A response that stopped before its end is
   `PARTIAL_STREAM` with `stream_state` `interrupted`; `AMBIGUOUS` is reserved
   for the case where nobody knows whether the request was served at all. A
   cancellation carries no `error_class`: the caller stopped it, so no failure
   class applies.
4. Send `decision_id` from the route decision the agent used, when it has one.
5. Report the task class the request named and where the route came from
   (`route_source`), so the event says what was asked for and how it was routed.

### Why the LiteLLM callback is a deployment file

Issue #14's criterion is "supported LiteLLM callbacks/events **or** agent usage
reports"; the agent report channel satisfies it, and its contract belongs to
[#20](https://github.com/gazon1/quota-router/issues/20). The callback channel
([#69](https://github.com/gazon1/quota-router/issues/69)) is separate work, and
it stays in the deployment for three concrete reasons:

- **It is not Go and not in this service.** A `CustomLogger` is a Python file
  loaded by the proxy (`litellm_settings.callbacks: custom_callbacks.instance`),
  so it lives with the LiteLLM container and its config, not in this module.
- **The cheap path is licensed.** LiteLLM's "Custom Callback APIs" — which would
  let the proxy POST to this route with configuration only — is an Enterprise
  feature requiring `LITELLM_LICENSE`. Without a license the shim has to be a
  Python class, which means the payload mapping is our code to maintain.
- **The payload must be measured, not assumed.** Field names come from LiteLLM's
  `StandardLoggingPayload`, which changes between releases. The deployment pins
  `v1.110.0` by digest, so the mapping has to be asserted against that image the
  way [litellm-provider-compatibility.md](./litellm-provider-compatibility.md)
  asserts the request path — not copied from the current docs.

## The proxy channel: the LiteLLM callback shim

`deploy/custom_callbacks.py` is the proxy's own reporter. It is mounted into
the proxy as `/app/custom_callbacks.py`, next to the proxy's config, and named
by it (`litellm_settings.callbacks: ["custom_callbacks.quota_router_usage"]`).
LiteLLM resolves that name to the file next to its config and to the instance in
it, so the file is mounted under the name the config uses.

It reports **one attempt per terminal event**: a success, a failure or a
cancellation. Two things follow from that:

- The **identity is the caller's**. The shim reads the request id, the attempt
  number and the decision from the request's `metadata` object. Without a
  request id it reports nothing: a report of its own would be a second row for
  an attempt somebody else may have reported already. `x-litellm-call-id` names
  a *call*, not an attempt, so it is never used as an identity — except in the
  proxy-origin channel below, where the call *is* the attempt.
- The **duplicate is absorbed**. `(request_id, attempt)` is unique in the store,
  so a repeated report of the same attempt writes nothing. The report carries no
  `observed_at`, so the repeat is byte-identical to the first one and the store
  reads it as the same event rather than as a disagreement.

### The request metadata the shim reads

The metadata travels with the chat request and reaches the shim inside the
proxy's logging payload; it is not forwarded to the provider.

| Metadata field | Meaning |
|---|---|
| `request_id` | The stable identity of the request. **Without it the shim reports nothing.** |
| `attempt` | The attempt number within the request, 1-based. A retry is the next number, not a repeat of the first. A request that names no attempt — or names `0` — is its first attempt (1), which is what the route means by `0`. An attempt that cannot be a number at all (a negative one, a fraction, one too large for the controller to decode) is refused, and the refusal is logged. |
| `decision_id` | The routing decision that chose the model. Forwarded when it is there, absent otherwise. A decision id too long for the controller's column is left out: the usage of the attempt matters more than the decision that routed it. |
| `provider` | The provider that served the attempt. Needed when the served model name is a routing alias (`fast`), because an alias names no provider. |
| `task_class` | The class of work the request named (`routine`, `coding`, `reasoning`). A class outside that vocabulary is left out — the controller refuses the whole report for it. |

```sh
curl -fsS -X POST http://127.0.0.1:4000/v1/chat/completions \
  -H "Authorization: Bearer $LITELLM_MASTER_KEY" \
  -H 'content-type: application/json' \
  -d '{"model":"fast","messages":[{"role":"user","content":"hi"}],
       "metadata":{"request_id":"req-abc","attempt":1,"decision_id":"dec-7","provider":"minimax"}}'
```

### The proxy-origin channel

A client that names nothing in its metadata — MCode, for one — is missing from
the accounting altogether: the shim stays silent, because it cannot tell a
request nobody will report from one somebody will. A deployment can open a
second channel for those requests. It is **closed by default** and opened by
naming the aliases the proxy serves and the provider each one belongs to:

```sh
# deploy/.env - the proxy reads it through env_file
QUOTA_ROUTER_PROXY_ORIGIN=fast=minimax,free-coding=commandcode
```

The proxy reads the value when it starts, so a change to it needs a restart of
the proxy: the environment of a running process does not change under it.

The opt-in is either wholly valid or refused. A repeated alias, an empty alias
or provider, an entry that is not an `alias=provider` pair and a name that is
not the catalogue's own make the whole opt-in unusable, and the refusal is
logged as an error. A name is matched **whole**: it is one to 128 characters of
the catalogue's own alphabet, and a name that holds a newline is not a name. Keeping the first provider of a repeated alias would report
the usage of one provider under the name of another, and skipping a malformed
entry would read as an alias nobody named. A refused opt-in **closes the
channel**, not only the mapping: no proxy-origin row is written for those
requests at all, not even for a model whose own id names a provider — half a
channel is not a closed one, and the operator was told that the mapping is
either wholly valid or refused.

A request that arrives without metadata is then reported under the
**proxy-origin** channel:

| Field | Value |
|---|---|
| `request_id` | `proxy-<call id>` — the proxy's own call id, prefixed so a proxy-origin row can never be mistaken for a row an agent reported. |
| `attempt` | `1`. The call is the attempt: the proxy makes one attempt per call, and the number keeps the identity unique in the store. |
| `provider` | The provider of the name the request was routed under: the provider the deployment named for the alias, or the prefix of a model id that carries one (`minimax/MiniMax-M2.7` → `minimax`). The name is the model group if the proxy set one, and the model otherwise. A request whose provider cannot be named is **not reported** — nothing is guessed. |
| `model` | The alias the caller asked for. |
| `source` | `litellm.proxy`, so a deployment can tell the rows the proxy reported from the rows an agent reported. |
| `decision_id` | **Absent, always.** The proxy never saw the routing decision, so the row says nothing about one. A decision id is never invented. |
| `route_source` | Absent, for the same reason: the proxy cannot say whether the route came from the controller or was a manual one. |

The provider is read from the name the request was routed under, and the name
is the **model group** if the proxy set one and the **model** otherwise. The
callback can read the model when the group is missing, so it has to be able to
read the provider from the same place: a request of a model that names its own
provider (`minimax/MiniMax-M2.7`) would otherwise be dropped for a reason that
does not hold. A name that names no provider — neither through the opt-in nor
through its own prefix — is still not reported.

Two rules keep the channel from double counting:

- A request whose **client headers carry `X-Quota-Router-Self-Reported`** with
  the deployment's self-reported secret is left alone. The client says it
  reports the attempt itself, so a row of the proxy's own would put the same
  attempt on record twice. The Go agent sets that header on every proxy hop.
- A request that names its request id in the **metadata** is still reported by
  the agent channel, exactly as before. The proxy-origin channel is only for the
  requests that named nothing at all.

#### The self-reported header is a claim, and the secret is the credential

The header alone proves nothing: any client can set it. A client that forges
it would make the proxy drop its own row of that request, and the usage would
vanish — the opposite of what the header is for. So the proxy trusts the header
only when it **carries the secret**:

```sh
# deploy/.env - the same value on both sides
QUOTA_ROUTER_SELF_REPORTED_SECRET=<a long random string>
```

- The proxy compares the header value with `QUOTA_ROUTER_SELF_REPORTED_SECRET`
  in constant time. The header is trusted only on an exact match.
- **A forged header is still reported.** A client that sends
  `X-Quota-Router-Self-Reported: 1`, or names another secret, gets its usage
  counted by the proxy-origin channel like any other client: the marker is a
  claim, and a claim that cannot be checked is not a promise.
- **Without a configured secret, nobody is trusted.** The header is then worth
  nothing and every request is reported. A deployment that opens the
  proxy-origin channel *and* runs the Go agent must set the same secret on
  both sides, or the agent's attempts are counted twice — once by the agent's
  own channel and once by the proxy-origin channel. The secret is a credential:
  it belongs in the deployment's secret store, never in the repository, and it
  is not logged.

A request id in a header is **not** that promise. `X-Request-Id` names the
request for the audit trail; it says nothing about who reports the attempt. A
client that names its request and reports nothing is still on the proxy's
books, so its usage is not lost.

The counts, the outcome and the timings of a proxy-origin row are the same ones
an agent row carries: a count that was never observed stays missing, a stream's
counts are the proxy's own accounting, and a failure carries a normalized class
and never the provider's message. The report still leaves the request path, so
a controller that is down delays nothing and breaks nothing.

The channel is the **deliberate exception** to the rule that a call id is never
an identity: here the call *is* the attempt, because the proxy made one. It
is opt-in per deployment, and a request that reaches the proxy without one
stays unreported rather than being guessed into a row.

#### A client may name the decision that routed it

A proxy-origin row is uncorrelated by construction: the proxy never saw the
routing decision, so the row says nothing about one. A client that *does* know
— a launcher that asked the controller for a route — can say so in a request
header, and the shim relays the claim:

```
x-quota-router-decision-id: <decision id>
```

The row then carries that `decision_id`, and the decision can be found from the
row the same way it is from an agent row.

Two things stay true:

- **The claim is relayed, never checked.** The proxy has no way to know whether
  the decision id is real, and it never invents one: no header means no
  `decision_id`, exactly as before. The id is the client's own statement, and
  the controller stores it as one — the same trust level as the `decision_id` the
  agent channel takes from the request metadata.
- **The row's identity does not change.** A proxy-origin row keeps its
  `proxy-<call id>` request id and stays exactly one row per request. The
  header adds a correlation, not a second row.

`[deploy/mcode/run-mcode-route.sh](../deploy/mcode/run-mcode-route.sh)` is the
launcher that sets this header on every request it makes (issue #122), and
[docs/mcode-byok-verification.md](./mcode-byok-verification.md) shows the row it
produces.

#### The trust contract of a proxy-origin `decision_id`

A `decision_id` in a proxy-origin row is **a client's statement, never a verified
link**. The proxy cannot know whether the id names a decision at all, and much
less whether that decision chose the alias the row carries: any client that can
reach the proxy can put an id there — a real one, another request's one, or an
invented one. The shim relays the value and nothing checks it.

The contract that follows from that is three rules:

- **The row is still a row.** A `decision_id` that names no decision, or a
  decision that chose another alias, does not invalidate the usage: the counts,
  the outcome and the timings of the attempt are the proxy's own observation and
  they stand on their own. The claim is dropped only when it cannot be stored
  (an id too long for the controller's column), and then only the claim is lost.
- **The correlation is diagnostic only.** Such a row may be *joined* to the
  decision history — to look at what the controller decided around that time —
  but the join is a convenience for a human reading the data. It is **not
  evidence** that this decision routed this request, and it never proves that a
  given provider, alias or session was chosen by a given decision.
- **It is not policy telemetry.** No routing decision and no policy-quality
  judgement may be derived from a proxy-origin `decision_id`: automatic
  routing, provider selection, quota attribution and any scoring of a policy
  read quota, health and the session pin, never a usage row — least of all one
  whose correlation a client wrote. A row that cannot be trusted as a
  correlation cannot be trusted as a signal either.

Making the correlation *checkable* would take a token the controller signs
(a signed payload naming the decision id, the alias and an expiry, for
example), not a header with an id in it. This build has no such token, so the
header is a claim and the usage row is the only thing that is certain about
it.

The same limit applies to the `decision_id` the agent channel takes from the
request metadata: it is the agent's own statement about its own request, one
step closer to the truth than a proxy header, and still not a check.

### What the shim reports

The mapping was measured against the pinned image `v1.110.0`, not copied from
LiteLLM's documentation: the field names are the ones of its
`StandardLoggingPayload`.

| Event | Outcome | Stream state | Counts | Channel |
|---|---|---|---|---|
| A response that arrived | `SUCCESS` | `complete` (stream) or `not_streamed` | the response's usage object | `provider_reported`, row `reported` |
| A response without a usage object | `SUCCESS` | as above | **none** — a missing count, never a zero | — |
| A streamed response | `SUCCESS` | `complete` | the proxy's own accounting | `proxy_reported`, row `estimated` |
| A failure before any output | `FAILED_BEFORE_FIRST_TOKEN` | `not_streamed` | **none** | — |
| A stream that broke after output | `PARTIAL_STREAM` | `interrupted` | the proxy's own accounting — or none, when the attempt carried no counts | `proxy_reported`, row `estimated` |
| A cancelled attempt | `CANCELLED` | `interrupted` | **none** — a cancelled stream has no usage object | — |

Three rules are worth spelling out:

- **A zero count is no count.** A response without a usage object reaches the
  callback as a usage object full of zeros, so the shim treats a zero count as
  a missing count and sends no count at all. Nothing is stored as `0`. A
  provider that really counted zero tokens is indistinguishable from a
  response without a usage object, so that row carries no count either: the
  choice loses a real zero, and a missing count is never the wrong number.
- **A stream's counts are the proxy's.** The pinned release does not say whether
  the provider sent the final usage chunk or the proxy counted the tokens
  itself, so a streamed row names the proxy as the channel and is not claimed as
  `reported`.
- **Whether output was delivered is a fact of the attempt's timing, not of its
  counts.** A stream that broke after it delivered a chunk is a
  `PARTIAL_STREAM` even when the attempt carries no usable counts: the counts
  say how much arrived, the timing says whether anything arrived at all. The
  shim reads the timing from the pinned release's own first-token measurement
  (`completionStartTime`), which differs from the end of the attempt exactly
  when a chunk was delivered before it ended — the rule LiteLLM's own proxy
  uses. A broken stream without counts therefore stays a partial stream, and
  its counts stay missing: they are never stored as zero.

The time to the first token is a measurement of a delivered token, so the shim
reports `ttft_ms` only for a stream that delivered one. A whole answer has no
first token: the proxy reports the end of the attempt as its completion time,
so a `ttft_ms` there would be the request duration under the wrong name. A
stream that broke keeps the measurement of the token it did deliver; a stream
that delivered nothing has no `ttft_ms` either.

A failure carries a normalized `error_class` (`rate_limited`, `auth`,
`invalid_request`, `timeout`, `provider_error`, `network`, `unknown`) and never
the provider's own message. A stream that broke is a `network` failure: the
connection to the provider broke while the proxy read the answer — also when
the proxy names no class of its own, since a stream that delivered output and
then ended badly has only that explanation. A cancellation carries none: the
caller stopped the attempt, so no failure class applies.

The shim reports **no** `route_source`: the proxy never sees the routing
decision, so it cannot say whether the route came from the controller or was a
manual one, and the store accepts only those two values. The row says nothing
rather than guessing.

### What the shim never sends

The prompt, the messages and the response are never read, and the requester
headers are never forwarded: the report carries the identity, the counts, the
outcome and the timings, and nothing else. The `messages` of the request are
never touched — the identity comes from the metadata alone.

### What happens when the controller is down

The report leaves the request path: a background task posts it, with a five
second deadline that covers the **whole** request — the connection, the
answer and every piece of it. A socket timeout alone would not: a controller
that dribbles its answer out faster than the timeout would keep a worker of
the proxy busy for as long as it likes. The answer is read in pieces and may
not be larger than 64 KiB, so a controller that streams a document cannot fill
the memory of the proxy either. The connection is closed in every case. A
controller that is down, slow or busy delays nothing and breaks nothing — the
proxied request is answered as usual and the failure is logged. The proxy and
the controller have no `depends_on` edge for the same reason.

A controller that **answers and refuses** the report is the same case: the
report is not on record, so the refusal is logged — the status only, never the
report itself and never the token. A `4xx` means the report will not be
accepted as it stands (a wrong token, a report the controller does not
accept, a conflict with a row it already holds); a `5xx` means the controller
could not take it right now. The shim does not retry either: the report is
best-effort, and a retry would need a backoff of its own.

**The delivery is best-effort, and the guarantee stops there.** A report that
could not be delivered is lost: the proxy holds no durable outbox, so a
controller outage of any length loses the usage of the requests made during
it. This is a deliberate trade-off — the alternative, a durable outbox in the
proxy, is a storage, a retry policy and a replay path of its own — and the
trade-off is stated here rather than left to be discovered:

- the proxy never fails a request because a report was lost;
- the loss is logged, so an outage is visible in the proxy's log;
- a request whose usage was lost is not counted twice either: the report was
  never accepted, so there is no row to reconcile.

The queue of the reports that wait for the controller is **bounded**, so the
memory of the proxy is bounded too: at most 64 reports wait at the same time
(`QUOTA_ROUTER_MAX_PENDING_REPORTS`), a report above the limit is dropped and
logged, and the inference it describes is served anyway. The limit is a whole
number between 1 and 10000; a value that is not one is refused with an error
that names the variable, and the default is used.

A deployment that cannot afford to lose usage rows needs the durable outbox,
and this build does not have one. Until it does, **an attempt with no row is an
attempt of unknown usage, not an attempt that consumed nothing**: the absence of
a row is the absence of an observation, and a report nobody read cannot be
distinguished from a request nobody made.

### The tests

`deploy/test_custom_callbacks.py` covers the mapping with the payloads the
pinned image really produced: a repeated callback for one attempt, a retry
pair, a cancelled stream, a response without a usage object, a failure before
the first token and a broken stream — with counts and without them. It covers
the identity rules too — a request without an attempt number, an attempt of
`0`, an attempt that cannot be a number, an attempt too large for the
controller to decode — and the refusals of the controller: a
`400`, a `401` and a `500` are logged, and an accepted report is not. It covers
the timings too: a whole answer carries no time to the first token, a stream
carries the measured one, and a broken stream keeps the measurement of the
token it did deliver. It covers the optional metadata as well: a task class
outside the controller's vocabulary and a decision id too long for its column
are left out instead of taking the whole report down. The proxy-origin channel
has tests of its own: the channel closed, a request without metadata reported
once under the proxy's call id, a client that named its request left alone, an
alias nobody named a provider for left unreported, and the failure, the
cancellation and the stream of that channel. The payloads belong to
one release of the proxy, and a test ties them to the image the deployment
pins: an upgrade of the image fails the test until the payloads are measured
again. They are stdlib `unittest` tests and need nothing but Python:

```sh
python3 -m unittest discover -s deploy -p 'test_*.py'
```

CI runs them as its own `shim` job. The smoke deployment runs the shim for
real and asserts that its row is on record
([deploy/e2e/e2e_test.go](../deploy/e2e/e2e_test.go)). It drives the two
streaming cases for real as well: a provider stream that breaks after a chunk
has to be on record as a `PARTIAL_STREAM`, and a caller that walks away in the
middle of a stream has to be on record as a `CANCELLED` with no counts. The
proxy-origin channel has a scenario of its own there: a request the proxy
served without metadata is on record under the proxy's call id, with attempt 1,
no decision and no route source — and a client that names its decision in the
`x-quota-router-decision-id` header gets that name into its row, while the row
stays exactly one per request.

The agent's own channel is a different one, and the two do not overlap: the Go
agent reports its attempts itself and sends no request metadata, so the shim
stays silent for its requests
([docs/agent-integration.md](./agent-integration.md)).


## Boundaries

- Not this issue: reconstructing a provider's dashboard counter, deriving
  remaining subscription quota or reset times from local usage, cost/billing
  accounting, and any tokenizer.
- Provider quota snapshots (`quota_snapshots`) remain a separate data source and
  are never merged with these rows.
- Routing eligibility is decided from quota and health, never from usage trends
  accumulated here.
- The event contract, its retention and its privacy boundary are documented in
  [docs/request-telemetry.md](./request-telemetry.md).
