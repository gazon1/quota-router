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
  - a run that is interrupted while a step runs keeps the result of the steps
    that were done, and the interrupted step leaves no result;
  - two runs at the same time keep the results of their own steps: no run
    changes the results of another one;
  - the local verification and the CI agree: every step of the verification is
    a gate of the job of the CI it belongs to, the CI runs that gate with the
    same command and in the same directory, every gate of the CI that is not
    run locally is documented with a reason, and every job of the CI is either
    a local gate or a job of the CI with a written reason.

That agreement has three sides and the tests read all of them: the jobs and
the commands of the workflow, the commands the script really runs, and the
expectations of this file. A change of one side without the other two fails
these tests: a step of the verification that is removed, a command that
changes, a directory that changes, a job of the CI that is added or moved, or
a job of the CI that is dropped from the list of the exclusions.

The agreement is about the commands and not about the environment: the CI
pins its tools and the local run uses the tools of the machine, and the
differences of the environment are written down in the script and in the
README.
"""
import glob
import os
import re
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
VERIFY = os.path.join(REPO, "scripts", "verify.sh")
WORKFLOW = os.path.join(REPO, ".github", "workflows", "ci.yml")

# The stub of a tool of the verification: it fails when its arguments match
# the pattern of the environment, and it waits when they match the other one.
# The tools of the gates are the real ones in the CI, and the gates themselves
# are proved there. The stub writes down every call it serves, so the tests can
# see which commands the verification really ran.
#
# A stub that waits says first that it started, so a test that interrupts a run
# knows that the step was running when the signal was sent: the event is
# written to a file of its own and the step does not report that it is over.
STUB = """#!/bin/sh
if [ -n "$STUB_LOG" ]; then
\tprintf '%s\\t%s\\n' "$PWD" "$*" >>"$STUB_LOG"
fi
if [ -n "$STUB_FAIL" ]; then
\tcase "$*" in
\t$STUB_FAIL) echo "the stub failed: $*" >&2; exit 3 ;;
\tesac
fi
if [ -n "$STUB_SLEEP" ]; then
\tcase "$*" in
\t$STUB_SLEEP)
\t\t# The step waits in the helper, which says that it started and
\t\t# opens the signal of the interruption: the shell that starts the
\t\t# step can leave that signal blocked, and a step that cannot hear
\t\t# it stays behind when the run is over.
\t\tif [ -n "$STUB_HELPER" ]; then
\t\t\t"$STUB_HELPER" "$*" &
\t\t\twait
\t\telse
\t\t\tsleep 120
\t\tfi ;;
\tesac
fi
exit 0
"""

# The helper of a stub that waits: it says that the step started, it opens
# the signal of the interruption and it waits. It is a program of its own and
# not a shell, because a shell cannot open a signal that the shell that
# started it left blocked.
HELPER = """#!@INTERPRETER@
import os
import signal
import sys
import time

signal.pthread_sigmask(signal.SIG_UNBLOCK, {signal.SIGTERM})
event = os.environ.get("STUB_EVENT")
if event:
    with open(event + ".tmp", "w") as handle:
        handle.write("%d\\t%s\\t%s\\n" % (os.getpid(), os.getcwd(), " ".join(sys.argv[1:])))
    os.rename(event + ".tmp", event)
