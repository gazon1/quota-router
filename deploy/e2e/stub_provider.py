"""Deterministic provider double for the end-to-end deployment smoke test.

It stands in for both sides the deployment talks to, on one port:

  * the MiniMax quota surface the Controller polls
    (GET /v1/token_plan/remains), and
  * the OpenAI-shaped inference endpoint LiteLLM calls
    (POST /v1/chat/completions).

The behaviour is selected by the mode file /state/mode, which the test writes
between scenarios, so a scenario is deterministic and needs no provider key:

  ok         quota 100%, inference answers 200 with usage
  exhausted  quota 0% remaining, inference still answers 200
  unknown    quota answer carries a business error, so quota stays UNKNOWN
  stale      quota endpoint fails, so the last observation goes stale
  auth       inference answers 401
  down       inference answers 503
  rate       inference answers 429
  truncated  inference answers 200 with a body that stops short

Every inference request is recorded in /state/calls.jsonl without its body:
the record proves how many upstream calls happened and with which model, and it
never holds a prompt, a key or a conversation. The model name is untrusted
input, so it is recorded only when it is one of the names the deployment
expects (STUB_EXPECTED_MODELS); anything else is recorded as a placeholder.
The path is untrusted input as well: the double answers the documented paths
only, and it matches them exactly, so a path that merely ends in a documented
path is a different path and is refused. A request on any other path is
refused with a fixed message that repeats no part of the path back. The path
that is written down is either the path the double matched - a constant of
this script - or a placeholder, so a prompt sent as a path segment can neither
be served nor reach the log.

Run: python3 stub_provider.py <port>
"""
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STATE_DIR = os.environ.get("STUB_STATE_DIR", "/state")
MODE_FILE = os.path.join(STATE_DIR, "mode")
CALLS_FILE = os.path.join(STATE_DIR, "calls.jsonl")

# The model names the deployment is expected to ask for. The model field of a
# request is untrusted input: without this list a prompt or a key sent as the
# model would end up in the call log.
EXPECTED_MODELS = [m for m in os.environ.get("STUB_EXPECTED_MODELS", "").split(",") if m]

# The path the inference requests arrive on. It is matched exactly: a path
# that merely ends in it is a different path and is refused.
CHAT_PATH = "/v1/chat/completions"

# The path the quota poll arrives on.
QUOTA_PATH = "/v1/token_plan/remains"

# The path the model list arrives on.
MODELS_PATH = "/v1/models"

# The paths the double answers. A request may arrive on any path, and the path
# is untrusted input as well: a prompt sent as a path segment would end up in
# the call log unless only the known paths are written down.
KNOWN_PATHS = (CHAT_PATH, QUOTA_PATH, MODELS_PATH)

PROMPT_TOKENS = 11
COMPLETION_TOKENS = 7

CALLS_LOCK = threading.Lock()


def mode():
    """The current mode. An unreadable mode file means the default."""
    try:
        with open(MODE_FILE, "r", encoding="utf-8") as fh:
            return fh.read().strip() or "ok"
    except OSError:
        return "ok"


def safe_model(value):
    """The model name to keep: one the deployment expects, or a placeholder.

    The model of a request is untrusted input. Only a name the deployment
    expects is kept, so the call log can never hold a prompt or a credential
    that was sent in its place.
    """
    if isinstance(value, str) and value in EXPECTED_MODELS:
        return value
    return "unexpected"


def safe_path(value):
    """The path to keep: one the double answers, or a placeholder.

    The path of a request is untrusted input. Only a known path is kept, so
    the call log can never hold a prompt or a credential that was sent in its
    place.
    """
    path = request_path(value)
    if path in KNOWN_PATHS:
        return path
    return "other"


def request_path(value):
    """The path of a request, without the query and without a trailing slash.

    The path is untrusted input, so it is normalized before it is compared
    with the paths the double answers. A path that only ends in a documented
    path is a different path and is refused.
    """
    if not isinstance(value, str):
        return ""
    path = value.split("?", 1)[0].split("#", 1)[0]
    if len(path) > 1 and path.endswith("/"):
        path = path.rstrip("/")
    return path


