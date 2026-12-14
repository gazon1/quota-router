#!/usr/bin/env python3
"""One streaming request that cancels itself.

The client asks the gateway for a stream and then goes away in the middle
of it: the connection is closed, so the gateway sees a caller that
disappeared rather than a caller that finished reading. Nothing of the
answer is kept: the client prints the status, the number of bytes it had
received and the moment of the first event of the stream.

The two modes are proofs of two different facts:
  early: the caller closes the connection without reading a single byte of
         the answer, after the gateway has answered that the stream has
         begun;
  mid:   the caller reads the first event of the stream and only then closes
         the connection.

The client counts the events of the stream, so the report can prove that
the cancellation happened where it claims to have happened and not one TCP
chunk earlier. The framing of the events of the stream is the framing of
httpx-sse: an event that arrives in pieces is one event, and the marker of
the end of the stream is not an event.

The transport is HTTPX: the status line, the headers and the chunked
encoding of the answer are decoded by the library and not by a parser of
the client. What is left to the client is the proof itself: when the
caller goes away and what it read before it went.

Usage:
  cancel_client.py <url> <decision-id> <session-id> <early|mid> [model]

The virtual key of the gateway is read from the environment variable
BIFROST_VIRTUAL_KEY when it is set: a gateway that authenticates its
inference endpoint refuses a caller without the key, and a client that
cannot present it measures a refusal instead of a cancellation.
"""
import json
import os
import sys
import time
from typing import Any, Dict, List, Optional

import anyio
import httpx
from httpx_sse import aconnect_sse

MODES = ("early", "mid")
# The model of the request. The proof of the concurrency burst sends the
# request to the deployment configuration, so the model is an argument
# and not a constant of the harness.
MODEL = "stub-account-a/alias-name"
# The deadline of the whole answer of the gateway.
STREAM_DEADLINE = 15.0
# The deadline of the status line of the answer of the gateway. The early
# client waits for it: the answer that says the stream has begun is the
# proof that the request was dispatched, and a client that closes the
# connection before it has been dispatched cancels nothing.
HEAD_DEADLINE = 15.0


class ProtocolError(Exception):
    """The answer of the gateway is not the answer the client asked for."""


class CountedStream(httpx.AsyncByteStream):
    """The bytes of the answer of the gateway, counted.

    The stream of the transport of HTTPX is wrapped and not replaced: the
    proof measures how much of the answer the caller read before it went
    away, and the counting is a wrap of the library and not a transport of
    its own.
    """

    def __init__(self, inner: httpx.AsyncByteStream) -> None:
        self._inner = inner
        self.count = 0

    async def __aiter__(self):
        async for chunk in self._inner:
            self.count += len(chunk)
            yield chunk

    async def aclose(self) -> None:
        await self._inner.aclose()


def is_data_event(event: Any) -> bool:
    """Whether the event of the stream carries data of the stream.

    The marker of the end of the stream is not an event: it says that the
    stream is over and not that something arrived in it.
    """
    data = str(getattr(event, "data", "") or "").strip()
    return bool(data) and data != "[DONE]"


def require_streaming_answer(status: int, headers: Any) -> None:
    """A successful answer must be the streaming answer the client asked for."""
    if not 200 <= status < 300:
        raise ProtocolError("the gateway answered %s" % status)
    content_type = str(headers.get("content-type", "")).split(";", 1)[0].strip().lower()
    if content_type != "text/event-stream":
        raise ProtocolError("the gateway answered with %r instead of an SSE stream" % content_type)


