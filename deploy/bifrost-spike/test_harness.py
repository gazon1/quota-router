"""The tests of the infrastructure the proofs of the image share.

The proofs of the image are the proof of the artifact, and a harness that
lies about the world makes them lie with it. Two properties of the harness
carry the proofs:

  * every request is bounded in time. A Controller that hangs, a double
    that stops answering and a request that never comes back must not
    hold the proof forever, and a request that gave up is an error of the
    reading and not an empty answer;
  * every port of a run is a port of that run. Two proofs that run at the
    same time, and a port that was taken between the moment the harness
    named it and the moment the thing that uses it binds it, are the two
    ways a proof measures the wrong process.

The tests use servers of the loopback of the host and never the network of
the world, and they wait for a state and never for a delay.
"""
import http.server
import os
import sys
import threading
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from harness import (  # noqa: E402 - the module of the proof sits next to it
    HAS_HTTPX,
    HttpClient,
    PORT_ATTEMPTS,
    Ports,
    Recorder,
    SPOOL_INT_FIELDS,
    SPOOL_REASON_CODES,
    SPOOL_REFUSAL_CODES,
    ReadError,
    port_is_free,
    read_spool_status,
    validate_spool_status,
    with_a_port,
)


class Server:
    """A server of the loopback that answers, or that never answers."""

    def __init__(self, answer=True):
        self.release = threading.Event()

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):  # noqa: N802 - the name is the one of the library
                if not answer:
                    # The answer never comes: the request of the client is
                    # the only thing that can end it.
                    self.server.release.wait(30)
                try:
                    self.send_response(200)
                    self.send_header("Content-Length", "2")
                    self.end_headers()
                    self.wfile.write(b"{}")
                except OSError:
                    pass

            def log_message(self, *args):
                pass

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.release = self.release
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    @property
    def url(self):
        return "http://127.0.0.1:%d/" % self.httpd.server_address[1]

    def stop(self):
        self.release.set()
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=10)


@unittest.skipUnless(HAS_HTTPX, "httpx is not installed: the client of the proofs needs it")
class HttpTimeoutTest(unittest.TestCase):
    """Every request of the proofs is bounded in time."""

    def test_the_default_timeout_bounds_the_request(self):
        server = Server(answer=False)
        client = HttpClient(timeout=0.5)
        try:
            started = time.monotonic()
            status, body, error = client.request("GET", server.url)
            elapsed = time.monotonic() - started
        finally:
            client.close()
            server.stop()
        self.assertEqual(0, status, "a request that gave up has no status of its own")
        self.assertEqual(b"", body)
        self.assertIsNotNone(error, "a request that gave up is an error and not an empty answer")
        self.assertIn("timed out", error)
        self.assertLess(elapsed, 10, "the request was not bounded in time")

    def test_the_explicit_timeout_overrides_the_default(self):
        server = Server(answer=False)
        client = HttpClient(timeout=30)
        try:
            started = time.monotonic()
            status, _body, error = client.request("GET", server.url, timeout=0.5)
            elapsed = time.monotonic() - started
        finally:
            client.close()
            server.stop()
        self.assertEqual(0, status)
        self.assertIsNotNone(error, "the explicit timeout was not the one of the request")
        self.assertLess(elapsed, 10, "the explicit timeout did not bound the request")

    def test_the_json_read_keeps_the_contract_of_the_request(self):
        server = Server(answer=False)
        client = HttpClient(timeout=0.5)
        try:
            document, error = client.json("GET", server.url)
        finally:
            client.close()
            server.stop()
        self.assertIsNone(document, "a request that gave up has no document")
        self.assertIsNotNone(error, "a request that gave up is an error and not an empty document")
        self.assertIn("timed out", error)

    def test_a_hanging_endpoint_does_not_stop_the_harness(self):
        hanging = Server(answer=False)
        answering = Server(answer=True)
        client = HttpClient(timeout=0.5)
        try:
            status, _body, error = client.request("GET", hanging.url)
            self.assertEqual(0, status)
            self.assertIsNotNone(error)
            # The proof goes on with the next reading: a hanging endpoint
            # cost the request its answer and not the whole proof.
            status, _body, error = client.request("GET", answering.url)
        finally:
            client.close()
            hanging.stop()
            answering.stop()
        self.assertIsNone(error, "the client did not serve the next request")
        self.assertEqual(200, status)


