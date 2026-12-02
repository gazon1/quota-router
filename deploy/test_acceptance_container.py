"""The ownership of the container the acceptance matrix stops (issues #124, #127).

The matrix stops the controller for one leg, and the container's name comes
from the environment. A name alone is not ownership, so the helper checks the
compose labels of the container: only the acceptance project's controller may
be stopped. These tests drive the helper with a stubbed `docker`.

A name is not an identity either: between the check and the stop the name can
point at another container. So the helper answers with the id of the container
it accepted, and the stop is done by that id - a container that took the name
in the meantime is not stopped, and only the container that was stopped is
started again.
"""
import contextlib
import importlib.util
import io
import json
import os
import subprocess
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "acceptance-container.py")
MATRIX = os.path.join(REPO, "deploy", "mcode", "acceptance-matrix.sh")
CLEANUP = os.path.join(REPO, "deploy", "mcode", "matrix-cleanup.sh")

spec = importlib.util.spec_from_file_location("acceptance_container", HELPER)
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)

# A stub `docker` that answers from a state file: the labels of every known
# container, its id and whether it runs.
STUB = """#!/usr/bin/env python3
import json, os, sys, time

state = json.load(open(os.environ["DOCKER_STUB_STATE"], encoding="utf-8"))
log = os.environ.get("DOCKER_STUB_LOG")
if log:
    with open(log, "a", encoding="utf-8") as handle:
        handle.write(" ".join(sys.argv[1:]) + "\\n")

hang = state.get("hang")
if hang and (hang is True or hang == "all" or hang == sys.argv[1]):
    # A docker that accepts the command and never answers it. The hang may be
    # for one command only, so a test can watch a single step of the restore.
    time.sleep(300)


def find(reference):
    # The container a name or an id points at, or None.
    containers = state.get("containers", {})
    if reference in containers:
        return containers[reference]
    for known in containers.values():
        if known.get("id") == reference:
            return known
    return None


def save():
    with open(os.environ["DOCKER_STUB_STATE"], "w", encoding="utf-8") as handle:
        json.dump(state, handle)


command = sys.argv[1]
if command == "inspect":
    reference = sys.argv[-1]
    known = find(reference)
    if known is None:
        sys.exit(1)
    if "-f" in sys.argv:
        template = sys.argv[sys.argv.index("-f") + 1]
        if template == "{{json .Config.Labels}}":
            print(json.dumps(known.get("labels", {})))
        elif template == "{{.State.Running}}":
            print("true" if known.get("running") else "false")
        elif template == "{{.Id}}":
            print(known.get("id", ""))
        else:
            print("")
    else:
        print(json.dumps([{
            "Id": known.get("id", ""),
            "Config": {"Labels": known.get("labels", {})},
            "State": {"Running": bool(known.get("running"))},
        }]))
elif command == "start":
    reference = sys.argv[-1]
    known = find(reference)
    if known is None or not state.get("start_works", True):
        sys.exit(1)
    known["running"] = True
    save()
    print(reference)
elif command == "stop":
    reference = sys.argv[-1]
    known = find(reference)
    if known is None or not state.get("stop_works", True):
        sys.exit(1)
    known["running"] = False
    save()
    print(reference)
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

    def write_state(self, containers, start_works=True, stop_works=True):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump(
                {
                    "containers": containers,
                    "start_works": start_works,
                    "stop_works": stop_works,
                },
                handle,
            )

    def read_state(self):
        with open(self.state_file, encoding="utf-8") as handle:
            return json.load(handle)

    def acceptance_container(
        self,
        project="quota-router-acceptance",
        service="quota-controller",
        container_id=None,
    ):
        return {
            "labels": {
                "com.docker.compose.project": project,
                "com.docker.compose.service": service,
            },
            "running": True,
            "id": container_id or ("a" * 64),
        }

    def check(self, container, project=None):
        """Run the helper's check and return its exit code and its output."""
        arguments = [HELPER, "check", container]
        if project:
            arguments.append(project)
        result = subprocess.run(arguments, capture_output=True, text=True, timeout=60)
        return result.returncode, result.stdout + result.stderr

    def stop(self, container_id, project=None, service=None):
        """Run the helper's stop and return its exit code and its output."""
        arguments = [HELPER, "stop", "--id", container_id]
        if project:
            arguments += ["--project", project]
        if service:
            arguments += ["--service", service]
        result = subprocess.run(arguments, capture_output=True, text=True, timeout=60)
        return result.returncode, result.stdout

    def start(self, container_id):
        """Run the helper's start by id and return its exit code and its output."""
        result = subprocess.run(
            [HELPER, "start", "--id", container_id],
            capture_output=True,
            text=True,
            timeout=60,
        )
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
        self.write_state({"plain": {"labels": {}, "running": True, "id": "b" * 64}})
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


