# The provider catalogue

The catalogue is the one place a provider is described. A provider definition
is public metadata — endpoints, protocol, the requests it may serve — and the
credentials stay local. This document is the contract of the built-in
definitions and the way an operator adds a provider of their own (issue #225).

## The built-in definitions

Two providers ship with a reviewed definition, in
[deploy/bifrost-config.source.yaml](../deploy/bifrost-config.source.yaml) and
in [config.example.yaml](../config.example.yaml):

| Provider | Inference | Quota | Model listing |
|---|---|---|---|
| Command Code | `https://api.commandcode.ai/provider` | none documented | `GET https://api.commandcode.ai/provider/v1/models` |
| MiniMax Token Plan | `https://api.minimax.io` | `GET https://www.minimax.io/v1/token_plan/remains` | `GET https://api.minimax.io/v1/models` |

Both speak the OpenAI-compatible protocol, both authenticate with a bearer
token, and both serve chat completions, streaming chat completions and a model
listing. The definition says which requests a provider may serve, and the
gateway refuses a request the provider may not serve.

Command Code serves the native Responses surface, but not the native Responses
stream: its stream corrupts the tool echo of a real Codex CLI request, so the
gateway adapts the upstream Chat Completions stream instead. MiniMax serves no
Responses surface that was measured - the support of the Responses surface of
MiniMax is unverified ([docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md)),
and the documented OpenAI-compatible surface is the chat completion and the
model listing ([docs/minimax-api-verification.md](./minimax-api-verification.md)) -
so a Responses request of a client is translated into the chat completion the
provider does serve, and it never reaches the provider in a form it cannot
answer.

The inference endpoint of a provider stops before the version of its API:
the gateway appends the path of the request to it, so the chat completion of
MiniMax is served at `https://api.minimax.io/v1/chat/completions` and its
listing at `https://api.minimax.io/v1/models`.

Command Code documents no subscription quota API. Its definition therefore
names no quota surface, and the quota of the provider stays
`UNKNOWN`/`UNSUPPORTED_NO_QUOTA_API`: the health of the provider is observed
through the model listing, and a successful completion never counts as quota.

The definitions are the input of the generated Bifrost configuration:
`go run ./cmd/bifrost-config --config deploy/bifrost-config.source.yaml --out
deploy/bifrost-config.json --check` proves that the committed configuration is
the projection of the source. A hand edit of the generated file fails the
check instead of becoming a second truth.

## What a provider documents, and what a model supports

Three kinds of capability live in the catalogue, and they are three different
things (issue #231). Mixing them is what makes a routing assumption unsafe:
a provider that exposes a model-list endpoint does not prove that it exposes
quota information, and one model that supports tools does not prove that
every model of that provider does.

| Kind | Where | What it says |
|---|---|---|
| Provider capability | `providers.<id>.capabilities.model_discovery`, `providers.<id>.capabilities.quota_api` | what the provider itself documents |
| Model capability | `litellm.model_aliases.<alias>.capabilities.*` | what one upstream model supports |
| Gateway capability | `providers.<id>.gateway.allowed_requests` | what the gateway adapter can carry |

```yaml
providers:
  minimax:
    base_url: https://www.minimax.io/v1
    inference_base_url: https://api.minimax.io
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
    capabilities:
      model_discovery: supported
      quota_api: supported
    gateway:
      base_provider_type: openai
      allowed_requests:
        chat_completion: true
        chat_completion_stream: true
```

The rules:

- **The two provider capabilities are independent.** Neither is inferred from
  the other, and a discovery that succeeded never proves that the next one
  will. A provider that declares `model_discovery: supported` and nothing
  else does not declare a quota API.
- **A provider capability is never inherited by its models.** Streaming, tool
  calling and structured output stay on the model they were measured for. A
  model of a provider with capabilities is still unverified.
- **The upstream capability and the gateway capability are separate.** A
  gateway that translates a request into one the upstream does serve does not
  make the upstream support it natively. The route of the deployment carries
  the request; the model carries the capability.
- **Unknown is never supported.** A capability is `supported`,
  `unsupported` or absent (= unverified, also written `unknown`). Only an
  explicit `supported` answers yes, an unverified capability never satisfies
  a requirement, and it is never read as zero quota or as evidence of
  entitlement.
- **A capability is descriptive metadata.** It is not operator enablement, not
  entitlement, not quota and not routing authorization. The quota state of a
  provider comes from the observation of its quota surface, and the
  enablement of a provider comes from the operator's configuration.

The validation refuses a declaration that contradicts the configuration of
the operator: a provider that declares `model_discovery: unsupported` and is
asked for a listing anyway. The controller refuses at startup to read the
quota of a provider that declares `quota_api: unsupported`.

The other direction is not a contradiction and it is not refused: a provider
that declares `model_discovery: supported` and is never asked for a listing,
and a provider that declares `quota_api: supported` and names no quota
surface, are configurations that work. A capability describes what the
provider documents, and the enablement of the operator is his own decision:
the two are never mixed, and neither is derived from the other. A capability
is never turned into an enablement, and an enablement is never turned into a
capability.

An existing configuration that declares no capabilities keeps working: the
capabilities are unknown and nothing else changes. The built-in definitions
declare what they already established: MiniMax serves a listing and a quota
surface, CommandCode serves a listing and documents no quota API.

The evidence of the declarations of the built-in definitions:

| Provider | `model_discovery` | `quota_api` | The evidence |
|---|---|---|---|
| `minimax` | `supported` | `supported` | the listing at `https://api.minimax.io/v1/models` and the Token Plan quota of [minimax-quota-adapter.md](./minimax-quota-adapter.md) |
| `commandcode` | `supported` | `unsupported` | the listing at `https://api.commandcode.ai/v1/models`; no subscription quota API is documented, so the quota of the provider stays `UNKNOWN` — [commandcode-quota-adapter.md](./commandcode-quota-adapter.md) |

A declaration is a claim about the documentation of a provider, so it is
changed when the documentation of the provider changes, and the evidence above
is what it rests on. A provider of the operator's own gets its declaration
from the same kind of evidence, or it declares nothing and stays unknown.

## The credentials stay local

The definitions carry no credential, and the loader refuses a configuration
file that carries one. Each provider has one environment variable:

| Provider | Variable | Value |
|---|---|---|
| MiniMax Token Plan | `QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY` | the Token Plan subscription key (`sk-cp-…`) |
| Command Code | `QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY` | the Command Code Provider API key |
| LiteLLM proxy | `LITELLM_MASTER_KEY` | the master key of the proxy (a LiteLLM deployment, not the Bifrost one) |

`quota-controller setup` reports a missing credential by name and never
prints its value. The list it reports is derived from the configuration: the
key of every account instance of the generated gateway configuration and the
key of every provider of the canonical configuration. See
[docs/deployment.md](./deployment.md#bootstrap) for the bootstrap that
provisions the internal credentials.

## Adding a provider of your own

Two ways, neither of which touches a tracked file:

1. **A local configuration file.** Point the controller at it with
   `QUOTA_ROUTER_CONFIG_FILE=/etc/quota-router/config.yaml` and add a
   `providers.<name>` entry. The file is yours; nothing in the repository
   reads it.
2. **The environment.** Every key of a provider has an environment name:
   `QUOTA_ROUTER_PROVIDERS__<NAME>__<KEY>`, for example
   `QUOTA_ROUTER_PROVIDERS__MYPROVIDER__BASE_URL=https://api.example.test/v1`
   and `QUOTA_ROUTER_PROVIDERS__MYPROVIDER__API_KEY=…`. A name with a hyphen
   is written `_H_` (the `free-coding` alias is
   `QUOTA_ROUTER_LITELLM__MODEL_ALIASES__FREE_H_CODING__MODEL`). The setup
   reports a missing credential under the name the loader reads, so a
   provider named `my-provider` is reported as
   `QUOTA_ROUTER_PROVIDERS__MY_H_PROVIDER__API_KEY`.

### The id of a provider

The id of a provider is a segment of the name of the variable that holds its
credential, so it may hold **lowercase letters, digits and a hyphen** and
nothing else:

| Id | Accepted | Why |
|---|---|---|
| `commandcode` | yes | lowercase letters |
| `foo-bar` | yes | the hyphen is written `_H_` in the variable name |
| `provider123` | yes | digits |
| `a_h_b` | no | `_h_` is the reserved escape and always decodes into a hyphen, so the id would address another provider |
| `FooBar` | no | the loader folds every environment name to lower case, so an uppercase id addresses nothing |
| `foo/bar` | no | a slash is not part of a name |
| `foo bar` | no | a name is a single word |

The configuration refuses such an id before the services start, and the
setup refuses it before it reports a missing credential: a report that named
a variable the environment cannot set would send the operator after a
credential that does not exist.

The same id contract guards the keys of `budgets.providers`: a budget cap is
keyed by the canonical provider id, so a key such as `FooBar`, `a_h_b`,
`foo/bar` or `foo bar` is refused at startup and the error names
`budgets.providers.<key>`. Such a key cannot be addressed by an environment
variable (upper case folds away, the reserved `_h_` escape decodes to a
hyphen, and `/` or whitespace cannot be part of a variable name), so it is a
configuration-file key and the message names the budget field and the rename,
not the credential variable. To upgrade, rename the key to the provider's
canonical id — the matching key under `providers`; the cap value is unchanged.
See [the deployment upgrade notes](./deployment.md#upgrading).

A provider of your own may declare a model listing as well:

```yaml
providers:
  myprovider:
    base_url: https://api.example.test/v1
    inference_base_url: https://api.example.test/v1
    discovery:
      enabled: true
      path: /models
      auth: bearer
    gateway:
      base_provider_type: openai
      allowed_requests:
        chat_completion: true
```

The listing is read only when the definition asks for it. A provider without a
`discovery` block keeps its explicit local model entries and is never asked
for a list — the listing endpoint of a provider that has none must not be
guessed. See [docs/model-discovery.md](./model-discovery.md).

A provider that names no quota surface is a provider this build has no quota
adapter for: its quota stays unknown and its health stays unobserved, and the
deployment starts. A provider that names a quota surface and has no adapter is
a configuration error and stops the startup, because the operator expects that
surface to be read and nothing would read it.

## What the validation refuses

The configuration is refused at startup when a definition contradicts itself:

- A provider id the environment cannot address: the id is a segment of the
  name of the variable that holds the credential, so it must hold lowercase
  letters, digits and a hyphen (see [the id of a provider](#the-id-of-a-provider)).
- `gateway.allowed_requests` without `inference_base_url`: the requests
  would have nowhere to go.
- `discovery.enabled` without `inference_base_url`, without a
  `discovery.path` or without a `discovery.auth`: the listing would be
  asked at a guessed URL.
- A `discovery` block that is not switched on: it says the provider has a
  listing and then does not ask for it.
- A `discovery.path` that is not absolute: the path is appended to the
  inference endpoint.
- A declared capability that contradicts the configuration of the operator: a
  provider that declares no model listing and is asked for one. A provider
  that declares a capability the operator does not use is not a
  contradiction, and the configuration is kept.
- A credential in the configuration file: secrets belong in the environment or
  in a mounted secret file.

## The conformance evidence

[internal/provider/conformance](../internal/provider/conformance) checks the
built-in definitions against the documented contracts of the providers with
deterministic doubles: the documented endpoints, the bearer authentication, the
OpenAI-style listing, the supported request types and the named errors of a
refusal (401, 429, a malformed answer, an outage). No live credential is
needed, so the checks run in the CI.

## Migrating an existing deployment

An existing deployment keeps working: the built-in definitions are read from
the canonical source, and a deployment that carries its own provider entries
keeps them. To adopt the built-in definitions, copy the `providers.minimax`
and `providers.commandcode` entries into your local configuration file, or
point the configuration file at the canonical source and add only your own
providers there. Nothing is removed: a provider entry of your own is never
overwritten by the built-in definitions, and a model entry of your own stays
in the catalogue.
