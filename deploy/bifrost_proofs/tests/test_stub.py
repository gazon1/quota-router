"""The contract of the double of the proofs.

The double is the Controller and the upstream of the proofs. Its contract
is the one the proofs measure: a decision is consumed exactly once, an
admission carries the identity of the attempt, a provider call is recorded
with the identity of the dispatch, and the state of the double belongs to
the run and not to the process.
"""
import json

import anyio
import httpx
import pytest

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio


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
    await client.post(stub_server.url + "/v1/usage", json={"decision_id": "dec-a"})
    state = (await client.get(stub_server.url + "/state")).json()
    assert [event["decision_id"] for event in state["usage"]] == ["dec-a"]

    await client.post(stub_server.url + "/control", json={"usage_status": 503})
    response = await client.post(stub_server.url + "/v1/usage", json={"decision_id": "dec-b"})
    assert response.status_code == 503
    state = (await client.get(stub_server.url + "/state")).json()
    assert [event["decision_id"] for event in state["usage"]] == ["dec-a"]


async def test_the_state_belongs_to_the_run_and_not_to_the_process(stub_module):
    """Two applications of the double do not share a decision."""
    first = stub_module.create_app()
    second = stub_module.create_app()
    assert first.state.stub is not second.state.stub
    first.state.stub.consume("dec-a", "sess-a")
    assert second.state.stub.snapshot()["consumed"] == {}
    assert first.state.stub.snapshot()["consumed"] == {"dec-a": "sess-a"}
