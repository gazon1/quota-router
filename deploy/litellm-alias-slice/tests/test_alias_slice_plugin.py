"""Unit tests for AliasSlicePlugin/StateStore without Docker or LiteLLM.

Covers the plugin's core safety properties: fail-closed on no state, chosen-only
selection, audit record shape, and fail_mode=raise. The litellm RoutingContext is
stubbed by tests/conftest.py.
"""

from __future__ import annotations

import asyncio
import json
import unittest
from datetime import UTC, datetime

import alias_slice_plugin as mod
import alias_slice_policy as pol
from litellm.types.router import RoutingContext

NOW = datetime(2026, 12, 9, 12, 0, tzinfo=UTC)
A = "openai/slice-upstream-a"
B = "openai/slice-upstream-b"


def state_doc(chosen=A, version=1, observed_at=None, max_age=600, ticket="t1"):
    observed_at = observed_at or datetime.now(UTC)
    return {
        "version": version,
        "observed_at": observed_at.isoformat().replace("+00:00", "Z"),
        "max_age_seconds": max_age,
        "chosen_deployment": chosen,
        "ticket": ticket,
    }


def make_store(tmp_path, *, go_url=""):
    # Avoid the background poll thread touching shared env/files; tests drive poll() directly.
    mod.AUDIT_FILE = str(tmp_path / "audit.jsonl")
    mod.READS_FILE = str(tmp_path / "reads.jsonl")
    mod.CURRENT_FILE = str(tmp_path / "current.json")
    store = mod.StateStore.__new__(mod.StateStore)
    store.go_url = go_url
    store.state_file = str(tmp_path / "state.json")
    import threading

    store.lock = threading.Lock()
    store.state = None
    store.version = 0
    store.digest = ""
    store.error = ""
    store.reads = []
    store.request_file_reads = 0
    store.audit = []
    store.stopping = True  # no loop
    store.thread = None
    return store


def make_plugin(store):
    plugin = mod.AliasSlicePlugin.__new__(mod.AliasSlicePlugin)
    plugin.store = store
    return plugin


class StateStorePollTest(unittest.TestCase):
    def test_file_poll_publishes_valid_state(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(chosen=A, version=1)), encoding="utf-8"
            )
            store.poll()
            self.assertIsNotNone(store.current())
            self.assertEqual(store.current()["chosen_deployment"], A)
            self.assertEqual(store.current()["version"], 1)
            self.assertEqual(store.error, "")

    def test_invalid_state_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            (tmp / "state.json").write_text("not json", encoding="utf-8")
            store.poll()
            self.assertIsNone(store.current())
            self.assertNotEqual(store.error, "")

    def test_rollback_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            (tmp / "state.json").write_text(json.dumps(state_doc(version=2)), encoding="utf-8")
            store.poll()
            self.assertEqual(store.current()["version"], 2)
            # rollback to version 1
            (tmp / "state.json").write_text(json.dumps(state_doc(version=1)), encoding="utf-8")
            store.poll()
            self.assertIsNone(store.current())
            self.assertIn("rollback", store.error)

    def test_same_version_different_content_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            (tmp / "state.json").write_text(
                json.dumps(state_doc(version=1, chosen=A)), encoding="utf-8"
            )
            store.poll()
            self.assertEqual(store.current()["chosen_deployment"], A)
            # same version, different chosen_deployment
            (tmp / "state.json").write_text(
                json.dumps(state_doc(version=1, chosen=B)), encoding="utf-8"
            )
            store.poll()
            self.assertIsNone(store.current())
            self.assertIn("same version", store.error)


class StateStoreHTTPTest(unittest.TestCase):
    def test_fetch_sends_configured_bearer_token(self):
        import tempfile
        from pathlib import Path
        from unittest import mock

        seen = {}

        class Response:
            def read(self):
                return json.dumps(state_doc(chosen=A, version=1)).encode()

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

        def fake_urlopen(request, timeout=0):
            seen["auth"] = request.get_header("Authorization")
            return Response()

        old = mod.GO_TOKEN
        try:
            mod.GO_TOKEN = "secret"
            with tempfile.TemporaryDirectory() as td:
                store = make_store(Path(td), go_url="http://controller:8080")
                with mock.patch.object(mod.urllib.request, "urlopen", fake_urlopen):
                    store.poll()
            self.assertEqual(seen["auth"], "Bearer secret")
            self.assertEqual(store.current()["chosen_deployment"], A)
        finally:
            mod.GO_TOKEN = old

    def test_go_token_reads_from_file_when_env_is_unset(self):
        import tempfile
        from pathlib import Path
        from unittest import mock

        with tempfile.TemporaryDirectory() as td:
            path = Path(td) / "token"
            path.write_text("from-file\n", encoding="utf-8")
            env = {"ALIAS_GO_TOKEN": "", "ALIAS_GO_TOKEN_FILE": str(path)}
            with mock.patch.dict(mod.os.environ, env, clear=False):
                self.assertEqual(mod._go_token(), "from-file")

    def test_go_token_env_wins_over_file(self):
        import tempfile
        from pathlib import Path
        from unittest import mock

        with tempfile.TemporaryDirectory() as td:
            path = Path(td) / "token"
            path.write_text("from-file", encoding="utf-8")
            env = {"ALIAS_GO_TOKEN": "from-env", "ALIAS_GO_TOKEN_FILE": str(path)}
            with mock.patch.dict(mod.os.environ, env, clear=False):
                self.assertEqual(mod._go_token(), "from-env")

    def test_go_token_missing_file_is_empty(self):
        from unittest import mock

        env = {"ALIAS_GO_TOKEN": "", "ALIAS_GO_TOKEN_FILE": "/nonexistent/token"}
        with mock.patch.dict(mod.os.environ, env, clear=False):
            self.assertEqual(mod._go_token(), "")

    def test_fetch_sends_no_header_without_token(self):
        import tempfile
        from pathlib import Path
        from unittest import mock

        seen = {}

        class Response:
            def read(self):
                return json.dumps(state_doc(chosen=A, version=1)).encode()

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

        def fake_urlopen(request, timeout=0):
            seen["auth"] = request.get_header("Authorization")
            return Response()

        old = mod.GO_TOKEN
        try:
            mod.GO_TOKEN = ""
            with tempfile.TemporaryDirectory() as td:
                store = make_store(Path(td), go_url="http://controller:8080")
                with mock.patch.object(mod.urllib.request, "urlopen", fake_urlopen):
                    store.poll()
            self.assertIsNone(seen["auth"])
        finally:
            mod.GO_TOKEN = old


