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
