"""Tests for the LiteLLM callback shim (issue #69).

The shim runs inside the proxy image, so the tests stub the one import it
needs from LiteLLM and load the file by path. The payloads are the ones the
pinned image (``ghcr.io/berriai/litellm:v1.110.0``) really produced, measured
against it: the field names are the ones of LiteLLM's
``StandardLoggingPayload``, not the ones the current documentation names.

Run: python3 -m unittest discover -s deploy
"""
import asyncio
import http.server
import importlib.util
import json
import logging
import os
import socket
import sys
import threading
import time
import types
import unittest


def _stub_litellm():
    """The one import the shim needs from LiteLLM.

    The proxy image carries the real one; the tests carry a stand-in, because
    the shim's own mapping is what they check.
    """
    if "litellm.integrations.custom_logger" in sys.modules:
        return

    class CustomLogger:
        pass

    litellm = types.ModuleType("litellm")
    integrations = types.ModuleType("litellm.integrations")
    custom_logger = types.ModuleType("litellm.integrations.custom_logger")
    custom_logger.CustomLogger = CustomLogger
    litellm.integrations = integrations
    integrations.custom_logger = custom_logger
    sys.modules["litellm"] = litellm
    sys.modules["litellm.integrations"] = integrations
    sys.modules["litellm.integrations.custom_logger"] = custom_logger


_stub_litellm()


def _load_shim():
    """The shim, loaded from the file the deployment mounts."""
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "custom_callbacks.py")
    spec = importlib.util.spec_from_file_location("custom_callbacks", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


shim = _load_shim()


class _UsageHandler(http.server.BaseHTTPRequestHandler):
    """The controller of the tests: it answers as the test asks it to.

    The shim posts its usage reports to a real controller here, so the bounds
    of the answer - the deadline and the size - are the bounds of a real
    socket and not of a stub.
    """

    def log_message(self, *args):
        # The access log of the server is noise in the output of the tests.
        pass

    def do_POST(self):
        controller = self.server.controller
        controller.requests += 1
        length = int(self.headers.get("Content-Length") or 0)
        self.rfile.read(length)
        if controller.mode == "refuse":
            self.send_response(controller.status)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        if controller.mode == "huge":
            self.send_response(200)
            self.send_header("Content-Length", str(controller.huge))
            self.end_headers()
            self._write_huge(controller)
            return
        if controller.mode == "dribble":
            # No length: the answer ends when the connection ends. A little
            # every now and then, for as long as the client listens.
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            try:
                while True:
                    self.wfile.write(b"x" * 32)
                    self.wfile.flush()
                    time.sleep(0.02)
            except (BrokenPipeError, ConnectionResetError):
                controller.client_gone = True
            return
        self.send_response(controller.status)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"{}")

    def _write_huge(self, controller):
        """Write a body far larger than the shim may read."""
        written = 0
        try:
            while written < controller.huge:
                self.wfile.write(b"x" * 65536)
                self.wfile.flush()
                written += 65536
        except (BrokenPipeError, ConnectionResetError):
            # The client read what it may and closed the connection.
            controller.client_gone = True


class _Controller:
    """A local controller the shim may post its usage reports to."""

    def __init__(self, mode="normal", status=200):
        self.mode = mode
        self.status = status
        self.requests = 0
        self.client_gone = False
        self.huge = 4 * 1024 * 1024
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _UsageHandler)
        self.server.daemon_threads = True
        self.server.controller = self
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    @property
    def url(self):
        return "http://127.0.0.1:%d/v1/usage" % self.server.server_address[1]

    def close(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)


def _closed_port():
    """A port nothing listens on."""
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


# The LiteLLM release the payloads below were measured on. The deployment
# pins the same release, and PinnedImageTest keeps the two tied together.
MEASURED_LITELLM_VERSION = "v1.110.0"


# The payloads the pinned image produced. Only the fields the shim reads are
# written down; the rest of a real payload is not part of the contract.
def payload(**overrides):
    """One measured payload, with the given fields replaced."""
    base = {
        "status": "success",
        "model": "openai/MiniMax-M2.7",
        "model_group": "minimax/MiniMax-M2.7",
        "custom_llm_provider": "openai",
        "prompt_tokens": 11,
        "completion_tokens": 7,
        "total_tokens": 18,
        "stream": None,
        "startTime": 1795968804.757194,
        "endTime": 1795968804.797115,
        "completionStartTime": 1795968804.797115,
        "error_str": None,
        "error_information": {
            "error_code": "",
            "error_class": "",
            "error_message": "",
        },
        "metadata": {
            "requester_metadata": {
                "request_id": "req-abc",
                "attempt": 2,
                "decision_id": "dec-7",
                "headers": {"x-request-id": "req-abc"},
                "used_client_oauth_token": False,
            },
            "requester_custom_headers": {"x-request-id": "req-abc"},
        },
    }
    base.update(overrides)
    return base


def kwargs_of(payload, stream=False):
    """The callback arguments of one event."""
    return {
        "standard_logging_object": payload,
        "stream": stream,
        "model": "openai/MiniMax-M2.7",
        "custom_llm_provider": "openai",
        "litellm_call_id": "1f594cb8-e91b-4012-85b6-4fabc2792477",
    }


