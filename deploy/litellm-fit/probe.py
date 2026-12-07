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


def free_ports(count: int) -> list[int]:
    sockets = []
    try:
        for _ in range(count):
            probe = socket.socket()
            probe.bind(("127.0.0.1", 0))
            sockets.append(probe)
        return [int(probe.getsockname()[1]) for probe in sockets]
    finally:
        for probe in sockets:
            probe.close()


PROXY_PORT, STUB_PORT, GO_PORT = free_ports(3)
PROXY = f"http://127.0.0.1:{PROXY_PORT}"
STUB = f"http://127.0.0.1:{STUB_PORT}"
GO = f"http://127.0.0.1:{GO_PORT}"
REPO = pathlib.Path(__file__).resolve().parents[2]
REPORT = REPO / "docs" / "fixtures" / "litellm-fit" / "probe-report.json"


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
    server = ThreadingHTTPServer(("127.0.0.1", STUB_PORT), Handler)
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
    def __init__(self, name: str, cfg: str, plugin: str | None = None,
                 plugin_dir: pathlib.Path | None = None) -> None:
        self.name = f"{name}-{RUN_ID}"
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-fit-")
        self.plugin_dir = plugin_dir
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.plugin = pathlib.Path(self.dir.name) / "fit_plugin.py"
        if plugin is not None:
            self.plugin.write_text(plugin, encoding="utf-8")
        self.proc: subprocess.Popen | None = None

    def __enter__(self) -> "Proxy":
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        if self.plugin.exists():
            mounts += ["-v", f"{self.plugin}:/app/fit_plugin.py:ro"]
        if self.plugin_dir is not None:
            mounts += ["-v", f"{self.plugin_dir}:/fit-out:rw"]
        self.proc = subprocess.Popen([
            "docker", "run", "--rm", "--name", self.name, "--network", "host",
            "-e", "LITELLM_MASTER_KEY=" + MASTER_KEY,
            *mounts, IMAGE,
            "--config", "/app/config.yaml", "--port", str(PROXY_PORT),
        ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True)
        try:
            wait_ready(self.proc)
        except Exception:
            self.cleanup()
            raise
        return self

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
        if self.plugin_dir is not None:
            shutil.rmtree(self.plugin_dir, ignore_errors=True)

def call_count_before() -> int:
    return STATE.count()


def no_replay(before: int, label: str, *, expect: int = 1) -> None:
    time.sleep(0.2)
    got = STATE.count() - before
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
    proc = subprocess.Popen([str(binary)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True,
                            env={**os.environ, "FIT_GO_ADDR": f"127.0.0.1:{GO_PORT}"})
    try:
        wait_go(proc)
    except Exception:
        proc.kill()
        proc.wait(timeout=5)
        build.cleanup()
        raise
    return proc, build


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


PLUGIN_SOURCE = '''from litellm.types.router import RoutingContext
import atexit
import json
import threading
import time
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

MAX_AGE = 30

def parse_snapshot(raw):
    version = raw.get("version")
    if not isinstance(version, int) or isinstance(version, bool) or version <= 0:
        raise ValueError("version")
    observed = datetime.fromisoformat(str(raw.get("observed_at", "")).replace("Z", "+00:00"))
    reserve_fraction = raw.get("reserve_fraction", 0.0)
    if not isinstance(reserve_fraction, (int, float)) or isinstance(reserve_fraction, bool) or reserve_fraction < 0 or reserve_fraction > 1:
        raise ValueError("reserve_fraction")
    accounts = raw.get("accounts")
    if not isinstance(accounts, list):
        raise ValueError("accounts")
    seen = set()
    checked = []
    for account in accounts:
        if not isinstance(account, dict):
            raise ValueError("account")
        deployment = account.get("deployment")
        if not isinstance(deployment, str) or not deployment or deployment in seen:
            raise ValueError("deployment")
        seen.add(deployment)
        status = account.get("status")
        if status not in ("known", "unknown"):
            raise ValueError("status")
        priority = account.get("priority", 0)
        if not isinstance(priority, int) or isinstance(priority, bool) or priority < 0:
            raise ValueError("priority")
        windows = account.get("windows")
        if not isinstance(windows, dict):
            raise ValueError("windows")
        values = {}
        for name in ("5h", "weekly"):
            value = windows.get(name)
            if not isinstance(value, (int, float)) or isinstance(value, bool) or value < 0 or value > 100:
                raise ValueError("window")
            values[name] = float(value)
        checked.append({"deployment": deployment, "status": status, "priority": priority, "windows": values})
    return {"version": version, "observed_at": observed, "reserve_fraction": float(reserve_fraction), "accounts": checked}

class SnapshotCache:
    def __init__(self, url, cache_path, audit_path):
        self.url = url
        self.cache_path = Path(cache_path)
        self.audit_path = Path(audit_path)
        self.lock = threading.Lock()
        self.snapshot = None
        self.audit = []
        self.stopping = False
        self.healthy = False
        try:
            self.snapshot = self.fetch()
        except Exception:
            self.snapshot = None
        self.thread = threading.Thread(target=self.loop, daemon=True)
        self.thread.start()

    def fetch(self):
        with urllib.request.urlopen(self.url, timeout=1) as response:
            return parse_snapshot(json.loads(response.read()))

    def loop(self):
        while not self.stopping:
            try:
                candidate = self.fetch()
                with self.lock:
                    if self.snapshot is None or candidate["version"] > self.snapshot["version"]:
                        self.snapshot = candidate
                    self.healthy = True
                    self.cache_path.write_text(json.dumps({"version": candidate["version"], "healthy": True}), encoding="utf-8")
            except Exception:
                with self.lock:
                    self.healthy = False
                    self.snapshot = None
                    self.cache_path.write_text(json.dumps({"healthy": False}), encoding="utf-8")
            with self.lock:
                pending, self.audit = self.audit, []
            if pending:
                with self.audit_path.open("a", encoding="utf-8") as handle:
                    for record in pending:
                        handle.write(json.dumps(record) + "\\n")
            time.sleep(0.2)

    def current(self):
        with self.lock:
            return self.snapshot if self.healthy else None

    def remember(self, record):
        with self.lock:
            self.audit.append(record)

    def close(self):
        self.stopping = True
        self.thread.join(timeout=2)

class FitPlugin:
    cache = SnapshotCache("__GO__/v1/quota/snapshot", "/fit-out/cache.json", "/fit-out/plugin-calls.jsonl")

    def __init__(self):
        self.initialised_at = time.time()

    @staticmethod
    def eligible(snapshot, candidates, task_class):
        now = datetime.now(timezone.utc)
        age = (now - snapshot["observed_at"]).total_seconds()
        if age < -60 or age > MAX_AGE:
            return []
        by_id = {a["deployment"]: a for a in snapshot["accounts"]}
        out = []
        reserve = snapshot["reserve_fraction"] if task_class in ("coding", "reasoning") else 0.0
        for deployment in sorted(candidates, key=lambda name: (by_id.get(name, {}).get("priority", 10**9), name)):
            account = by_id.get(deployment)
            if not account or account["status"] != "known":
                continue
            if any(value <= 0 for value in account["windows"].values()):
                continue
            if reserve > 0 and any(0 < value <= 100 * reserve for value in account["windows"].values()):
                continue
            out.append(deployment)
        return out

    async def run(self, context: RoutingContext) -> RoutingContext:
        metadata = dict(context.metadata)
        request = metadata.get("quota_request", "exact")
        task_class = metadata.get("task_class", "routine")
        snapshot = self.cache.current()
        candidates = list(context.candidate_models)
        if snapshot is None:
            eligible = []
            version = 0
        else:
            eligible = self.eligible(snapshot, candidates, task_class)
            version = snapshot["version"]
        chosen = eligible[:1] if request == "exact" else eligible
        self.cache.remember({"version": version, "request": request, "task_class": task_class,
                             "candidates": candidates, "eligible": eligible, "chosen": chosen,
                             "initialised_at": self.initialised_at})
        context.candidate_models = chosen
        return context

plugin = FitPlugin()
atexit.register(plugin.cache.close)
Path("/fit-out/init.jsonl").open("a", encoding="utf-8").write(json.dumps({"pid": __import__("os").getpid()}) + "\\n")
'''


def plugin_source() -> str:
    return PLUGIN_SOURCE.replace("__GO__", GO)


def run_plugin_probe(report: dict) -> None:
    router = {
        "disable_cooldowns": True,
        "num_retries": 0,
        "plugins": ["fit_plugin.plugin"],
        "optional_pre_call_checks": ["session_affinity"],
    }
    before = call_count_before()
    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-plugin-out-"))
    control(a="ok", b="ok", c="ok")
    with Proxy("litellm-fit-plugin", single_config(router), plugin_source(), out_dir):
        go_state(mode="normal", snapshot={
            "version": 900,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 100, "weekly": 100}}],
        })
        time.sleep(0.5)
        routable = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session"},
        })
        assert_status(routable, 200, "plugin ordinary alias")
        no_replay(before, "plugin ordinary alias")

        before = call_count_before()
        go_state(mode="normal", snapshot={
            "version": 901,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 0, "weekly": 0}}],
        })
        time.sleep(0.5)
        refused = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session", "quota_request": "pool"},
        })
        no_replay(before, "plugin empty candidates", expect=0)
        if refused.get("status") not in (400, 500):
            raise AssertionError(f"empty candidate set did not fail closed: {refused}")
        calls = [json.loads(line) for line in
                 (out_dir / "plugin-calls.jsonl").read_text(encoding="utf-8").splitlines() if line.strip()]
        if len(calls) < 2:
            raise AssertionError(f"plugin calls were not recorded: {calls}")
        report["plugin_probe"] = {
            "import": "router_settings.plugins -> fit_plugin.plugin",
            "served": routable,
            "calls": calls,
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
        "optional_pre_call_checks": ["session_affinity"],
        "fallbacks": [{"fit/pool": ["fit/escape"]}],
    }
    control(a="ok", b="ok", c="ok")
    cases: dict[str, dict] = {}
    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-quota-out-"))
    with Proxy("litellm-fit-quota-policy", config(models, router), plugin_source(), out_dir):
        def wait_cache(version: int | None = None, healthy: bool | None = None) -> None:
            path = out_dir / "cache.json"
            deadline = time.time() + 5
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

        now = datetime.now(timezone.utc)
        observed_at = now.isoformat().replace("+00:00", "Z")

        def with_version(version: int, **overrides: object) -> dict:
            snap = {"version": version, "observed_at": observed_at,
                    "reserve_fraction": 0.1, "accounts": snapshot_accounts(now)}
            snap.update(overrides)
            return snap

        fresh = with_version(7)
        go_state(mode="normal", snapshot=fresh)
        wait_cache(version=7)

        reserve_accounts = [
            {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 8, "weekly": 50}},
            {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 50, "weekly": 50}},
        ]
        go_state(mode="normal", snapshot=with_version(10, reserve_fraction=0.1, accounts=reserve_accounts))
        wait_cache(version=10)
        reserve_candidates = ["openai/fit-upstream-b", "openai/fit-upstream-a"]
        parity = {}
        for task_class in ("routine", "coding", "reasoning"):
            reference_reserve = go_decision_for(reserve_candidates, "pool", task_class)
            parity[task_class] = {"go_eligible": reference_reserve["eligible"]}
            expected = reference_reserve["eligible"]
            if task_class != "routine" and "openai/fit-upstream-a" in expected:
                raise AssertionError(f"Go reserve policy did not exclude a for {task_class}: {reference_reserve}")
            if task_class == "routine" and sorted(expected) != sorted(reserve_candidates):
                raise AssertionError(f"Go routine policy unexpectedly excluded a deployment: {reference_reserve}")

        def ask(name: str, *, quota_request: str = "exact", model_name: str = "fit/pool",
                before: int | None = None, expect: int = 200, calls: int | None = None,
                task_class: str = "routine", extra: dict | None = None) -> dict:
            metadata = {"session_id": "fit-" + name, "quota_request": quota_request,
                        "task_class": task_class}
            if extra:
                metadata.update(extra)
            result = post({
                "model": model_name,
                "messages": [{"role": "user", "content": "ping"}],
                "metadata": metadata,
            })
            if before is not None:
                assert_status(result, expect, name)
                want = calls if calls is not None else (1 if expect == 200 else 0)
                no_replay(before, name, expect=want)
            return result

        for task_class in ("routine", "coding", "reasoning"):
            before = call_count_before()
            result = ask("reserve-" + task_class, quota_request="pool", task_class=task_class, before=before)
            assert_status(result, 200, "reserve " + task_class)
            chosen = result.get("headers", {}).get("x-litellm-model-api-base", "")
            allowed = parity[task_class]["go_eligible"]
            if task_class == "routine" and chosen not in (f"http://127.0.0.1:{STUB_PORT}/a/v1", f"http://127.0.0.1:{STUB_PORT}/b/v1"):
                raise AssertionError(f"routine request did not preserve both eligible deployments: {result}")
            if task_class != "routine" and chosen != f"http://127.0.0.1:{STUB_PORT}/b/v1":
                raise AssertionError(f"{task_class} request bypassed reserve: {result}")
            parity[task_class]["plugin_served"] = chosen
            audit = [json.loads(line) for line in
                     (out_dir / "plugin-calls.jsonl").read_text(encoding="utf-8").splitlines() if line.strip()]
            plugin_decision = next(item for item in reversed(audit)
                                   if item.get("task_class") == task_class and item.get("request") == "pool")
            parity[task_class]["plugin_eligible"] = plugin_decision["eligible"]
            parity[task_class]["match"] = plugin_decision["eligible"] == allowed
            if not parity[task_class]["match"]:
                raise AssertionError(f"reserve parity mismatch for {task_class}: {parity[task_class]}")

        fresh = with_version(30)
        go_state(mode="normal", snapshot=fresh)
        wait_cache(version=30)

        before = call_count_before()
        exact = ask("exact", before=before)
        assert_status(exact, 200, "exact selection")
        if exact.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1":
            raise AssertionError(f"exact mode did not choose the only viable deployment: {exact}")
        reference = go_decision(["openai/fit-upstream-a", "openai/fit-upstream-b", "openai/fit-upstream-c"])
        if reference.get("selected") != "openai/fit-upstream-b":
            raise AssertionError(f"Go reference did not select b: {reference}")
        cases["worst_window_and_unknown"] = {"result": exact, "chosen": "b"}

        before = call_count_before()
        pool = ask("pool", quota_request="pool", before=before)
        assert_status(pool, 200, "eligible pool")
        candidates = json.loads(json.dumps(pool.get("headers", {})))["x-litellm-model-api-base"]
        if candidates not in (f"http://127.0.0.1:{STUB_PORT}/a/v1", f"http://127.0.0.1:{STUB_PORT}/b/v1"):
            raise AssertionError(f"pool mode chose an ineligible deployment: {pool}")
        cases["eligible_pool"] = {"result": pool, "chosen": candidates.rsplit("/", 2)[-2]}

        for name, state, reason in [
            ("all_exhausted", {"mode": "normal", "snapshot": {
                "version": 8, "observed_at": fresh["observed_at"], "reserve_fraction": 0.1,
                "accounts": [
                    {"deployment": "openai/fit-upstream-a", "status": "known", "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-b", "status": "known", "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-c", "status": "unknown", "windows": {"5h": 0, "weekly": 0}},
                ]}}, "no_eligible_candidate"),
            ("snapshot_stale", {"mode": "normal", "snapshot": {
                "version": 9, "observed_at": (now - timedelta(minutes=1)).isoformat().replace("+00:00", "Z"),
                "reserve_fraction": 0.1,
                "accounts": snapshot_accounts(now)}}, "snapshot_unavailable"),
            ("snapshot_corrupt", {"mode": "corrupt", "snapshot": fresh}, "snapshot_unavailable"),
            ("endpoint_unavailable", {"mode": "unavailable", "snapshot": fresh}, "snapshot_unavailable"),
        ]:
            next_version = 300 + len(cases) * 10
            snap = with_version(next_version)
            if name == "all_exhausted":
                snap["accounts"] = [
                    {"deployment": "openai/fit-upstream-a", "status": "known", "priority": 1, "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-b", "status": "known", "priority": 2, "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-c", "status": "unknown", "priority": 3, "windows": {"5h": 0, "weekly": 0}},
                ]
            elif name == "snapshot_stale":
                snap["observed_at"] = (now - timedelta(minutes=1)).isoformat().replace("+00:00", "Z")
            state = {"mode": state["mode"], "snapshot": snap}
            go_state(**state)
            if name in ("snapshot_corrupt", "endpoint_unavailable"):
                wait_cache(healthy=False)
            else:
                wait_cache(version=state["snapshot"]["version"])
            before = call_count_before()
            result = ask(name, before=before, expect=500)
            if result.get("status") not in (400, 500) or STATE.count() != before:
                raise AssertionError(f"{name} did not fail closed: {result}")
            cases[name] = {"result": result, "reason": reason, "upstream_calls": STATE.count() - before}

        fresh = with_version(500)
        go_state(mode="normal", snapshot=fresh)
        wait_cache(version=500)
        before = call_count_before()
        result = ask("missing_from_snapshot", model_name="fit/extra", before=before, expect=500)
        if result.get("status") not in (400, 500):
            raise AssertionError(f"an unaccounted deployment was routable: {result}")
        cases["missing_from_snapshot"] = {"result": result, "upstream_calls": STATE.count() - before}

        go_state(mode="normal", snapshot=with_version(510))
        wait_cache(version=510)
        before = call_count_before()
        lkg_ok = ask("endpoint_last_known_good", before=before)
        assert_status(lkg_ok, 200, "snapshot before endpoint outage")
        go_state(mode="unavailable", snapshot=with_version(511))
        wait_cache(healthy=False)
        before = call_count_before()
        lkg_refused = ask("endpoint_last_known_good_after_failure", before=before, expect=500)
        cases["endpoint_unavailable_last_known_good"] = {
            "result": lkg_refused,
            "fresh_before_failure": True,
            "verdict": "immediate fail closed on failed refresh; last-known-good was not served",
            "upstream_calls": STATE.count() - before,
        }

        go_state(mode="normal", snapshot=with_version(512))
        wait_cache(version=512)

        go_state(mode="normal", snapshot=with_version(520, accounts=available_accounts()))
        wait_cache(version=520)
        first = ask("lease-1", quota_request="pool")
        second = ask("lease-1", quota_request="pool")
        first_base = first.get("headers", {}).get("x-litellm-model-api-base", "")
        second_base = second.get("headers", {}).get("x-litellm-model-api-base", "")
        cases["same_session_candidates"] = {
            "first": first_base, "second": second_base,
            "same_deployment": first_base == second_base,
        }

        go_state(mode="normal", snapshot=with_version(530))
        wait_cache(version=530)
        control(a="rate429", b="rate429", c="rate429")
        before = call_count_before()
        fallback = ask("fallback", quota_request="exact", before=before, expect=429, calls=1)
        chosen = fallback.get("headers", {}).get("x-litellm-model-api-base", "")
        if "No deployments left after routing-plugin filtering" not in json.dumps(fallback):
            raise AssertionError(f"fallback did not run the quota plugin again: {fallback}")
        cases["fallback_quota_policy"] = {
            "result": fallback,
            "chosen": chosen,
            "upstream_calls": 1,
            "verdict": "plugin ran on the fallback group and failed closed; no bypass",
        }

        control(a="ok", b="ok", c="ok")

        with ThreadPoolExecutor(max_workers=8) as pool_exec:
            results = list(pool_exec.map(lambda _: ask("concurrent"), range(24)))
        if any(r.get("status") != 200 for r in results):
            raise AssertionError(f"concurrent exact selection was not stable: {results}")
        if any(r.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1" for r in results):
            raise AssertionError("concurrency mixed the quota snapshot")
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
                    "version": version,
                    "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
                    "reserve_fraction": 0.0,
                    "accounts": accounts,
                })
                time.sleep(0.05)

        with ThreadPoolExecutor(max_workers=9) as pool_exec:
            writer = pool_exec.submit(churn)
            churn_results = list(pool_exec.map(lambda _: ask("churn", quota_request="pool"), range(40)))
            writer.result(timeout=10)
        if any(r.get("status") not in (200, 500) for r in churn_results):
            raise AssertionError(f"snapshot churn produced unexpected responses: {churn_results}")
        time.sleep(0.5)
        audit = [json.loads(line) for line in
                 (out_dir / "plugin-calls.jsonl").read_text(encoding="utf-8").splitlines() if line.strip()]
        checked = [item for item in audit if item.get("version") in expected_versions]
        if len(checked) < 5:
            raise AssertionError("snapshot churn produced no versioned plugin decisions")
        for item in checked:
            want = expected_versions[item["version"]]
            if item.get("chosen") not in ([want], []):
                raise AssertionError(f"snapshot {item['version']} mixed fields: {item}, want {want} or fail closed")
        cases["snapshot_churn"] = {
            "published_versions": len(expected_versions),
            "observed_versions": len({item["version"] for item in checked}),
            "requests": len(churn_results),
            "versioned_decisions": len(checked),
            "fail_closed_requests": sum(1 for r in churn_results if r.get("status") == 500),
            "mixed_versions": 0,
        }

        go_state(mode="normal", snapshot=with_version(800))
        wait_cache(version=800)
        control(a="stream_partial", b="stream_partial", c="stream_partial")
        before = call_count_before()
        stream = post({
            "model": "fit/pool",
            "messages": [{"role": "user", "content": "ping"}],
            "stream": True,
            "stream_options": {"include_usage": True},
            "metadata": {"session_id": "fit-stream", "quota_request": "exact"},
        }, stream=True)
        no_replay(before, "quota partial stream")
        if stream.get("status") != 200 or "error" not in stream.get("events", []):
            raise AssertionError(f"partial stream was not surfaced as an SSE error: {stream}")
        cases["partial_stream"] = {"result": stream, "upstream_calls": 1}
        control(a="ok", b="ok", c="ok")

        request_marker = "f1815a24-request-immutability"
        tool_marker = "read_file"
        body = {
            "model": "fit/pool",
            "messages": [{"role": "system", "content": "keep this prompt"},
                         {"role": "user", "content": request_marker}],
            "tools": [{"type": "function", "function": {"name": tool_marker,
                        "description": "read a file", "parameters": {"type": "object"}}}],
            "metadata": {"session_id": "fit-immutable", "quota_request": "exact",
                         "task_class": "routine", "custom_marker": request_marker},
        }
        before = call_count_before()
        immutable = post(body)
        assert_status(immutable, 200, "request immutability")
        no_replay(before, "request immutability")
        observed = next(item for item in reversed(STATE.snapshot()["calls"])
                        if item.get("mode") == "ok")
        forwarded = observed["body"]
        if forwarded.get("messages") != body["messages"] or forwarded.get("tools") != body["tools"]:
            raise AssertionError(f"plugin changed the user request: {forwarded}")
        if forwarded.get("stream") is not None:
            raise AssertionError(f"plugin changed streaming mode: {forwarded}")
        cases["request_immutability"] = {
            "messages": True,
            "tools": True,
            "stream": True,
            "metadata": "not forwarded by the pinned provider adapter; metadata read was copy-only in the plugin",
        }

        starts = (out_dir / "init.jsonl").read_text(encoding="utf-8").splitlines()
        audit = [json.loads(line) for line in
                 (out_dir / "plugin-calls.jsonl").read_text(encoding="utf-8").splitlines() if line.strip()]
        threads = sorted({round(item["initialised_at"], 3) for item in audit})
        report["quota_plugin_matrix"] = {
            "snapshot_contract": {"fields": ["version", "observed_at", "accounts"],
                                  "replacement": "Go publishes one immutable snapshot under a mutex",
                                  "version_monotonic": True, "max_age_seconds": 30,
                                  "unknown_or_stale_is_ineligible": True},
            "decision_owner": "Python plugin reads the snapshot and decides; it does not call a Go selector endpoint",
            "reserve_parity": parity,
            "go_reference": reference,
            "parity": "plugin and Go reference both select b on the same snapshot",
            "exact_selection": "candidate narrowed to the Python decision",
            "eligible_pool": "candidates narrowed to all Python-eligible deployments",
            "lifecycle": {
                "module_imports": len(starts),
                "cache_instances": len(threads),
                "close_registered": True,
                "reload_duplicate_threads": len(threads) > 1,
                "reload_probe": "single module import in this process; no public Proxy reload hook was exercised",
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
        report["stub_calls"] = STATE.calls
        if go_proc is not None and go_build is not None:
            stop_go(go_proc, go_build)
        REPORT.parent.mkdir(parents=True, exist_ok=True)
        REPORT.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"wrote {REPORT}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