class ContainerIdentityTest(unittest.TestCase):
    """The container that is stopped is the container that was checked."""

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
        self.acceptance_id = "a" * 64
        self.other_id = "b" * 64

    def restore_path(self):
        os.environ["PATH"] = self.path

    def write_state(self, containers):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump({"containers": containers}, handle)

    def read_state(self):
        with open(self.state_file, encoding="utf-8") as handle:
            return json.load(handle)

    def acceptance_container(
        self, container_id=None, running=True, project="quota-router-acceptance"
    ):
        return {
            "labels": {
                "com.docker.compose.project": project,
                "com.docker.compose.service": "quota-controller",
            },
            "running": running,
            "id": container_id or self.acceptance_id,
        }

    def run_helper(self, *arguments):
        result = subprocess.run(
            [HELPER] + list(arguments), capture_output=True, text=True, timeout=60
        )
        return result.returncode, result.stdout, result.stderr

    def test_the_check_names_the_container_it_accepted(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, stdout, _ = self.run_helper("check", "acceptance")
        self.assertEqual(code, 0)
        self.assertEqual(stdout.strip(), self.acceptance_id)

    def test_the_check_can_be_run_against_an_id(self):
        # The check of the labels is re-runnable on the id itself, so the
        # labels of the very container that is stopped can be read again.
        self.write_state({"acceptance": self.acceptance_container()})
        code, stdout, stderr = self.run_helper("check", self.acceptance_id)
        self.assertEqual(code, 0, stderr)
        self.assertEqual(stdout.strip(), self.acceptance_id)

    def test_the_stop_honours_the_project_it_is_given(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, _, stderr = self.run_helper(
            "stop", "--id", self.acceptance_id, "--project", "quota-router"
        )
        self.assertEqual(code, 1)
        self.assertIn("quota-router", stderr)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])

    def test_a_container_of_another_project_is_never_stopped(self):
        self.write_state({"operator": self.acceptance_container(project="quota-router")})
        code, _, stderr = self.run_helper("stop", "--id", self.acceptance_id)
        self.assertEqual(code, 1)
        self.assertIn("quota-router", stderr)
        self.assertTrue(self.read_state()["containers"]["operator"]["running"])

    def test_a_container_that_took_the_name_is_not_stopped(self):
        # The container was checked, and then it was replaced by another one
        # of the same name: the new container must not be stopped.
        self.write_state({"acceptance": self.acceptance_container()})
        code, stdout, _ = self.run_helper("check", "acceptance")
        self.assertEqual(code, 0)
        self.assertEqual(stdout.strip(), self.acceptance_id)
        self.write_state({"acceptance": self.acceptance_container(container_id=self.other_id)})
        code, _, stderr = self.run_helper("stop", "--id", self.acceptance_id)
        self.assertEqual(code, 2)
        self.assertIn(self.acceptance_id, stderr)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])

    def test_a_vanished_container_is_not_stopped(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, _, stderr = self.run_helper("stop", "--id", self.other_id)
        self.assertEqual(code, 2)
        self.assertIn(self.other_id, stderr)

    def test_a_name_is_not_an_id(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, _, stderr = self.run_helper("stop", "--id", "acceptance")
        self.assertEqual(code, 2)
        self.assertIn("not a container id", stderr)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])

    def test_the_stop_stops_the_checked_container(self):
        self.write_state({"acceptance": self.acceptance_container()})
        code, _, stderr = self.run_helper("stop", "--id", self.acceptance_id)
        self.assertEqual(code, 0, stderr)
        self.assertFalse(self.read_state()["containers"]["acceptance"]["running"])

    def test_the_restore_starts_the_container_that_was_stopped(self):
        self.write_state({"acceptance": self.acceptance_container()})
        self.run_helper("stop", "--id", self.acceptance_id)
        code, _, stderr = self.run_helper("start", "--id", self.acceptance_id)
        self.assertEqual(code, 0, stderr)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])

    def test_the_restore_does_not_start_a_container_that_took_the_name(self):
        # The stopped container is gone, and another one took its name: the
        # restore must not start that one.
        self.write_state({
            "acceptance": self.acceptance_container(container_id=self.other_id, running=False)
        })
        code, _, stderr = self.run_helper("start", "--id", self.acceptance_id)
        self.assertEqual(code, 2)
        self.assertIn(self.acceptance_id, stderr)
        self.assertFalse(self.read_state()["containers"]["acceptance"]["running"])

    def test_a_container_of_another_project_is_not_started(self):
        self.write_state({
            "operator": self.acceptance_container(project="quota-router", running=False)
        })
        code, _, stderr = self.run_helper("start", "operator")
        self.assertEqual(code, 1)
        self.assertIn("quota-router", stderr)
        self.assertFalse(self.read_state()["containers"]["operator"]["running"])

    def test_the_matrix_stops_and_starts_the_container_by_id(self):
        # The matrix must carry the id the helper named: a stop or a start by
        # name can hit another container.
        with open(MATRIX, encoding="utf-8") as handle:
            matrix = handle.read()
        self.assertIn('stop --id "$CONTAINER_ID"', matrix)
        self.assertIn('start --id "$CONTAINER_ID"', matrix)
        self.assertNotIn('docker stop "$QUOTA_ROUTER_CONTAINER"', matrix)


