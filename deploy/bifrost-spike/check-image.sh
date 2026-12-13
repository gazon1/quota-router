#!/usr/bin/env bash
# Prove that a Bifrost gateway image is a working gateway.
#
# The script takes the image and an optional path of the report. It proves
# the promises of the image: a static binary, the real UI and a gateway that
# serves the contract of the deployment. The proof is the same for the image
# of a build and for the image the registry serves by its digest, so a digest
# is recorded only when the proof has passed for it.
set -eu

image=${1:?the image to check}
report=${2:-}

# The script is run from the root of the repository: the proof reads the
# generated configuration of the repository.
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"

# The binary is static: the loader of the image finds no shared object in
# it.
if docker run --rm --entrypoint /bin/sh "$image" -c 'ldd /app/main 2>&1' | grep -q '=>'; then
  echo "the binary of $image is dynamically linked" >&2
  exit 1
fi

# The UI is served by the gateway: the root of the gateway answers with the
# built dashboard and the health check answers.
container="bifrost-image-check-$$"
docker run -d --name "$container" --network host -e APP_PORT=18099 "$image" >/dev/null
trap 'docker rm -f "$container" >/dev/null 2>&1 || true' EXIT
for _ in $(seq 1 60); do
  if curl -fsS http://127.0.0.1:18099/health >/dev/null 2>&1; then break; fi
  sleep 2
done
curl -fsS http://127.0.0.1:18099/health
curl -fsS http://127.0.0.1:18099/ | grep -qi '<html\|<!doctype html'
docker rm -f "$container" >/dev/null
trap - EXIT

# The gateway proves its contract end to end: the authentication, the
# refusal of a request without a decision and without a provider call, the
# dispatch of a request with a decision and the arrival of the usage event.
python3 deploy/bifrost-spike/e2e-published.py "$image" --report "$report"
