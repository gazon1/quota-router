#!/usr/bin/env python3
"""One streaming request that cancels itself.

The client asks the gateway for a stream and then goes away in the middle of
it: the connection is killed with a reset, so the gateway sees a caller that
disappeared rather than a caller that finished reading. Nothing of the answer
is kept: the client prints the status, the number of bytes it had received and
whether it cancelled before or after the first chunk.

Usage:
  cancel-client.py <url> <decision-id> <session-id> <early|mid>
"""
import json
import socket
import struct
import sys
import time
import urllib.parse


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
    status = 0
    received = 0
    first_chunk_ms = None
    cancelled = False
    sock.settimeout(0.2)
    while True:
        if mode == "early":
            # The caller goes away without reading anything: the answer of the
            # provider is of no use to a caller that is gone.
            time.sleep(0.05)
            cancelled = True
            break
        try:
            chunk = sock.recv(4096)
        except socket.timeout:
            if mode == "mid" and (time.monotonic() - started) > 15:
                break
            continue
        except OSError:
            break
        if not chunk:
            break
        buffer += chunk
        received += len(chunk)
        if first_chunk_ms is None:
            first_chunk_ms = round((time.monotonic() - started) * 1000, 2)
            if mode == "mid":
                cancelled = True
                break

    # The status is in the first line of the answer.
    first_line = buffer.split(b"\r\n", 1)[0].decode("utf-8", "replace")
    parts = first_line.split()
    if len(parts) > 1 and parts[1].isdigit():
        status = int(parts[1])

    # The connection is killed with a reset: a reset is the abrupt end of a
    # caller, a close is the polite end of a reader.
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
    sock.close()

    print(json.dumps({
        "mode": mode,
        "status": status,
        "bytes_received": received,
        "first_chunk_ms": first_chunk_ms,
        "cancelled": cancelled,
        "elapsed_ms": round((time.monotonic() - started) * 1000, 2),
    }))


if __name__ == "__main__":
    main()
