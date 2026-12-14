"""The contract of the double of the proofs.

The double is the Controller and the upstream of the proofs. Its contract
is the one the proofs measure: a decision is consumed exactly once, an
admission carries the identity of the attempt, a provider call is recorded
with the identity of the dispatch, and the state of the double belongs to
the run and not to the process.
"""
import json

import anyio
import pytest

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio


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


async def test_the_health_of_the_double_answers(client, stub_server):
    response = await client.get(stub_server.url + "/health")
    assert response.status_code == 200
    assert response.json() == {"ok": True}


async def test_the_state_of_the_double_starts_empty(client, stub_server):
    response = await client.get(stub_server.url + "/state")
    assert response.status_code == 200
    state = response.json()
    assert state["calls"] == []
    assert state["consumes"] == []
    assert state["admits"] == []
    assert state["usage"] == []


async def test_the_reset_clears_the_state_of_the_double(client, stub_server):
    await client.post(stub_server.url + "/a/v1/chat/completions",
                      json={"model": "m", "messages": []})
    assert (await client.get(stub_server.url + "/state")).json()["calls"]
    response = await client.post(stub_server.url + "/reset", json={})
    assert response.status_code == 200
    assert (await client.get(stub_server.url + "/state")).json()["calls"] == []


async def test_the_decision_of_the_controller_is_looked_up(client, stub_server):
    response = await client.get(stub_server.url + "/v1/alias/decisions/dec-a",
                                params={"session_id": "sess-a"})
    assert response.status_code == 200
    document = response.json()
    assert document["decision_id"] == "dec-a"
    assert document["session_id"] == "sess-a"
    assert document["chosen_deployment"]


async def test_an_unknown_decision_is_not_found(client, stub_server):
    response = await client.get(stub_server.url + "/v1/alias/decisions/dec-nothing",
                                params={"session_id": "sess-a"})
    assert response.status_code == 404


async def test_a_decision_is_consumed_exactly_once(client, stub_server):
    first = await client.post(stub_server.url + "/v1/alias/decisions/dec-a/consume",
                              json={"session_id": "sess-a"})
    second = await client.post(stub_server.url + "/v1/alias/decisions/dec-a/consume",
                               json={"session_id": "sess-a"})
    assert first.status_code == 200
    assert first.json()["consumed"] is True
    assert second.status_code == 409
    state = (await client.get(stub_server.url + "/state")).json()
    assert [entry["status"] for entry in state["consumes"]] == [200, 409]


async def test_the_consumption_of_one_decision_is_atomic_under_load(client, stub_server):
    """The requests of a burst race for one decision: one of them wins it."""
    answers = []

    async def consume():
        response = await client.post(stub_server.url + "/v1/alias/decisions/dec-b/consume",
                                     json={"session_id": "sess-b"})
        answers.append(response.status_code)

    async with anyio.create_task_group() as group:
        for _ in range(8):
            group.start_soon(consume)

    assert answers.count(200) == 1, answers
    assert answers.count(409) == 7, answers
    state = (await client.get(stub_server.url + "/state")).json()
    assert len(state["consumes"]) == 8
    assert state["consumed"] == {"dec-b": "sess-b"}


async def test_the_admission_carries_the_identity_of_the_attempt(client, stub_server):
    response = await client.post(stub_server.url + "/v1/alias/decisions/dec-a/admit",
                                 json={"session_id": "sess-a", "attempt_id": "attempt-1"},
                                 headers={"x-quota-request-id": "request-1",
                                          "x-quota-attempt": "1"})
    assert response.status_code == 200
    state = (await client.get(stub_server.url + "/state")).json()
    admission = state["admits"][0]
    assert admission["request_id"] == "request-1"
    assert admission["attempt_number"] == "1"
    assert admission["attempt"] == "attempt-1"


async def test_the_provider_call_is_recorded_with_its_identity(client, stub_server):
    response = await client.post(stub_server.url + "/a/v1/chat/completions",
                                 json={"model": "m", "messages": []},
                                 headers={"x-quota-request-id": "request-2",
                                          "x-quota-attempt": "1"})
    assert response.status_code == 200
    state = (await client.get(stub_server.url + "/state")).json()
    call = state["calls"][0]
    assert call["instance"] == "a"
    assert call["model"] == "m"
    assert call["quota_request_id"] == "request-2"
    assert call["quota_attempt"] == "1"
    assert call["lifecycle"] == "completed"


async def test_the_usage_event_is_recorded_and_can_be_refused(client, stub_server):
    await client.post(stub_server.url + "/v1/usage", json=usage_event())
    state = (await client.get(stub_server.url + "/state")).json()
    assert [event["decision_id"] for event in state["usage"]] == ["dec-a"]

    await client.post(stub_server.url + "/control", json={"usage_status": 503})
    response = await client.post(stub_server.url + "/v1/usage", json=usage_event(request_id="req-2"))
    assert response.status_code == 503
    state = (await client.get(stub_server.url + "/state")).json()
    assert [event["decision_id"] for event in state["usage"]] == ["dec-a"]


