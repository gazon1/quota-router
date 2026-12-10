#!/usr/bin/env python3
"""LEGACY file-state harness for the previous global latest-state handoff.

The production plugin now requires request-scoped decision metadata. This probe
has not yet been converted to that contract; use the unit tests for current
coverage.

Vertical slice: verify retry and workers do not break the Go-chosen alias.

Narrow scope (this slice only):
- Go is the source of truth for the chosen alias/route decision. This harness
  simulates that decision by publishing a state file with chosen_deployment
  (the deployment identity the LiteLLM plugin sees). It does NOT prove Go
  selection/lease logic; it proves the LiteLLM execution layer (plugin) enforces
  the Go decision and that retries/parallelism do not cause alias escape.
- Pinned LiteLLM image only. No production config changed.

Scenarios (all on pinned image, deterministic provider double):
  1. baseline: chosen=A, request served by A only.
  2. retry=0, chosen=A fails (503): request fails, B never called (no escape).
  3. retry=1, chosen=A fails (503): exactly 2 upstream calls, both to A, B never
     called. Retry stays on Go-chosen alias; no cross-alias replay.
  4. parallel workers, same session_id, chosen=A: all served by A; every plugin
     decision selects A (same alias invariant under concurrency).
  5. parallel workers, different session_ids, chosen=A: all served by A.
  6. state change (Go re-decides to B): next request goes to B only. Proves the
     adapter applies the Go decision (not sticky local choice). Not a mid-flight
     mutation.
  7. fail-closed: missing/corrupt/stale state -> 500, zero upstream calls.
  8. direct deployment name bypass guard: request names a deployment model
     directly (not the group) -> plugin refuses (empty/no-group candidates as
     seen) and no wrong upstream call happens.

Run: sh deploy/litellm-alias-slice/run-alias-slice.sh
"""

from __future__ import annotations

import importlib.util
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone

SLICE_DIR = pathlib.Path(__file__).resolve().parent
REPO = SLICE_DIR.parents[1]
REPORT = REPO / "docs" / "fixtures" / "litellm-alias-slice" / "slice-report.json"
PARTIAL_REPORT = REPORT.with_name("slice-report-partial.json")
PLUGIN_DIR = SLICE_DIR / "plugin"


