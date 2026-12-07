#!/usr/bin/env python3
"""Pinned-image compatibility probe for the LiteLLM Router fit gate (#135).

The probe starts a deterministic OpenAI-shaped provider double and the exact
LiteLLM image pinned by deploy/compose.yaml, then records what the proxy does
with the failures this deployment must survive. It writes a sanitized report
and exits non-zero when an assertion fails.

It is deliberately outside the ordinary test discovery: it needs Docker and the
pinned image. Run it with ``sh deploy/litellm-fit/run-fit.sh``.
"""

from __future__ import annotations

import json
import os
import pathlib
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


IMAGE = (
    "ghcr.io/berriai/litellm:v1.110.0@"
    "sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
)
DIGEST = "sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
MASTER_KEY = "sk-litellm-fit-master"
RUN_ID = os.urandom(6).hex()


def free_port() -> int:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return int(probe.getsockname()[1])


# Set when the stub, Go service and proxy actually bind. Keeping the constants
# symbolic avoids a time-of-check/time-of-use race between free_port() and bind.
PROXY_PORT = STUB_PORT = GO_PORT = 0
PROXY = STUB = GO = ""
REPO = pathlib.Path(__file__).resolve().parents[2]
REPORT = REPO / "docs" / "fixtures" / "litellm-fit" / "probe-report.json"

# Headers that change on every run (timestamps and ids) are dropped from the
# committed report so re-runs only diff on real behaviour changes.
VOLATILE_HEADERS = {
    "date", "llm_provider-date", "x-litellm-call-id", "x-litellm-overhead-duration-ms",
    "x-litellm-response-duration-ms", "x-litellm-callback-duration-ms", "x-litellm-timeout",
    "x-litellm-model-id", "x-litellm-response-cost", "llm_provider-server",
    "llm_provider-content-length", "llm_provider-content-type", "x-litellm-key-spend",
    "content-length", "Connection",
}


def stable(result: object) -> object:
    """Strip run-specific fields from a recorded proxy response."""
    if isinstance(result, str):
        result = (result.replace(STUB, "http://stub")
                        .replace(PROXY, "http://proxy")
                        .replace(GO, "http://go"))
        # Cooldown messages embed a per-run deployment id hash. Only touch
        # those messages: image digests are also 64 hex characters.
        if "cooldown_list" in result:
            result = re.sub(r"\b[0-9a-f]{40,64}\b", "<deployment-id>", result)
        return result
    if isinstance(result, dict):
        out = {}
        for key, value in result.items():
            if key in ("headers",) and isinstance(value, dict):
                out[key] = {k: stable(v) for k, v in value.items() if k not in VOLATILE_HEADERS}
            elif key in ("elapsed_ms", "started_at", "finished_at"):
                continue
            else:
                out[key] = stable(value)
        return out
    if isinstance(result, list):
        return [stable(item) for item in result]
    return result


class StubState:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.modes: dict[str, str] = {"a": "ok", "b": "ok"}
        self.calls: list[dict] = []

    def set(self, lane: str, mode: str) -> None:
        with self.lock:
            self.modes[lane] = mode

    def record(self, lane: str, body: dict, path: str) -> None:
        with self.lock:
            self.calls.append({"lane": lane, "mode": self.modes.get(lane, "ok"),
                               "path": path, "model": body.get("model"),
                               "stream": bool(body.get("stream")), "body": body})

    def count(self, lane: str | None = None) -> int:
        with self.lock:
            return len([c for c in self.calls if lane is None or c["lane"] == lane])

    def snapshot(self) -> dict:
        with self.lock:
            return {"modes": dict(self.modes), "calls": list(self.calls)}


STATE = StubState()


def sse(payload: dict) -> bytes:
    return b"data: " + json.dumps(payload, separators=(",", ":")).encode() + b"\n\n"


