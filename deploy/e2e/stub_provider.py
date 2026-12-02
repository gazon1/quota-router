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
  stream     a streamed answer that stays open, so a caller can walk away
  streamcut  a streamed answer that stops short after a chunk

It is a Litestar application served by uvicorn. The dependencies are declared
in deploy/e2e/pyproject.toml and installed with uv, so the image builds the
same environment the lock file describes. The command line is click's, and the
logs go through loguru.

Every POST is recorded in /state/calls.jsonl without its body: how many
upstream calls happened and with which model, never a prompt, a key or a
conversation. The model name is untrusted input, so it is recorded only when it
is one of STUB_EXPECTED_MODELS. Whether the request carried a header of the
Quota Router's own naming is recorded as a yes or no: a client header that
reached the provider would be a leak of the deployment's contract, and no
header value is ever written down. The path is never taken from the request: the
router matches the documented paths exactly, and every handler writes its own
constant (or "other" for the catch-all), so a prompt sent as a path can
neither be served nor reach the log. The server's access log is off for the
same reason: it writes the request path back.

Run: uv run stub_provider.py <port>
"""
import asyncio
import inspect
import json
import logging
import os
import sys
import time
from pathlib import Path

import click
import uvicorn
from litestar import Litestar, Request, Response, get, post, route
from litestar.enums import HttpMethod
from litestar.exceptions import NotFoundException
from litestar.response import Stream
from litestar.status_codes import HTTP_404_NOT_FOUND
from loguru import logger

STATE_DIR = Path(os.environ.get("STUB_STATE_DIR", "/state"))
MODE_FILE = STATE_DIR / "mode"
CALLS_FILE = STATE_DIR / "calls.jsonl"

EXPECTED_MODELS = {m for m in os.environ.get("STUB_EXPECTED_MODELS", "").split(",") if m}

# The protocol error the truncated mode causes: the server ends a response
# whose body stopped short of the declared Content-Length. h11 raises it, and
# the framework wraps it - the type and the message identify it exactly.
PROTOCOL_ERROR_PACKAGE = "h11"
PROTOCOL_ERROR_NAME = "LocalProtocolError"
PROTOCOL_ERROR_MESSAGE = "Too little data for declared Content-Length"

CHAT_PATH = "/v1/chat/completions"
QUOTA_PATH = "/v1/token_plan/remains"
MODELS_PATH = "/v1/models"

PROMPT_TOKENS = 11
COMPLETION_TOKENS = 7

# mode -> (status, message) for the inference modes that only fail
FAILURES = {
    "auth": (401, "invalid provider key"),
    "down": (503, "provider unavailable"),
    "rate": (429, "rate limit reached"),
}

# The modes that answer with a stream. The double speaks the OpenAI-shaped
# streaming protocol for them, so the proxy's streaming path is exercised the
# way a real provider exercises it.
STREAM_MODES = ("stream", "streamcut")


def mode() -> str:
    """The current mode. An unreadable mode file means the default."""
    try:
        return MODE_FILE.read_text(encoding="utf-8").strip() or "ok"
    except OSError:
        return "ok"


def safe_model(value) -> str:
    """A model the deployment expects, or a placeholder (untrusted input)."""
    return value if isinstance(value, str) and value in EXPECTED_MODELS else "unexpected"


def record(path: str, m: str, body: dict, size: int, headers=None) -> None:
    """Append one call record. No body, no header values: nothing sensitive.

    The record says whether the request carried a header of the Quota Router's
    own naming, and nothing more: a client header that reached the provider
    would be a leak of the deployment's own contract, and the name of such a
    header is not worth writing down. The value never is, so a secret in a
    header cannot reach the log.
    """
    line = json.dumps({
        "path": path,
        "mode": m,
        "model": safe_model(body.get("model")),
        "body_bytes": size,
        "stream": bool(body.get("stream")),
        "quota_router_header": quota_router_header(headers),
        "at": time.time(),
    })
    with CALLS_FILE.open("a", encoding="utf-8") as fh:
        fh.write(line + "\n")


def quota_router_header(headers) -> bool:
    """Whether the request carried a header of the Quota Router's own naming."""
    if headers is None:
        return False
    return any(str(name).lower().startswith("x-quota-router-") for name in headers.keys())