class ReportTest(unittest.TestCase):
    def test_success_carries_the_providers_own_counts(self):
        report = shim.build_report(payload(), False, False)
        self.assertEqual(report["request_id"], "req-abc")
        self.assertEqual(report["attempt"], 2)
        self.assertEqual(report["decision_id"], "dec-7")
        self.assertEqual(report["provider"], "minimax")
        self.assertEqual(report["model"], "minimax/MiniMax-M2.7")
        self.assertEqual(report["outcome"], "SUCCESS")
        self.assertEqual(report["stream_state"], "not_streamed")
        self.assertEqual(report["input_tokens"], 11)
        self.assertEqual(report["output_tokens"], 7)
        self.assertEqual(report["input_provenance"], "provider_reported")
        self.assertEqual(report["output_provenance"], "provider_reported")
        self.assertEqual(report["provenance"], "reported")
        self.assertEqual(report["source"], "litellm.callback")

    def test_a_response_without_a_usage_object_keeps_the_counts_missing(self):
        # A response without a usage object reaches the callback as a usage
        # object full of zeros, so a zero count is no count at all.
        report = shim.build_report(payload(prompt_tokens=0, completion_tokens=0), False, False)
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)
        self.assertNotIn("input_provenance", report)
        self.assertNotIn("output_provenance", report)
        self.assertNotIn("provenance", report)
        self.assertEqual(report["outcome"], "SUCCESS")

    def test_a_zero_count_is_dropped_and_the_observed_one_is_kept(self):
        # A zero is not a measurement, so it is left out; the count that was
        # observed is reported.
        report = shim.build_report(payload(prompt_tokens=0, completion_tokens=5), False, False)
        self.assertNotIn("input_tokens", report)
        self.assertEqual(report["output_tokens"], 5)

    def test_a_failure_before_the_first_token_carries_no_counts(self):
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=0,
                completion_tokens=0,
                error_str="litellm.InternalServerError",
                error_information={
                    "error_code": "500",
                    "error_class": "InternalServerError",
                    "error_message": "boom",
                },
            ),
            False,
            True,
        )
        self.assertEqual(report["outcome"], "FAILED_BEFORE_FIRST_TOKEN")
        self.assertEqual(report["stream_state"], "not_streamed")
        self.assertEqual(report["error_class"], "provider_error")
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)
        # Nothing was delivered, so there is no first token to measure.
        self.assertNotIn("ttft_ms", report)

    def test_a_broken_stream_is_a_partial_stream_with_the_proxy_counts(self):
        # The measured broken stream of the pinned image: it delivered a chunk
        # before it broke, so its first token came before the end of the
        # attempt.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=8,
                completion_tokens=4,
                startTime=1795983274.165963,
                endTime=1795983275.082102,
                completionStartTime=1795983275.005902,
                error_str="Stream ended before a finish_reason was received",
                error_information={
                    "error_code": "",
                    "error_class": "RemoteProtocolError",
                    "error_message": "Stream ended before a finish_reason was received",
                },
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "PARTIAL_STREAM")
        self.assertEqual(report["stream_state"], "interrupted")
        self.assertEqual(report["error_class"], "network")
        self.assertEqual(report["input_tokens"], 8)
        self.assertEqual(report["output_tokens"], 4)
        self.assertEqual(report["output_provenance"], "proxy_reported")
        self.assertEqual(report["provenance"], "estimated")
        # The stream delivered a chunk, so its first token was measured.
        self.assertEqual(report["ttft_ms"], 839)

    def test_a_whole_answer_carries_no_time_to_the_first_token(self):
        # A whole answer has no first token: the proxy reports the end of the
        # attempt as its completion time, so a ttft there would be the request
        # duration under the wrong name.
        report = shim.build_report(payload(), False, False)
        self.assertNotIn("ttft_ms", report)
        self.assertEqual(report["latency_ms"], 39)

    def test_a_stream_carries_the_measured_time_to_the_first_token(self):
        # The measured stream of the pinned image: its first token came before
        # the end of the attempt, so the time to it is a measurement.
        report = shim.build_report(
            payload(
                status="success",
                prompt_tokens=8,
                completion_tokens=7,
                startTime=1795983274.165963,
                endTime=1795983275.082102,
                completionStartTime=1795983275.005902,
            ),
            True,
            False,
        )
        self.assertEqual(report["outcome"], "SUCCESS")
        self.assertEqual(report["stream_state"], "complete")
        self.assertEqual(report["ttft_ms"], 839)

    def test_a_broken_stream_without_counts_is_still_a_partial_stream(self):
        # The counts say how much arrived, the timing says whether anything
        # arrived at all: a stream that delivered a chunk and then broke is a
        # partial stream even when it carries no usable counts.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=0,
                completion_tokens=0,
                startTime=1795983274.165963,
                endTime=1795983275.082102,
                completionStartTime=1795983275.005902,
                error_str="Stream ended before a finish_reason was received",
                error_information={
                    "error_code": "",
                    "error_class": "RemoteProtocolError",
                    "error_message": "Stream ended before a finish_reason was received",
                },
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "PARTIAL_STREAM")
        self.assertEqual(report["stream_state"], "interrupted")
        # The counts were never observed, so they stay missing - not zero.
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)
        self.assertNotIn("provenance", report)

    def test_a_failure_before_the_first_token_is_not_a_partial_stream(self):
        # The measured failure of the pinned image: nothing was delivered, so
        # the first token and the end of the attempt are the same moment.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=0,
                completion_tokens=0,
                startTime=1795983278.154433,
                endTime=1795983278.161692,
                completionStartTime=1795983278.161692,
                error_str="litellm.InternalServerError",
                error_information={
                    "error_code": "500",
                    "error_class": "InternalServerError",
                    "error_message": "boom",
                },
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "FAILED_BEFORE_FIRST_TOKEN")
        self.assertEqual(report["stream_state"], "not_streamed")
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)

    def test_a_cancelled_stream_has_no_counts(self):
        # The proxy estimates the delivered part of a cancelled stream, but
        # that estimate is no usage object: the counts stay missing, not zero.
        report = shim.build_report(
            payload(
                prompt_tokens=8,
                completion_tokens=2,
                error_str="Client disconnected the request",
                error_information={
                    "error_code": "499",
                    "error_class": "ClientDisconnected",
                    "error_message": "Client disconnected the request",
                },
            ),
            True,
            False,
        )
        self.assertEqual(report["outcome"], "CANCELLED")
        self.assertEqual(report["stream_state"], "interrupted")
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)
        # The caller stopped the attempt, so no failure class applies.
        self.assertNotIn("error_class", report)

    def test_a_transport_failure_is_a_network_failure(self):
        # The proxy names a failure that happened while it read the answer
        # "ReadError" and gives it no status code of its own. It is a broken
        # connection, so it is a network failure and not an unknown one.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=8,
                completion_tokens=1,
                startTime=1795984046.000000,
                endTime=1795984046.284000,
                completionStartTime=1795984046.029000,
                error_str="Response payload is not completed",
                error_information={
                    "error_code": "",
                    "error_class": "ReadError",
                    "error_message": "Response payload is not completed",
                },
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "PARTIAL_STREAM")
        self.assertEqual(report["error_class"], "network")

    def test_a_broken_stream_without_a_class_is_a_network_failure(self):
        # The proxy does not always name the failure that broke the stream.
        # A stream that delivered output and then ended badly has only one
        # explanation the payload leaves out: the answer was cut off, so the
        # connection broke.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=8,
                completion_tokens=1,
                startTime=1795984046.000000,
                endTime=1795984046.284000,
                completionStartTime=1795984046.029000,
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "PARTIAL_STREAM")
        self.assertEqual(report["error_class"], "network")

    def test_a_failure_before_the_first_token_keeps_its_unknown_class(self):
        # Nothing was delivered, so the payload is the only witness of what
        # went wrong: an unnamed failure stays unknown.
        report = shim.build_report(
            payload(
                status="failure",
                prompt_tokens=0,
                completion_tokens=0,
                startTime=1795984046.000000,
                endTime=1795984046.284000,
                completionStartTime=1795984046.284000,
            ),
            True,
            True,
        )
        self.assertEqual(report["outcome"], "FAILED_BEFORE_FIRST_TOKEN")
        self.assertEqual(report["error_class"], "unknown")

    def test_a_request_without_an_id_is_not_reported(self):
        # A report of the shim's own would be a second row for an attempt the
        # caller may have reported already.
        without = payload()
        without["metadata"]["requester_metadata"] = {"headers": {}}
        self.assertIsNone(shim.build_report(without, False, False))

    def test_a_request_without_an_attempt_is_its_first_attempt(self):
        # The contract is 1-based, so a request that names no attempt is the
        # first one.
        without = payload()
        del without["metadata"]["requester_metadata"]["attempt"]
        report = shim.build_report(without, False, False)
        self.assertEqual(report["attempt"], 1)

    def test_an_attempt_of_zero_is_its_first_attempt(self):
        # Zero is what the route means by "the first attempt", so the report
        # is kept and stored under the attempt number the contract names.
        zero = payload()
        zero["metadata"]["requester_metadata"]["attempt"] = 0
        report = shim.build_report(zero, False, False)
        self.assertEqual(report["attempt"], 1)

    def test_an_attempt_that_cannot_be_a_number_is_refused(self):
        # The controller refuses such an attempt, so the report is dropped and
        # the mistake is logged rather than losing the usage silently.
        for attempt in (-1, 1.5, "two"):
            with self.subTest(attempt=attempt):
                broken = payload()
                broken["metadata"]["requester_metadata"]["attempt"] = attempt
                with self.assertLogs(shim.log, level="WARNING") as logged:
                    self.assertIsNone(shim.build_report(broken, False, False))
                self.assertIn("attempt", logged.output[0])

    def test_an_attempt_too_large_for_the_controller_is_refused(self):
        # The controller decodes the attempt into a bounded integer, so a
        # number above that range would overflow the decode and take the
        # whole report down with it.
        huge = payload()
        huge["metadata"]["requester_metadata"]["attempt"] = 2**63
        with self.assertLogs(shim.log, level="WARNING") as logged:
            self.assertIsNone(shim.build_report(huge, False, False))
        self.assertIn("attempt", logged.output[0])

    def test_the_largest_attempt_the_controller_can_decode_is_kept(self):
        # The bound itself is a valid attempt number.
        largest = payload()
        largest["metadata"]["requester_metadata"]["attempt"] = 2**63 - 1
        report = shim.build_report(largest, False, False)
        self.assertEqual(report["attempt"], 2**63 - 1)

    def test_a_count_too_large_for_the_controller_is_no_count(self):
        # A count the controller cannot decode is dropped here, so it does not
        # take the whole report down with it.
        report = shim.build_report(
            payload(prompt_tokens=2**63, completion_tokens=7), False, False
        )
        self.assertNotIn("input_tokens", report)
        self.assertEqual(report["output_tokens"], 7)

    def test_a_timing_too_large_for_the_controller_is_no_timing(self):
        # A distance the controller cannot decode is no measurement.
        report = shim.build_report(
            payload(
                startTime=0,
                endTime=2**70 + 1,
                completionStartTime=2**70,
            ),
            True,
            False,
        )
        self.assertNotIn("latency_ms", report)
        self.assertNotIn("ttft_ms", report)

    def test_a_negative_count_is_no_count(self):
        # A negative count is refused by the controller, so it is dropped here
        # instead of taking the whole report down with it.
        report = shim.build_report(payload(prompt_tokens=-1, completion_tokens=7), False, False)
        self.assertNotIn("input_tokens", report)
        self.assertEqual(report["output_tokens"], 7)

    def test_the_decision_is_forwarded_only_when_it_was_supplied(self):
        without = payload()
        del without["metadata"]["requester_metadata"]["decision_id"]
        report = shim.build_report(without, False, False)
        self.assertNotIn("decision_id", report)

    def test_an_unknown_task_class_is_left_out(self):
        # The controller refuses a report whose task class it does not know,
        # so the class is left out: the usage of the attempt matters more.
        unknown = payload()
        unknown["metadata"]["requester_metadata"]["task_class"] = "research"
        report = shim.build_report(unknown, False, False)
        self.assertNotIn("task_class", report)
        self.assertEqual(report["outcome"], "SUCCESS")
        self.assertEqual(report["input_tokens"], 11)

    def test_a_known_task_class_is_forwarded(self):
        known = payload()
        known["metadata"]["requester_metadata"]["task_class"] = "coding"
        report = shim.build_report(known, False, False)
        self.assertEqual(report["task_class"], "coding")

    def test_a_decision_id_too_long_for_the_column_is_left_out(self):
        # A decision id the controller cannot store would take the whole
        # report down with it, so it is left out instead.
        long_decision = payload()
        long_decision["metadata"]["requester_metadata"]["decision_id"] = "d" * 257
        report = shim.build_report(long_decision, False, False)
        self.assertNotIn("decision_id", report)
        self.assertEqual(report["outcome"], "SUCCESS")

    def test_a_request_id_too_long_for_the_column_is_not_reported(self):
        # The identity does not fit the controller's column, so the report
        # would be refused whole: nothing of it would be kept.
        long_request = payload()
        long_request["metadata"]["requester_metadata"]["request_id"] = "r" * 257
        self.assertIsNone(shim.build_report(long_request, False, False))

    def test_the_provider_comes_from_the_request_when_the_alias_names_none(self):
        # A routing alias ("fast") names no provider, so the caller names it.
        aliased = payload(model_group="fast")
        self.assertEqual(shim.build_report(aliased, False, False)["provider"], "unknown")
        named = payload(model_group="fast")
        named["metadata"]["requester_metadata"]["provider"] = "minimax"
        self.assertEqual(shim.build_report(named, False, False)["provider"], "minimax")

    def test_the_report_carries_no_content(self):
        report = shim.build_report(payload(), False, False)
        body = json.dumps(report)
        for secret in ("messages", "content", "prompt", "x-request-id", "authorization"):
            self.assertNotIn(secret, body)


