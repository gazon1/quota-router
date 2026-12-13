#!/usr/bin/env python3
"""Controller + two-instance upstream double for the Bifrost #168 spike.

Each upstream instance has its own path (/a, /b), credential and recorded call
list. The controller returns instance-qualified deployment identities. Only
routing metadata and call counts are recorded; prompts are never stored.

The double is a Litestar application served by uvicorn, the same framework
the provider double of the end-to-end deployment uses
(deploy/e2e/stub_provider.py). The dependencies are declared in
deploy/bifrost-spike/requirements.txt.
"""
import asyncio
import json
import os
import threading
import time

import uvicorn
from litestar import Litestar, Request, Response, get, post
from litestar.response import Stream

LOCK = threading.Lock()
STATE = {
    "calls": [],
    "controller": [],
    "consumes": [],
    "admits": [],
    "consumed": {},
    "disconnects": 0,
    "complete": 0,
    "usage": [],
    "usage_conflicts": 0,
    "usage_duplicates": 0,
    "usage_status": 0,
    "behavior": {
        "a": {"status": 0, "mode": "ok"},
        "b": {"status": 0, "mode": "ok"},
    },
}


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
    provider_name = doc["chosen_deployment"].split("/", 1)[0]
    return 200, {
        "decision_id": decision_id,
        "session_id": session_id,
        "consumed": True,
        "selected_alias": provider_name,
        "selected_provider": provider_name,
        "selected_deployment": doc["chosen_deployment"],
    }


async def read_body(request: Request) -> dict:
    """The parsed JSON object of the request; anything unparsable is empty."""
    raw = await request.body()
    try:
        body = json.loads(raw or b"{}")
    except ValueError:
        return {}
    return body if isinstance(body, dict) else {}


def reset_state() -> None:
    with LOCK:
        STATE["calls"].clear()
        STATE["controller"].clear()
        STATE["consumes"].clear()
        STATE["admits"].clear()
        STATE["consumed"].clear()
        STATE["disconnects"] = 0
        STATE["complete"] = 0
        STATE["usage"].clear()
        STATE["usage_conflicts"] = 0
        STATE["usage_duplicates"] = 0
        STATE["usage_status"] = 0
        STATE["behavior"] = {"a": {"status": 0, "mode": "ok"}, "b": {"status": 0, "mode": "ok"}}


@get("/state")
async def state() -> Response:
    """The whole state of the double, read by the proofs."""
    with LOCK:
        return Response(dict(STATE), status_code=200)


@get("/v1/alias/decisions/{decision_id:str}")
async def read_decision(decision_id: str, request: Request) -> Response:
    session_id = request.query_params.get("session_id", "")
    with LOCK:
        STATE["controller"].append({"id": decision_id, "session": session_id})
    status, doc = decision_for(decision_id, session_id)
    return Response(doc, status_code=status)


@post("/v1/alias/decisions/{decision_id:str}/consume")
async def consume_decision(decision_id: str, request: Request) -> Response:
    body = await read_body(request)
    status, doc = consume(decision_id, body.get("session_id", ""))
    return Response(doc, status_code=status)


@post("/v1/alias/decisions/{decision_id:str}/admit")
async def admit_decision(decision_id: str, request: Request) -> Response:
    # The daily request budget of the account is charged before the
    # dispatch. The double admits every attempt of a decision it knows and
    # refuses the attempts of an unknown decision.
    body = await read_body(request)
    status, _doc = decision_for(decision_id, body.get("session_id", ""))
    if status != 200:
        return Response({"error": "not found"}, status_code=status)
    with LOCK:
        STATE["admits"].append({
            "id": decision_id,
            "session": body.get("session_id", ""),
            "attempt": body.get("attempt_id", ""),
        })
    return Response({"admitted": True, "reason": "", "scope": "day", "reset_at": ""}, status_code=200)


@post("/v1/usage")
async def usage(request: Request) -> Response:
    """Record a usage event, once per attempt of a request.

    The double keeps the contract of the Controller of the deployment: the
    identity of an attempt is the request and the number of the attempt, and
    a repeated delivery of that identity is not a second observation. A
    repeated delivery of the same identity with a different content is a
    conflict and not a retry, and it is refused.

    The proof of the crash matrix redelivers the events of the spool, and a
    double that counts every delivery would hide a double accounting.
    """
    body = await read_body(request)
    with LOCK:
        usage_status = STATE["usage_status"]
        if not usage_status:
            identity = usage_identity(body)
            for known in STATE["usage"]:
                if usage_identity(known) != identity:
                    continue
                if known == body:
                    # The same event, delivered again: one observation.
                    STATE["usage_duplicates"] += 1
                    return Response({"ok": True, "duplicate": True}, status_code=202)
                # The same identity, another content: a conflict.
                STATE["usage_conflicts"] += 1
                return Response({"error": "usage event id already reported with different content"},
                                status_code=409)
            STATE["usage"].append(body)
    # A refusal of the Controller does not record the event: the gateway has
    # to keep it and deliver it again later.
    return Response({"ok": True}, status_code=usage_status or 202)


