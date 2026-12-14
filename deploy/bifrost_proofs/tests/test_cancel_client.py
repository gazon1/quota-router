"""The framing of the events of a stream.

The transport of the answer is HTTPX: the status line, the headers and the
chunked encoding of the answer are decoded by the library. What the client
does itself is the framing of the events of the stream, and that framing is
what these tests measure: an event that arrives in pieces is one event, and
the marker of the end of the stream is not an event.

The fake gateway of the tests is a socket of its own: the client talks to
it over TCP, so the test observes what the client really read.
"""
import os

import anyio
import pytest

from conftest import load_module

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CLIENT = os.path.join(DEPLOY, "bifrost-bench", "cancel_client.py")

HEAD = (
    b"HTTP/1.1 200 OK\r\n"
    b"Content-Type: text/event-stream\r\n"
    b"Transfer-Encoding: chunked\r\n"
    b"\r\n"
)
PLAIN_HEAD = b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"


@pytest.fixture(scope="module")
def client():
    return load_module("cancel_client", CLIENT)


def chunk(piece: bytes) -> bytes:
    """A piece of the body in the framing of a chunked answer."""
    return ("%x\r\n" % len(piece)).encode() + piece + b"\r\n"


END_OF_CHUNKS = b"0\r\n\r\n"


class FakeGateway:
    """A gateway that answers with a scripted answer, piece by piece.

    The steps of the script are ("send", bytes), ("wait", event) and
    ("watch", seconds). The watch step reports that it is observing the
    connection and blocks on it, so the test does not infer the order from a
    fixed interval.
    """

    def __init__(self, steps):
        self.steps = steps
        self.closed_early = False
        self.request_received = anyio.Event()
        self.watching = anyio.Event()
        self.closed = anyio.Event()
        self._listener = None
        self._group = None
        self.port = 0

    async def __aenter__(self):
        self._listener = await anyio.create_tcp_listener(local_host="127.0.0.1", local_port=0)
        self.port = self._listener.extra(anyio.abc.SocketAttribute.local_port)
        self._group = anyio.create_task_group()
        await self._group.__aenter__()
        self._group.start_soon(self._serve)
        return self

    async def __aexit__(self, *exc_info):
        self._group.cancel_scope.cancel()
        return await self._group.__aexit__(*exc_info)

    def url(self) -> str:
        return "http://127.0.0.1:%d/v1/chat/completions" % self.port

    async def _serve(self) -> None:
        async with self._listener:
            connection = await self._listener.listeners[0].accept()
            try:
                request = b""
                while b"\r\n\r\n" not in request:
                    piece = await connection.receive()
                    if not piece:
                        return
                    request += piece
                self.request_received.set()
                for action, value in self.steps:
                    if action == "send":
                        await connection.send(value)
                    elif action == "wait":
                        await value.wait()
                    else:
                        await self._watch(connection, value)
            except anyio.EndOfStream:
                pass
            finally:
                await connection.aclose()

    async def _watch(self, connection, seconds: float) -> None:
        """Wait on the connection and report whether the caller closed it."""
        self.watching.set()
        piece = b""
        with anyio.move_on_after(seconds) as scope:
            try:
                piece = await connection.receive()
            except (anyio.EndOfStream, anyio.BrokenResourceError):
                piece = b""
        if scope.cancelled_caught:
            return
        if not piece:
            self.closed_early = True
            self.closed.set()


async def call_client(client, gateway, mode="mid", result=None, error=None):
    """Run the client against the gateway and collect its answer.

    The failure of the client is collected and not raised here: a failure
    that crosses a task group of the test becomes a group of exceptions, and
    the test reads one failure and not a group.
    """
    result = result if result is not None else {}
    error = error if error is not None else []

    async def call() -> None:
        try:
            result.update(await client.run(gateway.url(), "dec-u1", "sess-u1", mode))
        except BaseException as failure:  # noqa: BLE001 - the test reads the failure
            error.append(failure)

    async with anyio.create_task_group() as group:
        group.start_soon(call)
    return result, error


async def measure(client, steps, mode="mid"):
    """The measurement of the client against the fake gateway."""
    result: dict = {}
    error: list = []
    async with FakeGateway(steps) as gateway:
        await call_client(client, gateway, mode, result, error)
    if error:
        raise error[0]
    return result, gateway