class ContainerStateTest(unittest.TestCase):
    """Whether the acceptance controller runs, and what a hanging docker means.

    The matrix asks the helper whether the container runs before it stops it, so
    the answer has to come from the same checks the stop makes. A docker call
    that never answers is a refusal, not an answer: a silent container must not
    read as a container that is up.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state_file = os.path.join(self.directory.name, "state.json")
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
        # The log of this test's own stub: the path of another test's stub is
        # gone with its directory, and a stub that cannot write its log would
        # answer nothing.
        os.environ["DOCKER_STUB_LOG"] = os.path.join(self.directory.name, "docker.log")
        self.container_id = "a" * 64

    def restore_path(self):
        os.environ["PATH"] = self.path

    def write_state(self, running=True, project="quota-router-acceptance", hang=False):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump(
                {
                    "containers": {
                        "acceptance": {
                            "labels": {
                                "com.docker.compose.project": project,
                                "com.docker.compose.service": "quota-controller",
                            },
                            "running": running,
                            "id": self.container_id,
                        }
                    },
                    "hang": hang,
                },
                handle,
            )

    def run_helper(self, *arguments):
        result = subprocess.run(
            [HELPER] + list(arguments), capture_output=True, text=True, timeout=60
        )
        return result.returncode, result.stdout, result.stderr

    def test_a_running_container_runs(self):
        self.write_state(running=True)
        code, stdout, stderr = self.run_helper("running", "--id", self.container_id)
        self.assertEqual(code, 0, stderr)
        self.assertIn("running", stdout)

    def test_a_stopped_container_is_stopped(self):
        self.write_state(running=False)
        code, stdout, stderr = self.run_helper("running", "--id", self.container_id)
        self.assertEqual(code, 1, stderr)
        self.assertIn("stopped", stdout)

    def test_a_container_of_another_project_is_refused(self):
        self.write_state(project="quota-router")
        code, _, stderr = self.run_helper("running", "--id", self.container_id)
        self.assertEqual(code, 1)
        self.assertIn("quota-router", stderr)

    def test_a_name_is_not_an_id(self):
        self.write_state()
        code, _, stderr = self.run_helper("running", "--id", "acceptance")
        self.assertEqual(code, 2)
        self.assertIn("not a container id", stderr)

    def test_a_docker_that_never_answers_is_a_refusal(self):
        self.write_state(hang=True)
        os.environ["QUOTA_ROUTER_DOCKER_TIMEOUT"] = "1"
        self.addCleanup(os.environ.pop, "QUOTA_ROUTER_DOCKER_TIMEOUT", None)
        code, _, stderr = self.run_helper("running", "--id", self.container_id)
        self.assertEqual(code, 2)
        self.assertIn("could not be examined", stderr)


class RestoreDeadlineTest(unittest.TestCase):
    """The restore of a container is bounded as a whole (review finding 4).

    The restore is the last thing an emergency cleanup does. A docker daemon
    that accepts a command and never answers must not turn it into minutes of
    waiting: one deadline covers every attempt, and every docker call gets
    only the time that is left of it.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state_file = os.path.join(self.directory.name, "state.json")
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
        os.environ["DOCKER_STUB_LOG"] = os.path.join(self.directory.name, "docker.log")

    def restore_path(self):
        os.environ["PATH"] = self.path

    def write_state(self, hang):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump(
                {
                    "containers": {
                        "acceptance": {
                            "labels": {
                                "com.docker.compose.project": "quota-router-acceptance",
                                "com.docker.compose.service": "quota-controller",
                            },
                            "running": False,
                            "id": "a" * 64,
                        }
                    },
                    "hang": hang,
                },
                handle,
            )

    def test_a_hanging_docker_stays_inside_the_budget(self):
        # Both steps of the restore may hang: the start itself, or the
        # inspection that says whether the container runs again.
        for hang in ("start", "inspect"):
            with self.subTest(hang=hang):
                self.write_state(hang)
                started = time.monotonic()
                errors = io.StringIO()
                with contextlib.redirect_stderr(errors):
                    code = helper.start_container(
                        "acceptance", time.monotonic() + 3
                    )
                elapsed = time.monotonic() - started
                self.assertEqual(code, 1)
                self.assertIn("could not be restored", errors.getvalue())
                self.assertLess(elapsed, 15, "the restore outlasted its deadline")

    def test_the_restore_says_the_controller_could_not_be_restored(self):
        # The message names the container and says that it could not be
        # restored: a cleanup that failed has to say so.
        self.write_state(hang="start")
        errors = io.StringIO()
        with contextlib.redirect_stderr(errors):
            helper.start_container("acceptance", time.monotonic() + 1)
        self.assertIn("the controller container acceptance could not be restored", errors.getvalue())


