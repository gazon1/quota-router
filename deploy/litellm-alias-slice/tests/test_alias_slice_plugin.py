"""Unit tests for the request-scoped AliasSlicePlugin and DecisionSource."""

from __future__ import annotations

import asyncio
import json
import tempfile
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor
from datetime import UTC, datetime
from pathlib import Path
from unittest import mock

import alias_slice_plugin as mod
import alias_slice_policy as pol
from litellm.types.router import RoutingContext

NOW = datetime(2026, 12, 9, 12, 0, tzinfo=UTC)
A = "openai/slice-upstream-a"
B = "openai/slice-upstream-b"


def state_doc(
    chosen=A,
    version=1,
    observed_at=None,
    max_age=600,
    decision_id="d1",
    session_id="s1",
):
    observed_at = observed_at or datetime.now(UTC)
    return {
        "version": version,
        "observed_at": observed_at.isoformat().replace("+00:00", "Z"),
        "max_age_seconds": max_age,
        "chosen_deployment": chosen,
        "decision_id": decision_id,
        "session_id": session_id,
    }


def make_source(tmp_path, *, go_url=""):
    mod.AUDIT_FILE = str(tmp_path / "audit.jsonl")
    mod.READS_FILE = str(tmp_path / "reads.jsonl")
    mod.CURRENT_FILE = str(tmp_path / "current.json")
    source = mod.DecisionSource(go_url, str(tmp_path / "state.json"))
    source.request_file_reads = 0
    return source


def make_plugin(source):
    plugin = mod.AliasSlicePlugin.__new__(mod.AliasSlicePlugin)
    plugin.store = source
    return plugin


def read_audit(tmp_path):
    path = tmp_path / "audit.jsonl"
    if not path.exists():
        return []
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line]


class Response:
    def __init__(self, body):
        self.body = body

    def read(self):
        return self.body.encode()

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