def chunk(delta: dict, finish=None) -> bytes:
    return sse({
        "id": "chatcmpl-fit-1",
        "object": "chat.completion.chunk",
        "created": 1700000000,
        "model": "fit-model",
        "choices": [{"index": 0, "delta": delta, "finish_reason": finish}],
    })


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args) -> None:
        pass

    def _json(self, status: int, obj: dict, headers: dict | None = None) -> None:
        raw = json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        for name, value in (headers or {}).items():
            self.send_header(name, value)
        self.end_headers()
        self.wfile.write(raw)

    def _completion(self) -> dict:
        return {
            "id": "chatcmpl-fit-ok",
            "object": "chat.completion",
            "created": 1700000000,
            "model": "fit-model",
            "choices": [{
                "index": 0,
                "message": {"role": "assistant", "content": "pong"},
                "finish_reason": "stop",
            }],
            "usage": {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4},
        }

    def do_GET(self) -> None:
        if self.path == "/__state":
            self._json(200, STATE.snapshot())
            return
        self._json(404, {"error": {"message": "not found"}})

    def do_POST(self) -> None:
        if self.path == "/__control":
            length = int(self.headers.get("Content-Length") or 0)
            request = json.loads(self.rfile.read(length) or b"{}")
            for lane, mode in request.items():
                STATE.set(str(lane), str(mode))
            self._json(200, STATE.snapshot())
            return

        path = self.path.split("?", 1)[0]
        parts = path.strip("/").split("/")
        lane = parts[0] if parts and parts[0] in ("a", "b") else "a"
        length = int(self.headers.get("Content-Length") or 0)
        try:
            body = json.loads(self.rfile.read(length) or b"{}")
        except ValueError:
            body = {}
        if not isinstance(body, dict):
            body = {}
        if not path.endswith("/chat/completions"):
            self._json(404, {"error": {"message": "not found"}})
            return

        STATE.record(lane, body, path)
        mode = STATE.modes.get(lane, "ok")
        if mode == "auth401":
            self._json(401, {"error": {"message": "invalid provider key", "type": "authentication_error"}})
            return
        if mode == "forbidden403":
            self._json(403, {"error": {"message": "provider permission denied", "type": "permission_error"}})
            return
        if mode == "rate429":
            self._json(429, {"error": {"message": "rate limit reached", "type": "rate_limit_error"}})
            return
        if mode == "rate429_retry_after":
            self._json(429, {"error": {"message": "rate limit reached", "type": "rate_limit_error"}},
                       {"Retry-After": "1"})
            return
        if mode == "minimax2056":
            self._json(429, {
                "type": "error",
                "error": {
                    "type": "rate_limit_error",
                    "message": "Token Plan usage limit reached: Upgrade your Token Plan or purchase Credits for more usage. (2056)",
                    "http_code": "429",
                },
            })
            return
        if mode == "down503":
            self._json(503, {"error": {"message": "provider unavailable", "type": "service_unavailable"}})
            return
        if mode == "timeout":
            time.sleep(3)
            self._json(200, self._completion())
            return
        if mode == "truncated":
            raw = json.dumps(self._completion()).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw) + 64))
            self.end_headers()
            self.wfile.write(raw[: len(raw) // 2])
            self.wfile.flush()
            self.close_connection = True
            return
        if mode == "reset":
            # Close the TCP connection without sending any response.
            self.close_connection = True
            return
        if mode in ("stream_partial", "stream_tool_partial"):
            if mode == "stream_partial":
                chunks = [
                    chunk({"role": "assistant", "content": ""}),
                    chunk({"content": "po"}),
                    chunk({"content": "ng"}),
                ]
            else:
                chunks = [chunk({"role": "assistant", "content": ""}), chunk({"tool_calls": [{
                    "index": 0,
                    "id": "call_fit_1",
                    "type": "function",
                    "function": {"name": "write_file", "arguments": "{\"path\":\""},
                }]})]
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Content-Length", str(sum(map(len, chunks)) + 64))
            self.end_headers()
            for item in chunks:
                self.wfile.write(item)
                self.wfile.flush()
                time.sleep(0.05)
            self.close_connection = True
            return
        if mode == "stream_ok":
            chunks = [
                chunk({"role": "assistant", "content": ""}),
                chunk({"content": "po"}),
                chunk({"content": "ng"}),
                chunk({}, finish="stop"),
                b"data: [DONE]\n\n",
            ]
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("Content-Length", str(sum(map(len, chunks))))
            self.end_headers()
            for item in chunks:
                self.wfile.write(item)
                self.wfile.flush()
            return
        self._json(200, self._completion())


def start_stub() -> tuple[ThreadingHTTPServer, threading.Thread]:
    global STUB_PORT, STUB
    # Bind to port 0 and keep the socket: there is no window where another
    # process can steal the port after allocation.
    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    STUB_PORT = int(server.server_address[1])
    STUB = f"http://127.0.0.1:{STUB_PORT}"
    server.daemon_threads = True
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server, thread


def control(**modes: str) -> None:
    req = urllib.request.Request(
        STUB + "/__control", data=json.dumps(modes).encode(), method="POST",
        headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=5) as resp:
        resp.read()


def post(body: dict, timeout: float = 15, stream: bool = False) -> dict:
    req = urllib.request.Request(
        PROXY + "/v1/chat/completions", data=json.dumps(body).encode(), method="POST",
        headers={"Authorization": "Bearer " + MASTER_KEY,
                 "Content-Type": "application/json"})
    started = time.time()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            status = resp.status
            headers = dict(resp.headers.items())
            if stream:
                data = b""
                read_error = ""
                sse_events = []
                try:
                    while True:
                        piece = resp.readline()
                        if not piece:
                            break
                        data += piece
                        if piece.startswith(b"data:"):
                            payload = piece[5:].strip()
                            if payload == b"[DONE]":
                                sse_events.append("[DONE]")
                            elif payload:
                                try:
                                    event = json.loads(payload)
                                except ValueError:
                                    sse_events.append("UNPARSED")
                                else:
                                    kind = "chunk"
                                    if event.get("error"):
                                        kind = "error"
                                    sse_events.append(kind)
                except Exception as exc:  # noqa: BLE001 - the probe records the read fault
                    read_error = type(exc).__name__
                return {"status": status, "headers": headers, "bytes": len(data),
                        "events": sse_events, "read_error": read_error,
                        "elapsed_ms": round((time.time() - started) * 1000)}
            raw = resp.read()
            try:
                decoded = json.loads(raw)
            except ValueError:
                decoded = {"non_json": raw.decode("utf-8", "replace")[:500]}
            return {"status": status, "headers": headers, "body": decoded,
                    "elapsed_ms": round((time.time() - started) * 1000)}
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        try:
            decoded = json.loads(raw)
        except ValueError:
            decoded = {"non_json": raw.decode("utf-8", "replace")[:500]}
        return {"status": exc.code, "headers": dict(exc.headers.items()), "body": decoded,
                "elapsed_ms": round((time.time() - started) * 1000)}
    except Exception as exc:  # noqa: BLE001 - connection failures are evidence too
        return {"status": 0, "error": type(exc).__name__, "message": str(exc)[:300],
                "elapsed_ms": round((time.time() - started) * 1000)}


def chat(model: str = "fit/fast", stream: bool = False) -> dict:
    body = {"model": model, "messages": [{"role": "user", "content": "ping"}]}
    if stream:
        body["stream"] = True
        body["stream_options"] = {"include_usage": True}
    return post(body, stream=stream)


def config(models: list[dict], router: dict | None = None, general: dict | None = None,
           settings: dict | None = None) -> str:
    doc = {
        "model_list": models,
        "router_settings": router or {},
        "litellm_settings": settings or {},
        "general_settings": {"master_key": "os.environ/LITELLM_MASTER_KEY", **(general or {})},
    }
    # json is valid YAML and avoids a PyYAML dependency.
    return json.dumps(doc)


def model(name: str, lane: str, underlying: str | None = None) -> dict:
    if underlying is None:
        underlying = "fit-upstream-" + lane
    return {
        "model_name": name,
        "litellm_params": {
            "model": "openai/" + underlying,
            "api_base": f"http://127.0.0.1:{STUB_PORT}/{lane}/v1",
            "api_key": "sk-stub-provider-key",
        },
    }


def wait_ready(proc: subprocess.Popen) -> None:
    deadline = time.time() + 90
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"proxy exited before readiness with status {proc.returncode}")
        try:
            with urllib.request.urlopen(PROXY + "/health/liveliness", timeout=2) as resp:
                if resp.status == 200:
                    return
        except Exception:  # noqa: BLE001 - the proxy is still starting
            pass
        time.sleep(1)
    raise RuntimeError("pinned proxy did not become ready")


class Proxy:
    def __init__(self, name: str, cfg: str, plugin_dir: pathlib.Path | None = None,
                 plugin_env: dict[str, str] | None = None,
                 output_dir: pathlib.Path | None = None) -> None:
        self.name = f"{name}-{RUN_ID}"
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-fit-")
        self.plugin_dir = plugin_dir
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.plugin_env = plugin_env or {}
        self.output_dir = output_dir
        self.proc: subprocess.Popen | None = None

    def __enter__(self) -> "Proxy":
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        if self.plugin_dir is not None:
            plugin_files = sorted(self.plugin_dir.glob("*.py"))
            if not plugin_files:
                raise FileNotFoundError(self.plugin_dir / "fit_plugin.py")
            for plugin_file in plugin_files:
                mounts += ["-v", f"{plugin_file}:/app/{plugin_file.name}:ro"]
        if self.output_dir is not None:
            mounts += ["-v", f"{self.output_dir}:/fit-out:rw"]
        environment = ["-e", "LITELLM_MASTER_KEY=" + MASTER_KEY]
        for key, value in self.plugin_env.items():
            environment += ["-e", f"{key}={value}"]
        global PROXY_PORT, PROXY
        last_error: Exception | None = None
        for attempt in range(3):
            PROXY_PORT = free_port()
            PROXY = f"http://127.0.0.1:{PROXY_PORT}"
            self.proc = subprocess.Popen([
                "docker", "run", "--rm", "--name", self.name, "--network", "host",
                *environment,
                *mounts, IMAGE,
                "--config", "/app/config.yaml", "--port", str(PROXY_PORT),
            ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True)
            try:
                wait_ready(self.proc)
            except Exception as exc:
                last_error = exc
                self.stop()
                if attempt == 2:
                    self.cleanup()
                    raise
                continue
            return self
        raise RuntimeError("proxy did not start") from last_error

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            subprocess.run(["docker", "stop", "-t", "2", self.name], check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if self.proc is not None:
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        # --rm normally removes the container; this also covers a failed start.
        subprocess.run(["docker", "rm", "-f", self.name], check=False,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def __exit__(self, *args) -> None:
        self.cleanup()

    def cleanup(self) -> None:
        self.stop()
        self.dir.cleanup()
        if self.output_dir is not None and os.environ.get("FIT_KEEP_OUTPUT") != "1":
            shutil.rmtree(self.output_dir, ignore_errors=True)

def call_count_before() -> int:
    return STATE.count()


def no_replay(before: int, label: str, *, expect: int = 1, quiet: float = 0.3,
              deadline: float = 3.0) -> None:
    """Wait until the provider call count is stable, then assert the delta.

    A fixed sleep would race a late retry; a quiet period proves the request
    chain finished without further dispatches.
    """
    stop = time.time() + deadline
    last = STATE.count()
    stable_since = time.time()
    while time.time() < stop:
        time.sleep(0.05)
        now = STATE.count()
        if now != last:
            last = now
            stable_since = time.time()
            continue
        if time.time() - stable_since >= quiet:
            break
    got = last - before
    if got != expect:
        raise AssertionError(f"{label}: provider saw {got} calls, want {expect}")


def assert_status(result: dict, want: int, label: str) -> None:
    if result.get("status") != want:
        raise AssertionError(f"{label}: status {result.get('status')} != {want}: {result}")


def go_state(**state: object) -> dict:
    req = urllib.request.Request(
        GO + "/__state", data=json.dumps(state).encode(), method="POST",
        headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=5) as resp:
        return json.loads(resp.read())


def go_decision(candidates: list[str], mode: str = "exact") -> dict:
    return go_decision_for(candidates, mode, "routine")


def go_decision_for(candidates: list[str], mode: str, task_class: str) -> dict:
    query = urllib.parse.urlencode({"candidates": ",".join(candidates), "mode": mode,
                                    "task_class": task_class})
    with urllib.request.urlopen(GO + "/v1/quota/decide?" + query, timeout=5) as resp:
        return json.loads(resp.read())


def wait_go(proc: subprocess.Popen) -> None:
    deadline = time.time() + 30
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"Go service exited before readiness with status {proc.returncode}")
        try:
            with urllib.request.urlopen(GO + "/health", timeout=1) as resp:
                if resp.status == 200:
                    return
        except Exception:  # noqa: BLE001 - service is still starting
            pass
        time.sleep(0.2)
    raise RuntimeError("Go quota state service did not become ready")


def start_go() -> tuple[subprocess.Popen, tempfile.TemporaryDirectory]:
    build = tempfile.TemporaryDirectory(prefix="litellm-fit-go-")
    binary = pathlib.Path(build.name) / "goservice"
    subprocess.run(
        ["go", "build", "-o", str(binary), "./deploy/litellm-fit/goservice"],
        cwd=REPO, check=True, capture_output=True, text=True)
    global GO_PORT, GO
    for attempt in range(5):
        GO_PORT = free_port()
        GO = f"http://127.0.0.1:{GO_PORT}"
        proc = subprocess.Popen(
            [str(binary)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True,
            env={**os.environ, "FIT_GO_ADDR": f"127.0.0.1:{GO_PORT}"})
        try:
            wait_go(proc)
        except Exception:
            proc.kill()
            proc.wait(timeout=5)
            if attempt == 4:
                build.cleanup()
                raise
            continue
        return proc, build
    raise RuntimeError("unreachable")


def stop_go(proc: subprocess.Popen, build: tempfile.TemporaryDirectory) -> None:
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
    build.cleanup()


def single_config(router: dict | None = None, general: dict | None = None,
                  settings: dict | None = None) -> str:
    return config([model("fit/fast", "a")], router, general, settings)


PLUGIN_FILE = REPO / "deploy" / "litellm-fit" / "plugin" / "fit_plugin.py"


def plugin_audit(out_dir: pathlib.Path) -> list[dict]:
    path = out_dir / "plugin-calls.jsonl"
    if not path.exists():
        return []
    text = path.read_text(encoding="utf-8")
    lines = text.splitlines()
    if text and not text.endswith("\n"):
        # The poller may be mid-append; ignore the partial last line.
        lines = lines[:-1]
    return [json.loads(line) for line in lines if line.strip()]


def plugin_env(mode: str, task_class: str = "routine") -> dict[str, str]:
    return {"FIT_GO_URL": GO, "FIT_POLICY_MODE": mode, "FIT_TASK_CLASS": task_class}


def wait_cache(out_dir: pathlib.Path, version: int | None = None,
               healthy: bool | None = None) -> None:
    path = out_dir / "cache.json"
    deadline = time.time() + 10
    while time.time() < deadline:
        try:
            cache = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            cache = {}
        if version is not None and cache.get("version") != version:
            time.sleep(0.05)
            continue
        if healthy is not None and cache.get("healthy") is not healthy:
            time.sleep(0.05)
            continue
        return
    raise AssertionError(f"plugin cache did not reach version={version} healthy={healthy}")


def run_plugin_probe(report: dict) -> None:
    router = {
        "disable_cooldowns": True,
        "num_retries": 0,
        "plugins": ["fit_plugin.plugin"],
    }
    before = call_count_before()
    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-plugin-out-"))
    control(a="ok", b="ok", c="ok")
    with Proxy("litellm-fit-plugin", single_config(router), PLUGIN_FILE.parent,
               {"FIT_GO_URL": GO, "FIT_POLICY_MODE": "exact", "FIT_TASK_CLASS": "routine"},
               out_dir):
        go_state(mode="normal", snapshot={
            "producer_epoch": "fixture-epoch-1",
            "version": 900,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 100, "weekly": 100}}],
        })
        wait_cache(out_dir, version=900)
        routable = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session"},
        })
        assert_status(routable, 200, "plugin ordinary alias")
        no_replay(before, "plugin ordinary alias")

        before = call_count_before()
        go_state(mode="normal", snapshot={
            "producer_epoch": "fixture-epoch-1",
            "version": 901,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 0, "weekly": 0}}],
        })
        wait_cache(out_dir, version=901)
        refused = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session"},
        })
        no_replay(before, "plugin empty candidates", expect=0)
        if refused.get("status") not in (400, 500):
            raise AssertionError(f"empty candidate set did not fail closed: {refused}")
        report["plugin_probe"] = {
            "import": "router_settings.plugins -> fit_plugin.plugin",
            "served": routable,
            "empty_candidate_result": refused,
            "empty_candidate_upstream_calls": 0,
            "fail_closed": True,
        }


