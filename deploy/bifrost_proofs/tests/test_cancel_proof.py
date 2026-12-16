
"""The wait of the cancellation proof for the events of the run (#257).

The usage event of a request is written by the gateway after the answer of
the provider, and its outbox delivers it to the Controller after that. The
client of the request and the event of its usage are two different
moments, and the proof reads the state of the Controller only when the
events of the case were delivered.

The state the proof waits for is the state of the report: every decision
of the case is reported once, admitted once and consumed once, and the
admission and the usage event of a decision carry the identity of the same
attempt. A count of the events is not a state: a decision that was
admitted twice and a decision that was not admitted at all are the same
number of admissions, and the report refuses the pair.
"""
import os

import pytest

from conftest import load_module

pytestmark = pytest.mark.anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BENCH = os.path.join(DEPLOY, "bifrost-bench")


@pytest.fixture(scope="module")
def cancel_proof():
    return load_module("cancel_proof", os.path.join(BENCH, "cancel_proof.py"))


def usage(decision, outcome="SUCCESS"):
    return {"decision_id": decision, "request_id": "request-1", "attempt": 1,
            "attempt_id": "attempt-1", "outcome": outcome}


def admit(decision, attempt="attempt-1", request_id="request-1", number="1"):
    return {"id": decision, "attempt": attempt, "request_id": request_id,
            "attempt_number": number}


def consume(decision, status=200):
    return {"id": decision, "status": status}


def proof_with_state(cancel_proof, state, load=1):
    """A proof that reads the given state and nothing else."""
    proof = cancel_proof.Proof("image", "digest", "key", load, "/tmp/work", "/tmp/report")

    async def stub_state():
        return state

    proof.stub_state = stub_state
    return proof


def state_of_case(usage_events, admits, consumes=None):
    """The state of a case that passed: every decision is accounted for."""
    return {"usage": usage_events, "admits": admits,
            "consumes": consumes if consumes is not None else [consume("dec-u1"),
                                                               consume("dec-ubload1")]}


async def test_the_state_without_the_events_of_the_load_is_not_settled(cancel_proof):
    # The clients of the load are done, but the events of their usage are
    # not delivered yet: the state is not the state of the case.
    proof = proof_with_state(cancel_proof, {"usage": [usage("dec-u1")], "admits": []})
    assert await proof.settled_state("dec-u1") is None


async def test_the_state_with_the_events_of_the_case_is_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1")]))
    state = await proof.settled_state("dec-u1")
    assert state is not None
    assert len(state["usage"]) == 2


async def test_the_event_of_another_case_is_not_settled(cancel_proof):
    # The events of the previous case are delivered late: they arrive after
    # the reset between the cases, and the decision of the case that runs
    # knows nothing about them.
    proof = proof_with_state(cancel_proof, {
        "usage": [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1"),
                  usage("dec-u0")],
        "admits": [admit("dec-u1"), admit("dec-ubload1")],
        "consumes": [consume("dec-u1"), consume("dec-ubload1")],
    })
    assert await proof.settled_state("dec-u1") is None


async def test_the_load_that_is_not_successful_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1", outcome="CANCELLED")],
        [admit("dec-u1"), admit("dec-ubload1")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_load_without_its_admission_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_duplicate_event_of_the_load_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1"),
         usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_admission_of_another_decision_is_not_settled(cancel_proof):
    # The load is admitted twice and the decision of the case is not
    # admitted at all: the number of the admissions is the same, and the
    # state is not the state of the case.
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-ubload1"), admit("dec-ubload1")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_extra_admission_of_the_run_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1"), admit("dec-ubload2")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_decision_without_its_consumption_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1")],
        consumes=[consume("dec-u1")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_consumption_that_is_not_successful_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1")],
        consumes=[consume("dec-u1"), consume("dec-ubload1", status=500)]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_event_of_another_attempt_is_not_settled(cancel_proof):
    # The usage event of the load carries the identity of another attempt:
    # the admission and the event are not the same attempt.
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1", attempt="attempt-2")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_event_of_another_request_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1", outcome="CANCELLED"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1", request_id="request-2")]))
    assert await proof.settled_state("dec-u1") is None


async def test_the_cancelled_decision_that_is_not_cancelled_is_not_settled(cancel_proof):
    proof = proof_with_state(cancel_proof, state_of_case(
        [usage("dec-u1"), usage("dec-ubload1")],
        [admit("dec-u1"), admit("dec-ubload1")]))
    assert await proof.settled_state("dec-u1") is None
