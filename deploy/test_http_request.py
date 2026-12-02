"""The HTTP request of the harness, and the secret it carries.

The controller's bearer token and the proxy's master key give access to the
routing API and to the usage ingestion. A process listing shows the arguments
of every process of the machine, so a token in the arguments of curl is a
token in the open. The request therefore goes through a helper that reads the
token from the environment.

These tests drive the helper against a stub server and look at the machine:
while the request is in flight, no process may hold the token in its
arguments.
"""
import http.server
import os
import socket
import subprocess
import tempfile
import threading
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "http-request.py")
MATRIX = os.path.join(REPO, "deploy", "mcode", "acceptance-matrix.sh")
LAUNCHER = os.path.join(REPO, "deploy", "mcode", "run-mcode-route.sh")

TOKEN = "controller-token-that-must-stay-secret"


class StubServer(http.server.BaseHTTPRequestHandler):
    """Answers with one body, after a delay the test can wait for."""

    body = b"{}"
    delay = 0
    requests = []
    received = threading.Event()

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        payload = self.rfile.read(length)
        StubServer.requests.append((dict(self.headers), payload))
        StubServer.received.set()
        if StubServer.delay:
            time.sleep(StubServer.delay)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(StubServer.body)))
        self.end_headers()
        self.wfile.write(StubServer.body)

    def do_GET(self):
        self.do_POST()

    def log_message(self, *args):
        pass


class RequestTest(unittest.TestCase):
    """The request of the helper."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.body_file = os.path.join(self.directory.name, "body.json")
        self.status_file = os.path.join(self.directory.name, "status")
        with open(self.body_file, "w", encoding="utf-8") as handle:
            handle.write('{"session_id":"one"}')
        StubServer.body = b"{}"
        StubServer.delay = 0
        StubServer.requests = []
        StubServer.received = threading.Event()
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubServer)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def run_helper(self, *arguments, environment=None):
        merged = dict(os.environ)
        merged["QUOTA_ROUTER_AUTH__TOKEN"] = TOKEN
        if environment:
            merged.update(environment)
        return subprocess.run(
            [HELPER] + list(arguments),
            capture_output=True,
            text=True,
            timeout=60,
            env=merged,
        )

    def test_the_request_carries_the_token(self):
        run = self.run_helper(
            "--url", self.address + "/v1/route",
            "--method", "POST",
            "--data-file", self.body_file,
            "--header", "Content-Type: application/json",
            "--token-env", "QUOTA_ROUTER_AUTH__TOKEN",
            "--body-out", self.body_file + ".out",
            "--status-out", self.status_file,
        )
        self.assertEqual(run.returncode, 0, run.stderr)
        headers, body = StubServer.requests[-1]
        self.assertEqual(headers.get("Authorization"), "Bearer " + TOKEN)
        self.assertEqual(body, b'{"session_id":"one"}')
        with open(self.status_file, encoding="utf-8") as handle:
            self.assertEqual(handle.read().strip(), "200")

    def test_a_server_that_cannot_be_reached_is_a_refusal(self):
        run = self.run_helper(
            "--url", "http://127.0.0.1:1/v1/route",
            "--token-env", "QUOTA_ROUTER_AUTH__TOKEN",
        )
        self.assertEqual(run.returncode, 4)
        self.assertNotIn(TOKEN, run.stderr)
        self.assertNotIn(TOKEN, run.stdout)

    def test_a_token_that_is_not_there_is_refused(self):
        run = self.run_helper(
            "--url", self.address + "/v1/route",
            "--token-env", "A_VARIABLE_THAT_IS_NOT_SET",
        )
        self.assertEqual(run.returncode, 2)
        self.assertNotIn(TOKEN, run.stderr)

    def test_the_token_is_in_no_process_arguments(self):
        # The request is in flight while the machine is looked at: a token in
        # the arguments of the helper, of curl or of anything else would show
        # up here.
        StubServer.delay = 5
        process = subprocess.Popen(
            [
                HELPER,
                "--url", self.address + "/v1/route",
                "--method", "POST",
                "--data-file", self.body_file,
                "--token-env", "QUOTA_ROUTER_AUTH__TOKEN",
                "--body-out", self.body_file + ".out",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=dict(os.environ, QUOTA_ROUTER_AUTH__TOKEN=TOKEN),
        )
        self.addCleanup(process.kill)
        self.assertTrue(
            StubServer.received.wait(30), "the helper never asked the server"
        )
        holders = [path for path in self.arguments_holding(TOKEN)]
        self.assertEqual(holders, [], "the token is in the arguments of %s" % holders)
        process.communicate(timeout=30)

    def arguments_holding(self, needle):
        """The processes whose arguments hold the text."""
        found = []
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/cmdline" % entry, "rb") as handle:
                    arguments = handle.read()
            except OSError:
                continue
            if needle.encode("utf-8") in arguments:
                found.append("/proc/%s/cmdline" % entry)
        return found


class UrlSafetyTest(unittest.TestCase):
    """The url of the helper may not carry a secret.

    The url is in the arguments of the helper, so a process listing shows it,
    and the messages of the helper end up in the diagnostics of a run. A url
    that names a user name, a password or a secret in its query is refused,
    and the messages name the server and not the url.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)

    def run_helper(self, url, *arguments):
        return subprocess.run(
            [HELPER, "--url", url] + list(arguments),
            capture_output=True,
            text=True,
            timeout=60,
        )

    def test_a_url_with_a_user_name_is_refused(self):
        run = self.run_helper("http://operator:the-password@127.0.0.1:9/v1/route")
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertNotIn("operator", run.stderr)
        self.assertNotIn("the-password", run.stderr)

    def test_a_url_with_a_query_is_refused(self):
        run = self.run_helper("http://127.0.0.1:9/v1/route?token=the-secret")
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertNotIn("the-secret", run.stderr)
        self.assertNotIn("token", run.stderr)

    def test_a_url_with_a_fragment_is_refused(self):
        run = self.run_helper("http://127.0.0.1:9/v1/route#the-secret")
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertNotIn("the-secret", run.stderr)

    def test_a_failure_names_the_server_and_not_the_url(self):
        # The server cannot be reached, so the helper says where it tried.
        # The path of the url stays out of the message.
        run = self.run_helper("http://127.0.0.1:9/the-path-of-the-url")
        self.assertEqual(run.returncode, 4)
        self.assertIn("127.0.0.1:9", run.stderr)
        self.assertNotIn("/the-path-of-the-url", run.stderr)
        self.assertNotIn("the-path-of-the-url", run.stderr)


