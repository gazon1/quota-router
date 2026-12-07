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
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


IMAGE = (
    "ghcr.io/berriai/litellm:v1.110.0@"
    "sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
)
DIGEST = "sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
MASTER_KEY = "sk-litellm-fit-master"
PROXY_PORT = 13290
STUB_PORT = 18990
PROXY = f"http://127.0.0.1:{PROXY_PORT}"
STUB = f"http://127.0.0.1:{STUB_PORT}"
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


def model(name: str, lane: str, underlying: str = "fit-upstream") -> dict:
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


def single_config(router: dict | None = None, general: dict | None = None,
                  settings: dict | None = None) -> str:
    return config([model("fit/fast", "a")], router, general, settings)


PLUGIN_SOURCE = '''from litellm.types.router import RoutingContext
import os
import json
from pathlib import Path

class FitPlugin:
    async def run(self, context: RoutingContext) -> RoutingContext:
        metadata = context.metadata
        record = {
            "candidates": list(context.candidate_models),
            "session_id": metadata.get("session_id") if isinstance(metadata, dict) else None,
            "filter_all": bool(metadata.get("filter_all")) if isinstance(metadata, dict) else False,
        }
        os.makedirs("/fit-out", exist_ok=True)
        Path("/fit-out/seen.json").write_text(json.dumps(record), encoding="utf-8")
        if record["filter_all"]:
            context.candidate_models = []
        return context

plugin = FitPlugin()
'''


def run_plugin_probe(report: dict) -> None:
    router = {"disable_cooldowns": True, "num_retries": 0, "plugins": ["fit_plugin.plugin"]}
    before = call_count_before()
    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-fit-plugin-out-"))
    out = out_dir / "seen.json"
    with Proxy("litellm-fit-plugin", single_config(router), PLUGIN_SOURCE, out_dir):
        routable = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session"},
        })
        assert_status(routable, 200, "plugin ordinary alias")
        no_replay(before, "plugin ordinary alias")
        seen = json.loads(out.read_text(encoding="utf-8"))
        served = routable
        if seen.get("candidates") != ["openai/fit-upstream"]:
            raise AssertionError(f"plugin candidate set is unexpected: {seen}")
        if seen.get("session_id") != "fit-session":
            raise AssertionError(f"plugin metadata is unexpected: {seen}")

        before = call_count_before()
        refused = post({
            "model": "fit/fast",
            "messages": [{"role": "user", "content": "ping"}],
            "metadata": {"session_id": "fit-session", "filter_all": True},
        })
        no_replay(before, "plugin empty candidates", expect=0)
        if refused.get("status") not in (400, 500):
            raise AssertionError(f"empty candidate set did not fail closed: {refused}")
        report["plugin_probe"] = {
            "import": "router_settings.plugins -> fit_plugin.plugin",
            "served": served,
            "candidate_models": seen["candidates"],
            "session_metadata_present": seen["session_id"] == "fit-session",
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

        control(a="stream_partial")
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
        REPORT.parent.mkdir(parents=True, exist_ok=True)
        REPORT.write_text(json.dumps(report, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"wrote {REPORT}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
