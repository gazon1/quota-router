"""The launcher of the MCode route (issue #122).

The launcher is the contract between the controller and MCode: it takes one
route from the controller, hands MCode the alias that route names and refuses
to run on an answer it cannot use. These tests drive the real script against
a stub controller.
"""
import http.server
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
LAUNCHER = os.path.join(REPO, "deploy", "mcode", "run-mcode-route.sh")

# A decision the controller would answer with.
GOOD_DECISION = {
    "decision": {
        "selected_alias": "fast",
        "decision_id": "5e0224dc5a8fa62cb6e82aaf",
    }
}


def running(pid):
    """Whether the process runs. A dead child is a zombie until it is reaped."""
    try:
        with open("/proc/%d/stat" % pid, encoding="utf-8") as handle:
            fields = handle.read().rsplit(") ", 1)[-1].split()
    except OSError:
        return False
    return fields[0] != "Z"


class StubController(http.server.BaseHTTPRequestHandler):
    """Answers every route request with one body."""

    body = b"{}"
    requests = []

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        StubController.requests.append(self.rfile.read(length))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(self.body)))
        self.end_headers()
        self.wfile.write(self.body)

    def log_message(self, *args):
        pass


class LauncherTest(unittest.TestCase):
    """The launcher refuses an answer it cannot use, and uses one it can."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        # A fake MCode that keeps the config the launcher wrote, so the test
        # can look at it.
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.mcode = os.path.join(self.directory.name, "mcode")
        self.mcode_args = os.path.join(self.directory.name, "mcode-args")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "for argument in \"$@\"; do echo \"$argument\"; done >\"$FAKE_MCODE_ARGS\"\n"
                "while [ $# -gt 0 ]; do\n"
                "\tcase \"$1\" in\n"
                "\t--config) cp \"$2\" \"$FAKE_MCODE_CONFIG\"; shift 2 ;;\n"
                "\t*) shift ;;\n"
                "\tesac\n"
                "done\n"
                "echo PONG\n"
            )
        os.chmod(self.mcode, 0o755)
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def run_launcher(self, body, arguments=None):
        """Run the launcher against the stub, with one answer."""
        if arguments is None:
            arguments = ["--cwd", self.directory.name, "--max-steps", "1", "PONG"]
        StubController.body = body
        StubController.requests = []
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            "FAKE_MCODE_ARGS": self.mcode_args,
        })
        return subprocess.run(
            [LAUNCHER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )

    def mcode_arguments(self):
        """The arguments the launcher handed to MCode."""
        with open(self.mcode_args, encoding="utf-8") as handle:
            return handle.read().splitlines()

    def controller_session(self):
        """The session id the launcher sent to the controller."""
        body = json.loads(StubController.requests[-1].decode("utf-8"))
        return body["session_id"]

    def answer(self, **overrides):
        body = json.loads(json.dumps(GOOD_DECISION))
        body["decision"].update(overrides)
        return json.dumps(body).encode("utf-8")

    def test_a_usable_decision_runs_mcode_with_that_alias(self):
        run = self.run_launcher(self.answer())
        self.assertEqual(run.returncode, 0, run.stderr)
        with open(self.config, encoding="utf-8") as handle:
            config = handle.read()
        self.assertIn('defaultModel: "custom_provider:litellm/fast"', config)
        self.assertIn("x-quota-router-decision-id", config)
        self.assertIn("5e0224dc5a8fa62cb6e82aaf", config)

    def test_the_config_claims_no_limit_nobody_measured(self):
        # The catalogue holds the verified limits; the launcher has no
        # verified number, so it declares none.
        run = self.run_launcher(self.answer())
        self.assertEqual(run.returncode, 0, run.stderr)
        with open(self.config, encoding="utf-8") as handle:
            config = handle.read()
        self.assertNotIn("limit:", config)
        self.assertNotIn("256000", config)

    def test_an_answer_that_is_not_a_decision_is_refused(self):
        answers = {
            "not json": b"not a decision",
            "no decision": b"{}",
            "no alias": self.answer(selected_alias=""),
            "alias of the wrong type": self.answer(selected_alias=42),
            "alias with a space": self.answer(selected_alias="two words"),
            "no decision id": self.answer(decision_id=""),
            "decision id of the wrong type": self.answer(decision_id=42),
            "decision id of the wrong shape": self.answer(decision_id="none"),
        }
        for name, body in answers.items():
            with self.subTest(answer=name):
                run = self.run_launcher(body)
                self.assertEqual(run.returncode, 5, "%s: %s" % (name, run.stderr))
                self.assertFalse(os.path.exists(self.config), "%s: MCode was started" % name)


class SessionIdentityTest(unittest.TestCase):
    """One session id for both sides of a run (issue #122, review finding 1).

    The controller keys its session affinity by a session id, so the id the
    controller sees and the session MCode resumes have to be one id. Otherwise
    the route is pinned to something the run never resumes.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.mcode_args = os.path.join(self.directory.name, "mcode-args")
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "for argument in \"$@\"; do echo \"$argument\"; done >\"$FAKE_MCODE_ARGS\"\n"
                "while [ $# -gt 0 ]; do\n"
                "\tcase \"$1\" in\n"
                "\t--config) cp \"$2\" \"$FAKE_MCODE_CONFIG\"; shift 2 ;;\n"
                "\t*) shift ;;\n"
                "\tesac\n"
                "done\n"
                "echo PONG\n"
            )
        os.chmod(self.mcode, 0o755)
        StubController.body = json.dumps(GOOD_DECISION).encode("utf-8")
        StubController.requests = []
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def run_launcher(self, arguments):
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            "FAKE_MCODE_ARGS": self.mcode_args,
        })
        return subprocess.run(
            [LAUNCHER] + list(arguments),
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )

    def mcode_arguments(self):
        with open(self.mcode_args, encoding="utf-8") as handle:
            return handle.read().splitlines()

    def controller_session(self):
        body = json.loads(StubController.requests[-1].decode("utf-8"))
        return body["session_id"]

    def test_a_named_session_is_the_controller_session_and_the_mcode_session(self):
        run = self.run_launcher([
            "--session", "mvs_abc123", "--cwd", self.directory.name, "PONG",
        ])
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(self.controller_session(), "mvs_abc123")
        arguments = self.mcode_arguments()
        self.assertIn("--session", arguments)
        self.assertEqual(arguments[arguments.index("--session") + 1], "mvs_abc123")
        self.assertIn("scope=affinity", run.stdout)

    def test_a_run_without_a_session_claims_no_affinity(self):
        run = self.run_launcher(["--cwd", self.directory.name, "PONG"])
        self.assertEqual(run.returncode, 0, run.stderr)
        session = self.controller_session()
        self.assertTrue(session, "the controller got no session id")
        self.assertNotIn("--session", self.mcode_arguments())
        self.assertIn("scope=invocation", run.stdout)

    def test_a_session_the_caller_gives_to_mcode_is_the_run_identity(self):
        # The caller passes --session to MCode itself, after the separator.
        # The launcher adopts it, so the two sides still share one id.
        run = self.run_launcher([
            "--cwd", self.directory.name, "--", "--session", "mvs_xyz789", "PONG",
        ])
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(self.controller_session(), "mvs_xyz789")
        arguments = self.mcode_arguments()
        self.assertEqual(
            [argument for argument in arguments if argument == "--session"], ["--session"]
        )
        self.assertIn("scope=affinity", run.stdout)

    def test_two_different_sessions_are_refused(self):
        run = self.run_launcher([
            "--session", "mvs_one", "--cwd", self.directory.name,
            "--", "--session", "mvs_two", "PONG",
        ])
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertFalse(os.path.exists(self.config), "MCode was started")

    def test_two_different_sessions_among_the_mcode_arguments_are_refused(self):
        # Every argument is scanned, not only the first --session: a run must
        # not start with an identity nobody can name.
        run = self.run_launcher([
            "--cwd", self.directory.name,
            "--", "--session", "mvs_one", "--session", "mvs_two", "PONG",
        ])
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertFalse(os.path.exists(self.config), "MCode was started")

    def test_the_same_session_twice_is_refused(self):
        # MCode would see the flag twice, and how a CLI reads a repeated flag
        # is not the launcher's to rely on: one session, one flag.
        run = self.run_launcher([
            "--cwd", self.directory.name,
            "--", "--session", "mvs_same", "--session", "mvs_same", "PONG",
        ])
        self.assertEqual(run.returncode, 2, run.stderr)
        self.assertFalse(os.path.exists(self.config), "MCode was started")

    def test_a_session_without_a_value_is_refused(self):
        for name, arguments in (
            ("no value", ["--cwd", self.directory.name, "--", "--session"]),
            ("empty value", ["--cwd", self.directory.name, "--", "--session", ""]),
        ):
            with self.subTest(case=name):
                run = self.run_launcher(arguments)
                self.assertEqual(run.returncode, 2, run.stderr)
                self.assertFalse(os.path.exists(self.config), "MCode was started")


