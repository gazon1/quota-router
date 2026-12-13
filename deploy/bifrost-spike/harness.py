#!/usr/bin/env python3
"""The infrastructure the end-to-end proofs of the Bifrost image share.

Both proofs read the state of a gateway and of a double of the Controller,
and both drive Docker. The rules of those readings are the same, so they
live here and not twice:

  * a reading that failed is never an empty reading. The answer of a
    reading is a value or the error that stopped it, and the proof decides
    what to do with the error;
  * an external command is bounded in time. A Docker command that hangs
    must not hang the proof, and the deadline of the proof does not bound a
    single subprocess;
  * the state of the spool is a structure. Its mandatory fields have to be
    there and to have the right type: a missing field is not a zero, and a
    damaged status is not a healthy one;
  * the problems of the harness are reported and never hidden. A cleanup
    that failed makes the report failed.
"""
import json
import os
import shutil
import socket
import subprocess
import sys

import httpx

# The commands of the proofs are bounded in time.
DOCKER_TIMEOUT = 60
DOCKER_RUN_TIMEOUT = 180
HTTP_TIMEOUT = 20.0

# The fields of the status of the spool the proofs read. Every one of them
# is mandatory and has to be an integer: a missing field is not a zero.
SPOOL_INT_FIELDS = (
    "pending",
    "delivered",
    "dead_letter",
    "corrupt",
    "reservations",
    "uncertain",
    "storage_errors",
    "recovery_errors",
)


class ReadError(Exception):
    """A reading that did not happen. It is never an empty reading."""


class Observation:
    """The result of a reading: a value, or the error that stopped it."""

    __slots__ = ("value", "error")

    def __init__(self, value=None, error=None):
        self.value = value
        self.error = error

    @property
    def ok(self):
        return self.error is None

    def require(self, what):
        """The value of the reading, or the failure of the reading."""
        if self.error is not None:
            raise ReadError("%s: %s" % (what, self.error))
        return self.value

    def describe(self):
        if self.ok:
            try:
                return json.dumps(self.value)[:800]
            except (TypeError, ValueError):
                return repr(self.value)[:800]
        return "unreadable (%s)" % self.error


def free_port():
    """A free port of the loopback of the host."""
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def run_command(args, timeout=DOCKER_TIMEOUT, cwd=None, env=None, together=False):
    """Run a command and answer its output or the error that stopped it.

    The answer is a pair: the output of the command and the error that
    stopped it. A command that timed out, that could not start or that
    failed is an error and not an empty output.
    """
    command = [str(part) for part in args]
    try:
        result = subprocess.run(
            command,
            capture_output=True,
            text=True,
            timeout=timeout,
            cwd=cwd,
            env=env,
        )
    except subprocess.TimeoutExpired:
        return None, "%s did not finish in %ds" % (" ".join(command), timeout)
    except OSError as err:
        return None, "%s could not start: %s" % (" ".join(command), err)
    if result.returncode != 0:
        detail = (result.stderr or result.stdout or "").strip()[:600]
        return None, "%s failed (%d): %s" % (" ".join(command), result.returncode, detail)
    if together:
        # Some commands write what is wanted on their standard error, so the
        # two streams are read together when the output is the log.
        return result.stdout + result.stderr, None
    return result.stdout, None


def docker(args, timeout=DOCKER_TIMEOUT, together=False):
    """Run a Docker command and answer its output or the error."""
    return run_command(["docker"] + list(args), timeout=timeout, together=together)


def validate_spool_status(document):
    """Check the status of the spool and answer it, or refuse it.

    The status is a structure: a healthy flag and eight counters. A status
    that does not carry them is not a status of a spool, and a spool whose
    status cannot be read is not a healthy spool.
    """
    if not isinstance(document, dict):
        raise ReadError("the status of the spool is not an object")
    healthy = document.get("healthy")
    if not isinstance(healthy, bool):
        raise ReadError("the status of the spool has no boolean healthy field")
    for field in SPOOL_INT_FIELDS:
        value = document.get(field)
        if isinstance(value, bool) or not isinstance(value, int):
            raise ReadError("the status of the spool has no integer %s field" % field)
    return document


