#!/usr/bin/env python3
"""Unit tests for the #137 spike plugin; stdlib only, no Docker."""
import asyncio
import json
import os
import pathlib
import sys
import tempfile
import threading
import time
import types
import unittest
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

PLUGIN_DIR = pathlib.Path(__file__).resolve().parent / "plugin"
sys.path.insert(0, str(PLUGIN_DIR))

TMP = tempfile.mkdtemp(prefix="spike-plugin-test-")
os.environ["SPIKE_STATE_FILE"] = os.path.join(TMP, "state.json")
os.environ["SPIKE_AUDIT_FILE"] = os.path.join(TMP, "audit.jsonl")
os.environ["SPIKE_READS_FILE"] = os.path.join(TMP, "reads.jsonl")
os.environ["SPIKE_CURRENT_FILE"] = os.path.join(TMP, "current.json")
os.environ["SPIKE_POLL_SECONDS"] = "0.05"

# The plugin imports the public LiteLLM type. The type is only an annotation
# here, so a stub keeps the test free of the image.
_litellm = types.ModuleType("litellm")
_litellm_types = types.ModuleType("litellm.types")
_router = types.ModuleType("litellm.types.router")


class RoutingContext:
    def __init__(self, candidate_models=None, metadata=None):
        self.candidate_models = list(candidate_models or [])
        self.metadata = dict(metadata or {})


_router.RoutingContext = RoutingContext
_litellm.types = _litellm_types
_litellm_types.router = _router
sys.modules.setdefault("litellm", _litellm)
sys.modules.setdefault("litellm.types", _litellm_types)
sys.modules.setdefault("litellm.types.router", _router)

import spike_plugin  # noqa: E402

A = "openai/spike-upstream-a"
B = "openai/spike-upstream-b"
C = "openai/spike-upstream-c"
STATE_PATH = pathlib.Path(os.environ["SPIKE_STATE_FILE"])


def deployment(priority=10, weekly=100.0):
    return {"enabled": True, "priority": priority, "task_classes": ["routine"],
            "health": "healthy",
            "quota": {"status": "known", "windows": {"5h": 100.0, "weekly": weekly}},
            "cooldown_until": None, "excluded_until": None}


def state(version, deployments):
    observed = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
    return {"version": version, "observed_at": observed, "max_age_seconds": 600,
            "reserve_fraction": 0.0, "deployments": deployments, "manual_override": None}


_VERSION = [0]


def next_version():
    # The store refuses a version that goes backwards, so the tests use
    # versions that only ever grow.
    _VERSION[0] += 1
    return _VERSION[0]


def publish(document):
    tmp = STATE_PATH.with_suffix(".tmp")
    tmp.write_text(json.dumps(document), encoding="utf-8")
    os.replace(tmp, STATE_PATH)


def wait_until(predicate, timeout=10.0):
    limit = time.time() + timeout
    while time.time() < limit:
        if predicate():
            return
        time.sleep(0.02)
    raise AssertionError("the condition did not hold in time")


def run(context, timeout=10.0):
    """Run one plugin call in a thread; a deadlock must fail the test."""
    outcome = {}

    def worker():
        try:
            outcome["context"] = asyncio.run(spike_plugin.plugin.run(context))
        except BaseException as exc:  # noqa: BLE001 - the test reports it
            outcome["error"] = exc

    thread = threading.Thread(target=worker, daemon=True)
    thread.start()
    thread.join(timeout)
    if thread.is_alive():
        raise AssertionError("the plugin did not answer: the request path is stuck")
    if "error" in outcome:
        raise outcome["error"]
    return outcome["context"]


