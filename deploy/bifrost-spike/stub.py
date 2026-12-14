#!/usr/bin/env python3
"""Controller + two-instance upstream double for the Bifrost #168 spike.

Each upstream instance has its own path (/a, /b), credential and recorded call
list. The controller returns instance-qualified deployment identities. Only
routing metadata and call counts are recorded; prompts are never stored.

The double is also the barrier of the proofs that need a stream to be in
flight at a known moment: an instance in the mode "hold" keeps its streams
open at a barrier after the first event, until the proof releases them. The
proof of the shutdown uses it to stop the gateway while a stream is really
open, instead of hoping that it is.
"""
import json
import os
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOCK = threading.Lock()
# The barrier of the held streams. A stream of a held instance waits on it
# after its first event, and the state of the double says how many streams
# wait there, so the proof can wait for the barrier instead of sleeping.
HOLD_CONDITION = threading.Condition()
HOLDS = {"a": False, "b": False}
# The longest a stream waits at the barrier. A proof that dies leaves no
# stream of the double waiting forever.
HOLD_TIMEOUT = 300
STATE = {
    "calls": [],
    "next_call_id": 0,
    "controller": [],
    "consumes": [],
    "admits": [],
    "consumed": {},
    "disconnects": 0,
    "complete": 0,
    "open_streams": 0,
    "held": 0,
    "usage": [],
    "usage_status": 0,
    "behavior": {
        "a": {"status": 0, "mode": "ok"},
        "b": {"status": 0, "mode": "ok"},
    },
}

# The headers that carry the identity of the request at the provider. The
# proof of the concurrency needs to tell which dispatch belongs to which
# request of the burst, and the identity of the request is the only thing
# the provider sees of it.
IDENTITY_HEADERS = ("x-quota-request-id", "x-request-id", "request-id", "x-bf-request-id", "x-requestid")


def hold_streams(instance, hold):
    """Hold the streams of an instance at the barrier, or let them go."""
    with HOLD_CONDITION:
        HOLDS[instance] = hold
        HOLD_CONDITION.notify_all()


def release_streams():
    """Release every stream that waits at the barrier."""
    with HOLD_CONDITION:
        for instance in HOLDS:
            HOLDS[instance] = False
        HOLD_CONDITION.notify_all()


def wait_for_release(instance, timeout):
    """Wait at the barrier. False when the wait ran out of time."""
    deadline = time.monotonic() + timeout
    with HOLD_CONDITION:
        while HOLDS.get(instance):
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return False
            HOLD_CONDITION.wait(remaining)
    return True