class ScriptContractTest(unittest.TestCase):
    """The scripts of the harness never put a secret into an argument."""

    def test_no_script_passes_a_token_to_a_process(self):
        for script in (MATRIX, LAUNCHER):
            with open(script, encoding="utf-8") as handle:
                text = handle.read()
            with self.subTest(script=os.path.basename(script)):
                self.assertNotIn("Bearer $QUOTA_ROUTER_AUTH__TOKEN", text)
                self.assertNotIn("Bearer $LITELLM_MASTER_KEY", text)
                self.assertNotIn("-H \"Authorization", text)


def raw_server(behaviour):
    """A server that writes the answer itself, byte by byte.

    The stub above answers with a whole body at once, so it cannot show what
    happens to a server that dribbles its answer out or never finishes it.
    """
    listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    listener.bind(("127.0.0.1", 0))
    listener.listen(5)
    port = listener.getsockname()[1]

    def serve():
        try:
            connection, _ = listener.accept()
            with connection:
                connection.recv(4096)
                behaviour(connection)
        except OSError:
            # The client gave up and closed the connection: that is the end of
            # this answer.
            pass

    threading.Thread(target=serve, daemon=True).start()
    return port, listener


def dribbling_answer(connection):
    """An answer that arrives faster than the socket timeout, but never ends."""
    connection.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 100000\r\n\r\n")
    while True:
        try:
            connection.sendall(b"x")
        except OSError:
            return
        time.sleep(0.05)


def endless_answer(connection):
    """An answer that never ends."""
    connection.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 100000000\r\n\r\n")
    while True:
        try:
            connection.sendall(b"x" * 4096)
        except OSError:
            return


def big_answer(connection):
    """An answer of five kilobytes."""
    connection.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 5000\r\n\r\n")
    try:
        connection.sendall(b"x" * 5000)
    except OSError:
        pass


class DeadlineTest(unittest.TestCase):
    """The helper is bounded by one deadline and by the size of the answer."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)

    def run_helper(self, url, *arguments):
        return subprocess.run(
            [HELPER, "--url", url] + list(arguments),
            capture_output=True,
            text=True,
            timeout=60,
        )

    def test_an_answer_that_dribbles_out_does_not_hold_the_caller(self):
        # The socket timeout bounds one read, so a server that sends a byte
        # faster than the timeout keeps the caller waiting for as long as it
        # likes. The deadline is what ends it.
        port, listener = raw_server(dribbling_answer)
        self.addCleanup(listener.close)
        started = time.monotonic()
        run = self.run_helper(
            "http://127.0.0.1:%d/v1/status" % port,
            "--connect-timeout", "1", "--timeout", "1",
        )
        elapsed = time.monotonic() - started
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertLess(elapsed, 15, "the helper held the caller for %.1fs" % elapsed)
        self.assertGreater(elapsed, 1.0, "the helper gave up before its deadline")

    def test_an_answer_that_never_ends_is_stopped(self):
        port, listener = raw_server(endless_answer)
        self.addCleanup(listener.close)
        started = time.monotonic()
        run = self.run_helper(
            "http://127.0.0.1:%d/v1/status" % port,
            "--connect-timeout", "1", "--timeout", "30", "--max-body", "100000",
        )
        elapsed = time.monotonic() - started
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertIn("larger than", run.stderr)
        self.assertLess(elapsed, 15, "the helper held the caller for %.1fs" % elapsed)

    def test_an_answer_that_is_too_large_is_refused(self):
        port, listener = raw_server(big_answer)
        self.addCleanup(listener.close)
        run = self.run_helper(
            "http://127.0.0.1:%d/v1/status" % port,
            "--connect-timeout", "2", "--timeout", "5", "--max-body", "1000",
        )
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertIn("larger than", run.stderr)

    def test_an_ordinary_answer_comes_in_time(self):
        server = http.server.HTTPServer(("127.0.0.1", 0), StubServer)
        self.addCleanup(server.server_close)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        url = "http://127.0.0.1:%d/v1/status" % server.server_port
        run = self.run_helper(url, "--connect-timeout", "2", "--timeout", "5")
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(run.stdout, "{}")


if __name__ == "__main__":
    unittest.main()