def proxy_payload(**overrides):
    """One measured payload of a request that carried no metadata of its own.

    This is what a client that names nothing sends: no request id, no decision
    id, no task class - only the headers of the client, which the proxy keeps
    for the guardrails and the audit trail.
    """
    base = payload(**overrides)
    base["model"] = "openai/MiniMax-M2.7"
    base["model_group"] = "fast"
    base["metadata"] = {"requester_metadata": {"headers": {}}}
    base["litellm_call_id"] = "1f594cb8-e91b-4012-85b6-4fabc2792477"
    return base


class ProxyOriginTest(unittest.TestCase):
    """The proxy-origin channel (issue #123).

    A client that names nothing is missing from the accounting unless a
    deployment opens the channel. The channel names the aliases it serves and
    the provider each one belongs to.
    """

    def setUp(self):
        self.origin = shim.PROXY_ORIGIN
        self.secret = shim.SELF_REPORTED_SECRET
        shim.PROXY_ORIGIN = "fast=minimax"
        shim.SELF_REPORTED_SECRET = "e2e-self-reported-secret"

    def tearDown(self):
        shim.PROXY_ORIGIN = self.origin
        shim.SELF_REPORTED_SECRET = self.secret

    def test_the_channel_is_closed_by_default(self):
        # Nothing is reported for a request that named nothing, unless a
        # deployment opened the channel.
        shim.PROXY_ORIGIN = ""
        self.assertIsNone(shim.build_report(proxy_payload(), False, False))

    def test_a_request_without_metadata_is_reported_once(self):
        report = shim.build_report(proxy_payload(), False, False)
        self.assertEqual(report["request_id"], "proxy-1f594cb8-e91b-4012-85b6-4fabc2792477")
        self.assertEqual(report["attempt"], 1)
        self.assertEqual(report["provider"], "minimax")
        self.assertEqual(report["model"], "fast")
        self.assertEqual(report["source"], "litellm.proxy")
        self.assertEqual(report["outcome"], "SUCCESS")

    def test_the_row_is_visibly_uncorrelated(self):
        # The proxy never saw the routing decision, so the row names none:
        # a decision id is never invented.
        report = shim.build_report(proxy_payload(), False, False)
        self.assertNotIn("decision_id", report)

    def test_a_client_that_names_the_decision_is_relayed(self):
        # A client that knows which decision routed its request says so in a
        # header, and the claim is relayed: the row is then attributable to
        # that decision (issue #122).
        claimed = proxy_payload()
        claimed["metadata"]["requester_metadata"]["headers"] = {
            "X-Quota-Router-Decision-Id": "dec-7"
        }
        report = shim.build_report(claimed, False, False)
        self.assertEqual(report["decision_id"], "dec-7")
        self.assertEqual(report["source"], "litellm.proxy")

    def test_a_decision_id_too_long_for_the_column_is_left_out(self):
        claimed = proxy_payload()
        claimed["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-decision-id": "d" * 257
        }
        report = shim.build_report(claimed, False, False)
        self.assertNotIn("decision_id", report)
        self.assertEqual(report["request_id"], "proxy-1f594cb8-e91b-4012-85b6-4fabc2792477")

    def test_a_decision_id_that_names_no_known_decision_is_relayed_as_a_claim(self):
        # The proxy cannot know whether the id is real, so it relays what the
        # client said. The row stands on its own: the usage of the attempt
        # matters more than the decision that routed it, real or not.
        claimed = proxy_payload()
        claimed["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-decision-id": "dec-that-names-no-decision"
        }
        report = shim.build_report(claimed, False, False)
        self.assertEqual(report["decision_id"], "dec-that-names-no-decision")
        self.assertEqual(report["request_id"], "proxy-1f594cb8-e91b-4012-85b6-4fabc2792477")
        self.assertEqual(report["source"], "litellm.proxy")

    def test_the_secret_lands_in_no_report_and_no_log(self):
        # The credential is a header value the shim compares. It is never a
        # field of a report and never a line of a log.
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-self-reported": "e2e-self-reported-secret",
            "x-quota-router-decision-id": "dec-7",
        }
        messages = []
        handler = logging.Handler()
        handler.emit = lambda record: messages.append(record.getMessage())
        shim.log.addHandler(handler)
        self.addCleanup(shim.log.removeHandler, handler)

        report = shim.build_report(named, False, False)
        self.assertIsNone(report, "the request is trusted, so the proxy stays silent")

        forged = proxy_payload()
        forged["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-self-reported": "not-the-secret",
            "x-quota-router-decision-id": "dec-7",
        }
        report = shim.build_report(forged, False, False)
        self.assertIsNotNone(report, "a forged header is not trusted, so the row stands")
        self.assertNotIn("e2e-self-reported-secret", json.dumps(report))
        self.assertNotIn("not-the-secret", json.dumps(report))
        self.assertFalse(
            any("e2e-self-reported-secret" in message for message in messages),
            messages,
        )

    def test_two_callbacks_for_one_call_produce_the_same_report(self):
        # A repeated callback for the same call is the same report, so the
        # store absorbs it instead of reading a disagreement.
        first = shim.build_report(proxy_payload(), False, False)
        second = shim.build_report(proxy_payload(), False, False)
        self.assertEqual(first, second)
        self.assertNotIn("observed_at", first)

    def test_a_client_that_reports_the_attempt_itself_is_not_reported_again(self):
        # The client reports the attempt itself, so a row of the proxy's own
        # would put the same attempt on record twice. The header names the
        # deployment's credential, and the proxy believes it only then.
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-self-reported": "e2e-self-reported-secret"
        }
        self.assertIsNone(shim.build_report(named, False, False))

    def test_the_marker_is_read_whatever_its_spelling(self):
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {
            "X-Quota-Router-Self-Reported": "e2e-self-reported-secret"
        }
        self.assertIsNone(shim.build_report(named, False, False))

    def test_a_client_that_forges_the_marker_is_still_reported(self):
        # Every client that can reach the proxy may set any header it likes,
        # so the header name alone decides nothing: only the credential does.
        # A forged marker must not take the request off the proxy's books.
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {"x-quota-router-self-reported": "1"}
        report = shim.build_report(named, False, False)
        self.assertIsNotNone(report)
        self.assertEqual(report["source"], "litellm.proxy")
        self.assertEqual(report["request_id"], "proxy-1f594cb8-e91b-4012-85b6-4fabc2792477")

    def test_a_client_that_names_another_secret_is_still_reported(self):
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-self-reported": "not-the-deployment-secret"
        }
        self.assertIsNotNone(shim.build_report(named, False, False))

    def test_without_a_configured_secret_no_request_is_trusted(self):
        # A deployment that named no secret of its own trusts nobody: every
        # request it serves is accounted, including one that claims to report
        # its own attempt.
        shim.SELF_REPORTED_SECRET = ""
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {
            "x-quota-router-self-reported": "e2e-self-reported-secret"
        }
        self.assertIsNotNone(shim.build_report(named, False, False))

    def test_a_client_that_named_its_request_is_still_reported(self):
        # A request id in a header is no promise to report the attempt, so the
        # request stays on the proxy's books: it would be missing from the
        # accounting altogether otherwise.
        named = proxy_payload()
        named["metadata"]["requester_metadata"]["headers"] = {"X-Request-Id": "req-abc"}
        report = shim.build_report(named, False, False)
        self.assertIsNotNone(report)
        self.assertEqual(report["source"], "litellm.proxy")
        self.assertEqual(report["request_id"], "proxy-1f594cb8-e91b-4012-85b6-4fabc2792477")

    def test_the_agent_channel_is_untouched(self):
        # A request that names its own request id is still reported by the
        # agent channel, with the identity the caller chose.
        report = shim.build_report(payload(), False, False)
        self.assertEqual(report["source"], "litellm.callback")
        self.assertEqual(report["request_id"], "req-abc")
        self.assertEqual(report["decision_id"], "dec-7")

    def test_an_alias_nobody_named_a_provider_for_is_not_reported(self):
        # A row about a provider nobody can name would be a guess, so the
        # request is left out instead.
        shim.PROXY_ORIGIN = "free-coding=commandcode"
        self.assertIsNone(shim.build_report(proxy_payload(), False, False))

    def test_a_repeated_alias_refuses_the_whole_opt_in(self):
        # Keeping the first provider of a repeated alias would report the
        # usage of one provider under the name of another, so the opt-in is
        # refused whole: no row names a provider at all.
        shim.PROXY_ORIGIN = "fast=minimax,fast=commandcode"
        self.assertIsNone(shim.build_report(proxy_payload(), False, False))

    def test_a_refused_opt_in_closes_the_channel_even_for_a_named_model(self):
        # The refusal closes the channel, not only the mapping: a model id
        # that carries its own provider must not keep the channel open behind
        # the operator's back.
        shim.PROXY_ORIGIN = "fast=minimax,invalid-entry"
        named = proxy_payload()
        named["model_group"] = "minimax/MiniMax-M2.7"
        self.assertIsNone(shim.build_report(named, False, False))

        bare = proxy_payload()
        del bare["model_group"]
        bare["model"] = "minimax/MiniMax-M2.7"
        self.assertIsNone(shim.build_report(bare, False, False))

    def test_a_valid_opt_in_names_the_provider_of_an_alias_and_of_a_model(self):
        # A usable opt-in is open: the alias takes the provider of the
        # mapping, and a model that carries one takes its own prefix.
        shim.PROXY_ORIGIN = "fast=minimax"
        aliased = proxy_payload()
        aliased["model_group"] = "fast"
        self.assertEqual(shim.build_report(aliased, False, False)["provider"], "minimax")

        named = proxy_payload()
        named["model_group"] = "minimax/MiniMax-M2.7"
        self.assertEqual(shim.build_report(named, False, False)["provider"], "minimax")

    def test_a_malformed_entry_refuses_the_whole_opt_in(self):
        # An entry that is not an alias=provider pair, an empty name and a
        # name that is not one make the opt-in unusable. Skipping such an
        # entry would read as an alias nobody named.
        for value in (
            "fast",
            "fast=",
            "=minimax",
            "fast=mini max",
            "fast=minimax,",
            "fast=mini=imax",
            "fast=minimax,free-coding",
        ):
            with self.subTest(value=value):
                shim.PROXY_ORIGIN = value
                self.assertIsNone(shim.build_report(proxy_payload(), False, False))

    def test_a_name_with_a_newline_is_refused(self):
        # A newline inside a name is not a name: an anchored pattern would
        # have accepted a trailing newline, because "$" may match before the
        # last character of the string.
        for value in ("fast\n=minimax", "fast=mini\nmax", "fa\nst=minimax"):
            with self.subTest(value=value):
                shim.PROXY_ORIGIN = value
                self.assertIsNone(shim.build_report(proxy_payload(), False, False))

    def test_the_length_of_a_name_is_bounded_at_both_ends(self):
        # One character is the shortest name and 128 the longest; one more is
        # refused.
        pairs, error = shim._parse_proxy_origin("a=minimax")
        self.assertIsNone(error)
        self.assertEqual(pairs, {"a": "minimax"})
        pairs, error = shim._parse_proxy_origin("0" * 128 + "=minimax")
        self.assertIsNone(error)
        self.assertEqual(pairs, {"0" * 128: "minimax"})
        pairs, error = shim._parse_proxy_origin("0" * 129 + "=minimax")
        self.assertIsNotNone(error)
        self.assertEqual(pairs, {})

    def test_a_refused_opt_in_is_logged_as_an_error(self):
        # The refusal is logged: a deployment that meant to open the channel
        # has to learn that it did not open it.
        shim.PROXY_ORIGIN = "fast=minimax,fast=commandcode"
        with self.assertLogs("quota_router.usage_callback", level="ERROR") as captured:
            shim.build_report(proxy_payload(), False, False)
        self.assertTrue(
            any("twice" in message for message in captured.output),
            captured.output,
        )

    def test_a_model_id_names_its_own_provider(self):
        named = proxy_payload()
        named["model_group"] = "minimax/MiniMax-M2.7"
        self.assertEqual(shim.build_report(named, False, False)["provider"], "minimax")

    def test_the_alias_names_the_provider_of_the_mapping(self):
        # The group is the alias the request was routed under, and the
        # deployment named the provider of that alias.
        aliased = proxy_payload()
        aliased["model_group"] = "fast"
        self.assertEqual(shim.build_report(aliased, False, False)["provider"], "minimax")

    def test_a_model_without_a_group_names_its_own_provider(self):
        # A request that carries no model group is read by its model: the
        # callback can name the model, so it has to be able to name the
        # provider of it too.
        bare = proxy_payload()
        del bare["model_group"]
        bare["model"] = "minimax/MiniMax-M2.7"
        report = shim.build_report(bare, False, False)
        self.assertEqual(report["provider"], "minimax")
        self.assertEqual(report["model"], "minimax/MiniMax-M2.7")

    def test_an_alias_in_the_model_names_the_provider_of_the_mapping(self):
        bare = proxy_payload()
        del bare["model_group"]
        bare["model"] = "fast"
        self.assertEqual(shim.build_report(bare, False, False)["provider"], "minimax")

    def test_a_request_without_a_group_and_without_a_model_is_not_reported(self):
        # There is no name to read the provider from, so there is no report.
        bare = proxy_payload()
        del bare["model_group"]
        del bare["model"]
        self.assertIsNone(shim.build_report(bare, False, False))

    def test_a_model_that_names_no_provider_is_not_reported(self):
        # The provider of a bare model name is unknown, and it is not guessed.
        bare = proxy_payload()
        del bare["model_group"]
        bare["model"] = "MiniMax-M2.7"
        self.assertIsNone(shim.build_report(bare, False, False))

    def test_a_payload_without_a_call_id_is_not_reported(self):
        # There is no identity to name the request by, so nothing is sent.
        anonymous = proxy_payload()
        del anonymous["litellm_call_id"]
        self.assertIsNone(shim.build_report(anonymous, False, False))

    def test_the_call_id_of_the_callback_arguments_is_used(self):
        # The call id is in the callback arguments as well as in the payload.
        anonymous = proxy_payload()
        del anonymous["litellm_call_id"]
        report = shim.build_report(anonymous, False, False, "call-2")
        self.assertEqual(report["request_id"], "proxy-call-2")

    def test_a_provider_failure_carries_its_class_and_no_counts(self):
        failed = proxy_payload(
            status="failure",
            prompt_tokens=0,
            completion_tokens=0,
            error_str="litellm.RateLimitError",
            error_information={
                "error_code": "429",
                "error_class": "RateLimitError",
                "error_message": "too many requests",
            },
        )
        report = shim.build_report(failed, False, True)
        self.assertEqual(report["outcome"], "FAILED_BEFORE_FIRST_TOKEN")
        self.assertEqual(report["error_class"], "rate_limited")
        self.assertNotIn("input_tokens", report)
        self.assertNotIn("output_tokens", report)

    def test_a_cancelled_stream_carries_no_counts(self):
        cancelled = proxy_payload(
            status="success",
            prompt_tokens=0,
            completion_tokens=0,
            error_information={
                "error_code": "499",
                "error_class": "ClientDisconnected",
                "error_message": "",
            },
        )
        report = shim.build_report(cancelled, True, False)
        self.assertEqual(report["outcome"], "CANCELLED")
        self.assertEqual(report["stream_state"], "interrupted")
        self.assertNotIn("input_tokens", report)

    def test_a_stream_carries_the_proxy_provenance(self):
        # A streamed response's counts are the proxy's own accounting, so the
        # row says so instead of claiming them as reported.
        streamed = proxy_payload(
            startTime=1795983274.165963,
            endTime=1795983275.082102,
            completionStartTime=1795983275.005902,
        )
        report = shim.build_report(streamed, True, False)
        self.assertEqual(report["outcome"], "SUCCESS")
        self.assertEqual(report["provenance"], "estimated")
        self.assertEqual(report["output_provenance"], "proxy_reported")
        self.assertEqual(report["ttft_ms"], 839)

    def test_the_report_carries_no_content(self):
        report = shim.build_report(proxy_payload(), False, False)
        body = json.dumps(report)
        for secret in ("messages", "content", "prompt", "x-request-id", "authorization"):
            self.assertNotIn(secret, body)