class TimeoutConfigurationTest(unittest.TestCase):
    """The bounds of the helper have to be bounds (review finding 1).

    A bound of zero would expire before the first attempt of a restore, so the
    controller that the matrix stops would stay stopped - and the restore is
    the last thing an emergency cleanup does. A bound that is not a number at
    all is not a bound either. A configuration that is refused is refused
    before anything is touched: the helper stops no container and starts none.
    """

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
        self.container_id = "a" * 64
        self.write_state()

    def restore_path(self):
        os.environ["PATH"] = self.path

    def write_state(self, running=True):
        with open(self.state_file, "w", encoding="utf-8") as handle:
            json.dump(
                {
                    "containers": {
                        "acceptance": {
                            "labels": {
                                "com.docker.compose.project": "quota-router-acceptance",
                                "com.docker.compose.service": "quota-controller",
                            },
                            "running": running,
                            "id": self.container_id,
                        }
                    }
                },
                handle,
            )

    def read_state(self):
        with open(self.state_file, encoding="utf-8") as handle:
            return json.load(handle)

    def run_helper(self, *arguments, **environment):
        env = dict(os.environ)
        env.update(environment)
        result = subprocess.run(
            [HELPER] + list(arguments), capture_output=True, text=True, timeout=60, env=env
        )
        return result.returncode, result.stdout, result.stderr

    def test_a_restore_bound_that_is_no_bound_is_refused(self):
        # Zero, a negative number, an empty value, a word and a number that is
        # too large are all no bounds at all.
        for value in ("0", "-1", "", "soon", str(helper.MAX_TIMEOUT + 1)):
            with self.subTest(value=value):
                code, _, stderr = self.run_helper(
                    "check", "acceptance", QUOTA_ROUTER_RESTORE_TIMEOUT=value
                )
                self.assertEqual(code, 3)
                self.assertIn("QUOTA_ROUTER_RESTORE_TIMEOUT", stderr)
                self.assertIn("between 1 and", stderr)

    def test_a_docker_bound_that_is_no_bound_is_refused(self):
        for value in ("0", "-1", "", "soon", str(helper.MAX_TIMEOUT + 1)):
            with self.subTest(value=value):
                code, _, stderr = self.run_helper(
                    "check", "acceptance", QUOTA_ROUTER_DOCKER_TIMEOUT=value
                )
                self.assertEqual(code, 3)
                self.assertIn("QUOTA_ROUTER_DOCKER_TIMEOUT", stderr)

    def test_a_bound_that_is_usable_is_accepted(self):
        code, stdout, stderr = self.run_helper(
            "check", "acceptance", QUOTA_ROUTER_RESTORE_TIMEOUT="5"
        )
        self.assertEqual(code, 0, stderr)
        self.assertEqual(stdout.strip(), self.container_id)

    def test_a_refused_configuration_stops_no_container(self):
        # The check is what the matrix asks first, so a refused configuration
        # is refused before the container may be stopped at all.
        code, _, stderr = self.run_helper(
            "check", "acceptance", QUOTA_ROUTER_RESTORE_TIMEOUT="0"
        )
        self.assertEqual(code, 3)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])
        code, _, stderr = self.run_helper(
            "stop", "--id", self.container_id, QUOTA_ROUTER_RESTORE_TIMEOUT="0"
        )
        self.assertEqual(code, 3)
        self.assertTrue(self.read_state()["containers"]["acceptance"]["running"])
        # The helper refused before it called docker at all, so not one
        # container was looked at.
        self.assertFalse(os.path.exists(self.log_file))

    def test_a_refused_configuration_starts_no_container(self):
        self.write_state(running=False)
        code, _, stderr = self.run_helper(
            "start", "--id", self.container_id, QUOTA_ROUTER_RESTORE_TIMEOUT="0"
        )
        self.assertEqual(code, 3)
        self.assertFalse(self.read_state()["containers"]["acceptance"]["running"])


