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


class CancelProofContractTest(unittest.TestCase):
    def setUp(self):
        self.report = load_module("cancel_report", os.path.join(DEPLOY, "bifrost-bench", "cancel-report.py"))

    def test_load_must_reach_the_provider_with_its_own_identity(self):
        work = tempfile.mkdtemp(prefix="cancel-report-test-")
        client = {"cancelled": True, "closed_before_the_first_event": True,
                  "closed_after_the_first_event": False, "sse_events": 0, "bytes_received": 0}
        state = {
            "calls": [
                {"instance": "a", "request_id": "request-1", "quota_request_id": "request-1",
                 "quota_attempt": "1"},
                {"instance": "b", "request_id": "load-1", "quota_request_id": "load-1",
                 "quota_attempt": "1"},
            ],
            "admits": [{"id": "dec-u1", "attempt": "attempt-1", "request_id": "request-1",
                        "attempt_number": "1"}],
            "consumes": [{"id": "dec-u1", "status": 200}],
            "usage": [{"decision_id": "dec-u1", "request_id": "request-1", "attempt": 1,
                       "attempt_id": "attempt-1", "outcome": "CANCELLED"}],
            "complete": 0, "open_streams": 0, "disconnects": 1,
        }
        with open(os.path.join(work, "client-early.json"), "w") as handle:
            json.dump(client, handle)
        with open(os.path.join(work, "state-early.json"), "w") as handle:
            json.dump(state, handle)
        try:
            with mock.patch.dict(os.environ, {"CANCEL_LOAD": "1"}):
                entry = self.report.case(work, "early")
            checks = self.report.conditions(entry, "early")
            self.assertTrue(all(checks.values()), checks)
            state["calls"][1]["quota_request_id"] = "request-1"
            with open(os.path.join(work, "state-early.json"), "w") as handle:
                json.dump(state, handle)
            with mock.patch.dict(os.environ, {"CANCEL_LOAD": "1"}):
                entry = self.report.case(work, "early")
            checks = self.report.conditions(entry, "early")
            self.assertFalse(checks["every load request had its own identity"], checks)
        finally:
            import shutil
            shutil.rmtree(work, ignore_errors=True)

    def test_the_load_carries_the_virtual_key_and_waits_for_the_provider(self):
        path = os.path.join(DEPLOY, "bifrost-bench", "cancel-check.sh")
        with open(path) as handle:
            script = handle.read()
        start = script.index("start_load()")
        cancel = script.index("cancel-client.py", start)
        load = script[start:cancel]
        self.assertIn('x-bf-vk: $virtual_key', load)
        self.assertIn("wait_for_load_provider", load)
        self.assertNotIn("2>&1 || true", load)


if __name__ == "__main__":
    unittest.main()