def usage_identity(body):
    """The identity of the attempt an event belongs to.

    The Controller of the deployment deduplicates on the request and the
    number of the attempt, so the double does the same: a delivery of the
    same attempt is the same observation, whatever the moment of the
    delivery is.
    """
    if not isinstance(body, dict):
        return (None, None)
    return (body.get("request_id"), body.get("attempt"))


@post("/reset")
async def reset() -> Response:
    reset_state()
    return Response({"ok": True}, status_code=200)


@post("/control")
async def control(request: Request) -> Response:
    body = await read_body(request)
    if "usage_status" in body:
        with LOCK:
            STATE["usage_status"] = int(body.get("usage_status") or 0)
            answer = STATE["usage_status"]
        return Response({"ok": True, "usage_status": answer}, status_code=200)
    instance = body.get("instance")
    if instance not in ("a", "b"):
        return Response({"error": "instance must be a or b"}, status_code=400)
    with LOCK:
        STATE["behavior"][instance] = {
            "status": int(body.get("status", 0)),
            "mode": body.get("mode", "ok"),
        }
        behavior = dict(STATE["behavior"])
    return Response({"ok": True, "behavior": behavior}, status_code=200)


def sse_chunk(model, content, finish_reason=None):
    """One chunk of an OpenAI-shaped stream."""
    chunk = {
        "id": "stub",
        "object": "chat.completion.chunk",
        "created": 1,
        "model": model,
        "choices": [{"index": 0, "delta": {"content": content}, "finish_reason": finish_reason}],
    }
    return b"data: " + json.dumps(chunk).encode() + b"\n\n"


class TruncatedStream(Exception):
    """The stream of the upstream stops in the middle of the answer."""


def stream_response(model, limit, truncated):
    """A streamed answer of the upstream instance."""

    async def whole():
        try:
            for index in range(limit):
                yield sse_chunk(model, "%d " % index)
                await asyncio.sleep(0.05)
            if truncated:
                # The answer of the upstream stops in the middle: the
                # response is aborted, so the client sees a stream that
                # began and did not arrive whole.
                raise TruncatedStream()
            yield sse_chunk(model, "", "stop")
            yield b"data: [DONE]\n\n"
        except (asyncio.CancelledError, BrokenPipeError, ConnectionResetError):
            # The caller walked away in the middle of the answer.
            with LOCK:
                STATE["disconnects"] += 1
            raise
        with LOCK:
            STATE["complete"] += 1

    return Stream(whole(), status_code=200, media_type="text/event-stream",
                  headers={"Cache-Control": "no-cache"})


def provider_answer(body, instance, path, auth, behavior):
    """The answer of an upstream instance of the double."""
    with LOCK:
        STATE["calls"].append({
            "instance": instance,
            "path": path,
            "model": body.get("model"),
            "stream": bool(body.get("stream")),
            "auth": auth[:32],
            "fallbacks": body.get("fallbacks"),
        })
    if behavior["mode"] == "timeout":
        time.sleep(10)
    if behavior["status"]:
        return Response({"error": {"type": "stub_error", "message": "stub returned an error"}},
                        status_code=behavior["status"])
    if body.get("stream"):
        limit = 3 if behavior["mode"] in ("stream_error", "partial") else 40
        return stream_response(body.get("model"), limit,
                               behavior["mode"] in ("stream_error", "partial"))
    return Response({
        "id": "stub",
        "object": "chat.completion",
        "created": 1,
        "model": body.get("model"),
        "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"},
                      "finish_reason": "stop"}],
        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
    }, status_code=200)


@post("/a/{path:path}")
async def provider_a(request: Request) -> Response:
    body = await read_body(request)
    with LOCK:
        behavior = dict(STATE["behavior"].get("a", {"status": 0, "mode": "ok"}))
    return provider_answer(body, "a", request.url.path,
                            request.headers.get("Authorization", ""), behavior)


@post("/b/{path:path}")
async def provider_b(request: Request) -> Response:
    body = await read_body(request)
    with LOCK:
        behavior = dict(STATE["behavior"].get("b", {"status": 0, "mode": "ok"}))
    return provider_answer(body, "b", request.url.path,
                            request.headers.get("Authorization", ""), behavior)


app = Litestar(route_handlers=[
    state,
    read_decision,
    consume_decision,
    admit_decision,
    usage,
    reset,
    control,
    provider_a,
    provider_b,
])


def main() -> None:
    port = int(os.environ.get("STUB_PORT", "19090"))
    # The access log is off: it writes the path of the request back, and the
    # path is untrusted input.
    uvicorn.run(app, host="127.0.0.1", port=port, access_log=False, log_config=None)


if __name__ == "__main__":
    main()
