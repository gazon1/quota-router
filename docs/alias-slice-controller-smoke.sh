#!/usr/bin/env bash
# Example smoke for controller-as-publisher alias state (path A).
# NOT a full e2e: it only proves that calling /v1/routing/select publishes GET /v1/alias/state.
# Prerequisites:
#   - quota-controller running with this tree's code (so /v1/alias/state is served)
#   - QUOTA_ROUTER_AUTH__TOKEN set (matches server auth)
#   - Controller has usable routing state (poll cycles/quota/health or controlled seed) for the request
#   - curl, jq (optional)
set -euo pipefail

CONTROLLER_URL="${CONTROLLER_URL:-http://127.0.0.1:8080}"
TOKEN="${QUOTA_ROUTER_AUTH__TOKEN:-}"

if [[ -z "$TOKEN" ]]; then
  echo "ERROR: set QUOTA_ROUTER_AUTH__TOKEN" >&2
  exit 2
fi

# Minimal RouteRequest matching internal/routing/request.go (adjust for your catalogue/capabilities)
BODY='''{
  "version": 1,
  "session_id": "smoke-alias-1",
  "task_class": "routine",
  "capabilities": { "streaming": false, "tool_calling": false, "structured_output": false }
}'''

echo "=== POST /v1/routing/select ==="
RESP="$(curl -sS -w "
__HTTP_CODE__:%{http_code}" -X POST "$CONTROLLER_URL/v1/routing/select" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d "$BODY")"
CODE="$(echo "$RESP" | sed -n 's/^__HTTP_CODE__://p')"
JSON="$(echo "$RESP" | sed '/^__HTTP_CODE__:/d')"
echo "HTTP $CODE"
echo "$JSON"

echo
echo "=== GET /v1/alias/state ==="
STATE="$(curl -sS -w "
__HTTP_CODE__:%{http_code}" "$CONTROLLER_URL/v1/alias/state" \
  -H "Authorization: Bearer $TOKEN")"
SCODE="$(echo "$STATE" | sed -n 's/^__HTTP_CODE__://p')"
SJSON="$(echo "$STATE" | sed '/^__HTTP_CODE__:/d')"
echo "HTTP $SCODE"
echo "$SJSON"

# Basic sanity (non-fatal if jq missing)
if command -v jq >/dev/null 2>&1; then
  echo
  echo "=== sanity (jq) ==="
  echo "$SJSON" | jq -e '.chosen_deployment and .version and .observed_at and .max_age_seconds' >/dev/null \
    && echo "OK: required DecisionDoc fields present (chosen_deployment may be __no_route__)" \
    || { echo "FAIL: missing required fields"; exit 1; }
fi

echo
echo "Done. For full e2e matrix see docs/alias-slice-controller-validation.md"
