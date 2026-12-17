"""The local verification of a change: the gates of the CI and their results.

The verification runs the gates of the CI in the order the CI runs them and
leaves the exit code of every gate in a summary file. These tests drive the
script itself: the tools of the gates are replaced by stubs, so the run is
short and the result of every step is known.

What is proved here:

  - every step writes its exit code to the summary, and the summary holds
    every step when the run is over;
  - a step that failed does not stop the other steps, and the run names the
    step that failed;
  - a summary that cannot be written stops the run, and such a run is never
    reported as a success;
  - a run that is interrupted keeps the result of the steps that were done;
  - the local gates are the gates of the CI, and every job of the CI is
    accounted for: it is a local gate or it is a gate of the CI with a
    reason.
"""
import os
import re
import shutil
import signal
import subprocess
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
VERIFY = os.path.join(REPO, "scripts", "verify.sh")
WORKFLOW = os.path.join(REPO, ".github", "workflows", "ci.yml")

# The stub of a tool of the verification: it fails when its arguments match
# the pattern of the environment, and it sleeps when they match the other
# one. The tools of the gates are the real ones in the CI, and the gates
# themselves are proved there.
STUB = """#!/bin/sh
if [ -n "$STUB_FAIL" ]; then
	case "$*" in
	$STUB_FAIL) echo "the stub failed: $*" >&2; exit 3 ;;
	esac
fi
if [ -n "$STUB_SLEEP" ]; then
	case "$*" in
	$STUB_SLEEP) sleep 120 ;;
	esac
fi
exit 0
"""

# The steps of the verification, in the order the verification runs them: the
# gates of the CI in the order of the workflow.
STEPS = (
    "build",
    "gofmt",
    "go vet",
    "sqlc generate",
    "sqlc generated code is up to date",
    "go test",
    "the generated Bifrost configuration matches its source",
    "go test -race",
    "go vet (embedded module)",
    "go test (embedded module)",
    "go test -race (embedded module)",
    "staticcheck",
    "govulncheck",
    "the environment of the proofs",
    "the tests of the proofs",
    "the usage callback shim's tests",
    "the tests of the filter (litellm-fit)",
    "the tests of the filter (litellm-filter)",
    "the tests of the spike (litellm-spike)",
    "the cross-boundary contract",
    "the harness of the proofs of the image",
    "the reports of the proofs and the fixtures agree",
    "shellcheck",
    "the rendered deployment",
)

# Every local gate is a gate of the CI: the command of the gate is in the
# workflow of the CI. The fragment is the part of the command that names the
# gate, and it is the part the workflow of the CI has to carry.
GATES = (
    ("build", "CGO_ENABLED=0 go build ./..."),
    ("gofmt", 'test -z "$(gofmt -l .)"'),
    ("go vet", "go vet ./..."),
    ("sqlc generate", "sqlc@v1.31.1 generate"),
    ("sqlc generated code is up to date", "git status --porcelain -- internal/store/sqlc"),
    ("go test", "go test ./... -count=1"),
    (
        "the generated Bifrost configuration matches its source",
        "cmd/bifrost-config",
    ),
    ("go test -race", "go test -race ./... -count=1"),
    ("go vet (embedded module)", "go vet ./..."),
    ("go test (embedded module)", "go test ./... -count=1"),
    ("go test -race (embedded module)", "go test -race ./... -count=1"),
    ("staticcheck", "staticcheck@v0.8.2"),
    ("govulncheck", "govulncheck@v1.10.0"),
    ("the environment of the proofs", "uv sync --frozen --project deploy/bifrost_proofs"),
    ("the tests of the proofs", "-m pytest -q"),
    ("the usage callback shim's tests", 'unittest discover -s deploy -p "test_*.py"'),
    (
        "the tests of the filter (litellm-fit)",
        'unittest discover -s deploy/litellm-fit -p "test_*.py"',
    ),
    (
        "the tests of the filter (litellm-filter)",
        'unittest discover -s deploy/litellm-filter -p "test_*.py"',
    ),
    (
        "the tests of the spike (litellm-spike)",
        'unittest discover -s deploy/litellm-spike -p "test_*.py"',
    ),
    ("the cross-boundary contract", "go test ./deploy/bifrost-spike/ -count=1"),
    ("the harness of the proofs of the image", "-m unittest discover"),
    (
        "the reports of the proofs and the fixtures agree",
        "deploy/bifrost-spike/preflight.py",
    ),
    ("shellcheck", "deploy/backup-deployment.sh"),
    ("the rendered deployment", "TestBifrostOverlayContract"),
)


def ci_jobs(text):
    """The names of the jobs of the workflow."""
    jobs = []
    inside = False
    for line in text.splitlines():
        if line.startswith("jobs:"):
            inside = True
            continue
        if not inside:
            continue
        if line and not line.startswith(" "):
            break
        match = re.match(r"^  ([A-Za-z0-9_-]+):\s*$", line)
        if match:
            jobs.append(match.group(1))
    return jobs


