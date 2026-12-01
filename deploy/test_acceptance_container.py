"""The ownership of the container the acceptance matrix stops (issue #124).

The matrix stops the controller for one leg, and the container's name comes
from the environment. A name alone is not ownership, so the helper checks the
compose labels of the container: only the acceptance project's controller may
be stopped. These tests drive the helper with a stubbed `docker`.
"""
import contextlib
import importlib.util
import io
import json
import os
import subprocess
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "acceptance-container.py")

spec = importlib.util.spec_from_file_location("acceptance_container", HELPER)
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)

# A stub `docker` that answers from a state file: the labels of every known
# container and whether it runs.
STUB = """#!/usr/bin/env python3
import json, os, sys

state = json.load(open(os.environ["DOCKER_STUB_STATE"], encoding="utf-8"))
log = os.environ.get("DOCKER_STUB_LOG")
if log:
    with open(log, "a", encoding="utf-8") as handle:
        handle.write(" ".join(sys.argv[1:]) + "\\n")

command = sys.argv[1]
if command == "inspect":
    container = sys.argv[-1]
    known = state.get("containers", {}).get(container)
    if known is None:
        sys.exit(1)
    template = sys.argv[sys.argv.index("-f") + 1]
    if template == "{{json .Config.Labels}}":
        print(json.dumps(known.get("labels", {})))
    elif template == "{{.State.Running}}":
        print("true" if known.get("running") else "false")
    else:
        print("")
elif command == "start":
    container = sys.argv[-1]
    known = state.get("containers", {}).get(container)
    if known is None or not state.get("start_works", True):
        sys.exit(1)
    known["running"] = True
    state["containers"][container] = known
    with open(os.environ["DOCKER_STUB_STATE"], "w", encoding="utf-8") as handle:
        json.dump(state, handle)
    print(container)
else:
    sys.exit(1)
"""


class ContainerOwnershipTest(unittest.TestCase):
    """Only the acceptance controller may be stopped."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state_file = os.path.join(self.directory.name, "state.json")
        self.log_file = os.path.join(self.directory.name, "docker.log")
        self.bin = os.path.join(self.directory.name, "bin")
        os.mkdir(self.bin)
        docker = os.path.join(self.bin, "docker")
        with open(docker, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(docker, 0o755)
        self.path = os.environ.get("PATH", "")
        os.environ["PATH"] = self.bin + os.pathsep + self.path
        self.addCleanup(self.restore_path)
        os.environ["DOCKER_STUB_STATE"] = self.state_file
        os.environ["DOCKER_STUB_LOG"] = self.log_file

    def restore_path(self):
        os.environ["PATH"] = self.path

    def write_state(self, containers, start_works=True):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump({"containers": containers, "start_works": start_works}, handle)

    def acceptance_container(self, project="quota-router-acceptance", service="quota-controller"):
        return {
            "labels": {
                "com.docker.compose.project": project,
                "com.docker.compose.service": service,
            },
            "running": True,
        }

    def check(self, container, project=None):
        """Run the helper's check and return its exit code."""
        arguments = [HELPER, "check", container]
        if project:
            arguments.append(project)
        result = subprocess.run(arguments, capture_output=True, text=True, timeout=60)
        return result.returncode, result.stdout

    def test_the_acceptance_controller_is_allowed(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, message = self.check("acceptance")
        self.assertEqual(code, 0, message)

    def test_a_container_of_another_project_is_refused(self):
        # The operator's own deployment: same service name, other project.
        self.write_state({"operator": self.acceptance_container(project="quota-router")})
        code, message = self.check("operator")
        self.assertEqual(code, 1, message)
        self.assertIn("quota-router", message)

    def test_a_container_of_another_service_is_refused(self):
        self.write_state({"other": self.acceptance_container(service="litellm")})
        code, message = self.check("other")
        self.assertEqual(code, 1, message)

    def test_a_container_without_compose_labels_is_refused(self):
        self.write_state({"plain": {"labels": {}, "running": True}})
        code, message = self.check("plain")
        self.assertEqual(code, 1, message)

    def test_a_container_that_cannot_be_examined_is_refused(self):
        self.write_state({})
        code, message = self.check("missing")
        self.assertEqual(code, 2, message)

    def test_a_refused_container_is_never_started(self):
        self.write_state({"operator": self.acceptance_container(project="quota-router")})
        self.check("operator")
        with open(self.log_file, encoding="utf-8") as handle:
            log = handle.read()
        self.assertNotIn("start", log)

    def test_start_brings_the_container_back(self):
        self.write_state({"acceptance": self.acceptance_container()})
        container = self.acceptance_container()
        container["running"] = False
        self.write_state({"acceptance": container})
        self.assertEqual(helper.start("acceptance"), 0)
        with open(self.state_file, encoding="utf-8") as handle:
            state = json.load(handle)
        self.assertTrue(state["containers"]["acceptance"]["running"])

    def test_start_that_never_works_fails(self):
        container = self.acceptance_container()
        container["running"] = False
        self.write_state({"acceptance": container}, start_works=False)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(helper.start("acceptance"), 1)


if __name__ == "__main__":
    unittest.main()
