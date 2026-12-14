"""Regression tests for the Bifrost proof harnesses."""

import importlib.util
import json
import os
import sys
import tempfile
import threading
import time
import unittest
import urllib.request
from http.server import ThreadingHTTPServer
from unittest import mock

DEPLOY = os.path.dirname(os.path.abspath(__file__))
SPIKE = os.path.join(DEPLOY, "bifrost-spike")


def load_module(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class PublishedPortsTest(unittest.TestCase):
    def setUp(self):
        self.overlay = load_module("overlay_check", os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py"))

    def test_every_normalized_service_port_is_read(self):
        document = {"services": {
            "one": {"ports": [{"host_ip": "127.0.0.1", "published": "8080", "target": 8080}]},
            "two": {"ports": [{"host_ip": "::1", "published": 9000, "target": 4000}]},
        }}
        ports = self.overlay.parse_published_ports(document)
        self.assertEqual({"one", "two"}, {entry["service"] for entry in ports})
        self.assertEqual(["127.0.0.1", "::1"], [entry["host_ip"] for entry in ports])

    def test_a_missing_binding_is_a_failure_not_a_partial_success(self):
        for document in (
            {},
            {"services": {}},
            {"services": {"one": {"ports": [{"published": "8080", "target": 8080}]}}},
            {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "target": 8080}]}}},
        ):
            with self.subTest(document=document):
                with self.assertRaises(ValueError):
                    self.overlay.parse_published_ports(document)

    def test_runtime_bindings_must_match_every_resolved_publication(self):
        expected = [
            {"service": "one", "host_ip": "127.0.0.1", "published": "dynamic", "target": 8080},
            {"service": "two", "host_ip": "::1", "published": "9000", "target": 4000},
        ]
        runtime = [
            {"service": "one", "target": 8080, "host_ip": "127.0.0.1", "host_port": "49100"},
            {"service": "two", "target": 4000, "host_ip": "::1", "host_port": "9000"},
        ]
        self.assertEqual((True, []), self.overlay.Proof.bindings_match(expected, runtime))
        missing = runtime[:1]
        self.assertFalse(self.overlay.Proof.bindings_match(expected, missing)[0])
        extra = runtime + [{"service": "three", "target": 5000, "host_ip": "127.0.0.1", "host_port": "49101"}]
        self.assertFalse(self.overlay.Proof.bindings_match(expected, extra)[0])


class ThreadLifecycleTest(unittest.TestCase):
    def test_a_hung_worker_is_reported(self):
        support = load_module("proof_support", os.path.join(SPIKE, "proof_support.py"))
        release = threading.Event()
        worker = threading.Thread(target=release.wait)
        worker.start()
        try:
            self.assertEqual([worker], support.join_threads([worker], 0.1))
        finally:
            release.set()
            worker.join(5)
        self.assertFalse(worker.is_alive())

    def test_the_overlay_times_out_waiting_for_a_provider_call(self):
        overlay = load_module("overlay_timeout", os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py"))
        proof = object.__new__(overlay.Proof)
        proof.stub_state = lambda: {"calls": []}
        seen, calls = proof.wait_for_provider_call(timeout=0.1)
        self.assertFalse(seen)
        self.assertEqual([], calls)

    def test_the_overlay_reports_a_hung_worker(self):
        overlay = load_module("overlay_worker", os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py"))
        release = threading.Event()
        worker = threading.Thread(target=release.wait)
        worker.start()
        try:
            self.assertEqual([worker], overlay.join_threads([worker], 0.1))
        finally:
            release.set()
            worker.join(5)

    def test_a_provider_call_detail_does_not_carry_credentials(self):
        published = load_module("e2e_published", os.path.join(SPIKE, "e2e-published.py"))
        summary = published.provider_call_summary({
            "call_id": 7, "instance": "a", "auth": "Bearer secret",
            "request_id": "request-1", "quota_attempt": "1", "lifecycle": "open",
        })
        self.assertEqual("request-1", summary["request_id"])
        self.assertNotIn("auth", summary)


class StubIdentityTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.stub = load_module("bifrost_stub", os.path.join(SPIKE, "stub.py"))
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), cls.stub.Handler)
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.base = "http://127.0.0.1:%d" % cls.server.server_port

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()
        cls.thread.join(5)
        if cls.thread.is_alive():
            raise AssertionError("the stub server thread is still running")

    def setUp(self):
        with self.stub.LOCK:
            self.stub.STATE["calls"].clear()
            self.stub.STATE["admits"].clear()

    def post(self, path, body, headers=None):
        request = urllib.request.Request(self.base + path, data=json.dumps(body).encode(), method="POST")
        request.add_header("content-type", "application/json")
        for name, value in (headers or {}).items():
            request.add_header(name, value)
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.read()

    def test_the_provider_and_the_admission_record_the_identity_headers(self):
        headers = {"x-quota-request-id": "request-1", "x-quota-attempt": "1"}
        self.post("/v1/alias/decisions/dec-uproof/admit",
                  {"session_id": "sess-uproof", "attempt_id": "attempt-1"}, headers)
        self.post("/a/v1/chat/completions", {"model": "m", "messages": []}, headers)
        with self.stub.LOCK:
            admission = self.stub.STATE["admits"][0]
            call = self.stub.STATE["calls"][0]
        self.assertEqual(("request-1", "1"),
                         (admission["request_id"], admission["attempt_number"]))
        self.assertEqual(("request-1", "1"),
                         (call["quota_request_id"], call["quota_attempt"]))
        self.assertEqual("request-1", call["request_id"])

    def test_each_stream_records_its_own_open_and_completed_lifecycle(self):
        self.post("/reset", {})
        self.post("/control", {"instance": "a", "mode": "hold", "after": 1})
        errors = []

        def stream():
            try:
                self.post("/a/v1/chat/completions", {
                    "model": "m", "messages": [], "stream": True,
                })
            except Exception as error:  # noqa: BLE001 - the test reports the public error
                errors.append(error)

        worker = threading.Thread(target=stream)
        worker.daemon = True
        worker.start()
        deadline = time.monotonic() + 5
        opened = {}
        while time.monotonic() < deadline:
            with self.stub.LOCK:
                opened = self.stub.STATE["calls"][0] if self.stub.STATE["calls"] else {}
            if opened.get("stream_open"):
                break
            time.sleep(0.01)
        self.assertTrue(opened.get("stream_open"), opened)
        self.assertEqual("open", opened.get("lifecycle"))
        self.post("/release", {})
        worker.join(5)
        self.assertFalse(worker.is_alive(), "the stream worker did not finish")
        self.assertFalse(errors, errors)
        with self.stub.LOCK:
            completed = self.stub.STATE["calls"][0]
        self.assertEqual("completed", completed.get("lifecycle"))
        self.assertTrue(completed.get("stream_finished"))
        self.assertFalse(completed.get("stream_open"))


