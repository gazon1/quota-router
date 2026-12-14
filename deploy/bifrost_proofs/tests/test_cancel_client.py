"""The framing of the events of a stream.

The transport of the answer is HTTPX and the framing of the events is
httpx-sse: the tests here hand the client an answer of their own and read
what the client did with it. The disconnect of a real connection is not
measured here: it is measured by the tests of the cancellation, over a
real server.
"""
import os

import anyio
import httpx
import pytest

from conftest import load_module

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CLIENT = os.path.join(DEPLOY, "bifrost-bench", "cancel_client.py")

URL = "http://gateway.test/v1/chat/completions"


@pytest.fixture(scope="module")
def client():
    return load_module("cancel_client", CLIENT)


class ScriptedStream(httpx.AsyncByteStream):
    """The body of the answer of the gateway, piece by piece.

    A piece is bytes, or bytes and an event: the stream waits for the
    event before it gives the bytes back. The stream remembers what it gave
    back and whether the caller closed the answer.
    """

    def __init__(self, pieces) -> None:
        self.pieces = list(pieces)
        self.delivered = 0
        self.closed = False
        self.delivered_piece = anyio.Event()
        self.waiting_piece = anyio.Event()

    async def __aiter__(self):
        for piece in self.pieces:
            if isinstance(piece, tuple):
                data, gate = piece
                # The client is reading the answer and waits for the rest of
                # the piece: the test knows that the client is here.
                self.waiting_piece.set()
                await gate.wait()
            else:
                data = piece
            self.delivered += len(data)
            self.delivered_piece.set()
            yield data

    async def aclose(self) -> None:
        self.closed = True


class Answer:
    """The answer of the gateway in a test.

    The answer is handed to the client by the transport of HTTPX: the
    status line, the headers and the framing of the body belong to the
    library and to the test, and not to a server of the test.
    """

    def __init__(self, pieces=(), status: int = 200,
                 content_type: str = "text/event-stream", gate=None) -> None:
        self.pieces = list(pieces)
        self.status = status
        self.content_type = content_type
        self.gate = gate
        # The stream of the answer exists before the request: the test
        # reads it without waiting for the transport to call it.
        self.stream = ScriptedStream(self.pieces)
        self.request = None
        self.asked = anyio.Event()

    async def handler(self, request):
        self.request = request
        self.asked.set()
        if self.gate is not None:
            await self.gate.wait()
        headers = {"content-type": self.content_type} if self.content_type else {}
        return httpx.Response(self.status, headers=headers, stream=self.stream)

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handler)


async def measure(client, answer: Answer, mode: str = "mid"):
    """The measurement of the client against the answer of the test."""
    result: dict = {}
    error: list = []

    async def call() -> None:
        try:
            async with httpx.AsyncClient(transport=answer.transport()) as http:
                result.update(await client.run(URL, "dec-u1", "sess-u1", mode, client=http))
        except BaseException as failure:  # noqa: BLE001 - the test reads the failure
            error.append(failure)

    async with anyio.create_task_group() as group:
        group.start_soon(call)
    if error:
        raise error[0]
    return result


async def test_an_event_that_arrives_in_pieces_is_one_event(client):
    """The event of the stream arrives in two pieces of the answer."""
    frame = b'data: {"choices": []}\n\n'
    answer = Answer([frame[:9], frame[9:]])
    result = await measure(client, answer)
    assert result["sse_events"] == 1
    assert result["cancelled"] is True
    assert result["closed_after_the_first_event"] is True
    assert result["status"] == 200


async def test_the_separator_of_an_event_may_be_split(client):
    """The empty line that ends an event arrives in two pieces."""
    body = b'data: {"n": 1}\n\n'
    answer = Answer([body[:-2], body[-2:-1], body[-1:]])
    result = await measure(client, answer)
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


async def test_several_events_in_one_piece_are_several_events(client):
    """One piece of the answer carries two events of the stream.

    The client goes away after the first event of the stream: the first
    event is the first one of the piece and not the piece itself.
    """
    first = b'data: {"n": 1}\n\n'
    second = b'data: {"n": 222222}\n\n'
    answer = Answer([first + second])
    result = await measure(client, answer)
    assert result["sse_events"] == 1
    assert result["first_event_bytes"] == len(b'{"n": 1}')
    assert result["closed_after_the_first_event"] is True
    # The answer was closed with the first event: the second one of the
    # piece was never read.
    assert answer.stream.closed is True


async def test_an_event_of_a_crlf_answer_is_an_event(client):
    """The framing of the events accepts the carriage returns."""
    answer = Answer([b'data: {"n": 1}\r\n\r\n'])
    result = await measure(client, answer)
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