class IdentityTest(unittest.TestCase):
    def test_two_callbacks_for_one_attempt_produce_the_same_report(self):

        # The store absorbs a repeated report of the same attempt, so the
        # repeat has to be the same report: no arrival time of its own.
        first = shim.build_report(payload(), False, False)
        second = shim.build_report(payload(), False, False)
        self.assertEqual(first, second)
        self.assertNotIn("observed_at", first)

    def test_a_retry_is_a_second_attempt(self):
        first = payload()
        first["metadata"]["requester_metadata"]["attempt"] = 1
        second = payload()
        second["metadata"]["requester_metadata"]["attempt"] = 2
        one = shim.build_report(first, False, False)
        two = shim.build_report(second, False, False)
        self.assertEqual(one["request_id"], two["request_id"])
        self.assertEqual(one["attempt"], 1)
        self.assertEqual(two["attempt"], 2)


class PostingTest(unittest.TestCase):
    def test_a_report_that_cannot_be_sent_breaks_nothing(self):
        original = shim.USAGE_URL
        shim.USAGE_URL = "http://127.0.0.1:%d/v1/usage" % _closed_port()
        try:
            with self.assertLogs(shim.log, level="WARNING"):
                self.assertIsNone(shim._post({"request_id": "req-abc"}))
        finally:
            shim.USAGE_URL = original

    def test_a_report_the_controller_refuses_is_logged(self):
        # The report is not on record, so the refusal has to be visible: a
        # wrong token, a report the controller does not accept, a busy
        # database. Only the status is logged - never the report and never the
        # token.
        controller = _Controller(mode="refuse")
        self.addCleanup(controller.close)
        original_url, original_token = shim.USAGE_URL, shim.TOKEN
        shim.USAGE_URL, shim.TOKEN = controller.url, "secret-token"
        try:
            for status in (400, 401, 500):
                with self.subTest(status=status):
                    controller.status = status
                    with self.assertLogs(shim.log, level="WARNING") as logged:
                        asyncio.run(
                            shim._send(
                                {
                                    "request_id": "req-abc",
                                    "attempt": 1,
                                    "input_tokens": 4242,
                                }
                            )
                        )
                    self.assertIn(str(status), logged.output[0])
                    self.assertNotIn("secret-token", logged.output[0])
                    self.assertNotIn("4242", logged.output[0])
        finally:
            shim.USAGE_URL, shim.TOKEN = original_url, original_token

    def test_a_report_the_controller_accepts_is_not_logged(self):
        controller = _Controller(mode="normal", status=202)
        self.addCleanup(controller.close)
        original_url, original_token = shim.USAGE_URL, shim.TOKEN
        shim.USAGE_URL, shim.TOKEN = controller.url, "test-token"
        try:
            with self.assertNoLogs(shim.log, level="WARNING"):
                asyncio.run(shim._send({"request_id": "req-abc", "attempt": 1}))
        finally:
            shim.USAGE_URL, shim.TOKEN = original_url, original_token
        self.assertEqual(controller.requests, 1)

    def test_the_callback_posts_the_report_in_the_background(self):
        sent = []

        async def fake_send(report):
            sent.append(report)

        original_send, original_token = shim._send, shim.TOKEN
        shim._send = fake_send
        shim.TOKEN = "test-token"
        try:

            async def run():
                logger = shim.QuotaRouterUsageLogger()
                await logger.async_log_success_event(kwargs_of(payload()), None, None, None)
                # The report leaves the request path, so it is posted by a
                # task of its own: the callback returns before it is sent.
                await asyncio.sleep(0.05)

            asyncio.run(run())
        finally:
            shim._send, shim.TOKEN = original_send, original_token
        self.assertEqual(len(sent), 1)
        self.assertEqual(sent[0]["request_id"], "req-abc")

    def test_without_a_token_nothing_is_sent(self):
        sent = []

        async def fake_send(report):
            sent.append(report)

        original_send, original_token = shim._send, shim.TOKEN
        shim._send = fake_send
        shim.TOKEN = ""
        try:

            async def run():
                logger = shim.QuotaRouterUsageLogger()
                await logger.async_log_success_event(kwargs_of(payload()), None, None, None)
                await asyncio.sleep(0.05)

            asyncio.run(run())
        finally:
            shim._send, shim.TOKEN = original_send, original_token
        self.assertEqual(sent, [])


