#!/bin/sh
# Run the #144 extension-point comparison spike against the exact pinned LiteLLM image.
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE="ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"

docker image inspect "$IMAGE" >/dev/null 2>&1 || docker pull "$IMAGE"
exec python3 "$REPO/deploy/litellm-alt/probe.py"
