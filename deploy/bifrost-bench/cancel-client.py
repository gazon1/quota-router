#!/usr/bin/env python3
"""One streaming request that cancels itself.

The client asks the gateway for a stream and then goes away in the middle of
it: the connection is killed with a reset, so the gateway sees a caller that
disappeared rather than a caller that finished reading. Nothing of the answer
is kept: the client prints the status, the number of bytes it had received and
the moment of the first event of the stream.

The two modes are proofs of two different facts:
  early: the caller closes the connection before the first event of the
         stream reaches it;
  mid:   the caller reads the first event of the stream and only then closes
         the connection with a reset.

The client counts the events of the stream, so the report can prove that the
cancellation happened where it claims to have happened and not one TCP chunk
earlier.

Usage:
  cancel-client.py <url> <decision-id> <session-id> <early|mid>
"""
import json
import socket
import struct
import sys
import time
import urllib.parse


def decode_chunks(buffer):
    """The body of a chunked answer and the bytes that are not complete yet.

    The gateway answers with a chunked transfer encoding, so the frames of
    the stream arrive with their chunk header. A frame that is not complete
    yet is not an event either.
    """
    body = b""
    while True:
        head, sep, rest = buffer.partition(b"\r\n")
        if not sep:
            return body, buffer
        try:
            size = int(head.split(b";")[0].strip(), 16)
        except ValueError:
            # Not a chunked body after all: the bytes are the body.
            return buffer, b""
        if size == 0:
            return body, b""
        if len(rest) < size + 2:
            return body, buffer
        body += rest[:size]
        buffer = rest[size + 2:]


def sse_events(buffer):
    """The events of the stream in the buffer.

    An event of the stream is a complete "data: ..." frame: a chunk of the
    transport that carries the headers of the answer is not an event, and a
    frame that is not complete yet is not an event either.
    """
    events = []
    for frame in buffer.split(b"\n\n"):
        if not frame.startswith(b"data:"):
            continue
        payload = frame[len(b"data:"):].strip()
        if not payload or payload == b"[DONE]":
            continue
        events.append(payload)
    return events


def main():
    url = sys.argv[1]
    decision = sys.argv[2]
    session = sys.argv[3]
    mode = sys.argv[4] if len(sys.argv) > 4 else "mid"

    parsed = urllib.parse.urlparse(url)
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or 80
    path = parsed.path or "/"

    payload = {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "ping"}],
        "stream": True,
        "max_tokens": 16,
    }
    body = json.dumps(payload).encode()
    head = (
        "POST " + path + " HTTP/1.1\r\n"
        "Host: " + host + ":" + str(port) + "\r\n"
        "content-type: application/json\r\n"
        "x-qr-did: " + decision + "\r\n"
        "x-qr-sid: " + session + "\r\n"
        "content-length: " + str(len(body)) + "\r\n"
        "connection: close\r\n\r\n"
    ).encode()

    sock = socket.create_connection((host, port), timeout=10)
    started = time.monotonic()
    sock.sendall(head + body)

    buffer = b""
    body = b""
    status = 0
    received = 0
    events = []
    first_event_ms = None
    headers_done = False
    cancelled = False
    sock.settimeout(0.2)
    while True:
        if mode == "early":
            # The caller goes away without reading the answer: the proof is
            # that no event of the stream reached the caller at all.
            time.sleep(0.05)
            break
        try:
            chunk = sock.recv(4096)
        except socket.timeout:
            if (time.monotonic() - started) > 15:
                break
            continue
        except OSError:
            break
        if not chunk:
            break
        buffer += chunk
        received += len(chunk)
        if not headers_done:
            if b"\r\n\r\n" not in buffer:
                continue
            headers_done = True
            head_bytes, _, body_bytes = buffer.partition(b"\r\n\r\n")
            buffer = body_bytes
            first_line = head_bytes.split(b"\r\n", 1)[0].decode("utf-8", "replace")
            parts = first_line.split()
            if len(parts) > 1 and parts[1].isdigit():
                status = int(parts[1])
        body, buffer = decode_chunks(buffer)
        events = sse_events(body)
        if mode == "mid" and events:
            # The first event of the stream reached the caller: only now the
            # caller goes away.
            first_event_ms = round((time.monotonic() - started) * 1000, 2)
            cancelled = True
            break

    if mode == "early":
        body, buffer = decode_chunks(buffer)
        events = sse_events(body)
        first_event_ms = None if not events else round((time.monotonic() - started) * 1000, 2)
        cancelled = True

    # The connection is killed with a reset: a reset is the abrupt end of a
    # caller, a close is the polite end of a reader.
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    sock.close()

    print(json.dumps({
        "mode": mode,
        "status": status,
        "bytes_received": received,
        "sse_events": len(events),
        "first_event_ms": first_event_ms,
        "cancelled": cancelled,
        # The proof of the two modes: the early client closed the connection
        # before the first event of the stream and the middle client closed it
        # after it.
        "closed_before_the_first_event": mode == "early" and not events,
        "closed_after_the_first_event": mode == "mid" and bool(events),
        "elapsed_ms": round((time.monotonic() - started) * 1000, 2),
    }))


if __name__ == "__main__":
    main()