def run_failure_matrix(report: dict) -> None:
    cases: dict[str, dict] = {}
    router = {"disable_cooldowns": True, "num_retries": 0, "timeout": 1}
    with Proxy("litellm-fit-matrix", single_config(router)):
        version = ""
        for name, mode, want in [
            ("auth_401", "auth401", 401),
            ("forbidden_403", "forbidden403", 403),
            ("rate_429", "rate429", 429),
            ("minimax_2056", "minimax2056", 429),
            ("server_503", "down503", 503),
        ]:
            control(a=mode)
            before = call_count_before()
            result = chat()
            no_replay(before, name)
            assert_status(result, want, name)
            version = result.get("headers", {}).get("x-litellm-version", version)
            cases[name] = {"mode": mode, "result": result, "upstream_calls": 1}

        control(a="timeout")
        before = call_count_before()
        result = chat()
        no_replay(before, "timeout")
        if result.get("status") not in (408, 500, 504):
            raise AssertionError(f"timeout: unexpected status {result}")
        cases["timeout"] = {"mode": "timeout", "result": result, "upstream_calls": 1}

        control(a="ok")
        before = call_count_before()
        result = chat(model="does/not-exist")
        no_replay(before, "invalid_alias", expect=0)
        assert_status(result, 400, "invalid_alias")
        cases["invalid_alias"] = {"mode": "n/a", "result": result, "upstream_calls": 0}

        control(a="truncated")
        before = call_count_before()
        result = chat()
        no_replay(before, "truncated_nonstream")
        if result.get("status") != 500 or "Connection error" not in json.dumps(result.get("body", {})):
            raise AssertionError(f"truncated non-stream did not map to provider 500: {result}")
        cases["truncated_nonstream"] = {"mode": "truncated", "result": result, "upstream_calls": 1}

        control(a="reset")
        before = call_count_before()
        result = chat()
        no_replay(before, "connection_reset")
        if result.get("status") != 500 or "Connection error" not in json.dumps(result.get("body", {})):
            raise AssertionError(f"connection reset did not map to provider 500: {result}")
        cases["connection_reset"] = {"mode": "reset", "result": result, "upstream_calls": 1}

        control(a="stream_partial", b="stream_partial")
        before = call_count_before()
        result = chat(stream=True)
        no_replay(before, "stream_partial")
        if result.get("status") != 200:
            raise AssertionError(f"stream_partial: expected a 200 stream, got {result}")
        if result.get("events") != ["chunk", "chunk", "chunk", "error", "[DONE]"]:
            raise AssertionError(f"stream_partial: unexpected SSE sequence: {result.get('events')}")
        cases["stream_partial"] = {"mode": "stream_partial", "result": result, "upstream_calls": 1}

        control(a="stream_tool_partial")
        before = call_count_before()
        result = chat(stream=True)
        no_replay(before, "stream_tool_partial")
        if result.get("status") != 200:
            raise AssertionError(f"stream_tool_partial: expected a 200 stream, got {result}")
        if result.get("events") != ["chunk", "chunk", "error", "[DONE]"]:
            raise AssertionError(f"stream_tool_partial: unexpected SSE sequence: {result.get('events')}")
        cases["stream_tool_partial"] = {"mode": "stream_tool_partial", "result": result,
                                        "upstream_calls": 1}

        control(a="ok")
        result = chat()
        assert_status(result, 200, "chat_completions")
        cases["chat_completions"] = {"mode": "ok", "result": result, "upstream_calls": 1}
        report["version"] = version
        report["failure_matrix"] = cases


