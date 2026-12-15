"""The tests of the double of the Controller and of the upstream.

The double is the measurement of the proofs of the image: a proof that talks
to a double that answers something else measures something else. The tests
below are therefore about the answers themselves and not about the code
behind them: they drive the real handlers of the Litestar application with
the test client of the framework and read the state the proofs read.

The tests wait for a state and never for a delay: the wait of the timeout
mode and the pause between two chunks of a stream are knobs of the double,
so a test shortens them and the answer it waits for is the answer itself.
"""
import asyncio
import json
import logging
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

try:
    import stub
    from litestar.testing import AsyncTestClient, TestClient
    HAS_LITESTAR = True
except ImportError:  # the tests need the framework of the double
    stub = None
    HAS_LITESTAR = False

# The client of the framework writes every request it makes: the output of
# the tests is the result of the tests and not a log of the requests.
logging.getLogger("httpx").setLevel(logging.WARNING)


def state_of(client):
    """The state of the double, as the proofs read it."""
    answer = client.get("/state")
    assert answer.status_code == 200, answer.text
    return answer.json()


async def state_of_async(client):
    """The state of the double, read by the asynchronous client."""
    answer = await client.get("/state")
    assert answer.status_code == 200, answer.text
    return answer.json()


def usage_event(**overrides):
    """A usage event of the shape the gateway sends."""
    event = {
        "request_id": "req-1",
        "attempt": 1,
        "attempt_id": "attempt-1",
        "provider": "commandcode-account-a",
        "model": "stealth/glyph-cluster:free",
        "route_source": "controller",
        "source": "bifrost.quota_decision",
        "decision_id": "dec-a",
        "latency_ms": 12,
        "input_tokens": 11,
        "input_provenance": "provider_reported",
        "output_tokens": 7,
        "output_provenance": "provider_reported",
        "outcome": "SUCCESS",
        "stream_state": "complete",
    }
    event.update(overrides)
    return event


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class RoutesTest(unittest.TestCase):
    """Every route of the double and the status it answers."""

    def setUp(self):
        self.client = TestClient(app=stub.create_app())
        self.client.__enter__()
        self.addCleanup(self.client.__exit__, None, None, None)

    def test_the_state_of_the_double_is_readable(self):
        answer = self.client.get("/state")
        self.assertEqual(200, answer.status_code)
        document = answer.json()
        for field in ("calls", "controller", "consumes", "admits", "consumed",
                      "disconnects", "complete", "usage", "usage_conflicts",
                      "usage_duplicates", "usage_status", "behavior"):
            self.assertIn(field, document, "the state of the double has no %s" % field)

    def test_a_decision_of_a_session_is_answered(self):
        answer = self.client.get("/v1/alias/decisions/dec-a?session_id=sess-a")
        self.assertEqual(200, answer.status_code)
        document = answer.json()
        self.assertEqual("dec-a", document["decision_id"])
        self.assertEqual("sess-a", document["session_id"])
        self.assertEqual("stub-account-a/anything", document["chosen_deployment"])

    def test_a_decision_of_another_session_is_not_answered(self):
        answer = self.client.get("/v1/alias/decisions/dec-a?session_id=sess-other")
        self.assertEqual(404, answer.status_code)
        self.assertEqual("not found", answer.json()["error"])

    def test_an_unknown_decision_is_not_answered(self):
        answer = self.client.get("/v1/alias/decisions/dec-nothing?session_id=sess-a")
        self.assertEqual(404, answer.status_code)

    def test_the_consumption_of_a_decision_answers_the_deployment(self):
        answer = self.client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": "sess-a"})
        self.assertEqual(200, answer.status_code)
        document = answer.json()
        self.assertTrue(document["consumed"])
        self.assertEqual("stub-account-a", document["selected_provider"])
        self.assertEqual("stub-account-a/anything", document["selected_deployment"])

    def test_the_second_consumption_of_a_decision_is_refused(self):
        self.client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": "sess-a"})
        answer = self.client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": "sess-a"})
        self.assertEqual(409, answer.status_code)
        self.assertEqual("decision already consumed", answer.json()["error"])

    def test_the_consumption_of_an_unknown_decision_is_refused(self):
        answer = self.client.post("/v1/alias/decisions/dec-nothing/consume", json={"session_id": "sess-a"})
        self.assertEqual(404, answer.status_code)

    def test_the_ambiguous_consumption_is_answered_with_an_error(self):
        answer = self.client.post("/v1/alias/decisions/dec-ambiguous/consume",
                                  json={"session_id": "sess-ambiguous"})
        self.assertEqual(500, answer.status_code)

    def test_the_admission_of_a_decision_is_answered(self):
        answer = self.client.post("/v1/alias/decisions/dec-a/admit",
                                  json={"session_id": "sess-a", "attempt_id": "attempt-1"})
        self.assertEqual(200, answer.status_code)
        document = answer.json()
        self.assertTrue(document["admitted"])
        self.assertEqual("day", document["scope"])
        self.assertEqual(1, len(state_of(self.client)["admits"]))

    def test_the_admission_of_an_unknown_decision_is_refused(self):
        answer = self.client.post("/v1/alias/decisions/dec-nothing/admit", json={"session_id": "sess-a"})
        self.assertEqual(404, answer.status_code)

    def test_a_usage_event_is_recorded(self):
        answer = self.client.post("/v1/usage", json=usage_event())
        self.assertEqual(202, answer.status_code)
        self.assertTrue(answer.json()["ok"])
        self.assertEqual(1, len(state_of(self.client)["usage"]))

    def test_the_refusal_of_the_controller_keeps_the_event_out(self):
        self.client.post("/control", json={"usage_status": 503})
        answer = self.client.post("/v1/usage", json=usage_event())
        self.assertEqual(503, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_the_reset_empties_the_double(self):
        self.client.post("/v1/usage", json=usage_event())
        answer = self.client.post("/reset")
        self.assertEqual(200, answer.status_code)
        document = state_of(self.client)
        self.assertEqual([], document["usage"])
        self.assertEqual([], document["calls"])
        self.assertEqual(0, document["usage_status"])

    def test_the_reset_ignores_the_body_of_the_request(self):
        # The proof of the cancellation writes the reset with a body that is
        # not JSON: the endpoint does not read a body and answers anyway.
        answer = self.client.post("/reset", content=b"{}",
                                  headers={"Content-Type": "application/x-www-form-urlencoded"})
        self.assertEqual(200, answer.status_code)

    def test_the_control_sets_the_status_of_the_controller(self):
        answer = self.client.post("/control", json={"usage_status": 503})
        self.assertEqual(200, answer.status_code)
        self.assertEqual(503, answer.json()["usage_status"])
        self.assertEqual(503, state_of(self.client)["usage_status"])

    def test_the_control_sets_the_behaviour_of_an_instance(self):
        answer = self.client.post("/control", json={"instance": "a", "status": 500, "mode": "boom"})
        self.assertEqual(200, answer.status_code)
        behavior = answer.json()["behavior"]
        self.assertEqual(500, behavior["a"]["status"])
        self.assertEqual("boom", behavior["a"]["mode"])
        self.assertEqual(0, behavior["b"]["status"])

    def test_the_control_refuses_an_unknown_instance(self):
        answer = self.client.post("/control", json={"instance": "c"})
        self.assertEqual(400, answer.status_code)
        # The double names the instances of its run: the number of the
        # instances is not a property of the double.
        self.assertEqual("instance must be one of a, b", answer.json()["error"])

    def test_the_control_refuses_a_status_that_is_not_a_number(self):
        answer = self.client.post("/control", json={"instance": "a", "status": "many"})
        self.assertEqual(400, answer.status_code)

    def test_an_unknown_path_is_refused(self):
        self.assertEqual(404, self.client.get("/nothing-here").status_code)

    def test_the_upstream_answers_a_request(self):
        answer = self.client.post("/a/v1/chat/completions", json={"model": "m", "messages": []})
        self.assertEqual(200, answer.status_code)
        document = answer.json()
        self.assertEqual("pong", document["choices"][0]["message"]["content"])
        self.assertEqual(1, len(state_of(self.client)["calls"]))

    def test_the_error_of_an_instance_is_answered(self):
        self.client.post("/control", json={"instance": "a", "status": 503})
        answer = self.client.post("/a/v1/chat/completions", json={"model": "m"})
        self.assertEqual(503, answer.status_code)
        self.assertEqual("stub_error", answer.json()["error"]["type"])

    def test_the_two_instances_are_independent(self):
        self.client.post("/control", json={"instance": "a", "status": 500})
        self.assertEqual(500, self.client.post("/a/v1/chat/completions", json={"model": "m"}).status_code)
        self.assertEqual(200, self.client.post("/b/v1/chat/completions", json={"model": "m"}).status_code)
        calls = state_of(self.client)["calls"]
        self.assertEqual(["a", "b"], [call["instance"] for call in calls])
        self.assertEqual("/a/v1/chat/completions", calls[0]["path"])
        self.assertEqual("/b/v1/chat/completions", calls[1]["path"])

    def test_the_calls_of_the_upstream_keep_no_prompt(self):
        self.client.post("/a/v1/chat/completions",
                         json={"model": "m", "messages": [{"role": "user", "content": "a secret"}]})
        call = state_of(self.client)["calls"][0]
        self.assertNotIn("a secret", json.dumps(call))
        self.assertEqual("m", call["model"])


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class MalformedRequestTest(unittest.TestCase):
    """The requests that are not what the contract says."""

    def setUp(self):
        self.client = TestClient(app=stub.create_app())
        self.client.__enter__()
        self.addCleanup(self.client.__exit__, None, None, None)

    def test_a_malformed_body_is_refused(self):
        answer = self.client.post("/v1/usage", content=b"{not json",
                                  headers={"Content-Type": "application/json"})
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_a_body_that_is_not_an_object_is_refused(self):
        answer = self.client.post("/v1/usage", content=b"[1, 2, 3]",
                                  headers={"Content-Type": "application/json"})
        self.assertEqual(400, answer.status_code)

    def test_a_usage_event_without_a_body_is_refused(self):
        # A report without a body is not a report: the production ingestion
        # refuses it, and the double does not turn it into an empty event.
        answer = self.client.post("/v1/usage")
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_a_usage_event_that_is_null_is_refused(self):
        answer = self.client.post("/v1/usage", content=b"null",
                                  headers={"Content-Type": "application/json"})
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_empty_usage_event_is_refused(self):
        answer = self.client.post("/v1/usage", json={})
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_empty_body_is_an_empty_request(self):
        # The body is not read by the double: a request without a body is a
        # request without a session, and the decision is not found.
        answer = self.client.post("/v1/alias/decisions/dec-a/consume")
        self.assertEqual(404, answer.status_code)

    def test_a_request_without_a_session_does_not_consume_the_decision(self):
        self.client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": "sess-a"})
        answer = self.client.post("/v1/alias/decisions/dec-a/consume", json={})
        self.assertEqual(404, answer.status_code)
        self.assertEqual(2, len(state_of(self.client)["consumes"]))
        self.assertEqual({"dec-a": "sess-a"}, state_of(self.client)["consumed"])

    def test_a_session_that_is_not_a_string_does_not_consume_the_decision(self):
        answer = self.client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": 7})
        self.assertEqual(404, answer.status_code)
        self.assertEqual({}, state_of(self.client)["consumed"])

    def test_a_body_that_is_not_json_is_refused_by_the_framework(self):
        answer = self.client.post("/control", content=b"instance=a",
                                  headers={"Content-Type": "application/json"})
        self.assertEqual(400, answer.status_code)

    def test_the_decision_of_a_session_without_a_parameter_is_not_answered(self):
        answer = self.client.get("/v1/alias/decisions/dec-a")
        self.assertEqual(404, answer.status_code)


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class UsageContractTest(unittest.TestCase):
    """The usage events the double accepts and the ones it refuses.

    The double stands for the Controller of the deployment, and the
    Controller refuses an event it cannot identify: an event without a
    request or without an attempt is not an observation of an attempt, and
    two such events are not a repeated delivery of one attempt.

    The rules are the rules of the production ingestion: the report of an
    attempt is validated before it is stored, and the identity of the
    attempt is the request and the number of the attempt.
    """

    def setUp(self):
        self.client = TestClient(app=stub.create_app())
        self.client.__enter__()
        self.addCleanup(self.client.__exit__, None, None, None)

    def post(self, body):
        return self.client.post("/v1/usage", json=body)

    def test_a_valid_event_is_recorded(self):
        answer = self.post(usage_event())
        self.assertEqual(202, answer.status_code)
        self.assertEqual(1, len(state_of(self.client)["usage"]))

    def test_an_event_without_a_request_id_is_refused(self):
        event = usage_event()
        del event["request_id"]
        answer = self.post(event)
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_event_with_an_empty_request_id_is_refused(self):
        answer = self.post(usage_event(request_id="  "))
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_event_without_an_attempt_is_refused(self):
        event = usage_event()
        del event["attempt"]
        answer = self.post(event)
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_event_with_an_attempt_that_is_not_a_number_is_refused(self):
        answer = self.post(usage_event(attempt="1"))
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_event_with_an_attempt_that_is_not_allowed_is_refused(self):
        for attempt in (0, -1):
            with self.subTest(attempt=attempt):
                answer = self.post(usage_event(attempt=attempt))
                self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_two_events_without_an_identity_are_not_a_repeated_delivery(self):
        first = usage_event()
        del first["request_id"]
        second = usage_event(output_tokens=9999)
        del second["request_id"]
        self.assertEqual(400, self.post(first).status_code)
        self.assertEqual(400, self.post(second).status_code)
        document = state_of(self.client)
        self.assertEqual([], document["usage"])
        self.assertEqual(0, document["usage_duplicates"],
                         "two events without an identity were counted as one attempt")
        self.assertEqual(0, document["usage_conflicts"])

    def test_a_refused_event_is_not_a_duplicate(self):
        event = usage_event()
        del event["attempt"]
        self.assertEqual(400, self.post(event).status_code)
        self.assertEqual(400, self.post(event).status_code)
        self.assertEqual(0, state_of(self.client)["usage_duplicates"])

    def test_a_valid_event_without_a_provider_is_refused(self):
        answer = self.post(usage_event(provider=""))
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_a_valid_event_without_a_source_is_refused(self):
        answer = self.post(usage_event(source=""))
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_an_event_with_an_unknown_field_is_refused(self):
        answer = self.post(usage_event(messages=[{"role": "user", "content": "a secret"}]))
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])
        self.assertNotIn("a secret", json.dumps(state_of(self.client)))

    def test_a_count_without_a_provenance_is_refused(self):
        event = usage_event()
        del event["output_provenance"]
        answer = self.post(event)
        self.assertEqual(400, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_the_duplicate_of_a_valid_event_is_one_observation(self):
        event = usage_event()
        self.assertEqual(202, self.post(event).status_code)
        answer = self.post(event)
        self.assertEqual(202, answer.status_code)
        self.assertTrue(answer.json()["duplicate"])
        document = state_of(self.client)
        self.assertEqual(1, len(document["usage"]))
        self.assertEqual(1, document["usage_duplicates"])

    def test_the_same_identity_with_another_content_is_a_conflict(self):
        self.assertEqual(202, self.post(usage_event()).status_code)
        answer = self.post(usage_event(output_tokens=9999))
        self.assertEqual(409, answer.status_code)
        document = state_of(self.client)
        self.assertEqual(1, len(document["usage"]))
        self.assertEqual(7, document["usage"][0]["output_tokens"])
        self.assertEqual(1, document["usage_conflicts"])

    def test_the_refusal_of_the_controller_keeps_the_event_out(self):
        self.client.post("/control", json={"usage_status": 503})
        answer = self.post(usage_event())
        self.assertEqual(503, answer.status_code)
        self.assertEqual([], state_of(self.client)["usage"])

    def test_a_refused_event_is_refused_before_the_controller(self):
        # The production ingestion validates the report before it looks at the
        # store, so a malformed report is refused even when the Controller is
        # down: the event is not an event either way.
        self.client.post("/control", json={"usage_status": 503})
        event = usage_event()
        del event["request_id"]
        self.assertEqual(400, self.post(event).status_code)


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class CredentialTest(unittest.TestCase):
    """The credential of a call is checked, not kept."""

    def setUp(self):
        self.client = TestClient(app=stub.create_app())
        self.client.__enter__()
        self.addCleanup(self.client.__exit__, None, None, None)

    def call(self, credential):
        headers = {"Authorization": "Bearer %s" % credential} if credential else {}
        answer = self.client.post("/a/v1/chat/completions", json={"model": "m"},
                                  headers=headers)
        self.assertEqual(200, answer.status_code)
        return state_of(self.client)["calls"][0]

    def test_the_state_holds_no_credential(self):
        self.call("stub-key")
        document = json.dumps(state_of(self.client))
        self.assertNotIn("stub-key", document, "the credential of the call is in the state")
        self.assertNotIn("Bearer", document, "the header of the call is in the state")

    def test_the_state_tells_that_the_call_was_authorized(self):
        call = self.call("stub-key")
        self.assertTrue(call["authorized"], "the call with the right credential was not authorized")

    def test_a_call_with_another_credential_is_not_authorized(self):
        call = self.call("another-key")
        self.assertFalse(call["authorized"], "a call with another credential was authorized")

    def test_a_call_without_a_credential_is_not_authorized(self):
        call = self.call("")
        self.assertFalse(call["authorized"], "a call without a credential was authorized")


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class ConcurrencyTest(unittest.TestCase):
    """The decisions and the events that arrive at the same time."""

    def test_the_consumption_of_a_decision_is_atomic(self):
        async def run():
            app = stub.create_app()
            async with AsyncTestClient(app=app) as client:
                answers = await asyncio.gather(*[
                    client.post("/v1/alias/decisions/dec-a/consume", json={"session_id": "sess-a"})
                    for _ in range(8)
                ])
                return [answer.status_code for answer in answers], await state_of_async(client)

        statuses, document = asyncio.run(run())
        self.assertEqual(1, statuses.count(200), "the decision was consumed %d times" % statuses.count(200))
        self.assertEqual(7, statuses.count(409), "the losers of the race were not refused: %r" % statuses)
        self.assertEqual(8, len(document["consumes"]))
        self.assertEqual(1, len(document["consumed"]))

    def test_the_same_event_delivered_twice_is_one_observation(self):
        event = usage_event()

        async def run():
            app = stub.create_app()
            async with AsyncTestClient(app=app) as client:
                answers = await asyncio.gather(*[
                    client.post("/v1/usage", json=event) for _ in range(4)
                ])
                return [answer.status_code for answer in answers], await state_of_async(client)

        statuses, document = asyncio.run(run())
        self.assertEqual([202] * 4, statuses)
        self.assertEqual(1, len(document["usage"]), "the event was counted more than once")
        self.assertEqual(3, document["usage_duplicates"])
        self.assertEqual(0, document["usage_conflicts"])

    def test_the_same_identity_with_another_content_is_a_conflict(self):
        first = usage_event(output_tokens=10)
        second = dict(first, output_tokens=9999)

        async def run():
            app = stub.create_app()
            async with AsyncTestClient(app=app) as client:
                await client.post("/v1/usage", json=first)
                answer = await client.post("/v1/usage", json=second)
                return answer.status_code, answer.json(), await state_of_async(client)

        status, document, state = asyncio.run(run())
        self.assertEqual(409, status)
        self.assertIn("different content", document["error"])
        self.assertEqual(1, len(state["usage"]))
        self.assertEqual(1, state["usage_conflicts"])
        self.assertEqual(10, state["usage"][0]["output_tokens"])


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class StreamingTest(unittest.TestCase):
    """The answers that arrive in parts."""

    def setUp(self):
        os.environ["STUB_STREAM_DELAY"] = "0"
        self.addCleanup(os.environ.pop, "STUB_STREAM_DELAY", None)

    def test_a_stream_arrives_whole(self):
        with TestClient(app=stub.create_app()) as client:
            answer = client.post("/b/v1/chat/completions", json={"model": "m", "stream": True})
            self.assertEqual(200, answer.status_code)
            self.assertIn("text/event-stream", answer.headers["content-type"])
            self.assertTrue(answer.text.endswith("data: [DONE]\n\n"), answer.text[-40:])
            self.assertEqual(1, state_of(client)["complete"])
            self.assertEqual(0, state_of(client)["disconnects"])

    def test_a_stream_that_stops_short_is_not_a_complete_answer(self):
        with TestClient(app=stub.create_app()) as client:
            client.post("/control", json={"instance": "b", "mode": "partial"})
            with self.assertRaises(Exception):
                client.post("/b/v1/chat/completions", json={"model": "m", "stream": True})
            document = state_of(client)
            self.assertEqual(0, document["complete"])
            self.assertEqual(0, document["disconnects"])

    def test_a_caller_that_walks_away_is_counted(self):
        """The caller goes away in the middle of the answer.

        The double is driven as the ASGI application it is: the server
        tells the application that the caller is gone, and the application
        has to stop the stream and count the break.
        """
        app = stub.create_app()

        async def run():
            scope = {
                "type": "http",
                "asgi": {"version": "3.0", "spec_version": "2.3"},
                "http_version": "1.1",
                "method": "POST",
                "scheme": "http",
                "path": "/a/v1/chat/completions",
                "raw_path": b"/a/v1/chat/completions",
                "query_string": b"",
                "root_path": "",
                "headers": [(b"content-type", b"application/json")],
                "client": ("test", 1),
                "server": ("test", 80),
            }
            body = b'{"model": "m", "stream": true}'
            first_chunk = asyncio.Event()
            gone = asyncio.Event()
            delivered = []

            async def receive():
                if not delivered:
                    delivered.append(True)
                    return {"type": "http.request", "body": body, "more_body": False}
                await gone.wait()
                return {"type": "http.disconnect"}

            async def send(message):
                if message["type"] == "http.response.body" and message.get("body"):
                    first_chunk.set()

            task = asyncio.create_task(app(scope, receive, send))
            await asyncio.wait_for(first_chunk.wait(), timeout=10)
            gone.set()
            await asyncio.wait_for(task, timeout=10)
            return app.state["stub"].snapshot()

        document = asyncio.run(run())
        self.assertEqual(1, document["disconnects"], "the break of the stream was not counted")
        self.assertEqual(0, document["complete"], "an answer that was cut is not a complete answer")


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class TimeoutModeTest(unittest.TestCase):
    """The instance that never answers."""

    def setUp(self):
        os.environ["STUB_TIMEOUT_DELAY"] = "1"
        self.addCleanup(os.environ.pop, "STUB_TIMEOUT_DELAY", None)

    def test_the_wait_of_the_timeout_mode_holds_no_other_request(self):
        async def run():
            app = stub.create_app()
            async with AsyncTestClient(app=app) as client:
                await client.post("/control", json={"instance": "a", "mode": "timeout"})
                waiting = asyncio.create_task(client.post("/a/v1/chat/completions", json={"model": "m"}))
                # The instance waits for its answer. The other requests of
                # the run go on while it waits.
                started = asyncio.get_event_loop().time()
                answer = await client.get("/state")
                elapsed = asyncio.get_event_loop().time() - started
                await waiting
                return answer.status_code, elapsed

        status, elapsed = asyncio.run(run())
        self.assertEqual(200, status)
        self.assertLess(elapsed, 0.5, "the wait of the timeout mode held the other requests")

    def test_the_timeout_mode_answers_after_its_wait(self):
        async def run():
            app = stub.create_app()
            async with AsyncTestClient(app=app) as client:
                await client.post("/control", json={"instance": "a", "mode": "timeout"})
                answer = await client.post("/a/v1/chat/completions", json={"model": "m"})
                return answer.status_code

        self.assertEqual(200, asyncio.run(run()))


@unittest.skipUnless(HAS_LITESTAR, "litestar is not installed: the double needs it")
class IsolationTest(unittest.TestCase):
    """Two doubles never share anything."""

    def test_two_applications_have_two_states(self):
        with TestClient(app=stub.create_app()) as first:
            first.post("/v1/usage", json=usage_event())
            self.assertEqual(1, len(state_of(first)["usage"]))
            with TestClient(app=stub.create_app()) as second:
                self.assertEqual([], state_of(second)["usage"])

    def test_the_reset_of_a_double_leaves_the_other_alone(self):
        with TestClient(app=stub.create_app()) as first:
            with TestClient(app=stub.create_app()) as second:
                second.post("/v1/usage", json=usage_event())
                first.post("/reset")
                self.assertEqual([], state_of(first)["usage"])
                self.assertEqual(1, len(state_of(second)["usage"]))


if __name__ == "__main__":
    unittest.main()
