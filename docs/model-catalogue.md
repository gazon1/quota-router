# Model catalogue and capability registry

Issue: [gazon1/quota-router#15](https://github.com/gazon1/quota-router/issues/15)
Code: [internal/config/config.go](../internal/config/config.go), [catalogue.go](../internal/config/catalogue.go), [verify.go](../internal/config/verify.go)
Evidence: [compatibility matrix](./provider-compatibility.md), [API verification](./minimax-api-verification.md)

The catalogue is `catalogue.aliases`: a routing alias mapped to the entry the
gateway serves under that name. It is the only place model ids come from — the
controller never calls a provider's `/models` to discover or invent one. This
extends the configuration from #7 rather than adding a second source, so
precedence, secret handling and validation errors are the ones already documented
in [README.md](../README.md).

```yaml
catalogue:
  aliases:
    free-coding:
      model: commandcode/stealth/glyph-cluster:free
      deployment: commandcode-account-a/stealth/glyph-cluster:free
      context_limit: 256000
      capabilities:
        streaming: supported
        tool_calling: supported
        structured_output: unsupported
      tasks: [coding]
    fast:
      model: minimax/MiniMax-M2.7
      deployment: minimax-account-a/MiniMax-M2.7
      capabilities:
        streaming: supported
        tool_calling: supported
        structured_output: unsupported
      tasks: [coding]
```

| Field | Meaning |
|---|---|
| `model` | The canonical model id, exactly `<provider>/<model>`. Provider = its prefix, alias = the map key, so neither is repeated. |
| `deployment` | Required for every enabled alias. The gateway deployment identity, `<provider>-account-<account>/<model>`: the provider instance and the model the gateway dispatches to. It may differ from `model` when the gateway serves the same model under a routing alias. |
| `enabled` | Default `true`. `false` keeps the entry configured but out of routing. |
| `context_limit` | Verified input window in tokens. `0` = unverified; a request constraint never relies on it then. |
| `capabilities.streaming`, `.tool_calling`, `.structured_output` | `supported`, `unsupported`, or absent = unverified. |
| `tasks` | Task classes this model suits, for example `coding`. |
| `unavailable` | Optional recurring weekly windows during which routing must not select the model. Absent or empty = no time-based restriction. |

## Canonical identity

The catalogue entry names one model in three namespaces, and the controller
keeps them apart:

| Namespace | Example | Field |
|---|---|---|
| Client alias | `fast` | the map key |
| Canonical model id | `minimax/MiniMax-M2.7` | `model` |
| Gateway deployment identity | `minimax-account-a/MiniMax-M2.7` | `deployment` |
| Canonical provider id | `minimax` | the prefix of `model` |
| Canonical upstream model id | `MiniMax-M2.7` | the rest of `model` |

The canonical provider and upstream model ids are derived, not configured a
second time, so an entry cannot name two providers at once. They are the key
every local request budget is counted against, so two aliases that reach the
same upstream model share one counter.

The full identity rules, the disabled-state rules and the consumer projections
are in [canonical-registry.md](./canonical-registry.md).

## Explicit deployment identity

The gateway dispatches to a deployment identity, not to a model name, so an
enabled catalogue alias **must** set `deployment`; the controller rejects the
configuration at startup if it is missing. A disabled alias may omit it because
it cannot be selected.

```yaml
catalogue:
  aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: minimax-account-a/MiniMax-M2.7
```

Do not copy `model` into `deployment` automatically: the public model name,
the routing alias and the gateway deployment identity are distinct namespaces.
The deployment identity names the account the request goes out with, because one
provider instance is one account and one key. The shipped `fast` and
`free-coding` pairs are checked by `internal/config/deployment_identity_test.go`
against `config.example.yaml`.

Environments cannot hold a YAML sequence, so `...TASKS=coding,reasoning` is split
on commas. The variable names are in [README.md](../README.md#environment-variables).
`unavailable` is **file-configured only**: it nests a list inside a list, and
inventing an environment encoding for that would be lossy, so no variable sets it.

## Recurring unavailability windows

An alias may declare recurring local-time windows during which routing must not
select it (issue #72). This is a hard constraint, not a preference:

```yaml
catalogue:
  aliases:
    free-coding:
      model: commandcode/stealth/glyph-cluster:free
      unavailable:
        timezone: Asia/Yerevan
        windows:
          - days: [saturday, sunday]
            start: "02:00"
            end: "06:00"
          - days: [monday]
            start: "12:00"
            end: "14:30"
```

- `timezone` is an IANA name and is required when `windows` is set. Without it
  the schedule would silently depend on the host's zone, so it is a startup
  error. The zone database is embedded ([`time/tzdata`](https://pkg.go.dev/time/tzdata)),
  so a container image without `/usr/share/zoneinfo` still resolves it.
- `Local` is rejected even though Go's `time.LoadLocation` accepts it: it
  resolves to the zone of the host process, so one configuration would cover
  different hours on a UTC server and on an operator's laptop. `UTC` and real
  IANA names such as `Asia/Yerevan` are accepted.
- `days` are weekdays the window starts on. `start` is inclusive, `end` is
  exclusive, both `HH:MM` wall clock.
- `start` after `end` is an overnight window that runs into the next day: the
  example above covers Friday 23:00 through Saturday 02:00. Equal values are
  rejected — they name an empty (or endless) window, never a useful one.
- `time.LoadLocation`, `time.Parse("15:04")` and the weekday parser do the
  parsing; nothing here adds a cron expression, a scheduler, a background
  goroutine or persisted schedule state.

`Unavailable.WindowAt(now)` is the whole evaluator: a pure function of the config
and an explicit instant. Routing passes the decision's own `SelectState.Now`, so
a decision is replayable and policy code never reads the wall clock.

The selector applies it in a `model_availability` stage right after
`capabilities` and before the pin is resolved, so it is a hard constraint for
every entry point at once: session affinity cannot hold a session on a model that
entered its window, and `override.model_alias` is rejected as ineligible rather
than silently honored. The rejection is durable (it says something about the
route, not about a missing observation), and the reason names the schedule so an
operator can read why a candidate was skipped:

```
model unavailable by configured schedule (Asia/Yerevan saturday,sunday 02:00-06:00): 2026-11-28T00:30:00Z
```

Nothing schedules the return: the next decision evaluates the clock again, so a
model participates normally as soon as its window ends. If every candidate is
inside a window the decision has no route, which `POST /v1/routing/select`
reports as the existing `409`.

Validation runs at startup and reports every broken window at once, naming the
setting path (`catalogue.aliases.<alias>.unavailable.windows[<n>].start`) and
never echoing the configured value.

## Unknown capabilities are conservative

A capability is tri-state, and only an explicit `supported` satisfies a request:

| Catalogue says | `Requirements{Streaming: true}` |
|---|---|
| `supported` | matches |
| `unsupported` | excluded |
| absent (unverified) | **excluded** |

That is the whole point of a separate `unknown` state: a model nobody measured
must not silently answer a request that needs the capability. So an entry that
claims nothing is eligible only for a request that requires nothing.

`Config.Candidates(Requirements)` applies this together with `enabled` and
returns aliases in sorted order, so identical configuration and requirements
produce the same candidate list for #17 to rank.

```go
cfg.Candidates(config.Requirements{
    ToolCalling: true,
    Tasks:       []string{"coding"},
})
```

## The entitlement of the account

The catalogue says which model the operator wants to route to. It does not
say whether the *account* of the provider may use that model: that is a fact
about the account, and it is declared apart (issue #232).

```yaml
providers:
  minimax:
    entitlement:
      MiniMax-M2.7: granted
      MiniMax-M2.1: denied
```

The key is the upstream model id, so the same upstream model reached through
two aliases is judged once. The value is `granted`, `denied` or `unknown`.

| Entitlement | Meaning | Effect on the routing |
|---|---|---|
| `granted` | the account may use the model | none: the model is a candidate |
| `denied` | the account may not use the model | the model is not a candidate |
| `unknown` (declared) | nobody established it | the model is not a candidate: an unknown entitlement is not a permission |
| `unknown` (a model nobody declared) | nobody declared it | none: the model keeps its place, as in the catalogues that predate the entitlement |

The unknown state is the honest one and it is never a positive authorization
signal: an entitlement that could not be established is not a permission, so
an operator who writes `unknown` explicitly keeps the model out of the
routing candidates. A model nobody declared keeps its place instead, because
the absence of the field is not a statement about the account: a deployment
that declares no entitlement at all keeps the behaviour it had before the
entitlement existed.

The discovery never writes the entitlement and never infers it from a model
listing: a listing says that a model was seen, not that the account may use
it. See [model-discovery.md](./model-discovery.md).

## The gateway configuration is a projection of the catalogue

The model ids of the deployment live in one place. The gateway configuration is
generated from the catalogue by `cmd/bifrost-config`, not written beside it:
the generator refuses to write a document that does not match the catalogue it
read, and its check mode compares the committed file with the projection and
fails when the two differ.

```
go run ./cmd/bifrost-config --config deploy/bifrost-config.source.yaml --out deploy/bifrost-config.json --check
```

An alias the gateway does not know therefore cannot exist, and a deployment
identity that does not match the catalogue is a startup error rather than a
request-time surprise.

## What is claimed here, and why it is minimal

Capabilities in [config.example.yaml](../config.example.yaml) are what
[the compatibility matrix](./provider-compatibility.md) measured through
the pinned gateway, not what a provider's documentation advertises:

- Command Code `stealth/glyph-cluster:free`: chat completions, SSE streaming and
  tool calls returned `200`; `structured_output` was never exercised, so it is
  `unsupported` rather than assumed.
- `context_limit` values come from the `max_input_tokens` that `GET /v1/models`
  reported for the same ids.
- MiniMax `MiniMax-M2.7`: a streaming agent turn and a tool call (a file write)
  returned a finished answer, both driven by MiniMax Code as the client against
  the Token Plan key, so `streaming` and `tool_calling` are `supported` and
  `structured_output` stays `unsupported` — it was never exercised. The
  gateway reports no `max_input_tokens` for this id, so no `context_limit`
  is claimed either; the documented 1M window belongs to M3.1-Flash/M3, not to
  this one.

So the shipped example is honest rather than optimistic, and the conservative rule
above means an unmeasured model is simply never selected for a job it cannot prove
it does. The MiniMax measurements are in
[docs/provider-compatibility.md](./provider-compatibility.md).

## Limitations

- **The discovery is optional and per provider.** A provider with a documented
  model-list API may have its catalogue verified against it
  ([docs/model-discovery.md](./model-discovery.md), #226); a provider without one
  keeps the ids the catalogue names, and the catalogue is then the source of truth
  (#228). A discovered id is not routable until an operator puts it in the
  catalogue: the discovery reports, the operator decides.
- **The catalogue is not checked against a live provider.** The gateway
  configuration is generated from it and the deployment identities are validated
  at startup, but nobody asks the gateway which models it serves, so a model the
  account no longer offers is caught at request time.
- **No period re-check.** Verification runs at startup only; a health-check
  re-check is a later change.
- **`tasks` are a free vocabulary at the catalogue layer.** Validation rejects an
  empty class but not an unknown one. Agent-supplied routing request task
  classes are defined and validated in
  [docs/routing-request.md](./routing-request.md) (#16); selection policy
  decides whether a class has effect (#17).
- **Static priority is configured separately.** Provider and per-provider model
  ordering lives in `routing.providers` (#53, [routing-priorities.md](./routing-priorities.md));
  selection is #17. This package only answers "which aliases may serve this
  request".