class AliasSlicePluginRunTest(unittest.TestCase):
    def run_plugin(self, plugin, candidates, session_id="s1"):
        ctx = RoutingContext(candidate_models=candidates, metadata={"session_id": session_id, "decision_ticket": "t1"})
        return asyncio.run(plugin.run(ctx)), ctx

    def test_no_state_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            store = make_store(Path(td))
            plugin = make_plugin(store)
            _, ctx = self.run_plugin(plugin, [A, B])
            self.assertEqual(ctx.candidate_models, [])
            self.assertEqual(len(store.audit), 1)
            self.assertIsNone(store.audit[0]["selected"])
            self.assertIn("no_state", store.audit[0]["reasons"])

    def test_selects_chosen_only(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=3)))
            plugin = make_plugin(store)
            _, ctx = self.run_plugin(plugin, [A, B])
            self.assertEqual(ctx.candidate_models, [A])
            rec = store.audit[-1]
            self.assertEqual(rec["selected"], A)
            self.assertEqual(rec["state_version"], 3)
            self.assertEqual(rec["session_id"], "s1")

    def test_chosen_not_in_candidates_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            store.state = pol.load_state(json.dumps(state_doc(chosen="openai/nope", version=1)))
            plugin = make_plugin(store)
            _, ctx = self.run_plugin(plugin, [A, B])
            self.assertEqual(ctx.candidate_models, [])

    def test_missing_ticket_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=1)))
            plugin = make_plugin(store)
            ctx = RoutingContext(candidate_models=[A, B], metadata={"session_id": "s1"})
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertIn("invalid_ticket", store.audit[-1]["reasons"])

    def test_wrong_ticket_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=1)))
            plugin = make_plugin(store)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={"session_id": "s1", "decision_ticket": "wrong"},
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertIn("invalid_ticket", store.audit[-1]["reasons"])

    def test_header_ticket_is_accepted_when_metadata_is_absent(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            store = make_store(Path(td))
            store.state = pol.load_state(
                json.dumps(state_doc(chosen=A, version=1, ticket="header-ticket"))
            )
            plugin = make_plugin(store)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={"headers": {"X-Decision-Ticket": "header-ticket"}},
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [A])

    def test_header_ticket_mismatch_fails_closed(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            store = make_store(Path(td))
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=1)))
            plugin = make_plugin(store)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={"headers": {"x-decision-ticket": "wrong"}},
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertIn("invalid_ticket", store.audit[-1]["reasons"])

    def test_metadata_ticket_takes_precedence_over_header(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            store = make_store(Path(td))
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=1)))
            plugin = make_plugin(store)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={
                    "decision_ticket": "wrong",
                    "headers": {"x-decision-ticket": "t1"},
                },
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertIn("invalid_ticket", store.audit[-1]["reasons"])

    def test_parallel_decision_does_not_accept_latest_doc_for_another_ticket(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            store = make_store(tmp)
            # Request A carries ticket A, but request B's later decision is the
            # only published state. A must fail closed instead of accepting B's
            # chosen deployment as its own.
            store.state = pol.load_state(
                json.dumps(state_doc(chosen=B, version=2, ticket="ticket-b"))
            )
            plugin = make_plugin(store)
            ctx = RoutingContext(
                candidate_models=[A, B],
                metadata={"session_id": "s1", "decision_ticket": "ticket-a"},
            )
            asyncio.run(plugin.run(ctx))
            self.assertEqual(ctx.candidate_models, [])
            self.assertIn("invalid_ticket", store.audit[-1]["reasons"])

    def test_fail_mode_raise(self):
        import tempfile
        from pathlib import Path

        old = mod.FAIL_MODE
        try:
            mod.FAIL_MODE = "raise"
            with tempfile.TemporaryDirectory() as td:
                store = make_store(Path(td))
                plugin = make_plugin(store)
                with self.assertRaises(RuntimeError):
                    asyncio.run(plugin.run(RoutingContext(candidate_models=[A, B], metadata={})))
        finally:
            mod.FAIL_MODE = old

    def test_empty_candidates_rejected(self):
        import tempfile
        from pathlib import Path

        with tempfile.TemporaryDirectory() as td:
            store = make_store(Path(td))
            store.state = pol.load_state(json.dumps(state_doc(chosen=A, version=1)))
            plugin = make_plugin(store)
            with self.assertRaises(ValueError):
                asyncio.run(plugin.run(RoutingContext(candidate_models=[], metadata={})))
            self.assertEqual(store.audit[-1]["reasons"], ["empty_candidates"])


if __name__ == "__main__":
    unittest.main()
