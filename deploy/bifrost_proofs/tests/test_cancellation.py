"""The cancellation and the stream of the proofs, over a real connection.

The cancellation is a fact of the network: the client goes away, the
connection is closed and the server sees the disconnect. A test that
answers in the process of the test cannot prove it, so every test here
runs against a Uvicorn server on a real port of the loopback, with an
HTTPX client over TCP.
"""
import anyio
import pytest

from conftest import read_stream, wait_for_state

pytestmark = pytest.mark.anyio


async def state_of(client, stub_server):
    """The state of the double."""
    return (await client.get(stub_server.url + "/state")).json()


async def test_the_stream_of_the_provider_is_opened_held_and_completed(client, stub_server):
    """The lifecycle of a stream: open, held at the barrier, completed."""
    await client.post(stub_server.url + "/control",
                      json={"instance": "a", "mode": "hold", "after": 1})

    async def load():
        return await read_stream(client, stub_server.url + "/a/v1/chat/completions",
                                 {"model": "m", "messages": [], "stream": True})

    async with anyio.create_task_group() as group:
        group.start_soon(load)
        # The stream of the double waits at the barrier: the proof sees it
        # there before it releases it.
        held, state = await wait_for_state(client, stub_server,
                                           lambda value: value["held"] == 1)
        assert held, state
        call = state["calls"][0]
        assert call["stream_opened"] is True
        assert call["stream_open"] is True
        assert call["lifecycle"] == "open"
        await client.post(stub_server.url + "/release", json={})

    closed, state = await wait_for_state(
        client, stub_server,
        lambda value: bool(value["calls"]) and value["calls"][0]["lifecycle"] != "open")
    assert closed, state
    call = state["calls"][0]
    assert call["lifecycle"] == "completed", call
    assert call["stream_finished"] is True
    assert call["stream_open"] is False


async def test_the_early_cancellation_closes_before_the_first_event(client, cancel_client,
                                                                    stub_server):
    """The caller goes away before it reads a single byte of the answer."""
    measurement = await cancel_client.run(
        stub_server.url + "/a/v1/chat/completions", "dec-a", "sess-a", "early",
        model="m", virtual_key="key")
    assert measurement["status"] == 200
    assert measurement["cancelled"] is True
    assert measurement["closed_before_the_first_event"] is True
    assert measurement["closed_after_the_first_event"] is False
    assert measurement["sse_events"] == 0
    assert measurement["bytes_received"] == 0

    disconnected, state = await wait_for_state(client, stub_server,
                                               lambda value: value["disconnects"] == 1)
    assert disconnected, state
    call = state["calls"][0]
    assert call["stream_disconnected"] is True
    assert call["lifecycle"] == "disconnected"


async def test_the_mid_cancellation_closes_after_the_first_event(client, cancel_client,
                                                                  stub_server):
    """The caller reads the first event of the stream and then goes away."""
    measurement = await cancel_client.run(
        stub_server.url + "/a/v1/chat/completions", "dec-a", "sess-a", "mid",
        model="m", virtual_key="key")
    assert measurement["status"] == 200
    assert measurement["cancelled"] is True
    assert measurement["closed_before_the_first_event"] is False
    assert measurement["closed_after_the_first_event"] is True
    assert measurement["sse_events"] == 1

    disconnected, state = await wait_for_state(client, stub_server,
                                               lambda value: value["disconnects"] == 1)
    assert disconnected, state
    call = state["calls"][0]
    assert call["stream_disconnected"] is True


async def test_the_cancellation_does_not_touch_the_other_requests(client, cancel_client,
                                                                   stub_server):
    """A cancelled request leaves the requests of the load alone."""
    await client.post(stub_server.url + "/control",
                      json={"instance": "a", "mode": "hold", "after": 1})

    async def load():
        return await read_stream(client, stub_server.url + "/a/v1/chat/completions",
                                 {"model": "m", "messages": [], "stream": True})

    async with anyio.create_task_group() as group:
        group.start_soon(load)
        held, state = await wait_for_state(client, stub_server,
                                           lambda value: value["held"] == 1)
        assert held, state

        measurement = await cancel_client.run(
            stub_server.url + "/a/v1/chat/completions", "dec-a", "sess-a", "mid",
            model="m", virtual_key="key")
        assert measurement["cancelled"] is True
        await client.post(stub_server.url + "/release", json={})

    state = await state_of(client, stub_server)
    assert state["disconnects"] == 1, state
    lifecycles = sorted(call["lifecycle"] for call in state["calls"])
    assert lifecycles == ["completed", "disconnected"], state["calls"]


