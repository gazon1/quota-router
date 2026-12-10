# Issue 158/159 implementation notes

## Management API

The controller now exposes a loopback-only, operator-token-protected management surface under `/v1/admin`:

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

The agent bearer token is separate from the admin operator token. Admin routes require a loopback remote address and the admin token. The static UI at `/admin` also requires a loopback remote address.

Effective configuration is the typed `config.Config`. Secret values remain redacted; only presence metadata is exposed. The management service reuses the existing config validation path. Operator-owned settings are limited to routing mode, routing thresholds, model enablement, and provider enablement. Desired revisions are stored in one versioned JSON file; rollback selects a prior revision. Invalid configs are never published. The effective response also carries the desired revision, active revision, restart-required flag, fingerprint, and provenance.

The LiteLLM integration descriptor reports whether LiteLLM is configured and returns `dashboard_url` only when it is set to an absolute HTTP(S) URL without credentials.

## Operator UI

`web/` contains a React + TypeScript + Vite + Mantine + TanStack Query + React Router client. The production build is copied to `internal/server/static` and served by the existing Go server at `/admin`; like the management API, `/admin` requires a loopback remote address. The UI calls only the management API; it does not read SQLite or write config files.
