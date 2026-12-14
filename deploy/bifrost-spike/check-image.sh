#!/usr/bin/env bash
# Prove that a Bifrost gateway image is a working gateway.
#
# The script takes the image and an optional path of the report of the
# gateway and an optional path of the report of the cancellation. It proves
# the promises of the image: a static binary, the real UI, a gateway that
# serves the contract of the deployment, a stream that reaches the client
# event by event, a cancellation that leaves no open upstream request and a
# bounded shutdown that keeps the undelivered events on the volume. The
# proof is the same for the image of a build and for the image the registry
# serves by its digest, so a digest is recorded only when the proof has
# passed for it.
#
# This script is the single entry point of the proof of the image: the
# workflow runs it for the built image and for the published digest, and it
# runs the cancellation proof itself, so a proof of the cancellation cannot
# be left out of a run.
set -eu

image=${1:?the image to check}
report=${2:-}
# The report of the cancellation proof. It belongs to the same run as the
# report of the gateway, so it is written next to it when the caller names
# one, and outside the tree of the repository when it does not.
cancel_report=${3:-}
temp_report_dir=
if [ -z "$cancel_report" ]; then
  if [ -n "$report" ]; then
    cancel_report="$(dirname "$report")/cancellation-report.json"
  else
    temp_report_dir=$(mktemp -d)
    cancel_report="$temp_report_dir/cancellation-report.json"
  fi
fi

# The script is run from the root of the repository: the proof reads the
# generated configuration of the repository.
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The proofs of the image are Python: the client of the requests is HTTPX
# and the libraries of the proofs live in the locked environment of the
# proofs. The environment of the repository is used when it is there, and
# the Python of the machine otherwise.
PYTHON=${PYTHON:-}
if [ -z "$PYTHON" ]; then
  if [ -x "$root/deploy/bifrost_proofs/.venv/bin/python" ]; then
    PYTHON="$root/deploy/bifrost_proofs/.venv/bin/python"
  else
    PYTHON=python3
  fi
fi

# The binary is static: the loader of the image finds no shared object in
# it.
if docker run --rm --entrypoint /bin/sh "$image" -c 'ldd /app/main 2>&1' | grep -q '=>'; then
  echo "the binary of $image is dynamically linked" >&2
  exit 1
fi

# The UI is served by the gateway: the root of the gateway answers with the
# built dashboard and the health check answers.
container="bifrost-image-check-$$"
container_started=0
cleaned=0

cleanup() {
  status=$?
  if [ "$cleaned" -eq 1 ]; then exit "$status"; fi
  cleaned=1
  cleanup_failed=0
  if [ "$container_started" -eq 1 ]; then
    if ! docker rm -f "$container" >/dev/null 2>&1; then cleanup_failed=1; fi
    if docker container inspect "$container" >/dev/null 2>&1; then cleanup_failed=1; fi
    container=
  fi
  if [ -n "$temp_report_dir" ]; then
    rm -rf "$temp_report_dir"
    if [ -e "$temp_report_dir" ]; then cleanup_failed=1; fi
    temp_report_dir=
  fi
  if [ "$cleanup_failed" -ne 0 ]; then
    echo "the cleanup of the image proof failed" >&2
    if [ "$status" -eq 0 ]; then status=1; fi
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# Docker owns the published port. The image listens on its normal port and
# Docker assigns a loopback port to this run, so parallel proofs cannot pick
# the same number and one cannot take the number the other selected.
docker run -d --name "$container" -p 127.0.0.1::8080 -e APP_PORT=8080 "$image" >/dev/null
container_started=1
port=
for _ in $(seq 1 60); do
  port=$(docker port "$container" 8080/tcp 2>/dev/null | sed -n 's/^.*:\([0-9][0-9]*\)$/\1/p' | head -n 1)
  [ -n "$port" ] && break
  sleep 0.2
done
[ -n "$port" ] || { echo "Docker did not publish the gateway of $image" >&2; exit 1; }
# The client of the proof is HTTPX: the readiness of the gateway and the
# dashboard of the operator are read by the same client of the proofs.
"$PYTHON" deploy/bifrost-spike/image-check.py "http://127.0.0.1:$port" --timeout 120 --ui
docker rm -f "$container" >/dev/null
if docker container inspect "$container" >/dev/null 2>&1; then
  echo "the gateway container of the image proof was not removed" >&2
  exit 1
fi
container=
container_started=0

# The gateway proves its contract end to end: the authentication, the
# refusal of a request without a decision and without a provider call, the
# dispatch of a request with a decision and the arrival of the usage event,
# the stream that arrives event by event, the burst of concurrent requests
# and the shutdown that keeps the undelivered events on the volume.
"$PYTHON" deploy/bifrost-spike/e2e-published.py "$image" --report "$report"

# The cancellation is proved against the same image: the caller that goes
# away in the middle of a stream leaves no open request at the provider and
# is reported once as a cancellation.
BIFROST_IMAGE="$image" CANCEL_REPORT="$cancel_report" \
  sh deploy/bifrost-bench/cancel-check.sh
