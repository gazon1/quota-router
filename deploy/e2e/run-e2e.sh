#!/bin/sh
# Production-like end-to-end deployment smoke test (issue #76).
#
# It starts the real deployment - the production controller image and the pinned
# LiteLLM image - with a provider double in place of a real provider, and drives
# it through the scenarios the deployment has to survive: a successful
# route/proxy/report, a controller outage, a manual route, a controller restart
# with persisted state, the quota and provider failure states, and the network
# boundary.
#
# Nothing here needs a provider key or a provider subscription: the double
# answers the quota endpoint and the inference endpoint deterministically.
#
# The deployment runs under its own compose project (quota-router-e2e), so it
# never touches the production deployment's containers, network or volume.
#
# Usage: deploy/e2e/run-e2e.sh [--keep]
#
#   --keep   leave the deployment running after the run, for inspection
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
DEPLOY="$REPO/deploy"
PROJECT=quota-router-e2e
KEEP=${1:-}

# The smoke deployment publishes on its own loopback ports, so a run never
# collides with the production deployment on the same host.
CONTROLLER_PORT=${E2E_CONTROLLER_PORT:-18080}
PROXY_PORT=${E2E_PROXY_PORT:-14000}
export E2E_CONTROLLER_PORT="$CONTROLLER_PORT"
export E2E_PROXY_PORT="$PROXY_PORT"
CONTROLLER_URL="http://127.0.0.1:$CONTROLLER_PORT"
PROXY_URL="http://127.0.0.1:$PROXY_PORT"

# The diagnostic output of a run goes to its own file: a shared log is
# overwritten by the next run and read by the wrong one.
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
LOGDIR="$REPO/build/diagnostics"
LOGFILE="$LOGDIR/e2e-smoke-$STAMP.log"
mkdir -p "$LOGDIR"

# A private temporary directory: the shared /tmp fills up and the tests that
# need a temporary directory start failing for reasons that have nothing to do
# with the deployment.
export TMPDIR="${TMPDIR:-$HOME/.cache/quota-router-tmp}"
mkdir -p "$TMPDIR"

# One run at a time. The compose project, the published ports and the state
# directory are shared by every checkout on this machine, so two concurrent
# runs would tear down each other's deployment and each other's state. The
# lock is machine wide for that reason: a second run is refused, not queued.
#
# The lock lives in /tmp and not in the user's home, because it has to
# coordinate the users of one Docker daemon, not the runs of one user. The
# file is opened read only: the lock works on the open file, so a run needs
# no write permission on a file another user created.
if ! command -v flock >/dev/null 2>&1; then
	echo "the smoke runner needs flock to serialize the runs" >&2
	exit 1
fi
LOCKFILE="${QUOTA_ROUTER_E2E_LOCK:-/tmp/quota-router-e2e.lock}"
if [ ! -e "$LOCKFILE" ]; then
	# Created world readable and writable, so a run of another user can open
	# it. The sticky bit of /tmp keeps it from being removed meanwhile.
	# noclobber: a path that exists already is never written to, so a symlink
	# planted at that name cannot make the run truncate a file of its own.
	(umask 000 && set -C && : >"$LOCKFILE") || true
fi
if ! exec 9<"$LOCKFILE"; then
	echo "the smoke runner cannot open the lock file $LOCKFILE" >&2
	exit 1
fi
if ! flock -n 9; then
	echo "another smoke run is in progress; wait for it to finish" >&2
	exit 1
fi

compose() {
	docker compose -p "$PROJECT" -f "$DEPLOY/compose.yaml" -f "$DEPLOY/e2e/compose.e2e.yaml" "$@"
}

cleanup() {
	if [ "$KEEP" = "--keep" ]; then
		echo "==> deployment left running (project $PROJECT); remove it with:"
		echo "    docker compose -p $PROJECT -f $DEPLOY/compose.yaml -f $DEPLOY/e2e/compose.e2e.yaml down -v"
		return
	fi
	compose down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

echo "==> checking that compose reads the override file"
if ! out=$(compose config 2>&1); then
	echo "$out" >&2
	echo "the smoke deployment needs a Docker Compose plugin that understands the" >&2
	echo "!override and !reset tags of deploy/e2e/compose.e2e.yaml (v5.6.0 works)" >&2
	exit 1
fi

echo "==> building the production controller image"
# The base image is tagged for the smoke run only. The production deployment
# uses quota-controller:local, and a smoke run must not overwrite that tag:
# the running production container keeps its image, but the next
# "docker compose up" of the production deployment would pick up whatever the
# smoke run left under the tag.
docker build -f "$DEPLOY/Dockerfile.controller" -t quota-controller:e2e-base "$REPO"

echo "==> building the smoke deployment image"
compose build

echo "==> starting the deployment"
# Every container is recreated, not only the ones whose image changed. The
# proxy keeps its own connections to the provider double, and a double that
# was recreated under it leaves those connections pointing at a container that
# is gone: the proxy then hangs instead of answering. A run owns the whole
# project, so it starts it from scratch.
compose up -d --force-recreate --wait --wait-timeout 180

echo "==> waiting for the two APIs"
i=0
while [ "$i" -lt 60 ]; do
	if curl -fsS -o /dev/null "$CONTROLLER_URL/health" &&
		curl -fsS -o /dev/null "$PROXY_URL/health/liveliness"; then
		break
	fi
	i=$((i + 1))
	sleep 1
done
curl -fsS -o /dev/null "$CONTROLLER_URL/health" || {
	echo "the controller did not become ready"
	compose logs --no-color >"$LOGFILE" 2>&1 || true
	exit 1
}
curl -fsS -o /dev/null "$PROXY_URL/health/liveliness" || {
	echo "the proxy did not become ready"
	compose logs --no-color >"$LOGFILE" 2>&1 || true
	exit 1
}

echo "==> resetting the double's state"
# The state volume can still hold the mode and the call log of an earlier run,
# so the run starts from a known state: the default mode and an empty log.
compose exec -T provider-double sh -c 'printf %s ok > /state/mode; : > /state/calls.jsonl'

echo "==> running the smoke scenarios"
set +e
# The live verification is off here, whatever the shell says: this run must
# never reach a real provider.
(
	cd "$REPO" &&
		E2E_CONTROLLER_URL="$CONTROLLER_URL" \
		E2E_PROXY_URL="$PROXY_URL" \
		E2E_TOKEN=e2e-controller-token \
		E2E_PROXY_KEY=sk-e2e-master-key \
		E2E_COMPOSE_PROJECT="$PROJECT" \
		QUOTA_ROUTER_LIVE=0 \
		go test -tags e2e -count=1 -timeout 20m ./deploy/e2e/
)
STATUS=$?
set -e

compose logs --no-color >"$LOGFILE" 2>&1 || true

if [ "$STATUS" -ne 0 ]; then
	echo "FAIL: the smoke scenarios failed; container logs are in $LOGFILE"
	exit "$STATUS"
fi

echo "PASS: the deployment served every scenario"
echo "      container logs: $LOGFILE"