class CancelProofContractTest(unittest.TestCase):
    def setUp(self):
        self.report = load_module("cancel_report", os.path.join(DEPLOY, "bifrost-bench", "cancel-report.py"))

    def test_load_must_reach_the_provider_with_its_own_identity(self):
        work = tempfile.mkdtemp(prefix="cancel-report-test-")
        client = {"status": 200, "cancelled": True, "closed_before_the_first_event": True,
                  "closed_after_the_first_event": False, "sse_events": 0, "bytes_received": 0}
        cancelled_call = {
            "call_id": 1, "instance": "a", "request_id": "request-1",
            "quota_request_id": "request-1", "quota_attempt": "1", "stream": True,
            "lifecycle": "disconnected", "stream_opened": True, "stream_open": False,
            "stream_finished": False, "stream_disconnected": True,
        }
        load_call = {
            "call_id": 2, "instance": "b", "request_id": "load-1",
            "quota_request_id": "load-1", "quota_attempt": "1", "stream": True,
            "lifecycle": "completed", "stream_opened": True, "stream_open": False,
            "stream_finished": True, "stream_disconnected": False,
        }
        state = {
            "calls": [cancelled_call, load_call],
            "admits": [
                {"id": "dec-u1", "attempt": "attempt-1", "request_id": "request-1",
                 "attempt_number": "1"},
                {"id": "dec-ubload1", "attempt": "attempt-load-1", "request_id": "load-1",
                 "attempt_number": "1"},
            ],
            "consumes": [
                {"id": "dec-u1", "status": 200},
                {"id": "dec-ubload1", "status": 200},
            ],
            "usage": [
                {"decision_id": "dec-u1", "request_id": "request-1", "attempt": 1,
                 "attempt_id": "attempt-1", "outcome": "CANCELLED"},
                {"decision_id": "dec-ubload1", "request_id": "load-1", "attempt": 1,
                 "attempt_id": "attempt-load-1", "outcome": "SUCCESS"},
            ],
            # The global counters deliberately say nothing: the proof must use
            # the lifecycle of the calls themselves.
            "complete": 0, "open_streams": 0, "disconnects": 0,
        }
        barrier = {
            "calls": [dict(load_call, lifecycle="open", stream_open=True, stream_finished=False)],
            "held": 1,
        }
        cancellation = {
            "calls": [cancelled_call, dict(load_call, lifecycle="open", stream_open=True, stream_finished=False)],
        }
        for name, document in (
            ("client-early.json", client),
            ("state-early.json", state),
            ("barrier-early.json", barrier),
            ("cancel-early.json", cancellation),
            ("load-early.json", [{"index": 1, "exit_code": 0, "terminated": True}]),
        ):
            with open(os.path.join(work, name), "w") as handle:
                json.dump(document, handle)
        try:
            with mock.patch.dict(os.environ, {"CANCEL_LOAD": "1"}):
                entry = self.report.case(work, "early")
            checks = self.report.conditions(entry, "early")
            self.assertTrue(all(checks.values()), checks)
            state["consumes"].append({"id": "dec-u1", "status": 409})
            with open(os.path.join(work, "state-early.json"), "w") as handle:
                json.dump(state, handle)
            with mock.patch.dict(os.environ, {"CANCEL_LOAD": "1"}):
                entry = self.report.case(work, "early")
            checks = self.report.conditions(entry, "early")
            self.assertFalse(checks["the decision has exactly one successful consumption"], checks)
        finally:
            import shutil
            shutil.rmtree(work, ignore_errors=True)

    def test_missing_state_is_a_failed_proof_not_an_empty_pass(self):
        work = tempfile.mkdtemp(prefix="cancel-report-test-")
        try:
            with mock.patch.dict(os.environ, {"CANCEL_LOAD": "1"}):
                entry = self.report.case(work, "early")
            checks = self.report.conditions(entry, "early")
            self.assertFalse(checks["the proof state was read"], checks)
            self.assertFalse(all(checks.values()), checks)
        finally:
            import shutil
            shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
