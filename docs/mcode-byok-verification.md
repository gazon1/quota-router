# MiniMax Code (MCode) BYOK verification, route selection and the acceptance matrix

Issues: [#121](https://github.com/gazon1/quota-router/issues/121),
[#122](https://github.com/gazon1/quota-router/issues/122),
[#124](https://github.com/gazon1/quota-router/issues/124)
Code: [deploy/mcode/run-mcode-route.sh](../deploy/mcode/run-mcode-route.sh),
[deploy/mcode/acceptance-matrix.sh](../deploy/mcode/acceptance-matrix.sh),
[deploy/mcode/acceptance-controller-config.yaml](../deploy/mcode/acceptance-controller-config.yaml)

This document is the evidence of a live run of MiniMax Code against the
Quota Router stack with the operator's own credentials, and the runbook that
reproduces it. Nothing here was taken from a provider's documentation: every
capability claimed below was measured through the pinned proxy on 2026-12-01.

The operator's running deployment was not touched. The acceptance run used a
second compose project on its own ports (`14011`/`18091`), its own controller
database and its own LiteLLM proxy.

> **Compatibility note (alias-slice):** MCode sends the decision id only as the
> `x-quota-router-decision-id` HTTP header. The implemented alias-slice plugin
> requires `decision_id` and `session_id` in request-body metadata. MCode is
> therefore **not compatible with enforced alias-slice** until it can emit those
> fields. Run MCode against a proxy configuration with the alias-slice plugin
> disabled, or add a launcher that sends request metadata. Do not weaken the
> plugin to trust an arbitrary model field or a bare header.

## What was measured

| What | Value |
|---|---|
| MCode | 0.8.0 (`mcode --version`) |
| MCode request protocol | `openai-completions` through a `custom_provider` — MCode's OpenAI-shaped path, not the operator's own `anthropic-messages` provider |
| Proxy | `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3` |
| Controller | built from this worktree, routing mode `active` in the acceptance stack, configuration [deploy/mcode/acceptance-controller-config.yaml](../deploy/mcode/acceptance-controller-config.yaml) |
| Aliases | `fast` → `minimax/MiniMax-M2.7`, `free-coding` → `commandcode/stealth/glyph-cluster:free` |
| Credentials | the MiniMax Token Plan key and the Command Code key, read by the proxy from the environment; only the proxy's master key ever reached MCode |

Measured separately per provider, as the issue asks:

| Alias | Provider | Streaming | Tool calls | Structured output | Context limit |
|---|---|---|---|---|---|
| `fast` | MiniMax Token Plan | **yes** — the proxy recorded a streamed request (`stream_state: complete`) | **yes** — the agent wrote the file the prompt asked for | not verified, so `unsupported` | not claimed: the proxy reports no `max_input_tokens` for this id |
| `free-coding` | Command Code | **yes** — same observation | **yes** — same observation | not verified, so `unsupported` | 256000, the `max_input_tokens` the proxy reports |

How each claim was measured:

- **Streaming** — the proxy's own record of the request, not MCode's word for
  it: the callback shim reports `stream_state: complete` for a streamed
  request and `not_streamed` for a plain one, and the row is in the
  controller's database. A non-streaming `curl` against the same alias landed
  as `not_streamed` in the same run, so the two are distinguishable.
- **Tool calls** — the agent's own tool result: the prompt asked for a file
  with known content, and the file existed afterwards with exactly that
  content and size. A tool that did not run cannot produce the file.
- **Structured output** — never exercised, so it stays `unsupported`. The
  catalogue rule is that an unmeasured capability is never claimed.

### What changed in the catalogue

`fast` was the short form `minimax/MiniMax-M2.7`: the id and nothing claimed,
because inference on the measured account used to be blocked by plan
exhaustion. It is now the full form with the two capabilities this run
measured. Nothing else was touched: `structured_output` stays `unsupported`,
no context limit is claimed for a model whose proxy entry reports none, and
`free-coding` is unchanged.

- [config.example.yaml](../config.example.yaml)
- [cmd/quota-controller/templates/config.example.yaml](../cmd/quota-controller/templates/config.example.yaml)
- [docs/model-catalogue.md](./model-catalogue.md)

### What did not change

- The operator's deployment: its configuration, its routing mode and its
  database were not read or written by the acceptance run.
- The operator's routing mode. The acceptance stack — a test fixture on its own
  ports, with its own database — runs the controller in `active` mode, because
  the launcher and the session affinity can only be measured where the
  controller really chooses the route. The operator's own deployment stays in
  the shipped safe default (`manual`): no `active` or `shadow` mode was
  enabled in it. The repository's own smoke deployment (`deploy/e2e`) also
  runs in `active` mode by design — it has to exercise the policy selection
  path — and that deployment is separate from the operator's.
- The providers' keys stay in the proxy's secret mechanism. MCode received the
  proxy's master key and nothing else.

## The route-selection launcher (#122)

[deploy/mcode/run-mcode-route.sh](../deploy/mcode/run-mcode-route.sh) is a
POSIX shell script. It asks the controller for exactly one route, hands MCode
the alias the controller returned, and points MCode at the proxy — never at the
controller.

```
QUOTA_ROUTER_BASE_URL=http://127.0.0.1:18091 \
QUOTA_ROUTER_AUTH__TOKEN=… \
LITELLM_BASE_URL=http://127.0.0.1:14011 \
LITELLM_MASTER_KEY=… \
deploy/mcode/run-mcode-route.sh --alias fast --cwd . "Fix the failing test"
```

### The verdict: a launcher, not an SDK and not ACP

- **An SDK** would mean embedding MCode's runtime, which is not a public
  interface. The public, stable way to choose a model for one run is
  `mcode exec --model`.
- **ACP** is MCode's agent-server protocol for editors. It would put a daemon
  on the operator's machine and a second protocol to keep in step with the
  controller, for the same result.
- **The launcher** adds no daemon, no gateway and no dependency: one `curl`,
  one private configuration file, one `exec`. It is the smallest thing that
  makes the controller's decision reach MCode.

### What it does

1. Builds a versioned route request (`version: 1`, a session id, the
   capabilities the run needs, the task class, and an optional
   `override.model_alias`). It never sends a prompt, a tool payload or a
   source file to the controller.
2. Reads the decision. `selected_alias` becomes the model id of the run, so
   MCode asks the proxy for exactly the alias the controller chose.
3. Writes an MCode configuration (mode `0600`) that points at
   `LITELLM_BASE_URL/v1` with `apiKey: ${LITELLM_MASTER_KEY}` — an
   environment reference, so the file holds no credential — and that names the
   chosen alias as the only model. The configuration declares **no context or
   output limit**: the launcher has no verified number to declare, and MCode
   plans its context against what it is told. The catalogue holds the verified
   limits.
4. Runs `mcode exec --config … --model custom_provider:litellm/<alias>`.

The route is chosen once, before the run. MCode is given the model for that
run only (`--model` is a per-run override) and is never asked again, so a run
cannot switch routes in the middle.

### One session id for both sides

The controller keys its session affinity by a session id, so the id the
controller sees and the session MCode resumes have to be **one** id. Two ids
that only share a name give the illusion of an affinity: the route is pinned to
a session the run never resumes.

```sh
deploy/mcode/run-mcode-route.sh --session mvs_… --cwd . "Continue the work"
```

- `--session <id>` is that id. The launcher sends it to the controller as the
  request's `session_id` **and** passes it to MCode, which resumes it. The next
  run that names the same id keeps the route the controller pinned to it.
- A `--session` the caller hands to MCode among the MCode arguments is adopted
  as the run's identity, so the launcher never runs with two identities. Two
  different ids are a contradiction the launcher refuses (exit 2). Every
  argument is scanned for the flag, not only the first one: a second
  `--session` with another id is the same contradiction wherever it stands,
  and a `--session` with no value at all is refused rather than guessed.
- Without `--session` the run is **invocation-scoped**: the controller gets an
  id of its own and MCode starts a session of its own, so nothing ties the two
  together and nothing may claim an affinity across a resume. The launcher
  says so on its own line:

  ```
  run-mcode-route.sh: route=fast decision_id=… session=mcode-… scope=invocation
  ```

  `scope=affinity` is printed when a session was named.

The launcher prints the route, the decision id, the session id and the scope, so
a log of a run says which identity it ran under.

### The alias and the configuration file

The rules of the alias and of the configuration file live in one script,
[deploy/mcode/mcode-config.py](../deploy/mcode/mcode-config.py), so the launcher
and its `--config-only` mode cannot drift apart and no unchecked alias ever
reaches the file.

- An alias is a name the proxy serves: letters, digits and the punctuation the
  catalogue uses (`[A-Za-z0-9._/-]`, up to 128 characters). A space, a quote, a
  newline, a control character and anything longer are refused — the alias
  cannot break the configuration file and cannot add a field of its own.
- Every value that comes from outside is written as a JSON string, which is a
  double-quoted YAML scalar, so a value that carries a quote or a newline stays
  one value instead of breaking the file. The proxy key stays an environment
  reference, so the file holds no credential.
- `--config-only` writes the same file for one alias, and it checks the alias
  exactly as a full run does: that mode never sees a decision, so an unchecked
  alias would be the one way into the file.

### It fails closed

| Condition | Exit | What the operator sees |
|---|---|---|
| The controller is unreachable | 4 | `the controller at … did not answer: …` |
| The controller does not answer within the timeout | 4 | the same line, with curl's reason (`Operation timed out …`) |
| The controller answers an unexpected status | 4 | `the controller answered HTTP …` |
| The controller answers `409` (no route) | 3 | `the controller has no route for this request (<reason code>)` |
| The answer is not a usable decision | 5 | `the controller's answer is not a usable decision` |
| The alias is not a usable one | 2 | `the alias … is not a usable alias` |
| The environment is incomplete | 2 | which variable is missing |
| The run is interrupted (`SIGINT`) | 130 | the child is stopped and the temporary files are removed |
| The run is terminated (`SIGTERM`) | 143 | the same, with the code of the other signal |

A signal ends the run at once: the route request and MCode itself run as a
child the launcher waits for, so an interrupt reaches the launcher instead of
queueing behind a child that is still running. The launcher stops the child,
removes its temporary files and leaves with the code of the signal, so an
interrupted run is told apart from a failed one.

The route request is bounded: `QUOTA_ROUTER_CONNECT_TIMEOUT` (default 5 s) and
`QUOTA_ROUTER_REQUEST_TIMEOUT` (default 30 s) say how long the launcher waits
for the connection and for the answer. A controller that accepts the connection
and never answers ends the run with exit 4 instead of holding the operator's
run forever.

No leg of the matrix produced a route on its own: the launcher never falls
back to a default model, and MCode never learns a second alias.

### Decision and usage correlation: possible, and how it works

**It is possible, and the acceptance run demonstrated it.** The link is one
request header:

- The launcher sends the decision id of the route it got as
  `x-quota-router-decision-id` on every request of the run (MCode's
  `custom_provider` supports `options.headers`).
- The proxy's callback shim relays that claim into the usage row
  (`decision_id`), the same way the agent channel relays the decision id from
  a request's metadata. The shim never invents one: a row without the header
  carries none.

So the run is attributable: `GET /v1/routing/decisions` holds the decision,
and the usage row of the run names it. The row's own identity is still the
proxy's (`request_id: proxy-<litellm call id>`), which is what makes the row
exactly one per request.

This header is a **diagnostic correlation only**. It is not a substitute for
the request-scoped alias decision metadata. MCode's current header-only
transport cannot pass enforced alias-slice; see the compatibility note above.

The correlation is a **diagnostic claim, not a verified link**: the proxy
cannot know whether the decision id is real, so the row may be joined to the
decision history but is no evidence that this decision routed this request,
and it feeds no routing or policy judgement
([docs/request-usage.md](./request-usage.md#the-trust-contract-of-a-proxy-origin-decision_id)).

Two things this does **not** give:

- The proxy does not check the decision id. It is the client's claim, relayed
  as such — the same trust level the agent channel has always had.
- MCode cannot report the usage itself. The rows come from the proxy-origin
  channel ([docs/request-usage.md](./request-usage.md#the-proxy-origin-channel)),
  which needs the deployment to open it with
  `QUOTA_ROUTER_PROXY_ORIGIN=fast=minimax,free-coding=commandcode`.

### Findings about MCode's own surface

- **A configuration without a `defaultModel` does not run.** MCode then falls
  back to the managed-login model source and answers `Sign in to MiniMax to
  use Agent features`. The launcher therefore always writes a `defaultModel`.
- **`options.apiKey` accepts `${ENV_VAR}`**, so the configuration can name the
  proxy key without holding it.
- **`options.headers` is a map of header name to value, and only there.** A
  header written as a sibling of `apiKey` (one level too high) parses as valid
  YAML and is then silently ignored: the request goes out without it. The
  launcher therefore writes

  ```yaml
  options:
    apiKey: ${LITELLM_MASTER_KEY}
    headers:
      x-quota-router-decision-id: <decision id>
  ```

  This was found the hard way: the correlation leg of the first matrix run
  failed with zero rows while every other leg passed, because the header was
  one level too high.
- **The model id is the id the proxy serves.** The alias is the model name in
  the request, so the proxy resolves it to the provider behind it.
- **A model entry needs no `limit`.** MCode runs a model that declares no
  context or output limit — measured on the `fast` alias: the turn answered in
  4.3 s. The launcher therefore declares none: a limit nobody measured is
  worse than none, because MCode plans its context against what it is told.
- **MCode streams every request.** The proxy's own record shows
  `stream_state: complete` for every MCode run.

## The operator acceptance matrix (#124)

[deploy/mcode/acceptance-matrix.sh](../deploy/mcode/acceptance-matrix.sh)
drives the legs and writes a JSONL result file. The results of the run on
2026-12-02 (`20261201T232111Z-matrix.jsonl`) are in the table below; the raw
file is under `build/diagnostics/mcode-acceptance/` and is not committed.

### Verdict: COMPLETE

Seventeen legs passed and one is an observation: **17 PASS, 0 GAP, 1 INFO,
0 FAIL — verdict COMPLETE**. Every leg that could be measured passed.

The run before it (`20261201T214210Z-matrix.jsonl`) was **16 PASS, 1 GAP,
1 INFO** — the gap was the Command Code leg, which the controller could not
route at all. The health probe closed it; the Command Code leg is a plain
`PASS` now, and the matrix still tells a gap from a pass: a leg with no route
is reported as a `GAP` that names the controller's own state for the provider,
and only a run that answered is a `PASS`.

The controller container is the operator's, so the matrix starts it again on
every way out of the script — including a signal. That was measured, not
assumed: a `SIGTERM` sent while the container was down left it running again
(the script ended with exit 143).

### The exit code is the verdict of the run

A run that failed may not look like a successful one. The matrix therefore ends
with the verdict of its own results: a leg that failed, or a controller that
could not be started again, is written as a `FAIL` and the script ends with a
non-zero code; a run with no failure but with a gap in the coverage ends with
the code of an incomplete run. A signal keeps its own code — 130 for `SIGINT`,
143 for `SIGTERM` — even when the restore failed as well: the failure is on
record in the result file, and the code still says which signal ended the run.

| Exit code | Meaning |
|---|---|
| 0 | every leg passed, was skipped or informed — the run is complete |
| 1 | a leg failed |
| 2 | the matrix was called wrongly |
| 3 | no leg failed, but the run left a gap in the coverage |
| 130 / 143 | the run was interrupted (`SIGINT` / `SIGTERM`) |

The verdict is read after the cleanup, not before it: the cleanup writes a
result of its own when the controller stayed stopped, so the run fails because
of it.

The session resume leg is the launcher leg with an identity: the first run
creates the MCode session and is invocation-scoped, the next two name that
session and have to show the same controller session id, the same MCode session
and the same model. It is the leg that proves the affinity of the controller
and the session of MCode are one thing.

### The container it stops

The container's name arrives from the environment (`QUOTA_ROUTER_CONTAINER`), so
a name alone is not ownership: a typo could name the operator's production
controller. The matrix therefore checks the container's compose labels before
it stops anything —
[deploy/mcode/acceptance-container.py](../deploy/mcode/acceptance-container.py):

| Label | Expected | Default |
|---|---|---|
| `com.docker.compose.project` | `quota-router-acceptance` | `QUOTA_ROUTER_ACCEPTANCE_PROJECT` |
| `com.docker.compose.service` | `quota-controller` | `QUOTA_ROUTER_ACCEPTANCE_SERVICE` |

A container of another project (the operator's own deployment), of another
service, without compose labels, or one that cannot be examined at all, is
refused. The legs that need the controller down are then reported as
`SKIPPED` with the reason — never as a pass, and never by stopping the
container. The same helper starts the container again, with retries, so a
container stopped by this matrix always comes back — and the retries share one
deadline, so a daemon that hangs cannot hold the restore.

Both bounds of the helper — `QUOTA_ROUTER_DOCKER_TIMEOUT` (60 s) and
`QUOTA_ROUTER_RESTORE_TIMEOUT` (the same by default) — have to be whole
seconds between 1 and 3600. A bound of zero would expire before the first
attempt of a restore and leave the controller stopped, and the restore is the
last thing an emergency cleanup does. A configuration that is refused is
therefore refused **before** anything is touched: the helper answers with exit
code 3, names the variable and the range, and the matrix stops no container at
all — the check that asks for the ownership of the container is the first
thing that runs, so the legs that need the controller down are reported as
`SKIPPED` with the reason.

### How the rows are read

The controller's database is SQLite in WAL mode and the controller keeps
writing while the matrix reads it, so the files cannot be copied one by one: a
copy of the main file and a copy of the `-wal` taken at different moments are
not one database, and the mismatch reads as rows that were lost.

The controller therefore takes the snapshot itself, with `VACUUM INTO`, and
verifies the file before it returns it
(`quota-controller backup --path … <target>`). The matrix copies that single
self-contained file out of the container and checks it again on the host
(`pragma integrity_check`). A snapshot that could not be taken or verified is a
**failed read**, never an empty database: the legs report `-1` and say so.
[deploy/mcode/controller-db.py](../deploy/mcode/controller-db.py) owns the whole
reading — the snapshot, the counts and the wait — so the matrix and its tests
share one description of it.

### The catalogue is the guard

The matrix must not spend the operator's weekly subscription quota, and only the
catalogue knows which model a route reaches. So the catalogue is the guard, and
it **fails closed**: a status that could not be read, a status that is not a
status document, a status with no catalogue and an empty catalogue all say
nothing about what a run would spend — and "nothing is known" is not "nothing
is paid". Such a run is `SKIPPED`, never run.

A catalogue that is **damaged** is unknown as well, and the whole of it: one
broken record hides what the models behind it are, so the records are not
filtered but the catalogue is refused. A record is broken when it is not a
record at all, when one of its `alias`, `provider` and `model` is missing, is
not a name or is empty, or when the same alias is named twice. The opt-in does
not lift this: it lifts the refusal of a *paid* model, never the refusal of an
unknown one.

[deploy/mcode/catalogue.py](../deploy/mcode/catalogue.py) holds the rules, so
the matrix and the tests share one description of them. The free tier of Command
Code is the provider's own marker (a model id that ends with `:free`); every
other model of that provider is on the paid tier.

`QUOTA_ROUTER_ALLOW_PAID_MODELS=1` lifts the refusal of a **paid** model and
nothing else: an alias the catalogue does not hold, and a catalogue that could
not be read or is damaged, stay refused. The opt-in may spend a paid model — it
never turns an unknown model into a verifiably safe one.

### One mechanism to end a child

Every long-lived child of the matrix — an MCode run, a launcher call, the stub
server — runs through
[deploy/mcode/harness.sh](../deploy/mcode/harness.sh): in the background, in a
process group of its own, and waited for. The launcher
([run-mcode-route.sh](../deploy/mcode/run-mcode-route.sh)) sources the same
library, so a child of the matrix and a child of the launcher are ended the
same way.

The reason is the trap. A shell that waits for a **foreground** command cannot
run its trap until that command is over, so a `SIGINT` during an MCode request
would keep the run going and the controller would stay stopped until MCode
answered. A background child makes the wait interruptible: the signal reaches
the matrix while it waits for the child, the controller comes back and every
child — MCode and the processes MCode started — is killed with its group.

Ending a group is one sequence, and it ends **the group**, not only its
leader: the soft signal comes first, the whole group gets a bounded grace to
end by itself, and then the kill that cannot be refused goes to the group. A
leader that died on the soft signal while a tool call it started ignored it
would leave that tool call behind — the group is the only thing that reaches
it. The leader is always reaped, so no caller waits for a process that cannot
end, and the whole sequence is bounded, so a signal handler cannot hang.

The same sequence ends what is left of a group whose leader **ended by
itself**. MCode starts tool calls of its own; a tool call that keeps running
after MCode exited would stay behind with nobody to end it, while the launcher
reports that the run is over. So the group of the child is read before the
child is reaped — afterwards its pid may belong to another process — and what
is left of it is ended after the wait. The exit code is the answer of the wait
and is not touched by that: a run that ended with 0 still ends with 0, and the
tool call that stayed behind is gone.

The grace of that sequence has to **bound** the wait, so it is checked where
the harness is loaded — before the matrix stops the container or starts a
child. `HARNESS_GRACE` has to be a number of seconds between 0 and 60: a
grace of `inf` would wait for a child that ignores the soft signal forever,
and the controller would stay stopped while the wait never ends. A grace that
cannot bound the wait is refused with exit code 2 and a message that names the
variable and the range.

### The secrets are not in the arguments

The controller's bearer token and the proxy's master key give access to the
routing API and to the usage ingestion. A process listing shows the arguments
of every process of the machine, so a token in the arguments of `curl` is a
token in the open. Every request therefore goes through
[deploy/mcode/http-request.py](../deploy/mcode/http-request.py): the token is
read from the environment, the header is built inside the helper, and the
arguments of the helper name only the *variable* that holds it. No failure
message of it ever holds a token.

The **url** is in the arguments of the helper, so it is held to the same rule:
a url that names a user name, a password, a query or a fragment is refused
(exit code 2), because the first two are credentials that a process listing
would show and the last two are not part of any endpoint the helper asks. The
messages of the helper name the **server** — scheme, host and port — and never
the url, so a failure message cannot leak what the url held.

The helper is bounded by **one deadline** and by the size of the answer. A
socket timeout bounds a single read, so a server that dribbles its answer out
faster than the timeout would keep the caller waiting for as long as it likes:
the deadline covers the connection, the headers and the body together, and
every step gets only the time that is left of it. The answer is read in
pieces and no longer than the limit, so a server that streams forever cannot
fill the memory of the caller. The helper is used for a status, a decision and
a model listing — small answers — so the limit is small too, and it is not a
helper for inference requests.

### The children end before the controller comes back

The cleanup of the matrix ([deploy/mcode/matrix-cleanup.sh](../deploy/mcode/matrix-cleanup.sh))
ends the children first and starts the controller again afterwards. A signal
arrives while the operator has already asked for the run to stop: the agent
must not keep calling tools through the proxy while the container is being
restored.

A controller that could not be started again is not hidden by `|| true`: the
run keeps its own exit code — a signal still ends it with 130 or 143 — and
the failure is written as its own result row, so the fact that the controller
stayed stopped is on record for whoever reads the diagnostics.

The same is true of the children. A group that is still running after the kill
that cannot be refused is **not** a successful cleanup: the child stays in the
list the harness owns, the group is named as `pid/pgid`, and the cleanup writes
its own `FAIL` row (`children-cleanup`) that says the controller was restored
while those groups were still running. The restore happens anyway — a
controller that stays stopped is worse than a child that runs on — but the run
fails because of it, and the operator sees which groups survived.

### The queue of the usage reports is bounded

The proxy posts the usage report in the background, so a controller that stops
answering would pile the reports up: the queue would grow with the traffic
and the proxy would hold every report in memory. There is **no durable
outbox** here — a report that is not posted is lost — so the limit is what
keeps the memory bounded: at most 64 reports wait for the controller at the
same time, a report above the limit is dropped and logged, and the inference
it describes is served anyway. The accounting is not worth the proxy.

### The container comes back within a budget

The restore of the controller is the last thing an emergency cleanup does, so
it is bounded as a whole: one deadline covers every attempt, every docker call
gets only the time that is left of it, and no attempt is started once the
deadline is gone. A daemon that accepts a command and never answers it cannot
turn the restore into minutes of waiting, and a restore that gives up says
that the controller could not be restored.

### The row of one request, waited for

The proxy posts the usage report in the background, so the row of a request can
arrive after the request itself is over. A reader that looks once would call
that a failure, so the matrix waits for the row — bounded, and with a
diagnostic when it gives up: how many snapshots it took, how many rows the
last one held and why a snapshot failed. The reason of the wait is the reason
of a snapshot that failed on its own: every snapshot gets the time that is
left until the deadline, so on a slow machine the last snapshot is cut short
and says that a command did not answer in the sliver of time that was left.
Such a snapshot says nothing about the database, so it is reported beside the
reason and never replaces it.

The wait is for **this** request, not for the database. The row of a run the
launcher drove is identified by the decision that routed it
(`x-quota-router-decision-id`), so a request of another client cannot change
the count. A count of the whole database would be a count of everybody's rows.
The cancellation leg has no decision to name — it interrupts a run that never
reached the controller — so its rows are identified by the row id the run
started after and by the model it used.

The wait is what the delayed write needs: the test drives the reader against a
database whose row appears only on the third snapshot, and the reader has to
find it.

The timeout is one deadline for the whole wait, not a budget per command: every
docker call of a snapshot gets the time that is left, and the wait stops when
the deadline is reached instead of starting a snapshot that has no time to run
in. A docker that accepts a command and never answers it therefore cannot hold
the wait past the time it was given.

| Leg | Result | What it shows |
|---|---|---|
| agent task (`fast`, `free-coding`) | PASS | a streaming agent turn answered both aliases |
| tool execution (`fast`, `free-coding`) | PASS | the agent wrote the file the prompt asked for |
| session behaviour (`fast`, `free-coding`) | PASS | a second turn ran in the session the first turn created |
| failure behaviour | PASS | the proxy refused the alias (`400`) and the run ended without an answer — no fallback to another model |
| controller route (`fast`) | PASS | the controller's alias ran on MCode through the proxy |
| controller route (`free-coding`) | PASS | the controller's route ran on MCode — the health probe made the provider routable |
| correlation | PASS | the usage row names the decision that routed the run |
| session resume | PASS | two runs that named the same MCode session used the same controller session id and the same model |
| controller outage | PASS | the launcher refused to run |
| malformed decision | PASS | the launcher refused a decision that is not one |
| accounting | PASS | one request produced exactly one usage row |
| cancellation | PASS | the interrupted run ended with exit 130 and left no finished request behind |
| controller down | PASS | the proxy served the model while the controller was down |
| recovery | PASS | the next request was on record again |
| last row | INFO | the row of the last request, for the record |

### The gaps, and the one that was closed

1. **Command Code could not be routed by the controller at all — the health
   stage was the reason.** Closed in this round; the rest are still open. The candidate was eliminated at the
   `provider_health` stage with `health_unknown`: the Command Code adapter was
   polled like any other provider and recorded that the provider documents no
   quota source — which is the observation the unknown-quota opt-in needs — but
   it reported the health as `UNKNOWN` (`NOT_PROBED`), because nothing probed
   Command Code. The opt-in relaxes the *quota* stage only, and it never
   overrides another hard constraint.

   **Fixed in this round.** The health of that provider is now observed
   separately from its quota, by the documented model listing
   (`GET https://api.commandcode.ai/provider/v1/models`, the catalogue
   endpoint: no inference, no balance). The probe is opt-in by configuration —
   without `QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY` nothing is probed and
   the health stays unknown, so a deployment that never mentions the key keeps
   exactly the behaviour above. With the key the controller sees `HEALTHY` when
   the provider answers and `UNAVAILABLE` when it does not, and the quota stays
   `UNKNOWN` either way: a probe never produces a quota. See
   [docs/unknown-quota-opt-in.md](./unknown-quota-opt-in.md#the-health-stage-observes-command-code-separately).

   The matrix leg for that alias now tells the three apart: a route that ran is
   a `PASS`, no route is a `GAP` that names the controller's own state for the
   provider, and anything else is a `FAIL`. In the run of 2026-12-02 the leg is
   a `PASS`: the controller routed the Command Code alias and the run answered.
2. **The Command Code free tier is not a reliable dependency.** Earlier on
   the same day the same alias answered `429` (`rate_limited_error`, "Upstream
   model provider is temporarily unavailable") from this host, and the free
   tier carries a daily request cap. The requests of this run succeeded; a
   provider-side 429 is recorded as a provider failure, never as a pass.
3. **The cancellation leg counts no finished request, and the cancelled
   attempt itself is on record.** The interrupted run ended with exit 130, and
   no usage row of the run was counted as a finished one. The proxy-origin
   channel did report the attempt: it is on record as `CANCELLED` with the
   stream state `interrupted` and no token counts, because a cancelled stream
   yields no usage object. What is missing there is the count, not the attempt.
4. **An alias the proxy does not serve costs the whole timeout.** The proxy
   answers `400 Invalid model name` at once, but MCode keeps the turn alive
   until the run's own timeout expires (60 s in the matrix). The run does
   fail — it never answers with another model — but it fails late, and the
   operator waits for the timeout instead of an error.

## The runbook

The acceptance run needs its own compose project so the operator's running
deployment is untouched.

```sh
# 1. A private directory outside the repository for the generated secrets.
umask 077
mkdir -p ~/.cache/quota-router-tmp/acceptance
cd ~/.cache/quota-router-tmp/acceptance
printf 'LITELLM_MASTER_KEY=%s\nQUOTA_ROUTER_AUTH__TOKEN=%s\n' \
	"$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .secrets.env

# 2. The credentials of the operator, read from the shell's own file.
set -a; . ~/.bashrc; set +a
export MINIMAX_TOKEN_PLAN_KEY="$MINIMAX_API_KEY"
export COMMAND_CODE_API_KEY="$COMMANDCODE_API_KEY"
. .secrets.env
export LITELLM_MASTER_KEY QUOTA_ROUTER_AUTH__TOKEN

# 3. The stack, on ports that are not the deployment's own.
docker compose -p quota-router-acceptance -f deploy/compose.yaml \
	-f ~/.cache/quota-router-tmp/acceptance/compose.override.yaml up -d --build
```

The override file mounts
[deploy/mcode/acceptance-controller-config.yaml](../deploy/mcode/acceptance-controller-config.yaml)
into the controller, publishes the controller on `127.0.0.1:18091` and the
proxy on `127.0.0.1:14011`, and reads every key from the environment — no
secret is written into a file. The proxy-origin channel of the usage callback
is opened with `QUOTA_ROUTER_PROXY_ORIGIN=fast=minimax,free-coding=commandcode`.

The acceptance stack runs the controller in `active` mode: the launcher and the
session affinity can only be measured where the controller really chooses the
route. `deploy/compose.yaml` sets `QUOTA_ROUTER_ROUTING__MODE: manual` in the
controller's environment, so the override has to set
`QUOTA_ROUTER_ROUTING__MODE: active` — the environment wins over the mounted
configuration file. This is a test fixture; the operator's own deployment
stays in `manual`.

Then the matrix:

```sh
export QUOTA_ROUTER_BASE_URL=http://127.0.0.1:18091
export LITELLM_BASE_URL=http://127.0.0.1:14011
export MCODE_BIN=$(command -v mcode)
export QUOTA_ROUTER_CONTAINER=quota-router-acceptance-quota-controller-1
deploy/mcode/acceptance-matrix.sh
```

Without `QUOTA_ROUTER_CONTAINER` the accounting, cancellation and recovery
legs are reported as `SKIPPED` instead of being guessed. With it, the container
is stopped only when its compose labels name the acceptance project; the
operator's own deployment is refused, and the legs that need the controller
down are `SKIPPED`.

## What is not verified

- **Structured output** was never exercised on either alias.
- **The context window of `fast`** was not measured: the proxy reports no
  `max_input_tokens` for `minimax/MiniMax-M2.7`, so the catalogue claims none.
  MCode's own model metadata says 204800, but that is the vendor's number,
  not a measurement of this deployment.
- **The MCode-native protocol.** Every run used `openai-completions`. MCode
  also speaks `anthropic-messages` and `openai-responses`; those paths were
  not measured against the proxy.
- **A long-running session.** The session leg is a second turn, not a long
  conversation with compaction. The resume leg proves that the controller's
  affinity and MCode's session are the same id over consecutive runs, not that
  a long conversation survives compaction.
- **The operator's own deployment** was not exercised at all: the acceptance
  run is a separate stack.