def run_retry_after(report: dict) -> None:
    models = [model("fit-a", "a"), model("fit-b", "b")]
    router = {
        "disable_cooldowns": False,
        "num_retries": 0,
        "cooldown_time": 30,
        "routing_groups": [{
            "group_name": "fit",
            "models": ["fit-a", "fit-b"],
            "routing_strategy": "priority",
            "model_priorities": {"fit-a": 1, "fit-b": 2},
        }],
    }
    with Proxy("litellm-fit-retry-after", config(models, router)):
        control(a="rate429_retry_after", b="ok")
        first = chat(model="fit")
        assert_status(first, 200, "retry_after first")
        if first.get("headers", {}).get("x-litellm-attempted-fallbacks") != "1":
            raise AssertionError(f"the 429 was not followed by an automatic failover: {first}")
        lanes = [c["lane"] for c in STATE.snapshot()["calls"]]
        if lanes[-2:] != ["a", "b"]:
            raise AssertionError(f"the 429 did not fall back to b: {lanes[-2:]}")
        second = chat(model="fit")
        assert_status(second, 200, "retry_after second")
        if STATE.snapshot()["calls"][-1]["lane"] != "b":
            raise AssertionError("the failover target was not kept; the primary may be cooling down")
        report["retry_after"] = {
            "first": first,
            "second": second,
            "declared_header": "Retry-After: 1",
            "verdict": "the first response is the automatic failover answer, not the 429",
            "cooldown_observed": "a then b, then b again",
        }


