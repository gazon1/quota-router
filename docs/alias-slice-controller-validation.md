# Validation: alias-slice via the controller decision path

This validates the real controller path:
- `RouteService.Route()` on `POST /v1/route` or `POST /v1/routing/select` commits one routing outcome to SQLite.
- LiteLLM alias-slice reads the one decision named by the request metadata from `GET /v1/alias/decisions/{decision_id}?session_id=...`.
- `/v1/alias/state` is diagnostic only; it is not an enforcement source.

## Preconditions

- Controller state is live or deliberately seeded so `RouteService.loadSelectState` is meaningful.
- `QUOTA_ROUTER_AUTH__TOKEN` is set. The routing, decision-read and diagnostic routes require the bearer token; the plugin sends `ALIAS_GO_TOKEN` or the file named by `ALIAS_GO_TOKEN_FILE`.
- LiteLLM requests carry `metadata.decision_id` and `metadata.session_id`. The shipped Go agent adds both automatically; direct proxy clients must add them.
- Pinned LiteLLM image: `ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3`.
- Plugin env: `ALIAS_GO_URL` plus optional audit paths. Keep `num_retries: 0` for strict no-escape checks; test `num_retries: 1` separately.

## Step 1 — Drive a decision and read that exact decision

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

Take `decision.decision_id` from the response, then read it back for the same session:

```bash
curl -sS -H "Authorization: Bearer $QUOTA_ROUTER_AUTH__TOKEN" \
  "http://127.0.0.1:8080/v1/alias/decisions/$DECISION_ID?session_id=val-s1"
```

Expect the `DecisionDoc` for that decision. The same id with another session must return 404. The diagnostic `GET /v1/alias/state` may be recorded alongside it, but it is not what LiteLLM enforces.

## Step 2 — LiteLLM matrix

For each scenario record: commands, timestamps, the request metadata, decision-endpoint responses, plugin audit, upstream-call evidence and PASS/FAIL.

1. **Missing metadata**: request without `decision_id` or `session_id` fails closed with zero upstream calls.
2. **Baseline**: one controller decision, then a LiteLLM request carrying its ids reaches `chosen_deployment` only.
3. **Cross-session id**: use session A's `decision_id` with session B's `session_id`; the endpoint returns 404 and the plugin fails closed.
4. **retry=0**: chosen upstream fails; no cross-alias escape.
5. **retry=1**: both attempts stay on the same request-specific deployment.
6. **Parallel same session**: concurrent requests with one decision id all use that decision.
7. **Parallel different sessions**: two concurrent decisions with different deployments are each enforced in their own requests.
8. **Re-decision**: issue a new route for the same session; subsequent requests with the new decision id use the new deployment.
9. **Controller restart**: a fresh request still reads its decision from SQLite while fresh; after `max_age_seconds` the endpoint document is rejected as stale and the plugin fails closed until a new decision is made.
10. **Multi-worker LiteLLM**: `--num_workers 2` under parallel load; no cross-alias escape.

Acceptance criteria: **no cross-session decision reuse**, **no cross-alias escape**, and **fail-closed for missing/stale/unknown state**.

## Artifacts

- Controller/plugin logs under `build/diagnostics/`.
- A JSON or Markdown report referencing this checklist and the controller git SHA.
- Raw `/v1/alias/decisions/...` and diagnostic `/v1/alias/state` snapshots.

## Historical evidence

The reports dated 2026-12-09 were produced against the previous global latest-state publisher. They are historical harness evidence, not proof of the request-scoped contract. Re-run the matrix above against the controller path before claiming the new contract verified end-to-end.

The focused pinned-image check is automated:

```bash
sh deploy/litellm-alias-slice/run-request-scoped-e2e.sh
```

It routes two real agent sessions through the controller, sends their metadata
through the pinned LiteLLM image, and asserts that each upstream receives only
its own deployment. Missing metadata, a cross-session id, and a decision used
against the wrong alias all fail closed with no upstream call.
