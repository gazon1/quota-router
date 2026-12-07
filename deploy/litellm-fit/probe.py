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
import pathlib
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
PROXY_PORT = 13290
STUB_PORT = 18990
GO_PORT = 18991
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
                               "stream": bool(body.get("stream"))})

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


def wait_ready() -> None:
    deadline = time.time() + 90
    while time.time() < deadline:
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
        self.name = name
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-fit-")
        self.plugin_dir = plugin_dir
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.plugin = pathlib.Path(self.dir.name) / "fit_plugin.py"
        if plugin is not None:
            self.plugin.write_text(plugin, encoding="utf-8")
        self.proc: subprocess.Popen | None = None

    def __enter__(self) -> "Proxy":
        subprocess.run(["docker", "rm", "-f", self.name], check=False,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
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
        ], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
        try:
            wait_ready()
        except Exception:
            self.stop()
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

    def __exit__(self, *args) -> None:
        self.stop()
        self.dir.cleanup()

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
    query = urllib.parse.urlencode({"candidates": ",".join(candidates), "mode": mode})
    with urllib.request.urlopen(GO + "/v1/quota/decide?" + query, timeout=5) as resp:
        return json.loads(resp.read())


def wait_go() -> None:
    deadline = time.time() + 30
    while time.time() < deadline:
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
    proc = subprocess.Popen([str(binary)], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    try:
        wait_go()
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
import json
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

def log(record):
    tolerated = []
    path = Path("/fit-out/plugin-calls.jsonl")
    if path.exists():
        try:
            tolerated = json.loads(path.read_text(encoding="utf-8"))
        except (ValueError, FileNotFoundError):
            tolerated = []
    tolerated.append(record)
    path.write_text(json.dumps(tolerated), encoding="utf-8")

class FitPlugin:
    max_age_seconds = 5

    @staticmethod
    def read():
        with urllib.request.urlopen("http://127.0.0.1:18991/v1/quota/snapshot", timeout=1) as response:
            return json.loads(response.read())

    @staticmethod
    def eligible(snapshot, candidates):
        accounts = snapshot.get("accounts")
        if not isinstance(accounts, list) or not candidates:
            return []
        observed = datetime.fromisoformat(str(snapshot.get("observed_at", "")).replace("Z", "+00:00"))
        now = datetime.now(timezone.utc)
        age = (now - observed).total_seconds()
        if age < -60 or age > FitPlugin.max_age_seconds:
            return []
        by_id = {a.get("deployment"): a for a in accounts if isinstance(a, dict)}
        out = []
        for candidate in candidates:
            account = by_id.get(candidate)
            if not account or account.get("status") != "known":
                continue
            windows = account.get("windows") or {}
            values = [windows.get("5h"), windows.get("weekly")]
            if any(not isinstance(v, (int, float)) or isinstance(v, bool) or v <= 0 for v in values):
                continue
            out.append(candidate)
        return out

    async def run(self, context: RoutingContext) -> RoutingContext:
        metadata = context.metadata
        record = {
            "candidates": list(context.candidate_models),
            "session_id": metadata.get("session_id") if isinstance(metadata, dict) else None,
        }
        request = metadata.get("quota_request", "exact") if isinstance(metadata, dict) else "exact"
        candidates = list(context.candidate_models)
        try:
            snapshot = self.read()
            eligible = self.eligible(snapshot, candidates)
            record["snapshot_version"] = snapshot.get("version")
        except Exception as exc:
            eligible = []
            record["failure"] = type(exc).__name__
        context.metadata["quota_fit"] = record
        log(record)
        if not eligible:
            context.candidate_models = []
        elif request == "exact":
            context.candidate_models = eligible[:1]
        else:
            context.candidate_models = eligible
        return context

plugin = FitPlugin()
'''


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
    with Proxy("litellm-fit-plugin", single_config(router), PLUGIN_SOURCE, out_dir):
        go_state(mode="normal", snapshot={
            "version": 42,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 100, "weekly": 100}}],
        })
        routable = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session"},
        })
        assert_status(routable, 200, "plugin ordinary alias")
        no_replay(before, "plugin ordinary alias")

        before = call_count_before()
        go_state(mode="normal", snapshot={
            "version": 43,
            "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
            "accounts": [{"deployment": "openai/fit-upstream-a", "status": "known",
                          "windows": {"5h": 0, "weekly": 0}}],
        })
        refused = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session", "quota_request": "pool"},
        })
        no_replay(before, "plugin empty candidates", expect=0)
        if refused.get("status") not in (400, 500):
            raise AssertionError(f"empty candidate set did not fail closed: {refused}")
        calls = json.loads((out_dir / "plugin-calls.jsonl").read_text(encoding="utf-8"))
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
        if result.get("status") == 200 and "read_error" not in result:
            raise AssertionError(f"truncated non-stream was reported as success: {result}")
        cases["truncated_nonstream"] = {"mode": "truncated", "result": result, "upstream_calls": 1}

        control(a="stream_partial", b="stream_partial")
        before = call_count_before()
        result = chat(stream=True)
        no_replay(before, "stream_partial")
        if result.get("status") != 200:
            raise AssertionError(f"stream_partial: expected a 200 stream, got {result}")
        if result.get("bytes", 0) == 0 and not result.get("read_error"):
            raise AssertionError(f"stream_partial: neither bytes nor a read error: {result}")
        cases["stream_partial"] = {"mode": "stream_partial", "result": result, "upstream_calls": 1}

        control(a="stream_tool_partial")
        before = call_count_before()
        result = chat(stream=True)
        no_replay(before, "stream_tool_partial")
        if result.get("status") != 200:
            raise AssertionError(f"stream_tool_partial: expected a 200 stream, got {result}")
        if result.get("bytes", 0) == 0 and not result.get("read_error"):
            raise AssertionError(f"stream_tool_partial: neither bytes nor a read error: {result}")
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
        result = chat()
        assert_status(result, 200, "config acceptance")
        report["config_acceptance"] = {
            "accepted": ["disable_cooldowns", "num_retries", "retry_policy",
                         "allowed_fails", "allowed_fails_policy", "cooldown_time",
                         "fallbacks", "health_check_interval", "health_check_concurrency"],
            "not_enabled_in_production": True,
            "probe_result": result,
        }


def snapshot_accounts(now: datetime) -> list[dict]:
    return [
        {"deployment": "openai/fit-upstream-a", "status": "known", "windows": {"5h": 100, "weekly": 0}},
        {"deployment": "openai/fit-upstream-b", "status": "known", "windows": {"5h": 65, "weekly": 40}},
        {"deployment": "openai/fit-upstream-c", "status": "unknown", "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-escape", "status": "known", "windows": {"5h": 100, "weekly": 100}},
    ]


def available_accounts() -> list[dict]:
    return [
        {"deployment": "openai/fit-upstream-a", "status": "known", "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-b", "status": "known", "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-c", "status": "unknown", "windows": {"5h": 100, "weekly": 100}},
        {"deployment": "openai/fit-upstream-escape", "status": "known", "windows": {"5h": 100, "weekly": 100}},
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
    with Proxy("litellm-fit-quota-policy", config(models, router), PLUGIN_SOURCE, out_dir):
        now = datetime.now(timezone.utc)
        fresh = {"version": 7, "observed_at": now.isoformat().replace("+00:00", "Z"),
                 "accounts": snapshot_accounts(now)}
        go_state(mode="normal", snapshot=fresh)
        reference = go_decision(["openai/fit-upstream-a", "openai/fit-upstream-b", "openai/fit-upstream-c"])

        def ask(name: str, *, quota_request: str = "exact", model_name: str = "fit/pool",
                before: int | None = None, expect: int = 200, calls: int | None = None) -> dict:
            result = post({
                "model": model_name,
                "messages": [{"role": "user", "content": "ping"}],
                "metadata": {"session_id": "fit-" + name, "quota_request": quota_request},
            })
            if before is not None:
                assert_status(result, expect, name)
                want = calls if calls is not None else (1 if expect == 200 else 0)
                no_replay(before, name, expect=want)
            return result

        before = call_count_before()
        exact = ask("exact", before=before)
        assert_status(exact, 200, "exact selection")
        if exact.get("headers", {}).get("x-litellm-model-api-base") != f"http://127.0.0.1:{STUB_PORT}/b/v1":
            raise AssertionError(f"exact mode did not choose the only viable deployment: {exact}")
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
                "version": 8, "observed_at": fresh["observed_at"],
                "accounts": [
                    {"deployment": "openai/fit-upstream-a", "status": "known", "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-b", "status": "known", "windows": {"5h": 0, "weekly": 0}},
                    {"deployment": "openai/fit-upstream-c", "status": "unknown", "windows": {"5h": 0, "weekly": 0}},
                ]}}, "no_eligible_candidate"),
            ("snapshot_stale", {"mode": "normal", "snapshot": {
                "version": 9, "observed_at": (now - timedelta(minutes=1)).isoformat().replace("+00:00", "Z"),
                "accounts": snapshot_accounts(now)}}, "snapshot_unavailable"),
            ("snapshot_corrupt", {"mode": "corrupt", "snapshot": fresh}, "snapshot_unavailable"),
            ("endpoint_unavailable", {"mode": "unavailable", "snapshot": fresh}, "snapshot_unavailable"),
        ]:
            go_state(**state)
            before = call_count_before()
            result = ask(name, before=before, expect=500)
            if result.get("status") not in (400, 500) or STATE.count() != before:
                raise AssertionError(f"{name} did not fail closed: {result}")
            cases[name] = {"result": result, "reason": reason, "upstream_calls": STATE.count() - before}

        go_state(mode="normal", snapshot=fresh)
        before = call_count_before()
        result = ask("missing_from_snapshot", model_name="fit/extra", before=before, expect=500)
        if result.get("status") not in (400, 500):
            raise AssertionError(f"an unaccounted deployment was routable: {result}")
        cases["missing_from_snapshot"] = {"result": result, "upstream_calls": STATE.count() - before}

        go_state(mode="normal", snapshot={"version": 11, "observed_at": fresh["observed_at"],
                                           "accounts": available_accounts()})
        first = ask("lease-1", quota_request="pool")
        second = ask("lease-1", quota_request="pool")
        first_base = first.get("headers", {}).get("x-litellm-model-api-base", "")
        second_base = second.get("headers", {}).get("x-litellm-model-api-base", "")
        cases["same_session_candidates"] = {
            "first": first_base, "second": second_base,
            "same_deployment": first_base == second_base,
        }

        go_state(mode="normal", snapshot={"version": 12, "observed_at": fresh["observed_at"],
                                           "accounts": snapshot_accounts(now)})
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

        go_state(mode="normal", snapshot={**fresh, "version": 10})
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

        report["quota_plugin_matrix"] = {
            "snapshot_contract": {"fields": ["version", "observed_at", "accounts"],
                                  "atomic_replacement": True, "max_age_seconds": 5,
                                  "unknown_or_stale_is_ineligible": True},
            "decision_owner": "Python plugin reads the snapshot and decides; it does not call a Go selector endpoint",
            "go_reference": reference,
            "exact_selection": "candidate narrowed to the Python decision",
            "eligible_pool": "candidates narrowed to all Python-eligible deployments",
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

    if subprocess.run(["docker", "rm", "-f", "litellm-fit-matrix", "litellm-fit-retry-after",
                       "litellm-fit-cooldown", "litellm-fit-no-cooldown", "litellm-fit-config"],
                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode not in (0, 1):
        pass

    server, thread = start_stub()
    report = {
        "issue": "gazon1/quota-router#135",
        "image": IMAGE,
        "digest": DIGEST,
        "litellm_version": "1.110.0",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "disclaimer": "Test-only configs; no production config, credential or runtime dependency was changed.",
    }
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
        stop_go(go_proc, go_build)
        REPORT.parent.mkdir(parents=True, exist_ok=True)
        REPORT.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"wrote {REPORT}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