def record(path, m, model, size, stream):
    """Append one call record. No body, no headers: nothing sensitive."""
    line = json.dumps({
        "path": safe_path(path),
        "mode": m,
        "model": safe_model(model),
        "body_bytes": size,
        "stream": bool(stream),
        "at": time.time(),
    })
    with CALLS_LOCK:
        with open(CALLS_FILE, "a", encoding="utf-8") as fh:
            fh.write(line + "\n")


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass  # the call log is the record; stdout stays clean

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        try:
            body = json.loads(raw)
        except json.JSONDecodeError:
            body = {}
        m = mode()
        # The request is recorded before it is answered, refused ones included:
        # the record proves what reached the double. The path and the model are
        # untrusted input, so they are sanitized before they are written down.
        record(self.path, m, body.get("model", "unknown"), len(raw), body.get("stream"))
        # The path is matched exactly: a path that only ends in the inference
        # path is a different path, and it is refused like any other unknown
        # path.
        if request_path(self.path) != CHAT_PATH:
            self._json(404, {"error": {"message": "unknown path"}})
            return
        if m == "auth":
            self._json(401, {"error": {"message": "invalid provider key"}})
            return
        if m == "down":
            self._json(503, {"error": {"message": "provider unavailable"}})
            return
        if m == "rate":
            self._json(429, {"error": {"message": "rate limit reached"}})
            return
        if m == "truncated":
            self._truncated(body)
            return
        self._json(200, {
            "id": "chatcmpl-stub-1",
            "object": "chat.completion",
            "created": 1700000000,
            "model": safe_model(body.get("model")),
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "pong"},
                "finish_reason": "stop",
            }],
            "usage": {
                "prompt_tokens": PROMPT_TOKENS,
                "completion_tokens": COMPLETION_TOKENS,
                "total_tokens": PROMPT_TOKENS + COMPLETION_TOKENS,
            },
        })

    def do_GET(self):
        # The paths are matched exactly, like the inference path: a path that
        # merely ends in a documented path is a different path.
        path = request_path(self.path)
        if path == QUOTA_PATH:
            self._quota()
            return
        if path == MODELS_PATH:
            self._json(200, {"data": [{"id": "MiniMax-M2.7", "object": "model"}]})
            return
        self._json(404, {"error": {"message": "unknown path"}})

    def _quota(self):
        """The documented quota answer for the current mode.

        ok/exhausted report a percentage that is what remains; unknown reports
        a business error the adapter maps to a transient failure; stale fails
        the request, so the adapter keeps the last observation and marks it
        stale.
        """
        m = mode()
        if m == "stale":
            self._json(500, {"error": {"message": "quota endpoint failing"}})
            return
        remaining = 0.0 if m == "exhausted" else 100.0
        status = 1002 if m == "unknown" else 0
        end = int((time.time() + 3600) * 1000)
        self._json(200, {
            "model_remains": [{
                "model_name": "MiniMax-M2.7",
                "end_time": end,
                "weekly_end_time": end,
                "current_interval_remaining_percent": remaining,
                "current_weekly_remaining_percent": remaining,
            }],
            "base_resp": {"status_code": status},
        })

    def _truncated(self, body):
        """A 200 whose body stops short of its Content-Length.

        The client sees a response that began and did not arrive whole, which
        is the case a retry must not paper over.
        """
        payload = json.dumps({
            "id": "chatcmpl-stub-1",
            "object": "chat.completion",
            "created": 1700000000,
            "model": safe_model(body.get("model")),
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "po"},
                "finish_reason": None,
            }],
            "usage": {"prompt_tokens": PROMPT_TOKENS, "completion_tokens": 0},
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload) + 64))
        self.end_headers()
        self.wfile.write(payload[:len(payload) // 2])
        self.wfile.flush()
        self.close_connection = True

    def _json(self, status, obj):
        payload = json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


def main():
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 8081
    os.makedirs(STATE_DIR, exist_ok=True)
    server = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    print("stub provider on :%d" % port, flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