async def test_a_frame_over_several_reads_of_the_socket_is_one_event(client):
    """The frame of the stream arrives in two reads of the socket."""
    frame = b'data: {"choices": []}\n\n'
    steps = [
        ("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(frame)).encode()),
        ("send", frame[:9]),
        ("send", frame[9:]),
    ]
    result, _gateway = await measure(client, steps)
    assert result["sse_events"] == 1
    assert result["cancelled"] is True
    assert result["closed_after_the_first_event"] is True
    assert result["status"] == 200


async def test_several_frames_in_one_read_are_several_events(client):
    """One read of the socket carries two frames of the stream."""
    first = b'data: {"n": 1}\n\n'
    second = b'data: {"n": 2}\n\n'
    steps = [("send", HEAD + chunk(first + second)), ("send", END_OF_CHUNKS)]
    result, _gateway = await measure(client, steps)
    assert result["sse_events"] == 2
    assert result["cancelled"] is True


async def test_the_separator_of_a_frame_may_be_split(client):
    """The empty line that ends a frame arrives in two pieces."""
    body = b'data: {"n": 1}\n\n'
    steps = [
        ("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(body)).encode()),
        ("send", body[:-2]),
        ("send", body[-2:-1]),
        ("send", body[-1:]),
    ]
    result, _gateway = await measure(client, steps)
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


async def test_the_client_waits_for_the_whole_first_frame(client):
    """The client does not call it a cancellation before the first event.

    The fake gateway sends half of the first frame and then watches the
    connection: a client that went away before the frame was complete
    would close the connection and the watch would see it.
    """
    frame = b'data: {"choices": []}\n\n'
    release = anyio.Event()
    steps = [
        ("send", HEAD + chunk(frame[:12])),
        ("wait", release),
        ("send", chunk(frame[12:])),
        ("send", END_OF_CHUNKS),
    ]
    result: dict = {}
    error: list = []
    async with FakeGateway(steps) as gateway:
        async with anyio.create_task_group() as group:
            group.start_soon(call_client, client, gateway, "mid", result, error)
            await gateway.request_received.wait()
            await anyio.sleep(0.3)
            assert not gateway.closed_early
            release.set()
    if error:
        raise error[0]
    assert result["sse_events"] == 1
    assert result["cancelled"] is True
    assert result["closed_after_the_first_event"] is True


async def test_a_stream_without_an_event_is_not_a_cancellation(client):
    """The marker of the end of the stream is not an event."""
    steps = [("send", HEAD + chunk(b"data: [DONE]\n\n")), ("send", END_OF_CHUNKS)]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_an_answer_without_a_chunked_encoding_is_read(client):
    """The answer of the gateway may come with a length and not in chunks."""
    body = b'data: {"n": 1}\n\n'
    steps = [("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(body)).encode() + body)]
    result, _gateway = await measure(client, steps)
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


async def test_a_broken_chunked_answer_is_not_a_cancellation(client):
    """The framing of the answer is broken: the proof did not hold."""
    steps = [("send", HEAD + b"not-a-size\r\n")]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_a_failed_status_is_not_a_cancellation(client):
    """The gateway refused the request: there was no stream to leave."""
    steps = [("send", b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_an_unknown_mode_is_refused(client):
    """A mode that is not a proof of anything is not run."""
    async with FakeGateway([("send", HEAD)]) as gateway:
        _result, error = await call_client(client, gateway, "later")
    assert len(error) == 1
    assert isinstance(error[0], client.ProtocolError)


async def test_the_early_client_leaves_before_the_first_event(client):
    """The early client does not read the answer and goes away."""
    result: dict = {}
    error: list = []
    async with FakeGateway([("send", HEAD + chunk(b'data: {"n": 1}\n\n')),
                            ("watch", 10)]) as gateway:
        await call_client(client, gateway, "early", result, error)
        with anyio.move_on_after(5):
            await gateway.watching.wait()
            await gateway.closed.wait()
    if error:
        raise error[0]
    assert result["sse_events"] == 0
    assert result["cancelled"] is True
    assert result["closed_before_the_first_event"] is True
    assert result["closed_after_the_first_event"] is False
    assert result["bytes_received"] == 0
    assert gateway.closed_early


async def test_the_early_client_waits_for_the_answer_of_the_gateway(client):
    """The early client does not go away before the gateway answered.

    A client that closes the connection before the gateway answered
    cancels nothing: the request was never dispatched. The fake gateway
    watches the connection, so the test sees a client that went away too
    early.
    """
    release = anyio.Event()
    result: dict = {}
    error: list = []
    async with FakeGateway([("wait", release),
                            ("send", HEAD + chunk(b'data: {"n": 1}\n\n'))]) as gateway:
        async with anyio.create_task_group() as group:
            group.start_soon(call_client, client, gateway, "early", result, error)
            await gateway.request_received.wait()
            await anyio.sleep(0.3)
            assert not gateway.closed_early
            release.set()
    if error:
        raise error[0]
    assert result["sse_events"] == 0
    assert result["cancelled"] is True


async def test_the_early_client_refuses_an_answer_that_is_not_a_stream(client):
    """The gateway refused the request: there was no stream to leave."""
    steps = [("send", b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_the_early_client_gives_up_on_a_silent_gateway(client, monkeypatch):
    """A gateway that says nothing is not a cancellation.

    The client waits for the answer of the gateway for a bounded time
    and goes away. It does not read a byte of an answer that never came,
    and it does not wait forever either.
    """
    monkeypatch.setattr(client, "HEAD_DEADLINE", 0.3)
    release = anyio.Event()
    steps = [("wait", release)]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_a_successful_non_stream_answer_is_not_a_cancellation(client):
    """An HTTP 200 is not enough: the answer must be the SSE stream."""
    steps = [("send", b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
                     b"Content-Length: 2\r\n\r\n{}")]
    with pytest.raises(client.ProtocolError):
        await measure(client, steps)


async def test_mid_requires_a_complete_first_event(client):
    """The connection is not closed by the client before a full event."""
    release = anyio.Event()
    result: dict = {}
    error: list = []
    async with FakeGateway([("send", HEAD + chunk(b'data: {"n": 1}\n\n')),
                            ("watch", 10), ("wait", release)]) as gateway:
        async with anyio.create_task_group() as group:
            group.start_soon(call_client, client, gateway, "mid", result, error)
            await gateway.request_received.wait()
            with anyio.move_on_after(5):
                await gateway.watching.wait()
                await gateway.closed.wait()
            release.set()
    if error:
        raise error[0]
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


def test_a_protocol_error_gives_a_failed_exit_code(client):
    """A broken answer is a failed run, not a successful cancellation."""
    code = client.main(["http://127.0.0.1:1/v1/chat/completions", "dec-u1", "sess-u1", "later"])
    assert code != 0
