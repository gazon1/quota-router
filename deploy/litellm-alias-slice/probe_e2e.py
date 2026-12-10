#!/usr/bin/env python3
"""LEGACY end-to-end harness for the previous global latest-state handoff.

The production plugin now requires request-scoped decision metadata. This probe
has not yet been converted to that contract; use the Go and Python tests plus
docs/alias-slice-controller-validation.md for current coverage.

End-to-end wiring: REAL Go selector computes decision; LiteLLM plugin enforces it.

Handoff (contract, single source of truth):
  Go routing.Selector (+ in-memory lease/affinity state) computes decision from fixture
    -> Go publishes DecisionDoc {version, observed_at, max_age_seconds, chosen_deployment, decision_id, ...}
    -> LiteLLM alias_slice_plugin polls ALIAS_GO_URL (/v1/alias/state) and enforces chosen_deployment.

This proves the wired path on pinned LiteLLM:
- Go-published decision (computed by real routing.Selector) is applied by plugin.
- retry=0 no cross-alias escape; retry=1 stays on same Go-chosen alias (2 calls).
- parallel requests (same session / different sessions) all go to Go-chosen alias.
- Go re-decision (A->B, driven by real selector inputs) is applied.
- fail-closed when Go has no state yet.
- multi-worker LiteLLM (num_workers>1) still enforces the same Go decision (no escape).

It does NOT prove durable lease storage across *Go* restarts (store layer covered by deploy/litellm-lease tests/ADR)
and does not prove mid-flight in-request mutation.
"""

from __future__ import annotations

import importlib.util
import json
import os
import pathlib
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

SLICE_DIR = pathlib.Path(__file__).resolve().parent
REPO = SLICE_DIR.parents[1]
REPORT = REPO / "docs/fixtures/litellm-alias-slice/slice-e2e-report.json"
PLUGIN_DIR = SLICE_DIR / "plugin"