class DecisionSourceFileTest(unittest.TestCase):
    def test_file_fetch_requires_the_named_decision_and_session(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(decision_id="d1", session_id="s1")), encoding="utf-8"
            )
            self.assertEqual(source.fetch("d1", "s1")["chosen_deployment"], A)
            with self.assertRaisesRegex(ValueError, "decision id"):
                source.fetch("d2", "s1")
            with self.assertRaisesRegex(ValueError, "session"):
                source.fetch("d1", "s2")

    def test_invalid_state_fails(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text("not json", encoding="utf-8")
            with self.assertRaises(ValueError):
                source.fetch("d1", "s1")


class DecisionSourceHTTPTest(unittest.TestCase):
    def test_fetch_is_request_scoped_and_sends_configured_bearer_token(self):
        seen = {}

        def fake_urlopen(request, timeout=0):
            seen["url"] = request.full_url
            seen["auth"] = request.get_header("Authorization")
            return Response(
                json.dumps(state_doc(chosen=A, version=3, decision_id="dec/1", session_id="s 1"))
            )

        old = mod.GO_TOKEN
        try:
            mod.GO_TOKEN = "secret"
            with tempfile.TemporaryDirectory() as td:
                source = make_source(Path(td), go_url="http://controller:8080")
                with mock.patch.object(mod.urllib.request, "urlopen", fake_urlopen):
                    doc = source.fetch("dec/1", "s 1")
            self.assertEqual(doc["chosen_deployment"], A)
            self.assertEqual(
                seen["url"],
                "http://controller:8080/v1/alias/decisions/dec%2F1?session_id=s%201",
            )
            self.assertEqual(seen["auth"], "Bearer secret")
        finally:
            mod.GO_TOKEN = old

    def test_go_token_reads_from_file_when_env_is_unset(self):
        with tempfile.TemporaryDirectory() as td:
            path = Path(td) / "token"
            path.write_text("from-file\n", encoding="utf-8")
            env = {"ALIAS_GO_TOKEN": "", "ALIAS_GO_TOKEN_FILE": str(path)}
            with mock.patch.dict(mod.os.environ, env, clear=False):
                self.assertEqual(mod._go_token(), "from-file")

    def test_go_token_env_wins_over_file(self):
        with tempfile.TemporaryDirectory() as td:
            path = Path(td) / "token"
            path.write_text("from-file", encoding="utf-8")
            env = {"ALIAS_GO_TOKEN": "from-env", "ALIAS_GO_TOKEN_FILE": str(path)}
            with mock.patch.dict(mod.os.environ, env, clear=False):
                self.assertEqual(mod._go_token(), "from-env")

    def test_go_token_missing_file_is_empty(self):
        env = {"ALIAS_GO_TOKEN": "", "ALIAS_GO_TOKEN_FILE": "/nonexistent/token"}
        with mock.patch.dict(mod.os.environ, env, clear=False):
            self.assertEqual(mod._go_token(), "")

    def test_fetch_uses_the_configured_bounded_timeout(self):
        seen = {}

        def fake_urlopen(request, timeout=0):
            seen["timeout"] = timeout
            return Response(
                json.dumps(state_doc(decision_id="dec-timeout", session_id="session-timeout"))
            )

        old = mod.GO_TIMEOUT_SECONDS
        try:
            mod.GO_TIMEOUT_SECONDS = 2.5
            with tempfile.TemporaryDirectory() as td:
                source = make_source(Path(td), go_url="http://controller:8080")
                with mock.patch.object(mod.urllib.request, "urlopen", fake_urlopen):
                    source.fetch("dec-timeout", "session-timeout")
            self.assertEqual(seen["timeout"], 2.5)
        finally:
            mod.GO_TIMEOUT_SECONDS = old

    def test_timeout_setting_rejects_non_positive_values(self):
        self.assertEqual(mod._positive_seconds("7", 5), 7.0)
        self.assertEqual(mod._positive_seconds("0", 5), 5.0)
        self.assertEqual(mod._positive_seconds("not-a-number", 5), 5.0)


class AliasSlicePluginRunTest(unittest.TestCase):
    def run_plugin(self, plugin, candidates, *, decision_id="d1", session_id="s1"):
        metadata = {"session_id": session_id, "decision_id": decision_id}
        ctx = RoutingContext(candidate_models=candidates, metadata=metadata)
        return asyncio.run(plugin.run(ctx)), ctx

    def test_selects_the_chosen_deployment_for_the_named_decision(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(chosen=A, version=3, decision_id="d1", session_id="s1")),
                encoding="utf-8",
            )
            plugin = make_plugin(source)
            _, ctx = self.run_plugin(plugin, [A, B], decision_id="d1", session_id="s1")
            self.assertEqual(ctx.candidate_models, [A])
            rec = read_audit(tmp)[-1]
            self.assertEqual(rec["selected"], A)
            self.assertEqual(rec["state_version"], 3)
            self.assertEqual(rec["decision_id"], "d1")
            self.assertEqual(rec["session_id"], "s1")

    def test_missing_decision_id_fails_closed_without_a_fetch(self):
        with tempfile.TemporaryDirectory() as td:
            source = make_source(Path(td))
            plugin = make_plugin(source)
            ctx = RoutingContext(candidate_models=[A, B], metadata={"session_id": "s1"})
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            rec = read_audit(Path(td))[-1]
            self.assertIn("missing_decision_id", rec["reasons"])
            self.assertEqual(source.request_file_reads, 0)

    def test_cross_session_decision_fails_closed(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(chosen=B, decision_id="d1", session_id="s2")),
                encoding="utf-8",
            )
            plugin = make_plugin(source)
            _, ctx = self.run_plugin(plugin, [A, B], decision_id="d1", session_id="s1")
            self.assertEqual(ctx.candidate_models, [])
            rec = read_audit(tmp)[-1]
            self.assertEqual(rec["reasons"], ["decision_unavailable"])
            self.assertIn("session", rec["error"])

    def test_legacy_decision_id_header_is_not_a_metadata_transport(self):
        with tempfile.TemporaryDirectory() as td:
            source = make_source(Path(td))
            plugin = make_plugin(source)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={
                    "session_id": "s1",
                    "headers": {"x-quota-router-decision-id": "d1"},
                },
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertEqual(read_audit(Path(td))[-1]["reasons"], ["missing_decision_id"])

    def test_two_sessions_get_only_their_own_decision(self):
        docs = {
            "dec-a": state_doc(chosen=A, version=1, decision_id="dec-a", session_id="s-a"),
            "dec-b": state_doc(chosen=B, version=2, decision_id="dec-b", session_id="s-b"),
        }

        def fake_urlopen(request, timeout=0):
            decision_id = request.full_url.split("/decisions/", 1)[1].split("?", 1)[0]
            return Response(json.dumps(docs[decision_id]))

        with tempfile.TemporaryDirectory() as td:
            source = make_source(Path(td), go_url="http://controller:8080")
            plugin = make_plugin(source)
            with mock.patch.object(mod.urllib.request, "urlopen", fake_urlopen):
                ctx_a = RoutingContext(
                    candidate_models=[A, B],
                    metadata={"decision_id": "dec-a", "session_id": "s-a"},
                )
                ctx_b = RoutingContext(
                    candidate_models=[A, B],
                    metadata={"decision_id": "dec-b", "session_id": "s-b"},
                )

                async def run_both():
                    await asyncio.gather(plugin.run(ctx_a), plugin.run(ctx_b))

                asyncio.run(run_both())

            self.assertEqual(ctx_a.candidate_models, [A])
            self.assertEqual(ctx_b.candidate_models, [B])

    def test_chosen_not_in_candidates_fails_closed(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(chosen="openai/nope", decision_id="d1", session_id="s1")),
                encoding="utf-8",
            )
            plugin = make_plugin(source)
            _, ctx = self.run_plugin(plugin, [A, B])
            self.assertEqual(ctx.candidate_models, [])

    def test_fail_mode_raise(self):
        old = mod.FAIL_MODE
        try:
            mod.FAIL_MODE = "raise"
            with tempfile.TemporaryDirectory() as td:
                plugin = make_plugin(make_source(Path(td)))
                with self.assertRaises(RuntimeError):
                    asyncio.run(plugin.run(RoutingContext(candidate_models=[A, B], metadata={})))
        finally:
            mod.FAIL_MODE = old

    def test_empty_candidates_rejected(self):
        with tempfile.TemporaryDirectory() as td:
            source = make_source(Path(td))
            plugin = make_plugin(source)
            with self.assertRaises(ValueError):
                asyncio.run(
                    plugin.run(
                        RoutingContext(
                            candidate_models=[],
                            metadata={"decision_id": "d1", "session_id": "s1"},
                        )
                    )
                )
            self.assertEqual(read_audit(Path(td))[-1]["reasons"], ["empty_candidates"])

    def test_diagnostic_flush_does_not_block_the_event_loop(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(chosen=A, decision_id="d1", session_id="s1")),
                encoding="utf-8",
            )
            original_flush = source.flush

            def slow_flush():
                time.sleep(0.3)
                original_flush()

            source.flush = slow_flush
            plugin = make_plugin(source)
            ticks = 0
            done = False

            async def heartbeat():
                nonlocal ticks
                while not done:
                    ticks += 1
                    await asyncio.sleep(0.01)

            async def scenario():
                nonlocal done
                beat = asyncio.create_task(heartbeat())
                await asyncio.sleep(0.05)
                before = ticks
                await plugin.run(
                    RoutingContext(
                        candidate_models=[A, B],
                        metadata={"decision_id": "d1", "session_id": "s1"},
                    )
                )
                after = ticks
                done = True
                await beat
                return after - before

            self.assertGreater(asyncio.run(scenario()), 5,
                               "file diagnostics blocked the event loop")

    def test_concurrent_flush_serializes_the_shared_temp_file(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            source.last = pol.load_state(
                json.dumps(state_doc(decision_id="d1", session_id="s1"))
            )
            for i in range(20):
                source.remember({"decision_id": f"d-{i}", "session_id": "s1", "selected": A})

            real_replace = mod.os.replace
            state_lock = threading.Lock()
            active = 0
            max_active = 0

            def observed_replace(src, dst):
                nonlocal active, max_active
                with state_lock:
                    active += 1
                    max_active = max(max_active, active)
                time.sleep(0.02)
                real_replace(src, dst)
                with state_lock:
                    active -= 1

            with mock.patch.object(mod.os, "replace", observed_replace):
                with ThreadPoolExecutor(max_workers=8) as pool:
                    list(pool.map(lambda _: source.flush(), range(8)))

            self.assertEqual(max_active, 1, "concurrent flushes replaced current.json together")
            self.assertEqual(len(read_audit(tmp)), 20, "concurrent flush lost audit records")
            self.assertIsInstance(
                json.loads((tmp / "current.json").read_text(encoding="utf-8")), dict
            )

    def test_failed_audit_write_is_retried_on_the_next_flush(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp)
            source.remember({"decision_id": "d-retry", "session_id": "s1", "selected": A})
            old_audit_file = mod.AUDIT_FILE
            try:
                mod.AUDIT_FILE = str(tmp / "missing" / "audit.jsonl")
                source.flush()
                self.assertFalse((tmp / "audit.jsonl").exists())
                self.assertEqual(len(source.audit), 1, "the failed audit batch was discarded")
                mod.AUDIT_FILE = old_audit_file
                source.flush()
            finally:
                mod.AUDIT_FILE = old_audit_file
            records = read_audit(tmp)
            self.assertEqual([rec["decision_id"] for rec in records], ["d-retry"])

    def test_concurrent_requests_keep_per_request_audit_results(self):
        docs = {
            "good": state_doc(chosen=A, decision_id="good", session_id="s-good"),
        }
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            source = make_source(tmp, go_url="http://controller:8080")

            def fake_fetch(decision_id, session_id):
                time.sleep(0.05)
                if decision_id not in docs:
                    raise ValueError("decision unavailable")
                return pol.load_state(json.dumps(docs[decision_id]))

            source.fetch = fake_fetch
            plugin = make_plugin(source)

            async def scenario():
                await asyncio.gather(
                    plugin.run(
                        RoutingContext(
                            candidate_models=[A, B],
                            metadata={"decision_id": "good", "session_id": "s-good"},
                        )
                    ),
                    plugin.run(
                        RoutingContext(
                            candidate_models=[A, B],
                            metadata={"decision_id": "bad", "session_id": "s-bad"},
                        )
                    ),
                )

            asyncio.run(scenario())
            records = {rec["decision_id"]: rec for rec in read_audit(tmp)}
            self.assertEqual(records["good"]["selected"], A)
            self.assertEqual(records["bad"]["reasons"], ["decision_unavailable"])
            self.assertEqual(records["bad"]["session_id"], "s-bad")


class PolicyIdentityTest(unittest.TestCase):
    def test_parse_state_preserves_request_identity(self):
        doc = pol.parse_state(state_doc(decision_id="d1", session_id="s1"))
        self.assertEqual(doc["decision_id"], "d1")
        self.assertEqual(doc["session_id"], "s1")


if __name__ == "__main__":
    unittest.main()
