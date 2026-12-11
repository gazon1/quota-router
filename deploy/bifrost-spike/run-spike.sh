#!/bin/sh
# Reproduce the #168 static embedded Bifrost proof against a local controller
# and two one-key upstream instances.
#
# Requires Docker and a Bifrost checkout at transports/v2.9.0:
#   git clone --depth 1 --branch transports/v2.9.0 https://github.com/maximhq/bifrost.git /tmp/bifrost-2.9.0
#   BIFROST_SRC=/tmp/bifrost-2.9.0 sh deploy/bifrost-spike/run-spike.sh
set -eu

REPO=$(cd "$(dirname "$0")/../.." && pwd)
SPIKE="$REPO/deploy/bifrost-spike"
BIFROST_SRC=${BIFROST_SRC:-/tmp/bifrost-2.9.0}
IMAGE=${IMAGE:-bifrost-static-spike:v2.9.0}
CONTAINER=bifrost-168-static
# The gateway port is overridable so the proof can run next to a live
# instance instead of taking its port.
PORT=${PORT:-18081}
REPORT=${REPORT:-"$REPO/docs/fixtures/bifrost/spike-report.json"}

[ -d "$BIFROST_SRC/transports" ] || { echo "BIFROST_SRC must be a Bifrost checkout at transports/v2.9.0" >&2; exit 1; }

WORK=$(mktemp -d)
STUB_PID=
cleanup() {
  [ -n "$STUB_PID" ] && kill "$STUB_PID" 2>/dev/null || true
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT INT TERM

docker buildx build --load \
  --build-context quota="$SPIKE" \
  -f "$SPIKE/Dockerfile.embedded" \
  -t "$IMAGE" \
  "$BIFROST_SRC" >/dev/null

cp "$SPIKE/config.stub.example.json" "$WORK/config.json"

STUB_PORT=19090 python3 "$SPIKE/stub.py" &
STUB_PID=$!
sleep 1

docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
docker run -d --name "$CONTAINER" --network host \
  -e APP_PORT=$PORT -e APP_DIR=/app/data \
  -v "$WORK:/app/data" "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/health" || true)" = 200 ] && break
  sleep 1
done

STATIC_CHECK=$(docker run --rm --entrypoint sh "$IMAGE" -c 'ldd /app/main 2>&1 || true')
GATEWAY_URL="http://127.0.0.1:$PORT" \
STUB_URL="http://127.0.0.1:19090" \
STATIC_CHECK="$STATIC_CHECK" \
REPORT="$REPORT" \
python3 "$SPIKE/probe.py"
