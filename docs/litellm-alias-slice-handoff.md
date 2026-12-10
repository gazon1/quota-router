# Alias-slice handoff contract (Go decision -> LiteLLM plugin)

Status: **locked for this slice** (issue #146).  
Scope: narrow alias/deployment enforcement only. Go remains the source of truth for routing/lease/affinity decisions; LiteLLM applies the published decision.

## Prod form (one form)

**HTTP, narrow decision document.** No file/socket handoff in production.

The contract is `GET /v1/alias/state` returning a `DecisionDoc` JSON (same shape for any publisher that follows this doc).

### Publisher modes (choose explicitly)

1. **Controller API publisher (recommended to validate “real decide flow”)**  
   - The quota-controller HTTP server (`/v1/route`, `/v1/routing/select`, …) uses `RouteService.Route()`, which runs the **real** selector against live state (poll cycles/health/quota from the controller store), persists decisions/affinity, and **publishes** the latest `DecisionDoc` in memory (via the in-process publisher wired in `cmd/quota-controller`).  
   - LiteLLM plugin polls **`ALIAS_GO_URL`** (e.g. `http://quota-controller:8080`) → `GET /v1/alias/state`.  
   - **Semantics:** publishes the **latest decision produced by controller routing API calls** (`/v1/route` / `/v1/routing/select`). This is **not** automatically invoked for every LiteLLM upstream request unless your client/orchestrator calls the controller first for the session/request flow you define. Document the call site explicitly.  
   - **Durable across restart:** the latest doc is persisted in the controller's `controller_state` table (`alias_state` key) and rehydrated at startup, so a restart does not empty the endpoint while the doc is still within its `max_age_seconds`. A rehydrated doc that is already stale (or future-dated) is **not** served: `GET /v1/alias/state` returns **503** until the next successful `RouteService.Route()` publishes a fresh one (`chosen_deployment` may be `__no_route__` when the decision selects nothing). The plugin's version check never sees a rollback: the restored version keeps increasing. A stored doc that cannot be read or validated is a startup error, not a silent version reset.
   - **A failed publication fails the routing request:** when the publisher is attached, `POST /v1/route` / `POST /v1/routing/select` return **503** if the alias doc cannot be persisted, because LiteLLM would otherwise keep enforcing the previous doc. The last committed doc stays served and its version does not advance.

2. **Harness sidecar publisher** (`deploy/litellm-alias-slice/goservice`, opt-in override `deploy/compose.alias-slice.override.yaml`).  
   - Computes decisions via real selector from fixture/watch or from a durable sqlite DB depending on config (`ALIAS_GO_DB`, `ALIAS_GO_FIXTURE`/watch). Useful for harness/e2e; **not** evidence of “decisions from `RouteService.Route()` on the production controller HTTP path” unless explicitly wired that way.

Legacy/harness endpoints on the sidecar (`POST /v1/alias/decide`, `POST /__release`, `/__state`) are auxiliary; **production LiteLLM integration consumes only `GET /v1/alias/state`**.

Plugin: polls `ALIAS_GO_URL` + `/v1/alias/state` (env `ALIAS_GO_URL`), validates freshness/version, enforces `chosen_deployment`. File fallback (`ALIAS_STATE_FILE`) is **offline/local dev only**.

## Contract (DecisionDoc)

Required fields (enforced by plugin `parse_state`):
- `version` (int, >0, monotonically non-rolling-back per publisher as implemented)
- `observed_at` (RFC3339 timestamp with timezone)
- `max_age_seconds` (int, >0)
- `chosen_deployment` (string, non-empty; the selected deployment's `litellm_params.model`, supplied by the catalogue `deployment` field for the chosen alias)

Required by the controller-published path and enforced on the request path:
- `ticket` (non-empty opaque string). Go generates it once per decision and carries the same value in the returned `Decision`, the audit payload and this document. The plugin rejects a request whose `decision_ticket`/`alias_decision_ticket`/`ticket` metadata is missing or differs from the published ticket. For a single-request Codex Router test transport, LiteLLM also exposes inbound headers under `metadata["headers"]`; the plugin accepts exact-match `x-decision-ticket`, `x-alias-decision-ticket` or `x-quota-router-decision-ticket`. A static header is not request-scoped correlation.

Optional diagnostic fields (ignored by plugin, may be present): `decision_id`, `session_id`, `selected_reason_code`, `no_route_reason_code`. Unknown fields ignored; required set stable.

## Failure / safety semantics

- Missing/invalid/stale/future/rolled-back/same-version-conflict behavior as enforced by the plugin → **fail closed** (no eligible candidate). No route → publisher emits `chosen_deployment="__no_route__"` (sentinel).
- **Single latest document, not request-scoped:** the publisher holds one global document. If request B publishes after request A, A's ticket no longer matches the latest document and A fails closed; the publisher does not retain A's state. This is safe but only suitable for sequential or explicitly serialized traffic. Per-request lookup by ticket and bounded TTL is a separate architectural task.
- **Exact deployment identity:** the plugin compares `chosen_deployment` to LiteLLM's candidate model string. On the pinned image that string is the deployment's `litellm_params.model` (for example `openai/MiniMax-M2.7`), not the public model name or the routing alias. The controller catalogue carries that value in `deployment`; the publisher fails closed if an enabled alias has no deployment identity. `fast` and `free-coding` are cross-checked against `deploy/litellm-config.yaml`.
- **Codex Router custom endpoint:** a real Codex CLI → Codex Router → LiteLLM transport works for `openai-chat`. Codex Router has no per-request `decision_ticket` hook; a static provider header can carry the ticket for a single-request test, but without it the plugin fails closed. See `docs/codex-router-custom-endpoint-spike.md`.
- Plugin never selects routes, never polls quota, never owns leases; it only enforces the published decision.
- Native LiteLLM `session_affinity` must not conflict with this plugin (ADR 137).
- **`GET /v1/alias/state` authentication:** the route requires the same `Authorization: Bearer <token>` as every other API route and answers **401** without it - an unset `auth.token` refuses it too, it is not an implicit trusted-network exemption (the server listens on all interfaces by default). The plugin sends the token from `ALIAS_GO_TOKEN`; point it at the same value as `QUOTA_ROUTER_AUTH__TOKEN`.
- **Controller restart:** the last doc is persisted and rehydrated (see publisher mode 1). A restart serves the persisted doc again while it is fresh, and **503** once it is stale until the next `RouteService.Route()` call publishes a new one. A persisted doc that cannot be read or validated stops startup instead of resetting the version. Fail-closed either way.

## Operational enablement (opt-in)

- **Defaults unchanged:** `deploy/compose.yaml` and `deploy/litellm-config.yaml` are **not** switched by this slice.
- **Harness sidecar path (opt-in):** `deploy/compose.alias-slice.override.yaml`, `deploy/litellm-config.alias-slice.example.yaml`, `deploy/Dockerfile.alias-publisher`, plugin mounted from `deploy/litellm-alias-slice/plugin`, `ALIAS_GO_URL` pointing at the sidecar. Use only when you intentionally run that sidecar.
- **Controller-as-publisher path (recommended to validate “real decide flow”):** run the controller built from this tree so `/v1/alias/state` is served; set LiteLLM `ALIAS_GO_URL` to the controller (e.g. `http://quota-controller:8080` in compose). You may not need the sidecar; do **not** run conflicting publishers against the same plugin without an explicit plan.
- **Enable only when publisher reachable.** If `ALIAS_GO_URL` is set but state missing/unreachable/invalid, plugin fails closed.
- **Monitoring (minimum):** probe `GET /v1/alias/state` (HTTP 200 + valid doc, age vs `max_age_seconds`, alert on prolonged 503/invalid, alert on unexpected sustained `__no_route__`); LiteLLM plugin audit files when set (`ALIAS_AUDIT_FILE`, `ALIAS_READS_FILE`, `ALIAS_CURRENT_FILE`); correlate with controller `/v1/routing/decisions` / logs via `decision_id` when present.
- **Fail-closed is the degradation mode.** “No usable state” means refusal, not silent fallback to ungoverned routing.

## What this proves (harness, pinned image)

See `docs/fixtures/litellm-alias-slice/slice-e2e-report.json` (PASS in that harness context) with real `routing.Selector` in the sidecar harness and pinned LiteLLM `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`. Scenarios recorded there include fail-closed no-state, baseline, retry/parallel/re-decision/durable-affinity/multi-worker cases as documented in that report.

## What this does NOT prove

- That every production LLM request path automatically calls `RouteService.Route()` unless you wired that call site (controller API publisher mode depends on it).
- Distributed multi-host lease beyond referenced single-host/sqlite assumptions.
- Mid-flight in-request alias mutation.
- Production end-to-end verification of the restart/rehydration path (the persisted doc is restored by unit tests, not yet by a recorded controller-restart e2e).
- Full end-to-end proof of item 2 of the current goal until checks run against the chosen production/controller decide path with recorded artifacts.

## Validation checklist (items 1–2 of current goal)

When validating via **controller API publisher**:
1. Drive real decisions via `POST /v1/routing/select` (or `/v1/route`) with realistic `session_id`, task/capabilities against a controller that has live poll/health/quota state (or controlled seeded state) so `RouteService.Route()` runs.
2. Verify `GET /v1/alias/state` reflects those decisions (`chosen_deployment`, `decision_id`, reasons, TTL fields).
3. Run LiteLLM alias-slice e2e-style checks against that path (retry 0/1, parallel same/different session semantics you define, re-decision after state change, controller restart behavior, multi-worker LiteLLM) with `ALIAS_GO_URL` pointing to the controller. Criteria: **no cross-alias escape**, **fail-closed without/with invalid state**. Record logs under `build/diagnostics/` and a report (e.g. JSON) alongside the harness report pattern.