def _load(name: str, path: pathlib.Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


FIT = _load("litellm_fit_probe_alias", REPO / "deploy" / "litellm-fit" / "probe.py")
# FIT.stable rewrites stub/proxy/go URLs; no Go service in this slice.
FIT.GO = "http://go-unused"
IMAGE = FIT.IMAGE
DIGEST = FIT.DIGEST
MASTER_KEY = FIT.MASTER_KEY

A = "openai/slice-upstream-a"
B = "openai/slice-upstream-b"
GROUP = "slice/alias"

# FIT.Proxy mounts output_dir at /fit-out (hardcoded). Use that mount.
PLUGIN_ENV = {
    "ALIAS_STATE_FILE": "/fit-out/state.json",
    "ALIAS_AUDIT_FILE": "/fit-out/audit.jsonl",
    "ALIAS_READS_FILE": "/fit-out/reads.jsonl",
    "ALIAS_CURRENT_FILE": "/fit-out/current.json",
}


def router(num_retries: int = 0) -> dict:
    return {
        "plugins": ["alias_slice_plugin.plugin"],
        "num_retries": num_retries,
        "disable_cooldowns": True,
    }


def config(num_retries: int = 0) -> str:
    models = [
        FIT.model(GROUP, "a", underlying="slice-upstream-a"),
        FIT.model(GROUP, "b", underlying="slice-upstream-b"),
    ]
    return FIT.config(models, router(num_retries))


def state(
    version: int, chosen: str, *, observed_at: datetime | None = None, max_age_seconds: int = 600
) -> dict:
    observed = observed_at or datetime.now(timezone.utc)
    return {
        "version": version,
        "observed_at": observed.isoformat().replace("+00:00", "Z"),
        "max_age_seconds": max_age_seconds,
        "chosen_deployment": chosen,
    }


class StateFile:
    def __init__(self, out_dir: pathlib.Path) -> None:
        self.path = out_dir / "state.json"

    def publish(self, document: dict) -> None:
        self.publish_raw(json.dumps(document))

    def publish_raw(self, text: str) -> None:
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(text, encoding="utf-8")
        os.replace(tmp, self.path)


def read_jsonl(path: pathlib.Path) -> list[dict]:
    if not path.exists():
        return []
    records = []
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if line:
            records.append(json.loads(line))
    return records


def new_out_dir() -> pathlib.Path:
    return pathlib.Path(tempfile.mkdtemp(prefix="litellm-alias-slice-"))


class Proxy:
    def __init__(self, name: str, cfg: str, out_dir: pathlib.Path, env: dict[str, str]):
        self.inner = FIT.Proxy(name, cfg, PLUGIN_DIR, env, out_dir)

    def __enter__(self):
        self.inner.__enter__()
        return self

    def __exit__(self, *args):
        self.inner.__exit__(*args)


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


def wait_audit(out_dir: pathlib.Path, count: int, deadline: float = 15) -> list[dict]:
    limit = time.time() + deadline
    records: list[dict] = []
    while time.time() < limit:
        records = read_jsonl(out_dir / "audit.jsonl")
        if len(records) >= count:
            return records
        time.sleep(0.05)
    raise AssertionError(f"audit did not reach {count} records (saw {len(records)})")


def wait_current(out_dir: pathlib.Path, version: int, deadline: float = 15) -> dict:
    limit = time.time() + deadline
    last = {}
    while time.time() < limit:
        path = out_dir / "current.json"
        if path.exists():
            try:
                last = json.loads(path.read_text(encoding="utf-8"))
            except ValueError:
                last = {}
            if last.get("version") == version and not last.get("error"):
                return last
        time.sleep(0.05)
    raise AssertionError(f"plugin did not publish version {version}: {last}")


def wait_current_error(out_dir: pathlib.Path, needle: str, deadline: float = 15) -> dict:
    limit = time.time() + deadline
    last = {}
    while time.time() < limit:
        path = out_dir / "current.json"
        if path.exists():
            try:
                last = json.loads(path.read_text(encoding="utf-8"))
            except ValueError:
                last = {}
            if needle in str(last.get("error", "")):
                return last
        time.sleep(0.05)
    raise AssertionError(f"plugin did not report error containing {needle!r}: {last}")


def assert_no_lane(lanes: list[str], forbidden: str, label: str) -> None:
    if forbidden in lanes:
        raise AssertionError(f"{label}: forbidden lane {forbidden!r} was called: {lanes}")


def assert_only_lane(lanes: list[str], expected: str, label: str) -> None:
    if not lanes:
        raise AssertionError(f"{label}: no upstream calls recorded")
    bad = [lane for lane in lanes if lane != expected]
    if bad:
        raise AssertionError(f"{label}: unexpected lanes {bad}; all lanes={lanes}")


def run_baseline(report: dict) -> None:
    """Scenario 1: chosen=A, served by A only."""
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="ok", b="ok")
    before = FIT.call_count_before()
    with Proxy("litellm-alias-baseline", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        res = chat(session="s-baseline")
        FIT.assert_status(res, 200, "baseline")
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, 1)
    assert_only_lane(lanes, "a", "baseline")
    rec = records[-1]
    if rec["selected"] != A:
        raise AssertionError(f"baseline selected wrong deployment: {rec}")
    report["baseline"] = {
        "status": res.get("status"),
        "upstream_lanes": lanes,
        "selected": rec["selected"],
        "rejected": rec["rejected"],
        "state_version": rec["state_version"],
        "session_id": rec.get("session_id"),
    }


def run_retry0_no_escape(report: dict) -> None:
    """Scenario 2: retry=0, chosen=A fails => fail, B never called."""
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="down503", b="ok")
    before = FIT.call_count_before()
    with Proxy("litellm-alias-retry0", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        res = chat(session="s-retry0")
        time.sleep(1.0)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 503, "retry0 chosen fails")
    assert_only_lane(lanes, "a", "retry0 no escape")
    assert_no_lane(lanes, "b", "retry0 no escape")
    if len(lanes) != 1:
        raise AssertionError(f"retry0 expected exactly 1 upstream call, got {lanes}")
    report["retry0_no_escape"] = {
        "status": res.get("status"),
        "num_retries": 0,
        "upstream_lanes": lanes,
        "upstream_call_count": len(lanes),
        "escaped_to_other_alias": "b" in lanes,
    }