async def read_body(request: Request) -> tuple[bytes, dict]:
    """Raw bytes plus the parsed JSON object; anything unparsable is {}."""
    raw = await request.body()
    try:
        body = json.loads(raw or b"{}")
    except ValueError:
        body = {}
    return raw, body if isinstance(body, dict) else {}


def completion(model: str, content: str, finish_reason, completion_tokens: int) -> dict:
    return {
        "id": "chatcmpl-stub-1",
        "object": "chat.completion",
        "created": 1700000000,
        "model": model,
        "choices": [{
            "index": 0,
            "message": {"role": "assistant", "content": content},
            "finish_reason": finish_reason,
        }],
        "usage": {
            "prompt_tokens": PROMPT_TOKENS,
            "completion_tokens": completion_tokens,
            "total_tokens": PROMPT_TOKENS + completion_tokens,
        },
    }


def truncated_response(model: str) -> Stream:
    """A 200 whose body stops short of its Content-Length.

    The client sees a response that began and did not arrive whole, which is
    the case a retry must not paper over. The declared length is larger than
    the body on purpose: that is the fault the scenario injects, and the
    server-side protocol error it causes is expected - see expected_fault.
    """
    payload = json.dumps(completion(model, "po", None, 0)).encode()

    async def half():
        yield payload[: len(payload) // 2]

    return Stream(
        half(),
        status_code=200,
        media_type="application/json",
        headers={"Content-Length": str(len(payload) + 64)},
    )


def sse_chunk(model: str, content: str, finish_reason=None) -> bytes:
    """One chunk of an OpenAI-shaped stream."""
    chunk = {
        "id": "chatcmpl-stub-1",
        "object": "chat.completion.chunk",
        "created": 1700000000,
        "model": model,
        "choices": [{
            "index": 0,
            "delta": {"content": content},
            "finish_reason": finish_reason,
        }],
    }
    return b"data: " + json.dumps(chunk).encode() + b"\n\n"


def stream_response(model: str, cut: bool) -> Stream:
    """A streamed answer, whole or cut short.

    The cut answer stops before its end and declares a length it does not
    deliver, so the client sees a stream that began and did not arrive whole:
    the case a partial stream is. The whole answer stays open long enough for
    the caller to walk away in the middle of it.
    """
    if cut:
        chunks = [sse_chunk(model, "po"), sse_chunk(model, "ng")]

        async def broken():
            # The first chunk is delivered before the stream breaks, and the
            # pause makes it so: the scenario is the same every time, and the
            # caller really got part of the answer.
            yield chunks[0]
            await asyncio.sleep(0.5)
            yield chunks[1]

        return Stream(
            broken(),
            status_code=200,
            media_type="text/event-stream",
            headers={"Content-Length": str(sum(len(c) for c in chunks) + 64)},
        )

    async def whole():
        for _ in range(40):
            yield sse_chunk(model, "po")
            await asyncio.sleep(0.25)
        yield sse_chunk(model, "", "stop")
        yield b"data: [DONE]\n\n"

    return Stream(
        whole(),
        status_code=200,
        media_type="text/event-stream",
        headers={"Cache-Control": "no-cache"},
    )


@post(CHAT_PATH, status_code=200)
async def chat(request: Request) -> Response:
    raw, body = await read_body(request)
    m = mode()
    # recorded before it is answered, refused ones included
    record(CHAT_PATH, m, body, len(raw), request.headers)
    if m in FAILURES:
        status, message = FAILURES[m]
        return Response({"error": {"message": message}}, status_code=status)
    model = safe_model(body.get("model"))
    if m == "truncated":
        return truncated_response(model)
    if m in STREAM_MODES and body.get("stream"):
        return stream_response(model, cut=m == "streamcut")
    return Response(completion(model, "pong", "stop", COMPLETION_TOKENS), status_code=200)


@route("/{path:path}", http_method=[HttpMethod.GET, HttpMethod.POST], status_code=200)
async def other(request: Request) -> None:
    """Any other path: a POST is recorded as "other"; both are refused with a
    fixed 404 that repeats nothing from the request."""
    if request.method == "POST":
        raw, body = await read_body(request)
        record("other", mode(), body, len(raw), request.headers)
    raise NotFoundException()


@get(QUOTA_PATH)
async def quota() -> Response:
    """The documented quota answer for the current mode.

    ok/exhausted report the remaining percentage; unknown reports a business
    error the adapter maps to a transient failure; stale fails the request, so
    the adapter keeps the last observation and marks it stale.
    """
    m = mode()
    if m == "stale":
        return Response({"error": {"message": "quota endpoint failing"}}, status_code=500)
    remaining = 0.0 if m == "exhausted" else 100.0
    end = int((time.time() + 3600) * 1000)
    return Response({
        "model_remains": [{
            "model_name": "MiniMax-M2.7",
            "end_time": end,
            "weekly_end_time": end,
            "current_interval_remaining_percent": remaining,
            "current_weekly_remaining_percent": remaining,
        }],
        "base_resp": {"status_code": 1002 if m == "unknown" else 0},
    }, status_code=200)


@get(MODELS_PATH)
async def models() -> dict:
    return {"data": [{"id": "MiniMax-M2.7", "object": "model"}]}


def unknown_path(_: Request, __: Exception) -> Response:
    # fixed message: nothing from the request is repeated back
    return Response({"error": {"message": "unknown path"}}, status_code=404)


def expected_fault(entry: dict) -> bool:
    """Drop the protocol error the truncated mode causes on purpose.

    The truncated mode stops the body short of its Content-Length, and the
    server logs a protocol error for every such response. That error is the
    scenario, not a defect, so it does not belong in the container logs. Every
    other error the server logs still gets through.

    The error is recognised by its type and its exact message, not by a word
    that happens to appear somewhere in a traceback: an unrelated error that
    mentions the message still gets through.
    """
    exception = entry["exception"]
    if exception is None:
        return True
    return not is_protocol_error(exception[1])


def is_protocol_error(exc: BaseException | None) -> bool:
    """Whether the error, or an error it was raised from, is the protocol
    error of the truncated mode.

    The server raises it when it ends a response whose body stopped short of
    the declared Content-Length; the framework wraps it in a group of errors,
    so the error is looked up along the chain of causes and inside the groups.
    """
    while exc is not None:
        module = type(exc).__module__.split(".")[0]
        if module == PROTOCOL_ERROR_PACKAGE and type(exc).__name__ == PROTOCOL_ERROR_NAME:
            if str(exc) == PROTOCOL_ERROR_MESSAGE:
                return True
        for grouped in getattr(exc, "exceptions", ()):
            if is_protocol_error(grouped):
                return True
        exc = exc.__cause__ or exc.__context__
    return False


class InterceptHandler(logging.Handler):
    """Hands the standard library's log records to loguru.

    The server under the double logs through the standard library, so without
    this the two would write to two different places.
    """

    def emit(self, record: logging.LogRecord) -> None:
        try:
            level = logger.level(record.levelname).name
        except ValueError:
            level = record.levelno
        frame = inspect.currentframe()
        depth = 0
        while frame and frame.f_code.co_filename in (logging.__file__, __file__):
            frame = frame.f_back
            depth += 1
        logger.opt(depth=depth, exception=record.exc_info).log(level, record.getMessage())


def setup_logging() -> None:
    """Send every log line through loguru, in one format, on stderr."""
    logger.remove()
    logger.add(sys.stderr, level="INFO", filter=expected_fault, colorize=False)
    logging.basicConfig(handlers=[InterceptHandler()], level=logging.INFO, force=True)


app = Litestar(
    route_handlers=[chat, other, quota, models],
    exception_handlers={HTTP_404_NOT_FOUND: unknown_path},
)


@click.command()
@click.argument("port", type=int, default=8081)
@click.option(
    "--bind",
    default="0.0.0.0",
    help="The address the server binds to. The half that serves the quota "
    "surface binds the loopback of its own container, so the network cannot "
    "reach it.",
)
def main(port: int, bind: str) -> None:
    """Serve the provider double on the given port."""
    STATE_DIR.mkdir(parents=True, exist_ok=True)
    setup_logging()
    logger.info("stub provider on {}:{}", bind, port)
    # The access log is off: it writes the request path back, and the path of a
    # request is untrusted input - a prompt sent as a path segment would end up
    # in the container logs. The call log is the record of what happened.
    uvicorn.run(app, host=bind, port=port, access_log=False, log_config=None)


if __name__ == "__main__":
    main()
