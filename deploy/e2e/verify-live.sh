#!/bin/sh
# Live verification of an already configured deployment (issue #76).
#
# The deterministic smoke run (run-e2e.sh) proves that the deployment works
# against a provider double. This script verifies the deployment the operator
# actually configured, with the credentials it actually uses.
#
# It does not change the deployment's configuration or its container lifecycle:
# it does not start, stop or reconfigure a single container. It asks the
# controller for one route, calls the proxy once with the alias that route
# returned and reports one usage attempt. The deployment keeps serving exactly
# as before; what the run leaves behind is one routing decision and one usage
# row, and those stay in the database.
#
# It does spend the provider's quota: the proxy call is a real model call.
#
# Usage:
#   QUOTA_ROUTER_LIVE_TOKEN=... QUOTA_ROUTER_LIVE_PROXY_KEY=... \
#     deploy/e2e/verify-live.sh
#
# The endpoints default to the production compose file (deploy/compose.yaml):
# the controller on http://127.0.0.1:8080 and the proxy on
# http://127.0.0.1:4000. The token is the deployment's own
# QUOTA_ROUTER_AUTH__TOKEN - the controller has no unauthenticated mode - and
# the proxy key is the proxy's master key.
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)

if [ -z "${QUOTA_ROUTER_LIVE_TOKEN:-}" ]; then
	echo "the live verification needs the deployment's controller token:" >&2
	echo "    QUOTA_ROUTER_LIVE_TOKEN=\$QUOTA_ROUTER_AUTH__TOKEN deploy/e2e/verify-live.sh" >&2
	exit 1
fi

# A private temporary directory: the shared /tmp fills up and the tests that
# need a temporary directory start failing for reasons that have nothing to do
# with the deployment.
export TMPDIR="${TMPDIR:-$HOME/.cache/quota-router-tmp}"
mkdir -p "$TMPDIR"

# The opt-in lives in the script's own invocation: the test refuses to run
# without it, so an ordinary smoke run never reaches a real provider.
export QUOTA_ROUTER_LIVE=1

cd "$REPO"
exec go test -tags e2e -count=1 -timeout 5m -run TestLiveConfiguredDeployment -v ./deploy/e2e/