class PendingReportsTest(unittest.TestCase):
    """The queue of the background reports is bounded.

    The reports are posted in the background, so a controller that stops
    answering would pile them up: the queue would grow with the traffic and
    the proxy would hold every report in memory. There is no durable outbox
    here, so the limit is what keeps the memory bounded - a report above it is
    dropped and logged, and the inference it describes is served anyway.
    """

    def setUp(self):
        self.original_send = shim._send
        self.original_token = shim.TOKEN
        self.original_limit = shim.MAX_PENDING_REPORTS
        self.addCleanup(self.restore)

    def restore(self):
        shim._send = self.original_send
        shim.TOKEN = self.original_token
        shim.MAX_PENDING_REPORTS = self.original_limit
        for task in list(shim._pending):
            task.cancel()

    def test_a_controller_that_hangs_does_not_grow_the_queue(self):
        sent = []

        async def fake_send(report):
            sent.append(report)
            # The controller hangs: the report never leaves the queue.
            await asyncio.sleep(3600)

        async def run():
            shim.TOKEN = "test-token"
            shim.MAX_PENDING_REPORTS = 3
            shim._send = fake_send
            with self.assertLogs(shim.log, level=logging.WARNING) as caught:
                for index in range(10):
                    shim._schedule({"request_id": "req-%d" % index})
                await asyncio.sleep(0.05)
                pending = len(shim._pending)
            for task in list(shim._pending):
                task.cancel()
            await asyncio.gather(*list(shim._pending), return_exceptions=True)
            return pending, caught.output

        pending, output = asyncio.run(run())
        self.assertLessEqual(pending, 3, "the queue grew past the limit")
        self.assertEqual(len(sent), 3, "more reports were sent than the limit allows")
        self.assertTrue(
            any("dropped" in line for line in output),
            "the drop of a report was not logged: %s" % output,
        )

    def test_the_queue_is_released_when_the_controller_answers(self):
        sent = []

        async def fake_send(report):
            sent.append(report)

        async def run():
            shim.TOKEN = "test-token"
            shim.MAX_PENDING_REPORTS = 3
            shim._send = fake_send
            for index in range(10):
                shim._schedule({"request_id": "req-%d" % index})
                # The controller answers, so the report leaves the queue and
                # the next one may take its place.
                await asyncio.sleep(0.02)
            return len(shim._pending)

        self.assertEqual(asyncio.run(run()), 0, "the finished reports stayed in the queue")
        self.assertEqual(len(sent), 10, "the reports were not all sent")

    def test_the_callback_still_serves_inference_when_the_queue_is_full(self):
        # The queue is full of reports that wait for a controller that does not
        # answer. The callback itself must not fail: the inference it describes
        # is served anyway, and only the accounting is lost.
        async def fake_send(report):
            await asyncio.sleep(3600)

        async def run():
            shim.TOKEN = "test-token"
            shim.MAX_PENDING_REPORTS = 1
            shim._send = fake_send
            logger = shim.QuotaRouterUsageLogger()
            with self.assertLogs(shim.log, level=logging.WARNING):
                for index in range(5):
                    await logger.async_log_success_event(
                        kwargs_of(payload()), None, None, None
                    )
            await asyncio.sleep(0.05)
            pending = len(shim._pending)
            for task in list(shim._pending):
                task.cancel()
            await asyncio.gather(*list(shim._pending), return_exceptions=True)
            return pending

        self.assertLessEqual(asyncio.run(run()), 1, "the queue grew past the limit")


