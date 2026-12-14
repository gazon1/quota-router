"""The cancellation and the stream of the proofs, over a real connection.

The cancellation is a fact of the network: the client goes away, the
connection is closed and the server sees the disconnect. A test that
answers in the process of the test cannot prove it, so every test here
runs against a Uvicorn server on a real port of the loopback, with an
HTTPX client over TCP.
"""
import anyio
import pytest

from bifrost_proofs.waiting import wait_for

pytestmark = pytest.mark.anyio


async def state_of(client, stub_server):
    """The state of the double."""
    return (await client.get(stub_server.url + "/state")).json()


async def wait_for_state(client, stub_server, predicate, timeout=15.0):
    """Wait for a state of the double that the predicate accepts.

    The wait is bounded and it is never a success that the predicate did
    not accept: a state that is read too late is not the state of the
    proof.
    """
    async def current():
        state = await state_of(client, stub_server)
        return state if predicate(state) else {}

    return await wait_for(current, timeout=timeout, interval=0.05)


async def read_stream(client, url, body, release_after_first=False, base=""):
    """Read a stream of the double until it is over.

    The release of the barrier happens while the stream is open, so the
    stream of the double is really in flight when the proof acts.
    """
    events = []
    async with client.stream("POST", url, json=body) as response:
        assert response.status_code == 200
        async for line in response.aiter_lines():
            if line.startswith("data:") and line.strip() != "data: [DONE]":
                events.append(line)
                if release_after_first:
                    await client.post(base + "/release", json={})
    return events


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
    """The shutdown of the server ends the stream and does not hang."""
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

        with anyio.move_on_after(60):
            stub_server.stop()
        with anyio.move_on_after(30):
            await ended.wait()


async def test_the_fixture_cleans_up_after_a_cancelled_task(stub_server, client):
    """A test whose task is cancelled leaves the server of the test alone."""
    with anyio.move_on_after(0.2):
        await anyio.sleep(5)
    response = await client.get(stub_server.url + "/health")
    assert response.status_code == 200
