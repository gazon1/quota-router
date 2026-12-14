#!/usr/bin/env python3
"""One streaming request that cancels itself.

The client asks the gateway for a stream and then goes away in the middle
of it: the connection is killed with a reset, so the gateway sees a caller that
disappeared rather than a caller that finished reading. Nothing of the answer
is kept: the client prints the status, the number of bytes it had received and
the moment of the first event of the stream.

The two modes are proofs of two different facts:
  early: the caller closes the connection without reading a single byte of
         the answer, after the gateway has answered that the stream has
         begun;
  mid:   the caller reads the first event of the stream and only then closes
         the connection with a reset.

The client counts the events of the stream, so the report can prove that the
cancellation happened where it claims to have happened and not one TCP chunk
earlier. A frame that is not complete yet is not an event: the client waits
for the whole frame and closes the connection only after the first event of
the stream has really arrived.

Usage:
  cancel-client.py <url> <decision-id> <session-id> <early|mid> [model]

The virtual key of the gateway is read from the environment variable
BIFROST_VIRTUAL_KEY when it is set: a gateway that authenticates its
inference endpoint refuses a caller without the key, and a client that
cannot present it measures a refusal instead of a cancellation.
"""
import http.client
import json
import os
import select
import socket
import struct
import sys
import time
import urllib.parse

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


class SocketReader:
    """A file-like view of a socket that keeps every byte it has read.

    The parser of the standard library reads the answer with read(), read1()
    and readline() calls that ask for a number of bytes and wait for them.
    This view keeps what arrived early in its buffer, so a frame of the
    stream that is split over several reads of the socket is not lost between
    them: the tail of a frame that is not complete yet stays in the buffer
    until the rest of the frame arrives.
    """

    def __init__(self, sock, deadline=None):
        self._sock = sock
        self._buffer = b""
        self._eof = False
        self._deadline = deadline
        self.received = 0

    def _recv(self):
        """One piece of the answer, or the end of the answer."""
        while True:
            try:
                piece = self._sock.recv(65536)
            except socket.timeout:
                if self._deadline is not None and time.monotonic() >= self._deadline:
                    raise
                continue
            if not piece:
                self._eof = True
                return b""
            self.received += len(piece)
            return piece

    def read(self, size=-1):
        """The bytes the parser asked for."""
        if size is None or size < 0:
            while not self._eof:
                self._buffer += self._recv()
            data, self._buffer = self._buffer, b""
            return data
        while len(self._buffer) < size and not self._eof:
            self._buffer += self._recv()
        data = self._buffer[:size]
        self._buffer = self._buffer[size:]
        return data

    def read1(self, size=-1):
        """The bytes that are there; one read of the socket at a time."""
        if not self._buffer and not self._eof:
            self._buffer += self._recv()
        if size is None or size < 0:
            data, self._buffer = self._buffer, b""
            return data
        data = self._buffer[:size]
        self._buffer = self._buffer[size:]
        return data

    def readline(self, limit=-1):
        """One line of the answer, with its end."""
        while b"\n" not in self._buffer and not self._eof:
            if limit is not None and limit > 0 and len(self._buffer) >= limit:
                break
            self._buffer += self._recv()
        index = self._buffer.find(b"\n")
        if index < 0:
            data, self._buffer = self._buffer, b""
            return data
        end = index + 1
        if limit is not None and limit > 0 and end > limit:
            end = limit
        data = self._buffer[:end]
        self._buffer = self._buffer[end:]
        return data

    def readinto(self, target):
        """The bytes of the answer, into a buffer of the caller."""
        data = self.read(len(target))
        target[:len(data)] = data
        return len(data)

    def flush(self):
        """The reader has nothing to push back into the socket."""

    def close(self):
        """The socket itself is closed by the client."""

    @property
    def closed(self):
        """The reader is never closed: the socket is closed by the client."""
        return False


class ResponseSocket:
    """The socket as http.client wants to see it: a file of the answer."""

    def __init__(self, reader):
        self._reader = reader

    def makefile(self, mode="rb", *args, **kwargs):
        return self._reader

    def close(self):
        self._reader.close()


