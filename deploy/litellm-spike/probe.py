#!/usr/bin/env python3
"""Decisive architecture spike for the in-process LiteLLM routing decision (#137).

The probe starts a deterministic OpenAI-shaped provider double and the exact
LiteLLM image pinned by deploy/compose.yaml, then exercises the public
RoutingPlugin contract on it: which endpoints reach the plugin, whether the
plugin can hold hard constraints against LiteLLM's own preferences and
failover, what happens to affinity, and what fails closed.

It writes a sanitized report and exits non-zero when an assertion fails.

It is deliberately outside the ordinary test discovery: it needs Docker and the
pinned image. Run it with ``sh deploy/litellm-spike/run-spike.sh``.
"""

from __future__ import annotations

import importlib.util
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone

SPIKE_DIR = pathlib.Path(__file__).resolve().parent
REPO = SPIKE_DIR.parents[1]
REPORT = REPO / "docs" / "fixtures" / "litellm-spike" / "spike-report.json"
PARTIAL_REPORT = REPORT.with_name("spike-report-partial.json")
PLUGIN_DIR = SPIKE_DIR / "plugin"


def _load(name: str, path: pathlib.Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


FIT = _load("litellm_fit_probe", REPO / "deploy" / "litellm-fit" / "probe.py")
# The fit sanitizer rewrites the Go service URL; this spike has none, and an
# empty sentinel would rewrite every character of the report.
FIT.GO = "http://go-service-unused"
IMAGE = FIT.IMAGE
DIGEST = FIT.DIGEST
MASTER_KEY = FIT.MASTER_KEY

A = "openai/spike-upstream-a"
B = "openai/spike-upstream-b"

PLUGIN_ENV = {
    "SPIKE_STATE_FILE": "/spike-out/state.json",
    "SPIKE_AUDIT_FILE": "/spike-out/audit.jsonl",
    "SPIKE_READS_FILE": "/spike-out/reads.jsonl",
    "SPIKE_CURRENT_FILE": "/spike-out/current.json",
    "SPIKE_TASK_CLASS": "routine",
}
ROUTER = {"plugins": ["spike_plugin.plugin"], "num_retries": 0, "disable_cooldowns": True}


# --- the state the plugin reads ---------------------------------------------------------------


def deployment(enabled: bool = True, priority: int = 10, health: str = "healthy",
               status: str = "known", five: float = 100, weekly: float = 100,
               task_classes: list[str] | None = None,
               cooldown_until: str | None = None,
               excluded_until: str | None = None) -> dict:
    # An unobserved quota carries no window values at all.
    windows = {} if status == "unknown" else {"5h": five, "weekly": weekly}
    return {"enabled": enabled, "priority": priority,
            "task_classes": task_classes or ["routine", "coding", "reasoning"],
            "health": health, "quota": {"status": status, "windows": windows},
            "cooldown_until": cooldown_until, "excluded_until": excluded_until}


def state(version: int, deployments: dict[str, dict], *, observed_at: datetime | None = None,
          reserve_fraction: float = 0.0, manual_override: dict | None = None,
          max_age_seconds: int = 30) -> dict:
    observed = observed_at or datetime.now(timezone.utc)
    return {"version": version, "observed_at": observed.isoformat().replace("+00:00", "Z"),
            "max_age_seconds": max_age_seconds, "reserve_fraction": reserve_fraction,
            "deployments": deployments, "manual_override": manual_override}


class StateFile:
    """Publishes the state document the plugin's poller picks up."""

    def __init__(self, out_dir: pathlib.Path) -> None:
        self.path = out_dir / "state.json"
        self.out_dir = out_dir

    def publish(self, document: dict) -> None:
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(json.dumps(document), encoding="utf-8")
        os.replace(tmp, self.path)

    def publish_raw(self, text: str) -> None:
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(text, encoding="utf-8")
        os.replace(tmp, self.path)


def read_jsonl(path: pathlib.Path) -> list[dict]:
    if not path.exists():
        return []
    text = path.read_text(encoding="utf-8")
    lines = text.splitlines()
    if text and not text.endswith("\n"):
        lines = lines[:-1]
    return [json.loads(line) for line in lines if line.strip()]


def new_out_dir() -> pathlib.Path:
    return pathlib.Path(tempfile.mkdtemp(prefix="litellm-spike-out-"))


def both_ok() -> dict[str, dict]:
    return {A: deployment(priority=10), B: deployment(priority=5)}


# --- the proxy under test ----------------------------------------------------------------------


class Proxy:
    """The pinned image with the spike plugin mounted next to its config."""

    def __init__(self, name: str, cfg: str, out_dir: pathlib.Path,
                 env: dict[str, str] | None = None) -> None:
        self.name = f"{name}-{FIT.RUN_ID}"
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-spike-")
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.out_dir = out_dir
        self.env = env or {}
        self.proc: subprocess.Popen | None = None

    def __enter__(self) -> "Proxy":
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        for plugin_file in sorted(PLUGIN_DIR.glob("*.py")):
            mounts += ["-v", f"{plugin_file}:/app/{plugin_file.name}:ro"]
        mounts += ["-v", f"{self.out_dir}:/spike-out:rw"]
        environment = ["-e", "LITELLM_MASTER_KEY=" + MASTER_KEY]
        for key, value in self.env.items():
            environment += ["-e", f"{key}={value}"]
        last_error: Exception | None = None
        for attempt in range(3):
            FIT.PROXY_PORT = FIT.free_port()
            FIT.PROXY = f"http://127.0.0.1:{FIT.PROXY_PORT}"
            self.proc = subprocess.Popen([
                "docker", "run", "--rm", "--name", self.name, "--network", "host",
                *environment, *mounts, IMAGE,
                "--config", "/app/config.yaml", "--port", str(FIT.PROXY_PORT),
            ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True)
            try:
                FIT.wait_ready(self.proc)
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
        subprocess.run(["docker", "rm", "-f", self.name], check=False,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def __exit__(self, *args) -> None:
        self.cleanup()

    def cleanup(self) -> None:
        self.stop()
        self.dir.cleanup()


def config(router: dict | None = None, models: list[dict] | None = None) -> str:
    if models is None:
        models = [FIT.model("spike/fast", "a", underlying="spike-upstream-a"),
                  FIT.model("spike/fast", "b", underlying="spike-upstream-b")]
    return FIT.config(models, router or {})


def post_path(path: str, body: dict, timeout: float = 20) -> dict:
    req = urllib.request.Request(
        FIT.PROXY + path, data=json.dumps(body).encode(), method="POST",
        headers={"Authorization": "Bearer " + MASTER_KEY, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            try:
                decoded = json.loads(raw)
            except ValueError:
                decoded = {"non_json": raw.decode("utf-8", "replace")[:300]}
            return {"status": resp.status, "body": decoded}
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        try:
            decoded = json.loads(raw)
        except ValueError:
            decoded = {"non_json": raw.decode("utf-8", "replace")[:300]}
        return {"status": exc.code, "body": decoded}
    except Exception as exc:  # noqa: BLE001 - a connection fault is evidence too
        return {"status": 0, "error": type(exc).__name__, "message": str(exc)[:200]}


def chat(model: str = "spike/fast", session: str | None = None) -> dict:
    body: dict = {"model": model, "messages": [{"role": "user", "content": "ping"}]}
    if session is not None:
        body["metadata"] = {"session_id": session}
    return FIT.post(body)


def upstream_lanes() -> list[str]:
    return [call["lane"] for call in FIT.STATE.snapshot()["calls"]]


def wait_audit(out_dir: pathlib.Path, count: int, deadline: float = 10) -> list[dict]:
    limit = time.time() + deadline
    records: list[dict] = []
    while time.time() < limit:
        records = read_jsonl(out_dir / "audit.jsonl")
        if len(records) >= count:
            return records
        time.sleep(0.05)
    raise AssertionError(f"plugin audit did not reach {count} records (saw {len(records)})")


def plugin_invoked(out_dir: pathlib.Path, since: float, timeout: float = 5.0) -> bool:
    """Wait for an audit record of a request that started after `since`.

    The audit trail is flushed asynchronously, so the file length alone proves
    nothing: a record of an earlier request can arrive during this one. The
    record carries the start time of the decision, so a record of this request
    is the one that started after the request was sent.
    """
    limit = time.time() + timeout
    while time.time() < limit:
        for record in read_jsonl(out_dir / "audit.jsonl"):
            if record.get("started", 0) >= since:
                return True
        time.sleep(0.05)
    return False


def decision_after(out_dir: pathlib.Path, since: float, timeout: float = 5.0) -> dict:
    """Wait for the audit record of the request that started after `since`.

    The record carries the decision the plugin took, so it is the evidence
    that the plugin saw the real candidates and applied its decision on this
    request path.
    """
    limit = time.time() + timeout
    while time.time() < limit:
        matches = [record for record in read_jsonl(out_dir / "audit.jsonl")
                   if record.get("started", 0) >= since]
        if matches:
            return matches[-1]
        time.sleep(0.05)
    raise AssertionError(f"the plugin recorded no decision after {since}")


def wait_current(out_dir: pathlib.Path, version: int, deadline: float = 10) -> None:
    """Wait until the plugin's poller has published the given state version."""
    limit = time.time() + deadline
    while time.time() < limit:
        try:
            current = json.loads((out_dir / "current.json").read_text(encoding="utf-8"))
        except (OSError, ValueError):
            current = {}
        if current.get("version") == version:
            return
        time.sleep(0.05)
    raise AssertionError(f"plugin did not publish state version {version}")

def wait_current_error(out_dir: pathlib.Path, needle: str, deadline: float = 10) -> None:
    # Wait until the poller has published the given failure reason.
    limit = time.time() + deadline
    while time.time() < limit:
        try:
            current = json.loads((out_dir / "current.json").read_text(encoding="utf-8"))
        except (OSError, ValueError):
            current = {}
        if needle in str(current.get("error", "")):
            return
        time.sleep(0.05)
    raise AssertionError(f"the plugin did not report {needle}")


# --- scenarios ---------------------------------------------------------------------------------


def run_extension_contract(report: dict) -> None:
    """Which endpoints reach the plugin, and what it sees when it does."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-contract", config(ROUTER), out_dir, PLUGIN_ENV):
        served = chat()
        FIT.assert_status(served, 200, "alias request")
        records = wait_audit(out_dir, 1)
        first = records[0]
        if sorted(first["candidates"]) != sorted([A, B]):
            raise AssertionError(f"plugin did not see the real candidates: {first}")
        if first["selected"] != B:
            raise AssertionError(f"policy priority was not applied: {first}")

        # The expected status is part of the claim: the provider double only
        # answers the chat shape, so the other surfaces must fail the same way
        # every run - after the plugin has already run.
        endpoints = [
            ("POST /v1/chat/completions", "/v1/chat/completions", 200,
             {"model": "spike/fast", "messages": [{"role": "user", "content": "ping"}]}),
            ("POST /v1/completions", "/v1/completions", 404,
             {"model": "spike/fast", "prompt": "ping"}),
            ("POST /v1/embeddings", "/v1/embeddings", 404,
             {"model": "spike/fast", "input": "ping"}),
            ("POST /v1/messages", "/v1/messages", 404,
             {"model": "spike/fast", "max_tokens": 16,
              "messages": [{"role": "user", "content": "ping"}]}),
            ("POST /v1/responses", "/v1/responses", 404,
             {"model": "spike/fast", "input": "ping"}),
            ("POST /v1/rerank", "/v1/rerank", 500,
             {"model": "spike/fast", "query": "q", "documents": ["d"]}),
        ]
        coverage = {}
        for label, path, expected, body in endpoints:
            since = time.time()
            result = post_path(path, body)
            invoked = plugin_invoked(out_dir, since)
            coverage[label] = {"plugin_invoked": invoked,
                               "status": result.get("status")}
            if not invoked:
                raise AssertionError(f"the plugin was not invoked on {label}")
            if result.get("status") != expected:
                raise AssertionError(f"{label} answered {result.get('status')}, "
                                     f"expected {expected}")
            # The decision itself, not only the invocation: the plugin must see
            # the real candidates and narrow them to the one it chose. The
            # request may still fail afterwards (the provider double only
            # answers the chat shape), but the decision was taken first.
            record = decision_after(out_dir, since)
            if sorted(record["candidates"]) != sorted([A, B]):
                raise AssertionError(f"the plugin saw the wrong candidates on "
                                     f"{label}: {record}")
            if record["selected"] != B:
                raise AssertionError(f"the plugin did not apply its decision on "
                                     f"{label}: {record}")

        # A request addressed to a deployment instead of the model group.
        since = time.time()
        direct = post_path("/v1/chat/completions",
                           {"model": A, "messages": [{"role": "user", "content": "ping"}]})
        invoked = plugin_invoked(out_dir, since)
        coverage["POST /v1/chat/completions (deployment id)"] = {
            "plugin_invoked": invoked,
            "status": direct.get("status")}
        if not invoked:
            raise AssertionError("the plugin was not invoked on the deployment-id request")
        if direct.get("status") != 500:
            raise AssertionError(f"the deployment-id request answered "
                                 f"{direct.get('status')}, expected 500")
        record = decision_after(out_dir, since)
        if record["candidates"] or record["selected"] is not None:
            raise AssertionError(f"the deployment-id request was not refused by "
                                 f"the plugin: {record}")

    report["extension_contract"] = {
        "image": IMAGE,
        "digest": DIGEST,
        "public_api": {
            "module": "litellm.types.router",
            "types": ["RoutingContext", "RoutingPlugin"],
            "plugin_entry_point": "router_settings.plugins: [\"spike_plugin.plugin\"]",
            "context_fields": ["raw_messages", "structured_messages", "candidate_models",
                               "metadata", "signals"],
            "candidate_identity": "litellm_params.model of the deployments in the model group",
            "observed_candidates": sorted(first["candidates"]),
        },
        "endpoint_coverage": coverage,
        "alias_request": {"status": served.get("status"), "selected": first["selected"]},
    }


def run_identity(report: dict) -> None:
    """Two deployments of one model group that share a provider model."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    shared = "openai/spike-shared"
    # Two deployments of one group, both carrying the same provider model:
    # the shipped catalogue maps two aliases to one provider model, so this is
    # the shape the plugin must be honest about.
    models = [FIT.model("spike/fast", "a", underlying="spike-shared"),
              FIT.model("spike/fast", "b", underlying="spike-shared")]
    states.publish(state(1, {shared: deployment(priority=5)}, max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    cases = {}
    with Proxy("litellm-spike-identity", config(ROUTER, models), out_dir, PLUGIN_ENV):
        before = FIT.call_count_before()
        served = chat()
        FIT.assert_status(served, 200, "shared identity request")
        FIT.no_replay(before, "shared identity request", expect=1)
        records = wait_audit(out_dir, 1)
        candidates = records[0]["candidates"]
        identities = sorted(set(candidates))
        if len(candidates) != 2:
            raise AssertionError(f"the group did not reach the plugin as two "
                                 f"candidate entries: {candidates}")
        if identities != [shared]:
            raise AssertionError(f"the two deployments did not collapse into one identity: {candidates}")
        lanes = upstream_lanes()
        cases["one_identity_for_two_deployments"] = {
            "deployments_in_the_group": 2,
            "candidate_identities": identities,
            "distinct_identities": len(identities),
            "candidate_entries": len(candidates),
            "served_lane": lanes[-1] if lanes else "",
        }

        # The identity is exhausted: the plugin cannot keep one of the two
        # deployments, so the whole group is out.
        states.publish(state(2, {shared: deployment(priority=5, weekly=0)},
                            max_age_seconds=600))
        wait_current(out_dir, 2)
        before = FIT.call_count_before()
        refused = chat()
        FIT.no_replay(before, "excluded identity", expect=0)
        FIT.assert_status(refused, 500, "excluded identity")
        cases["an_excluded_identity_takes_out_the_whole_group"] = {
            "status": refused.get("status"),
            "upstream_calls": FIT.STATE.count() - before,
        }

    report["identity"] = cases


def run_hard_constraints(report: dict) -> None:
    """Hard constraints before preferences, and the no-route behaviour."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    cases = {}

    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-constraints", config(ROUTER), out_dir, PLUGIN_ENV):
        before = FIT.call_count_before()
        preferred = chat()
        FIT.assert_status(preferred, 200, "priority preference")
        FIT.no_replay(before, "priority preference", expect=1)
        lane = upstream_lanes()[-1]
        if lane != "b":
            raise AssertionError(f"the priority order was not honoured: {lane}")
        cases["priority_preference"] = {"lane": lane, "selected": B}

        states.publish(state(2, {A: deployment(priority=10),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        wait_current(out_dir, 2)
        before = FIT.call_count_before()
        moved = chat()
        FIT.assert_status(moved, 200, "quota exhausted")
        FIT.no_replay(before, "quota exhausted", expect=1)
        lane = upstream_lanes()[-1]
        if lane != "a":
            raise AssertionError(f"the exhausted route was not left: {lane}")
        cases["quota_exhausted_moves_route"] = {"lane": lane, "selected": A}

        # An unobserved quota is not a known quota: the route it guards is not
        # eligible, and the route that is known to have quota stays.
        states.publish(state(3, {A: deployment(priority=10, status="unknown"),
                                 B: deployment(priority=5)}, max_age_seconds=600))
        wait_current(out_dir, 3)
        before = FIT.call_count_before()
        unknown = chat()
        FIT.assert_status(unknown, 200, "unknown quota")
        FIT.no_replay(before, "unknown quota", expect=1)
        lane = upstream_lanes()[-1]
        if lane != "b":
            raise AssertionError(f"a route with an unknown quota was used: {lane}")
        cases["unknown_quota_moves_route"] = {"lane": lane, "selected": B}

        states.publish(state(4, {A: deployment(weekly=0), B: deployment(weekly=0)},
                            max_age_seconds=600))
        wait_current(out_dir, 4)
        before = FIT.call_count_before()
        refused = chat()
        FIT.no_replay(before, "no eligible candidate", expect=0)
        FIT.assert_status(refused, 500, "no eligible candidate")
        if "No deployments left after routing-plugin filtering" not in str(refused.get("body")):
            raise AssertionError(f"the refusal did not name the reason: {refused}")
        cases["no_eligible_candidate"] = {"status": refused.get("status"),
                                           "upstream_calls": FIT.STATE.count() - before,
                                           "body": str(refused.get("body"))[:200]}

    report["hard_constraints"] = cases


def run_no_escape(report: dict) -> None:
    """No default-model, retry or failover escape from the candidate set."""
    cases = {}

    out_dir = new_out_dir()
    states = StateFile(out_dir)
    router = dict(ROUTER)
    router["default_model"] = "spike/fast"
    states.publish(state(1, {A: deployment(weekly=0), B: deployment(weekly=0)},
                        max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-default", config(router), out_dir, PLUGIN_ENV):
        before = FIT.call_count_before()
        refused = chat()
        FIT.no_replay(before, "default model escape", expect=0)
        FIT.assert_status(refused, 500, "default model escape")
        cases["default_model"] = {"status": refused.get("status"),
                                  "upstream_calls": FIT.STATE.count() - before}

    for retries in (0, 1):
        out_dir = new_out_dir()
        states = StateFile(out_dir)
        states.publish(state(1, {A: deployment(priority=10),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        FIT.control(a="down503", b="ok")
        router = dict(ROUTER)
        router["num_retries"] = retries
        before = FIT.call_count_before()
        with Proxy(f"litellm-spike-retry-{retries}", config(router), out_dir, PLUGIN_ENV):
            failed = chat()
            time.sleep(1.0)
            lanes = upstream_lanes()[before:]
        cases[f"num_retries_{retries}"] = {
            "status": failed.get("status"),
            "upstream_lanes": lanes,
            "escaped_to_the_excluded_route": "b" in lanes,
        }
        if "b" in lanes:
            raise AssertionError(f"the retry escaped to the excluded route: {lanes}")
        if len(lanes) != retries + 1:
            raise AssertionError(f"expected {retries + 1} upstream call(s), saw {lanes}")
        FIT.assert_status(failed, 503, f"num_retries {retries}")

    report["no_escape"] = cases


def routing_strategy_names() -> list[str]:
    """The routing strategies the pinned image offers.

    The image is asked directly: the list is evidence for the claim that the
    Router has no priority-based strategy of its own, so the priority order
    of #17 can only live in the plugin.
    """
    code = "from litellm.types.router import RoutingStrategyName; print(RoutingStrategyName)"
    done = subprocess.run(["docker", "run", "--rm", "--entrypoint", "python", IMAGE,
                           "-c", code], capture_output=True, text=True, timeout=180)
    if done.returncode != 0:
        raise AssertionError(f"the image did not answer the strategy question: {done.stderr[:200]}")
    names = re.findall(r"'([^']+)'", done.stdout)
    if not names:
        raise AssertionError(f"the image reported no routing strategy: {done.stdout[:200]}")
    if any("priorit" in name for name in names):
        # The Router of the pinned image has no priority-based strategy, so
        # the priority order of #17 can only live in the plugin.
        raise AssertionError(f"the image offers a priority strategy after all: {names}")
    return names


def run_fallbacks(report: dict) -> None:
    """LiteLLM's own fallback and order cannot bypass the decision.

    The plugin narrows the candidate set to one deployment, so the Router has
    no second candidate of that group to fail over to. The escape that is
    left is a cross-group fallback: it replays the request to another model
    group, and the plugin has to run again for that group.
    """
    cases = {}
    models = [FIT.model("spike/fast", "a", underlying="spike-upstream-a"),
              FIT.model("spike/other", "b", underlying="spike-upstream-b")]
    router = dict(ROUTER)
    router["fallbacks"] = [{"spike/fast": ["spike/other"]}]

    # The fallback group is eligible: the request is replayed to the other
    # group, so the fallback is a replay across providers.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, {A: deployment(priority=10), B: deployment(priority=5)},
                        max_age_seconds=600))
    FIT.control(a="rate429", b="ok")
    before = FIT.call_count_before()
    with Proxy("litellm-spike-fallback", config(router, models), out_dir, PLUGIN_ENV):
        replayed = chat()
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, 2)
    cases["cross_group_fallback"] = {
        "status": replayed.get("status"),
        "upstream_lanes": lanes,
        "decisions": [record["selected"] for record in records],
        "candidate_sets": [record["candidates"] for record in records],
    }
    if lanes != ["a", "b"]:
        raise AssertionError(f"the cross-group fallback did not replay the request: {lanes}")
    if len(records) != 2 or records[1]["candidates"] != [B]:
        raise AssertionError(f"the plugin did not decide the fallback group: {records}")
    FIT.assert_status(replayed, 200, "cross-group fallback")

    # The fallback group is not eligible: the fallback cannot escape the
    # decision, the request ends without a call to the other group.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(2, {A: deployment(priority=10),
                             B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
    FIT.control(a="rate429", b="ok")
    before = FIT.call_count_before()
    with Proxy("litellm-spike-fallback-blocked", config(router, models), out_dir, PLUGIN_ENV):
        blocked = chat()
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
    cases["fallback_blocked_by_the_decision"] = {
        "status": blocked.get("status"),
        "upstream_lanes": lanes,
    }
    if lanes != ["a"]:
        raise AssertionError(f"the fallback escaped the decision: {lanes}")
    if "routing-plugin filtering" not in json.dumps(blocked.get("body", {})):
        raise AssertionError(f"the blocked fallback did not fail closed in the plugin: {blocked}")
    # The client sees the original error of the first group; the fallback
    # group failed closed in the plugin and was never called.
    FIT.assert_status(blocked, 429, "blocked fallback")

    report["fallbacks"] = cases
    report["routing_strategies"] = routing_strategy_names()


def run_priority(report: dict) -> None:
    """The native priority routing group of the pinned image.

    The image offers a routing group with `routing_strategy: "priority"` and
    `model_priorities`. The group puts the deployments of several model groups
    into one candidate set, so the plugin decides between them - and LiteLLM's
    own priority numbers do not. When the decided deployment fails, LiteLLM
    fails over inside the group and replays the request.
    """
    cases = {}
    models = [FIT.model("spike/fast", "a", underlying="spike-upstream-a"),
              FIT.model("spike/other", "b", underlying="spike-upstream-b")]

    def group_router(priorities: dict[str, int]) -> dict:
        router = dict(ROUTER)
        router["routing_groups"] = [{
            "group_name": "spike/priority",
            "models": ["spike/fast", "spike/other"],
            "routing_strategy": "priority",
            "model_priorities": priorities,
        }]
        return router

    # The plugin sees the deployments of both model groups, and its own order
    # decides - the priority numbers of LiteLLM do not.
    for label, priorities in (("first", {"spike/fast": 1, "spike/other": 2}),
                              ("swapped", {"spike/fast": 2, "spike/other": 1})):
        out_dir = new_out_dir()
        states = StateFile(out_dir)
        states.publish(state(1, {A: deployment(priority=10), B: deployment(priority=5)},
                            max_age_seconds=600))
        FIT.control(a="ok", b="ok")
        before = FIT.call_count_before()
        with Proxy("litellm-spike-priority", config(group_router(priorities), models),
                   out_dir, PLUGIN_ENV):
            served = chat("spike/priority")
            time.sleep(1.0)
            lanes = upstream_lanes()[before:]
            records = wait_audit(out_dir, 1)
        cases[f"the_plugin_decides_the_group_{label}"] = {
            "status": served.get("status"),
            "upstream_lanes": lanes,
            "model_priorities": priorities,
            "candidates": records[0]["candidates"],
            "selected": records[0]["selected"],
        }
        if sorted(records[0]["candidates"]) != sorted([A, B]):
            raise AssertionError(f"the group did not reach the plugin as one set: {records}")
        if records[0]["selected"] != B:
            raise AssertionError(f"the plugin's order did not decide the group: {records}")
        if lanes != ["b"]:
            raise AssertionError(f"the decided deployment was not the one called: {lanes}")
        FIT.assert_status(served, 200, f"priority group {label}")

    # The decided deployment fails: LiteLLM fails over inside the group and
    # replays the request - to the same deployment, because the plugin
    # decides it again.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(2, {A: deployment(priority=10), B: deployment(priority=5)},
                        max_age_seconds=600))
    FIT.control(a="ok", b="down503")
    before = FIT.call_count_before()
    with Proxy("litellm-spike-priority-replay", config(group_router(
            {"spike/fast": 1, "spike/other": 2}), models), out_dir, PLUGIN_ENV):
        replayed = chat("spike/priority")
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, 2)
    cases["the_priority_failover_replays_the_request"] = {
        "status": replayed.get("status"),
        "upstream_lanes": lanes,
        "decisions": [record["selected"] for record in records],
    }
    if len(lanes) != 2:
        raise AssertionError(f"the priority failover did not replay the request once: {lanes}")
    if set(lanes) != {"b"}:
        raise AssertionError(f"the replay left the decided deployment: {lanes}")
    if len(records) != 2 or any(record["selected"] != B for record in records):
        raise AssertionError(f"the plugin did not decide the deployment twice: {records}")
    FIT.assert_status(replayed, 503, "priority failover")

    # The excluded deployment stays out of the failover.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(3, {A: deployment(priority=10, weekly=0),
                             B: deployment(priority=5)}, max_age_seconds=600))
    FIT.control(a="ok", b="down503")
    before = FIT.call_count_before()
    with Proxy("litellm-spike-priority-excluded", config(group_router(
            {"spike/fast": 1, "spike/other": 2}), models), out_dir, PLUGIN_ENV):
        excluded = chat("spike/priority")
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, 2)
    cases["the_excluded_deployment_stays_out"] = {
        "status": excluded.get("status"),
        "upstream_lanes": lanes,
        "decisions": [record["selected"] for record in records],
    }
    if "a" in lanes:
        raise AssertionError(f"the failover called the excluded deployment: {lanes}")
    if len(lanes) != 2 or set(lanes) != {"b"}:
        raise AssertionError(f"the failover did not replay the request once: {lanes}")
    if len(records) != 2 or any(record["selected"] != B for record in records):
        raise AssertionError(f"the plugin did not decide the deployment twice: {records}")
    FIT.assert_status(excluded, 503, "excluded deployment")

    report["priority_groups"] = cases


def run_bypass(report: dict) -> None:
    """A request that names a deployment instead of a model group."""
    cases = {}
    # The guardrail is on by default: the plugin refuses a request it cannot
    # filter, so no knob is set here.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    env = dict(PLUGIN_ENV)
    before = FIT.call_count_before()
    with Proxy("litellm-spike-bypass-default", config(ROUTER), out_dir, env):
        direct = post_path("/v1/chat/completions",
                           {"model": A, "messages": [{"role": "user", "content": "ping"}]})
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
    cases["plugin_refuses_empty_candidates"] = {
        "status": direct.get("status"),
        "upstream_lanes": lanes,
        "dispatched": bool(lanes),
    }
    if lanes:
        raise AssertionError(f"the refusal still dispatched the request: {lanes}")
    FIT.assert_status(direct, 500, "refused empty candidates")

    # The guardrail disabled: the plugin's decision is ignored and the
    # provider is called. This is what the guardrail is there to prevent.
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    env = dict(PLUGIN_ENV)
    env["SPIKE_REJECT_EMPTY"] = "0"
    before = FIT.call_count_before()
    with Proxy("litellm-spike-bypass-open", config(ROUTER), out_dir, env):
        direct = post_path("/v1/chat/completions",
                           {"model": A, "messages": [{"role": "user", "content": "ping"}]})
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
    cases["guardrail_disabled"] = {
        "status": direct.get("status"),
        "upstream_lanes": lanes,
        "dispatched": bool(lanes),
    }
    if not lanes:
        raise AssertionError("the named deployment was not served at all")
    FIT.assert_status(direct, 200, "plugin decision ignored")

    report["bypass_paths"] = cases


def run_fail_closed(report: dict) -> None:
    """Plugin failure and missing, stale or corrupt state."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    cases = {}

    states.publish(state(1, both_ok(), max_age_seconds=600))
    env = dict(PLUGIN_ENV)
    env["SPIKE_FAIL_MODE"] = "raise"
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-raise", config(ROUTER), out_dir, env):
        before = FIT.call_count_before()
        failed = chat()
        FIT.no_replay(before, "plugin raised", expect=0)
        FIT.assert_status(failed, 500, "plugin raised")
        cases["plugin_raised"] = {"status": failed.get("status"),
                                   "upstream_calls": FIT.STATE.count() - before}

    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-state", config(ROUTER), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        states.publish_raw("{not json")
        time.sleep(1.0)
        before = FIT.call_count_before()
        corrupt = chat()
        FIT.no_replay(before, "corrupt state", expect=0)
        FIT.assert_status(corrupt, 500, "corrupt state")
        cases["corrupt_state"] = {"status": corrupt.get("status"),
                                   "upstream_calls": FIT.STATE.count() - before}

        states.publish(state(2, both_ok(), max_age_seconds=600))
        wait_current(out_dir, 2)
        states.publish(state(3, both_ok(), observed_at=datetime.now(timezone.utc) - timedelta(hours=1),
                            max_age_seconds=600))
        wait_current(out_dir, 3)
        before = FIT.call_count_before()
        stale = chat()
        FIT.no_replay(before, "stale state", expect=0)
        FIT.assert_status(stale, 500, "stale state")
        cases["stale_state"] = {"status": stale.get("status"),
                                 "upstream_calls": FIT.STATE.count() - before}

        states.path.unlink()
        time.sleep(1.0)
        before = FIT.call_count_before()
        missing = chat()
        FIT.no_replay(before, "missing state", expect=0)
        FIT.assert_status(missing, 500, "missing state")
        cases["missing_state"] = {"status": missing.get("status"),
                                   "upstream_calls": FIT.STATE.count() - before}
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-rollback", config(ROUTER), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        states.publish(state(2, both_ok(), max_age_seconds=600))
        wait_current(out_dir, 2)
        states.publish(state(1, both_ok(), max_age_seconds=600))
        wait_current_error(out_dir, "rollback")
        before = FIT.call_count_before()
        rolled = chat()
        FIT.no_replay(before, "rolled back state", expect=0)
        FIT.assert_status(rolled, 500, "rolled back state")
        cases["rolled_back_state"] = {"status": rolled.get("status"),
                                      "upstream_calls": FIT.STATE.count() - before}

        states.publish(state(3, both_ok(), max_age_seconds=600))
        wait_current(out_dir, 3)
        states.publish(state(3, {A: deployment(priority=10), B: deployment(priority=5)},
                            max_age_seconds=600))
        wait_current_error(out_dir, "same version")
        before = FIT.call_count_before()
        changed = chat()
        FIT.no_replay(before, "state changed under the same version", expect=0)
        FIT.assert_status(changed, 500, "state changed under the same version")
        cases["state_changed_under_the_same_version"] = {
            "status": changed.get("status"),
            "upstream_calls": FIT.STATE.count() - before}

        future = state(4, both_ok(),
                       observed_at=datetime.now(timezone.utc) + timedelta(minutes=5),
                       max_age_seconds=600)
        states.publish(future)
        wait_current(out_dir, 4)
        before = FIT.call_count_before()
        ahead = chat()
        FIT.no_replay(before, "observation from the future", expect=0)
        FIT.assert_status(ahead, 500, "observation from the future")
        cases["observation_from_the_future"] = {
            "status": ahead.get("status"),
            "upstream_calls": FIT.STATE.count() - before}

    report["fail_closed"] = cases


def run_coherence(report: dict) -> None:
    """One coherent snapshot per decision, and no request-path file I/O."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-coherence", config(ROUTER), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        with ThreadPoolExecutor(max_workers=4) as pool:
            background = [pool.submit(chat) for _ in range(12)]
            for index in range(10):
                version = 2 + index
                deployments = {A: deployment(priority=10), B: deployment(priority=5)}
                if version % 2 == 0:
                    deployments[B] = deployment(priority=5, weekly=0)
                states.publish(state(version, deployments, max_age_seconds=600))
                wait_current(out_dir, version)
                chat()
            for future in background:
                future.result()
        records = wait_audit(out_dir, 22)
        # The audit is flushed asynchronously: give the last record time to
        # land in full, then insist on the exact number of decisions the
        # scenario makes (12 concurrent + 10 sequential turns).
        time.sleep(0.5)
        records = read_jsonl(out_dir / "audit.jsonl")
        if len(records) != 22:
            raise AssertionError(f"the scenario did not take exactly 22 decisions: "
                                 f"{len(records)}")
        mixed = []
        for record in records:
            expected = A if record["state_version"] % 2 == 0 else B
            if record["selected"] != expected:
                mixed.append(record)
        if mixed:
            raise AssertionError(f"a decision did not match its own snapshot: {mixed}")
        # Version 1 is the baseline, published before the concurrent experiment
        # starts; the coverage requirement is about the versions the
        # experiment publishes itself.
        published = set(range(2, 12))
        seen = {record["state_version"] for record in records}
        missing = published - seen
        if missing:
            raise AssertionError(f"a published version took no decision: {sorted(missing)}")
        phantom = seen - published - {1}
        if phantom:
            raise AssertionError(f"a decision used a version that was never "
                                 f"published: {sorted(phantom)}")
        reads = read_jsonl(out_dir / "reads.jsonl")
        request_reads = max((record.get("request_file_reads", 0) for record in records),
                            default=0)
        if request_reads:
            raise AssertionError(f"the request path read a file: {request_reads}")
        if not reads:
            raise AssertionError("the poller never read the state file")

    # The request path cannot make a quota call even by accident: the plugin
    # module imports no network client at all.
    source = (PLUGIN_DIR / "spike_plugin.py").read_text(encoding="utf-8")
    for banned in ("import requests", "import httpx", "import urllib", "import socket",
                   "import aiohttp", "import http"):
        if banned in source:
            raise AssertionError(f"the plugin module imports a network client: {banned}")

    report["coherence"] = {
        "decisions": len(records),
        "versions_seen": sorted({record["state_version"] for record in records}),
        "mixed_snapshot_decisions": len(mixed),
        "request_path_file_reads": request_reads,
        "state_reads_by_the_poller": len(reads),
        "plugin_imports_no_http_client": True,
    }


def run_affinity(report: dict) -> None:
    """Affinity and leases: plugin pins, native affinity, transitions, restart."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    cases = {}
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-affinity", config(ROUTER), out_dir, PLUGIN_ENV):
        first = chat(session="s1")
        FIT.assert_status(first, 200, "first turn of a session")
        records = wait_audit(out_dir, 1)
        pinned = records[0]["selected"]
        pinned_lane = "a" if pinned == A else "b"

        before = FIT.call_count_before()
        with ThreadPoolExecutor(max_workers=8) as pool:
            futures = [pool.submit(chat, "spike/fast", "s1") for _ in range(8)]
            results = [future.result() for future in futures]
        lanes = upstream_lanes()[before:]
        for result in results:
            FIT.assert_status(result, 200, "concurrent turn of a session")
        if len(lanes) != 8:
            raise AssertionError(f"not every concurrent turn reached the upstream: {lanes}")
        if set(lanes) != {pinned_lane}:
            raise AssertionError(f"concurrent turns disagreed on the route: {lanes}")
        cases["concurrent_turns"] = {"turns": len(lanes), "lanes": sorted(set(lanes)),
                                     "pinned": pinned}

        states.publish(state(2, {A: deployment(priority=10),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        wait_current(out_dir, 2)
        moved = chat(session="s1")
        FIT.assert_status(moved, 200, "durable transition")
        records = wait_audit(out_dir, 10)
        decision = records[-1]
        if decision["selected"] != A or not decision["affinity_dropped"]:
            raise AssertionError(f"the session did not move off the exhausted route: {decision}")
        cases["durable_transition"] = {"selected": decision["selected"],
                                      "affinity_dropped": decision["affinity_dropped"]}

        states.publish(state(3, {A: deployment(priority=10, health="unknown"),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        wait_current(out_dir, 3)
        held = chat(session="s1")
        FIT.assert_status(held, 200, "transient transition")
        records = wait_audit(out_dir, 11)
        decision = records[-1]
        if decision["selected"] != A or not decision["affinity_influenced"]:
            raise AssertionError(f"the transient observation moved the session: {decision}")
        cases["transient_transition"] = {"selected": decision["selected"],
                                         "affinity_influenced": decision["affinity_influenced"]}

        # The pinned deployment's quota becomes unknown: also a transient
        # elimination, so the #19 rule holds the pin - a session is not moved
        # for missing information. The Go selector does the same
        # (`heldThroughTransient` in internal/routing/affinity.go).
        states.publish(state(4, {A: deployment(priority=10, status="unknown"),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        wait_current(out_dir, 4)
        unknown = chat(session="s1")
        FIT.assert_status(unknown, 200, "unknown quota transition")
        records = wait_audit(out_dir, 12)
        decision = records[-1]
        if decision["selected"] != A or not decision["affinity_influenced"]:
            raise AssertionError(f"the unknown quota moved the session: {decision}")
        cases["unknown_quota_transition"] = {"selected": decision["selected"],
                                             "affinity_influenced": decision["affinity_influenced"]}

    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    router = dict(ROUTER)
    router["optional_pre_call_checks"] = ["session_affinity"]
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-native-affinity", config(router), out_dir, PLUGIN_ENV):
        chat(session="s2")
        wait_audit(out_dir, 1)
        states.publish(state(2, {A: deployment(priority=10),
                                 B: deployment(priority=5, weekly=0)}, max_age_seconds=600))
        wait_current(out_dir, 2)
        before = FIT.call_count_before()
        after = chat(session="s2")
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, 2)
        cases["native_session_affinity"] = {
            "status": after.get("status"),
            "plugin_selected": records[-1]["selected"],
            "excluded_route": B,
            "upstream_lanes": lanes,
            "escaped_to_excluded_route": "b" in lanes,
        }
        if "b" in lanes:
            raise AssertionError(f"the native affinity reached the excluded route: {lanes}")
        FIT.assert_status(after, 500, "native session affinity")

    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-restart", config(ROUTER), out_dir, PLUGIN_ENV):
        chat(session="s3")
        wait_audit(out_dir, 1)
    with Proxy("litellm-spike-restart-2", config(ROUTER), out_dir, PLUGIN_ENV):
        after = chat(session="s3")
        FIT.assert_status(after, 200, "restarted proxy")
        records = wait_audit(out_dir, 2)
        if records[-1]["pinned"] is not None:
            raise AssertionError(f"the pin survived the restart: {records[-1]}")
        if records[-1]["selected"] != B:
            raise AssertionError(f"the restarted proxy did not re-select the "
                                 f"eligible route: {records[-1]}")
        cases["restart"] = {"pin_survived": False,
                             "selected": records[-1]["selected"]}

    report["affinity"] = cases


def run_override(report: dict) -> None:
    """Manual override: honoured when valid, rejected when it breaks a constraint."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    cases = {}
    states.publish(state(1, both_ok(), manual_override={"deployment": A},
                        max_age_seconds=600))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-spike-override", config(ROUTER), out_dir, PLUGIN_ENV):
        served = chat()
        FIT.assert_status(served, 200, "manual override")
        records = wait_audit(out_dir, 1)
        if records[0]["selected"] != A:
            raise AssertionError(f"the manual override was not applied: {records[0]}")
        cases["valid_override"] = {"selected": records[0]["selected"]}

        states.publish(state(2, {A: deployment(priority=10, weekly=0),
                                 B: deployment(priority=5)},
                            manual_override={"deployment": A}, max_age_seconds=600))
        wait_current(out_dir, 2)
        before = FIT.call_count_before()
        rejected = chat()
        FIT.no_replay(before, "invalid override", expect=0)
        records = wait_audit(out_dir, 2)
        if not records[-1]["manual_override_rejected"]:
            raise AssertionError(f"an invalid override was not rejected: {records[-1]}")
        FIT.assert_status(rejected, 500, "invalid override")
        cases["invalid_override"] = {"status": rejected.get("status"),
                                      "upstream_calls": FIT.STATE.count() - before,
                                      "rejected": records[-1]["manual_override_rejected"]}

        # A session that holds a viable lease is not moved by an override: the
        # override is refused, the way the Go selector refuses it
        # (`overrideAffinityConflict`).
        states.publish(state(3, both_ok(), max_age_seconds=600))
        wait_current(out_dir, 3)
        leased = chat(session="s1")
        FIT.assert_status(leased, 200, "session turn before the override")
        records = wait_audit(out_dir, 3)
        if records[-1]["selected"] != B:
            raise AssertionError(f"the session did not take the preferred route: {records[-1]}")

        states.publish(state(4, both_ok(), manual_override={"deployment": A},
                            max_age_seconds=600))
        wait_current(out_dir, 4)
        before = FIT.call_count_before()
        conflicted = chat(session="s1")
        FIT.no_replay(before, "override conflicting with the lease", expect=0)
        FIT.assert_status(conflicted, 500, "override conflicting with the lease")
        records = wait_audit(out_dir, 4)
        if not records[-1]["manual_override_rejected"]:
            raise AssertionError(f"the conflicting override was not refused: {records[-1]}")
        cases["override_conflicts_with_the_lease"] = {
            "status": conflicted.get("status"),
            "upstream_calls": FIT.STATE.count() - before,
            "rejected": records[-1]["manual_override_rejected"],
            "reasons": records[-1]["reasons"]}

    report["manual_override"] = cases


def run_safety(report: dict) -> None:
    """No replay, no payload mutation, no mid-stream switch."""
    out_dir = new_out_dir()
    states = StateFile(out_dir)
    states.publish(state(1, both_ok(), max_age_seconds=600))
    FIT.control(a="ok", b="stream_partial")
    messages = [{"role": "user", "content": "ping"}]
    tools = [{"type": "function", "function": {"name": "write_file",
                                                 "parameters": {"type": "object", "properties": {}}}}]
    with Proxy("litellm-spike-safety", config(ROUTER), out_dir, PLUGIN_ENV):
        before = FIT.call_count_before()
        streamed = FIT.post({"model": "spike/fast", "messages": messages, "tools": tools,
                             "stream": True}, stream=True)
        FIT.no_replay(before, "partial stream", expect=1)
        calls = FIT.STATE.snapshot()["calls"]
        seen = calls[-1]["body"]
        if seen.get("messages") != messages:
            raise AssertionError(f"the provider saw different messages: {seen.get('messages')}")
        if seen.get("tools") != tools:
            raise AssertionError(f"the provider saw different tools: {seen.get('tools')}")
        records = wait_audit(out_dir, 1)
        events = streamed.get("events") or []
        if events != ["chunk", "chunk", "chunk", "error", "[DONE]"]:
            raise AssertionError(f"unexpected SSE sequence: {events}")
        FIT.assert_status(streamed, 200, "partial stream")

    report["inference_safety"] = {
        "stream_events": streamed.get("events"),
        "stream_status": streamed.get("status"),
        "upstream_calls": 1,
        "messages_unchanged": True,
        "tools_unchanged": True,
        "plugin_state_version": records[0]["state_version"],
    }


def main() -> int:
    scenarios = [("contract", run_extension_contract), ("identity", run_identity),
                 ("constraints", run_hard_constraints),
                 ("escape", run_no_escape), ("fallbacks", run_fallbacks),
                 ("priority", run_priority),
                 ("bypass", run_bypass),
                 ("fail_closed", run_fail_closed), ("coherence", run_coherence),
                 ("affinity", run_affinity), ("override", run_override),
                 ("safety", run_safety)]
    only = {name for name in os.environ.get("SPIKE_ONLY", "").split(",") if name}
    unknown = sorted(only - {name for name, _ in scenarios})
    if unknown:
        # A typo must not look like a successful partial run.
        print(f"unknown SPIKE_ONLY scenario(s): {', '.join(unknown)}", file=sys.stderr)
        return 2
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

    server, thread = FIT.start_stub()
    report = {
        "issue": "gazon1/quota-router#137",
        "image": IMAGE,
        "digest": DIGEST,
        "litellm_version": "1.110.0",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "disclaimer": "Test-only configs; no production config, credential or runtime dependency was changed.",
    }
    try:
        for name, scenario in scenarios:
            if only and name not in only:
                continue
            scenario(report)
        report["status"] = "PARTIAL" if only else "PASS"
        if only:
            report["scenarios_run"] = sorted(only)
    except Exception as exc:  # noqa: BLE001 - the report records the failure
        report["status"] = "FAIL"
        report["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        report["finished_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        # A partial run (SPIKE_ONLY) never overwrites the canonical
        # fixture: the committed report must describe a full run.
        path = PARTIAL_REPORT if only else REPORT
        report["partial_run"] = bool(only)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(FIT.stable(report), indent=2, sort_keys=True) + '\n',
                        encoding="utf-8")
        print(f"wrote {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