def run_retry1_same_alias(report: dict) -> None:
    """Scenario 3: retry=1, chosen=A fails => 2 calls, both to A, B never called."""
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="down503", b="ok")
    before = FIT.call_count_before()
    with Proxy("litellm-alias-retry1", config(1), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        res = chat(session="s-retry1")
        time.sleep(1.5)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 503, "retry1 chosen fails")
    assert_only_lane(lanes, "a", "retry1 same alias")
    assert_no_lane(lanes, "b", "retry1 same alias")
    if len(lanes) != 2:
        raise AssertionError(
            f"retry1 expected exactly 2 upstream calls (1 + 1 retry) to A, got {lanes}"
        )
    report["retry1_same_alias_no_escape"] = {
        "status": res.get("status"),
        "num_retries": 1,
        "upstream_lanes": lanes,
        "upstream_call_count": len(lanes),
        "all_calls_to_chosen_alias": set(lanes) == {"a"},
        "escaped_to_other_alias": "b" in lanes,
        "note": "Retry happened but stayed on Go-chosen deployment A; no alias change, no cross-alias fallback.",
    }


def run_parallel_same_session(report: dict) -> None:
    """Scenario 4: parallel workers, same session_id, chosen=A => all A."""
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="ok", b="ok")
    n = 12
    before = FIT.call_count_before()
    with Proxy("litellm-alias-par-same", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        with ThreadPoolExecutor(max_workers=6) as pool:
            futures = [pool.submit(chat, GROUP, "s-parallel") for _ in range(n)]
            results = [f.result() for f in futures]
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, n)
    statuses = [r.get("status") for r in results]
    if any(s != 200 for s in statuses):
        raise AssertionError(f"parallel same session: non-200 statuses: {statuses}")
    assert_only_lane(lanes, "a", "parallel same session")
    selected = [r["selected"] for r in records]
    if any(s != A for s in selected):
        raise AssertionError(f"parallel same session: plugin selected varied: {selected}")
    sessions = [r.get("session_id") for r in records]
    report["parallel_same_session"] = {
        "requests": n,
        "workers": 6,
        "session_id": "s-parallel",
        "statuses": statuses,
        "upstream_lanes": lanes,
        "all_to_chosen_alias": set(lanes) == {"a"},
        "plugin_selected_unique": sorted(set(selected)),
        "plugin_sessions_unique": sorted(set(str(s) for s in sessions)),
        "plugin_records": len(records),
    }


