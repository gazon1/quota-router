# The canonical provider and model registry

Issues: [gazon1/quota-router#157](https://github.com/gazon1/quota-router/issues/157),
[#15](https://github.com/gazon1/quota-router/issues/15)
Code: [internal/config](../internal/config), [internal/settings](../internal/settings)
Field table: [model-catalogue.md](./model-catalogue.md)

## One source

There is exactly one place a provider or model identity comes from: the typed
Go configuration, `litellm.model_aliases` plus the `providers` section. It is
loaded once, validated once and converted once into the runtime catalogue
([internal/settings.Catalogue](../internal/settings/catalogue.go)).

Everything else is a projection of that catalogue:

| Consumer | What it holds | Who owns it |
|---|---|---|
| LiteLLM `model_list` | the model names and deployment identities the proxy serves | LiteLLM, checked against the catalogue |
| The routing decision | the alias, the provider and the deployment | Go |
| The published deployment snapshot | the deployments a plugin may narrow | Go |
| Local request budgets | the canonical provider and upstream model | Go |

No second catalogue exists. There is no database-backed model catalog, no
runtime discovery and no guessed model: a model the configuration does not name
is a model the controller does not route to.

## The identity namespaces

Several names refer to one model, and they are not interchangeable. The
catalogue keeps them apart, and the type system keeps them apart:

| Name | Example | Where it lives |
|---|---|---|
| Client alias | `fast` | the key of `litellm.model_aliases` |
| LiteLLM model name | `minimax/MiniMax-M2.7` | `model` in the catalogue entry |
| LiteLLM deployment identity | `openai/MiniMax-M2.7` | `deployment` in the catalogue entry |
| Canonical provider id | `minimax` | the prefix of the model name |
| Canonical upstream model id | `MiniMax-M2.7` | the rest of the model name |
| Display name | whatever the provider calls it | nowhere: it is not an identity |

The canonical provider id and the canonical upstream model id are **derived**,
not configured a second time. A provider id is the prefix of the model name and
the upstream model id is the rest, so an entry cannot name two providers at
once and cannot drift from the name LiteLLM serves.
[internal/settings.Identity](../internal/settings/identity.go) is that pair, and
it is the key every local budget is counted against.

The deployment identity is a separate namespace on purpose: it is
`litellm_params.model`, and it carries the request path the proxy uses
(`openai/`, `anthropic/`). It is compared with the decision the request-scoped
alias handoff enforces, and it is not a quota identity.

## Capabilities stay conservative

A capability is a claim about the **upstream model**, and it is tri-state:
`supported`, `unsupported`, or absent = unverified. Only an explicit
`supported` satisfies a request, so a model nobody measured is never selected
for a job it cannot prove it does.

Whether an *adapter* can translate a Codex namespace tool or a Responses event
is adapter behaviour, not an upstream model capability. It is not stored as a
model capability, and a catalogue entry never claims it. The two are kept apart
so a transport that cannot carry a feature is not read as a model that lacks
it.

## Disabled state

`providers.<id>.enabled` and `litellm.model_aliases.<alias>.enabled` both
default to `true` when they are absent, so an existing configuration keeps its
behaviour. A disabled provider or model:

- is never a routing candidate and can never be chosen by a decision;
- a disabled provider's deployments are not published in the snapshot a
  managed plugin reads, so nothing can treat them as candidates between
  observations;
- keeps its configuration, its credentials, its quota observations, its usage
  rows and its decision history.

Disabling is a routing statement, never a deletion.

## What fails at startup

The loader refuses a configuration that would create two truths:

- an alias without a deployment identity, when the alias is enabled — the
  request-scoped handoff would fail at the first request instead of at
  startup;
- a routing section that names an unknown or disabled alias, misses an enabled
  alias of a provider it lists, or gives an alias to another provider;
- a model id that is not `<provider>/<model>`, or an alias with a slash or
  whitespace in it;
- a budget that names a provider or a model this installation does not have
  (see [daily-request-budgets.md](./daily-request-budgets.md));
- a duplicate key in the YAML file, which the YAML parser reports as such.

Two aliases that resolve to the same upstream model are not an error: they are
two names for one model, and they share one budget counter.

## Consumer projections

### LiteLLM

The proxy's `model_list` is a projection of the catalogue. The two are checked
against each other by a deterministic parity test
([internal/config/deployment_identity_test.go](../internal/config/deployment_identity_test.go)):
every catalogue entry's model name must be served by the proxy, and the
deployment identity must match `litellm_params.model` exactly. The proxy is not
the source of truth: the Go catalogue is, and the parity test is what keeps the
projection honest.

### Codex Router, Bifrost and anything else

No projection is generated for them, and their registries are not mirrored
here. Their registries also hold concerns that are not authoritative for this
controller — route profiles, credential policy, local model pickers — and
copying them would create the split brain this document exists to prevent.

A projection is added only when a supported integration mechanism is proven:
for Codex Router that is [#167](https://github.com/gazon1/quota-router/issues/167),
for Bifrost it is [#168](https://github.com/gazon1/quota-router/issues/168).
Until then their runtime configuration stays separate, and the boundary is
this document.
