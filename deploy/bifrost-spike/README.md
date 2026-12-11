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
| `stub.py` | Controller + two-instance upstream double; records routing metadata only |
| `config.stub.example.json` | Two one-key provider instances for the local proof |
| `config.commandcode.example.json` | Two instance-qualified CommandCode provider entries |
| `probe.py` | Multi-instance, retry, fallback and decision-reuse matrix |
| `run-spike.sh` | Builds the static image and runs the proof |
| `codex-router-hook.mjs` | Reference per-dispatch Codex Router hook |
| `codex-router-hook.config.example.json` | Hook configuration: the managed and the unmanaged provider lists |
| `codex-router-dynamic-hook.patch` | Patches the pinned Codex Router revision with the hook |

The decision identity travels in two HTTP headers: `x-quota-decision-id` and
`x-quota-session-id`. They are the embedded plugin defaults, the reference
hook emits them, and the example gateway configs do not rename them.

The hook classifies every provider explicitly. A provider in
`managed_providers` gets a Controller decision per dispatch; a provider in
`unmanaged_providers` keeps the ordinary Codex Router path. A provider in
neither list is refused before the dispatch, so a typo in the configuration
cannot open the managed path. The lists come from the hook configuration file
or from `QUOTA_ROUTER_MANAGED_PROVIDERS` and
`QUOTA_ROUTER_UNMANAGED_PROVIDERS`.

The usage event of one provider attempt is delivered to the Controller by the
embedded plugin alone. The contract of the delivery is explicit:

- an attempt of a request that is not a stream and that the provider reported
  without any usage produces no event at all, because there is nothing to
  account for and no count is invented;
- a stream attempt stays observable even without counts, because the end of a
  stream and its interruption are information that only the event carries;
- a failed attempt stays observable for the same reason: its error class is
  the information of the event;
- the event is delivered on a budget of its own
  (`usage_delivery_timeout_seconds`), not on the context of the inference, so
  a cancelled request still reports the usage that the provider produced, and
  the retries of one event share that budget;
- a retryable failure (a network error, 429 or 5xx) is retried a bounded
  number of times with the same request id, the same attempt and the same
  payload, and every other failure is terminal and never reported as
  delivered.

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

The embedded hook tests run during the image build with:

Run:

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