def run_parallel_different_sessions(report: dict) -> None:
    """Scenario 5: parallel workers, different session_ids, chosen=A => all A."""
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="ok", b="ok")
    n = 10
    before = FIT.call_count_before()
    with Proxy("litellm-alias-par-diff", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        with ThreadPoolExecutor(max_workers=5) as pool:
            futures = [pool.submit(chat, GROUP, f"s-{i}") for i in range(n)]
            results = [f.result() for f in futures]
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
        records = wait_audit(out_dir, n)
    statuses = [r.get("status") for r in results]
    if any(s != 200 for s in statuses):
        raise AssertionError(f"parallel diff sessions: non-200 statuses: {statuses}")
    assert_only_lane(lanes, "a", "parallel diff sessions")
    selected = [r["selected"] for r in records]
    if any(s != A for s in selected):
        raise AssertionError(f"parallel diff sessions: plugin selected varied: {selected}")
    report["parallel_different_sessions"] = {
        "requests": n,
        "workers": 5,
        "statuses": statuses,
        "upstream_lanes": lanes,
        "all_to_chosen_alias": set(lanes) == {"a"},
        "plugin_selected_unique": sorted(set(selected)),
    }


def run_state_change_applies_go_decision(report: dict) -> None:
    """Scenario 6: Go re-decides (state changes A->B). Next request goes to B only.
    This proves the adapter applies the current Go decision; it is NOT mid-flight mutation.
    """
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-switch", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        before = FIT.call_count_before()
        r1 = chat(session="s-switch")
        FIT.assert_status(r1, 200, "before switch")
        lanes1 = upstream_lanes()[before:]

        # Go makes a new decision: B. (Simulated by publishing new state.)
        st.publish(state(2, B))
        wait_current(out_dir, 2)
        before2 = FIT.call_count_before()
        r2 = chat(session="s-switch")
        FIT.assert_status(r2, 200, "after switch")
        lanes2 = upstream_lanes()[before2:]
        records = wait_audit(out_dir, 2)

    assert_only_lane(lanes1, "a", "before Go re-decision")
    assert_only_lane(lanes2, "b", "after Go re-decision")
    if records[0]["selected"] != A or records[1]["selected"] != B:
        raise AssertionError(f"state change not applied: {[r['selected'] for r in records]}")
    report["state_change_applies_go_decision"] = {
        "before": {"status": r1.get("status"), "lanes": lanes1, "selected": records[0]["selected"]},
        "after": {"status": r2.get("status"), "lanes": lanes2, "selected": records[1]["selected"]},
        "note": "Proves adapter follows current Go decision. Not a mid-flight in-request mutation; change happens between requests.",
    }


def run_fail_closed(report: dict) -> None:
    """Scenario 7: missing/corrupt/stale state => 500, zero upstream calls."""
    cases = {}

    # missing state file
    out_dir = new_out_dir()
    # no state published
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-nostate", config(0), out_dir, PLUGIN_ENV):
        time.sleep(1.0)  # let poller see missing file
        before = FIT.call_count_before()
        res = chat(session="s-nostate")
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 500, "missing state")
    if lanes:
        raise AssertionError(f"missing state: upstream called: {lanes}")
    cases["missing_state"] = {"status": res.get("status"), "upstream_calls": len(lanes)}

    # corrupt state
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish_raw("{not json")
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-corrupt", config(0), out_dir, PLUGIN_ENV):
        time.sleep(1.0)
        before = FIT.call_count_before()
        res = chat(session="s-corrupt")
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 500, "corrupt state")
    if lanes:
        raise AssertionError(f"corrupt state: upstream called: {lanes}")
    cases["corrupt_state"] = {"status": res.get("status"), "upstream_calls": len(lanes)}

    # stale state
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(
        state(1, A, observed_at=datetime.now(timezone.utc) - timedelta(hours=2), max_age_seconds=60)
    )
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-stale", config(0), out_dir, PLUGIN_ENV):
        time.sleep(1.0)
        before = FIT.call_count_before()
        res = chat(session="s-stale")
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 500, "stale state")
    if lanes:
        raise AssertionError(f"stale state: upstream called: {lanes}")
    cases["stale_state"] = {"status": res.get("status"), "upstream_calls": len(lanes)}

    # rolled back version (publish v2 then v1)
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(2, A))
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-rollback", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 2)
        st.publish(state(1, A))  # rollback
        wait_current_error(out_dir, "rollback")
        before = FIT.call_count_before()
        res = chat(session="s-rollback")
        time.sleep(0.5)
        lanes = upstream_lanes()[before:]
    FIT.assert_status(res, 500, "rolled back state")
    if lanes:
        raise AssertionError(f"rolled back state: upstream called: {lanes}")
    cases["rolled_back_state"] = {"status": res.get("status"), "upstream_calls": len(lanes)}

    report["fail_closed"] = cases