class VerifyTest(unittest.TestCase):
    """The verification runs the gates of the CI and leaves their results."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.work = self.directory.name
        # The script of the verification, the way it is in the repository: the
        # tests drive the script of the repository and not a copy of it.
        os.makedirs(os.path.join(self.work, "scripts"))
        self.script = os.path.join(self.work, "scripts", "verify.sh")
        shutil.copy(VERIFY, self.script)
        os.chmod(self.script, 0o755)
        # The tools of the gates are stubs: the run is short and the result of
        # every step is known.
        self.bin = os.path.join(self.work, "bin")
        os.makedirs(self.bin)
        for name in ("go", "gofmt", "git", "python3", "uv", "shellcheck"):
            self.write_stub(os.path.join(self.bin, name))
        # The locked environment of the proofs: a stub here, the locked one in
        # the CI.
        venv = os.path.join(self.work, "deploy", "bifrost_proofs", ".venv", "bin")
        os.makedirs(venv)
        self.write_stub(os.path.join(venv, "python"))
        # The module of the gateway is checked in its own directory.
        os.makedirs(os.path.join(self.work, "deploy", "bifrost-spike", "embedded"))
        self.results = os.path.join(self.work, "verify-results.txt")

    def write_stub(self, path):
        with open(path, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(path, 0o755)

    def environment(self, **extra):
        environment = dict(os.environ)
        environment["PATH"] = self.bin + os.pathsep + environment["PATH"]
        environment.update(extra)
        return environment

    def run_verify(self, **environment):
        return subprocess.run(
            [self.script],
            cwd=self.work,
            env=self.environment(**environment),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=300,
        )

    def summary(self):
        """The lines of the summary of the run."""
        if not os.path.exists(self.results):
            return []
        with open(self.results, encoding="utf-8") as handle:
            return [line for line in handle.read().splitlines() if line.strip()]

    def results_of(self):
        """The exit code of every step of the summary, by name."""
        results = {}
        for line in self.summary():
            name, code = line.split("\t")
            results[name] = code
        return results

    def test_every_step_leaves_its_exit_code(self):
        run = self.run_verify()
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        lines = self.summary()
        self.assertEqual(
            [line.split("\t")[0] for line in lines],
            list(STEPS),
            "the steps of the verification are not the steps of the CI: %s" % lines,
        )
        for line in lines:
            self.assertEqual(line.split("\t")[1], "0", line)
        self.assertIn("the verification passed", run.stdout)

    def test_a_step_that_failed_is_named_and_the_other_steps_run(self):
        run = self.run_verify(STUB_FAIL="test ./... -count=1")
        self.assertEqual(run.returncode, 1, run.stdout + run.stderr)
        results = self.results_of()
        self.assertEqual(len(results), len(STEPS), "a step did not run: %s" % results)
        self.assertEqual(results["go test"], "3", results)
        # The steps after the failed one ran: one failure does not hide the
        # result of the others.
        self.assertEqual(results["the rendered deployment"], "0", results)
        self.assertIn("the verification failed", run.stdout)
        self.assertIn("go test", run.stdout)

    def test_a_summary_that_cannot_be_created_stops_the_run(self):
        # A directory cannot be written as the summary of the run.
        os.makedirs(self.results)
        run = self.run_verify()
        self.assertNotEqual(run.returncode, 0, run.stdout)
        self.assertIn("cannot write its summary", run.stderr)
        self.assertNotIn("==>", run.stdout)

    def test_a_summary_that_cannot_be_written_stops_the_run(self):
        # The device that is always full: the summary can be created and it
        # cannot be written.
        os.symlink("/dev/full", self.results)
        run = self.run_verify()
        self.assertNotEqual(run.returncode, 0, run.stdout)
        self.assertIn("cannot write its summary", run.stderr)
        # The run stopped at the first step: a verification that cannot leave
        # its results on disk does not go on.
        self.assertNotIn("==>", run.stdout)

    def test_an_interrupted_run_keeps_the_results_of_the_steps_that_were_done(self):
        process = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(STUB_SLEEP="test ./... -count=1"),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        self.addCleanup(self.stop, process)
        # The first step is done when its result is on disk.
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline and not self.summary():
            time.sleep(0.05)
        self.assertTrue(self.summary(), "the first step left no result")
        # The run is interrupted while the second step runs.
        os.killpg(os.getpgid(process.pid), signal.SIGTERM)
        process.wait(timeout=60)
        lines = self.summary()
        self.assertTrue(lines, "the interrupted run lost the results of its steps")
        self.assertEqual(lines[0].split("\t")[0], "build", lines)
        self.assertEqual(lines[0].split("\t")[1], "0", lines)

    def stop(self, process):
        """The run of the test ends, and nothing of it stays behind."""
        if process.poll() is None:
            try:
                os.killpg(os.getpgid(process.pid), signal.SIGKILL)
            except OSError:
                pass
            process.wait(timeout=30)
        for stream in (process.stdout, process.stderr):
            if stream is not None:
                stream.close()

    def test_every_gate_is_a_gate_of_the_workflow(self):
        with open(WORKFLOW, encoding="utf-8") as handle:
            workflow = handle.read()
        for name, fragment in GATES:
            with self.subTest(gate=name):
                self.assertIn(
                    fragment,
                    workflow,
                    "the gate %s is not a gate of the CI" % name,
                )

    def test_every_job_of_the_workflow_is_accounted_for(self):
        # A job of the CI is either a local gate or a gate of the CI with a
        # reason: the local verification must not leave a job of the CI
        # unmentioned.
        with open(WORKFLOW, encoding="utf-8") as handle:
            workflow = handle.read()
        with open(VERIFY, encoding="utf-8") as handle:
            script = handle.read()
        jobs = ci_jobs(workflow)
        self.assertTrue(jobs, "the workflow of the CI has no job")
        for job in jobs:
            with self.subTest(job=job):
                self.assertIn(job, script, "the job %s is not accounted for" % job)


if __name__ == "__main__":
    unittest.main()