class PinnedImageTest(unittest.TestCase):
    def test_the_deployment_pins_the_measured_litellm_release(self):
        # The payloads above are measured, not guessed, so they belong to one
        # release of the proxy. The deployment pins that release, and this test
        # keeps the two tied together: an upgrade of the image has to come
        # with a re-measurement of the payloads, because a new release may
        # name the fields differently.
        compose = os.path.join(os.path.dirname(os.path.abspath(__file__)), "compose.yaml")
        with open(compose, encoding="utf-8") as fh:
            lines = fh.read().splitlines()
        image = next((line for line in lines if "ghcr.io/berriai/litellm:" in line), "")
        self.assertNotEqual(image, "", "the deployment pins no LiteLLM image")
        version = image.split("ghcr.io/berriai/litellm:", 1)[1].split("@", 1)[0]
        self.assertEqual(
            version,
            MEASURED_LITELLM_VERSION,
            "the deployment pins %s, but these payloads were measured on %s: "
            "measure them again and update MEASURED_LITELLM_VERSION"
            % (version, MEASURED_LITELLM_VERSION),
        )


class PendingLimitTest(unittest.TestCase):
    """The limit of the pending reports is a number, and a broken one is said out loud.

    The limit is read when the module is loaded, so a value that cannot be a
    limit has to be refused there: a value that raises while the module is
    imported is a proxy that does not load its callback at all, and the
    telemetry of the deployment is lost without a word.
    """

    def load_with(self, value):
        """The shim, loaded with the limit set to the given value."""
        name = "QUOTA_ROUTER_MAX_PENDING_REPORTS"
        previous = os.environ.get(name)
        if value is None:
            os.environ.pop(name, None)
        else:
            os.environ[name] = value
        try:
            return _load_shim()
        finally:
            if previous is None:
                os.environ.pop(name, None)
            else:
                os.environ[name] = previous

    def test_a_value_that_is_no_limit_is_refused(self):
        for value in ("0", "-1", "many", "", " ", "64.0", "1e3"):
            with self.subTest(value=value):
                self.assertIsNone(shim._pending_limit(value))

    def test_a_limit_that_is_too_large_is_refused(self):
        self.assertIsNone(shim._pending_limit(str(shim.MAX_PENDING_REPORTS_CEILING + 1)))
        self.assertEqual(
            shim._pending_limit(str(shim.MAX_PENDING_REPORTS_CEILING)),
            shim.MAX_PENDING_REPORTS_CEILING,
        )

    def test_a_limit_is_a_whole_number_of_reports(self):
        self.assertEqual(shim._pending_limit("64"), 64)
        self.assertEqual(shim._pending_limit("1"), 1)

    def test_no_limit_at_all_is_the_default(self):
        module = self.load_with(None)
        self.assertEqual(module.MAX_PENDING_REPORTS, module.DEFAULT_MAX_PENDING_REPORTS)

    def test_a_limit_that_is_named_is_the_limit(self):
        module = self.load_with("7")
        self.assertEqual(module.MAX_PENDING_REPORTS, 7)

    def test_a_broken_limit_does_not_break_the_module(self):
        with self.assertLogs("quota_router.usage_callback", level="ERROR") as captured:
            module = self.load_with("many")
        self.assertTrue(
            any("QUOTA_ROUTER_MAX_PENDING_REPORTS" in message for message in captured.output),
            captured.output,
        )
        self.assertEqual(module.MAX_PENDING_REPORTS, module.DEFAULT_MAX_PENDING_REPORTS)