async def test_the_client_waits_for_the_whole_first_event(client):
    """The client does not call it a cancellation before the first event.

    The answer stops in the middle of the first event: a client that went
    away before the event was complete would close the answer, and the
    test would see it.
    """
    frame = b'data: {"choices": []}\n\n'
    gate = anyio.Event()
    answer = Answer([frame[:12], (frame[12:], gate)])
    result: dict = {}
    error: list = []

    async def call() -> None:
        try:
            async with httpx.AsyncClient(transport=answer.transport()) as http:
                result.update(await client.run(URL, "dec-u1", "sess-u1", "mid", client=http))
        except BaseException as failure:  # noqa: BLE001 - the test reads the failure
            error.append(failure)

    async with anyio.create_task_group() as group:
        group.start_soon(call)
        with anyio.fail_after(5):
            await answer.stream.delivered_piece.wait()
        # The answer is not closed and the event is not read: the client
        # waits for the rest of the event.
        assert not result
        assert answer.stream.closed is False
        gate.set()
    if error:
        raise error[0]
    assert result["sse_events"] == 1
    assert result["closed_after_the_first_event"] is True


async def test_a_stream_without_an_event_is_not_a_cancellation(client):
    """The marker of the end of the stream is not an event."""
    answer = Answer([b"data: [DONE]\n\n"])
    with pytest.raises(client.ProtocolError):
        await measure(client, answer)


async def test_a_failed_status_is_not_a_cancellation(client):
    """The gateway refused the request: there was no stream to leave."""
    answer = Answer([b"data: {}\n\n"], status=500)
    with pytest.raises(client.ProtocolError):
        await measure(client, answer)


async def test_an_answer_that_is_not_a_stream_is_not_a_cancellation(client):
    """An HTTP 200 is not enough: the answer must be the SSE stream."""
    answer = Answer([b"{}"], content_type="application/json")
    with pytest.raises(client.ProtocolError):
        await measure(client, answer)


async def test_the_answer_is_closed_when_the_client_fails(client):
    """The answer of the gateway is closed when the proof refuses it."""
    answer = Answer([b"{}"], content_type="application/json")
    with pytest.raises(client.ProtocolError):
        await measure(client, answer)
    assert answer.stream.closed is True


async def test_the_answer_is_closed_when_the_task_is_cancelled(client):
    """The answer of the gateway is closed when the proof is cancelled."""
    gate = anyio.Event()
    answer = Answer([(b'data: {"n": 1}\n', gate)])

    async def call() -> None:
        async with httpx.AsyncClient(transport=answer.transport()) as http:
            await client.run(URL, "dec-u1", "sess-u1", "mid", client=http)

    async with anyio.create_task_group() as group:
        group.start_soon(call)
        with anyio.fail_after(5):
            await answer.stream.waiting_piece.wait()
        group.cancel_scope.cancel()
    assert answer.stream.closed is True


async def test_an_unknown_mode_is_refused(client):
    """A mode that is not a proof of anything is not run."""
    answer = Answer([b'data: {"n": 1}\n\n'])
    with pytest.raises(client.ProtocolError):
        await measure(client, answer, mode="later")


async def test_the_early_client_leaves_before_the_first_event(client):
    """The early client does not read the answer and goes away."""
    answer = Answer([b'data: {"n": 1}\n\n'])
    result = await measure(client, answer, mode="early")
    assert result["sse_events"] == 0
    assert result["cancelled"] is True
    assert result["closed_before_the_first_event"] is True
    assert result["closed_after_the_first_event"] is False
    assert result["bytes_received"] == 0
    # The answer was closed without a byte of the stream read.
    assert answer.stream.delivered == 0
    assert answer.stream.closed is True


async def test_the_early_client_waits_for_the_answer_of_the_gateway(client):
    """The early client does not go away before the gateway answered.

    A client that closes the connection before the gateway answered
    cancels nothing: the request was never dispatched.
    """
    gate = anyio.Event()
    answer = Answer([b'data: {"n": 1}\n\n'], gate=gate)
    result: dict = {}

    async def call() -> None:
        async with httpx.AsyncClient(transport=answer.transport()) as http:
            result.update(await client.run(URL, "dec-u1", "sess-u1", "early", client=http))

    async with anyio.create_task_group() as group:
        group.start_soon(call)
        with anyio.fail_after(5):
            await answer.asked.wait()
        # The gateway has not answered yet: the client is still waiting for
        # the answer and it did not go away.
        assert not result
        gate.set()
    assert result["cancelled"] is True
    assert result["sse_events"] == 0


def test_a_protocol_error_gives_a_failed_exit_code(client):
    """A broken answer is a failed run, not a successful cancellation."""
    code = client.main(["http://127.0.0.1:1/v1/chat/completions", "dec-u1", "sess-u1", "later"])
    assert code != 0