class PortTest(unittest.TestCase):
    """The ports of a run are the ports of that run."""

    def test_two_ports_of_one_run_are_different(self):
        ports = Ports()
        try:
            first = ports.reserve()
            second = ports.reserve()
        finally:
            ports.release_all()
        self.assertNotEqual(first, second, "two ports of one run are the same port")

    def test_a_reserved_port_is_held(self):
        ports = Ports()
        try:
            port = ports.reserve()
            self.assertFalse(port_is_free(port), "the reserved port was not held")
        finally:
            ports.release_all()
        self.assertTrue(port_is_free(port), "the released port was not given back")

    def test_a_port_of_another_process_is_not_taken(self):
        taken = Ports()
        try:
            port = taken.reserve()
            other = Ports()
            try:
                mine = other.reserve()
            finally:
                other.release_all()
        finally:
            taken.release_all()
        self.assertNotEqual(port, mine, "the port of another process was taken")

    def test_a_taken_port_leads_to_a_controlled_retry(self):
        ports = Ports()
        attempts = []
        cleanups = []

        def attempt(port):
            attempts.append(port)
            return False, "the thing did not start on the port %d" % port

        def cleanup():
            cleanups.append(len(attempts))

        try:
            port, ok, detail = with_a_port(ports, attempt, cleanup=cleanup)
        finally:
            ports.release_all()
        self.assertFalse(ok, "the proof took a port that did not work")
        self.assertEqual(0, port)
        self.assertEqual(PORT_ATTEMPTS, len(attempts), "the attempts are not bounded")
        self.assertEqual(PORT_ATTEMPTS, len(cleanups), "a failed attempt left its resources")
        self.assertIn("did not start", detail)

    def test_the_next_port_is_tried_after_a_failed_start(self):
        ports = Ports()
        attempts = []
        cleanups = []

        def attempt(port):
            attempts.append(port)
            if len(attempts) == 1:
                return False, "the port %d was taken" % port
            return True, "the thing started on the port %d" % port

        def cleanup():
            cleanups.append(len(attempts))

        try:
            port, ok, detail = with_a_port(ports, attempt, cleanup=cleanup)
        finally:
            ports.release_all()
        self.assertTrue(ok, "the proof did not try another port: %s" % detail)
        self.assertNotEqual(0, port)
        self.assertEqual(2, len(attempts))
        self.assertEqual(1, len(cleanups), "the failed attempt left its resources")

    def test_a_failing_attempt_leaves_no_resources(self):
        ports = Ports()
        stopped = []

        class Process:
            def stop(self):
                stopped.append(True)

        process = Process()

        def attempt(_port):
            raise RuntimeError("the thing did not start")

        def cleanup():
            process.stop()

        try:
            _port, ok, detail = with_a_port(ports, attempt, cleanup=cleanup)
        finally:
            ports.release_all()
        self.assertFalse(ok)
        self.assertIn("did not start", detail)
        self.assertEqual(PORT_ATTEMPTS, len(stopped), "a failed attempt left its resources")


class RecorderTest(unittest.TestCase):
    """The report of a proof keeps every failure of the proof."""

    def test_a_failure_of_the_proof_is_not_hidden_by_a_failure_of_the_cleanup(self):
        recorder = Recorder()
        recorder.check("the proof failed", False, "the reason of the failure")
        recorder.problem("the container was not removed")
        report = recorder.write_report("")
        self.assertEqual("failed", report["status"])
        failed = [entry for entry in report["checks"] if not entry["ok"]]
        self.assertEqual(1, len(failed), "the failure of the proof is not in the report")
        self.assertEqual("the reason of the failure", failed[0]["detail"])
        self.assertEqual(["the container was not removed"], report["problems"])

    def test_a_proof_without_a_failure_is_passed(self):
        recorder = Recorder()
        recorder.check("the proof holds", True, "the evidence")
        report = recorder.write_report("")
        self.assertEqual("passed", report["status"])
        self.assertEqual([], report["problems"])


def a_spool_status(**overrides):
    """The status of a spool that holds nothing that needs an operator."""
    status = {
        "healthy": True,
        "pending": 0,
        "delivered": 0,
        "dead_letter": 0,
        "corrupt": 0,
        "reservations": 0,
        "uncertain": 0,
        "storage_errors": 0,
        "recovery_errors": 0,
        "refused": 0,
        "refused_reason": "",
        "reason": "ok",
    }
    status.update(overrides)
    return status


class SpoolStatusTest(unittest.TestCase):
    """The status of the spool is read as a structure, not as a text.

    The status is the evidence the proofs read. A status that is missing a
    field, that carries an unknown code or that contradicts itself is not the
    state of a spool, and a proof that accepts it proves nothing.
    """

    def test_the_state_of_a_spool_that_holds_nothing_is_read(self):
        status = validate_spool_status(a_spool_status())
        self.assertTrue(status["healthy"])

    def test_every_field_of_the_status_is_mandatory(self):
        for field in SPOOL_INT_FIELDS:
            with self.subTest(field=field):
                status = a_spool_status()
                del status[field]
                with self.assertRaises(ReadError):
                    validate_spool_status(status)

    def test_a_field_that_is_not_a_number_is_refused(self):
        for field in SPOOL_INT_FIELDS:
            with self.subTest(field=field):
                with self.assertRaises(ReadError):
                    validate_spool_status(a_spool_status(**{field: "1"}))

    def test_an_unknown_code_of_the_state_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(reason="something_new"))

    def test_the_codes_of_the_bounds_are_known(self):
        for code in ("max_events", "max_bytes"):
            with self.subTest(code=code):
                self.assertIn(code, SPOOL_REASON_CODES)
                self.assertIn(code, SPOOL_REFUSAL_CODES)

    def test_an_unknown_code_of_a_refusal_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(refused=1, refused_reason="full", reason="refused"))

    def test_a_healthy_spool_with_refusals_is_refused(self):
        # The usage event was lost: a status that says healthy hides the
        # loss from the operator.
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(healthy=True, refused=1, refused_reason="max_events"))

    def test_a_spool_with_refusals_and_the_code_ok_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(healthy=False, refused=1, refused_reason="max_events", reason="ok"))

    def test_a_refused_spool_is_read_with_the_code_of_the_bound(self):
        for code in ("max_events", "max_bytes"):
            with self.subTest(code=code):
                status = validate_spool_status(
                    a_spool_status(healthy=False, refused=3, refused_reason=code, reason=code))
                self.assertEqual(3, status["refused"])

    def test_a_healthy_spool_with_another_code_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(healthy=True, reason="backlog"))

    def test_a_code_of_a_refusal_without_a_refusal_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(refused=0, refused_reason="max_bytes"))

    def test_a_refusal_without_a_code_is_refused(self):
        with self.assertRaises(ReadError):
            validate_spool_status(a_spool_status(healthy=False, refused=1, refused_reason="", reason="refused"))

    def test_a_status_that_is_not_json_is_refused(self):
        with self.assertRaises(ReadError):
            read_spool_status("{not json")


if __name__ == "__main__":
    unittest.main()
