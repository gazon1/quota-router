# The provider conformance of the Bifrost gateway

Issue: [gazon1/quota-router#195](https://github.com/gazon1/quota-router/issues/195)
Code: [deploy/bifrost-conformance](../deploy/bifrost-conformance),
[internal/bifrostconfig](../internal/bifrostconfig),
[deploy/bifrost-config.source.yaml](../deploy/bifrost-config.source.yaml)
Date: **2026-12-15**

This page is the matrix of the providers of the managed deployment. It names
every provider and every model of the catalogue with the exact surface the
gateway calls, the credential it presents, the requests it may serve and the
capability status of each of them, and it names the command that reproduces
the evidence.

Two providers are two different integrations. A success of one of them says
nothing about the other one, so the matrix has a row per provider and the
proof of the gateway has a case per provider instance and per model of that
instance.

## The pinned artifacts

| What | Where | What it pins |
|---|---|---|
| The gateway image | `deploy/bifrost-image.env` | The digest of the published image. The tag names the release, the digest names the bytes. |
| The source of the gateway | `deploy/bifrost-spike/bifrost-source.lock` | The upstream tag and commit of Bifrost the image is built from (`transports/v2.9.0`, `0b3f2a6b`). |
| The configuration of the gateway | `deploy/bifrost-config.json`, generated from `deploy/bifrost-config.source.yaml` | The catalogue of the deployment. The file is generated and the CI fails when it differs from the projection of the catalogue. |
| The hook of the gateway | `deploy/bifrost-spike/embedded/quota_decision` | The plugin that reads the decision of the Controller and reports the usage of the attempt. |

There is no second registry: the Bifrost configuration is the projection of
the Go catalogue, and the matrix below is a reading of that projection, not a
second copy of it.

## The matrix

| | Command Code | MiniMax Token Plan |
|---|---|---|
| The provider id of the catalogue | `commandcode` | `minimax` |
| The instance of the deployment | `commandcode-account-a` | `minimax-account-a` |
| The model of the catalogue | `stealth/glyph-cluster:free` | `MiniMax-M2.7` |
| The deployment identity | `commandcode-account-a/stealth/glyph-cluster:free` | `minimax-account-a/MiniMax-M2.7` |
| The upstream base URL | `https://api.commandcode.ai/provider` | `https://api.minimax.io` |
| The upstream path of the chat completion | `/v1/chat/completions` | `/v1/chat/completions` |
| The upstream path of the model listing | `/v1/models` | `/v1/models` |
| The upstream path of the Responses request | `/v1/responses` | not served: the request is translated into the chat completion the provider does serve |
| The credential | `Authorization: Bearer <the key of the account>` | `Authorization: Bearer <the Token Plan key>` |
| The environment of the key | `COMMANDCODE_API_KEY_A` | `MINIMAX_API_KEY_A` |
| One instance is one account | yes | yes |
| The retries of the gateway | 0 | 0 |
| The fallback of the gateway | none | none |
| The request types of the provider | `chat_completion`, `chat_completion_stream`, `responses`, `list_models` | `chat_completion`, `chat_completion_stream`, `list_models` |
| The streaming of the native Responses request | unsupported: the provider truncates the JSON of a large tool echo, so the gateway adapts the Chat Completions stream into a Responses stream | unsupported: the provider serves no Responses surface, so the gateway serves no native Responses stream |
| The tool calls | supported | supported |
| The structured output | unsupported | unsupported |
| The quota of the provider | `UNKNOWN`: the provider documents no quota API | documented: the Token Plan surface of `www.minimax.io` |

The two rows of the request types are the two entries of the catalogue that
the projection reads: `deploy/bifrost-config.source.yaml` names the requests a
provider may serve. A request that is not named never reaches the provider in
that form: the gateway refuses it, or — when the provider serves the chat
completion — it translates the request into the chat completion the provider
does serve. The capability status of a model is the status of the catalogue,
and the status of the *provider* is not inherited from the status of another
provider.

## The provider/model combinations

The proof runs one case per provider/model combination, and the combination
is the identity of the case: the verdict of one model of an instance never
becomes the verdict of another model of the same instance. A second model of
an instance is proved on its own, with its own upstream model, its own answer,
its own stream, its own tool call and its own accounting.

| The instance | The model | The deployment identity | The upstream model of the call |
|---|---|---|---|
| `commandcode-account-a` | `stealth/glyph-cluster:free` | `commandcode-account-a/stealth/glyph-cluster:free` | `stealth/glyph-cluster:free` |
| `minimax-account-a` | `MiniMax-M2.7` | `minimax-account-a/MiniMax-M2.7` | `MiniMax-M2.7` |

The number of the combinations is the number of the models of the catalogue,
and the proof reads them from the generated configuration: a model that is
added to the catalogue is proved on the next run, and a model that is removed
is not proved at all. The proof never picks the first model of an instance and
calls it the model of the instance.

## The identity of an instance

Every instance of the catalogue has its own upstream double, with its own path
and its own credential. The proof names them `u0`, `u1`, ... in the order of
the instances, and the double serves exactly the instances of the run: the
number of the providers of the catalogue is not a property of the proof, and a
catalogue of three providers is proved with three doubles. Two instances of
the same provider are two doubles as well, and the credential of the one is
refused by the other.

## What the deterministic proof proves

The proof is [deploy/bifrost-conformance/conformance.py](../deploy/bifrost-conformance/conformance.py).
It runs the gateway image with the generated configuration of the deployment
and gives every provider instance of the catalogue its own upstream double,
with its own path and its own credential.

The run of the catalogue of this repository is **83 checks**: 4 checks of the
configuration of the run, 20 checks for every provider/model combination, 17
checks for every provider instance, 2 checks for an instance the catalogue
does not name, the health check of the gateway, the cleanup of the run and the
check of the redaction of the report.

### The cases of one provider/model combination

| The case | What it proves |
|---|---|
| The non-streaming request is served | The gateway answers the request of the pair with the answer of the provider. |
| The request reached the double of its own instance | The call landed on the double of the instance and on no other one. |
| The upstream path is the one of the instance | The path of the call is the path of the double of the instance. |
| The upstream model is the model of the pair | The model of the request is the model of the catalogue, and not the model of another pair. |
| The upstream call carried the key of its own account | The credential of the account of the instance is the credential of the call. |
| The upstream call carried no fallback | The gateway did not resolve the request to another provider. |
| The usage event names the instance and the model | The usage event is the event of this pair. |
| The attempt has one provider call | One attempt is one upstream dispatch. |
| The attempt has one usage event | One attempt is one usage event. |
| The attempt has one admission | One attempt is one budget admission. |
| The attempt identities agree | The call, the usage event and the admission carry the same `(request_id, attempt)` identity. |
| The usage event names the decision | The usage event is the event of the decision of the attempt. |
| The decision was consumed once | The decision of the attempt is single use. |
| The streaming request is served | The stream of the pair is served. |
| The answer of the stream arrives event by event | The stream of the provider is not buffered into one answer. |
| The terminal event of the stream reaches the client | The stream ends with its terminal event. |
| The tool call of the provider reaches the client | The tool call of the provider reaches the client. |
| The id, the name and the arguments of the tool survive | The tool call of the pair survives the gateway. |
| The request the provider does not serve never reaches it in that form | The catalogue is the contract: the request the provider does not serve — the Responses request of a provider that serves none, or the stream of the Responses request of a provider that serves no stream of it — never reaches the provider in the form the provider cannot answer. |
| The request the provider does not serve is served through a form it serves | The gateway either refuses the request — no provider is called and no usage event is produced — or serves it through the request the provider does serve. Command Code serves the stream of a Responses request through the chat completion stream of the provider, and MiniMax serves the Responses request through the chat completion of the provider: the run of this repository measures both. |

### The cases of one provider instance

| The case | What it proves |
|---|---|
| A request no provider serves is refused | The embedding is served by no provider of the catalogue: the request is refused, never reaches an upstream and produces no usage event. The case does not depend on the definition of the provider. |
| The instance has exactly one key | One instance is one account and one key. A second key is refused instead of being pooled. |
| A request without a decision is refused | There is no bypass: the gateway serves nothing without a decision of the Controller. |
| A foreign decision is refused | The decision of another session is refused: the Controller does not serve it to another session. |
| A consumed decision is refused | The decision is single use: a replay fails closed. |
| An expired decision is refused | A decision that is older than its TTL is refused instead of used. |
| A malformed decision is refused | A document the gateway cannot trust is refused instead of used. |
| A caller without the virtual key is refused | The inference endpoint is authenticated. |
| The double of another instance refuses the credential of this one | The credential of an account is the credential of its own double and of no other one: the two instances of the catalogue are two accounts. |

Every refusal of the decision cases calls no provider: the refusal happens
before the dispatch, and the replay of a consumed decision is the only case
that leaves one call behind — the call of the attempt that consumed it.

### The cases of the run

| The case | What it proves |
|---|---|
| The catalogue has more than one provider instance | The proof proves the isolation of two providers and not the behaviour of one. |
| Every provider instance serves a model | Every instance of the catalogue has a model to prove. |
| Every provider instance has its own upstream identity | No two instances share a path or a credential. |
| Every provider/model combination is named once | No pair is proved twice, and none is left out. |
| An instance the catalogue does not name is refused | An unknown instance is always rejected, and it calls no provider. |
| The run leaves nothing behind | The containers, the network and the temporary work directory of the run are removed. Cleanup runs after success, failure and cancellation, and it also cleans resources whose create command failed or timed out. An absent resource is not an error; a real removal or verification error is. The cleanup verdict is always one check of the run, and a cleanup failure makes the report `failed` and the exit code non-zero. |
| The report holds no credential | The evidence of the run carries no secret: the virtual key, the token of the Controller and the credential of every instance are not in it. |

Run it against the image of the deployment:

```sh
uv sync --frozen --project deploy/bifrost_proofs
deploy/bifrost_proofs/.venv/bin/python deploy/bifrost-conformance/conformance.py \
  "$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)" \
  --report conformance-report.json
```

The CI runs it against the image of the run and compares the report with the
committed fixture
[docs/fixtures/bifrost/conformance-summary.json](./fixtures/bifrost/conformance-summary.json).
A proof that lost a check is a failure, and a check that the fixture does not
know is an error too: the fixture is never written by a run.

## The live providers

The proof above is deterministic and it is not a proof of a provider. It
proves that the gateway executes the decision of the Controller, calls the
provider the decision names, with the model and the credential of the
catalogue, and accounts the attempt once.

The behaviour of the two providers themselves was measured on the LiteLLM
baseline, and the evidence is in
[docs/litellm-provider-compatibility.md](./litellm-provider-compatibility.md)
and [docs/minimax-api-verification.md](./minimax-api-verification.md):

| Provider | The live evidence | The status of the live Bifrost run |
|---|---|---|
| Command Code | The catalogue, the chat completion, the stream, the tool call, the Responses request and the errors were measured against the live provider on 2026-11-26 (the fixtures are in `docs/fixtures/smoke/`). | **NOT RUN**: the run of the gateway against the live provider needs a credential of the account and spends the quota of the account. |
| MiniMax | The documented surface, the error semantics, the model listing and the quota surface were measured on 2026-11-26; the authenticated inference was blocked by the exhausted plan of that key. | **NOT RUN**: the same reason. |

A live run that is blocked by a quota, by a rate limit or by a missing
credential is **BLOCKED**, never a PASS, and never a FAIL of the gateway. The
free tier of Command Code that answered `429`/`503` on 2026-12-12 is a
capacity observation of that tier, not a verdict of the gateway.

A live run is one command and one report:

```sh
QUOTA_ROUTER_AUTH__TOKEN=... COMMANDCODE_API_KEY_A=... MINIMAX_API_KEY_A=... \
  deploy/bifrost-conformance/conformance.py "$BIFROST_IMAGE" --report live-report.json
```

The report of a live run is an observation with its date, its image and its
digest, and it is kept apart from the fixture of the deterministic proof.

## The limitations

- The deterministic proof proves the **gateway**. The surface of the provider
  is the documented one, and a provider that changes its surface is not
  caught by the double.
- The proof does not prove the **live** behaviour of a provider, and the
  matrix does not claim it. A PASS of the proof is a PASS of the gateway and
  never a PASS of a live provider.
- The proof runs against the **image of the run**. The digest the deployment
  pins is proved by the publish job of the workflow, and a local image is
  never release evidence.
- The proof does not prove the **cancellation** of a request of every
  provider, and the cancellation of the gateway is proved apart
  ([docs/fixtures/bifrost/cancellation-summary.json](./fixtures/bifrost/cancellation-summary.json)).
- The **Responses** surface of Command Code is proved for the non-streaming
  request only. The native Responses stream is off for the provider, and the
  gateway adapts the Chat Completions stream into a Responses stream; the
  adaptation is proved by the proof of the gateway, and the framing defect of
  the provider that made it necessary is recorded in
  [docs/bifrost-evaluation-adr.md](./bifrost-evaluation-adr.md).
- The **structured output** of both models is unsupported. The catalogue says
  so, the gateway refuses a request that needs it, and no proof of it
  exists.
- The proof runs with the **account keys of the deployment**: one instance is
  one account and one key, and the key of one provider is never the key of
  the other one.
- The **tool cycle** of a continuation and the **execution of the tool by the
  agent** are not proved here: they are proved, or not, by the proof of the
  managed path
  ([docs/bifrost-managed-path-go-nogo.md](./bifrost-managed-path-go-nogo.md)).
