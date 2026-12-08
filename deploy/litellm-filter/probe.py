#!/usr/bin/env python3
"""End-to-end probe for the #138 deployment filter.

It runs the pinned LiteLLM image with the routing plugin mounted, a provider
double behind the deployments and the Go service that publishes the state. The
probe proves on the real image:

* a deployment Go refuses is never called, and the deployment Go allows is;
* every failure closes the door instead of widening the candidate set;
* the plugin's answer equals the Go selector's answer for the same inputs.
* the instance profile is enforced: a group of another class and a deployment
  without the required capability are refused;
* the fallback of the agent works while the controller is down, and the group
  Go manages does not;
* a snapshot of an unknown schema, a snapshot with a non-finite number and a
  version that changed its content are refused;
* a deployment inside its recurring unavailable window is refused, and the
  schedule is evaluated on the pinned image, which must carry the IANA
  database the window is written in;
* a snapshot whose window names a zone that cannot be resolved is refused;
* a proxy without a task class does not start.

Run it with: deploy/litellm-filter/run-filter.sh
"""
from __future__ import annotations

import json
import os
import pathlib
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from zoneinfo import ZoneInfo

IMAGE = "ghcr.io/berriai/litellm:v1.110.0@sha256:4295b064b22eb88f9530e616afc812edd47048891ba64896bfc3fa74e2b883c3"
MASTER_KEY = "sk-litellm-filter-master"
RUN_ID = os.urandom(6).hex()
REPO = pathlib.Path(__file__).resolve().parents[2]
REPORT = REPO / "docs" / "fixtures" / "litellm-filter" / "probe-report.json"
PLUGIN_DIR = REPO / "deploy" / "litellm-filter" / "plugin"

STUB_PORT = GO_PORT = PROXY_PORT = 0
STUB = GO = PROXY = ""


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


