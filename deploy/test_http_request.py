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


if __name__ == "__main__":
    unittest.main()
