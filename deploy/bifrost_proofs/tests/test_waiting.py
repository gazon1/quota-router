"""The bounded waits of the proofs.

A wait of a proof is bounded and honest: a wait that ran out of time is a
failure of the proof, and the last state that was read before the deadline
is never the answer of the proof.
"""
import pytest

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

from bifrost_proofs.waiting import wait_for, wait_for_url


@pytest.mark.anyio
async def test_a_wait_that_holds_returns_the_value():
    ready, value = await wait_for(lambda: "the answer", timeout=5, interval=0.05)
    assert ready is True
    assert value == "the answer"


@pytest.mark.anyio
async def test_a_wait_that_never_holds_is_a_failure():
    ready, value = await wait_for(lambda: False, timeout=0.3, interval=0.05)
    assert ready is False
    assert value is False


@pytest.mark.anyio
async def test_a_wait_for_a_stale_state_is_not_a_success():
    """The state of the previous cycle is not the state of the new one."""
    def fresh():
        # The state never changes: the wait must not report it as fresh.
        return {}

    ready, value = await wait_for(fresh, timeout=0.3, interval=0.05)
    assert ready is False
    assert value == {}


@pytest.mark.anyio
async def test_the_readiness_of_an_endpoint_that_is_not_there_times_out(client):
    ready = await wait_for_url(client, "http://127.0.0.1:1/health",
                               timeout=0.5, interval=0.1)
    assert ready is False


@pytest.mark.anyio
async def test_the_readiness_of_an_endpoint_that_answers_is_reported(client, stub_server):
    ready = await wait_for_url(client, stub_server.url + "/health",
                               timeout=5, interval=0.1)
    assert ready is True
