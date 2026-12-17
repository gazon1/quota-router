# Local storage (issue #12)

The controller persists four separate signals in one local SQLite database:
**subscription quota snapshots**, **local usage**, **provider health**, and
**controller state**. Nothing else reads or writes that file.

They are separate tables on purpose. Local usage is measured by this installation
and is not a substitute for subscription quota; provider health says a provider
is reachable, which does not prove its quota is available. No table is derived
from another.

## Driver and build implications

| Choice | |
|---|---|
| Driver | [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) — a pure-Go SQLite port |
| Migrations | [`github.com/pressly/goose/v3`](https://github.com/pressly/goose) — SQL only, embedded in the binary |

`modernc.org/sqlite` was chosen over `mattn/go-sqlite3` because the controller
builds with `CGO_ENABLED=0` for a static Alpine binary
([Dockerfile.controller](../deploy/Dockerfile.controller)). A CGO driver would
need a C toolchain in the build image and could not produce a static binary.

Costs, measured on this host (linux/amd64):

| | Before (no SQLite) | After |
|---|---:|---:|
| `-trimpath -ldflags="-s -w"` binary | 10.9 MB | **11.1 MB** |
| Untrimmed build | — | 17.1 MB |
| `VmHWM`, idle container | 5.8 MiB | **10.2 MiB** |
| Runtime C dependencies | none | none |

The extra ~0.2 MB in the stripped binary is the pure-Go SQLite engine; the
untrimmed figure is larger only because the debug data for it is kept. The idle
RSS doubles but stays far below the 128 MiB cap in `deploy/compose.yaml`, which
remains valid.

The driver is x86-64/ARM-64 pure Go, so `CGO_ENABLED=0 go build` works anywhere
Go does. Nothing here requires `libsqlite3`.

## Schema and migrations

The schema is versioned SQL migrations under
[internal/store/migrations](../internal/store/migrations), embedded with
`go:embed`. There is no second copy and no ORM: every query is explicit SQL in
[internal/store](../internal/store). The routine queries are typed by
[sqlc](https://sqlc.dev) from the same migration directory, so the schema is
never written twice; the domain rules, the transaction boundaries and the
dynamic queries stay handwritten.

| Table | Holds |
|---|---|
| `quota_snapshots` | provider, quota state, UNKNOWN reason, source, confidence, observed-at, reset-at (via windows), safe error text |
| `quota_windows` | one row per quota window (`5h`, `weekly`, …) with limit/used/remaining/reset-at, each nullable so "not reported" ≠ `0` |
| `usage_records` | one row per request attempt — the canonical request/outcome event ([docs/request-telemetry.md](./request-telemetry.md)): provider, model, task class, route source, nullable input/output tokens each with its own provenance, reporting source, outcome, error class, stream state, measured latencies, optional routing `decision_id`, source observation time and server arrival time. Deduplicated on `(request_id, attempt)`, so a retry is a new row and a repeated report is ignored |
| `usage_conflicts` | one row per disagreement between two reports of the same attempt: the identity of the conflicting report, the field name and the two values with the channel that produced each. The event keeps the first observation; this keeps the evidence of the disagreement. Holds no provider payload |
| `provider_health` | reachability state, independent of quota |
| `poll_state` | per-provider `last_attempt_at` and `last_success_at`, kept separately so a failure never erases when quota was last known good |
| `controller_state` | key/value controller state, upserted |
| `routing_decisions` | one row per routing decision: decision id, policy version, session, selected alias/provider, the task class it was made for and whether it was an explicit manual override, the requested alias/provider, the selected candidate's stable reason code and prose, the session pin's expiry, the decision payload and its creation time |
| `routing_decision_candidates` | one row per evaluated candidate of a decision: evaluation order (1-based), alias, provider, whether it was selected, whether it was eligible, the stage that eliminated it, the stable reason code and its prose, and the quota/health values the hard checks read. Foreign key to its decision with `ON DELETE CASCADE`, so pruning a decision prunes its candidates ([docs/routing-decision-history.md](./routing-decision-history.md)) |
| `shadow_decisions` | one row per shadow evaluation (issue #28): the shadow decision id, the correlated live decision id, the session, the policy version and configuration fingerprint, the requested task class, whether the request carried an explicit override of its own (`override_requested` — it says the request carried one, not that the override was applied), the suggested alias/provider (NULL when the policy found no candidate), the live alias/provider, the stable reason code and prose, the evaluation status (`ok` or `unavailable`) with its reason, the state snapshot instant and the evaluation payload. Stored apart from the live decisions, because a counterfactual result must never be read as a decision ([docs/shadow-routing.md](./shadow-routing.md)). The override marker is what keeps an evaluation of an overridden request out of the readiness evidence: it is an audit record, not a question the policy answered |
| `session_affinity` | one row per session: the route it is pinned to and its `created_at` / `updated_at` / `expires_at`. Rows past `expires_at` are deleted by every retention run regardless of the configured ages, because the TTL is what says they stopped being routing state ([docs/session-affinity.md](./session-affinity.md)) |
| `performance_sessions` | one row per session: the route the performance preference currently prefers, when it last switched because of performance and until when the cooldown blocks another switch. It holds no measurement — the summary is derived from the events on every decision — and the rows are removed after 7 days. Releasing a session deletes its row together with its route pin ([docs/performance-analysis.md](./performance-analysis.md)) |

| `budget_admissions` | one row per admitted attempt of the local daily request budgets (issue #172): the opaque attempt identity, the canonical provider and upstream model, and the UTC instant of the admission. It is the authority for a cap, it holds no prompt, payload or credential, and it is never removed because the attempt afterwards failed ([docs/daily-request-budgets.md](./daily-request-budgets.md)) |
`UNKNOWN` states are constrained by the schema: `unknown_reason` is required
exactly when `state = 'UNKNOWN'` and must be one of the documented reasons, so a
missing or stale observation cannot be stored as `AVAILABLE`.

### Store files by responsibility

The [internal/store](../internal/store) package keeps one file per persistence
workflow, so a change to one workflow does not have to be read against the
others: `usage_write.go` (event ingestion, duplicate detection, conflicts),
`poll_cycle.go` (snapshot, health observation and poll-state anchor of a cycle),
`state.go` (controller state and latest-state reads), `retention.go` (the
retention bounds and the batched deletion), `routing_write.go` (decisions,
candidates, shadow evaluations, session affinity), `usage_query.go` (the reads
over the request/outcome events) and `routing_query.go` (the reads over the
routing history) plus `helpers.go` (the shared timestamp format, NULL
conversion and transaction wrapper). The typed queries stay in
[internal/store/queries](../internal/store/queries) and their generated code in
[internal/store/sqlc](../internal/store/sqlc).

### The admission ledger is authoritative for a daily cap (issue #172)

`budget_admissions` is not telemetry. It is the record of the attempts that
were admitted, and it is the only thing a local daily cap is counted from:
the callback that fills `usage_records` is best-effort and drops reports when
the controller is down, so a missing usage row never means zero requests.

The check and the insert happen in one transaction that starts with
`BEGIN IMMEDIATE` (the `_txlock=immediate` DSN parameter), so the write lock
is taken before the count is read. Concurrent requests, in one process and in
another controller process on the same database file, are therefore serialized
and the cap holds at the boundary. A refused attempt is not recorded, and a
failed or cancelled attempt stays charged: the admission is committed before
the upstream call and an ambiguous outcome is never refunded.

### Poll cycles are written in one place (issue #94)

The three rows of a poll cycle — the quota snapshot, the provider health
observation and the poll-state anchor — are written by exactly one operation:
`Store.SavePollResult`. The store exposes **no** writer for a single row: there
is no `SaveQuotaSnapshot` and no `SaveProviderHealth`, and the polling path
(`internal/poll`) persists only through `SavePollResult`, which is the single
method its `Sink` interface owns.

That is not a stylistic rule but the contract the read depends on. The three
rows of a cycle share one `poll_cycle_id`, and `PollCycles` joins them on that
id, so a row written on its own — without the other two rows of its cycle —
carries no cycle and is invisible to every reader: it cannot become quota, it
cannot make a provider look healthy, and it cannot advance the freshness
anchor. A row of that kind can only come from a migration of pre-cycle data
([internal/store/migrations](../internal/store/migrations)), and it stays
invisible until a later, complete cycle supersedes it.

### Request usage is observational (issue #14, extended by #23)

`usage_records` is a record of what this installation was told about requests it
routed. It is **not** a replica of a provider's quota or dashboard counter.

- `input_tokens`/`output_tokens` are NULL unless the response or usage report
  supplied them. Nothing is estimated to zero, and there is no local tokenizer.
- Each count carries its own `input_provenance`/`output_provenance`
  (`provider_reported`, `proxy_reported`, `agent_reported`, `estimated`), so an
  estimate is never promoted and counts from two channels are never merged. A
  count without a provenance is rejected; a provenance without a count is
  dropped.
- `outcome` is `SUCCESS`, `FAILED_BEFORE_FIRST_TOKEN`, `PARTIAL_STREAM`,
  `CANCELLED`, `AMBIGUOUS` or `UNKNOWN`. It is never inferred: a reporter that
  does not say gets `UNKNOWN`. `AMBIGUOUS` means nobody knows whether the
  request was served; a served response that stopped before its end is
  `PARTIAL_STREAM` with the stream state `interrupted`, a cancelled call is
  `CANCELLED` without an error class, and a response the reporter refused to
  read is a failure that produced no output. `error_class` and `stream_state`
  are bounded sets, so a raw provider message cannot be stored.
- `attempt` numbers the attempts of one request. A retry is a new row, so the
  failed attempt and the successful one are both visible and the usage is not
  duplicated.
- `decision_id` references the routing decision that routed the attempt. Routing
  history owns that record; an id no decision claims is stored as reported.
- `(request_id, attempt)` is the ingestion identity. A repeated report of an
  already-stored attempt writes nothing, so a retry of the HTTP call is safe. A
  report without a `request_id` cannot be deduplicated and is stored as sent.
- A report that disagrees with a stored attempt is a **conflict**: the stored
  event keeps the first observation, the API answers `409`, and the
  disagreement is recorded in `usage_conflicts` so both sides stay visible.
  Every field a kept report disagrees on is kept; the history is bounded per
  event at 8 distinct conflicting reports, and a report that does not fit is
  reported as dropped (`store.ErrUsageConflictTruncated`) rather than trimmed
  in silence. The identity of a report is derived from the disagreement itself,
  with the parts length-prefixed so two different disagreements can never share
  one id.
- The origin of the observation timestamp (`observed_at_reported`) is part of
  the event: two reports naming the same instant but disagreeing about where
  it came from disagree about the event, and that is a conflict too.
- `schema_version` belongs to the store: a write always stores the version this
  build speaks, and an event stored under another version is a disagreement
  rather than a duplicate of this one.
- `task_class` is constrained to the routing vocabulary (`routine`, `coding`,
  `reasoning`) by the store and by a `CHECK` constraint in the schema, so a
  direct write cannot store a class nobody can aggregate on.
- `event_id` is derived from `(request_id, attempt)`, and the store owns that
  identity: an id a report brings along is not used, so two reports of one
  attempt can never name two different events. Rows that predate the
  column get one when the schema migrates — SQLite has no hashing function, so
  the id is computed by a helper registered with the driver — and the id is
  the same on every migration, so identities never silently change.
- `observed_at` is the source's clock and `received_at` is the server's; the
  two are never reconciled, and the gap between them is the report delay.
- No prompt, message or conversation field is accepted: the route rejects
  unknown JSON fields, so such a body fails instead of being silently dropped.

Never compute remaining subscription quota as provider quota minus the sum of
`usage_records`. The two are different measurements — different tokenization,
reasoning/cache accounting, and quota dimensions — and this schema keeps them in
separate tables for that reason.

Migrations run **before the listener starts**; a database this build cannot
migrate fails startup and names the cause. Each migration runs in its own
transaction (goose default for SQL), so a failure leaves the database at the last
version that committed — never half migrated. A `PartialError` reports how many
migrations landed before the failure.

## Single-writer deployment

**Run one controller per database file.** The controller is a single-writer
service.

Migrations are serialized with an advisory `flock` on `<db>.lock`, so even two
controllers pointed at one file cannot apply the same migration concurrently. That
guard is process-level only: it does not make two controllers a supported
deployment, because WAL allows one writer at a time and both would contend for it.

The database lives on a **local** filesystem. SQLite's WAL and locking need real
`fsync` and byte-range locks; over most network filesystems (NFS, CIFS) they are
not guaranteed. Do not put `QUOTA_ROUTER_SQLITE__PATH` on a network share.

## Operational settings

Applied on **every** connection from the DSN, so the pool cannot hand out a
connection that skipped them:

| Pragma | Value | Why |
|---|---|---|
| `busy_timeout` | `sqlite.busy_timeout` (default 5s) | wait for a lock instead of failing at once |
| `journal_mode` | `WAL` | a status read does not block the poller's commit |
| `synchronous` | `NORMAL` | safe under WAL (a crash may lose the last commit, never corrupt the file) and skips an `fsync` per write |
| `foreign_keys` | `1` | retention deleting a snapshot cascades to its windows |
| `_txlock` | `immediate` | a write transaction takes the write lock up front and waits on the busy timeout, rather than failing its upgrade mid-transaction |

Pool: `MaxOpenConns = MaxIdleConns = 4`. SQLite allows one writer, so more
connections only buy readers that can run during a commit.

### Why WAL, and what it costs

WAL is enabled because the controller's whole value is a *fresh* quota snapshot:
the poller must commit while status reads continue. With the default rollback
journal, that reader takes a shared lock and the writer waits for it.

The cost is sidecar files and a backup that must account for them:

- `quota-router.db-wal` and `quota-router.db-shm` sit next to the database while
  it is open. They are part of the live state; do not treat them as leftovers.
- A clean shutdown checkpoints the WAL and removes both sidecars, so a stopped
  controller usually leaves a single file. **Do not rely on that**: a crash, a
  `SIGKILL` or a full disk can leave them behind, and a backup taken while the
  controller runs always sees them.
- A plain `cp quota-router.db` **is not a backup**: committed rows may still be in
  `-wal`. Use `VACUUM INTO` (below).
- WAL needs the database's directory to be writable, not just the file. The
  `controller-db` volume supplies that; a read-only mount does not.
- The unusual mode combination "WAL requires write access even to read" applies:
  a reader of a WAL database needs a writable directory for `-shm`.

WAL was tested for the failure modes it adds: readers concurrent with writers
(`TestConcurrentWritesAndReads`), a lock held by another process
(`TestBusyIsClassifiedAndLosesNoWrite`), and a backup taken under WAL
(`TestBackupIsConsistentUnderWAL`).

## Failure behaviour

Every write is explicit and transactional. A failed write returns a classified
error and changes nothing; callers keep their in-memory state and must never
overwrite it with a partial read. Nothing in the store turns a failed write into
a success.

| Sentinels ([errors.go](../internal/store/errors.go)) | Cause | Meaning |
|---|---|---|
| `ErrBusy` | `SQLITE_BUSY`, `SQLITE_LOCKED` | another writer holds the lock; retryable, state unchanged |
| `ErrFull` | `SQLITE_FULL` | disk or database full; the write did not happen |
| `ErrIO` | `SQLITE_IOERR`, `SQLITE_CORRUPT`, `SQLITE_NOTADB`, `SQLITE_CANTOPEN` | I/O or corruption; not retryable in-process |
| `ErrReadOnly` | `SQLITE_READONLY` | the file is not writable |

A migration failure is fatal at startup; it is not retried in-process. A
retention failure is not, unless it is `ErrFull` — see [Retention](#retention).

## Retention

`sqlite.retention.*` bounds history. `0` keeps a table forever.

| Setting | Default |
|---|---|
| `retention.quota_snapshots` | 30 days |
| `retention.provider_health` | 30 days |
| `retention.usage_records` | 90 days (hard-capped at 365 days) |
| `retention.routing_decisions` | 30 days (also bounds the shadow evaluations) |
| `retention.budget_admissions` | 30 days, never shorter than two days |

Cleanup runs at startup and then **hourly while the controller serves**, so a
long-running process cannot accumulate history the configuration says it dropped;
the interval is not configurable because a tick per hour is far cheaper than the
polls that fill the tables. Cleanup never removes what routing reads: the newest
snapshot per provider and the newest health row per provider always survive, even
when they are older than the bound. Usage has no such rule because routing does
not read it.

The two high-volume tables — `usage_records` and `routing_decisions` — are
pruned in **bounded batches** (1000 rows per statement, at most 100 statements
per run) so a cleanup never holds the write lock for the whole table; whatever
is left over goes in the next run. **Each batch is its own transaction**:
SQLite holds the write lock until a transaction commits, so batches that shared
one transaction would keep the lock for the whole run and make an incoming
report wait for all of it. With a transaction per batch the lock is released
between batches, the rows deleted so far are visible while the cleanup runs, and
a report that arrives meanwhile is stored instead of queued behind the cleanup.
A batch that fails leaves the earlier batches deleted — cleanup is best-effort
and the next run continues where this one stopped.
The small tables are pruned in one transaction, because the rows that are spared
and the rows that go are decided together. The usage-record age is additionally
**clamped to 365 days** inside the store, so storage stays bounded even when
the configuration asks for more history than the controller holds. The conflict
rows are removed with the events they belong to: a conflict is deleted when
the event it is about is deleted, not when the conflicting report ages out, so
it never outlives the observation it is about.

The admission ledger is never pruned below two days, however short the
configured age is: a budget period is one local calendar day, which is 23 or
25 hours on a DST day, and a record that still counts towards the running
period must not be deleted.

The shadow evaluations are removed with the routing decisions they belong to:
they are routing history, so a report never mixes evaluations of a
configuration that is no longer stored.

The candidate rows of a decision are removed with the decision: the foreign key
cascades, so a cleanup never leaves a candidate behind without the decision it
was evaluated for. The outcome side of the correlation stays in
`usage_records` and is removed on its own age — usage outlives the decision it
was routed by, so `decision_id` there stays a soft reference.

`session_affinity` is not governed by a configured age at all: a pin whose
`expires_at` has passed is deleted by every run, including one where every
retention setting is `0`. The pin's own TTL is what says it stopped meaning
anything, and routing already refuses it; cleanup only stops the table from
growing with sessions nobody released.

A failed run does not stop the controller: the schema is current and the database
readable, so it keeps routing, logs a warning, and retries at the next tick.
**Only `SQLITE_FULL` is fatal at startup** — a database that cannot grow will
fail every write anyway, and that is what cleanup exists to prevent. A transient
lock or I/O error at startup must not turn into a restart loop for a service that
could serve.

## Backup and restore

A backup is one self-contained file with no `-wal`/`-shm` dependency.

This section is the database alone. The deployment has a second store — the
usage spool of the gateway — and the backup of the whole deployment, with the
manifest and the procedure, is in
[deployment-backup-restore.md](./deployment-backup-restore.md).

**Recommended, and verified on this deployment:** stop the controller, then copy
the file. A clean shutdown checkpoints the WAL, so the database is complete on
its own — measured: `integrity_check` returns `ok` and the copy holds every row.
The controller is a poller with no client traffic, so a stop-and-copy window is
harmless.

```sh
cd deploy
docker compose stop quota-controller
docker compose cp quota-controller:/var/lib/quota-router/quota-router.db \
  ./quota-router-$(date +%F).db
docker compose start quota-controller
```

**Live backup, no downtime:** `VACUUM INTO` takes a consistent snapshot while the
controller runs. The controller ships the procedure, so no `sqlite3` CLI is
needed — the image does not carry one (it is not there to be an attack
surface):

```sh
cd deploy
sh ./backup.sh                        # snapshot into ./backups, then verified
```

**Free space.** A backup is a second copy of the database, and it is written
twice: `VACUUM INTO` writes the snapshot inside the `controller-db` volume, and
the copy is then written to the destination directory. So the volume needs
free space for one full copy of the database, and the destination filesystem
needs free space for the same amount again — a 2 GiB database needs roughly
2 GiB free in the volume and 2 GiB free on the destination. Check both before
starting: a snapshot that runs out of space fails with `SQLITE_FULL`, and
nothing is published.

The volume needs more than that over time. A snapshot leaves the volume only
after the backup has been published, so a run that fails earlier leaves its
snapshot behind on purpose: the volume copy and the host copy are the two
copies of the backup, and one of them must survive every failure. Every such
run therefore leaves **a full copy of the database** in the volume. The free
space the volume needs is the space those snapshots take **plus** one more
full copy for the next run: with one abandoned snapshot of a 2 GiB database
the volume needs about 4 GiB free, not 2 GiB. A volume that is filled with
snapshots fails the next snapshot with `SQLITE_FULL`, and the run that fails
then leaves its own snapshot behind as well.

**The snapshots a failed run leaves behind.** They are the
`quota-router-<YYYYMMDD-HHMMSS>-<pid>.db` files in `/var/lib/quota-router`
of the `controller-db` volume. The live database is `quota-router.db` and the
files next to it are `quota-router.db-wal` and `quota-router.db-shm`; none of
them matches that pattern. Look before removing anything:

```sh
docker compose exec -T quota-controller ls -l /var/lib/quota-router/
```

The name carries the process id of the `backup.sh` that took the snapshot. A
snapshot whose process is still running belongs to a backup that is in flight,
and removing it would take the copy away from that run — check it on the host
before every removal:

```sh
ps -o pid,etime,cmd -p <pid>          # for every snapshot that is listed
```

Remove only the snapshots whose run is over, and remove them one at a time,
looking again after each one: a backup that starts meanwhile must never be
touched, and its own snapshot is still a copy that has to survive. The name
is the whole path, so there is nothing to delete by accident:

```sh
docker compose exec -T quota-controller rm -f \
  /var/lib/quota-router/quota-router-<YYYYMMDD-HHMMSS>-<pid>.db
```

`backup.sh` takes the snapshot with the controller's own `backup` subcommand
(`VACUUM INTO` through `Store.Backup`), copies it out of the `controller-db`
volume and verifies the copy. It names the file
`quota-router-<YYYYMMDD-HHMMSS>-<pid>.db`, so the file it wrote is the file
`restore.sh` is given, and two runs never share a name — not in the
destination and not in the volume the snapshot is taken in. The copy is
verified **before** it is published: the temporary copy is checked, and only a
copy that passed the check is given the backup's own name — a file that failed
the check is removed and never published. An existing backup is never
replaced: the verified copy is published with a hard link, which fails when
the name is taken. The destination filesystem therefore has to support hard
links — a local directory does. Where it does not, nothing is published and
the script says so; the verified copy is kept under its temporary name, so the
operator can move it into place by hand. The snapshot leaves the volume **last**,
after the backup has been published: a run that fails before that leaves the
snapshot in the volume, so a failed run never leaves the backup without a copy
at all. The same command
works outside Compose:

```sh
quota-controller backup --path /var/lib/quota-router/quota-router.db   /backup/quota-router-$(date +%F).db
quota-controller verify-backup /backup/quota-router-$(date +%F).db
```

`verify-backup` opens the file read-only, runs SQLite's integrity check and
reads the schema version, so a backup is checked before it is relied on — and
checking it never modifies it.

With a `sqlite3` CLI on the host the same snapshot is one command:

```sh
sqlite3 quota-router.db "VACUUM INTO '/backup/quota-router-$(date +%F).db'"
```

`Store.Backup(path)` never overwrites: it snapshots to a private temporary file
and publishes it with a hard link, which fails if `path` appeared meanwhile. It
returns an error naming the target instead of replacing an existing backup, and a
failed run removes only its own temporary file.

Either way the result is a single file. Do **not** back up with a plain `cp`
while the controller runs: rows still in `-wal` are missed.

Restore. **`deploy/restore.sh` does the whole sequence** — verify, stop, stage,
verify the staged copy, fix the ownership, remove the stale sidecars, replace
in one atomic move, start:

```sh
cd deploy
sh ./restore.sh ./backups/quota-router-20261126-143012-4821.db
```

The live database is replaced only after the staged copy has been verified
inside the volume, and the replacement is a rename within the volume, so it is
atomic: the live database is either the old one or the restored one, never a
half-written mixture. A copy that fails or does not verify leaves the live
database untouched, and the controller is started again on it.

The rename is the commit of the restore: the ownership is fixed and the stale
sidecars are removed **before** it, so nothing that can fail happens after the
database was replaced. The rename carries the ownership of the staged copy over
to the live file.

The steps it performs are the ones below. **`docker compose cp` writes the file
owned by root, and the controller runs as uid 65532**, so the ownership fix is
not optional: without it the controller fails startup with
`sqlite: database is read-only` and restart-loops. The backup is staged inside
the volume under a temporary name, verified there, and moved over the live
database in one rename: the live database is either the old one or the
restored one, never a half-written mixture.

The stage needs room for one more full copy of the database: the copy is
written next to the live file before the rename, so a volume that is nearly
full fails the restore instead of restoring it. Check the free space of the
controller-db volume before a restore, not while it runs.

```sh
cd deploy
# The backup is the file the restore reads. It is mounted under a fixed name,
# so the path inside the container is the same in every step: the file may sit
# in ./backups/ on the host, and the commands below do not have to know.
backup=./backups/quota-router-20261126-143012-4821.db

# The backup is verified before anything is touched.
docker compose run --rm --user 0 -v "$backup:/backup/restore.db:ro" \
  --entrypoint quota-controller quota-controller verify-backup /backup/restore.db
docker compose stop quota-controller
# Staged inside the volume, verified there, and moved into place in one step.
# `chown` itself needs --user 0: as the unprivileged container user it fails
# and the controller then restart-loops on "database is read-only".
docker compose run --rm --user 0 -v "$backup:/backup/restore.db:ro" --entrypoint sh quota-controller -c '
  set -e
  live=/var/lib/quota-router/quota-router.db
  staged=/var/lib/quota-router/quota-router.db.restore
  cp /backup/restore.db "$staged"
  chown 65532:65532 "$staged"
  chmod 600 "$staged"
  quota-controller verify-backup "$staged"
  # Stale sidecars from the replaced file would otherwise be replayed over it.
  # `rm -f` succeeds whether or not they exist: a clean shutdown leaves none.
  # They go before the rename: the rename is the commit of the restore, and
  # nothing that can fail may follow it.
  rm -f "$live-wal" "$live-shm"
  mv -f "$staged" "$live"
'
docker compose start quota-controller
```

Done by hand, keep the property the script keeps: never copy over the live
database. Stage the copy in the volume, verify that copy, and move it into
place in one step. A copy that fails half-way over the live database leaves a
truncated database that the controller will refuse to open; a staged copy that
fails or does not verify is never moved over it, and the live database is left
untouched.

When a step of the procedure fails, the live database was not touched: the
copy is staged under a temporary name, and only the rename replaces the
database. Start the controller again on the database it still has — the script
does exactly that — and run the restore again once the cause is found. A
failure of the verification means the backup itself is not usable: take
another backup rather than this one.

Outside Compose, the same steps: stop the controller, replace the database
file, delete `-wal`/`-shm`, make sure the file is writable by the controller's
uid, start. Migrations re-run on start, so restoring an older backup upgrades it
to the current schema. The `.lock` sidecar is not part of the database and needs
no handling.

Restoring an older backup is safe because the controller re-learns quota state by
polling (issue #13). The restored snapshot is marked with an old `observed_at`;
treat it as stale, not current.

## Verifying a backup is usable

A backup is only useful if it opens and answers:

```sh
sqlite3 /backup/quota-router-2026-11-26.db \
  'SELECT provider, state, observed_at FROM quota_snapshots ORDER BY observed_at DESC LIMIT 5'
```

Or, without a `sqlite3` CLI:

```sh
quota-controller verify-backup /backup/quota-router-2026-11-26.db
# backup /backup/quota-router-2026-11-26.db: 180224 bytes, schema version 12, integrity ok
```

The reported schema version is the highest applied migration. Compare it with
the running controller before a restore: a backup from a newer build is not
readable by an older binary.

`TestBackupIsConsistentUnderWAL` asserts the same in CI: the backup has no
sidecars and returns rows that were still in the WAL.