def take_frames(buffer):
    """The complete frames of the stream and the tail that is not one yet.

    A frame of the stream ends with an empty line. A frame that is not
    complete yet is not a frame: its tail stays in the buffer and is put
    together with the bytes that arrive later.
    """
    frames = []
    while True:
        index = buffer.find(b"\n\n")
        crlf = buffer.find(b"\r\n\r\n")
        if crlf >= 0 and (index < 0 or crlf < index):
            frames.append(buffer[:crlf])
            buffer = buffer[crlf + 4:]
            continue
        if index < 0:
            break
        frames.append(buffer[:index])
        buffer = buffer[index + 2:]
    return frames, buffer


def frame_payload(frame):
    """The payload of a frame of the stream, or None if there is none.

    A frame of the stream is a complete "data: ..." frame: a frame without a
    payload and the marker of the end of the stream are not events.
    """
    if frame.endswith(b"\r"):
        frame = frame[:-1]
    if not frame.startswith(b"data:"):
        return None
    payload = frame[len(b"data:"):].strip()
    if not payload or payload == b"[DONE]":
        return None
    return payload


def read_events(response, started):
    """The events of the stream and the moment the first one arrived.

    The answer is read with the parser of the standard library, so the
    chunked transfer encoding of the gateway is decoded by the library and
    not by a parser of the client. The decoded bytes are kept apart from the
    frames: only a frame that is complete is an event.
    """
    body = b""
    events = []
    first_event_ms = None
    while True:
        try:
            piece = response.read1(65536)
        except http.client.HTTPException as error:
            raise ProtocolError("the answer of the gateway broke: %s" % error)
        except (socket.timeout, OSError) as error:
            raise ProtocolError("the answer of the gateway stopped: %s" % error)
        if not piece:
            break
        body += piece
        frames, body = take_frames(body)
        for frame in frames:
            payload = frame_payload(frame)
            if payload is None:
                continue
            events.append(payload)
            if first_event_ms is None:
                first_event_ms = round((time.monotonic() - started) * 1000, 2)
        if events:
            # The first event of the stream reached the caller: the answer is
            # not read any further, the caller goes away right now.
            break
    return events, first_event_ms


def peek_head(sock):
    """The HTTP head of the answer, without taking a byte of it.

    The early client has to know that the gateway started the streaming
    answer, including its content type. MSG_PEEK lets it inspect the head
    while every byte remains in the socket: the caller leaves without
    consuming the answer.
    """
    try:
        ready, _, _ = select.select([sock], [], [], 0)
    except OSError:
        raise ProtocolError("the gateway connection cannot be inspected")
    if not ready:
        return None
    try:
        head = sock.recv(16384, socket.MSG_PEEK)
    except OSError as error:
        raise ProtocolError("the answer of the gateway cannot be inspected: %s" % error)
    if not head:
        raise ProtocolError("the gateway closed the connection before its status line")
    return head if b"\r\n\r\n" in head else None


def parse_head(head):
    """The status and headers of a complete HTTP head."""
    lines = head.split(b"\r\n\r\n", 1)[0].split(b"\r\n")
    first = lines[0].decode("latin-1")
    parts = first.split()
    if len(parts) < 2 or not parts[1].isdigit():
        raise ProtocolError("the gateway did not send a valid status line")
    headers = {}
    for line in lines[1:]:
        name, separator, value = line.partition(b":")
        if not separator:
            raise ProtocolError("the gateway sent a malformed header")
        headers[name.decode("latin-1").strip().lower()] = value.decode("latin-1").strip()
    return int(parts[1]), headers


def require_streaming_answer(status, headers):
    """A successful answer must be the streaming answer the client asked for."""
    if not 200 <= status < 300:
        raise ProtocolError("the gateway answered %s" % status)
    content_type = headers.get("content-type", "").split(";", 1)[0].strip().lower()
    if content_type != "text/event-stream":
        raise ProtocolError("the gateway answered with %r instead of an SSE stream" % content_type)