class LeftoverGroupTest(unittest.TestCase):
    """What MCode leaves behind when it ends by itself.

    MCode starts tool calls of its own. A tool call that keeps running after
    MCode ended would stay behind with nobody to end it, while the launcher
    reports that the run is over. The group MCode led is what reaches it.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.child_file = os.path.join(self.directory.name, "mcode-child")
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                # A tool call that keeps running, and an MCode that ends at once.
                "sh -c 'sleep 300 & echo $! >\"$FAKE_MCODE_CHILD\"; exit 0'\n"
            )
        os.chmod(self.mcode, 0o755)
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def test_the_tool_call_of_an_ended_mcode_does_not_stay_behind(self):
        StubController.body = json.dumps(GOOD_DECISION).encode("utf-8")
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CHILD": self.child_file,
        })
        run = subprocess.run(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )
        self.assertEqual(run.returncode, 0, run.stderr)
        child = None
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if os.path.exists(self.child_file):
                with open(self.child_file, encoding="utf-8") as handle:
                    text = handle.read().strip()
                if text:
                    child = int(text)
                    break
            time.sleep(0.1)
        self.assertIsNotNone(child, "MCode never named the tool call it started")
        deadline = time.monotonic() + 10
        while running(child) and time.monotonic() < deadline:
            time.sleep(0.1)
        self.assertFalse(running(child), "the tool call outlived the run")


class SignalTest(unittest.TestCase):
    """A signal ends the run (review finding 1).

    The launcher's temporary files hold the decision and the configuration, so
    a run that goes on after the cleanup would work with files that are gone.
    A signal therefore stops the run, and the exit code says which signal it
    was: 130 for SIGINT, 143 for SIGTERM.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        # The temporary files of the launcher live here, so the test can see
        # that a signal leaves none of them behind.
        self.temporary = os.path.join(self.directory.name, "tmp")
        os.mkdir(self.temporary)
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "while [ $# -gt 0 ]; do\n"
                "\tcase \"$1\" in\n"
                "\t--config) cp \"$2\" \"$FAKE_MCODE_CONFIG\"; shift 2 ;;\n"
                "\t*) shift ;;\n"
                "\tesac\n"
                "done\n"
                "echo PONG\n"
            )
        os.chmod(self.mcode, 0o755)
        # A controller that accepts the connection and never answers, so the
        # launcher is waiting for the route request when the signal comes.
        listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        self.addCleanup(listener.close)
        self.address = "http://127.0.0.1:%d" % listener.getsockname()[1]
        # The launcher is in its route request once the controller has the
        # connection. The temporary files alone would say too little: they
        # appear before the launcher has even installed its signal handlers.
        self.connected = threading.Event()

        def accept_and_wait():
            try:
                connection, _ = listener.accept()
            except OSError:
                return
            self.connected.set()
            with connection:
                time.sleep(30)

        thread = threading.Thread(target=accept_and_wait, daemon=True)
        thread.start()

    def run_launcher(self):
        environment = dict(os.environ)
        environment.update({
            "TMPDIR": self.temporary,
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            # Long enough that the launcher is still waiting when the signal
            # arrives: the test measures the signal, not the timeout.
            "QUOTA_ROUTER_CONNECT_TIMEOUT": "5",
            "QUOTA_ROUTER_REQUEST_TIMEOUT": "60",
        })
        return subprocess.Popen(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

    def signal_the_launcher(self, number, name):
        process = self.run_launcher()
        # The launcher has to be in its route request before the signal
        # arrives, or the test would measure something else.
        self.assertTrue(
            self.connected.wait(30), "the launcher never asked the controller"
        )
        # The signal goes to the launcher alone: a child that also got it
        # would hide a launcher that waits for its child.
        process.send_signal(number)
        try:
            process.communicate(timeout=20)
        except subprocess.TimeoutExpired:
            process.kill()
            self.fail("the launcher did not stop after %s" % name)
        return process

    def test_an_interrupt_ends_the_run_with_130(self):
        process = self.signal_the_launcher(signal.SIGINT, "SIGINT")
        self.assertEqual(process.returncode, 130)
        self.assertEqual(os.listdir(self.temporary), [], "the temporary files are left behind")
        self.assertFalse(os.path.exists(self.config), "MCode was started")

    def test_a_termination_ends_the_run_with_143(self):
        process = self.signal_the_launcher(signal.SIGTERM, "SIGTERM")
        self.assertEqual(process.returncode, 143)
        self.assertEqual(os.listdir(self.temporary), [], "the temporary files are left behind")
        self.assertFalse(os.path.exists(self.config), "MCode was started")


class ConfigOnlyTest(unittest.TestCase):
    """The mode that writes a configuration without asking the controller.

    The alias is checked here exactly as it is in a full run: this mode never
    sees a decision, so an unchecked alias would be the one way into the file.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)

    def run_launcher(self, alias):
        environment = dict(os.environ)
        environment.update({
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
        })
        return subprocess.run(
            [LAUNCHER, "--config-only", alias],
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )

    def test_a_usable_alias_is_written(self):
        run = self.run_launcher("free-coding")
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertIn('defaultModel: "custom_provider:litellm/free-coding"', run.stdout)

    def test_an_unusable_alias_is_refused(self):
        for alias in ("", "two words", 'quo"te', "new\nline", "fast: value"):
            with self.subTest(alias=alias):
                run = self.run_launcher(alias)
                self.assertEqual(run.returncode, 2, run.stderr)
                self.assertEqual(run.stdout, "", "a configuration was written anyway")


class TimeoutTest(unittest.TestCase):
    """The route request is bounded (review finding 3).

    A controller that accepts the connection and never answers must not hold
    the operator's run forever, so the launcher gives up and says so.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write("#!/bin/sh\necho PONG\n")
        os.chmod(self.mcode, 0o755)

    def run_launcher(self, base_url, connect_timeout="2", request_timeout="3"):
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": base_url,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "QUOTA_ROUTER_CONNECT_TIMEOUT": connect_timeout,
            "QUOTA_ROUTER_REQUEST_TIMEOUT": request_timeout,
        })
        started = time.monotonic()
        run = subprocess.run(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )
        return run, time.monotonic() - started

    def test_a_controller_that_never_answers_is_given_up_on(self):
        # A server that accepts the connection and says nothing at all.
        listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        self.addCleanup(listener.close)

        def accept_and_wait():
            connection, _ = listener.accept()
            # The connection is held open and never answered.
            self.addCleanup(connection.close)
            time.sleep(30)

        thread = threading.Thread(target=accept_and_wait, daemon=True)
        thread.start()
        run, elapsed = self.run_launcher(
            "http://127.0.0.1:%d" % listener.getsockname()[1]
        )
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertIn("did not answer", run.stderr)
        self.assertLess(elapsed, 30, "the launcher waited for the answer")

    def test_a_controller_that_cannot_be_reached_is_given_up_on(self):
        # Nothing listens on port 1, so the connection is refused at once.
        run, elapsed = self.run_launcher("http://127.0.0.1:1")
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertLess(elapsed, 30, "the launcher waited for the answer")

    def test_a_controller_that_cannot_be_connected_to_is_given_up_on(self):
        # 192.0.2.1 is the address of the test net: it is never routed, so
        # the connection cannot be made. Where the host has no route to it at
        # all, the refusal comes sooner - the launcher must give up either
        # way, and give up quickly.
        run, elapsed = self.run_launcher(
            "http://192.0.2.1:8080", connect_timeout="1", request_timeout="3"
        )
        self.assertEqual(run.returncode, 4, run.stderr)
        self.assertLess(elapsed, 30, "the launcher waited for the answer")