class MatrixContractTest(unittest.TestCase):
    """What the matrix does with the container, the results and the quota.

    The matrix is a script, so its contract is read from it: the container is
    named by the id the ownership check accepted, the results of two parallel
    runs do not share a file, a signal takes the children with it, and an alias
    that reaches a paid model is not run.
    """

    def setUp(self):
        with open(MATRIX, encoding="utf-8") as handle:
            self.matrix = handle.read()
        with open(CLEANUP, encoding="utf-8") as handle:
            self.cleanup = handle.read()

    def test_the_database_is_read_by_the_id_the_check_accepted(self):
        self.assertIn('snapshot --container "$CONTAINER_ID"', self.matrix)
        self.assertIn('await --container "$CONTAINER_ID"', self.matrix)
        self.assertNotIn('snapshot --container "$QUOTA_ROUTER_CONTAINER"', self.matrix)

    def test_the_state_of_the_container_is_asked_of_the_helper(self):
        self.assertIn('running --id "$CONTAINER_ID"', self.matrix)
        self.assertNotIn("docker inspect -f", self.matrix)

    def test_two_runs_do_not_share_their_result_file(self):
        self.assertIn('mktemp "$RESULT_DIR/', self.matrix)

    def test_a_signal_takes_the_children_with_it(self):
        # Every child of the matrix runs through the harness: in the
        # background, in a process group of its own, and waited for. A signal
        # reaches the trap while the matrix waits for the child.
        self.assertIn('. "$REPO/deploy/mcode/harness.sh"', self.matrix)
        self.assertIn('. "$REPO/deploy/mcode/matrix-cleanup.sh"', self.matrix)
        self.assertIn("matrix_traps", self.matrix)
        # The children die with the cleanup library the matrix installs.
        self.assertIn("harness_kill_all", self.cleanup)
        self.assertIn("harness_start", self.matrix)
        self.assertIn("harness_wait", self.matrix)
        self.assertNotIn('CHILDREN="$CHILDREN', self.matrix)
        # The agent runs and the launcher calls are children too.
        self.assertIn('harness_run "$WORK/run.out" "$WORK/run.err" \\', self.matrix)
        self.assertIn('"$MCODE_BIN" exec', self.matrix)
        self.assertIn('"$LAUNCHER" --config-only', self.matrix)

    def test_the_ownership_check_comes_before_the_stop(self):
        # A configuration the helper refuses is refused by the check, so the
        # matrix never gets the id it would stop the container by.
        self.assertLess(
            self.matrix.index('"$CONTAINER_HELPER" check'),
            self.matrix.index('"$CONTAINER_HELPER" stop'),
        )

    def test_an_alias_that_reaches_a_paid_model_is_not_run(self):
        self.assertIn("QUOTA_ROUTER_ALLOW_PAID_MODELS", self.matrix)
        self.assertIn("refusal_of", self.matrix)
        self.assertIn("default_route_refusal", self.matrix)
        self.assertIn("SKIPPED", self.matrix)

    def test_a_catalogue_that_is_not_read_refuses_the_run(self):
        # The guard fails closed: a catalogue that could not be read says
        # nothing about what a run would spend.
        self.assertIn("CATALOGUE_HELPER", self.matrix)
        self.assertIn("catalogue.py", self.matrix)
        self.assertIn("STATUS_FILE", self.matrix)


if __name__ == "__main__":
    unittest.main()