def decision_for(decision_id, session_id):
    now = time.time()
    doc = {
        "document_version": 1,
        "version": 1,
        "observed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now)),
        "max_age_seconds": 600,
        "chosen_deployment": "stub-account-a/anything",
        "decision_id": decision_id,
        "session_id": session_id,
    }
    if decision_id == "dec-a" and session_id == "sess-a":
        return 200, doc
    if decision_id == "dec-b" and session_id == "sess-b":
        doc["chosen_deployment"] = "stub-account-b/anything"
        return 200, doc
    if decision_id == "dec-real" and session_id == "sess-real":
        doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
        return 200, doc
    if decision_id == "dec-expired" and session_id == "sess-a":
        doc["observed_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - 1200))
        return 200, doc
    if decision_id == "dec-mismatch" and session_id == "sess-a":
        doc["decision_id"] = "dec-other"
        return 200, doc
    # A family of fresh decisions: every id of the family is a decision of
    # its own, so a concurrency proof can send many dispatches at once
    # without sharing one decision between them.
    if decision_id.startswith("dec-u") and session_id == "sess-" + decision_id[len("dec-"):]:
        doc["chosen_deployment"] = "stub-account-b/anything" if decision_id.startswith("dec-ub") else "stub-account-a/anything"
        return 200, doc
    # A family of fresh decisions that choose the managed provider of the
    # deployment: the proof of the recovery needs a request of the real
    # managed path, and every decision of the family is consumed once.
    if decision_id.startswith("dec-m") and session_id == "sess-" + decision_id[len("dec-"):]:
        doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
        return 200, doc
    # The decision of an ambiguous consumption: the read of the decision
    # succeeds, the consumption fails in a way the gateway cannot interpret.
    if decision_id == "dec-ambiguous" and session_id == "sess-ambiguous":
        return 200, doc
    return 404, {"error": "not found"}


def consume(decision_id, session_id):
    """Consume a decision, exactly once.

    The consumption is atomic: the first caller of a decision wins it, the
    others are refused with the conflict answer. The answer of the winner
    carries the authoritative deployment.
    """
    status, doc = decision_for(decision_id, session_id)
    if status != 200 or doc.get("session_id") != session_id:
        with LOCK:
            STATE["consumes"].append({"id": decision_id, "session": session_id, "status": 404})
        return 404, {"error": "not found"}
    if decision_id == "dec-ambiguous":
        # The Controller failed after it may have written the consumption.
        with LOCK:
            STATE["consumes"].append({"id": decision_id, "session": session_id, "status": 500})
        return 500, {"error": "the controller failed"}
    with LOCK:
        if STATE["consumed"].get(decision_id):
            STATE["consumes"].append({"id": decision_id, "session": session_id, "status": 409})
            return 409, {"error": "decision already consumed"}
        STATE["consumed"][decision_id] = session_id
        STATE["consumes"].append({"id": decision_id, "session": session_id, "status": 200})
    provider = doc["chosen_deployment"].split("/", 1)[0]
    return 200, {
        "decision_id": decision_id,
        "session_id": session_id,
        "consumed": True,
        "selected_alias": provider,
        "selected_provider": provider,
        "selected_deployment": doc["chosen_deployment"],
    }


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_args):
        return

    def _body(self):
        length = int(self.headers.get("Content-Length", "0"))
        return self.rfile.read(length)

    def _json(self, status, value):
        data = json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/health":
            # The readiness of the double. A proof waits for this endpoint
            # instead of sleeping for a moment and hoping that the double
            # is up.
            self._json(200, {"ok": True})
            return
        if self.path == "/state":
            with LOCK:
                data = json.dumps(STATE).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            return

        parsed = urllib.parse.urlparse(self.path)
        if parsed.path.startswith("/v1/alias/decisions/"):
            decision_id = parsed.path.rsplit("/", 1)[-1]
            session_id = urllib.parse.parse_qs(parsed.query).get("session_id", [""])[0]
            with LOCK:
                STATE["controller"].append({"id": decision_id, "session": session_id})
            self._json(*decision_for(decision_id, session_id))
            return
        self.send_response(404)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_POST(self):
        if self.path == "/reset":
            with LOCK:
                STATE["calls"].clear()
                STATE["next_call_id"] = 0
                STATE["controller"].clear()
                STATE["consumes"].clear()
                STATE["admits"].clear()
                STATE["consumed"].clear()
                STATE["disconnects"] = 0
                STATE["complete"] = 0
                STATE["open_streams"] = 0
                STATE["held"] = 0
                STATE["usage"].clear()
                STATE["usage_status"] = 0
                STATE["behavior"] = {"a": {"status": 0, "mode": "ok"}, "b": {"status": 0, "mode": "ok"}}
            release_streams()
            self._json(200, {"ok": True})
            return
        if self.path == "/release":
            # The proof releases the streams that wait at the barrier.
            self._body()
            release_streams()
            self._json(200, {"ok": True})
            return
        if self.path == "/control":
            try:
                control = json.loads(self._body() or b"{}")
            except Exception:
                control = {}
            instance = control.get("instance")
            if "usage_status" in control:
                with LOCK:
                    STATE["usage_status"] = int(control.get("usage_status") or 0)
                self._json(200, {"ok": True, "usage_status": STATE["usage_status"]})
                return
            if instance not in ("a", "b"):
                self._json(400, {"error": "instance must be a or b"})
                return
            with LOCK:
                STATE["behavior"][instance] = {
                    "status": int(control.get("status", 0)),
                    "mode": control.get("mode", "ok"),
                    "after": int(control.get("after", 1) or 1),
                }
            # A held instance keeps its streams at the barrier after the
            # first event, so a proof can stop the gateway while a stream is
            # really in flight.
            hold_streams(instance, control.get("mode") == "hold")
            self._json(200, {"ok": True, "behavior": STATE["behavior"]})
            return

        body = self._body()
        parsed = urllib.parse.urlparse(self.path)
        if parsed.path.startswith("/v1/alias/decisions/") and parsed.path.endswith("/consume"):
            decision_id = parsed.path[len("/v1/alias/decisions/"):-len("/consume")]
            try:
                request = json.loads(body or b"{}")
            except Exception:
                request = {}
            self._json(*consume(decision_id, request.get("session_id", "")))
            return
        if parsed.path.startswith("/v1/alias/decisions/") and parsed.path.endswith("/admit"):
            # The daily request budget of the account is charged before the
            # dispatch. The double admits every attempt of a decision it
            # knows and refuses the attempts of an unknown decision.
            decision_id = parsed.path[len("/v1/alias/decisions/"):-len("/admit")]
            try:
                request = json.loads(body or b"{}")
            except Exception:
                request = {}
            status, _doc = decision_for(decision_id, request.get("session_id", ""))
            if status != 200:
                self._json(status, {"error": "not found"})
                return
            with LOCK:
                STATE["admits"].append({
                    "id": decision_id,
                    "session": request.get("session_id", ""),
                    "attempt": request.get("attempt_id", ""),
                    "request_id": self.headers.get("x-quota-request-id", "")[:256],
                    "attempt_number": self.headers.get("x-quota-attempt", "")[:16],
                })
            self._json(200, {"admitted": True, "reason": "", "scope": "day", "reset_at": ""})
            return
        try:
            request = json.loads(body)
        except Exception:
            request = {}
        if self.path == "/v1/usage":
            with LOCK:
                usage_status = STATE["usage_status"]
                if not usage_status:
                    STATE["usage"].append(request)
            # A refusal of the Controller does not record the event: the
            # gateway has to keep it and deliver it again later.
            self._json(usage_status or 202, {"ok": True})
            return
        instance = parsed.path.split("/")[1] if parsed.path.startswith(("/a/", "/b/")) else ""
        auth = self.headers.get("Authorization", "")
        identity = ""
        request_id = self.headers.get("x-quota-request-id", "")
        attempt_number = self.headers.get("x-quota-attempt", "")
        for name in IDENTITY_HEADERS:
            value = self.headers.get(name)
            if value:
                identity = value[:64]
                break
        with LOCK:
            STATE["next_call_id"] += 1
            call = {
                "call_id": STATE["next_call_id"],
                "instance": instance,
                "path": self.path,
                "model": request.get("model"),
                "stream": bool(request.get("stream")),
                "auth": auth[:32],
                "request_id": identity,
                "quota_request_id": request_id[:256],
                "quota_attempt": attempt_number[:16],
                "header_names": sorted(name.lower() for name in self.headers.keys()),
                "fallbacks": request.get("fallbacks"),
                # The lifecycle of this provider call is the identity of the
                # proof: a global counter cannot say which request broke or
                # finished, but the call itself can.
                "lifecycle": "registered",
                "stream_opened": False,
                "stream_open": False,
                "stream_finished": False,
                "stream_disconnected": False,
            }
            STATE["calls"].append(call)
            behavior = dict(STATE["behavior"].get(instance, {"status": 0, "mode": "ok"}))

        if behavior["mode"] == "timeout":
            time.sleep(10)
        if behavior["status"]:
            with LOCK:
                call["lifecycle"] = "completed"
            self._json(behavior["status"], {"error": {"type": "stub_error", "message": "stub returned an error"}})
            return

        if request.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            limit = 3 if behavior["mode"] in ("stream_error", "partial") else 40
            held = behavior["mode"] == "hold"
            # The barrier of a held instance waits after the event the
            # proof names: a proof that stops the gateway in the middle of
            # a stream holds it at the moment it needs.
            hold_after = max(1, int(behavior.get("after", 1) or 1))
            with LOCK:
                STATE["open_streams"] += 1
                call["lifecycle"] = "open"
                call["stream_opened"] = True
                call["stream_open"] = True
            try:
                for index in range(limit):
                    payload = json.dumps({
                        "id": "stub",
                        "object": "chat.completion.chunk",
                        "created": 1,
                        "model": request.get("model"),
                        "choices": [{"index": 0, "delta": {"content": f"{index} "}, "finish_reason": None}],
                    })
                    chunk = ("data: " + payload + "\n\n").encode()
                    self.wfile.write(("%x\r\n" % len(chunk)).encode() + chunk + b"\r\n")
                    self.wfile.flush()
                    if held and index == hold_after - 1:
                        # The barrier: the stream is open and cannot finish
                        # until the proof releases it, so the proof can stop
                        # the gateway while the stream is really in flight.
                        with LOCK:
                            STATE["held"] += 1
                        try:
                            wait_for_release(instance, HOLD_TIMEOUT)
                        finally:
                            with LOCK:
                                STATE["held"] -= 1
                    time.sleep(0.05)
                if behavior["mode"] in ("stream_error", "partial"):
                    self.close_connection = True
                    return
                usage = json.dumps({"id":"stub","object":"chat.completion.chunk","created":1,"model":request.get("model"),"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}})
                chunk = ("data: "+usage+"\n\n").encode()
                self.wfile.write(("%x\r\n" % len(chunk)).encode() + chunk + b"\r\n")
                self.wfile.flush()
                done = b"data: [DONE]\n\n"
                self.wfile.write(("%x\r\n" % len(done)).encode() + done + b"\r\n0\r\n\r\n")
                self.wfile.flush()
                with LOCK:
                    STATE["complete"] += 1
                    call["lifecycle"] = "completed"
                    call["stream_finished"] = True
            except (BrokenPipeError, ConnectionResetError, OSError):
                with LOCK:
                    STATE["disconnects"] += 1
                    call["lifecycle"] = "disconnected"
                    call["stream_disconnected"] = True
            finally:
                with LOCK:
                    STATE["open_streams"] -= 1
                    call["stream_open"] = False
            return

        self._json(200, {
            "id": "stub",
            "object": "chat.completion",
            "created": 1,
            "model": request.get("model"),
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
        })
        with LOCK:
            call["lifecycle"] = "completed"


if __name__ == "__main__":
    port = int(os.environ.get("STUB_PORT", "19090"))
    # The address of the double is the loopback of the host by default. A
    # double that runs in a container of a deployment is reached by the name
    # of the service, so it has to listen on every address of the container.
    host = os.environ.get("STUB_HOST", "127.0.0.1")
    ThreadingHTTPServer((host, port), Handler).serve_forever()