async def test_an_event_that_is_not_an_event_is_refused(client, stub_server):
    """The double stands for the Controller of the deployment.

    The production ingestion refuses a report it cannot identify before it
    looks at the store, so the double refuses it too and stores nothing.
    """
    event = usage_event()
    del event["request_id"]
    response = await client.post(stub_server.url + "/v1/usage", json=event)
    assert response.status_code == 400
    assert (await client.get(stub_server.url + "/state")).json()["usage"] == []


async def test_the_same_event_delivered_twice_is_one_observation(client, stub_server):
    """A repeated delivery of an attempt is not a second observation."""
    event = usage_event()
    first = await client.post(stub_server.url + "/v1/usage", json=event)
    second = await client.post(stub_server.url + "/v1/usage", json=event)
    assert first.status_code == 202
    assert second.status_code == 202
    assert second.json()["duplicate"] is True
    state = (await client.get(stub_server.url + "/state")).json()
    assert len(state["usage"]) == 1
    assert state["usage_duplicates"] == 1


async def test_the_same_identity_with_another_content_is_a_conflict(client, stub_server):
    await client.post(stub_server.url + "/v1/usage", json=usage_event())
    response = await client.post(stub_server.url + "/v1/usage", json=usage_event(output_tokens=9999))
    assert response.status_code == 409
    state = (await client.get(stub_server.url + "/state")).json()
    assert len(state["usage"]) == 1
    assert state["usage_conflicts"] == 1


async def test_the_state_of_the_double_holds_no_credential(client, stub_server):
    """The credential of a call is compared and forgotten."""
    await client.post(stub_server.url + "/a/v1/chat/completions",
                      json={"model": "m", "messages": []},
                      headers={"Authorization": "Bearer stub-key"})
    state = (await client.get(stub_server.url + "/state")).json()
    assert "stub-key" not in json.dumps(state)
    assert state["calls"][0]["authorized"] is True


async def test_the_state_belongs_to_the_run_and_not_to_the_process(stub_module):
    """Two applications of the double do not share a decision."""
    first = stub_module.create_app()
    second = stub_module.create_app()
    assert first.state.stub is not second.state.stub
    first.state.stub.consume("dec-a", "sess-a")
    assert second.state.stub.snapshot()["consumed"] == {}
    assert first.state.stub.snapshot()["consumed"] == {"dec-a": "sess-a"}


async def test_the_snapshot_does_not_change_with_the_state(stub):
    """The snapshot is a copy: the state goes on without it.

    A proof that reads the state of the double and keeps it must see the
    state of the moment it asked for and not the state of the moment it
    looks at it.
    """
    before = stub.snapshot()
    assert before["consumed"] == {}
    assert before["calls"] == []

    stub.consume("dec-a", "sess-a")
    stub.register_call({"instance": "a", "model": "m"})
    stub.record_usage(usage_event())

    assert before["consumed"] == {}
    assert before["calls"] == []
    assert before["usage"] == []
    assert before["consumes"] == []
    # The state of the double itself did change.
    after = stub.snapshot()
    assert after["consumed"] == {"dec-a": "sess-a"}
    assert len(after["calls"]) == 1


async def test_the_reset_fails_when_the_streams_do_not_end(stub):
    """A reset that cannot end the streams of the case before fails.

    The state of the double is the state of a new case only when the streams
    of the case before really ended: a state that is not clean is not
    announced as a clean one.
    """
    stub.consume("dec-a", "sess-a")
    call = stub.register_call({"instance": "a", "model": "m"})
    # A stream that stays open: the reset cannot end it.
    stub.open_stream(call)

    assert await stub.reset(timeout=0.2) is False
    # The state of the case before is still the state of the double.
    assert stub.snapshot()["consumed"] == {"dec-a": "sess-a"}
    assert stub.snapshot()["open_streams"] == 1


async def test_the_reset_waits_for_the_streams_and_clears_the_state(stub):
    """A reset ends the streams of the case before and starts a clean one."""
    stub.consume("dec-a", "sess-a")
    call = stub.register_call({"instance": "a", "model": "m"})
    token = stub.open_stream(call)

    async def end_the_stream():
        await anyio.sleep(0.1)
        stub.finish_stream(token, call, "completed")

    async with anyio.create_task_group() as group:
        group.start_soon(end_the_stream)
        assert await stub.reset(timeout=5) is True

    state = stub.snapshot()
    assert state["consumed"] == {}
    assert state["calls"] == []
    assert state["open_streams"] == 0


async def test_a_body_that_is_not_json_is_refused(client, stub_server):
    """A broken body is refused and does not change the state."""
    response = await client.post(stub_server.url + "/control",
                                 content=b"{not json",
                                 headers={"content-type": "application/json"})
    assert response.status_code == 400
    state = (await client.get(stub_server.url + "/state")).json()
    assert state["behavior"] == {"a": {"status": 0, "mode": "ok", "delay": 0},
                                  "b": {"status": 0, "mode": "ok", "delay": 0}}


async def test_an_unknown_instance_is_refused(client, stub_server):
    """The control of the double names an instance that exists."""
    response = await client.post(stub_server.url + "/control",
                                 json={"instance": "z", "mode": "hold"})
    assert response.status_code == 400
    state = (await client.get(stub_server.url + "/state")).json()
    assert state["behavior"]["a"]["mode"] == "ok"