def run_direct_deployment_bypass_guard(report: dict) -> None:
    """Scenario 8: client names a deployment/model directly (not the alias group).
    The plugin must not allow an unchosen deployment through. We verify by asking
    for a model name that is not the managed group: LiteLLM may resolve it
    differently; the guard is that B (unchosen) is never called when we send a
    direct request shaped to target B's upstream identity. Also verify group-only
    path is the one we use.

    Practical guard: send request to the alias group but confirm plugin sees real
    candidates and only A is selected; also send a request with model set to the
    raw upstream deployment name as LiteLLM knows it (openai/slice-upstream-b) is
    not configured as a routable model_name in our config, so it should fail with
    400 from LiteLLM (no such model) rather than reaching upstream B.
    """
    out_dir = new_out_dir()
    st = StateFile(out_dir)
    st.publish(state(1, A))  # Go chose A
    FIT.control(a="ok", b="ok")
    with Proxy("litellm-alias-direct", config(0), out_dir, PLUGIN_ENV):
        wait_current(out_dir, 1)
        # direct attempt to call B's underlying model name as the request model
        before = FIT.call_count_before()
        res_direct = chat(model=B, session="s-direct")
        time.sleep(0.5)
        lanes_direct = upstream_lanes()[before:]

        # control: normal group request still goes to A
        before2 = FIT.call_count_before()
        res_group = chat(model=GROUP, session="s-direct")
        lanes_group = upstream_lanes()[before2:]
        records = read_jsonl(out_dir / "audit.jsonl")

    # The direct model name is not a configured model_name in this proxy config,
    # so LiteLLM should reject it (400) without calling upstream B.
    direct_blocked = res_direct.get("status") in (400, 404, 500)
    if not direct_blocked:
        # If it somehow got served, it must not have gone to B (the non-chosen alias).
        if "b" in lanes_direct:
            raise AssertionError(
                f"direct deployment-name request escaped to unchosen B: {res_direct}, lanes={lanes_direct}"
            )
    FIT.assert_status(res_group, 200, "group request after direct attempt")
    assert_only_lane(lanes_group, "a", "group after direct attempt")

    report["direct_deployment_bypass_guard"] = {
        "direct_model_request": {
            "model_requested": B,
            "status": res_direct.get("status"),
            "upstream_lanes": lanes_direct,
            "blocked": direct_blocked,
            "unchosen_b_called": "b" in lanes_direct,
        },
        "group_request_control": {
            "status": res_group.get("status"),
            "upstream_lanes": lanes_group,
        },
        "plugin_records_total": len(records),
        "note": "Requests must use alias group name; direct deployment-id/model bypass is not a configured route and must not reach unchosen upstream.",
    }


def main() -> int:
    scenarios = [
        ("baseline", run_baseline),
        ("retry0_no_escape", run_retry0_no_escape),
        ("retry1_same_alias_no_escape", run_retry1_same_alias),
        ("parallel_same_session", run_parallel_same_session),
        ("parallel_different_sessions", run_parallel_different_sessions),
        ("state_change_applies_go_decision", run_state_change_applies_go_decision),
        ("fail_closed", run_fail_closed),
        ("direct_deployment_bypass_guard", run_direct_deployment_bypass_guard),
    ]
    only = {name for name in os.environ.get("SLICE_ONLY", "").split(",") if name}
    unknown = sorted(only - {name for name, _ in scenarios})
    if unknown:
        print(f"unknown SLICE_ONLY scenario(s): {', '.join(unknown)}", file=sys.stderr)
        return 2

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
    report = {
        "issue": "gazon1/quota-router#146 (vertical slice: retry/workers do not break Go-chosen alias)",
        "image": IMAGE,
        "digest": DIGEST,
        "litellm_version": "1.110.0",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "scope": {
            "go_is_source_of_truth_for_alias_choice": True,
            "this_slice_simulates_go_decision_via_state_file": True,
            "proves": [
                "plugin enforces Go-chosen deployment on pinned LiteLLM",
                "retry (num_retries=1) does not escape to other alias (same alias only)",
                "retry=0 no escape",
                "parallel workers same session_id see same chosen alias",
                "parallel workers different session_ids see same chosen alias",
                "state change (Go re-decision) is applied between requests",
                "fail-closed on missing/corrupt/stale/rolled-back state",
                "direct deployment-name request does not reach unchosen upstream",
            ],
            "does_not_prove": [
                "Go selector/lease/affinity decisions themselves (covered by Go tests/ADRs)",
                "durable lease storage across LiteLLM workers (covered by #146 storage proof artifacts)",
                "end-to-end Go->LiteLLM live wiring (no Go endpoint wired in this slice)",
                "mid-flight in-request alias mutation (not expected; not tested)",
            ],
        },
        "disclaimer": "Test-only configs; no production config, credential or runtime dependency was changed.",
    }
    try:
        for name, fn in scenarios:
            if only and name not in only:
                continue
            fn(report)
        report["status"] = "PARTIAL" if only else "PASS"
        if only:
            report["scenarios_run"] = sorted(only)
    except Exception as exc:  # noqa: BLE001
        report["status"] = "FAIL"
        report["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        report["finished_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        path = PARTIAL_REPORT if only else REPORT
        report["partial_run"] = bool(only)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(
            json.dumps(FIT.stable(report), indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        print(f"wrote {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