def run_cooldown_auth(report: dict) -> None:
    router = {"disable_cooldowns": False, "num_retries": 0, "cooldown_time": 30}
    with Proxy("litellm-fit-cooldown", single_config(router)):
        control(a="auth401")
        first = chat()
        second = chat()
        if first.get("status") != 401:
            raise AssertionError(f"cooldown auth first: expected 401, got {first}")
        if not (second.get("status") == 429 and "cooldown" in json.dumps(second.get("body", "")).lower()):
            raise AssertionError(f"cooldown auth did not mask the 401 on the next call: {second}")
        report["cooldown_auth"] = {"first": first, "second": second,
                                   "verdict": "MASKED_AUTH_CAUSE"}


def run_cooldown_disabled(report: dict) -> None:
    router = {"disable_cooldowns": True, "num_retries": 0}
    with Proxy("litellm-fit-no-cooldown", single_config(router)):
        control(a="auth401")
        first = chat()
        second = chat()
        if first.get("status") != 401 or second.get("status") != 401:
            raise AssertionError(f"disable_cooldowns did not preserve the 401: {first} / {second}")
        report["cooldown_disabled"] = {"first": first, "second": second,
                                       "verdict": "ORIGINAL_CAUSE_PRESERVED"}


def run_config_acceptance(report: dict) -> None:
    models = [model("fit/fast", "a"), model("fit/backup", "b")]
    router = {
        "disable_cooldowns": True,
        "num_retries": 0,
        "retry_policy": {"RateLimitErrorRetries": 0, "DefaultRetries": 0},
        "allowed_fails": 0,
        "allowed_fails_policy": {"RateLimitErrorAllowedFails": 0},
        "cooldown_time": 1,
        "fallbacks": [{"fit/fast": ["fit/backup"]}],
    }
    general = {"health_check_interval": 30, "health_check_concurrency": 1}
    with Proxy("litellm-fit-config", config(models, router, general)):
        control(a="rate429", b="ok")
        result = chat()
        assert_status(result, 200, "config acceptance")
        if result.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1":
            raise AssertionError(f"configured fallback did not run: {result}")
        if result.get("headers", {}).get("x-litellm-attempted-retries") != "0":
            raise AssertionError(f"num_retries=0 was not applied: {result}")
        report["config_acceptance"] = {
            "accepted": ["disable_cooldowns", "num_retries", "retry_policy",
                         "allowed_fails", "allowed_fails_policy", "cooldown_time",
                         "fallbacks", "health_check_interval", "health_check_concurrency"],
            "not_enabled_in_production": True,
            "probe_result": result,
            "verified_behaviors": ["fallbacks", "num_retries=0"],
            "startup_only": ["disable_cooldowns", "retry_policy", "allowed_fails",
                             "allowed_fails_policy", "cooldown_time",
                             "health_check_interval", "health_check_concurrency"],
        }


def snapshot_accounts(now: datetime) -> list[dict]:
    return [
        {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 2, "windows": {"5h": 100, "weekly": 0}},
        {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 1, "windows": {"5h": 65, "weekly": 40}},
        {"deployment": "openai/fit-upstream-c", "status": "unknown", "priority": 3, "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-escape", "status": "known", "priority": 1, "windows": {"5h": 100, "weekly": 100}},
    ]


