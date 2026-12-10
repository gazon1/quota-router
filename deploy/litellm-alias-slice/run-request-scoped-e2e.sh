#!/bin/sh
# One focused pinned-LiteLLM check of the request-scoped alias handoff.
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
IMAGE="ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  docker pull "$IMAGE"
fi

cd "$REPO"
go test -tags e2e -count=1 -timeout 5m \
  ./deploy/litellm-alias-slice/e2e/ -run TestRequestScopedHandoffOnPinnedLiteLLM -v