class BoundedAnswerTest(unittest.TestCase):
    """The answer of the controller is bounded in time and in size.

    The shim posts its reports to a real controller here, so these are the
    bounds of a real socket: a controller that dribbles its answer out and a
    controller that streams a document both have to be given up on.
    """

    def setUp(self):
        self.original_url = shim.USAGE_URL
        self.original_timeout = shim.TIMEOUT_SECONDS
        self.original_token = shim.TOKEN
        shim.TOKEN = "test-token"
        self.addCleanup(self.restore)

    def restore(self):
        shim.USAGE_URL = self.original_url
        shim.TIMEOUT_SECONDS = self.original_timeout
        shim.TOKEN = self.original_token

    def controller(self, mode="normal", status=200):
        controller = _Controller(mode=mode, status=status)
        self.addCleanup(controller.close)
        shim.USAGE_URL = controller.url
        return controller

    def test_a_controller_that_dribbles_its_answer_out_is_given_up_on(self):
        # The answer arrives faster than the socket timeout, so the timeout
        # alone would never end the wait: only the deadline of the whole
        # request does.
        self.controller(mode="dribble")
        shim.TIMEOUT_SECONDS = 0.5
        started = time.monotonic()
        with self.assertLogs(shim.log, level="WARNING"):
            self.assertIsNone(shim._post({"request_id": "req-abc"}))
        self.assertLess(time.monotonic() - started, 5)

    def test_an_answer_that_is_too_large_is_refused(self):
        controller = self.controller(mode="huge")
        started = time.monotonic()
        with self.assertLogs(shim.log, level="WARNING"):
            self.assertIsNone(shim._post({"request_id": "req-abc"}))
        self.assertLess(time.monotonic() - started, 5)
        self.assertEqual(controller.requests, 1)

    def test_the_connection_is_closed_when_the_answer_is_refused(self):
        created = []
        original = shim.http.client.HTTPConnection

        class Recording(original):
            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                created.append(self)

        shim.http.client.HTTPConnection = Recording
        self.addCleanup(setattr, shim.http.client, "HTTPConnection", original)
        self.controller(mode="huge")
        with self.assertLogs(shim.log, level="WARNING"):
            self.assertIsNone(shim._post({"request_id": "req-abc"}))
        self.assertTrue(created)
        for connection in created:
            # A closed connection has no socket any more.
            self.assertIsNone(connection.sock)

    def test_a_report_after_a_refused_one_still_goes_through(self):
        controller = self.controller(mode="huge")
        with self.assertLogs(shim.log, level="WARNING"):
            self.assertIsNone(shim._post({"request_id": "req-abc"}))
        controller.mode = "normal"
        self.assertEqual(shim._post({"request_id": "req-def"}), 200)
        self.assertEqual(controller.requests, 2)

    def test_an_answer_within_the_bounds_is_read(self):
        controller = self.controller(mode="normal", status=200)
        self.assertEqual(shim._post({"request_id": "req-abc"}), 200)
        self.assertEqual(controller.requests, 1)


if __name__ == "__main__":
    unittest.main()
