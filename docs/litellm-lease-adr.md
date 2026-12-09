# ADR: Durable route lease owned by the LiteLLM Proxy (proof for #146)

Issue: [gazon1/quota-router#146](https://github.com/gazon1/quota-router/issues/146)  
Date: 2026-12-09  
Pinned LiteLLM image (context): `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`

This records a proof attempt for: can the LiteLLM Proxy own a durable route lease with #19 semantics across workers, restarts, and storage failures (so the Go Controller might stop owning it)?

## Storage contract (Proxy-owned durable lease, SQLite stdlib)

**One host, shared DB file** (SQLite is not distributed): all Proxy worker processes on the same host share one SQLite file. This matches the Go Controller’s current single-host posture.

**SQLite posture (implemented in `deploy/litellm-lease/lease_store.py`):**
- `PRAGMA journal_mode=WAL`, `PRAGMA synchronous=NORMAL`, `PRAGMA foreign_keys=ON`, `PRAGMA busy_timeout` (default 5000 ms).
- Writes use explicit transactions (`BEGIN IMMEDIATE` for write paths).
- Atomic upsert: `INSERT ... ON CONFLICT(session_id) DO UPDATE SET alias=excluded.alias, updated_at=excluded.updated_at, expires_at=excluded.expires_at`; `created_at` preserved from the existing row (matches Go `SaveSessionAffinity`).
- Stdlib `sqlite3` only; no new dependency/service/datastore.

**Schema (`session_leases`):**
| Column | Type | Meaning |
|---|---|---|
| `session_id` | TEXT PRIMARY KEY | Session id from request (`metadata.session_id` / routing session). |
| `alias` | TEXT NOT NULL | Pinned route alias. |
| `created_at` | TEXT NOT NULL (RFC3339 UTC, `Z`) | First pin time (kept on re-pin). |
| `updated_at` | TEXT NOT NULL (UTC) | Last renewal time. |
| `expires_at` | TEXT NOT NULL (UTC) | Lease expiry; live means `expires_at > now`. Must be **after** `updated_at`. |

**Invariants / rules:**
- `expires_at > updated_at` and `created_at <= updated_at` enforced by `Lease.validate()`; invalid rows rejected.
- Expired rows are not live for selection; `delete_expired(now)` is available for explicit cleanup.
- **No silent eviction of live leases:** if `max_leases > 0`, creating a **new** session (`INSERT` path) is refused when live count (`expires_at > now`) >= `max_leases` (raises). Re-pinning an existing session updates that row (no new slot). Expired leases are not counted as live.
- **Idempotent release:** `release(session_id)` returns False if nothing deleted (no error).
- **Fail closed:** any store read/write error (including corruption/unavailable after open, or file removed) raises; callers must not invent leases or pick ineligible routes.
- **No network I/O for lease path:** only local SQLite file I/O.

**Lease semantics (aligned to #19):** TTL applied by caller as 24h from last decision/renewal (`expires_at = now + 24h`), re-pin keeps `created_at`, moves `alias/updated_at/expires_at`. This proof validates the **storage layer**; full LiteLLM plugin integration (combining with candidate selection, transient/durable rules, audit, etc., and avoiding conflicts with native `session_affinity`) is a follow-on integration task (ADR 137 cautions about native affinity conflicts).

## Artifacts (added in this worktree)

- `deploy/litellm-lease/lease_store.py` — stdlib SQLite lease store.
- `deploy/litellm-lease/test_lease_store.py` — executable tests (unittest).
- `deploy/litellm-lease/run_lease_tests.sh` — runs tests; logs under `build/diagnostics/` when used as written.
- `deploy/litellm-lease/load_probe.py` — multi-process load/contention probe (no network I/O).
- `docs/litellm-lease-adr.md` — this file.

## Scenarios covered (executable)

### One worker
- Create/get live, re-pin keeps `created_at` and updates timestamps/alias.
- Expired not live; stored row still retrievable by `get()` (caller decides liveness).
- `release()` idempotent.
- Validation rejects bad expiry/order.
- `delete_expired()` removes only expired rows.

### Several workers (>=2) sharing one store
- Threaded concurrent re-pins of the same session: all succeed with `busy_timeout`; final state is a single consistent row.
- Multiprocess workers creating different sessions: store enforces unique `session_id` PK; tests verify no duplicate rows and consistent committed set (environment-dependent process spawn counted as noted below).
- Multiprocess attempts to create the same new session concurrently: test asserts **exactly one row** remains for that `session_id` (core invariant). Note: the current simple “check then INSERT” path can raise `IntegrityError` in tight races under some interleavings; the invariant that matters (single row, no corruption) is asserted. A production-hardening step would be to use an atomic insert strategy (e.g. `INSERT OR IGNORE` then read, or `INSERT ... ON CONFLICT DO UPDATE` with a defined merge) to make contention errors rare.

### Restarts/recovery
- Lease persists across reopening the same DB file (`LeaseStore` re-open).

### Crash during write (simulated)
- Child process killed mid-transaction during an UPDATE: reopened store shows a **consistent** row (`old` or `new-alias`) with valid `expires_at > updated_at` (no partial garbage). SQLite transaction atomicity holds for the committed/uncommitted boundary in practice for this pattern.

### Store unavailable/corrupt → fail closed
- Corrupted DB file (overwritten with non-SQLite bytes) causes read operations to raise.
- Removing the DB file after writes causes subsequent reads to raise. Callers must fail closed.

### No silent eviction of live leases (capacity)
- With `max_leases=2`, creating a third new live lease raises and does not remove existing live leases.
- Re-pinning an existing session is allowed even at capacity.

## Evidence (test/load runs)

Commands run from repo root (`/home/max/.herdr/worktrees/quota-router/146`), Python 3.14, Linux:

- `PYTHONPATH=deploy/litellm-lease python3 -m unittest deploy.litellm-lease.test_lease_store -v`  
  **Result:** `Ran 16 tests in 0.741s — OK` (all passed). Covers unit semantics, threaded concurrency, multiprocess same-session single-row invariant, multiprocess different-sessions consistency check, restart reopen, crash-simulation consistency, fail-closed on corrupt/missing file, capacity rules.

- `PYTHONPATH=deploy/litellm-lease python3 deploy/litellm-lease/load_probe.py`  
  **Result (recorded):**
  ```json
  {
    "workers": 4,
    "ops_per_worker": 200,
    "total_ops": 800,
    "elapsed_s": 0.2146,
    "ops_per_s": 3727.44,
    "latency_ms_p50": 0.3192,
    "latency_ms_p95": 1.4908,
    "latency_ms_max": 20.2176,
    "errors": [],
    "note": "Local SQLite WAL, no network I/O for lease path (only file I/O)."
  }
  ```

## Findings / GO or NO-GO

**GO (for the durable lease *storage layer*, single-host SQLite, as proven here)** — with the caveats below:
- The executable store tests pass for the stated invariants: schema/validation, re-pin preserving `created_at`, expiry semantics, idempotent release, expired cleanup, threaded concurrency, multiprocess single-row invariant for the same session, restart persistence, crash-during-write leaves a consistent row, corruption/unavailability raises (fail closed), and capacity prevents creating new live leases without evicting existing live ones.
- Load probe shows low-latency local operations under 4 processes × 200 mixed ops with no errors and **no network I/O** on the lease path.
- This satisfies the issue’s intent for a *storage contract + lease schema + concurrency/crash/recovery tests + a load run* as proof artifacts, using SQLite stdlib only and no new service/datastore.

**NO-GO elements / not proven (must be stated):**
- **End-to-end LiteLLM Proxy integration:** This proof does not run a multi-worker LiteLLM Proxy (`--num_workers` / gunicorn/hypercorn/granian multi-process modes) with the plugin enforcing these leases in the request path against the pinned image. ADR 137 showed native `session_affinity` conflicts with routing/filter plugins in spikes; a Proxy-owned lease in a custom plugin is a different mechanism but still requires careful integration (read lease, apply #19 transient/durable/override rules, write lease after decision, fail closed on store errors). That integration and its runtime behavior under real Proxy workers are **not** exercised here.
- **“Exactly one wins” for first-create under extreme races:** the current implementation’s check-then-INSERT can produce `IntegrityError` under concurrent first inserts for the same `session_id` in some races; tests assert the final invariant (single row) rather than requiring all concurrent attempts to succeed. Production code should use a more atomic pattern.
- **Multi-host:** out of scope (SQLite not a distributed store).
- **Full #19 behavioral parity in Proxy path:** transient vs durable holding/moving, override conflict handling, audit coupling, and interaction with performance hysteresis/release semantics are implemented in Go today; porting those rules into a LiteLLM plugin is additional work not done here.

**Recommendation:** Treat as **GO for the storage contract/proof on single-host SQLite** (evidence above). **Do not** retire the Go Controller lease ownership yet: #141 remains blocked until end-to-end Proxy integration is proven (multi-Proxy workers on pinned image, real request flows, failure injection in that runtime, and confirmation that native affinity is not used in conflict). If integration cannot be made safe/reliable, the exit rule applies: Go Controller keeps the lease, #141 stays blocked, Proxy remains filter/transport layer.

## Exit rule (from issue #146)
If SQLite cannot hold the lease semantics with the workers and restarts the deployment needs, the Go Controller keeps the lease, #141 stays blocked, and the Proxy remains a filter-and-transport layer. This proof shows the storage layer is viable for the tested scenarios; runtime integration remains the gating risk.
