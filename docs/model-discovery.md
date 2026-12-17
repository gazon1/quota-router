# The model discovery

The discovery refreshes the model catalogue from the providers that document a
model listing. It is metadata synchronization, never a routing decision
(issue #226).

**A discovered model is not routable.** The discovery compares the listing of a
provider with the catalogue of the operator and reports the difference. A
model becomes routable when an operator puts it in the catalogue
(`litellm.model_aliases`), and it then passes the same quota, account and
capability checks as every other entry. The Controller stays the only
authority for routing and quota.

## The configuration

```yaml
model_discovery:
  # How often one provider is asked for its listing.
  interval: 6h
  # The timeout of one request to a provider.
  request_timeout: 15s
  # How long a listing stays fresh.
  stale_after: 24h
  # How many attempts one refresh gets, the first one included.
  attempts: 3
  # How long a model the provider no longer lists stays in the observed
  # catalogue.
  missing_grace: 24h
```

Every value has an environment name:
`QUOTA_ROUTER_MODEL_DISCOVERY__INTERVAL`,
`QUOTA_ROUTER_MODEL_DISCOVERY__REQUEST_TIMEOUT`,
`QUOTA_ROUTER_MODEL_DISCOVERY__STALE_AFTER`,
`QUOTA_ROUTER_MODEL_DISCOVERY__ATTEMPTS` and
`QUOTA_ROUTER_MODEL_DISCOVERY__MISSING_GRACE`.

A provider opts in by declaring its listing:

```yaml
providers:
  commandcode:
    inference_base_url: https://api.commandcode.ai/provider
    discovery:
      enabled: true
      path: /v1/models
      auth: bearer
```

The listing is read at `inference_base_url` + `discovery.path`, with the
provider key as a bearer token. The path is written out because the two
documented listings sit at different paths. A provider without a
`discovery` block is never asked for a list: it keeps its explicit local
model entries. The built-in definitions are in
[docs/provider-catalogue.md](./provider-catalogue.md).

The opt-in of the operator and the capability of the provider are two
different facts. A provider may document a model listing
(`capabilities.model_discovery: supported`) that the operator never asks for,
and the declaration never switches the discovery on: only the operator does.
The other direction is a contradiction and it is refused at startup: a
provider that documents no model listing (`unsupported`) and is asked for one
anyway.

Only a verified listing endpoint may be used. The listing of the built-in
providers is the OpenAI-style answer (`{"object":"list","data":[{"id":…}]}`),
read page by page when the provider names a next cursor. A provider that has
no such endpoint keeps its local model entries — a model list is never
inferred from a failed inference call.

## What a refresh does

1. The listing is read: one request per page, bounded by
   `request_timeout`, at most 20 pages and 1 MiB per page.
2. A failed attempt is retried inside the budget of one refresh: a timeout,
   an unreachable host, a rate limit and a server error are retried, a
   refused credential and an answer that is not a listing are not.
3. A listing that could not be read to the end is refused: a listing with
   more models than a listing may hold, a provider that still names a cursor
   after the last allowed page and a provider that names a cursor it already
   named are all incomplete. An incomplete listing is never written and never
   published, because it would replace the models of the last good refresh
   with a subset of them and make the models that are missing from it look
   retired.
4. A listing that was established replaces the models of the provider and is
   written to the database with the state of the refresh, in one
   transaction.
5. The listing is published only after that transaction succeeded. A reader
   therefore never sees a listing that a restart would lose, and a provider
   whose listing could not be persisted keeps its last known good listing and
   is reported as `degraded` with the reason `persistence_failed`.
6. The published snapshot is replaced as a whole: a reader sees either the
   previous complete snapshot or the next one, never a mixture.

Two providers that refresh at the same time both write into the snapshot. The
update of one provider never drops the result of the other one.

A refresh that the shutdown cut short is not a failure of the provider: it
writes nothing, publishes nothing and leaves the last known good listing as
it is.

The write is the end of the cancellable part of a refresh, and the two views
of the state never disagree:

- **Before the write** a cancellation changes nothing. The listing is not
  written and not published, and the last known good listing stays as it is.
- **After a successful write** the listing is published even when the
  shutdown began in the same moment. The listing is on the disk, and a
  listing that is persisted but not published would leave the readers with
  the previous listing until the next refresh — six hours away by default —
  while the database already holds the new one.

The error of the write decides what happened, not the state of the context:

- A write that reports a cancellation (`context.Canceled` or
  `context.DeadlineExceeded`) was cut short by the shutdown. No failure state
  is written and nothing is published.
- A write that reports a database error is a real failure of the database,
  even when the shutdown happened in the same moment. It is reported as
  `persistence_failed`, so the operator sees the failure instead of a silent
  loss of the diagnostic state.
- A write that reports no error of its own and ended with the context is a
  cancellation.

The first refresh runs at startup and is bounded by the request timeout of one
attempt, so a provider that does not answer costs one refresh and not the
availability of the controller. The refresh runs beside the controller and
never in the path of a request.

## What a failure does

Nothing is destroyed. A provider that stops answering, refuses the
credential, is rate limited or answers with something that is not a listing
keeps the listing of its last good refresh, and the status of the provider
becomes `degraded` with a closed reason:

| Reason | Meaning |
|---|---|
| `auth_failed` | the provider refused the credential |
| `malformed_response` | the answer was not a model listing |
| `empty_listing` | the listing named no model at all |
| `incomplete_listing` | the listing could not be read to the end |
| `persistence_failed` | the listing could not be written to the database |
| `rate_limited` | the provider refused the request for now |
| `unavailable` | the provider did not answer |

The reason never carries a provider body and never a credential. An empty
listing is refused on purpose: a provider that lists models does not suddenly
list none, and taking the answer at face value would erase a working
catalogue.

The listing of the last good refresh is persisted, so a restart does not start
from nothing: the persisted listing is published before the first refresh of
the new run answers.

The persistence is a precondition of the publication, not a side effect of
it: the models of a provider are written and the state of the refresh with
them in one transaction, and the new listing is published after that
transaction succeeded. A database that cannot take the write leaves the last
known good listing published and the provider degraded.

The discovery owns its goroutines: it runs beside the controller and waits
for every provider loop to finish before the database is closed, so a write
never lands on a closed database.

## Four different things

A model listing establishes one thing: that the provider was seen to list a
model. Four other things are different from it, and the discovery keeps all
four apart (issue #232):

| Concept | Who owns it | Meaning |
|---|---|---|
| **Observed state** | the provider | the model was listed, when it was first and last seen, whether it is stale or absent |
| **Operator policy** | the operator | the operator enabled the model, or overrode it |
| **Entitlement** | the account | the account of the provider may (or may not) use the model |
| **Routing eligibility** | the controller | the derived answer: may a request be routed to the model now |

The rules that keep them apart:

- A refresh writes the observed state and nothing else. It cannot enable or
  disable a model, and it cannot write the operator's own entry.
- A listing never establishes an entitlement. The entitlement of an account
  is a fact about the account, and it comes from the operator's declaration
  (below) or from another source that established it — never from a model
  list.
- The operator's policy survives a successful refresh, a failed refresh, the
  disappearance of a model and a restart of the controller.
- The policy of the operator is reported as `catalogue_eligible`: the model
  is enabled and it is not forbidden. The confirmation of the account is
  reported as `entitlement_confirmed`: the permission of the account was
  explicitly established. The two answers are two fields, because a single
  field cannot say that an unconfirmed permission is a prohibition. Neither
  of them is ever read from a discovery payload. The quota, the admission,
  the capability and the availability checks stay mandatory immediately
  before the dispatch, and they are the only answer to the routing
  eligibility.

The entitlement is declared by the operator, per provider and upstream model
id:

```yaml
providers:
  minimax:
    entitlement:
      MiniMax-M2.7: granted
      MiniMax-M2.1: denied
```

A model nobody declared keeps the **unknown** entitlement, and the unknown
state is the honest one: an entitlement that could not be established grants
nothing.

The entitlement is one fact with three states, and every representation of
the catalogue reads them the same way:

| State | Meaning | Effect on the routing candidates |
|---|---|---|
| `granted` | the permission of the account was explicitly established | the model is a candidate |
| `denied` | the prohibition of the account was explicitly established | the model is not a candidate |
| `unknown` | the permission of the account was not established | the model is not a candidate: an unknown entitlement is not a permission |

A fourth fact is the absence of a declaration, and it is not the same as a
declared `unknown`: a model whose entitlement nobody declared is a model of a
configuration that predates the entitlement, and it keeps its place in the
routing. This is the migration contract of the entitlement: the absence of
the new field must not take the models of an operator out of the routing.
An operator who writes `unknown` explicitly has looked at the model and did
not establish the permission of the account, and that is a statement, not
the absence of one. The statement is not a permission either: a model whose
entitlement nobody established is not a model the account may use, so an
explicitly declared `unknown` keeps it out of the routing candidates, the
same way a `denied` one does.

So an unknown entitlement is never a positive authorization signal, and the
discovery cannot turn one into one. The two mechanisms do not read the
absence of a declaration the same way. Routing uses `Allows()`: an explicitly
declared `denied` or `unknown` blocks the route, while a model with no
declaration keeps its place for backward compatibility. Discovery uses
`Authorizes()`: `entitlement_confirmed` is true only for an explicitly
granted entitlement, so neither a declared `unknown` nor a missing
declaration counts as confirmed. The routing asks what the entitlement
permits; the report asks what the entitlement confirms. The routing of a
request is decided by the controller and by the checks it applies immediately
before the dispatch, and never by either of the two reports.

## The stale and grace policy

A listing older than `stale_after` is reported as stale. The catalogue
itself is never changed by the discovery: a model the provider no longer lists
is reported as *missing* and stays in the catalogue, and the operator decides
what to do with it. Nothing is deleted, and a model that vanishes from a
listing never breaks an in-flight decision — the Controller never routed on
the discovery in the first place.

The *observed* catalogue is a different thing and has its own grace: a model
the provider no longer lists is marked **absent** at once, with the moment it
disappeared, and it leaves the observed catalogue when `missing_grace`
passes. One listing that lost a model therefore does not delete its history,
and the absence survives a restart of the controller, because it is a fact
of the persisted observation and not of the process.

```yaml
model_discovery:
  # How long a model the provider no longer lists stays in the observed
  # catalogue. Zero removes it at the next refresh.
  missing_grace: 24h
```

The grace is about the observation only. The operator's entry of the model is
never touched by the discovery, whatever the grace is.

An absent model and a stale observation do not change the policy of the
operator, and they are reported by their own fields: `absent`, `absent_since`
and `stale`. The catalogue says nothing about a model the provider no longer
lists, and it says nothing fresh about a model it listed long ago, and the
reason of the entry says so. The controller still decides the routing on its
own, with the checks it applies to every other model.

## The status

`GET /v1/discovery` reports the state of the discovery of every provider. It
needs the bearer token like every other API route, because the listing of a
provider names the models an account may call.

```json
{
  "providers": [
    {
      "provider": "commandcode",
      "state": "ok",
      "last_success_at": "2026-01-02T03:04:05Z",
      "next_attempt_at": "2026-01-02T09:04:05Z",
      "models": ["stealth/glyph-cluster:free"],
      "confirmed": ["stealth/glyph-cluster:free"],
      "candidates": ["brand-new-model"],
      "missing": [],
      "observed": [
        {
          "model_id": "stealth/glyph-cluster:free",
          "first_seen_at": "2026-01-01T09:00:00Z",
          "last_seen_at": "2026-01-02T03:04:05Z",
          "entitlement": "unknown",
          "entitlement_confirmed": false,
          "operator_enabled": true,
          "catalogue_eligible": true,
          "reason": "the entitlement of the account is unknown"
        }
      ]
    }
  ]
}
```

- `state` is `unknown` before the first refresh, `ok` after a refresh that
  established a listing and `degraded` after one that did not.
- `models` is the listing of the last good refresh.
- `confirmed` are the catalogue models the provider lists.
- `candidates` are the discovered models the catalogue does not name. They
  are not routable: an operator has to put them in the catalogue first.
- `missing` are the catalogue models the provider no longer lists. They stay
  in the catalogue.
- `observed` is the observed catalogue of the provider: one entry per model
  the provider was seen to list, with the moment of the first and the last
  sighting, the absence and its grace, the entitlement of the account, the
  confirmation of the permission of the account, the operator's policy and
  the eligibility of the catalogue. It is a report: the routing asks the
  controller, and the controller asks the operator's catalogue and the
  quota — never this list.
- `catalogue_eligible` is the policy of the operator and nothing else: the
  model is enabled and it is not forbidden by a denied entitlement. It is not
  the routing eligibility — the controller decides that, with its quota, its
  admission and its capability checks, immediately before the dispatch. The
  field is named after what it answers, because a field called `eligible`
  would be read as the answer of the routing (issue #232).
- `entitlement_confirmed` is the answer of the account: the permission of the
  account for the model was explicitly established. Only a `granted`
  entitlement confirms it, so an `unknown` entitlement is never a positive
  confirmation (issue #262).
- `reason` names what is not confirmed about the model: the operator's
  catalogue does not name it, the operator disabled it, the permission of the
  account is denied, the permission of the account is unknown, the provider no
  longer lists it, or the observation is stale. It is empty when everything
  about the model is confirmed.

### The change of the response (issue #262)

The response of the discovery changed its shape once: it is a public
contract, and a client that reads it has to know it.

- Before: one field, `catalogue_eligible`, answered two questions. A model
  whose entitlement nobody established was reported as `false`, while the
  routing kept it as a candidate. A reader could conclude that the model was
  not used, while it was.
- Now: `catalogue_eligible` is the policy of the operator, and
  `entitlement_confirmed` is the confirmation of the account. An `unknown`
  entitlement yields `catalogue_eligible: true` and
  `entitlement_confirmed: false`, and a `denied` entitlement yields
  `catalogue_eligible: false` and `entitlement_confirmed: false`.

The migration of a client is one line: a client that wants the confirmation
of the account reads `entitlement_confirmed` instead of reading
`catalogue_eligible`, and a client that wants the policy of the operator
keeps reading `catalogue_eligible`. A client that reads neither is not
affected by the change.

## What the discovery never does

- It never makes a model routable. A candidate is a suggestion, not a route.
- It never enables or disables a model, and it never writes the operator's
  policy.
- It never grants, revokes or infers an entitlement.
- It never infers quota or a subscription from a listing.
- It never asks a provider that declares no listing.
- It never publishes a partial snapshot.
- It never deletes the history of a model that disappeared from a listing.
