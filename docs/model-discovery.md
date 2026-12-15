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
```

Every value has an environment name:
`QUOTA_ROUTER_MODEL_DISCOVERY__INTERVAL`,
`QUOTA_ROUTER_MODEL_DISCOVERY__REQUEST_TIMEOUT`,
`QUOTA_ROUTER_MODEL_DISCOVERY__STALE_AFTER` and
`QUOTA_ROUTER_MODEL_DISCOVERY__ATTEMPTS`.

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

## The stale and grace policy

A listing older than `stale_after` is reported as stale. The catalogue
itself is never changed by the discovery: a model the provider no longer lists
is reported as *missing* and stays in the catalogue, and the operator decides
what to do with it. Nothing is deleted, and a model that vanishes from a
listing never breaks an in-flight decision — the Controller never routed on
the discovery in the first place.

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
      "missing": []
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

## What the discovery never does

- It never makes a model routable. A candidate is a suggestion, not a route.
- It never infers quota or a subscription from a listing.
- It never asks a provider that declares no listing.
- It never publishes a partial snapshot.