class SignalDuringMCodeTest(unittest.TestCase):
    """A signal while MCode itself is running (review finding: pre-merge check 1).

    The other signal test measures the launcher while it waits for the
    controller. This one measures the run: MCode is up and working when the
    signal arrives, so the launcher has to stop MCode, leave nothing of it
    behind - neither the process nor the tool call it started - remove its
    temporary files and say which signal it was.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.temporary = os.path.join(self.directory.name, "tmp")
        os.mkdir(self.temporary)
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.pid_file = os.path.join(self.directory.name, "mcode.pid")
        self.child_pid_file = os.path.join(self.directory.name, "mcode-child.pid")
        # A fake MCode that works for a long time and starts a child of its
        # own, the way a tool call does.
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "sleep 120 &\n"
                "echo $! >\"$FAKE_MCODE_CHILD_PID\"\n"
                "echo $$ >\"$FAKE_MCODE_PID\"\n"
                "sleep 120\n"
            )
        os.chmod(self.mcode, 0o755)
        StubController.body = json.dumps(GOOD_DECISION).encode("utf-8")
        StubController.requests = []
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def wait_for(self, path, timeout=30):
        """Wait until a file exists and return its content."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if os.path.exists(path):
                with open(path, encoding="utf-8") as handle:
                    return handle.read().strip()
            time.sleep(0.05)
        self.fail("%s never appeared" % path)

    def wait_until_gone(self, pid, timeout=30):
        """Wait until a process is no longer there."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return
            except PermissionError:
                return
            time.sleep(0.05)
        self.fail("the process %d is still running" % pid)

    def test_a_termination_ends_the_mcode_run_and_leaves_nothing_behind(self):
        environment = dict(os.environ)
        environment.update({
            "TMPDIR": self.temporary,
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            "FAKE_MCODE_PID": self.pid_file,
            "FAKE_MCODE_CHILD_PID": self.child_pid_file,
        })
        process = subprocess.Popen(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        # The signal may only arrive once MCode is running, or the test would
        # measure the route request again.
        mcode_pid = int(self.wait_for(self.pid_file))
        child_pid = int(self.wait_for(self.child_pid_file))
        process.send_signal(signal.SIGTERM)
        try:
            process.communicate(timeout=30)
        except subprocess.TimeoutExpired:
            process.kill()
            self.fail("the launcher did not stop after SIGTERM")

        self.assertEqual(process.returncode, 143)
        self.assertEqual(os.listdir(self.temporary), [], "the temporary files are left behind")
        self.wait_until_gone(mcode_pid)
        self.wait_until_gone(child_pid)


class ChildGroupTest(unittest.TestCase):
    """The child of the launcher leads its own process group.

    A signal ends the run, and the run has to leave nothing behind: the
    child and the tool call it started. A shell's job control cannot be
    relied on for that - it needs a terminal, and dash refuses it without
    one - so the launcher gives the child its own process group itself.

    The child also has to take the default SIGINT: a shell ignores SIGINT
    in a background command, and a signal that is ignored cannot be
    forwarded to the child, so the run would keep going.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.temporary = os.path.join(self.directory.name, "tmp")
        os.mkdir(self.temporary)
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.pid_file = os.path.join(self.directory.name, "mcode.pid")
        self.interrupt_file = os.path.join(self.directory.name, "mcode.interrupt")
        # A fake MCode that reports the interrupt it got and then stops.
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "trap 'echo INT >\"$FAKE_MCODE_INTERRUPT\"; exit 130' INT\n"
                "echo $$ >\"$FAKE_MCODE_PID\"\n"
                "while true; do sleep 1; done\n"
            )
        os.chmod(self.mcode, 0o755)
        StubController.body = json.dumps(GOOD_DECISION).encode("utf-8")
        StubController.requests = []
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def start(self):
        environment = dict(os.environ)
        environment.update({
            "TMPDIR": self.temporary,
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            "FAKE_MCODE_PID": self.pid_file,
            "FAKE_MCODE_INTERRUPT": self.interrupt_file,
        })
        process = subprocess.Popen(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline and not os.path.exists(self.pid_file):
            time.sleep(0.05)
        self.assertTrue(os.path.exists(self.pid_file), "MCode never started")
        with open(self.pid_file, encoding="utf-8") as handle:
            pid = int(handle.read().strip())
        self.addCleanup(self.stop, process, pid)
        return process, pid

    def stop(self, process, pid):
        try:
            os.killpg(pid, signal.SIGKILL)
        except OSError:
            pass
        process.kill()
        process.communicate()

    def test_the_child_leads_its_own_process_group(self):
        _, pid = self.start()
        self.assertEqual(
            os.getpgid(pid), pid,
            "the child shares the launcher's process group, so nothing can "
            "stop the tool calls it started",
        )

    def test_an_interrupt_reaches_the_child(self):
        process, _ = self.start()
        process.send_signal(signal.SIGINT)
        try:
            process.communicate(timeout=30)
        except subprocess.TimeoutExpired:
            self.fail("the launcher did not stop after SIGINT")
        self.assertEqual(process.returncode, 130)
        self.assertTrue(
            os.path.exists(self.interrupt_file),
            "the child never got the interrupt the launcher got",
        )


class StubbornMCodeTest(unittest.TestCase):
    """A child that refuses the soft signal (review finding 2).

    MCode can be busy in a tool call that does not react to the signal. The
    launcher still has to end: the group gets a bounded grace, the kill that
    cannot be refused goes to the whole group, and the tool call MCode started
    goes with it.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.temporary = os.path.join(self.directory.name, "tmp")
        os.mkdir(self.temporary)
        self.config = os.path.join(self.directory.name, "config.yaml")
        self.pid_file = os.path.join(self.directory.name, "mcode.pid")
        self.child_pid_file = os.path.join(self.directory.name, "mcode-child.pid")
        # A fake MCode that ignores every signal and starts a child of its own,
        # the way a tool call does.
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write(
                "#!/bin/sh\n"
                "trap '' INT TERM\n"
                "sleep 120 &\n"
                "echo $! >\"$FAKE_MCODE_CHILD_PID\"\n"
                "echo $$ >\"$FAKE_MCODE_PID\"\n"
                "while true; do sleep 1; done\n"
            )
        os.chmod(self.mcode, 0o755)
        StubController.body = json.dumps(GOOD_DECISION).encode("utf-8")
        StubController.requests = []
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def wait_for(self, path, timeout=30):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if os.path.exists(path):
                with open(path, encoding="utf-8") as handle:
                    text = handle.read().strip()
                if text:
                    return text
            time.sleep(0.05)
        self.fail("%s never appeared" % path)

    def wait_until_gone(self, pid, timeout=30):
        """Wait until the process does not run any more."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if not running(pid):
                return
            time.sleep(0.05)
        self.fail("the process %d is still running" % pid)

    def test_a_child_that_ignores_the_signal_does_not_outlive_the_launcher(self):
        environment = dict(os.environ)
        environment.update({
            "TMPDIR": self.temporary,
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
            "FAKE_MCODE_PID": self.pid_file,
            "FAKE_MCODE_CHILD_PID": self.child_pid_file,
        })
        process = subprocess.Popen(
            [LAUNCHER, "--alias", "fast", "--cwd", self.directory.name, "PONG"],
            env=environment,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        mcode_pid = int(self.wait_for(self.pid_file))
        child_pid = int(self.wait_for(self.child_pid_file))
        started = time.monotonic()
        process.send_signal(signal.SIGINT)
        try:
            process.communicate(timeout=60)
        except subprocess.TimeoutExpired:
            process.kill()
            self.fail("the launcher did not stop after SIGINT")
        elapsed = time.monotonic() - started
        self.assertEqual(process.returncode, 130)
        self.assertLess(elapsed, 45, "the launcher waited too long to end")
        # The child that refused the signal is gone, and so is the tool call
        # it started: the whole group is ended, not only its leader.
        self.wait_until_gone(mcode_pid)
        self.wait_until_gone(child_pid)


class SecretInArgumentsTest(unittest.TestCase):
    """The controller's token is in no process arguments (review finding 3).

    A process listing shows the arguments of every process of the machine, so
    a token in the arguments of the request would be a token in the open. The
    request is in flight while the machine is looked at.

    The run belongs to the test: the launcher is ended the way it asks to be
    ended - the soft signal first, so the launcher stops the child it owns
    and leaves with the code of the signal - and the cleanup of a test that
    failed before it sent the signal itself leaves nothing running.
    """

    TOKEN = "token-that-must-not-be-in-a-command-line"

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        # The alias, the port and the directory of a run belong to that run,
        # so a parallel run does not fight over them.
        self.alias = "fast-%d" % os.getpid()
        self.mcode = os.path.join(self.directory.name, "mcode")
        with open(self.mcode, "w", encoding="utf-8") as handle:
            handle.write("#!/bin/sh\necho PONG\n")
        os.chmod(self.mcode, 0o755)
        # A controller that accepts the connection and never answers, so the
        # request is in flight for as long as the test needs it.
        listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        self.addCleanup(listener.close)
        self.address = "http://127.0.0.1:%d" % listener.getsockname()[1]
        self.connected = threading.Event()
        # The connection is held until the test is over: the request stays in
        # flight while the machine is looked at.
        self.held = threading.Event()

        def accept_and_wait():
            try:
                connection, _ = listener.accept()
            except OSError:
                return
            self.connected.set()
            with connection:
                self.held.wait(120)

        thread = threading.Thread(target=accept_and_wait, daemon=True)
        thread.start()
        # The cleanups run in the reverse order they were added: the thread
        # is joined after the hold is released, so it ends and does not keep
        # the listener or the connection of the run.
        self.addCleanup(thread.join, 30)
        self.addCleanup(self.held.set)

    def arguments_holding(self, needle):
        """The processes whose arguments hold the text.

        Every process of the machine is looked at, so the whole tree of the
        run is covered and not only the child of the launcher.
        """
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

    def descendants_of(self, pid):
        """The processes that descend from the pid.

        The parent of every process of the machine is read from /proc, so
        the tree of the run is known and not guessed.
        """
        parents = {}
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % entry, encoding="utf-8") as handle:
                    fields = handle.read().rsplit(") ", 1)[-1].split()
            except OSError:
                continue
            if not fields or fields[0] == "Z":
                continue
            parents[int(entry)] = int(fields[1])
        descendants = []
        frontier = [pid]
        while frontier:
            current = frontier.pop()
            for child, parent in parents.items():
                if parent == current and child not in descendants:
                    descendants.append(child)
                    frontier.append(child)
        return descendants

    def group_members(self, group):
        """The processes of the group."""
        members = []
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % entry, encoding="utf-8") as handle:
                    fields = handle.read().rsplit(") ", 1)[-1].split()
            except OSError:
                continue
            if not fields or fields[0] == "Z":
                continue
            if int(fields[2]) == group:
                members.append(int(entry))
        return members

    def end_the_groups(self, pid):
        """The groups the descendants of the launcher lead.

        Only a group that holds nothing but the descendants of the launcher
        is ended, and never the group of this test: a group that holds the
        test would take the test with it. The soft signal comes first and
        the kill that cannot be refused ends what is left of it.
        """
        ours = os.getpgrp()
        descendants = self.descendants_of(pid)
        groups = set()
        for child in descendants:
            try:
                group = os.getpgid(child)
            except OSError:
                continue
            if group <= 1 or group == ours or group == os.getpid():
                continue
            members = self.group_members(group)
            if not members or not all(member in descendants for member in members):
                # The group holds something that does not descend from the
                # launcher, so it is not the group of this run.
                continue
            groups.add(group)
        for group in groups:
            try:
                os.killpg(group, signal.SIGTERM)
            except OSError:
                pass
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if not any(self.group_members(group) for group in groups):
                break
            time.sleep(0.05)
        for group in groups:
            try:
                os.killpg(group, signal.SIGKILL)
            except OSError:
                pass

    def stop(self, process):
        """The launcher is ended the way it asks to be ended.

        The soft signal comes first, so the launcher stops the child it
        owns and leaves with the code of the signal. The kill that cannot
        be refused is the last resort: it is used only when the launcher
        did not end, and the groups its descendants lead are ended with it,
        so a test that failed leaves nothing running.

        The cleanup never raises: an error of the cleanup must not hide the
        error of the test.
        """
        if process.poll() is None:
            try:
                process.send_signal(signal.SIGTERM)
                process.wait(timeout=30)
            except subprocess.TimeoutExpired:
                self.end_the_groups(process.pid)
                # The launcher may have ended between the timeout and the kill.
                try:
                    process.kill()
                except ProcessLookupError:
                    pass
                try:
                    process.wait(timeout=30)
                except subprocess.TimeoutExpired:
                    sys.stderr.write(
                        "the launcher %d did not stop after the signal\n" % process.pid
                    )
            except OSError as error:
                sys.stderr.write("the launcher %d was not stopped: %s\n"
                                 % (process.pid, error))
        for stream in (process.stdout, process.stderr):
            if stream is not None:
                stream.close()

    def start_launcher(self):
        """The launcher, with a controller that never answers."""
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": self.TOKEN,
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "QUOTA_ROUTER_CONNECT_TIMEOUT": "5",
            # The request waits longer than the test needs: the request is
            # in flight while the machine is looked at, and the test ends
            # the run with a signal.
            "QUOTA_ROUTER_REQUEST_TIMEOUT": "120",
        })
        process = subprocess.Popen(
            [LAUNCHER, "--alias", self.alias, "--cwd", self.directory.name, "PONG"],
            env=environment,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.addCleanup(self.stop, process)
        return process

    def test_the_token_is_in_no_process_arguments(self):
        process = self.start_launcher()
        # The readiness of the run is observable: the controller has the
        # connection, so the request that carries the token is in flight.
        if not self.connected.wait(60):
            self.fail(
                "the child never became ready: the launcher never asked the controller"
            )
        holders = self.arguments_holding(self.TOKEN)
        self.assertEqual(holders, [], "the token is in the arguments of %s" % holders)
        # The run ends by a signal and not by a clock: the launcher stops the
        # request it waits for and leaves with the code of the signal.
        process.send_signal(signal.SIGTERM)
        try:
            process.communicate(timeout=60)
        except subprocess.TimeoutExpired:
            # The launcher did not end: the cleanup ends the child it owns
            # and the launcher itself, so nothing of the run stays behind.
            self.stop(process)
            self.fail("the child never stopped after the signal")
        # The launcher handled the signal itself: it ends the child it owns
        # and leaves with the code of the signal, and not with the code of a
        # kill.
        self.assertEqual(
            process.returncode,
            143,
            "the launcher did not leave with the code of SIGTERM",
        )

    def test_the_cleanup_ends_the_launcher_and_its_children(self):
        """A test that ends before its own signal leaves nothing running.

        The cleanup is what runs when the test failed before it sent the
        signal itself, so it has to end the launcher and the child the
        launcher owns, the way the launcher does it.
        """
        process = self.start_launcher()
        if not self.connected.wait(60):
            self.fail(
                "the child never became ready: the launcher never asked the controller"
            )
        children = self.descendants_of(process.pid)
        self.assertTrue(children, "the launcher started no child")
        # The cleanup of a test that ended before it sent the signal.
        self.stop(process)
        self.assertEqual(
            process.returncode,
            143,
            "the launcher did not leave with the code of SIGTERM",
        )
        for child in children:
            self.assertFalse(
                running(child),
                "the child %d of the launcher is still running" % child,
            )

    def test_stop_tolerates_a_launcher_that_ends_before_kill(self):
        class FinishedDuringCleanup:
            def __init__(self):
                self.pid = 999999
                self.stdout = None
                self.stderr = None
                self.wait_count = 0

            def poll(self):
                return None

            def send_signal(self, signal):
                pass

            def wait(self, timeout=None):
                self.wait_count += 1
                if self.wait_count == 1:
                    raise subprocess.TimeoutExpired(cmd="fake", timeout=timeout)
                return 143

            def kill(self):
                raise ProcessLookupError(10, "No such process")

        process = FinishedDuringCleanup()
        self.stop(process)
        self.assertEqual(process.wait_count, 2)


if __name__ == "__main__":
    unittest.main()
