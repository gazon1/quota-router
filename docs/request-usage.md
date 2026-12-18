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
        "source": "bifrost.quota_decision",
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
| `source` | yes | Channel that reported the row, for example `bifrost.quota_decision`. The managed path has one writer, so the channel names the gateway. |
| `outcome` | no | `SUCCESS`, `FAILED_BEFORE_FIRST_TOKEN`, `PARTIAL_STREAM`, `CANCELLED`, `AMBIGUOUS`, or `UNKNOWN` when absent. |
| `error_class` | no | Normalized failure reason: `timeout`, `rate_limited`, `auth`, `invalid_request`, `provider_error`, `network`, `unknown`. A raw provider message is not one of these and is rejected. |
| `stream_state` | no | `not_streamed`, `complete` or `interrupted`. |
| `ttft_ms` | no | Time to first token in milliseconds, when the reporting boundary measured it. Absent is not `0`. A whole answer has no first token, so the gateway reports it only for a stream that delivered one. |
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
Turning a channel into actual reports is a deployment integration. The managed
path has exactly one of them: the **gateway**, which writes the usage of every
dispatch into its durable outbox and delivers it here (see below). There is no
second writer, so an attempt of the managed path is on record once.

What any reporter must do:

1. Report each **attempt** once, with the request id and attempt number it used.
2. Name the channel that produced each count: `input_provenance` and
   `output_provenance` are `provider_reported` for counts the upstream response
   returned (`usage.prompt_tokens`/`completion_tokens`, or the final stream chunk
   with `stream_options.include_usage`), `proxy_reported` for counts a proxy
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

### Why the usage of the managed path is written by the gateway

The managed dispatch has exactly one writer of the usage: the plugin of the
gateway. It writes the event into the durable spool of the gateway on the
request path and a background flusher delivers it to this route, so three
things follow:

- **The report never delays the answer.** The inference response is answered
  as usual; the delivery is a background task with its own deadline.
- **A controller outage does not lose the event.** The event is on the disk of
  the gateway before it is sent, and the flusher retries until the controller
  takes it. An outage of any length delays the rows, it does not drop them.
- **There is no second row.** The identity of the event is
  `(request_id, attempt)`, and the record is idempotent, so a redelivery
  writes nothing.

The plugin reads the usage of the attempt from the response of the provider and
from the timing of the dispatch. It never reads the prompt, the messages or
the request body.

## The gateway channel: the durable outbox

The plugin of the gateway ([deploy/bifrost-spike/embedded/quota_decision](../deploy/bifrost-spike/embedded/quota_decision))
writes one event per terminal attempt and delivers it to `POST /v1/usage`.

### What the gateway reports

| Field | Value |
|---|---|
| `request_id` | the identity of the dispatch, as the gateway saw it |
| `attempt` | the attempt number of the dispatch, 1-based |
| `provider` | the provider instance the decision named |
| `model` | the model of the dispatch |
| `route_source` | `controller` — the route came from a decision of the controller |
| `decision_id` | the decision that routed the attempt |
| `source` | `bifrost.quota_decision` — the channel of the row |
| `input_tokens` / `output_tokens` | the counts of the provider, when the provider returned them |
| `input_provenance` / `output_provenance` | `provider_reported` when the provider returned the counts; absent otherwise |
| `outcome` | `SUCCESS`, `FAILED_BEFORE_FIRST_TOKEN`, `PARTIAL_STREAM`, `CANCELLED` or `AMBIGUOUS` |
| `stream_state` | `complete`, `not_streamed` or `interrupted` |
| `error_class` | a normalized class (`timeout`, `rate_limited`, `auth`, `invalid_request`, `provider_error`, `network`, `unknown`); absent for a cancellation |
| `latency_ms` | the duration of the attempt |

Three rules are worth spelling out:

- **A zero count is no count.** A provider that returns a usage object full of
  zeros is treated as a response without a usage object: nothing is stored as
  `0`. A provider that really counted zero tokens is indistinguishable from
  a response without a usage object, so that row carries no count either — the
  choice loses a real zero, and a missing count is never the wrong number.
- **Whether output was delivered is a fact of the timing, not of the counts.**
  A stream that broke after it delivered a chunk is a `PARTIAL_STREAM` even
  when the attempt carries no usable counts: the counts say how much arrived,
  the timing says whether anything arrived at all.
- **A failure carries a normalized class and never the provider's message.** A
  class is what an operator aggregates on, and a message is where a credential
  would end up.

### What the gateway never sends

The prompt, the messages and the response are never read, and the requester
headers are never forwarded: the event carries the identity, the counts, the
outcome and the timings, and nothing else.

### What happens when the controller is down

The event is committed to the durable spool of the gateway before it is
delivered, so a controller that is down, slow or busy delays the rows and
breaks nothing: the inference is answered as usual and the flusher retries.
The delivery has its own deadline, the answer is read in pieces and may not be
larger than 64 KiB, and the connection is closed in every case.

A controller that **answers and refuses** the event is the same case: the
event stays in the spool and is delivered again later. A `4xx` means the
event will not be accepted as it stands (a wrong token, an event the
controller does not accept, a conflict with a row it already holds); a `5xx`
means the controller could not take it right now.

**The guarantee stops at the disk of the gateway.** An event that could not be
committed is logged and lost, and the spool is the one place where the usage of
the managed path lives between the dispatch and the controller. The operator
tools of the gateway can list, export and archive the records of the spool
(`outbox-admin`), so a record that never reached the controller is still
visible.

### The tests

The tests of the ingestion side are the tests of the controller
([internal/server/usage_test.go](../internal/server/usage_test.go)) and of the
store ([internal/store/usage_test.go](../internal/store/usage_test.go)): the
identity rules, the provenance rules, the outcomes, the idempotency on
`(request_id, attempt)` and the conflict on a reused event id.

The tests of the gateway channel are the tests of the embedded module and of
the managed path proof, described above.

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
