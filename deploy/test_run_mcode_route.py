"""The launcher of the MCode route (issue #122).

The launcher is the contract between the controller and MCode: it takes one
route from the controller, hands MCode the alias that route names and refuses
to run on an answer it cannot use. These tests drive the real script against
a stub controller.
"""
import http.server
import json
import os
import subprocess
import tempfile
import threading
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


if __name__ == "__main__":
    unittest.main()