def wait_for_status(sock, deadline):
    """The validated status of the answer, waited for and not read.

    The status line and headers are looked at, never taken: the caller of
    the early mode goes away without reading a single byte of the answer. A
    silent gateway, a refusal or a successful non-stream answer is not a
    cancellation and raises ProtocolError.
    """
    while True:
        head = peek_head(sock)
        if head is not None:
            status, headers = parse_head(head)
            require_streaming_answer(status, headers)
            return status
        if time.monotonic() >= deadline:
            raise ProtocolError("the gateway did not start a streaming answer before the deadline")
        time.sleep(0.005)


def reset(sock):
    """Kill the connection with a reset: the abrupt end of a caller."""
    try:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    except OSError:
        pass
    try:
        sock.close()
    except OSError:
        pass


def request_bytes(host, port, path, decision, session, body):
    """The request of the client."""
    lines = [
        "POST " + path + " HTTP/1.1\r\n"
        "Host: " + host + ":" + str(port) + "\r\n"
        "content-type: application/json\r\n"
        "x-qr-did: " + decision + "\r\n"
        "x-qr-sid: " + session + "\r\n"
    ]
    virtual_key = os.environ.get("BIFROST_VIRTUAL_KEY", "").strip()
    if virtual_key:
        lines.append("x-bf-vk: " + virtual_key + "\r\n")
    lines.append("content-length: " + str(len(body)) + "\r\n")
    lines.append("connection: close\r\n\r\n")
    head = "".join(lines).encode()
    return head + body


def run(url, decision, session, mode, model=MODEL):
    """The measurement of the cancellation and the proof of the mode."""
    if mode not in MODES:
        raise ProtocolError("unknown mode: %s" % mode)

    parsed = urllib.parse.urlparse(url)
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or 80
    path = parsed.path or "/"
    if path.rstrip("/") != "/v1/chat/completions":
        raise ProtocolError("the request is not a streaming chat completion endpoint")

    payload = {
        "model": model,
        "messages": [{"role": "user", "content": "ping"}],
        "stream": True,
        "max_tokens": 16,
    }
    body = json.dumps(payload).encode()

    sock = socket.create_connection((host, port), timeout=10)
    started = time.monotonic()
    events = []
    first_event_ms = None
    status = 0
    received = 0
    cancelled = False
    try:
        sock.sendall(request_bytes(host, port, path, decision, session, body))
        sock.settimeout(0.2)
        if mode == "early":
            # The caller goes away without reading the answer: the proof is
            # that no event of the stream reached the caller at all. The
            # caller waits for the status line of the answer - the answer
            # that says the stream has begun - and closes the connection
            # without reading a byte of it. A fixed sleep would close the
            # connection before the gateway has dispatched the request, and
            # the cancellation would then measure nothing.
            status = wait_for_status(sock, started + HEAD_DEADLINE)
            cancelled = True
        else:
            reader = SocketReader(sock, deadline=started + STREAM_DEADLINE)
            response = http.client.HTTPResponse(ResponseSocket(reader), method="POST")
            try:
                response.begin()
            except http.client.HTTPException as error:
                raise ProtocolError("the answer of the gateway broke: %s" % error)
            except (socket.timeout, OSError) as error:
                raise ProtocolError("the answer of the gateway stopped: %s" % error)
            status = response.status
            require_streaming_answer(status, {
                "content-type": response.getheader("Content-Type", ""),
            })
            events, first_event_ms = read_events(response, started)
            received = reader.received
            cancelled = bool(events)
            if not cancelled:
                raise ProtocolError("the stream ended without a complete event")
    finally:
        reset(sock)

    return {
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
    }


def main(argv=None):
    argv = list(sys.argv[1:] if argv is None else argv)
    if len(argv) < 3:
        print("usage: cancel-client.py <url> <decision-id> <session-id> [early|mid] [model]",
              file=sys.stderr)
        return 2
    url, decision, session = argv[0], argv[1], argv[2]
    mode = argv[3] if len(argv) > 3 else "mid"
    model = argv[4] if len(argv) > 4 else MODEL
    try:
        result = run(url, decision, session, mode, model)
    except (ProtocolError, OSError) as error:
        print("the cancellation did not happen as it claims: %s" % error, file=sys.stderr)
        return 2
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