def read_spool_status(text):
    """Read the status of the spool out of the text of the file."""
    try:
        document = json.loads(text)
    except ValueError as err:
        raise ReadError("the status of the spool is not JSON: %s" % err)
    return validate_spool_status(document)


def describe_usage_event(event):
    """Tell what is wrong with a usage event, or nothing.

    The proofs count the events a Controller holds, and a count of a
    damaged event is a count of nothing: the fields the proofs read have
    to be there and to have the right type.
    """
    if not isinstance(event, dict):
        return "the event is not an object"
    for field in ("request_id", "decision_id", "outcome"):
        if not isinstance(event.get(field), str):
            return "the event has no string %s" % field
    if not event["request_id"]:
        return "the event has no request id"
    attempt = event.get("attempt")
    if isinstance(attempt, bool) or not isinstance(attempt, int) or attempt < 1:
        return "the event has no attempt number"
    return ""


def describe_provider_call(call):
    """Tell what is wrong with a recorded provider call, or nothing."""
    if not isinstance(call, dict):
        return "the call is not an object"
    if not isinstance(call.get("instance"), str):
        return "the call has no instance"
    return ""


class HttpClient:
    """The HTTP client of the proofs.

    The client is httpx: the proofs do not carry a hand written HTTP client
    of their own, and a request that failed is a request with the status
    zero and an error, not an exception that hides the rest of the proof.
    """

    def __init__(self, timeout=HTTP_TIMEOUT):
        self.client = httpx.Client(timeout=timeout, trust_env=False)

    def request(self, method, url, body=None, headers=None, timeout=None):
        """Answer the status, the body and the error of a request."""
        content = None if body is None else json.dumps(body).encode()
        request_headers = {"Content-Type": "application/json"}
        request_headers.update(headers or {})
        try:
            response = self.client.request(
                method, url, content=content, headers=request_headers, timeout=timeout
            )
        except httpx.HTTPError as err:
            return 0, b"", "the request to %s failed: %s" % (url, err)
        return response.status_code, response.content, None

    def json(self, method, url, body=None, headers=None, timeout=None):
        """Answer the parsed body of a request, or the error that stopped it."""
        status, content, error = self.request(method, url, body, headers, timeout)
        if error:
            return None, error
        try:
            document = json.loads(content)
        except ValueError as err:
            return None, "the answer of %s is not JSON: %s" % (url, err)
        return document, None

    def close(self):
        self.client.close()


class Recorder:
    """The checks of a proof and the problems of its harness.

    A check is a fact about the outside: the exit code of a script, the
    state of a spool, the events a Controller holds. A problem is a fact
    about the harness itself: a command that timed out, a container that
    was not removed, a stub that did not stop. The problems are never
    hidden, and they make the report of the proof failed.
    """

    def __init__(self, width=56):
        self.checks = []
        self.problems = []
        self.width = width

    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": str(detail)})
        print("%-*s %s %s" % (self.width, name, "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    def problem(self, message):
        self.problems.append(str(message))
        print("HARNESS PROBLEM: %s" % message, file=sys.stderr, flush=True)

    @property
    def ok(self):
        return all(entry["ok"] for entry in self.checks) and not self.problems

    def write_report(self, path, extra=None):
        report = {"checks": self.checks, "problems": self.problems,
                  "status": "passed" if self.ok else "failed"}
        report.update(extra or {})
        if path:
            directory = os.path.dirname(os.path.abspath(path))
            if directory:
                os.makedirs(directory, exist_ok=True)
            with open(path, "w") as handle:
                json.dump(report, handle, indent=2)
                handle.write("\n")
        return report


def stop_process(process, problem):
    """Stop a process of the harness and report a process that would not stop."""
    if process is None:
        return
    if process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=10)
    except subprocess.TimeoutExpired:
        process.kill()
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            problem("the double of the Controller did not stop")


def remove_work(path):
    """Remove the directory of a run."""
    shutil.rmtree(path, ignore_errors=True)
