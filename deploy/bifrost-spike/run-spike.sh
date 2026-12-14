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
# The container of this run carries the identity of the run in its name. A
# fixed name would let the cleanup of one run destroy the container of
# another one, so the name is never reused and only the container of this run
# is ever removed.
CONTAINER=${CONTAINER:-"bifrost-168-static-$$"}
# The gateway port is overridable so the proof can run next to a live
# instance instead of taking its port.
PORT=${PORT:-18081}
STUB_PORT=${STUB_PORT:-19090}
REPORT=${REPORT:-"$REPO/docs/fixtures/bifrost/spike-report.json"}

[ -d "$BIFROST_SRC/transports" ] || { echo "BIFROST_SRC must be a Bifrost checkout at transports/v2.9.0" >&2; exit 1; }

WORK=$(mktemp -d)
STUB_PID=
cleanup() {
  # The status of the run is kept: a failure of the cleanup must not mask the
  # failure of the build or of the proof.
  status=$?
  if [ -n "$STUB_PID" ]; then kill "$STUB_PID" 2>/dev/null || true; fi
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
  exit $status
}
trap cleanup EXIT INT TERM

# A port that is taken would make the proof talk to a stranger: the run stops
# before it starts instead of measuring something else.
port_is_free() {
  python3 - "$1" <<'PY'
import socket
import sys

port = int(sys.argv[1])
with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
    try:
        sock.bind(("127.0.0.1", port))
    except OSError:
        sys.exit(1)
PY
}

for port in "$PORT" "$STUB_PORT"; do
  port_is_free "$port" || { echo "the port $port is busy, the proof would talk to a stranger" >&2; exit 1; }
done

docker buildx build --load \
  --build-context quota="$SPIKE" \
  -f "$SPIKE/Dockerfile.embedded" \
  -t "$IMAGE" \
  "$BIFROST_SRC" >/dev/null

cp "$SPIKE/config.stub.example.json" "$WORK/config.json"
# The example config names the port of the stub, so the copy of the config
# names the port of this run. Without it the gateway would talk to a stub of
# another run and the proof would measure the wrong thing.
python3 - "$WORK/config.json" "$STUB_PORT" <<'PY'
import re
import sys

path, port = sys.argv[1], sys.argv[2]
with open(path) as handle:
    config = handle.read()
with open(path, "w") as handle:
    handle.write(re.sub(r"127\.0\.0\.1:19090", f"127.0.0.1:{port}", config))
PY

# The double of the Controller is a Litestar application: the proof needs
# the dependencies of the spike.
python3 -c 'import litestar, uvicorn' 2>/dev/null || {
  echo "the proof needs the dependencies of the spike:" >&2
  echo "python3 -m pip install -r deploy/bifrost-spike/requirements.txt" >&2
  exit 1
}

STUB_PORT=$STUB_PORT python3 "$SPIKE/stub.py" &
STUB_PID=$!
sleep 1

docker run -d --name "$CONTAINER" --network host \
  -e APP_PORT="$PORT" -e APP_DIR=/app/data \
  -v "$WORK:/app/data" "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/health" || true)" = 200 ] && break
  sleep 1
done

STATIC_CHECK=$(docker run --rm --entrypoint sh "$IMAGE" -c 'ldd /app/main 2>&1 || true')
GATEWAY_URL="http://127.0.0.1:$PORT" \
STUB_URL="http://127.0.0.1:$STUB_PORT" \
STATIC_CHECK="$STATIC_CHECK" \
REPORT="$REPORT" \
python3 "$SPIKE/probe.py"