class PluginTest(unittest.TestCase):
    def setUp(self):
        spike_plugin.plugin.pins.clear()

    def test_a_rolled_back_version_fails_closed_without_hanging(self):
        first = next_version()
        publish(state(first, {A: deployment(priority=10), B: deployment(priority=5)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        second = next_version()
        publish(state(second, {A: deployment(priority=10), B: deployment(priority=5)}))
        wait_until(lambda: spike_plugin.plugin.store.version == second)
        publish(state(first, {A: deployment(priority=10), B: deployment(priority=5)}))
        wait_until(lambda: spike_plugin.plugin.store.error != "")
        context = run(RoutingContext([A, B], {"session_id": "s1"}))
        self.assertEqual(context.candidate_models, [])

    def test_the_same_version_may_not_change_under_the_request_path(self):
        version = next_version()
        publish(state(version, {A: deployment(priority=10), B: deployment(priority=5)}))
        wait_until(lambda: spike_plugin.plugin.store.version == version)
        publish(state(version, {A: deployment(priority=1), B: deployment(priority=5)}))
        wait_until(lambda: spike_plugin.plugin.store.error != "")
        context = run(RoutingContext([A, B], {"session_id": "s2"}))
        self.assertEqual(context.candidate_models, [])

    def test_a_pin_belongs_to_its_session_and_its_model_group(self):
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10),
                                       C: deployment(priority=20)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        first = run(RoutingContext([A, B], {"session_id": "s3"}))
        self.assertEqual(first.candidate_models, [A])
        # Another group of the same session must not take the pin away.
        run(RoutingContext([A, C], {"session_id": "s3"}))
        self.assertEqual(len(spike_plugin.plugin.pins), 2)
        self.assertIn(("s3", (A, B)), spike_plugin.plugin.pins)
        self.assertIn(("s3", (A, C)), spike_plugin.plugin.pins)

    def test_an_expired_pin_is_dropped(self):
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        run(RoutingContext([A, B], {"session_id": "s4"}))
        self.assertTrue(spike_plugin.plugin.pins)
        for pin in spike_plugin.plugin.pins.values():
            pin["expires_at"] = time.time() - 1
        run(RoutingContext([A, B], {"session_id": "s4"}))
        for key, pin in spike_plugin.plugin.pins.items():
            self.assertGreater(pin["expires_at"], time.time(), key)

    def test_the_pin_is_scoped_to_the_candidate_set(self):
        # The public RoutingContext carries no model-group name, so the pin
        # key is the candidate set: two groups with the same deployments share
        # one pin (documented in the ADR guardrails).
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        first = run(RoutingContext([A, B], {"session_id": "s6"}))
        self.assertEqual(first.candidate_models, [A])
        second = run(RoutingContext([B, A], {"session_id": "s6"}))
        self.assertEqual(second.candidate_models, [A])
        self.assertEqual(list(spike_plugin.plugin.pins), [("s6", (A, B))])
        self.assertEqual(spike_plugin.plugin.pins[("s6", (A, B))]["deployment"], A)


    def test_the_snapshot_is_taken_inside_the_pin_lock(self):
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        store = spike_plugin.plugin.store
        original = store.current
        counter = {"active": 0, "max": 0}
        guard = threading.Lock()

        def counting_current():
            with guard:
                counter["active"] += 1
                counter["max"] = max(counter["max"], counter["active"])
            try:
                time.sleep(0.05)
                return original()
            finally:
                with guard:
                    counter["active"] -= 1

        store.current = counting_current
        try:
            with ThreadPoolExecutor(max_workers=2) as pool:
                futures = [pool.submit(run, RoutingContext([A, B], {"session_id": "s5"}))
                           for _ in range(2)]
                [future.result() for future in futures]
        finally:
            store.current = original
        if counter["max"] != 1:
            raise AssertionError("the snapshot was not read under the pin lock")

    def test_the_pins_are_bounded(self):
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        original = spike_plugin.MAX_PINS
        spike_plugin.MAX_PINS = 3
        try:
            for index in range(10):
                run(RoutingContext([A, B], {"session_id": f"s{index}"}))
        finally:
            spike_plugin.MAX_PINS = original
        if len(spike_plugin.plugin.pins) > 3:
            raise AssertionError(f"the pins grew without bound: {len(spike_plugin.plugin.pins)}")

    def test_a_live_pin_may_be_evicted_when_the_pin_table_is_full(self):
        # The bound on the pin table is a memory bound, not a lease guarantee:
        # a new pin evicts the one that expires first, so a session with an
        # active lease can lose it. The ADR states this as a limit of the
        # spike; a durable lease must not evict an active lease silently.
        publish(state(next_version(), {A: deployment(priority=5), B: deployment(priority=10)}))
        wait_until(lambda: spike_plugin.plugin.store.current() is not None)
        original = spike_plugin.MAX_PINS
        spike_plugin.MAX_PINS = 1
        try:
            run(RoutingContext([A, B], {"session_id": "live"}))
            run(RoutingContext([A, B], {"session_id": "new"}))
        finally:
            spike_plugin.MAX_PINS = original
        if ("live", (A, B)) in spike_plugin.plugin.pins:
            raise AssertionError("the live pin was not evicted: the memory bound is not a lease guarantee")


if __name__ == "__main__":
    unittest.main()