async def test_the_server_stops_while_a_stream_is_open(client, stub_server):
    """The shutdown of the server ends the stream and does not hang.

    The shutdown really happens: the task of the server ends and the
    stream of the client ends with it. A wait that ran out of time is not
    a shutdown that worked.
    """
    ended = anyio.Event()

    async def hold():
        try:
            await read_stream(client, stub_server.url + "/a/v1/chat/completions",
                              {"model": "m", "messages": [], "stream": True})
        except Exception:
            # The stream of the server is cut by the shutdown: the client
            # sees the end of the answer, not a hang.
            pass
        ended.set()

    async with anyio.create_task_group() as group:
        group.start_soon(hold)
        opened, state = await wait_for_state(client, stub_server,
                                             lambda value: value["open_streams"] == 1)
        assert opened, state

        # The shutdown of the server is asked for while the stream is open.
        await stub_server.stop(force=True)
        assert stub_server.finished is True
        with anyio.fail_after(30):
            await ended.wait()
    assert stub_server.finished is True


async def test_the_fixture_cleans_up_after_a_cancelled_task(stub_server, client):
    """A test whose task is cancelled leaves the server of the test alone."""
    with anyio.move_on_after(0.2):
        await anyio.sleep(5)
    response = await client.get(stub_server.url + "/health")
    assert response.status_code == 200


async def test_the_server_of_the_test_owns_its_socket(stub_server, client):
    """The port of the test belongs to the fixture from the bind on.

    The socket is bound to the port of the test and handed to Uvicorn as
    it is: a port that is looked for and closed before the server binds it
    is a port that another process can take in between. The shutdown of
    the server releases the socket, and a cleanup that runs again neither
    hangs nor leaks.
    """
    assert stub_server.listens_on_the_socket_of_the_fixture() is True
    response = await client.get(stub_server.url + "/health")
    assert response.status_code == 200

    await stub_server.stop(force=True)
    assert stub_server.finished is True
    assert stub_server.socket_closed is True
    # A repeated cleanup is a cleanup and not a hang.
    await stub_server.stop(force=True)
    assert stub_server.finished is True


async def test_the_reset_ends_the_stream_that_was_open(client, stub_server):
    """A reset refuses itself while the stream of the case is open.

    The reset of a case of a proof is a reset of a real server: the stream
    that waits at the barrier belongs to the case before, and a reset that
    cleared the state under it would count the stream of the old case into
    the counters of the new one. The reset refuses itself, the state does
    not change, and the release of the barrier is a step of its own.
    """
    await client.post(stub_server.url + "/control",
                      json={"instance": "a", "mode": "hold", "after": 1})

    async with anyio.create_task_group() as group:
        group.start_soon(read_stream, client, stub_server.url + "/a/v1/chat/completions",
                         {"model": "m", "messages": [], "stream": True})
        held, state = await wait_for_state(client, stub_server,
                                           lambda value: value["held"] == 1)
        assert held, state

        response = await client.post(stub_server.url + "/reset", json={})
        assert response.status_code == 409

        # The state of the case before is the state of the double: the
        # refused reset changed nothing.
        state = await state_of(client, stub_server)
        assert state["open_streams"] == 1, state
        assert state["calls"][0]["lifecycle"] == "open", state

        # The release of the barrier ends the stream, and the reset of the
        # next case succeeds.
        await client.post(stub_server.url + "/release", json={})
        ended, state = await wait_for_state(
            client, stub_server,
            lambda value: bool(value["calls"]) and value["calls"][0]["lifecycle"] != "open")
        assert ended, state
        response = await client.post(stub_server.url + "/reset", json={})
        assert response.status_code == 200

    state = await state_of(client, stub_server)
    assert state["open_streams"] == 0, state
    assert state["held"] == 0, state
    assert state["calls"] == [], state
    assert state["complete"] == 0, state
    assert state["disconnects"] == 0, state


async def test_a_gateway_that_does_not_answer_is_not_a_cancellation(client, cancel_client,
                                                                     stub_server, monkeypatch):
    """The wait for the answer of the gateway is bounded.

    A gateway that never answers does not cancel anything: the client waits
    for a moment that it knows and fails, instead of waiting forever.
    """
    await client.post(stub_server.url + "/control",
                      json={"instance": "a", "mode": "timeout", "delay": 60})
    monkeypatch.setattr(cancel_client, "HEAD_DEADLINE", 1.0)
    with anyio.fail_after(30):
        with pytest.raises(cancel_client.ProtocolError):
            await cancel_client.run(stub_server.url + "/a/v1/chat/completions",
                                    "dec-a", "sess-a", "early", model="m")