def available_accounts() -> list[dict]:
    return [
        {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-c", "status": "unknown", "priority": 3, "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-escape", "status": "known", "priority": 4, "windows": {"5h": 100, "weekly": 100}},
    ]


def run_quota_plugin_matrix(report: dict) -> None:
    models = [model("fit/pool", "a"), model("fit/pool", "b"), model("fit/pool", "c"),
              model("fit/extra", "a", "fit-upstream-extra"),
              model("fit/escape", "a", "fit-upstream-escape")]
    router = {
        "disable_cooldowns": True,
        "num_retries": 0,
        "plugins": ["fit_plugin.plugin"],
        "fallbacks": [{"fit/pool": ["fit/escape"]}],
    }
    control(a="ok", b="ok", c="ok")
    cases: dict[str, dict] = {}
    now = datetime.now(timezone.utc)

    def with_version(version: int, **overrides: object) -> dict:
        snap = {"producer_epoch": "fixture-epoch-1", "version": version,
                "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
                "reserve_fraction": 0.1, "accounts": snapshot_accounts(now)}
        snap.update(overrides)
        return snap

    def request(model_name: str = "fit/pool", session: str = "fit-session") -> dict:
        return post({
            "model": model_name,
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": session},
        })

    def checked(model_name: str, expect: int, calls: int, session: str = "fit-session") -> dict:
        before = call_count_before()
        result = request(model_name, session)
        assert_status(result, expect, model_name)
        no_replay(before, model_name, expect=calls)
        return result

    reserve_accounts = [
        {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 8, "weekly": 50}},
        {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 50, "weekly": 50}},
    ]
    reserve_candidates = ["openai/fit-upstream-b", "openai/fit-upstream-a"]
    parity: dict[str, dict] = {}
    # Seed the reference state; each proxy below publishes a newer version
    # after it is up, so container startup does not age the snapshot out.
    go_state(mode="normal", snapshot=with_version(9, reserve_fraction=0.1, accounts=reserve_accounts))
    for index, task_class in enumerate(("routine", "coding", "reasoning")):
        version = 10 + index
        reference = go_decision_for(reserve_candidates, "pool", task_class)
        expected = reference["eligible"]
        if task_class != "routine" and "openai/fit-upstream-a" in expected:
            raise AssertionError(f"Go reserve policy did not exclude a for {task_class}: {reference}")
        if task_class == "routine" and sorted(expected) != sorted(reserve_candidates):
            raise AssertionError(f"Go routine policy unexpectedly excluded a deployment: {reference}")
        # Task class is server-owned env, so each class gets its own proxy.
        task_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-quota-" + task_class + "-"))
        with Proxy("litellm-fit-quota-" + task_class, config(models, router), PLUGIN_FILE.parent,
                   plugin_env("pool", task_class), task_dir):
            # Publish after the proxy is up so the 30s freshness check is not
            # tripped by container startup time.
            go_state(mode="normal", snapshot=with_version(version, reserve_fraction=0.1, accounts=reserve_accounts))
            wait_cache(task_dir, version=version)
            audit_count = len(plugin_audit(task_dir))
            result = checked("fit/pool", 200, 1, session="fit-reserve-" + task_class)
            decision = (plugin_audit(task_dir)[audit_count:] or [{}])[-1]
            got = decision.get("eligible")
            parity[task_class] = {
                "go_eligible": expected,
                "plugin_eligible": got,
                # Pool mode leaves the order to LiteLLM, so the served base
                # varies; record only that the response was a 200.
                "served_status": result.get("status"),
                "match": got == expected and decision.get("task_class") == task_class,
            }
            if not parity[task_class]["match"]:
                raise AssertionError(f"reserve parity mismatch for {task_class}: {parity[task_class]} {decision}")

    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-quota-main-"))
    with Proxy("litellm-fit-quota-main", config(models, router), PLUGIN_FILE.parent,
               plugin_env("exact", "routine"), out_dir):
        go_state(mode="normal", snapshot=with_version(30))
        wait_cache(out_dir, version=30)
        exact = checked("fit/pool", 200, 1, session="fit-exact")
        if exact.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1":
            raise AssertionError(f"exact mode did not choose the only viable deployment: {exact}")
        reference = go_decision(["openai/fit-upstream-a", "openai/fit-upstream-b", "openai/fit-upstream-c"])
        if reference.get("selected") != "openai/fit-upstream-b":
            raise AssertionError(f"Go reference did not select b: {reference}")
        cases["worst_window_and_unknown"] = {"chosen": "b"}

        go_state(mode="normal", snapshot=with_version(300, accounts=[
            {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 0, "weekly": 0}},
            {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 0, "weekly": 0}},
            {"deployment": "openai/fit-upstream-c", "status": "unknown", "priority": 3, "windows": {"5h": 0, "weekly": 0}},
        ]))
        wait_cache(out_dir, version=300)
        failed = checked("fit/pool", 500, 0, session="fit-exhausted")
        cases["all_exhausted"] = {"reason": "no_eligible_candidate", "status": failed["status"], "upstream_calls": 0}

        go_state(mode="normal", snapshot=with_version(310, observed_at=(now - timedelta(minutes=1)).isoformat().replace("+00:00", "Z")))
        wait_cache(out_dir, version=310)
        failed = checked("fit/pool", 500, 0, session="fit-stale")
        cases["snapshot_stale"] = {"reason": "snapshot_unavailable", "status": failed["status"], "upstream_calls": 0}

        go_state(mode="corrupt", snapshot=with_version(320))
        wait_cache(out_dir, healthy=False)
        failed = checked("fit/pool", 500, 0, session="fit-corrupt")
        cases["snapshot_corrupt"] = {"reason": "snapshot_unavailable", "status": failed["status"], "upstream_calls": 0}

        go_state(mode="unavailable", snapshot=with_version(330))
        wait_cache(out_dir, healthy=False)
        failed = checked("fit/pool", 500, 0, session="fit-unavailable")
        cases["endpoint_unavailable"] = {"reason": "snapshot_unavailable", "status": failed["status"], "upstream_calls": 0}

        good = with_version(500)
        go_state(mode="normal", snapshot=good)
        wait_cache(out_dir, version=500)
        rejected = None
        try:
            go_state(mode="normal", snapshot={**good, "version": 499})
        except urllib.error.HTTPError as exc:
            rejected = exc.code
        if rejected != 409:
            raise AssertionError(f"Go producer accepted a same-epoch rollback: {rejected}")
        checked("fit/pool", 200, 1, session="fit-rollback")
        cases["producer_rollback"] = {"producer_status": rejected,
                                      "verdict": "Go rejects a same-epoch rollback; the last valid snapshot remains usable"}

        go_state(mode="normal", snapshot=with_version(600))
        wait_cache(out_dir, version=600)
        checked("fit/pool", 200, 1, session="fit-rewind-before")
        go_state(mode="rewind", snapshot=with_version(602))
        wait_cache(out_dir, healthy=False)
        rewind = checked("fit/pool", 500, 0, session="fit-rewind")
        go_state(mode="normal", snapshot=with_version(603))
        wait_cache(out_dir, version=603)
        checked("fit/pool", 200, 1, session="fit-rewind-after")
        cases["stale_rewind"] = {
            "status_while_stale": rewind["status"],
            "verdict": "a replayed older version invalidates the cache; requests fail closed until a newer version arrives",
        }

        new_epoch = {**with_version(1), "producer_epoch": "fixture-epoch-2"}
        go_state(mode="normal", snapshot=new_epoch)
        wait_cache(out_dir, version=1)
        checked("fit/pool", 200, 1, session="fit-epoch")
        cases["producer_epoch_restart"] = {
            "accepted_version": 1,
            "verdict": "a new producer epoch may restart version numbering without being read as a rollback",
        }

        go_state(mode="normal", snapshot=with_version(501, producer_epoch="fixture-epoch-2"))
        wait_cache(out_dir, version=501)
        missing = checked("fit/extra", 500, 0, session="fit-missing")
        cases["missing_from_snapshot"] = {"status": missing["status"], "upstream_calls": 0}

        go_state(mode="normal", snapshot=with_version(510, producer_epoch="fixture-epoch-2"))
        wait_cache(out_dir, version=510)
        checked("fit/pool", 200, 1, session="fit-lkg")
        go_state(mode="unavailable", snapshot=with_version(511, producer_epoch="fixture-epoch-2"))
        wait_cache(out_dir, healthy=False)
        checked("fit/pool", 500, 0, session="fit-lkg-after")
        cases["endpoint_unavailable_last_known_good"] = {
            "fresh_before_failure": True,
            "verdict": "immediate fail closed on failed refresh; last-known-good was not served",
            "upstream_calls": 0,
        }

        go_state(mode="normal", snapshot=with_version(520, producer_epoch="fixture-epoch-2", accounts=available_accounts()))
        wait_cache(out_dir, version=520)
        first = checked("fit/pool", 200, 1, session="fit-lease-1")
        second = checked("fit/pool", 200, 1, session="fit-lease-1")
        first_base = first.get("headers", {}).get("x-litellm-model-api-base", "")
        second_base = second.get("headers", {}).get("x-litellm-model-api-base", "")
        cases["same_session_candidates"] = {
            "first": first_base, "second": second_base,
            "same_deployment": first_base == second_base,
            "note": "RoutingPlugin filters candidates; native affinity is not a durable lease",
        }

        go_state(mode="normal", snapshot=with_version(530, producer_epoch="fixture-epoch-2"))
        wait_cache(out_dir, version=530)
        control(a="rate429", b="rate429", c="rate429")
        fallback = checked("fit/pool", 429, 1, session="fit-fallback")
        if "No deployments left after routing-plugin filtering" not in json.dumps(fallback):
            raise AssertionError(f"fallback did not run the quota plugin again: {fallback}")
        cases["fallback_quota_policy"] = {"upstream_calls": 1,
                                           "verdict": "plugin ran on the fallback group and failed closed; no bypass"}

        control(a="ok", b="ok", c="ok")
        before = call_count_before()
        with ThreadPoolExecutor(max_workers=8) as pool_exec:
            results = list(pool_exec.map(lambda _: request(session="fit-concurrent"), range(24)))
        no_replay(before, "concurrent", expect=24)
        if any(r.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1" for r in results):
            raise AssertionError("concurrency mixed the quota snapshot")
        if any(r.get("status") != 200 for r in results):
            raise AssertionError(f"concurrent request failed: {results}")
        cases["concurrent"] = {"requests": len(results), "all_chose": "b"}

        expected_versions: dict[int, str] = {}

        def churn() -> None:
            for index in range(20):
                version = 700 + index
                if index % 2:
                    accounts = [
                        {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 0, "weekly": 0}},
                        {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 100, "weekly": 100}},
                    ]
                    expected_versions[version] = "openai/fit-upstream-b"
                else:
                    accounts = [
                        {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 100, "weekly": 100}},
                        {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 0, "weekly": 0}},
                    ]
                    expected_versions[version] = "openai/fit-upstream-a"
                go_state(mode="normal", snapshot={
                    "producer_epoch": "fixture-epoch-2", "version": version,
                    "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
                    "reserve_fraction": 0.0, "accounts": accounts,
                })
                time.sleep(0.05)

        with ThreadPoolExecutor(max_workers=9) as pool_exec:
            writer = pool_exec.submit(churn)
            churn_results = list(pool_exec.map(lambda _: request(session="fit-churn"), range(40)))
            writer.result(timeout=10)
        if any(r.get("status") not in (200, 500) for r in churn_results):
            raise AssertionError(f"snapshot churn produced unexpected responses: {churn_results}")
        time.sleep(0.5)
        checked_decisions = [item for item in plugin_audit(out_dir) if item.get("version") in expected_versions]
        if len(checked_decisions) < 5:
            raise AssertionError("snapshot churn produced no versioned plugin decisions")
        for item in checked_decisions:
            want = expected_versions[item["version"]]
            if item.get("chosen") not in ([want], []):
                raise AssertionError(f"snapshot {item['version']} mixed fields: {item}, want {want} or fail closed")
        cases["snapshot_churn"] = {
            "published_versions": len(expected_versions),
            # Request count is fixed; observed-version count varies with timing.
            "requests": len(churn_results),
            # Timing-dependent; report only that the observed count was enough
            # to prove no mixed versions were served.
            "versioned_decisions_at_least": len(checked_decisions) >= 5,
            "only_200_or_500": all(r.get("status") in (200, 500) for r in churn_results),
            "mixed_versions": 0,
        }

        go_state(mode="normal", snapshot=with_version(800, producer_epoch="fixture-epoch-2"))
        wait_cache(out_dir, version=800)
        control(a="stream_partial", b="stream_partial", c="stream_partial")
        before = call_count_before()
        stream = post({
            "model": "fit/pool",
            "messages": [{"role": "user", "content": "ping"}],
            "stream": True,
            "stream_options": {"include_usage": True},
            "metadata": {"session_id": "fit-stream"},
        }, stream=True)
        no_replay(before, "quota partial stream")
        if stream.get("status") != 200 or "error" not in stream.get("events", []):
            raise AssertionError(f"partial stream was not surfaced as an SSE error: {stream}")
        cases["partial_stream"] = {"upstream_calls": 1}
        control(a="ok", b="ok", c="ok")

        request_marker = "f1815a24-request-immutability"
        tool_marker = "read_file"
        body = {
            "model": "fit/pool",
            "messages": [{"role": "system", "content": "keep this prompt"},
                         {"role": "user", "content": request_marker}],
            "tools": [{"type": "function", "function": {"name": tool_marker,
                        "description": "read a file", "parameters": {"type": "object"}}}],
            "metadata": {"session_id": "fit-immutable", "custom_marker": request_marker},
        }
        before = call_count_before()
        immutable = post(body)
        assert_status(immutable, 200, "request immutability")
        no_replay(before, "request immutability")
        observed = next(item for item in reversed(STATE.snapshot()["calls"]) if item.get("mode") == "ok")
        forwarded = observed["body"]
        if forwarded.get("messages") != body["messages"] or forwarded.get("tools") != body["tools"]:
            raise AssertionError(f"plugin changed the user request: {forwarded}")
        if forwarded.get("stream") is not None:
            raise AssertionError(f"plugin changed streaming mode: {forwarded}")
        cases["request_immutability"] = {"messages": True, "tools": True, "stream": True}

        audit = plugin_audit(out_dir)
        threads = sorted({round(item["initialised_at"], 3) for item in audit})
        report["quota_plugin_matrix"] = {
            "snapshot_contract": {"fields": ["producer_epoch", "version", "observed_at", "accounts", "content_hash"],
                                  "replacement": "Go publishes one immutable snapshot under a mutex",
                                  "version_monotonic_per_epoch": True,
                                  "rollback_policy": "same-epoch rollback, same-version content conflict, or a retired producer epoch invalidates the cache",
                                  "producer_invariant": "single writer per epoch; a retired epoch cannot return",
                                  "hash_owner": "the plugin recomputes a canonical hash from parsed fields; the producer content_hash is advisory",
                                  "max_age_seconds": 30,
                                  "unknown_or_stale_is_ineligible": True},
            "decision_owner": "Python plugin reads the snapshot and decides; it does not call a Go selector endpoint",
            "policy_inputs": "FIT_POLICY_MODE and FIT_TASK_CLASS are server-owned env inputs, not request metadata",
            "reserve_parity": parity,
            "go_reference": reference,
            "policy_version": "fixture quota-eligibility v1; not the Go routing.v1 selector",
            "parity_scope": "quota eligibility, priority order and reserve only; not the full Go selector",
            "exact_selection": "candidate narrowed to the Python decision",
            "eligible_pool": "not measured; pool mode returns all eligible candidates under the same policy",
            "lifecycle": {
                "cache_instances": len(threads),
                "close_registered": True,
                "reload_probe": "no public Proxy reload hook was exercised; one module import per proxy",
            },
            "cases": cases,
        }

