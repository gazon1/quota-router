# Issue 158/159 implementation notes

## Management API

The controller exposes a loopback-only, operator-token-protected management surface under `/v1/admin`:

- `GET /v1/admin/config`
- `GET /v1/admin/config/schema`
- `POST /v1/admin/config/validate`
- `POST /v1/admin/config/preview`
- `POST /v1/admin/config/apply`
- `GET /v1/admin/integrations/litellm`
- `GET /v1/admin/providers`
- `PATCH /v1/admin/providers/{id}`
- `GET /v1/admin/models`
- `PATCH /v1/admin/models/{id}`
- `GET /v1/admin/audit`
- `POST /v1/admin/config/rollback`

The agent bearer token is separate from the admin operator token. Admin routes require a loopback remote address and, when `admin.token` is set, the operator token. The static UI at `/admin` and `/admin/assets/*` is loopback-only as well.

### Revision store

Operator-owned settings are the explicit allowlist: routing mode, routing thresholds, model enablement, and provider enablement. They are persisted in one versioned JSON file (`admin.config_path`). The startup sequence loads and validates that file **before** the poller, selector, route service, metrics, and HTTP server are constructed, so the management API, polling and routing all use the same effective configuration.

- A missing file starts at revision 0. A malformed, non-monotonic, unknown-field or invalid revision file fails startup; it is never silently reset.
- `expected_revision` is mandatory on apply, provider/model toggles and rollback. A missing precondition is `400`, a stale one is `409`. `expected_revision: 0` is an exact precondition, not a sentinel for "skip".
- A mutation validates the candidate first and publishes the new revision file atomically (same-directory temporary file, `fsync`, `rename`). A failure before `rename` leaves the desired revision, the file and the runtime state unchanged.
- Once `rename` succeeds the file is published, so the in-memory desired revision advances even if the following directory `fsync` fails. That failure is reported as `crash_durability_confirmed: false`: the revision is visible to readers and to a restart, but it may not survive an abrupt crash. A later successful mutation re-runs the directory `fsync` and confirms durability. The API does not turn a published revision into a rejected mutation.
- Rollback publishes a **new** revision whose contents are copied from the selected historical revision. It does not move the current pointer backwards or reuse a revision id.
- Revisions contain no secrets; only the allowlisted operator settings are stored.
- An empty `admin.config_path` keeps revision 0 in memory for tests/development but rejects mutations with `503` and a clear error. The UI never presents such a change as durable desired configuration.
- `admin.config_path` must not resolve to `sqlite.path` or its `-wal`/`-shm` sidecars. Paths are compared as normalized absolute paths with existing symlinks resolved, and startup fails before either the admin store or SQLite is opened. The revision file is published with `rename`, so a collision would otherwise replace the database with JSON.

The effective response distinguishes **desired** from **active**: after a successful apply, `desired_revision` moves forward while `active_revision` remains the revision the running process loaded at startup. `restart_required` is `desired_revision != active_revision`; `fingerprint` and `active_fingerprint` identify the two configurations.

### Wire contract

Management responses use explicit DTOs, never `config.Config` directly, so the JSON contract is stable and cannot accidentally expose a secret or a loader-only field:

- `ConfigResponse { desired_revision, active_revision, restart_required, crash_durability_confirmed, fingerprint, active_fingerprint, provenance, config }`
- `config` contains `server`, `litellm`, `providers`, `polling`, `routing`, `performance`, `shadow`, `sqlite`, `observability`, `admin`. Provider and LiteLLM credentials appear only as `api_key_configured`; `admin.token` appears only as `token_configured`.
- All field names are lower snake case; `internal/admin` and `internal/server` tests assert the exact serialized keys.

The LiteLLM integration descriptor reports whether LiteLLM is configured and returns `dashboard_url` only when it is set to an absolute HTTP(S) URL without credentials.

### Provider disablement

`providers.<id>.enabled` is carried into the runtime catalogue (`settings.Catalogue.Providers`) and is a hard constraint in three places:

- `Selector.initialCandidates` eliminates every alias of a disabled provider with the stable `provider_disabled` reason code before capabilities, availability, affinity, quota/unknown-quota opt-in, cooldown and manual override.
- `deployment.Eligible`/`Filter` keep the provider map in the narrow selector catalogue, so a disabled provider is refused even with fresh quota/health.
- `deployment.Publish` omits disabled providers from the published snapshot, so a LiteLLM plugin never sees them as candidates.

Polling still skips disabled providers. Re-enabling does not revive stale observations: the existing freshness contract still applies.

## Operator UI

`web/` contains a React + TypeScript + Vite + Mantine + TanStack Query + React Router client. The production build is copied to `internal/server/static` and served by the existing Go server at `/admin`; like the management API, `/admin` and its assets are loopback-only. The UI calls only the management API; it does not read SQLite or write config files.

- Navigation uses the browser history router under `/admin`; the Go handler serves the embedded index for client-side routes (including refresh) and `/admin/assets/*` for the built bundle.
- The operator token is **not** in the bundle and is not returned by the server. `GET /admin/runtime-config` returns only `{ "token_required": bool }`. The UI prompts for the token at runtime and keeps it only in a module-scoped JavaScript variable, never in `localStorage` or `sessionStorage`; reloading the page or opening a new tab clears it and prompts again.
- The Dashboard shows `crash_durability_confirmed` and warns when a published revision could not confirm directory durability.
- The API client normalizes JSON errors into `ApiError` and surfaces `409` revision conflicts and `403` authorization failures instead of rendering stale config as a successful mutation.
- Provider/model changes confirm first, use the desired revision as the `expected_revision`, and rely on the server-side validation/apply path. The UI shows desired vs active revision and `restart_required`.
- The Dashboard exposes the LiteLLM Dashboard link only when the management API returns a valid `dashboard_url`, and opens it in a new tab without forwarding credentials.
- Non-embedded paths are not invented by the server: the build references exactly the hashed assets committed under `internal/server/static/assets`.

Rebuild assets with:

```sh
cd web
npm ci
npm run build
# copy web/dist/index.html and web/dist/assets/* into internal/server/static/
```

Run the real-browser smoke test with:

```sh
cd web
npm run test:e2e
```

The test starts a test-only Go harness around the production HTTP handler, loads the embedded UI in Chromium, enters the operator token, reads config/providers/models, performs one revision-checked provider toggle, checks desired/active/restart state, and reloads to confirm the token prompt returns. On a fresh machine install the matching browser first with `npx playwright install chromium`.