time.sleep(120)
"""

# The steps of the verification, in the order the verification runs them: the
# gates of the CI in the order of the workflow. Every step names the job of
# the CI it is a gate of, the directory it runs in, and the command it runs.
GATES = (
    ("build", "build", ".", "env CGO_ENABLED=0 go build ./..."),
    ("gofmt", "checks", ".", "sh -c 'test -z \"$(gofmt -l .)\"'"),
    ("go vet", "checks", ".", "go vet ./..."),
    (
        "sqlc generate",
        "checks",
        ".",
        "env GOTOOLCHAIN=go1.27.5 "
        "go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate",
    ),
    (
        "sqlc generated code is up to date",
        "checks",
        ".",
        "sh -c 'test -z \"$(git status --porcelain -- internal/store/sqlc)\"'",
    ),
    ("go test", "checks", ".", "go test ./... -count=1"),
    (
        "the generated Bifrost configuration matches its source",
        "checks",
        ".",
        "go run ./cmd/bifrost-config --config deploy/bifrost-config.source.yaml "
        "--out deploy/bifrost-config.json --check",
    ),
    ("go test -race", "checks", ".", "go test -race ./... -count=1"),
    (
        "go vet (embedded module)",
        "checks",
        "deploy/bifrost-spike/embedded",
        "go vet ./...",
    ),
    (
        "go test (embedded module)",
        "checks",
        "deploy/bifrost-spike/embedded",
        "go test ./... -count=1",
    ),
    (
        "go test -race (embedded module)",
        "checks",
        "deploy/bifrost-spike/embedded",
        "go test -race ./... -count=1",
    ),
    (
        "staticcheck",
        "checks",
        ".",
        "env GOTOOLCHAIN=go1.27.5 "
        "go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...",
    ),
    (
        "govulncheck",
        "checks",
        ".",
        "go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...",
    ),
    (
        "the environment of the proofs",
        "proofs",
        ".",
        "uv sync --frozen --project deploy/bifrost_proofs",
    ),
    (
        "the tests of the proofs",
        "proofs",
        "deploy/bifrost_proofs",
        ".venv/bin/python -m pytest -q",
    ),
    (
        "the usage callback shim's tests",
        "shim",
        ".",
        "sh -c 'python3 -m unittest discover -s deploy -p \"test_*.py\"'",
    ),
    (
        "the tests of the filter (litellm-fit)",
        "shim",
        ".",
        "sh -c 'python3 -m unittest discover -s deploy/litellm-fit -p \"test_*.py\"'",
    ),
    (
        "the tests of the filter (litellm-filter)",
        "shim",
        ".",
        "sh -c 'python3 -m unittest discover -s deploy/litellm-filter -p \"test_*.py\"'",
    ),
    (
        "the tests of the spike (litellm-spike)",
        "shim",
        ".",
        "sh -c 'python3 -m unittest discover -s deploy/litellm-spike -p \"test_*.py\"'",
    ),
    (
        "the cross-boundary contract",
        "bifrost-contract",
        ".",
        "go test ./deploy/bifrost-spike/ -count=1",
    ),
    (
        "the harness of the proofs of the image",
        "bifrost-contract",
        ".",
        "deploy/bifrost_proofs/.venv/bin/python -m unittest discover "
        "-s deploy/bifrost-spike -p \"test_*.py\"",
    ),
    (
        "the reports of the proofs and the fixtures agree",
        "bifrost-contract",
        ".",
        "deploy/bifrost_proofs/.venv/bin/python deploy/bifrost-spike/preflight.py",
    ),
    (
        "shellcheck",
        "bifrost-path",
        ".",
        "shellcheck deploy/*.sh deploy/bifrost-spike/*.sh deploy/bifrost-bench/*.sh "
        "deploy/bifrost-rollout/*.sh scripts/*.sh deploy/backup-deployment.sh "
        "deploy/restore-deployment.sh deploy/rehearse-deployment-restore.sh",
    ),
    (
        "the rendered deployment",
        "bifrost-path",
        ".",
        "go test ./deploy/ -count=1 "
        "-run 'TestBifrostOverlayContract|TestTheDeploymentHasNoFloatingImageTag'",
    ),
)

# The steps of the verification, by name.
STEPS = tuple(gate[0] for gate in GATES)

# The jobs of the CI that are not run locally, and the reason of every one of
# them. A job of the CI that is neither a local gate nor in this list is a job
# nobody decided about, and the tests fail.
CI_ONLY = (
    ("deployment-filter", "the pinned image of LiteLLM (docker pull)"),
    (
        "alias-slice-request-scope",
        "the pinned image of LiteLLM (docker pull)",
    ),
    (
        "deployment-backup",
        "the image of the controller and the pinned image of the gateway "
        "(docker build, docker pull)",
    ),
    (
        "codex-router-hook",
        "the checkout of the pinned revision of the Codex Router and the pinned "
        "image of LiteLLM",
    ),
    ("ui", "the browser of the smoke test (playwright)"),
)

# The gates of a job of the CI that are not run locally, the name of the step
# of the workflow that runs them, and the words the verification has to say
# about them. The words are the proof that the exclusion is written down and
# not only decided.
EXCEPTIONS = (
    (
        "bifrost-contract",
        "The embedded gateway hook",
        "the race detector of the embedded module",
    ),
    (
        "bifrost-contract",
        "The pinned Codex Router forwards the decision headers",
        "the pinned revision of the Codex Router is a checkout of another repository",
    ),
)

# The markers of a block of the YAML: the command of the step is the text of
# the lines that follow.
BLOCKS = ("|", ">", "|-", ">-", "|+", ">+")

# An argument of the shell: a quoted word or a bare one.
ARGUMENT = r'"[^"]*"|\'[^\']*\'|\S+'


def read(path):
    """The text of a file of the repository."""
    with open(path, encoding="utf-8") as handle:
        return handle.read()


def normalize(text):
    """The text as one line: the spaces of the layout are not a difference."""
    return re.sub(r"\s+", " ", text).strip()


def unquoted(text):
    """The text without the quotes of the shell: the words are the words."""
    return normalize(text.replace('"', "").replace("'", ""))


def documentation(text):
    """The comments of a script as one text: the words the script says.

    A comment is written in the width of the file, so the words of a reason
    can be spread over several lines. The comments are read as one text, so
    a reason is found whatever the width of its lines is.
    """
    lines = []
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("#"):
            stripped = stripped.lstrip("#").strip()
            if stripped:
                lines.append(stripped)
    return normalize(" ".join(lines))


def command_of(raw):
    """The command of a step without the wrappers the shell needs.

    The verification writes a command the way the shell reads it: a program
    with its arguments, a program behind `sh -c`, an environment before a
    program. The command of the step is what the program is asked to do.
    """
    text = normalize(raw)
    if text.startswith("sh -c '") and text.endswith("'"):
        text = text[len("sh -c '") : -1]
    match = re.fullmatch(r'test -z "\$\((.*)\)"', text)
    if match:
        text = match.group(1)
    text = re.sub(r"^env\s+(?:[A-Za-z_][A-Za-z0-9_]*=\S+\s+)+", "", text)
    return normalize(text)


def arguments_of(command):
    """The arguments of the program of a command."""
    parts = command.split(None, 1)
    return parts[1] if len(parts) > 1 else ""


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


def ci_steps(text):
    """The steps of every job of the workflow.

    The workflow is read as the lines it is: a job is a key of the jobs
    mapping, a step is an item of the list of steps of a job, and the command
    of a step is the text of its run. The reader is small on purpose: it
    reads the shape of this workflow and not the shape of the YAML.
    """
    jobs = {}
    job = None
    step = None
    inside = False
    block = False
    for raw in text.splitlines():
        line = raw.rstrip()
        if not line.strip():
            continue
        indent = len(line) - len(line.lstrip(" "))
        content = line.strip()
        if block:
            if indent > 8:
                step["command"].append(content)
                continue
            block = False
        if content == "jobs:":
            inside = True
            continue
        if not inside:
            continue
        match = re.match(r"^  ([A-Za-z0-9_-]+):\s*$", line)
        if match:
            job = match.group(1)
            jobs[job] = []
            step = None
            continue
        if job is None:
            continue
        match = re.match(r"^      - (.*)$", line)
        if match:
            step = {"name": None, "directory": ".", "command": []}
            jobs[job].append(step)
            rest = match.group(1)
            if rest.startswith("name:"):
                step["name"] = rest[len("name:") :].strip()
            elif rest.startswith("run:"):
                value = rest[len("run:") :].strip()
                if value in BLOCKS:
                    block = True
                else:
                    step["command"].append(value)
            elif rest.startswith("working-directory:"):
                step["directory"] = rest[len("working-directory:") :].strip()
            continue
        match = re.match(r"^        ([A-Za-z0-9_-]+):(.*)$", line)
        if match and step is not None:
            key = match.group(1)
            value = match.group(2).strip()
            if key == "run":
                if value in BLOCKS:
                    block = True
                else:
                    step["command"].append(value)
            elif key == "working-directory":
                step["directory"] = value
    return jobs


def step_text(step):
    """The command of a step of the workflow, as one text."""
    lines = []
    for line in step["command"]:
        line = line.rstrip()
        if line.endswith("\\"):
            line = line[:-1].rstrip()
        if line:
            lines.append(line)
    return normalize(" ".join(lines))


def local_steps(text):
    """The steps the verification runs: the name, the directory, the command."""
    steps = []
    lines = text.splitlines()
    index = 0
    while index < len(lines):
        match = re.match(r"^run_step\s+(.*)$", lines[index])
        if match:
            chunk = match.group(1)
            while chunk.rstrip().endswith("\\"):
                chunk = chunk.rstrip()[:-1]
                index += 1
                chunk = chunk + " " + lines[index].strip()
            found = re.match(r"^(%s)\s+(%s)\s+(.*)$" % (ARGUMENT, ARGUMENT), chunk)
            if found:
                steps.append(
                    (
                        shlex.split(found.group(1))[0],
                        shlex.split(found.group(2))[0],
                        normalize(found.group(3)),
                    )
                )
        index += 1
    return steps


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
        self.log = os.path.join(self.work, "stub.log")
        # The event of a step that started: the stub writes it and the test
        # waits for it, so the test knows the step is running.
        self.event = os.path.join(self.work, "stub-event")
        # The helper of a stub that waits: it is a program of its own, so it
        # can open the signal of the interruption.
        self.helper = os.path.join(self.work, "stub-helper")
        with open(self.helper, "w", encoding="utf-8") as handle:
            handle.write(HELPER.replace("@INTERPRETER@", sys.executable))
        os.chmod(self.helper, 0o755)

    def write_stub(self, path):
        with open(path, "w", encoding="utf-8") as handle:
            handle.write(STUB)
        os.chmod(path, 0o755)

    def environment(self, **extra):
        environment = dict(os.environ)
        environment["PATH"] = self.bin + os.pathsep + environment["PATH"]
        # The summary of the run is the file of the test, so the test reads a
        # known path. A run that gets a summary of its own says so with an
        # empty VERIFY_RESULTS.
        environment.setdefault("VERIFY_RESULTS", self.results)
        # The helper of a stub that waits: the step waits in it.
        environment.setdefault("STUB_HELPER", self.helper)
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

    def lines_of(self, path):
        """The lines of a summary file."""
        if not path or not os.path.exists(path):
            return []
        with open(path, encoding="utf-8") as handle:
            return [line for line in handle.read().splitlines() if line.strip()]

    def results_of_file(self, path):
        """The exit code of every step of a summary file, by name."""
        results = {}
        for line in self.lines_of(path):
            name, code = line.split("\t")
            results[name] = code
        return results

    def summary_path_of(self, output):
        """The path of the summary the run of the verification named."""
        found = re.findall(r"the exit code of every step is in (\S+)", output)
        return found[-1] if found else ""

    def wait_for(self, predicate, timeout=60):
        """Wait for a condition, without guessing the moment it holds."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if predicate():
                return True
            time.sleep(0.05)
        return bool(predicate())

    def alive(self, pid):
        """Whether a process is running: a process that is over is not."""
        try:
            with open("/proc/%d/stat" % pid, encoding="utf-8") as handle:
                data = handle.read()
        except OSError:
            return False
        # The state of the process follows the name of it in the brackets.
        return data[data.rindex(")") + 1 :].split()[0] != "Z"

    def processes_of_group(self, group):
        """The processes of a process group that are still running."""
        found = []
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            try:
                with open("/proc/%s/stat" % entry, encoding="utf-8") as handle:
                    data = handle.read()
            except OSError:
                continue
            fields = data[data.rindex(")") + 1 :].split()
            if len(fields) < 3:
                continue
            if int(fields[2]) == group and fields[0] != "Z":
                found.append(int(entry))
        return sorted(found)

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
            env=self.environment(STUB_SLEEP="-l .", STUB_EVENT=self.event),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        self.addCleanup(self.stop, process)
        group = os.getpgid(process.pid)
        # The first step is done when its result is on disk.
        self.assertTrue(self.wait_for(lambda: self.summary()), "the first step left no result")
        self.assertEqual(self.results_of(), {"build": "0"}, self.summary())
        # The second step says that it started: the signal of the interruption
        # reaches a step that is running and not a step that has not begun.
        self.assertTrue(
            self.wait_for(lambda: os.path.exists(self.event)),
            "the second step did not start",
        )
        with open(self.event, encoding="utf-8") as handle:
            pid, directory, arguments = handle.read().rstrip("\n").split("\t")
        self.assertIsNone(process.poll(), "the run ended before it was interrupted")
        # The step that was running is running: the signal of the
        # interruption reaches a step that waits, not a step that is over.
        self.assertTrue(self.alive(int(pid)), "the step that waits is not running")
        self.assertNotIn(
            "gofmt",
            self.results_of(),
            "the step that was running left a result",
        )
        # The run is interrupted while the second step runs.
        os.killpg(group, signal.SIGTERM)
        process.wait(timeout=60)
        lines = self.summary()
        self.assertTrue(lines, "the interrupted run lost the results of its steps")
        self.assertEqual(lines, ["build\t0"], lines)
        # The step that was running was not done, so it has no result.
        self.assertNotIn("gofmt", self.results_of(), lines)
        # Nothing of the interrupted step is left behind. The signal is
        # delivered by the kernel and the processes of the group go away on
        # their own, so the test waits for them with a bound instead of
        # looking at the very first moment after the signal.
        self.assertTrue(
            self.wait_for(lambda: not self.alive(int(pid)), timeout=30),
            "the interrupted step is still running: %s" % pid,
        )
        self.assertTrue(
            self.wait_for(lambda: not self.processes_of_group(group), timeout=30),
            "the interrupted run left processes behind: %s"
            % self.processes_of_group(group),
        )

    def test_the_summary_of_a_run_is_a_file_of_its_own(self):
        """Every run writes its results to a file of its own.

        Two runs at the same time would write the same file and one run
        would change the results of the other one, so the name of the file
        carries the identity of the run.
        """
        first = self.run_verify(VERIFY_RESULTS="")
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        path = self.summary_path_of(first.stdout)
        self.assertTrue(path, first.stdout)
        self.assertNotEqual(path, self.results, "the run wrote the summary of the test")
        self.assertTrue(os.path.isfile(path), path)
        self.assertEqual(len(self.lines_of(path)), len(STEPS), path)
        second = self.run_verify(VERIFY_RESULTS="")
        self.assertEqual(second.returncode, 0, second.stdout + second.stderr)
        other = self.summary_path_of(second.stdout)
        self.assertTrue(other, second.stdout)
        self.assertNotEqual(other, path, "two runs wrote the same summary")

    def test_two_runs_at_the_same_time_keep_their_own_results(self):
        """A run that fails does not change the results of another run."""
        first = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(VERIFY_RESULTS=""),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        second = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(STUB_FAIL="test ./... -count=1", VERIFY_RESULTS=""),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        out_first, err_first = first.communicate(timeout=300)
        out_second, err_second = second.communicate(timeout=300)
        self.assertEqual(first.returncode, 0, out_first + err_first)
        self.assertEqual(second.returncode, 1, out_second + err_second)
        path_first = self.summary_path_of(out_first)
        path_second = self.summary_path_of(out_second)
        self.assertNotEqual(
            path_first,
            path_second,
            "the two runs wrote the same summary",
        )
        results_first = self.results_of_file(path_first)
        results_second = self.results_of_file(path_second)
        self.assertEqual(len(results_first), len(STEPS), results_first)
        self.assertEqual(len(results_second), len(STEPS), results_second)
        # The run that failed is the one that names the failed step, and the
        # other run is not touched by it.
        self.assertEqual(results_second["go test"], "3", results_second)
        self.assertIn("go test", out_second)
        for name, code in results_first.items():
            self.assertEqual(code, "0", "the failed run changed %s" % name)

    def test_an_interrupted_run_does_not_change_the_results_of_another_run(self):
        """A run that is interrupted does not change the results of another run."""
        mine = os.path.join(self.work, "mine.txt")
        theirs = os.path.join(self.work, "theirs.txt")
        interrupted = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(
                VERIFY_RESULTS=mine,
                STUB_SLEEP="-l .",
                STUB_EVENT=self.event,
            ),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        self.addCleanup(self.stop, interrupted)
        other = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(VERIFY_RESULTS=theirs),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.assertTrue(
            self.wait_for(lambda: os.path.exists(self.event)),
            "the interrupted run did not start its second step",
        )
        out, err = other.communicate(timeout=300)
        self.assertEqual(other.returncode, 0, out + err)
        os.killpg(os.getpgid(interrupted.pid), signal.SIGTERM)
        interrupted.wait(timeout=60)
        # The interrupted run keeps the result of the step that was done.
        self.assertEqual(self.results_of_file(mine), {"build": "0"}, self.lines_of(mine))
        # The other run kept the results of all of its steps.
        results = self.results_of_file(theirs)
        self.assertEqual(len(results), len(STEPS), results)
        for name, code in results.items():
            self.assertEqual(code, "0", "the interrupted run changed %s" % name)

    def test_a_run_that_cannot_write_its_summary_leaves_the_other_runs_alone(self):
        """A run with a summary it cannot write does not touch another run."""
        blocked = os.path.join(self.work, "blocked")
        os.makedirs(blocked)
        theirs = os.path.join(self.work, "theirs.txt")
        broken = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(VERIFY_RESULTS=blocked),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        other = subprocess.Popen(
            [self.script],
            cwd=self.work,
            env=self.environment(VERIFY_RESULTS=theirs),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        out_broken, err_broken = broken.communicate(timeout=300)
        out_other, err_other = other.communicate(timeout=300)
        self.assertNotEqual(broken.returncode, 0, out_broken)
        self.assertIn("cannot write its summary", err_broken)
        self.assertEqual(other.returncode, 0, out_other + err_other)
        results = self.results_of_file(theirs)
        self.assertEqual(len(results), len(STEPS), results)
        for name, code in results.items():
            self.assertEqual(code, "0", "the broken run changed %s" % name)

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

    # The agreement between the workflow, the script and these expectations.

    def test_the_steps_of_the_verification_are_the_expected_steps(self):
        """Every step of the script is the step these tests expect.

        A step that is removed from the script, a command that changes and a
        directory that changes are all a difference between the script and the
        expectations, and the expectations are the contract of the local
        verification.
        """
        steps = local_steps(read(VERIFY))
        self.assertEqual(
            [step[0] for step in steps],
            list(STEPS),
            "the steps of the verification are not the steps of the CI",
        )
        for (name, job, directory, command), step in zip(GATES, steps):
            with self.subTest(step=name):
                self.assertEqual(step[1], directory, "the directory of %s" % name)
                self.assertEqual(step[2], normalize(command), "the command of %s" % name)

    def test_every_step_is_a_gate_of_its_job_of_the_workflow(self):
        """Every local step is a gate of the job of the CI it names.

        The command of the job of the CI has to carry the command of the
        local step, and the CI has to run it in the same directory. A gate of
        the CI that changed its command, or a gate whose directory changed,
        is found here.
        """
        jobs = ci_steps(read(WORKFLOW))
        for name, job, directory, command in GATES:
            with self.subTest(step=name):
                self.assertIn(job, jobs, "the job %s is not a job of the CI" % job)
                text = command_of(command)
                matching = [
                    step
                    for step in jobs[job]
                    if step["directory"] == directory and text in step_text(step)
                ]
                self.assertTrue(
                    matching,
                    "the gate %s of the job %s is not a gate of the CI" % (name, job),
                )

    def test_every_gate_of_the_workflow_that_is_not_local_is_documented(self):
        """A gate of the CI that is not run locally has to be written down.

        The gates of a local job that the local run leaves out are the
        exceptions of the agreement, and every one of them is named here with
        the words the verification says about it.
        """
        jobs = ci_steps(read(WORKFLOW))
        local = {}
        for name, job, directory, command in GATES:
            local.setdefault(job, []).append((directory, command_of(command)))
        expected = {}
        for job, step, words in EXCEPTIONS:
            expected[(job, step)] = words
        for job, steps in local.items():
            for step in jobs[job]:
                text = step_text(step)
                if not text:
                    # A step without a command is a checkout of the sources.
                    continue
                matched = [
                    directory
                    for directory, command in local[job]
                    if directory == step["directory"] and command in text
                ]
                if matched:
                    continue
                key = (job, step["name"])
                with self.subTest(job=job, step=step["name"]):
                    self.assertIn(
                        key,
                        expected,
                        "the gate %s of the job %s is neither run locally nor "
                        "documented" % (step["name"], job),
                    )
                    self.assertTrue(
                        expected[key] in documentation(read(VERIFY)),
                        "the verification does not say why the gate %s of the job %s "
                        "is not run locally" % (step["name"], job),
                    )
        for (job, step) in expected:
            with self.subTest(job=job, step=step):
                names = [entry["name"] for entry in jobs.get(job, [])]
                self.assertIn(
                    step,
                    names,
                    "the gate %s of the job %s is not a gate of the CI any more"
                    % (step, job),
                )

    def test_every_job_of_the_workflow_is_accounted_for(self):
        """Every job of the CI is a local gate or a job of the CI with a reason.

        A job of the CI that is added is a job nobody decided about: the
        tests fail until it is a local gate or an exclusion with its reason.
        """
        jobs = ci_jobs(read(WORKFLOW))
        self.assertTrue(jobs, "the workflow of the CI has no job")
        local = set(gate[1] for gate in GATES)
        excluded = set(job for job, reason in CI_ONLY)
        for job in jobs:
            with self.subTest(job=job):
                self.assertTrue(
                    job in local or job in excluded,
                    "the job %s is not accounted for" % job,
                )
        for job, reason in CI_ONLY:
            with self.subTest(job=job):
                self.assertIn(job, jobs, "the job %s is not a job of the CI" % job)
                self.assertTrue(reason, "the job %s has no reason" % job)

    def test_the_jobs_of_the_ci_only_are_documented_in_the_verification(self):
        """The exclusion of a job of the CI is written down where it is run.

        The name of the job and the reason of the exclusion are both in the
        script of the verification, so a job that is dropped from the list of
        the exclusions is found here.
        """
        script = documentation(read(VERIFY))
        for job, reason in CI_ONLY:
            with self.subTest(job=job):
                self.assertTrue(job in script, "the job %s is not named" % job)
                self.assertTrue(
                    reason in script, "the reason of %s is not written" % job
                )

    def test_the_verification_runs_the_commands_of_the_workflow(self):
        """The verification really runs the commands the CI runs.

        The stubs of the tools write down every call they serve, so the run of
        the verification is compared with the commands of the workflow: a
        step that runs another command, or another directory, is found here
        even when the stubs all succeed.
        """
        run = self.run_verify(STUB_LOG=self.log)
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        served = []
        if os.path.exists(self.log):
            with open(self.log, encoding="utf-8") as handle:
                for line in handle.read().splitlines():
                    if not line.strip():
                        continue
                    directory, arguments = line.split("\t", 1)
                    served.append((os.path.relpath(directory, self.work), unquoted(arguments)))
        expected = [
            (
                directory,
                unquoted(self.expand(arguments_of(command_of(command)), directory)),
            )
            for name, job, directory, command in GATES
        ]
        self.assertEqual(
            served,
            expected,
            "the verification did not run the commands of the workflow",
        )

    def test_the_differences_of_the_environment_are_written_down(self):
        """The pins of the CI and the tools of the local run are named.

        The commands of the local run are the commands of the CI, and the
        other tests prove it. The environment is not the same: the CI pins
        uv, Python and ShellCheck, and the local run uses the tools of the
        machine of the operator. The difference is written down in the script
        and in the README, so a local run is never read as a run of the CI.
        """
        workflow = read(WORKFLOW)
        script = read(VERIFY)
        stated = documentation(script)
        readme = read(os.path.join(REPO, "README.md"))
        # The pins of the CI, read from the CI.
        uv = re.search(r"uv==([0-9][0-9.]*)", workflow)
        python = re.search(r'python-version:\s*"([0-9][0-9.]*)"', workflow)
        shellcheck = re.search(r"version=(v[0-9][0-9.]*)", workflow)
        for pin in (uv, python, shellcheck):
            self.assertIsNotNone(pin, "the CI does not pin a tool any more")
        pins = ("uv==%s" % uv.group(1), python.group(1), shellcheck.group(1))
        for pin in pins:
            with self.subTest(pin=pin):
                self.assertIn(pin, stated, "the script does not name %s" % pin)
                self.assertIn(pin, readme, "the README does not name %s" % pin)
        # The local run installs nothing and changes nothing of the machine.
        for tool in ("pip install", "curl ", "wget ", "apt-get", "brew ", "npm install"):
            with self.subTest(tool=tool):
                self.assertNotIn(
                    tool,
                    script,
                    "the local run changes the machine of the operator: %s" % tool,
                )

    def expand(self, arguments, directory):
        """The arguments of a command as the shell hands them to the program.

        A pattern that names a file of the tree of the test is the name of
        that file: the shell expands it before the program is started.
        """
        words = []
        base = os.path.join(self.work, directory)
        for word in arguments.split(" "):
            if not word:
                continue
            if any(character in word for character in "*?["):
                matches = sorted(glob.glob(os.path.join(base, word)))
                if matches:
                    words.extend(os.path.relpath(match, base) for match in matches)
                    continue
            words.append(word)
        return " ".join(words)


if __name__ == "__main__":
    unittest.main()