def main() -> int:
    if subprocess.run(["docker", "image", "inspect", IMAGE],
                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode != 0:
        print(f"missing pinned image {IMAGE}; pull it first", file=sys.stderr)
        return 2
    inspected = subprocess.run(
        ["docker", "image", "inspect", IMAGE, "--format", "{{json .RepoDigests}}"],
        check=True, capture_output=True, text=True).stdout.strip()
    if DIGEST not in inspected:
        print(f"image digest mismatch: {inspected}", file=sys.stderr)
        return 2

    server, thread = start_stub()
    report = {
        "issue": "gazon1/quota-router#135",
        "image": IMAGE,
        "digest": DIGEST,
        "litellm_version": "1.110.0",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "disclaimer": "Test-only configs; no production config, credential or runtime dependency was changed.",
    }
    go_proc = None
    go_build = None
    try:
        go_proc, go_build = start_go()
    except Exception as exc:
        print(f"could not start the Go quota state service: {exc}", file=sys.stderr)
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        return 2
    try:
        run_quota_plugin_matrix(report)
        run_plugin_probe(report)
        run_failure_matrix(report)
        run_cooldown_disabled(report)
        run_cooldown_auth(report)
        run_retry_after(report)
        run_config_acceptance(report)
        report["status"] = "PASS"
    except Exception as exc:  # noqa: BLE001 - the report records the failure
        report["status"] = "FAIL"
        report["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        report["finished_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        if go_proc is not None and go_build is not None:
            stop_go(go_proc, go_build)
        REPORT.parent.mkdir(parents=True, exist_ok=True)
        REPORT.write_text(json.dumps(stable(report), indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"wrote {REPORT}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
