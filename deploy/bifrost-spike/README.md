# Bifrost #168 spike

Spike evidence for [issue #168](https://github.com/gazon1/quota-router/issues/168).
The architecture decision is recorded in
[`docs/bifrost-evaluation-adr.md`](../../docs/bifrost-evaluation-adr.md); this
directory is not production deployment configuration.

The gateway is a **statically compiled Bifrost binary with the quota-decision
hook embedded**. It does not load a dynamic `.so` plugin.

| File | Purpose |
|---|---|
| `embedded/quota_decision/` | Embedded Go hook and its validation tests |
| `embedded/plugins.patch` | Registers the embedded hook in Bifrost's built-in plugin switch |
| `Dockerfile.embedded` | Static Bifrost build with the real UI and embedded hook |
| `stub.py` | Controller + two-instance upstream double (Litestar, served by Uvicorn); records routing metadata only |
| `Dockerfile.stub` | The image of the double; it carries the locked environment of the proofs |
| `image-check.py` | The readiness of a gateway and its dashboard, read by HTTPX |
| `stub.py` | Controller + two-instance upstream double (Litestar, served by Uvicorn); records routing metadata only, never a credential or a prompt, and refuses a usage event it cannot identify |
| `e2e-published.py` | Proof of the published image: the contract of the gateway end to end, the stream, the burst and the shutdown |
| `e2e-spool.py` | Proof of the spool of the published image: the durability of the events of the usage |
| `e2e-crash.py` | Proof of the crash matrix of the spool against the image |
| `harness.py` | The observations, the deadlines and the cleanup of the two proofs |
| `test_harness.py` | The tests of the harness: every request is bounded in time, every port of a run is a port of that run |
| `test_stub.py` | The tests of the double: the answers the proofs measure |
| `test_freshness.py` | The tests of the freshness of the spool and of the cleanup of the proofs |
| `permission-answer.py` | Reads the answer of the permission probe, and nothing else |
| `check-image.sh` | The checks of an image: a static binary, the UI, the proof of the gateway |
| `compare-report.py` | The comparison of the report of a proof with the committed fixture, and the two commands that show and write the difference. The write is atomic, and it refuses a report that is not a passed proof, a report with a check that did not pass, or a fixture that is the report itself |
| `preflight.py` | The contract preflight of the proofs: the reports are built by the real producers and compared with the committed fixtures by `compare-report.py`, without Docker and without an image |
| `test_preflight.py` | The tests of the preflight: every fixture is checked, and a report that does not match its fixture is a failure |
| `summary.py` | Writes the section of the summary of the run of one proof domain: the verdict, the check that failed, the artifact, the commits and the command that reproduces it |
| `check-freshness.sh` | The freshness guard of a pull request: the branch has to carry the base of the pull request, because a rerun of an old commit is not evidence |
| `../run-bifrost-ci.sh` | The one local entry point of the proofs: `image-check`, `spool`, `crash`, `conformance`, `managed-path`, `overlay`, `reports` and `all`. The CI calls the same script, so the command of the summary reproduces the run |
| `../bifrost_proofs/failure.py` | The shared failure of the proofs: the redacted output of stdout and of stderr, the bounded detail, the annotation of the run and the command that reproduces the failure |
| `check-reproducible.sh` | Two builds of one commit produce the same digest |
| `checkout-upstream.sh` | The checkout of the pinned upstream source of the image |
| `publish-gate.sh` | May this run publish? Only a merge into `main` publishes |
| `image-inputs.txt` | The inputs of the image: the files a change of which republishes |
| `publish-decision.sh` | Can the artifact of this run differ from the published one? |
| `publish-digest.sh` | The identity of the artifact: the digest of the manifest of the image |
| `manifest-digest.py` | Reads the digest of the image out of the index of a publication |
| `pin-permission.sh` | May the token of this run open the deployment pin? |
| `config.stub.example.json` | Two one-key provider instances for the local proof |
| `config.commandcode.example.json` | Two instance-qualified CommandCode provider entries |
| `probe.py` | Multi-instance, retry, fallback and decision-consumption matrix |
| `../bifrost-conformance/` | The conformance of **every** provider of the catalogue: one double and one credential per instance |
| `../bifrost-e2e/` | The proof of the managed path: the reference hook, the real Controller, the gateway and the provider |
| `../bifrost_proofs/` | The locked environment of the proofs: HTTPX, httpx-sse, Litestar, Uvicorn, AnyIO and pytest |
| `run-spike.sh` | Builds the static image and runs the proof |
| `codex-router-hook.mjs` | Reference per-dispatch Codex Router hook |
| `codex-router-hook.config.example.json` | Hook configuration: the managed and the unmanaged provider lists |
| `codex-router-dynamic-hook.patch` | Patches the pinned Codex Router revision with the hook |

## The inputs of the image

The publication publishes nothing when the artifact of the run cannot differ
from the published one. The inputs of the image are the files that
`image-inputs.txt` names, and the list is a file of the repository, so it can
be read and proven instead of being described. The files fall into three
groups, and the difference matters:

- **The bytes of the image.** `bifrost-source.lock` pins the upstream
  commit the gateway and the UI are built from, `checkout-upstream.sh` is
  the way that source is taken out of its repository and checked against
  the lock file, `Dockerfile.embedded` is the build, and `embedded/` holds
  the hook sources the build copies into the image. A change of one of them
  can change the bytes of the artifact.
- **The proof of the image.** `deploy/bifrost-config.json` is the
  configuration the gateway runs, and the proof of the published digest ran
  with it. A change of it does not change the bytes of the image, and it
  republishes because the proof of the published digest was made with the
  other one.
- **The parameters of the build.** `.github/workflows/bifrost-image.yml`
  names the context, the build arguments, the platforms, the settings of
  BuildKit, the provenance and the SBOM. A change of it can change the bytes
  of the artifact even when no file of the build changes.

The scripts of the publication (`publish-decision.sh`, `publish-digest.sh`,
`manifest-digest.py`, `pin-permission.sh`, `check-reproducible.sh`) are
none of the three: a change of them changes how the publication decides and
proves, and not what the image is. The workflow is an input of the image and
not a decoration of the publication, because it decides how the image is
built.

The decision compares the trees of Git: the inputs of the commit that the
pin names and the inputs of the commit of the run. Every unknown publishes:
an unknown published commit, a failed comparison and a missing list. Only a
proven identity of the inputs publishes nothing.

## The image is a function of its source

`check-reproducible.sh` builds the image twice and compares the digests of
the two manifests. The property it proves is a property of the environment
of the runner: two builds of one commit there produce the same manifest. It
is not a promise that the same commit yields the same bytes on another
machine in another year, because the packages of the base image come from a
network index that moves.

What the build keeps out of the bytes of the image is the part this
repository controls:

- The exporter of the layers rewrites the timestamps of the layers to the
  epoch of the build, so a layer carries no moment of the build.
- The binary is built without a stamp of the checkout, so a dirty tree
  cannot make two builds of one commit differ.
- The entry of the shadow of the user of the image carries no date of the
  build: `adduser` writes the day of the build into it, and the build sets
  the date of the entry to the epoch. Without that, an image built on
  another day is another image, and the proof fails at midnight.

The proof names the cause when it fails: the layer that differs, the file of
that layer and the byte of that file where the two builds differ.

## The delivery of the usage events

The spool of the gateway is a durable queue and the Controller deduplicates
what it receives. The guarantee is therefore two guarantees and not one:
the delivery is at-least-once, and the handling of the Controller is
idempotent on the identity of the attempt (`request_id` + `attempt`, with
`attempt_id` checked). A repeated delivery of one event is one observation
of the Controller, and a repeated identity with another content is refused as
a conflict instead of overwriting the stored one. The proof of the crash
matrix redelivers the events of the spool on purpose, so the double of the
Controller holds the same contract and can prove it.

The decision identity travels in two HTTP headers: `x-qr-did` and
`x-qr-sid`. They are the embedded plugin defaults, the reference hook emits
them, and the example gateway configs do not rename them. The short names are
not cosmetic: the Codex Router refuses to forward a header whose name looks
like a credential (`session`, `token`, `key`, `auth`), so a longer name for
the session identity is rejected by the router before the gateway sees it.

The hook performs one call per dispatch: `POST /v1/routing/select` returns the
decision id, and the hook passes that id and the session id on to the
gateway. The gateway reads the authoritative decision document itself and
consumes the decision at the Controller, then installs the provider and the
model of the chosen deployment, so the deployment is resolved in exactly one
place.

The decision is one-shot. The gateway checks the identity and the freshness of
the decision, consumes it with `POST /v1/alias/decisions/{id}/consume` and only
then dispatches. The Controller owns the consumption record, so a replayed
decision and the loser of a race are refused before any provider is called. An
ambiguous answer of the consumption (a `5xx`, a timeout, a lost connection)
is refused the same way and the decision is not consumed again: a new dispatch
needs a new decision, and the hook acquires one per dispatch.

The hook is configured by one JSON file and by the environment:

| Setting | Environment | File | Meaning |
|---|---|---|---|
| `QUOTA_ROUTER_HOOK_FILE` | yes | - | Path of the configuration file. Without it the hook reads `<home>/.codex/codex-router/quota-hook.json` |
| `QUOTA_ROUTER_URL` | yes | `url` | Base URL of the Controller |
| `QUOTA_ROUTER_TOKEN` | yes | `token` | Bearer token of the Controller |
| `QUOTA_ROUTER_ALIAS` | yes | `alias` | The alias the dispatch asks the Controller for |
| `QUOTA_ROUTER_MANAGED_PROVIDERS` | yes | `managed_providers` | The provider ids whose dispatch goes through the Controller |
| `QUOTA_ROUTER_UNMANAGED_PROVIDERS` | yes | `unmanaged_providers` | The provider ids that keep the ordinary Codex Router path |
| `QUOTA_ROUTER_TIMEOUT_MS` | yes | - | Deadline of one Controller call, 5000 ms by default |

The deadline of the Controller call is bounded and the cancellation of the
client stops it, so a hung Controller cannot hold a dispatch. The deadline
covers the whole answer of the Controller, the body included: a Controller
that sends the headers and then hangs on the body is not waited for either. A
configuration that cannot be read or parsed is reported with its reason
instead of becoming an empty configuration.

The hook classifies every provider explicitly. A provider in
`managed_providers` gets a Controller decision per dispatch; a provider in
`unmanaged_providers` keeps the ordinary Codex Router path. A provider in
neither list is refused before the dispatch, so a typo in the configuration
cannot open the managed path. The lists come from the hook configuration file
or from `QUOTA_ROUTER_MANAGED_PROVIDERS` and
`QUOTA_ROUTER_UNMANAGED_PROVIDERS`.

The decision is acquired before the dispatch of a generic provider reaches its
upstream, and the websocket transport of a managed provider is refused before
the connection is opened. The identity of the decision travels in the headers
of an HTTP request, and a websocket handshake has no place for them yet, so a
managed websocket request is refused instead of reaching an upstream without a
decision. The websocket transport of an unmanaged provider is untouched.

The patch changes the dispatch of a managed provider only. The session and the
thread of the caller belong to the router, and the generic provider boundary
refuses them, so they are kept off the upstream request of a managed
dispatch, where the identity of the decision takes their place. An unmanaged
provider keeps the ordinary passthrough: its headers are not changed, no
decision governs it and the Controller is not asked for anything.

The usage event of one provider attempt is delivered to the Controller by the
embedded plugin alone. The contract of the delivery is explicit:

- every attempt produces one event, including a successful non-streaming
  attempt for which the provider reported no usage;
- missing usage leaves the token counts and their provenance out of the event;
  no count is invented and a missing count does not become zero;
- a stream attempt and a failed attempt carry their outcome and stream state
  even without counts;
- the event is delivered on a budget of its own
  (`usage_delivery_timeout_seconds`), not on the context of the inference, so
  a cancelled request still reports the usage that the provider produced, and
  the retries of one event share that budget;
- a retryable failure (a network error, 429 or 5xx) is retried a bounded
  number of times with the same request id, the same attempt and the same
  payload, and every other failure is terminal and never reported as
  delivered.

The provider invocation carries the same dispatch identity. The embedded hook
uses Bifrost's public `schemas.BifrostContextKeyExtraHeaders` extension point
to set `X-Quota-Request-ID` and `X-Quota-Attempt` on the upstream request. The
values come from the request state bound before admission, not from either
incoming header: a caller-supplied value under the same name is replaced. The
Controller admission and the usage event carry the same pair, with the
Controller's opaque `attempt_id` linking the admission to the usage row. A
retry keeps the request id and advances the attempt number.

CommandCode's native Responses stream has a provider-side framing defect for
the large tool echo of a real Codex CLI request: it truncates an event's JSON
and starts the next `event:` inside it. The managed streaming route therefore
sets `responses_stream: false` and lets Bifrost adapt the upstream Chat
Completions stream back into a Responses stream for Codex. Native non-streaming
Responses remains enabled. This is the same Chat Completions capability already
used by the LiteLLM baseline, not a second router or a hidden fallback.

The outcome of a failed attempt says what is known about it. A refusal that
the contract of the provider proves is a failure before the first token: the
provider rejected the request before it worked on it. For the provider of the
spike these statuses are 400, 401 and 403, and the list is explicit because a
status alone is no proof. Every other status is ambiguous: a client error the
contract does not name (408, 409, 499) may follow work that was already done,
and a server error of the provider certainly may, so such an attempt proves
nothing about the spend. A rate limit (429) is ambiguous as well: the
documentation of the provider calls it a rate limit of the upstream and asks
for a retry with a backoff, but it does not say that the request was refused
before it was billed, so it stays a rate limit and not a proven refusal. A
timeout and a broken connection are ambiguous as well, an interrupted stream
is a partial stream, and a cancelled attempt is a cancellation. The
`stream_state` is based on whether a chunk actually reached the caller, not on
whether the request asked for streaming: a cancellation or timeout before the
first chunk is `not_streamed`, while the same failure after a chunk is
`interrupted`. A network failure becomes `PARTIAL_STREAM` only after that first
chunk.

The contracts are covered by tests that do not need Docker or a provider:

```sh
# the reference hook: managed providers fail closed, sessions stay separate
node --test deploy/bifrost-spike/codex-router-hook.test.mjs

# the gateway side: hook -> HTTP request -> plugin -> Controller -> deployment
cd deploy/bifrost-spike/embedded && go test ./quota_decision/

# the cross-boundary contract: hook, patch and gateway configs agree
go test ./deploy/bifrost-spike/
```

The CI job `bifrost-contract` runs the three suites above and adds the pinned
Codex Router revision the reference patch is written against, so the check
that the router forwards the decision headers cannot be skipped.

The same job runs the preflight (`preflight.py`): the reports are built by the
real producers and compared with the committed fixtures, so a contract that
drifted is found before a single Docker image is built.

The double of the Controller and of the upstream (`stub.py`) is a Litestar
application served by uvicorn, the same framework the provider double of the
end-to-end deployment uses (`deploy/e2e/stub_provider.py`). The proofs talk
to it and to the gateway with httpx, so the proofs carry no hand written
HTTP client and no hand written HTTP server. The versions are pinned: a
proof that changes with the day is not a proof. The locked environment of the
proofs carries them all: see "The environment of the proofs" below.

```sh
git clone --depth 1 --branch transports/v2.9.0 \
  https://github.com/maximhq/bifrost.git /tmp/bifrost-2.9.0
BIFROST_SRC=/tmp/bifrost-2.9.0 sh deploy/bifrost-spike/run-spike.sh
```

The script requires Docker with Buildx, writes only
`docs/fixtures/bifrost/spike-report.json`, and does not use the real CommandCode
credential. The real-provider checks are recorded separately in
`docs/fixtures/bifrost/commandcode-compatibility.json`.

The embedded hook tests run during the image build with:

```sh
go test ./bifrost-http/quota_decision/
```

## The environment of the proofs

The proofs of the gateway are Python: HTTPX clients, a Litestar and Uvicorn
double of the provider, AnyIO task groups and pytest for the tests. The
versions of the libraries are locked in `deploy/bifrost_proofs/uv.lock` and
installed with `uv`, so every run of a proof measures the same libraries:

```sh
uv sync --frozen --project deploy/bifrost_proofs
cd deploy/bifrost_proofs && .venv/bin/python -m pytest -q
```

The shell harnesses of the proofs (`run-spike.sh`, `check-image.sh`,
`cancel-check.sh`) use the environment of the repository when it is there and
the Python of the machine otherwise, and they carry no HTTP logic of their
own: the requests are made by the client of HTTPX.