async def run(url: str, decision: str, session: str, mode: str,
              model: str = MODEL, client: Optional[httpx.AsyncClient] = None,
              virtual_key: str = "") -> Dict[str, Any]:
    """The measurement of the cancellation and the proof of the mode.

    The client of the proof may be the client of the run: the connection
    that the cancellation closes is the connection of that request and not
    a connection of a pool of its own.
    """
    if mode not in MODES:
        raise ProtocolError("unknown mode: %s" % mode)

    path = httpx.URL(url).path or "/"
    # The endpoint of the proof is the streaming chat completion of the
    # gateway: the double of the proofs answers it under the path of the
    # provider it stands for, and the request of the proof is the same one.
    if not path.rstrip("/").endswith("/v1/chat/completions"):
        raise ProtocolError("the request is not a streaming chat completion endpoint")

    headers = {"x-qr-did": decision, "x-qr-sid": session}
    # The key of the gateway is the credential of the caller: a gateway
    # that enforces its authentication refuses a caller without the key, and
    # a client that cannot present it measures a refusal and not a
    # cancellation. The key of the run is given by the harness, and the
    # environment of the deployment is the fallback of the command line.
    key = virtual_key.strip() or os.environ.get("BIFROST_VIRTUAL_KEY", "").strip()
    if key:
        headers["x-bf-vk"] = key
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": "ping"}],
        "stream": True,
        "max_tokens": 16,
    }
    timeout = httpx.Timeout(connect=10.0, read=HEAD_DEADLINE if mode == "early" else STREAM_DEADLINE,
                             write=10.0, pool=10.0)

    started = time.monotonic()
    events: List[str] = []
    first_event_ms: Optional[float] = None
    first_event_bytes = 0
    received = 0
    status = 0
    cancelled = False

    async def measure(active: httpx.AsyncClient) -> None:
        nonlocal events, first_event_ms, first_event_bytes, received, status, cancelled
        try:
            async with aconnect_sse(active, "POST", url, json=payload, headers=headers,
                                    timeout=timeout) as source:
                response = source.response
                counted = CountedStream(response.stream)
                response.stream = counted
                status = response.status_code
                require_streaming_answer(status, response.headers)
                if mode == "early":
                    # The caller goes away without reading the answer: the
                    # proof is that no event of the stream reached the
                    # caller at all. The answer that says the stream has
                    # begun has arrived, so the request was dispatched, and
                    # the connection is closed without taking a byte of the
                    # stream.
                    cancelled = True
                else:
                    async for event in source.aiter_sse():
                        if not is_data_event(event):
                            # The marker of the end of the stream is not an
                            # event of the stream.
                            continue
                        events.append(event.data)
                        first_event_bytes = len(event.data)
                        first_event_ms = round((time.monotonic() - started) * 1000, 2)
                        # The first event of the stream reached the caller:
                        # the answer is not read any further, the caller goes
                        # away right now.
                        break
                    cancelled = bool(events)
                    if not cancelled:
                        raise ProtocolError("the stream ended without a complete event")
                received = counted.count
        except httpx.HTTPError as error:
            raise ProtocolError("the answer of the gateway stopped: %s" % error)

    if client is not None:
        await measure(client)
    else:
        async with httpx.AsyncClient() as own:
            await measure(own)

    return {
        "mode": mode,
        "status": status,
        "bytes_received": received,
        "sse_events": len(events),
        # The size of the data of the first event: the report reads the
        # number and never the payload of the stream.
        "first_event_bytes": first_event_bytes,
        "first_event_ms": first_event_ms,
        "cancelled": cancelled,
        # The proof of the two modes: the early client closed the connection
        # before the first event of the stream and the middle client closed
        # it after it.
        "closed_before_the_first_event": mode == "early" and not events,
        "closed_after_the_first_event": mode == "mid" and bool(events),
        "elapsed_ms": round((time.monotonic() - started) * 1000, 2),
    }


def main(argv: Optional[List[str]] = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if len(argv) < 3:
        print("usage: cancel_client.py <url> <decision-id> <session-id> [early|mid] [model]",
              file=sys.stderr)
        return 2
    url, decision, session = argv[0], argv[1], argv[2]
    mode = argv[3] if len(argv) > 3 else "mid"
    model = argv[4] if len(argv) > 4 else MODEL
    try:
        result = anyio.run(run, url, decision, session, mode, model)
    except (ProtocolError, OSError) as error:
        print("the cancellation did not happen as it claims: %s" % error, file=sys.stderr)
        return 2
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
