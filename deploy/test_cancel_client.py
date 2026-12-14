"""The client of the cancellation proof measures the stream (issue #181).

The client reads the answer of the gateway with the parser of the standard
library, so a frame of the stream that arrives in pieces is still one frame
and one event. These tests answer with a fake gateway that sends the answer
piece by piece and check what the client measured: the client may only call
the cancellation a cancellation after the first event of the stream has
really arrived.
"""

import importlib.util
import os
import socket
import threading
import time
import unittest

CLIENT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "bifrost-bench", "cancel-client.py")
HEAD = (
    b"HTTP/1.1 200 OK\r\n"
    b"Content-Type: text/event-stream\r\n"
    b"Transfer-Encoding: chunked\r\n"
    b"\r\n"
)
PLAIN_HEAD = b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"


def load_client():
    """The client of the cancellation, loaded from its own file."""
    spec = importlib.util.spec_from_file_location("cancel_client", CLIENT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def chunk(piece):
    """A piece of the body in the framing of a chunked answer."""
    return ("%x\r\n" % len(piece)).encode() + piece + b"\r\n"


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
        self.request = b""
        self.request_received = threading.Event()
        self.watching = threading.Event()
        self.closed = threading.Event()
        self.finished = threading.Event()
        self._listener = socket.socket()
        self._listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._listener.bind(("127.0.0.1", 0))
        self._listener.listen(1)
        self._listener.settimeout(0.1)
        self.port = self._listener.getsockname()[1]
        self._stopped = threading.Event()
        self._thread = threading.Thread(target=self._serve, daemon=True)
        self._thread.start()

    def url(self):
        """The address of the fake gateway."""
        return "http://127.0.0.1:%d/v1/chat/completions" % self.port

    def _serve(self):
        connection = None
        while connection is None and not self._stopped.is_set():
            try:
                connection, _ = self._listener.accept()
            except socket.timeout:
                continue
            except OSError:
                return
        if connection is None:
            self.finished.set()
            return
        try:
            while b"\r\n\r\n" not in self.request:
                piece = connection.recv(4096)
                if not piece:
                    return
                self.request += piece
            self.request_received.set()
            for action, value in self.steps:
                if action == "send":
                    connection.sendall(value)
                elif action == "wait":
                    if not value.wait(10):
                        raise AssertionError("the test did not release the gateway")
                else:
                    self._watch(connection, value)
        except OSError:
            pass
        finally:
            try:
                connection.close()
            except OSError:
                pass
            try:
                self._listener.close()
            except OSError:
                pass
            self.finished.set()

    def join(self, timeout=10):
        """Wait for the server to finish and fail if it is still running."""
        deadline = time.monotonic() + timeout
        if not self.finished.wait(max(0.0, deadline - time.monotonic())):
            raise AssertionError("the fake gateway did not finish within %ss" % timeout)
        self._thread.join(max(0.0, deadline - time.monotonic()))
        if self._thread.is_alive():
            raise AssertionError("the fake gateway thread is still running")
        if not self.request_received.is_set():
            raise AssertionError("the fake gateway did not receive the request")

    def stop(self, timeout=10):
        """Stop a gateway that the client never connected to."""
        self._stopped.set()
        deadline = time.monotonic() + timeout
        try:
            self._listener.close()
        finally:
            self._thread.join(max(0.0, deadline - time.monotonic()))
        if self._thread.is_alive():
            raise AssertionError("the fake gateway thread is still running")

    def _watch(self, connection, seconds):
        """Wait on the connection and report whether the caller closed it."""
        self.watching.set()
        connection.settimeout(seconds)
        try:
            piece = connection.recv(1)
        except socket.timeout:
            return
        except OSError:
            self.closed_early = True
            self.closed.set()
            return
        if not piece:
            self.closed_early = True
            self.closed.set()


class CancelClientTest(unittest.TestCase):
    """The client measures the events of the stream it has really received."""

    def setUp(self):
        self.client = load_client()
        self.head_deadline = self.client.HEAD_DEADLINE
        self.addCleanup(setattr, self.client, "HEAD_DEADLINE", self.head_deadline)

    def measure(self, steps, mode="mid"):
        """The measurement of the client against a fake gateway."""
        gateway = FakeGateway(steps)
        try:
            result = self.client.run(gateway.url(), "dec-u1", "sess-u1", mode)
        finally:
            gateway.join()
        return result, gateway

    def measure_gated(self, steps, release, mode="mid", before_release=None):
        """Run the client while the test controls a server-side barrier."""
        gateway = FakeGateway(steps)
        result = {}
        error = []

        def run_client():
            try:
                result.update(self.client.run(gateway.url(), "dec-u1", "sess-u1", mode))
            except Exception as exc:  # noqa: BLE001 - the test reports it
                error.append(exc)

        client = threading.Thread(target=run_client)
        client.daemon = True
        client.start()
        try:
            self.assertTrue(gateway.request_received.wait(5), "the gateway received no request")
            if before_release is not None:
                before_release(client)
            release.set()
            client.join(5)
            self.assertFalse(client.is_alive(), "the client did not finish")
            if error:
                raise error[0]
        finally:
            release.set()
            client.join(5)
            gateway.join()
        return result, gateway

    def test_a_frame_over_several_http_chunks_is_one_event(self):
        """The frame of the stream is split over two chunks of the answer."""
        frame = b'data: {"choices": []}\n\n'
        steps = [
            ("send", HEAD + chunk(frame[:8])),
            ("send", chunk(frame[8:])),
        ]
        result, _ = self.measure(steps)
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["cancelled"])
        self.assertTrue(result["closed_after_the_first_event"])
        self.assertEqual(200, result["status"])

    def test_a_frame_over_several_reads_of_the_socket_is_one_event(self):
        """The frame of the stream arrives in two reads of the socket."""
        frame = b'data: {"choices": []}\n\n'
        steps = [
            ("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(frame)).encode()),
            ("send", frame[:9]),
            ("send", frame[9:]),
        ]
        result, _ = self.measure(steps)
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["closed_after_the_first_event"])

    def test_several_frames_in_one_read_are_several_events(self):
        """One read of the socket carries two frames of the stream."""
        first = b'data: {"n": 1}\n\n'
        second = b'data: {"n": 2}\n\n'
        steps = [("send", HEAD + chunk(first + second))]
        result, _ = self.measure(steps)
        self.assertEqual(2, result["sse_events"])
        self.assertTrue(result["cancelled"])

    def test_the_separator_of_a_frame_may_be_split(self):
        """The empty line that ends a frame arrives in two pieces."""
        body = b'data: {"n": 1}\n\n'
        steps = [
            ("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(body)).encode()),
            ("send", body[:-2]),
            ("send", body[-2:-1]),
            ("send", body[-1:]),
        ]
        result, _ = self.measure(steps)
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["closed_after_the_first_event"])

    def test_the_client_waits_for_the_whole_first_frame(self):
        """The client does not call it a cancellation before the first event.

        The fake gateway sends half of the first frame and then watches the
        connection: a client that went away before the frame was complete
        would close the connection and the watch would see it.
        """
        frame = b'data: {"choices": []}\n\n'
        release = threading.Event()
        steps = [
            ("send", HEAD + chunk(frame[:12])),
            ("wait", release),
            ("send", chunk(frame[12:])),
        ]
        result, gateway = self.measure_gated(steps, release)
        self.assertFalse(gateway.closed_early)
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["cancelled"])
        self.assertTrue(result["closed_after_the_first_event"])

    def test_a_stream_without_an_event_is_not_a_cancellation(self):
        """The marker of the end of the stream is not an event."""
        steps = [("send", HEAD + chunk(b"data: [DONE]\n\n"))]
        with self.assertRaises(self.client.ProtocolError):
            self.measure(steps)

    def test_an_answer_without_a_chunked_encoding_is_read(self):
        """The answer of the gateway may come with a length and not in chunks."""
        body = b'data: {"n": 1}\n\n'
        steps = [("send", PLAIN_HEAD + ("Content-Length: %d\r\n\r\n" % len(body)).encode() + body)]
        result, _ = self.measure(steps)
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["closed_after_the_first_event"])

    def test_a_broken_chunked_answer_is_not_a_cancellation(self):
        """The framing of the answer is broken: the proof did not hold."""
        steps = [("send", HEAD + b"not-a-size\r\n")]
        with self.assertRaises(self.client.ProtocolError):
            self.measure(steps)

    def test_a_failed_status_is_not_a_cancellation(self):
        """The gateway refused the request: there was no stream to leave."""
        steps = [("send", b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")]
        with self.assertRaises(self.client.ProtocolError):
            self.measure(steps)

    def test_an_unknown_mode_is_refused(self):
        """A mode that is not a proof of anything is not run."""
        gateway = FakeGateway([("send", HEAD)])
        try:
            with self.assertRaises(self.client.ProtocolError):
                self.client.run(gateway.url(), "dec-u1", "sess-u1", "later")
        finally:
            gateway.stop()

    def test_the_early_client_leaves_before_the_first_event(self):
        """The early client does not read the answer and goes away."""
        gateway = FakeGateway([("send", HEAD + chunk(b'data: {"n": 1}\n\n')), ("watch", 10)])
        try:
            result = self.client.run(gateway.url(), "dec-u1", "sess-u1", "early")
            self.assertTrue(gateway.watching.wait(5), "the gateway did not observe the connection")
            self.assertTrue(gateway.closed.wait(5), "the gateway did not observe the close")
        finally:
            gateway.join()
        self.assertEqual(0, result["sse_events"])
        self.assertTrue(result["cancelled"])
        self.assertTrue(result["closed_before_the_first_event"])
        self.assertFalse(result["closed_after_the_first_event"])
        self.assertEqual(0, result["bytes_received"])
        self.assertTrue(gateway.closed_early)

    def test_the_early_client_waits_for_the_answer_of_the_gateway(self):
        """The early client does not go away before the gateway answered.

        A client that closes the connection before the gateway answered
        cancels nothing: the request was never dispatched. The fake gateway
        watches the connection, so the test sees a client that went away too
        early.
        """
        release = threading.Event()
        gateway = FakeGateway([("wait", release), ("send", HEAD + chunk(b'data: {"n": 1}\n\n'))])
        result = {}

        def run_client():
            result.update(self.client.run(gateway.url(), "dec-u1", "sess-u1", "early"))

        client = threading.Thread(target=run_client)
        client.daemon = True
        client.start()
        try:
            self.assertTrue(gateway.request_received.wait(5))
            self.assertTrue(client.is_alive(), "the client left before the gateway answered")
        finally:
            release.set()
            client.join(5)
            gateway.join()
        self.assertFalse(client.is_alive())
        self.assertFalse(gateway.closed_early)
        self.assertEqual(0, result["sse_events"])
        self.assertTrue(result["cancelled"])

    def test_the_early_client_refuses_an_answer_that_is_not_a_stream(self):
        """The gateway refused the request: there was no stream to leave."""
        gateway = FakeGateway([("send", b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")])
        try:
            with self.assertRaises(self.client.ProtocolError):
                self.client.run(gateway.url(), "dec-u1", "sess-u1", "early")
        finally:
            gateway.join()

    def test_the_early_client_gives_up_on_a_silent_gateway(self):
        """A gateway that says nothing is not a cancellation.

        The client waits for the answer of the gateway for a bounded time
        and goes away. It does not read a byte of an answer that never came,
        and it does not wait forever either.
        """
        self.client.HEAD_DEADLINE = 0.3
        release = threading.Event()
        gateway = FakeGateway([("wait", release)])
        result = {}
        errors = []

        def run_client():
            try:
                result.update(self.client.run(gateway.url(), "dec-u1", "sess-u1", "early"))
            except Exception as error:  # noqa: BLE001 - the test reports the public error
                errors.append(error)

        client = threading.Thread(target=run_client)
        client.daemon = True
        client.start()
        try:
            self.assertTrue(gateway.request_received.wait(5))
            client.join(5)
            self.assertFalse(client.is_alive(), "the client outlasted its head deadline")
        finally:
            release.set()
            client.join(5)
            gateway.join()
        self.assertTrue(errors and isinstance(errors[0], self.client.ProtocolError), errors)
        self.assertEqual({}, result, "a silent gateway was reported as a cancellation")

    def test_a_successful_non_stream_answer_is_not_a_cancellation(self):
        """An HTTP 200 is not enough: the answer must be the SSE stream."""
        gateway = FakeGateway([("send", b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")])
        try:
            with self.assertRaises(self.client.ProtocolError):
                self.client.run(gateway.url(), "dec-u1", "sess-u1", "early")
        finally:
            gateway.join()

    def test_mid_requires_a_complete_first_event(self):
        """The connection is not closed by the client before a full event."""
        release = threading.Event()
        gateway = FakeGateway([("send", HEAD + chunk(b'data: {"n": 1}\n\n')), ("watch", 10), ("wait", release)])
        result = {}

        def run_client():
            result.update(self.client.run(gateway.url(), "dec-u1", "sess-u1", "mid"))

        client = threading.Thread(target=run_client)
        client.daemon = True
        client.start()
        try:
            self.assertTrue(gateway.request_received.wait(5))
            self.assertTrue(gateway.watching.wait(5), "the gateway did not start watching")
            self.assertTrue(gateway.closed.wait(5), "the client did not close after the event")
            client.join(5)
            self.assertFalse(client.is_alive(), "the client did not finish")
        finally:
            release.set()
            client.join(5)
            gateway.join()
        self.assertEqual(1, result["sse_events"])
        self.assertTrue(result["closed_after_the_first_event"])

    def test_a_protocol_error_gives_a_failed_exit_code(self):
        """A broken answer is a failed run, not a successful cancellation."""
        gateway = FakeGateway([("send", b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n")])
        try:
            code = self.client.main([gateway.url(), "dec-u1", "sess-u1", "mid"])
        finally:
            gateway.join()
        self.assertNotEqual(0, code)


if __name__ == "__main__":
    unittest.main()