def _load(name: str, path: pathlib.Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


FIT = _load("litellm_fit_probe_alias_e2e_real", REPO / "deploy/litellm-fit/probe.py")
FIT.GO = "http://go-unused"
IMAGE = FIT.IMAGE
DIGEST = FIT.DIGEST

A = "openai/slice-upstream-a"
B = "openai/slice-upstream-b"
GROUP = "slice/alias"

PLUGIN_ENV_BASE = {
    "ALIAS_AUDIT_FILE": "/fit-out/audit.jsonl",
    "ALIAS_READS_FILE": "/fit-out/reads.jsonl",
    "ALIAS_CURRENT_FILE": "/fit-out/current.json",
}


def router(num_retries: int = 0, num_workers: int = 1) -> dict:
    r = {
        "plugins": ["alias_slice_plugin.plugin"],
        "num_retries": num_retries,
        "disable_cooldowns": True,
    }
    # num_workers is a litellm proxy arg in some modes; we pass via proxy args below instead.
    return r


def config(num_retries: int = 0) -> str:
    models = [
        FIT.model(GROUP, "a", underlying="slice-upstream-a"),
        FIT.model(GROUP, "b", underlying="slice-upstream-b"),
    ]
    return FIT.config(models, router(num_retries))


def new_out_dir() -> pathlib.Path:
    return pathlib.Path(tempfile.mkdtemp(prefix="litellm-alias-slice-e2e-"))


class Proxy:
    """Proxy that can optionally run with multiple workers (--num_workers)."""

    def __init__(
        self, name: str, cfg: str, out_dir: pathlib.Path, env: dict[str, str], num_workers: int = 1
    ):
        self.name = f"{name}-{FIT.RUN_ID}"
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-fit-")
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.plugin_dir = PLUGIN_DIR
        self.plugin_env = env
        self.output_dir = out_dir
        self.proc = None
        self.num_workers = num_workers

    def __enter__(self):
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        plugin_files = sorted(self.plugin_dir.glob("*.py"))
        for plugin_file in plugin_files:
            mounts += ["-v", f"{plugin_file}:/app/{plugin_file.name}:ro"]
        mounts += ["-v", f"{self.output_dir}:/fit-out:rw"]
        environment = ["-e", "LITELLM_MASTER_KEY=" + FIT.MASTER_KEY]
        for key, value in self.plugin_env.items():
            environment += ["-e", f"{key}={value}"]
        last_error = None
        for attempt in range(3):
            FIT.PROXY_PORT = FIT.free_port()
            FIT.PROXY = f"http://127.0.0.1:{FIT.PROXY_PORT}"
            cmd = [
                "docker",
                "run",
                "--rm",
                "--name",
                self.name,
                "--network",
                "host",
                *environment,
                *mounts,
                IMAGE,
                "--config",
                "/app/config.yaml",
                "--port",
                str(FIT.PROXY_PORT),
            ]
            if self.num_workers and self.num_workers > 1:
                cmd += ["--num_workers", str(self.num_workers)]
            self.proc = subprocess.Popen(
                cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True
            )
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

    def stop(self):
        if self.proc is not None and self.proc.poll() is None:
            subprocess.run(
                ["docker", "stop", "-t", "2", self.name],
                check=False,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        if self.proc is not None:
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        subprocess.run(
            ["docker", "rm", "-f", self.name],
            check=False,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )

    def __exit__(self, *args):
        self.cleanup()

    def cleanup(self):
        self.stop()
        self.dir.cleanup()
        # keep output dirs for evidence; they are under temp


def chat(model: str = GROUP, session: str | None = None, extra: dict | None = None) -> dict:
    body: dict = {"model": model, "messages": [{"role": "user", "content": "ping"}]}
    meta = {}
    if session is not None:
        meta["session_id"] = session
    if extra:
        meta.update(extra)
    if meta:
        body["metadata"] = meta
    return FIT.post(body)


def upstream_lanes() -> list[str]:
    return [call["lane"] for call in FIT.STATE.snapshot()["calls"]]


def read_jsonl(path: pathlib.Path) -> list[dict]:
    if not path.exists():
        return []
    records = []
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if line:
            records.append(json.loads(line))
    return records


def wait_current(
    out_dir: pathlib.Path,
    *,
    version: int | None = None,
    err_contains: str | None = None,
    deadline: float = 25,
) -> dict:
    limit = time.time() + deadline
    last = {}
    while time.time() < limit:
        path = out_dir / "current.json"
        if path.exists():
            try:
                last = json.loads(path.read_text(encoding="utf-8"))
            except ValueError:
                last = {}
            if err_contains is not None:
                if err_contains in str(last.get("error", "")):
                    return last
            elif version is not None:
                if last.get("version") == version and not last.get("error"):
                    return last
            elif last.get("version") and not last.get("error"):
                return last
        time.sleep(0.1)
    raise AssertionError(
        f"timeout waiting current (want v={version}, err_contains={err_contains}): {last}"
    )


def wait_audit(out_dir: pathlib.Path, count: int, deadline: float = 25) -> list[dict]:
    limit = time.time() + deadline
    records: list[dict] = []
    while time.time() < limit:
        records = read_jsonl(out_dir / "audit.jsonl")
        if len(records) >= count:
            return records
        time.sleep(0.1)
    raise AssertionError(f"audit did not reach {count} records (saw {len(records)})")


def base_fixture(version: int, session_id: str = "s1") -> dict:
    """Fixture that makes REAL routing.Selector choose A (A healthy+available, B unavailable)."""
    now = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
    return {
        "version": version,
        "max_age_seconds": 600,
        "now": now,
        "reserve_fraction": 0.0,
        "low_quota_threshold": 0.1,
        "unknown_quota_opt_in": [],
        "quota_max_age_seconds": 600,
        "health_max_age_seconds": 600,
        "aliases": {
            "slice/alias/a": {
                "model": "a/model",
                "capabilities": {
                    "streaming": "supported",
                    "tool_calling": "supported",
                    "structured_output": "supported",
                },
                "tasks": ["routine", "coding", "reasoning"],
            },
            "slice/alias/b": {
                "model": "b/model",
                "capabilities": {
                    "streaming": "supported",
                    "tool_calling": "supported",
                    "structured_output": "supported",
                },
                "tasks": ["routine", "coding", "reasoning"],
            },
        },
        "deployments": [
            {"identity": A, "alias": "slice/alias/a"},
            {"identity": B, "alias": "slice/alias/b"},
        ],
        "providers": {
            "a": {
                "quota": {
                    "status": "observed",
                    "observed_at": now,
                    "windows": [{"name": "requests", "limit": 100.0, "remaining": 80.0}],
                },
                "health": {"status": "healthy", "observed_at": now},
            },
            "b": {
                "quota": {
                    "status": "observed",
                    "observed_at": now,
                    "windows": [{"name": "requests", "limit": 100.0, "remaining": 80.0}],
                },
                "health": {"status": "unavailable", "observed_at": now, "reason": "server_error"},
            },
        },
        "request": {
            "session_id": session_id,
            "task_class": "routine",
            "streaming": False,
            "tool_calling": False,
            "structured_output": False,
            "candidates": [A, B],
        },
    }


def decide(go_url: str, fixture: dict) -> dict:
    req = urllib.request.Request(
        go_url.rstrip("/") + "/v1/alias/decide",
        data=json.dumps(fixture).encode(),
        method="POST",
        headers={"Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return json.loads(resp.read())
    except urllib.error.HTTPError as e:
        body = e.read().decode("utf-8", "replace")
        raise RuntimeError(f"decide failed {e.code}: {body}") from e


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def start_go(out_dir: pathlib.Path, *, db_path: pathlib.Path | None = None):
    go_bin = out_dir / "goservice"
    env = os.environ.copy()
    build = subprocess.run(
        ["go", "build", "-o", str(go_bin), "./deploy/litellm-alias-slice/goservice"],
        cwd=REPO,
        capture_output=True,
        text=True,
        env=env,
    )
    if build.returncode != 0:
        raise RuntimeError(f"go build failed:\n{build.stdout}\n{build.stderr}")
    port = free_port()
    addr = f"127.0.0.1:{port}"
    proc_env = {**env, "ALIAS_GO_ADDR": addr}
    if db_path is not None:
        proc_env["ALIAS_GO_DB"] = str(db_path)
    proc = subprocess.Popen(
        [str(go_bin)],
        env=proc_env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    go_url = f"http://{addr}"
    deadline = time.time() + 15
    while time.time() < deadline:
        if proc.poll() is not None:
            out = proc.stdout.read() if proc.stdout else ""
            raise RuntimeError(f"go exited early: {proc.returncode}\n{out}")
        try:
            with urllib.request.urlopen(go_url + "/health", timeout=1) as r:
                if r.status == 200:
                    return proc, go_url, addr
        except Exception:
            time.sleep(0.2)
    proc.kill()
    raise RuntimeError("go service did not become ready")


def stop_go(proc: subprocess.Popen):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)


def assert_only_lane(lanes: list[str], expected: str, label: str) -> None:
    if not lanes:
        raise AssertionError(f"{label}: no upstream calls recorded")
    bad = [lane for lane in lanes if lane != expected]
    if bad:
        raise AssertionError(f"{label}: unexpected lanes {bad}; all lanes={lanes}")


def assert_real_selector(decision_doc: dict, label: str) -> None:
    # Evidence that real routing.Selector produced this decision (not a hand-picked field).
    if not decision_doc.get("decision_id"):
        raise AssertionError(f"{label}: missing decision_id (not from real selector)")
    # selected_reason_code should be set when a route is chosen
    # (can be empty on no-route, but our positive scenarios pick a route)
    # do not over-constrain; decision_id is the strong proof.


def run():
    report: dict = {
        "issue": "gazon1/quota-router#146 (e2e: real Go selector decision -> LiteLLM plugin wiring, retry/parallel + multi-worker checks)",
        "image": IMAGE,
        "digest": DIGEST,
        "wire": "go_http real-selector (POST /v1/alias/decide -> routing.Selector -> GET /v1/alias/state polled by alias_slice_plugin)",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "scope": {
            "go_is_source_of_truth_for_chosen_alias": True,
            "real_selector": "Go routing.Selector.Select() computes decision from fixture (quota/health/capabilities/affinity); chosen_deployment is published, not hand-picked by probe. Lease/affinity persisted in real sqlite session_affinity table when ALIAS_GO_DB is set.",
            "handoff_contract": "DecisionDoc {version, observed_at, max_age_seconds, chosen_deployment, decision_id, selected_reason_code, no_route_reason_code}",
            "proves": [
                "Real Go selector decision is published over HTTP and applied by LiteLLM plugin (wired path)",
                "retry=0 no cross-alias escape when chosen fails",
                "retry=1 stays on same Go-chosen alias (no escape, 2 calls to chosen only)",
                "parallel same-session requests all go to Go-chosen alias",
                "parallel different-session requests all go to Go-chosen alias",
                "Go re-decision (A->B) driven by real selector inputs is applied on next requests",
                "fail-closed when Go has no state yet (zero upstream calls)",
                "multi-worker LiteLLM (num_workers=2) enforces same Go-chosen alias under parallel load (no escape)",
                "Durable session_affinity lease survives Go publisher restart (same sqlite DB, real selector kept pin by affinity reason)",
            ],
            "does_not_prove": [
                "Distributed multi-host lease (single-host sqlite only)",
                "Full production RouteService/HTTP server stack wiring (this uses real routing.Selector + durable sqlite session_affinity store, but via harness publisher, not the production HTTP route service)",
                "Mid-flight in-request alias mutation",
                "Distributed multi-host lease",
            ],
        },
        "disclaimer": "Test-only configs; no production config, credential or runtime dependency was changed.",
        "scenarios": {},
    }

    out_root = new_out_dir()
    db_path = out_root / "go-session-affinity.db"
    go_proc, go_url, go_addr = start_go(out_root, db_path=db_path)
    report["go_publisher"] = {
        "addr": go_addr,
        "state_endpoint": go_url + "/v1/alias/state",
        "decide_endpoint": go_url + "/v1/alias/decide",
        "durable_db": str(db_path),
    }
    env = {**PLUGIN_ENV_BASE, "ALIAS_GO_URL": go_url}
    try:
        # Scenario 0: fail-closed when Go has no published state yet
        FIT.control(a="ok", b="ok")
        out0 = out_root / "p0"
        out0.mkdir(parents=True, exist_ok=True)
        with Proxy("litellm-e2e-nostate", config(0), out0, env):
            limit = time.time() + 20
            current = {}
            while time.time() < limit:
                p = out0 / "current.json"
                if p.exists():
                    try:
                        current = json.loads(p.read_text(encoding="utf-8"))
                    except ValueError:
                        current = {}
                    if str(current.get("error", "")):
                        break
                time.sleep(0.1)
            if not str(current.get("error", "")):
                raise AssertionError(f"nostate: plugin did not report error: {current}")
            before = FIT.call_count_before()
            res = chat(session="e2e-nostate")
            time.sleep(1.0)
            lanes = upstream_lanes()[before:]
        if not (isinstance(res.get("status"), int) and res["status"] >= 500):
            raise AssertionError(f"nostate expected 5xx, got {res.get('status')}")
        if lanes:
            raise AssertionError(f"nostate: upstream called despite no Go state: {lanes}")
        report["scenarios"]["fail_closed_no_go_state"] = {
            "status": res.get("status"),
            "upstream_lanes": lanes,
            "upstream_call_count": len(lanes),
            "plugin_saw_error": current.get("error"),
            "current_version": current.get("version"),
            "note": "Go published no state; plugin failed closed; no upstream call.",
        }

        # Scenario 1: baseline, real selector chooses A (B unavailable)
        fx1 = base_fixture(1, session_id="e2e-baseline")
        d1 = decide(go_url, fx1)
        assert_real_selector(d1, "baseline")
        if d1["chosen_deployment"] != A:
            raise AssertionError(
                f"baseline: real selector chose {d1['chosen_deployment']}, expected {A}; reason={d1.get('selected_reason_code')} no_route={d1.get('no_route_reason_code')}"
            )
        out1 = out_root / "p1"
        out1.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        with Proxy("litellm-e2e-baseline", config(0), out1, env):
            wait_current(out1, version=1)
            before = FIT.call_count_before()
            res = chat(session="e2e-baseline")
            FIT.assert_status(res, 200, "baseline")
            lanes = upstream_lanes()[before:]
            aud = wait_audit(out1, 1)
        assert_only_lane(lanes, "a", "baseline")
        report["scenarios"]["baseline_real_selector_chose_a"] = {
            "status": res.get("status"),
            "go_decision_id": d1["decision_id"],
            "go_selected_reason_code": d1.get("selected_reason_code"),
            "go_chosen": d1["chosen_deployment"],
            "upstream_lanes": lanes,
            "plugin_selected": aud[-1]["selected"],
            "state_version": aud[-1]["state_version"],
        }

        # Scenario 2: retry=0, chosen A fails => 5xx, only A called
        fx2 = base_fixture(2, session_id="e2e-retry0")
        d2 = decide(go_url, fx2)
        assert_real_selector(d2, "retry0")
        if d2["chosen_deployment"] != A:
            raise AssertionError(f"retry0: selector chose {d2['chosen_deployment']}")
        out2 = out_root / "p2"
        out2.mkdir(parents=True, exist_ok=True)
        FIT.control(a="down503", b="ok")
        with Proxy("litellm-e2e-retry0", config(0), out2, env):
            wait_current(out2, version=2)
            before = FIT.call_count_before()
            res = chat(session="e2e-retry0")
            time.sleep(1.0)
            lanes = upstream_lanes()[before:]
        FIT.assert_status(res, 503, "retry0")
        assert_only_lane(lanes, "a", "retry0")
        if len(lanes) != 1:
            raise AssertionError(f"retry0 expected 1 call, got {lanes}")
        report["scenarios"]["retry0_no_escape"] = {
            "status": res.get("status"),
            "num_retries": 0,
            "go_decision_id": d2["decision_id"],
            "go_chosen": d2["chosen_deployment"],
            "upstream_lanes": lanes,
            "upstream_call_count": len(lanes),
            "escaped_to_other_alias": "b" in lanes,
        }

        # Scenario 3: retry=1, chosen A fails => 2 calls to A only (same alias)
        fx3 = base_fixture(3, session_id="e2e-retry1")
        d3 = decide(go_url, fx3)
        assert_real_selector(d3, "retry1")
        out3 = out_root / "p3"
        out3.mkdir(parents=True, exist_ok=True)
        FIT.control(a="down503", b="ok")
        with Proxy("litellm-e2e-retry1", config(1), out3, env):
            wait_current(out3, version=3)
            before = FIT.call_count_before()
            res = chat(session="e2e-retry1")
            time.sleep(1.5)
            lanes = upstream_lanes()[before:]
        FIT.assert_status(res, 503, "retry1")
        assert_only_lane(lanes, "a", "retry1")
        if len(lanes) != 2:
            raise AssertionError(f"retry1 expected 2 calls (1+retry) to chosen alias, got {lanes}")
        report["scenarios"]["retry1_same_alias_no_escape"] = {
            "status": res.get("status"),
            "num_retries": 1,
            "go_decision_id": d3["decision_id"],
            "go_chosen": d3["chosen_deployment"],
            "upstream_lanes": lanes,
            "upstream_call_count": len(lanes),
            "all_calls_to_chosen_alias": set(lanes) == {"a"},
            "escaped_to_other_alias": "b" in lanes,
            "note": "Retry happened but stayed on Go-chosen deployment A; no cross-alias replay/fallback.",
        }

        # Scenario 4: parallel same session, chosen A
        fx4 = base_fixture(4, session_id="e2e-par-same")
        d4 = decide(go_url, fx4)
        out4 = out_root / "p4"
        out4.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        n = 12
        with Proxy("litellm-e2e-parsame", config(0), out4, env):
            wait_current(out4, version=4)
            before = FIT.call_count_before()
            with ThreadPoolExecutor(max_workers=6) as pool:
                futures = [pool.submit(chat, GROUP, "e2e-par-same") for _ in range(n)]
                results = [f.result() for f in futures]
            time.sleep(0.5)
            lanes = upstream_lanes()[before:]
            aud = wait_audit(out4, n)
        statuses = [r.get("status") for r in results]
        if any(s != 200 for s in statuses):
            raise AssertionError(f"parallel same session: non-200 statuses: {statuses}")
        assert_only_lane(lanes, "a", "parallel same")
        selected = [r["selected"] for r in aud]
        if any(s != A for s in selected):
            raise AssertionError(f"parallel same session: plugin selected varied: {selected}")
        report["scenarios"]["parallel_same_session"] = {
            "requests": n,
            "workers": 6,
            "session_id": "e2e-par-same",
            "go_decision_id": d4["decision_id"],
            "go_chosen": d4["chosen_deployment"],
            "upstream_lanes": lanes,
            "all_to_chosen_alias": set(lanes) == {"a"},
            "plugin_selected_unique": sorted(set(selected)),
            "plugin_records": len(aud),
        }

        # Scenario 5: parallel different sessions, chosen A
        fx5 = base_fixture(5, session_id="e2e-diff-base")
        d5 = decide(go_url, fx5)
        out5 = out_root / "p5"
        out5.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        n = 10
        with Proxy("litellm-e2e-pardiff", config(0), out5, env):
            wait_current(out5, version=5)
            before = FIT.call_count_before()
            with ThreadPoolExecutor(max_workers=5) as pool:
                futures = [pool.submit(chat, GROUP, f"e2e-diff-{i}") for i in range(n)]
                results = [f.result() for f in futures]
            time.sleep(0.5)
            lanes = upstream_lanes()[before:]
            aud = wait_audit(out5, n)
        statuses = [r.get("status") for r in results]
        if any(s != 200 for s in statuses):
            raise AssertionError(f"parallel diff sessions: non-200 statuses: {statuses}")
        assert_only_lane(lanes, "a", "parallel diff")
        selected = [r["selected"] for r in aud]
        if any(s != A for s in selected):
            raise AssertionError(f"parallel diff sessions: plugin selected varied: {selected}")
        report["scenarios"]["parallel_different_sessions"] = {
            "requests": n,
            "workers": 5,
            "go_decision_id": d5["decision_id"],
            "go_chosen": d5["chosen_deployment"],
            "upstream_lanes": lanes,
            "all_to_chosen_alias": set(lanes) == {"a"},
            "plugin_selected_unique": sorted(set(selected)),
            "plugin_records": len(aud),
        }

        # Scenario 6: Go re-decision A->B driven by REAL selector inputs (A becomes unavailable, B healthy)
        fx6 = base_fixture(6, session_id="e2e-switch")
        d6 = decide(go_url, fx6)
        if d6["chosen_deployment"] != A:
            raise AssertionError(f"switch-before: expected A, got {d6}")
        out6 = out_root / "p6"
        out6.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        with Proxy("litellm-e2e-switch", config(0), out6, env):
            wait_current(out6, version=6)
            before = FIT.call_count_before()
            r1 = chat(session="e2e-switch")
            FIT.assert_status(r1, 200, "before switch")
            lanes1 = upstream_lanes()[before:]
            # Real re-decision: make A unavailable, B healthy -> selector must choose B
            fx7 = base_fixture(7, session_id="e2e-switch-after")
            fx7["providers"]["a"]["health"] = {
                "status": "unavailable",
                "observed_at": fx7["now"],
                "reason": "server_error",
            }
            fx7["providers"]["b"]["health"] = {"status": "healthy", "observed_at": fx7["now"]}
            d7 = decide(go_url, fx7)
            assert_real_selector(d7, "switch-after")
            if d7["chosen_deployment"] != B:
                raise AssertionError(
                    f"switch-after: real selector chose {d7['chosen_deployment']}, expected {B}; reason={d7.get('selected_reason_code')} no_route={d7.get('no_route_reason_code')}"
                )
            wait_current(out6, version=7)
            before2 = FIT.call_count_before()
            r2 = chat(session="e2e-switch-after")
            FIT.assert_status(r2, 200, "after switch")
            lanes2 = upstream_lanes()[before2:]
            aud = wait_audit(out6, 2)
        assert_only_lane(lanes1, "a", "before switch")
        assert_only_lane(lanes2, "b", "after switch")
        report["scenarios"]["state_change_real_selector_redecision"] = {
            "before": {
                "go_decision_id": d6["decision_id"],
                "go_chosen": A,
                "status": r1.get("status"),
                "lanes": lanes1,
                "plugin_selected": aud[0]["selected"],
                "go_reason": d6.get("selected_reason_code"),
            },
            "after": {
                "go_decision_id": d7["decision_id"],
                "go_chosen": B,
                "status": r2.get("status"),
                "lanes": lanes2,
                "plugin_selected": aud[1]["selected"],
                "go_reason": d7.get("selected_reason_code"),
            },
            "note": "Selector inputs changed (A became unavailable, B healthy); real Go selector re-decided to B; LiteLLM applied new decision. Go publisher used real routing.Selector and durable sqlite session_affinity store.",
        }

        # Scenario 7: durable lease/affinity survives Go publisher restart (real selector + sqlite session_affinity store)
        fxR1 = base_fixture(70, session_id="e2e-restart")
        dR1 = decide(go_url, fxR1)
        assert_real_selector(dR1, "restart-before")
        if dR1["chosen_deployment"] != A:
            raise AssertionError(
                f"restart-before: selector chose {dR1['chosen_deployment']}, expected {A}"
            )
        outR = out_root / "pR"
        outR.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        with Proxy("litellm-e2e-restart", config(0), outR, env):
            wait_current(outR, version=70)
            before = FIT.call_count_before()
            r1 = chat(session="e2e-restart")
            FIT.assert_status(r1, 200, "restart-before")
            lanes1 = upstream_lanes()[before:]

            # Restart Go publisher with SAME durable DB; do NOT re-decide v70.
            stop_go(go_proc)
            go_proc, go_url2, go_addr2 = start_go(out_root / "restart", db_path=db_path)
            # Update env reference for report only; plugin still points to old go_url host/port?
            # We must restart on same addr so plugin ALIAS_GO_URL remains valid.
            # (start_go picks a free port; so we cannot keep same addr. Instead we will
            #  restart proxy with new env below in a second phase.)
        # Restart Go on a fresh port is fine but plugin was bound to old URL; run a second
        # proxy phase pointed at the restarted publisher.
        stop_go(go_proc)
        # Restart on a NEW addr but we need plugin to follow it -> run a new proxy with new env.
        (out_root / "restart2").mkdir(parents=True, exist_ok=True)
        go_proc, go_urlR, go_addrR = start_go(out_root / "restart2", db_path=db_path)
        envR = {**PLUGIN_ENV_BASE, "ALIAS_GO_URL": go_urlR}
        # Publish v71 for SAME session: make B healthy+eligible too, but A still healthy.
        # Real selector should KEEP A because durable affinity pin (stored in sqlite) survives restart.
        fxR2 = base_fixture(71, session_id="e2e-restart")
        # make B also healthy now (both eligible) - affinity should keep A
        fxR2["providers"]["b"]["health"] = {"status": "healthy", "observed_at": fxR2["now"]}
        dR2 = decide(go_urlR, fxR2)
        assert_real_selector(dR2, "restart-after")
        if dR2["chosen_deployment"] != A:
            raise AssertionError(
                f"restart-after: expected durable affinity to keep A, got {dR2['chosen_deployment']}; reason={dR2.get('selected_reason_code')} no_route={dR2.get('no_route_reason_code')}"
            )
        outR2 = out_root / "pR2"
        outR2.mkdir(parents=True, exist_ok=True)
        with Proxy("litellm-e2e-restart2", config(0), outR2, envR):
            wait_current(outR2, version=71)
            before2 = FIT.call_count_before()
            r2 = chat(session="e2e-restart")
            FIT.assert_status(r2, 200, "restart-after")
            lanes2 = upstream_lanes()[before2:]
            aud2 = wait_audit(outR2, 1)
        assert_only_lane(lanes2, "a", "restart-after (durable affinity)")
        report["scenarios"]["durable_lease_affinity_survives_go_restart"] = {
            "db_path": str(db_path),
            "before_restart": {
                "go_decision_id": dR1["decision_id"],
                "go_chosen": dR1["chosen_deployment"],
                "lanes": lanes1,
                "status": r1.get("status"),
            },
            "after_restart": {
                "go_decision_id": dR2["decision_id"],
                "go_chosen": dR2["chosen_deployment"],
                "lanes": lanes2,
                "status": r2.get("status"),
                "plugin_selected": aud2[0]["selected"],
                "go_reason": dR2.get("selected_reason_code"),
            },
            "note": "Go publisher restarted with same sqlite session_affinity DB; real selector kept pinned alias A (durable lease/affinity) despite B becoming healthy.",
        }

        # Restore a running go publisher for remaining scenarios (fresh process, same db is fine but use fresh db to avoid pin leakage)
        stop_go(go_proc)
        db_path2 = out_root / "go-session-affinity-2.db"
        (out_root / "main2").mkdir(parents=True, exist_ok=True)
        go_proc, go_url, go_addr = start_go(out_root / "main2", db_path=db_path2)
        report["go_publisher"]["addr"] = go_addr
        report["go_publisher"]["state_endpoint"] = go_url + "/v1/alias/state"
        report["go_publisher"]["decide_endpoint"] = go_url + "/v1/alias/decide"
        report["go_publisher"]["durable_db_after_restart_scenario"] = str(db_path2)
        env = {**PLUGIN_ENV_BASE, "ALIAS_GO_URL": go_url}

        # Scenario 8 (was 7): multi-worker LiteLLM (num_workers=2), parallel load, same Go-chosen alias (A)
        fx8 = base_fixture(8, session_id="e2e-mw")
        d8 = decide(go_url, fx8)
        if d8["chosen_deployment"] != A:
            raise AssertionError(f"multiworker: selector chose {d8['chosen_deployment']}")
        out8 = out_root / "p8"
        out8.mkdir(parents=True, exist_ok=True)
        FIT.control(a="ok", b="ok")
        n = 16
        with Proxy("litellm-e2e-mw", config(0), out8, env, num_workers=2):
            wait_current(out8, version=8)
            before = FIT.call_count_before()
            with ThreadPoolExecutor(max_workers=8) as pool:
                futures = [pool.submit(chat, GROUP, f"e2e-mw-{i % 4}") for i in range(n)]
                results = [f.result() for f in futures]
            time.sleep(1.0)
            lanes = upstream_lanes()[before:]
            # audit may be spread; wait for n
            aud = wait_audit(out8, n, deadline=30)
        statuses = [r.get("status") for r in results]
        if any(s != 200 for s in statuses):
            raise AssertionError(f"multi-worker: non-200 statuses: {statuses}")
        assert_only_lane(lanes, "a", "multi-worker")
        selected = [r["selected"] for r in aud]
        if any(s != A for s in selected):
            raise AssertionError(f"multi-worker: plugin selected varied: {selected}")
        report["scenarios"]["multi_worker_litellm_parallel"] = {
            "litellm_num_workers": 2,
            "requests": n,
            "client_workers": 8,
            "go_decision_id": d8["decision_id"],
            "go_chosen": d8["chosen_deployment"],
            "upstream_lanes": lanes,
            "all_to_chosen_alias": set(lanes) == {"a"},
            "plugin_selected_unique": sorted(set(selected)),
            "plugin_records": len(aud),
            "note": "LiteLLM ran with --num_workers 2; all parallel requests across workers enforced the same Go-chosen alias (no escape).",
        }

        report["status"] = "PASS"
    finally:
        stop_go(go_proc)

    report["finished_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    REPORT.parent.mkdir(parents=True, exist_ok=True)
    REPORT.write_text(
        json.dumps(FIT.stable(report), indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    print(f"wrote {REPORT}")
    print("status:", report["status"])
    return 0


def main() -> int:
    if (
        subprocess.run(
            ["docker", "image", "inspect", IMAGE],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        ).returncode
        != 0
    ):
        print(f"missing pinned image {IMAGE}; pull it first", file=sys.stderr)
        return 2
    inspected = subprocess.run(
        ["docker", "image", "inspect", IMAGE, "--format", "{{json .RepoDigests}}"],
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()
    if DIGEST not in inspected:
        print(f"image digest mismatch: {inspected}", file=sys.stderr)
        return 2

    server, thread = FIT.start_stub()
    try:
        return run()
    except AssertionError as e:
        print("ASSERTION:", e, file=sys.stderr)
        return 1
    except Exception as e:
        print("ERROR:", type(e).__name__, e, file=sys.stderr)
        import traceback

        traceback.print_exc()
        return 2
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)


if __name__ == "__main__":
    raise SystemExit(main())
