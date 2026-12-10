# Validation: alias-slice via controller publisher (real RouteService.Route() path)

This is the recommended path to validate **goal items 1–2** for “real decide flow”:
- Quota-controller (built from this repo) runs `RouteService.Route()` on `POST /v1/route` or `POST /v1/routing/select` and publishes the latest `DecisionDoc` in memory → `GET /v1/alias/state`.
- LiteLLM runs with alias-slice plugin (`deploy/litellm-config.alias-slice.example.yaml`, plugins from `deploy/litellm-alias-slice/plugin`) and `ALIAS_GO_URL` pointing to the controller.

**Do not** use the sidecar harness publisher as evidence for item 1 except for comparison. Defaults `deploy/compose.yaml`/`deploy/litellm-config.yaml` remain unchanged.

## Preconditions

- Controller has live or **controlled seeded** state so `RouteService.loadSelectState` is meaningful (poll cycles in sqlite/store). For deterministic tests you may seed DB rows consistent with `routing.Selector` inputs (providers/aliases as in your config and in LiteLLM model list).
- `QUOTA_ROUTER_AUTH__TOKEN` set; calls to `/v1/routing/select` require bearer auth. When the token is set, `GET /v1/alias/state` requires it too (the plugin sends it as `ALIAS_GO_TOKEN`); it is unauthenticated only when no token is configured (internal/trusted network).
- Pinned LiteLLM image unchanged: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`.
- Plugin env (typical): `ALIAS_GO_URL`, `ALIAS_POLL_SECONDS` (e.g. 0.2–1), audit paths optional. Keep `router_settings.num_retries: 0` for strict no-escape checks; test `num_retries: 1` separately (must stay on allowed chosen set).

## Step 1 — Drive a real decision and verify state

Example (adapt host/port/token/session):

```bash
curl -sS -X POST http://127.0.0.1:8080/v1/routing/select \
  -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "version": 1,
    "session_id": "val-s1",
    "task_class": "routine",
    "capabilities": {"streaming": false, "tool_calling": false, "structured_output": false}
  }'
```

Then:

```bash
curl -sS http://127.0.0.1:8080/v1/alias/state
```

Expect a `DecisionDoc` with `version`, `observed_at`, `max_age_seconds`, `chosen_deployment` (or `__no_route__`), plus optional `decision_id`, `session_id`, reason codes. If `auth.token` is configured, send `Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN` to this route too. Note: **after controller restart the last doc is rehydrated from `controller_state` while it is still fresh**; once it is stale the route returns 503 until another `RouteService.Route()` call publishes state.

## Step 2 — LiteLLM alias-slice e2e-style matrix (record artifacts)

Run against LiteLLM pointed at `ALIAS_GO_URL` (controller). For each scenario record: commands, timestamps, `/v1/alias/state` snapshots, LiteLLM/plugin audit excerpts, upstream call evidence (as in `deploy/litellm-alias-slice/probe_e2e.py` pattern), and final PASS/FAIL.

Scenarios (mirror harness intent):

1. **No state / fail-closed**: start fresh controller or ensure no prior Route call published state in this process context you care about → plugin must fail closed (no cross-alias routing). Document observed behavior.
2. **Baseline**: one `/v1/routing/select` → state set → single request through LiteLLM goes to `chosen_deployment` (or correct mapping).
3. **retry=0**: simulate failure of chosen upstream; verify no cross-alias escape (per plugin+config policy).
4. **retry=1**: verify retries stay within allowed chosen set / no cross-alias escape as defined by slice.
5. **Parallel same session**: concurrent requests with same `session_id` (if your client flow sets it) — document expected behavior given **latest-state publisher** semantics.
6. **Parallel different sessions**: document semantics (latest state is global in-memory latest doc from Route calls).
7. **Re-decision**: change underlying state (seed new poll/health/quota or call select under different conditions) → call `/v1/routing/select` again → `/v1/alias/state` updates → subsequent LiteLLM traffic follows new `chosen_deployment`.
8. **Controller restart**: stop/start controller → within `max_age_seconds` of the last publish the rehydrated state is served again; after it goes stale, `/v1/alias/state` 503 until next Route call → plugin fails closed; after re-driving a Route call, state returns.
9. **Multi-worker LiteLLM**: `--num_workers 2` (or compose equivalent) under parallel load, same criteria (no escape).

Criteria: **no cross-alias escape**, **fail-closed without/with invalid state**.

## Step 3 — Artifacts

- Logs: `build/diagnostics/alias-slice-controller-<timestamp>.log` (create dir if needed).
- Report: JSON or Markdown, e.g. `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-<date>.json`, referencing this checklist and the controller git SHA.

## Notes

- `/v1/alias/state` requires bearer auth when `auth.token` is set (`ALIAS_GO_TOKEN` in the plugin must match it), and is open only when no token is configured: keep on trusted network.
- Do not enable native LiteLLM `session_affinity` conflicting with this plugin (ADR 137).


## Recorded evidence (controller-publisher path A)

- Filled PASS report (real `RouteService.Route()` → `/v1/alias/state` → LiteLLM alias-slice plugin, pinned image unchanged): `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-2026-12-09.json` (overall PASS; no_cross_alias_escape PASS; fail_closed_without_or_invalid_state PASS; 9/9 scenarios PASS including retry 0/1, parallel same/different session, re-decision, controller restart, multi-worker LiteLLM `--num_workers 2`).
- Run logs: `build/diagnostics/alias-slice-controller-e2e-20261209-095113-rerun2.log`, `build/diagnostics/alias-slice-controller-e2e-controller-20261209-095113.log`, `build/diagnostics/alias-slice-controller-e2e-controller-restart-20261209-095113.log`.
- Failed attempts (kept for traceability): `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-2026-12-09-first-attempt-fail.json` (seed timestamp format), `docs/fixtures/litellm-alias-slice/controller-path-e2e-report-2026-12-09-second-attempt-fail.json` (harness master-key mismatch); both fixed, rerun2 PASS.
- Defaults `deploy/compose.yaml` / `deploy/litellm-config.yaml` were switched to alias-slice (controller path A) by explicit decision (p.4): plugin + `ALIAS_GO_URL=http://quota-controller:8080` + audit env wired in defaults; pinned LiteLLM image digest unchanged. Opt-in override/example remain as reference. Rollback: revert the default wiring / use opt-in override without alias-slice wiring.