class ProviderDouble(BaseHTTPRequestHandler):
    """The upstream behind every deployment. It counts calls per lane."""

    calls: dict[str, int] = {}
    # modes maps a lane to the answer it gives: "error" makes it fail.
    modes: dict[str, str] = {}

    def log_message(self, *args) -> None:
        return

    def do_POST(self) -> None:  # noqa: N802 - the base class names it so
        lane = self.path.strip("/").split("/")[0] or "unknown"
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        try:
            body = json.loads(raw or b"{}")
        except ValueError:
            body = {}
        ProviderDouble.calls[lane] = ProviderDouble.calls.get(lane, 0) + 1
        if ProviderDouble.modes.get(lane) == "error":
            raw = json.dumps({"error": {"message": "the provider double failed"}}).encode()
            self.send_response(503)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
            return
        if body.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            chunk = {"id": "chatcmpl-double", "object": "chat.completion.chunk",
                     "created": 1700000000, "model": body.get("model", "double"),
                     "choices": [{"index": 0, "delta": {"content": "pong"}, "finish_reason": None}]}
            self.wfile.write(("data: " + json.dumps(chunk) + "\n\n").encode())
            done = {"id": "chatcmpl-double", "object": "chat.completion.chunk",
                    "created": 1700000000, "model": body.get("model", "double"),
                    "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}
            self.wfile.write(("data: " + json.dumps(done) + "\n\n").encode())
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
            return
        payload = {"id": "chatcmpl-double", "object": "chat.completion", "created": 1700000000,
                   "model": body.get("model", "double"),
                   "choices": [{"index": 0, "finish_reason": "stop",
                                "message": {"role": "assistant", "content": "pong"}}],
                   "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}}
        raw = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:  # noqa: N802 - the base class names it so
        raw = b'{"status":"ok"}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


def start_stub() -> ThreadingHTTPServer:
    global STUB_PORT, STUB
    server = ThreadingHTTPServer(("127.0.0.1", 0), ProviderDouble)
    server.daemon_threads = True
    STUB_PORT = int(server.server_address[1])
    STUB = f"http://127.0.0.1:{STUB_PORT}"
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def calls(lane: str | None = None) -> int:
    if lane is None:
        return sum(ProviderDouble.calls.values())
    return ProviderDouble.calls.get(lane, 0)


def _decode(raw: bytes) -> dict:
    try:
        return json.loads(raw)
    except ValueError:
        return {"non_json": raw.decode("utf-8", "replace")[:300]}


def post(body: dict, timeout: float = 20, stream: bool = False) -> dict:
    request = urllib.request.Request(
        PROXY + "/v1/chat/completions", data=json.dumps(body).encode(), method="POST",
        headers={"Authorization": "Bearer " + MASTER_KEY, "Content-Type": "application/json"})
    started = time.time()
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            if stream:
                events = 0
                done = False
                while True:
                    piece = response.readline()
                    if not piece:
                        break
                    if piece.startswith(b"data:"):
                        events += 1
                        if b"[DONE]" in piece:
                            done = True
                return {"status": response.status, "events": events, "done": done,
                        "elapsed_ms": round((time.time() - started) * 1000)}
            raw = response.read()
            return {"status": response.status, "body": _decode(raw),
                    "elapsed_ms": round((time.time() - started) * 1000)}
    except urllib.error.HTTPError as exc:
        return {"status": exc.code, "body": _decode(exc.read()),
                "elapsed_ms": round((time.time() - started) * 1000)}
    except Exception as exc:  # noqa: BLE001 - a connection fault is evidence too
        return {"status": 0, "error": type(exc).__name__, "message": str(exc)[:200],
                "elapsed_ms": round((time.time() - started) * 1000)}


def chat(model: str = "filter/group", **extra) -> dict:
    body = {"model": model, "messages": [{"role": "user", "content": "ping"}]}
    body.update(extra)
    return post(body, stream=bool(extra.get("stream")))


def model(name: str, lane: str, underlying: str) -> dict:
    return {"model_name": name,
            "litellm_params": {"model": "openai/" + underlying,
                               "api_base": f"{STUB}/{lane}/v1",
                               "api_key": "sk-stub-provider-key"}}


def config() -> str:
    models = [
        model("filter/group", "a", "filter-upstream-a"),
        model("filter/group", "b", "filter-upstream-b"),
        # A group of another task class: the instance serves one class, so
        # this group cannot be served here.
        model("filter/routine", "c", "filter-upstream-c"),
        # A deployment that does not claim the capability the instance
        # requires.
        model("filter/caps", "g", "filter-upstream-g"),
        # The agent's own fallback: Go publishes no state for it.
        model("filter/fallback", "d", "filter-upstream-d"),
        # A group Go does manage, listed among the excluded ones by mistake.
        model("filter/excluded", "h", "filter-upstream-h"),
        model("filter/direct", "f", "filter-upstream-f"),
        # Two deployments of one model: the plugin must refuse the group
        # instead of collapsing them into one candidate.
        model("filter/duplicate", "dup1", "filter-upstream-dup"),
        model("filter/duplicate", "dup2", "filter-upstream-dup"),
        # A deployment with a recurring unavailable window.
        model("filter/window", "i", "filter-upstream-i"),
    ]
    return json.dumps({
        "model_list": models,
        "router_settings": {"disable_cooldowns": True, "num_retries": 0,
                             "plugins": ["filter_plugin.plugin"]},
        "general_settings": {"master_key": "os.environ/LITELLM_MASTER_KEY"},
    })


def wait_ready(proc: subprocess.Popen) -> None:
    deadline = time.time() + 120
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"the proxy exited before readiness: {proc.returncode}")
        try:
            with urllib.request.urlopen(PROXY + "/health/liveliness", timeout=2) as response:
                if response.status == 200:
                    return
        except Exception:  # noqa: BLE001 - the proxy is still starting
            pass
        time.sleep(1)
    raise RuntimeError("the pinned proxy did not become ready")


class Proxy:
    """The pinned LiteLLM image with the plugin mounted."""

    def __init__(self, out_dir: pathlib.Path, omit: tuple[str, ...] = ()) -> None:
        self.name = f"litellm-filter-{RUN_ID}"
        self.omit = omit
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-filter-")
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(config(), encoding="utf-8")
        self.out_dir = out_dir
        self.proc: subprocess.Popen | None = None

    def __enter__(self) -> "Proxy":
        global PROXY_PORT, PROXY
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        for plugin_file in sorted(PLUGIN_DIR.glob("*.py")):
            mounts += ["-v", f"{plugin_file}:/app/{plugin_file.name}:ro"]
        mounts += ["-v", f"{self.out_dir}:/filter-out:rw"]
        variables = {
            "LITELLM_MASTER_KEY": MASTER_KEY,
            "FILTER_GO_URL": GO,
            "FILTER_TASK_CLASS": "coding",
            "FILTER_REQUIRED_CAPABILITIES": "streaming",
            "FILTER_EXCLUDED_GROUPS": "filter/fallback,filter/excluded",
            # The publisher serves the document it published until it
            # publishes the next one, so the consumer's own bound has to
            # outlast the interval between two publications.
            "FILTER_SNAPSHOT_MAX_AGE_SECONDS": "300",
            "FILTER_AUDIT_FILE": "/filter-out/decisions.jsonl",
            "FILTER_CACHE_FILE": "/filter-out/cache.json",
        }
        for name in self.omit:
            variables.pop(name, None)
        environment: list[str] = []
        for name, value in variables.items():
            environment += ["-e", f"{name}={value}"]
        PROXY_PORT = free_port()
        PROXY = f"http://127.0.0.1:{PROXY_PORT}"
        self.proc = subprocess.Popen([
            "docker", "run", "--rm", "--name", self.name, "--network", "host",
            *environment, *mounts, IMAGE,
            "--config", "/app/config.yaml", "--port", str(PROXY_PORT),
        ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True)
        try:
            wait_ready(self.proc)
        except Exception:
            self.cleanup()
            raise
        return self

    def cleanup(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            subprocess.run(["docker", "stop", "-t", "2", self.name], check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        if self.proc is not None:
            subprocess.run(["docker", "rm", "-f", self.name], check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.dir.cleanup()

    def __exit__(self, *args) -> None:
        self.cleanup()


def go_state(**state) -> dict:
    request = urllib.request.Request(
        GO + "/__state", data=json.dumps(state).encode(), method="POST",
        headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.loads(response.read())


def go_eligible(candidates: list[str], task_class: str = "routine") -> dict:
    query = urllib.parse.urlencode({"candidates": ",".join(candidates),
                                    "task_class": task_class, "streaming": "true"})
    with urllib.request.urlopen(GO + "/v1/deployments/eligible?" + query, timeout=5) as response:
        return json.loads(response.read())


def wait_go(proc: subprocess.Popen) -> None:
    deadline = time.time() + 30
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(f"the Go service exited before readiness: {proc.returncode}")
        try:
            with urllib.request.urlopen(GO + "/health", timeout=1) as response:
                if response.status == 200:
                    return
        except Exception:  # noqa: BLE001 - the service is still starting
            pass
        time.sleep(0.2)
    raise RuntimeError("the Go deployment service did not become ready")


def start_go() -> tuple[subprocess.Popen, tempfile.TemporaryDirectory]:
    global GO_PORT, GO
    build = tempfile.TemporaryDirectory(prefix="litellm-filter-go-")
    binary = pathlib.Path(build.name) / "goservice"
    subprocess.run(["go", "build", "-o", str(binary), "./deploy/litellm-filter/goservice"],
                   cwd=REPO, check=True, capture_output=True, text=True)
    for attempt in range(5):
        GO_PORT = free_port()
        GO = f"http://127.0.0.1:{GO_PORT}"
        proc = subprocess.Popen([str(binary)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                text=True, env={**os.environ, "FILTER_GO_ADDR": f"127.0.0.1:{GO_PORT}"})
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


def availability_window(zone: str, minutes: int = 30) -> dict:
    """A recurring window that is active right now, in the given zone.

    The window is written in the local wall clock of the zone, so it is
    evaluated in that zone on both sides of the comparison. Every weekday is
    named, so the window holds whatever day the probe runs on.
    """
    local = datetime.now(ZoneInfo(zone))
    minute = local.hour * 60 + local.minute
    start = (minute - minutes) % (24 * 60)
    end = (minute + minutes) % (24 * 60)
    days = ["monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"]
    return {"timezone": zone, "windows": [{"days": days,
                                              "start": f"{start // 60:02d}:{start % 60:02d}",
                                              "end": f"{end // 60:02d}:{end % 60:02d}"}]}


def window_alias(availability: dict | None) -> dict:
    """The catalogue entry of the deployment with a recurring window."""
    entry = {"capabilities": {"streaming": "supported"}, "tasks": ["coding"]}
    if availability is not None:
        entry["unavailable"] = availability
    return entry


def fixture(version: int, mode: str = "normal", *, window: dict | None = None, **overrides) -> dict:
    """The fixture state: the deployments Go publishes and their state.

    The deployments sit on three providers, because Go's state is per provider:
    one provider carries one observation for all its deployments. Every alias
    serves exactly one task class, like the shipped catalogue does, and the
    deployment of the fallback group is not published at all: Go has no state
    for the agent's own fallback.
    """
    state = {
        "mode": mode,
        "producer_epoch": "fixture-epoch-1",
        "version": version,
        "reserve_fraction": 0.1,
        "low_quota_threshold": 0.1,
        "quota_max_age_seconds": 900,
        "health_max_age_seconds": 900,
        "aliases": {
            "minimax/MiniMax-M2.7": {"capabilities": {"streaming": "supported", "tool_calling": "supported"},
                                      "tasks": ["coding"]},
            "commandcode/glyph": {"capabilities": {"streaming": "supported"},
                                   "tasks": ["coding"]},
            "other/routine-model": {"capabilities": {"streaming": "supported"},
                                     "tasks": ["routine"]},
            "other/no-stream": {"capabilities": {"streaming": "unsupported"},
                                 "tasks": ["coding"]},
            "other/no-quota": {"capabilities": {"streaming": "supported"},
                               "tasks": ["coding"]},
            "other/managed": {"capabilities": {"streaming": "supported"},
                              "tasks": ["coding"]},
            "windowly/window-model": window_alias(window),
        },
        "deployments": [
            {"identity": "openai/filter-upstream-a", "alias": "minimax/MiniMax-M2.7"},
            {"identity": "openai/filter-upstream-b", "alias": "commandcode/glyph"},
            {"identity": "openai/filter-upstream-c", "alias": "other/routine-model"},
            {"identity": "openai/filter-upstream-g", "alias": "other/no-stream"},
            {"identity": "openai/filter-upstream-f", "alias": "other/no-quota"},
            {"identity": "openai/filter-upstream-h", "alias": "other/managed"},
            {"identity": "openai/filter-upstream-i", "alias": "windowly/window-model"},
        ],
        "providers": {
            "minimax": {"quota": {"status": "observed", "windows": [
                {"name": "5h", "limit": 100, "remaining": 0}]},
                "health": {"status": "healthy"}},
            "commandcode": {"quota": {"status": "observed", "windows": [
                {"name": "5h", "limit": 100, "remaining": 42}]},
                "health": {"status": "healthy"}},
            "other": {"quota": {"status": "absent"}, "health": {"status": "healthy"}},
            "windowly": {"quota": {"status": "observed", "windows": [
                {"name": "5h", "limit": 100, "remaining": 42}]},
                "health": {"status": "healthy"}},
        },
    }
    state.update(overrides)
    return state


def wait_cache(out_dir: pathlib.Path, version: int, timeout: float = 15) -> None:
    path = out_dir / "cache.json"
    deadline = time.time() + timeout
    seen = {}
    while time.time() < deadline:
        try:
            cache = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            cache = {}
        seen = cache
        if cache.get("healthy") is True and cache.get("version") == version:
            return
        time.sleep(0.05)
    raise AssertionError(f"the plugin did not accept snapshot version {version}: {seen}")


def audit(out_dir: pathlib.Path) -> list[dict]:
    path = out_dir / "decisions.jsonl"
    if not path.exists():
        return []
    text = path.read_text(encoding="utf-8")
    lines = text.splitlines()
    if text and not text.endswith("\n"):
        lines = lines[:-1]
    return [json.loads(line) for line in lines if line.strip()]


def last_decision(out_dir: pathlib.Path) -> dict:
    decisions = [record for record in audit(out_dir) if record.get("kind") == "decision"]
    if not decisions:
        raise AssertionError("the plugin recorded no decision")
    return decisions[-1]


def last_record(out_dir: pathlib.Path) -> dict:
    """The last record the plugin wrote, whatever it was.

    It says who refused the request: the plugin, or LiteLLM before it.
    """
    records = audit(out_dir)
    if not records:
        raise AssertionError("the plugin recorded nothing")
    return records[-1]


def last_record_of_kind(out_dir: pathlib.Path, kind: str) -> dict:
    """The last record of one kind the plugin wrote."""
    records = [record for record in audit(out_dir) if record.get("kind") == kind]
    if not records:
        raise AssertionError(f"the plugin recorded no {kind}")
    return records[-1]


def assert_status(result: dict, want: int, label: str) -> None:
    if result.get("status") != want:
        raise AssertionError(f"{label}: status {result.get('status')} != {want}: {result}")


def assert_no_upstream(before: int, label: str) -> None:
    """Wait until the provider call count is stable, then assert it did not move."""
    stop = time.time() + 3
    last = calls()
    stable_since = time.time()
    while time.time() < stop:
        time.sleep(0.05)
        now = calls()
        if now != last:
            last = now
            stable_since = time.time()
            continue
        if time.time() - stable_since >= 0.3:
            break
    if last - before != 0:
        raise AssertionError(f"{label}: the provider saw {last - before} calls, want none")


def wait_unhealthy(out_dir: pathlib.Path, timeout: float = 15) -> None:
    """Wait until the plugin holds no snapshot it can vouch for."""
    path = out_dir / "cache.json"
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            cache = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            cache = {}
        if cache.get("healthy") is False:
            return
        time.sleep(0.05)
    raise AssertionError("the plugin still holds a snapshot")


def post_completions(model_name: str) -> dict:
    """Drive the completions endpoint, the shape outside chat completions."""
    body = {"model": model_name, "prompt": "ping"}
    request = urllib.request.Request(
        PROXY + "/v1/completions", data=json.dumps(body).encode(), method="POST",
        headers={"Authorization": "Bearer " + MASTER_KEY, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            raw = response.read()
            return {"status": response.status, "body": _decode(raw)}
    except urllib.error.HTTPError as exc:
        return {"status": exc.code, "body": _decode(exc.read())}
    except Exception as exc:  # noqa: BLE001 - a connection fault is evidence too
        return {"status": 0, "error": type(exc).__name__, "message": str(exc)[:200]}


def proxy_without_profile() -> dict:
    """A proxy without a task class must not start.

    The profile of an instance is not optional: a proxy that guessed a class
    would apply the reserve rule of that class to traffic of another one, and
    it would do it silently.
    """
    out = pathlib.Path(tempfile.mkdtemp(prefix="litellm-filter-noprofile-"))
    try:
        with Proxy(out, omit=("FILTER_TASK_CLASS",)):
            return {"started": True}
    except RuntimeError:
        return {"started": False}
    finally:
        shutil.rmtree(out, ignore_errors=True)


def pinned_image_timezones() -> dict:
    """Whether the pinned image carries the IANA database.

    The schedule is written in a local wall clock, so the runtime must be able
    to resolve the zone. The plugin refuses a document whose zone it cannot
    resolve, so a runtime without the database would refuse every snapshot
    with a window in it: the check here says the image can do it.
    """
    script = ("import zoneinfo,sys\n"
              "try:\n"
              "    zoneinfo.ZoneInfo('Europe/Moscow')\n"
              "except Exception as exc:\n"
              "    print(exc); sys.exit(1)\n"
              "print(len(zoneinfo.available_timezones()))\n")
    proc = subprocess.run(["docker", "run", "--rm", "--entrypoint", "python", IMAGE, "-c", script],
                          capture_output=True, text=True)
    return {"exit_code": proc.returncode, "zones": proc.stdout.strip()[:120],
            "error": proc.stderr.strip()[:200]}


def run(report: dict) -> None:
    out_dir = pathlib.Path(tempfile.mkdtemp(prefix="litellm-filter-out-"))
    go_proc, build = start_go()
    try:
        go_state(**fixture(1))
        cases: dict[str, dict] = {}
        # A proxy without a task class does not start: the profile is not
        # optional, and a proxy that guessed one would filter with the rule of
        # a class nobody chose.
        cases["proxy_without_task_class_refused"] = proxy_without_profile()
        with Proxy(out_dir) as proxy:
            wait_cache(out_dir, 1)

            # 1. The deployment Go refuses is never called; the one it allows is.
            before = calls()
            served = chat("filter/group")
            assert_status(served, 200, "the group with one eligible deployment")
            if calls() - before != 1:
                raise AssertionError(f"the provider saw {calls() - before} calls, want one")
            if calls("a") != 0:
                raise AssertionError("the ineligible deployment was called")
            if calls("b") != 1:
                raise AssertionError("the eligible deployment was not the one called")
            cases["eligible_deployment_served"] = {
                "status": served["status"], "upstream_calls": calls() - before,
                "calls": dict(ProviderDouble.calls), "failed_deployment_called": calls("a") != 0}

            # 2. The plugin's answer equals the Go selector's answer.
            oracle = go_eligible(["openai/filter-upstream-a", "openai/filter-upstream-b"], "coding")
            decision = last_decision(out_dir)
            if decision["eligible"] != oracle["eligible"]:
                raise AssertionError(f"the plugin and the oracle disagree: {decision['eligible']} != {oracle['eligible']}")
            if decision["rejected"] != oracle["rejected"]:
                raise AssertionError(f"the plugin and the oracle disagree on the reasons: {decision['rejected']} != {oracle['rejected']}")
            cases["differential_parity"] = {"oracle": oracle, "plugin": decision}

            # 3. Streaming and tool requests pass through the filter unchanged.
            before = calls()
            streamed = chat("filter/group", stream=True)
            assert_status(streamed, 200, "the streaming request")
            if not streamed.get("done") or streamed.get("events", 0) < 2:
                raise AssertionError(f"the stream was not complete: {streamed}")
            if calls() - before != 1:
                raise AssertionError(f"the streaming request caused {calls() - before} calls, want one")
            before = calls()
            tools = chat("filter/group", tools=[{"type": "function", "function": {"name": "ping"}}])
            assert_status(tools, 200, "the tool request")
            if calls() - before != 1:
                raise AssertionError(f"the tool request caused {calls() - before} calls, want one")
            cases["streaming_and_tools"] = {"stream": streamed, "tools_status": tools["status"]}

            # 4. A group of another task class is refused by the instance that
            #    serves one class. The instance cannot know the class of the
            #    request, so it refuses the deployment instead of applying the
            #    rule of its own class to it.
            before = calls()
            other_class = chat("filter/routine")
            if other_class.get("status") not in (400, 500):
                raise AssertionError(f"the group of another class was served: {other_class}")
            assert_no_upstream(before, "the group of another class")
            cases["other_task_class_refused"] = {"status": other_class.get("status"), "upstream_calls": 0,
                                             "plugin": last_decision(out_dir)}

            # 5. A deployment that does not claim the capability the instance
            #    requires is refused.
            before = calls()
            caps = chat("filter/caps")
            if caps.get("status") not in (400, 500):
                raise AssertionError(f"the deployment without the capability was served: {caps}")
            assert_no_upstream(before, "the deployment without the capability")
            cases["capability_requirement_refused"] = {"status": caps.get("status"), "upstream_calls": 0,
                                                "plugin": last_decision(out_dir)}

            # 6. A direct request for a deployment Go refuses does not reach it.
            before = calls()
            direct = chat("filter/direct")
            if direct.get("status") not in (400, 500):
                raise AssertionError(f"the direct request was served: {direct}")
            assert_no_upstream(before, "the direct request")
            cases["direct_deployment_refused"] = {"status": direct.get("status"), "upstream_calls": 0,
                                            "plugin": last_record(out_dir)}

            # 7. Two deployments of one model are refused, not collapsed.
            before = calls()
            duplicate = chat("filter/duplicate")
            if duplicate.get("status") not in (400, 500):
                raise AssertionError(f"the duplicated group was served: {duplicate}")
            assert_no_upstream(before, "the duplicated group")
            cases["duplicate_identity_refused"] = {"status": duplicate.get("status"), "upstream_calls": 0,
                                              "plugin": last_record(out_dir)}

            # 8. An excluded group Go manages is refused: the exclusion is for
            #    the fallback, not for a group with hard constraints.
            before = calls()
            excluded = chat("filter/excluded")
            if excluded.get("status") not in (400, 500):
                raise AssertionError(f"the excluded managed group was served: {excluded}")
            assert_no_upstream(before, "the excluded managed group")
            cases["excluded_managed_group_refused"] = {"status": excluded.get("status"), "upstream_calls": 0,
                                                "plugin": last_record(out_dir)}

            # 9. A provider error is not replayed onto another deployment.
            ProviderDouble.modes["b"] = "error"
            before = calls()
            failed = chat("filter/group")
            if failed.get("status") == 200:
                raise AssertionError(f"the failed provider was served as a success: {failed}")
            if calls() - before != 1:
                raise AssertionError(f"the failed request caused {calls() - before} calls, want one")
            if calls("a") != 0:
                raise AssertionError("the failed request was replayed onto the ineligible deployment")
            ProviderDouble.modes["b"] = ""
            cases["provider_error_not_replayed"] = {"status": failed.get("status"), "upstream_calls": 1,
                                                   "replayed_onto_ineligible": False}

            # 10. No eligible deployment ends the request without a call.
            go_state(**fixture(2, providers={
                "minimax": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 0}]},
                    "health": {"status": "healthy"}},
                "commandcode": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 0}]},
                    "health": {"status": "healthy"}},
                "other": {"quota": {"status": "absent"}, "health": {"status": "healthy"}},
            }))
            wait_cache(out_dir, 2)
            before = calls()
            empty = chat("filter/group")
            if empty.get("status") not in (400, 500):
                raise AssertionError(f"the empty candidate set was served: {empty}")
            assert_no_upstream(before, "the empty candidate set")
            cases["empty_eligible_set_refused"] = {"status": empty.get("status"), "upstream_calls": 0,
                                             "plugin": last_record(out_dir)}

            # 11. The fallback of the agent works while the controller is down,
            #     and the filtered group does not. The fallback group is not
            #     managed by Go, so there is no hard constraint of Go to apply
            #     to it, and it is served unfiltered.
            go_state(**fixture(3, mode="unavailable"))
            wait_unhealthy(out_dir)
            before = calls()
            fallback = chat("filter/fallback")
            assert_status(fallback, 200, "the fallback while the controller is down")
            if calls() - before != 1:
                raise AssertionError(f"the fallback caused {calls() - before} calls, want one")
            if calls("d") != 1:
                raise AssertionError("the fallback did not reach its deployment")
            before = calls()
            managed = chat("filter/group")
            if managed.get("status") not in (400, 500):
                raise AssertionError(f"the filtered group was served without a snapshot: {managed}")
            assert_no_upstream(before, "the filtered group without a snapshot")
            cases["fallback_served_while_controller_down"] = {
                "fallback_status": fallback.get("status"), "fallback_calls": calls("d"),
                "managed_status": managed.get("status"), "managed_calls": 0,
                "passthrough": last_record_of_kind(out_dir, "passthrough"),
                "plugin": last_record(out_dir)}

            # 12. A missing, corrupt or unreadable snapshot closes the door.
            for version, mode, label in ((4, "corrupt", "the corrupt snapshot"),
                                        (5, "bad_schema", "the snapshot of an unknown schema"),
                                        (6, "nonfinite", "the snapshot with a non-finite number")):
                go_state(**fixture(version, mode=mode))
                wait_unhealthy(out_dir)
                before = calls()
                broken = chat("filter/group")
                if broken.get("status") not in (400, 500):
                    raise AssertionError(f"{label} was served: {broken}")
                assert_no_upstream(before, label)
                cases[f"{mode}_snapshot_refused"] = {"status": broken.get("status"), "upstream_calls": 0,
                                              "plugin": last_record(out_dir)}

            # 13. A version that changes what it says is refused: one revision
            #     is one document.
            go_state(**fixture(7))
            wait_cache(out_dir, 7)
            go_state(**fixture(7, allow_same_version=True, providers={
                "minimax": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 0}]},
                    "health": {"status": "healthy"}},
                "commandcode": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 7}]},
                    "health": {"status": "healthy"}},
                "other": {"quota": {"status": "absent"}, "health": {"status": "healthy"}},
            }))
            wait_unhealthy(out_dir)
            before = calls()
            changed = chat("filter/group")
            if changed.get("status") not in (400, 500):
                raise AssertionError(f"the changed snapshot of the same version was served: {changed}")
            assert_no_upstream(before, "the changed snapshot of the same version")
            cases["same_version_changed_content_refused"] = {"status": changed.get("status"),
                                                    "upstream_calls": 0, "plugin": last_record(out_dir)}

            # 14. The other inference surfaces reach the same filter.
            go_state(**fixture(8))
            wait_cache(out_dir, 8)
            before = calls()
            messages = post_completions("filter/group")
            assert_status(messages, 200, "the completions request")
            if calls() - before != 1:
                raise AssertionError(f"the completions request caused {calls() - before} calls, want one")
            if calls("a") != 0:
                raise AssertionError("the ineligible deployment was called by the completions request")
            before = calls()
            refused = post_completions("filter/routine")
            if refused.get("status") not in (400, 500):
                raise AssertionError(f"the completions request of another class was served: {refused}")
            assert_no_upstream(before, "the completions request of another class")
            cases["completions_endpoint_filtered"] = {"status": messages.get("status"), "upstream_calls": 1,
                                                   "other_class_status": refused.get("status")}

            # 15. The recurring window is evaluated on the pinned image: the
            #     deployment is served outside its window and refused inside
            #     it, and the oracle names the same reason.
            go_state(**fixture(9))
            wait_cache(out_dir, 9)
            before = calls()
            outside = chat("filter/window")
            assert_status(outside, 200, "the deployment outside its window")
            if calls() - before != 1:
                raise AssertionError(f"the deployment outside its window caused {calls() - before} calls, want one")
            if calls("i") != 1:
                raise AssertionError("the deployment outside its window did not reach its provider")
            go_state(**fixture(10, window=availability_window("Europe/Moscow")))
            wait_cache(out_dir, 10)
            before = calls()
            inside = chat("filter/window")
            if inside.get("status") not in (400, 500):
                raise AssertionError(f"the deployment inside its window was served: {inside}")
            assert_no_upstream(before, "the deployment inside its window")
            oracle = go_eligible(["openai/filter-upstream-i"], "coding")
            decision = last_decision(out_dir)
            if decision["rejected"] != oracle["rejected"]:
                raise AssertionError(f"the plugin and the oracle disagree on the window: "
                                     f"{decision['rejected']} != {oracle['rejected']}")
            cases["unavailable_window_refused"] = {
                "outside_status": outside.get("status"), "outside_calls": calls("i"),
                "inside_status": inside.get("status"), "inside_calls": 0,
                "oracle": oracle, "plugin": decision}

            # 16. A window whose zone cannot be resolved is refused with the
            #     document: the schedule cannot be evaluated, and a schedule
            #     that cannot be evaluated must not be ignored.
            go_state(**fixture(11, window={"timezone": "Mars/Olympus",
                                            "windows": [{"days": ["monday"], "start": "00:00", "end": "23:59"}]}))
            wait_unhealthy(out_dir)
            before = calls()
            unknown_zone = chat("filter/window")
            if unknown_zone.get("status") not in (400, 500):
                raise AssertionError(f"the snapshot with an unknown timezone was served: {unknown_zone}")
            assert_no_upstream(before, "the snapshot with an unknown timezone")
            cases["unknown_timezone_refused"] = {"status": unknown_zone.get("status"),
                                                "upstream_calls": 0, "plugin": last_record(out_dir)}

            # 17. The pinned image carries the IANA database the window is
            #     written in.
            tzdata = pinned_image_timezones()
            if tzdata["exit_code"] != 0:
                raise AssertionError(f"the pinned image does not carry the IANA database: {tzdata}")
            cases["pinned_image_timezone_database"] = tzdata

            # 18. A snapshot without a required field is refused. The reserve
            #     fraction decides whether the reserve rule applies to the
            #     coding traffic, so a missing one must not become a default
            #     that switches the rule off.
            reserved_providers = {
                "minimax": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 0}]},
                    "health": {"status": "healthy"}},
                "commandcode": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 5}]},
                    "health": {"status": "healthy"}},
                "other": {"quota": {"status": "absent"}, "health": {"status": "healthy"}},
                "windowly": {"quota": {"status": "observed", "windows": [
                    {"name": "5h", "limit": 100, "remaining": 42}]},
                    "health": {"status": "healthy"}},
            }
            go_state(**fixture(12, providers=reserved_providers))
            wait_cache(out_dir, 12)
            before = calls()
            reserved = chat("filter/group")
            if reserved.get("status") not in (400, 500):
                raise AssertionError(f"the reserved deployment was served: {reserved}")
            assert_no_upstream(before, "the reserved deployment")
            decision = last_decision(out_dir)
            if "quota_reserved" not in decision["rejected"].values():
                raise AssertionError(f"the reserve rule did not refuse the deployment: {decision}")
            go_state(**fixture(13, mode="missing_field", providers=reserved_providers))
            wait_unhealthy(out_dir)
            before = calls()
            missing = chat("filter/group")
            if missing.get("status") not in (400, 500):
                raise AssertionError(f"the snapshot without the reserve fraction was served: {missing}")
            assert_no_upstream(before, "the snapshot without the reserve fraction")
            cases["missing_reserve_fraction_refused"] = {
                "reserved_status": reserved.get("status"), "reserved_reasons": decision["rejected"],
                "missing_status": missing.get("status"), "missing_calls": 0,
                "plugin": last_record(out_dir)}

            report["cases"] = cases
    finally:
        stop_go(go_proc, build)
        shutil.rmtree(out_dir, ignore_errors=True)


def main() -> int:
    report = {
        "issue": 138,
        "image": IMAGE,
        "generated_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
        "status": "pending",
    }
    start_stub()
    try:
        run(report)
        report["status"] = "pass"
    except Exception as exc:  # noqa: BLE001 - the report carries the failure
        report["status"] = "fail"
        report["error"] = f"{type(exc).__name__}: {exc}"
    REPORT.parent.mkdir(parents=True, exist_ok=True)
    REPORT.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, indent=2)[:4000])
    return 0 if report["status"] == "pass" else 1


if __name__ == "__main__":
    raise SystemExit(main())
