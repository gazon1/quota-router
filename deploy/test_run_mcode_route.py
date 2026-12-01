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

    def do_POST(self):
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
        self.server = http.server.HTTPServer(("127.0.0.1", 0), StubController)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = "http://127.0.0.1:%d" % self.server.server_port

    def run_launcher(self, body):
        """Run the launcher against the stub, with one answer."""
        StubController.body = body
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_BASE_URL": self.address,
            "QUOTA_ROUTER_AUTH__TOKEN": "token",
            "LITELLM_BASE_URL": "http://127.0.0.1:4000",
            "LITELLM_MASTER_KEY": "master",
            "MCODE_BIN": self.mcode,
            "FAKE_MCODE_CONFIG": self.config,
        })
        return subprocess.run(
            [LAUNCHER, "--cwd", self.directory.name, "--max-steps", "1", "PONG"],
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )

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


if __name__ == "__main__":
    unittest.main()
