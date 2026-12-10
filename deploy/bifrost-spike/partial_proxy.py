#!/usr/bin/env python3
"""Tiny HTTP CONNECT proxy that cuts a TLS stream after N upstream bytes.

Used only to induce a real-provider partial-stream failure in the #168 spike.
"""
import json
import os
import select
import socket
import threading

LISTEN_PORT = int(os.environ.get("PROXY_PORT", "19095"))
CUT_AFTER = int(os.environ.get("PROXY_CUT_AFTER", "4096"))
STATE_PATH = os.environ.get("PROXY_STATE", "/tmp/bifrost-partial-proxy.json")
STATE = {"connections": 0, "server_bytes": 0, "cut": False}
LOCK = threading.Lock()


def save():
    with LOCK:
        with open(STATE_PATH, "w") as handle:
            json.dump(STATE, handle)


def handle(client):
    upstream = None
    try:
        request = b""
        while b"\r\n\r\n" not in request:
            chunk = client.recv(4096)
            if not chunk:
                return
            request += chunk
        line = request.split(b"\r\n", 1)[0].decode(errors="replace")
        method, target, _ = line.split(" ", 2)
        if method != "CONNECT" or ":" not in target:
            client.sendall(b"HTTP/1.1 405 Method Not Allowed\r\n\r\n")
            return
        host, port = target.rsplit(":", 1)
        upstream = socket.create_connection((host, int(port)), timeout=10)
        upstream.settimeout(None)
        client.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
        with LOCK:
            STATE["connections"] += 1
            STATE["server_bytes"] = 0
            STATE["cut"] = False
        save()
        sockets = [client, upstream]
        while True:
            readable, _, _ = select.select(sockets, [], [], 30)
            if not readable:
                break
            for sock in readable:
                data = sock.recv(16384)
                if not data:
                    return
                if sock is client:
                    upstream.sendall(data)
                else:
                    with LOCK:
                        STATE["server_bytes"] += len(data)
                        cut = STATE["server_bytes"] >= CUT_AFTER
                        if cut:
                            STATE["cut"] = True
                    client.sendall(data)
                    save()
                    if cut:
                        return
    except Exception:
        return
    finally:
        try:
            client.close()
        except OSError:
            pass
        if upstream is not None:
            try:
                upstream.close()
            except Exception:
                pass


def main():
    server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(("127.0.0.1", LISTEN_PORT))
    server.listen(32)
    save()
    while True:
        client, _ = server.accept()
        threading.Thread(target=handle, args=(client,), daemon=True).start()


if __name__ == "__main__":
    main()
