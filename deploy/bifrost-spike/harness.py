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
import datetime
import json
import os
import re
import shutil
import socket
import subprocess
import sys

try:
    import httpx
except ImportError:  # the proofs need httpx, the tests of the harness do not
    httpx = None

# The proofs talk to the gateway and to the double of the Controller with
# httpx. A proof that runs without it says so at once and does not fail
# later with a name that means nothing.
HAS_HTTPX = httpx is not None

# The commands of the proofs are bounded in time.
DOCKER_TIMEOUT = 60
DOCKER_RUN_TIMEOUT = 180
HTTP_TIMEOUT = 20.0

# The attempts of a proof to get a port of its own. The number is bounded:
# a proof that cannot get a port fails and does not wait.
PORT_ATTEMPTS = 3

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
    "refused",
)

# The stable codes of the state of the spool. The reason is always one of
# them, and the reason of a refusal is empty when nothing was refused: the
# codes are the contract of the status, and a status that carries another one
# is not the status of this spool.
#
# The codes of the bounds ("max_events" and "max_bytes") are the codes of a
# spool that refused a record: a usage event that was not recorded is a loss,
# and the loss keeps the spool unhealthy. The code "refused" is the code of
# a refusal whose bound is not known.
SPOOL_REASON_CODES = (
    "ok",
    "max_events",
    "max_bytes",
    "refused",
    "backlog",
    "dead_letter",
    "corrupt",
    "uncertain",
    "storage_error",
    "recovery_error",
    "delivery_error",
)
SPOOL_REFUSAL_CODES = ("", "max_events", "max_bytes")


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


class Ports:
    """The ports of one run of a proof.

    A port of the loopback is not free because nothing holds it: the
    kernel hands the same number to the next caller that asks for one,
    and the caller that asked before has already let it go. The harness
    holds every port it names with a socket until the proof releases it,
    so two ports of one run are never the same number and no other
    process takes one of them while it is held.

    The port is released before the thing that uses it starts, because
    that thing has to bind the port itself. The window between the
    release and the bind is the race of the ports, and the proof closes
    it: it proves that the port was free, that the thing it started
    listens on it and that the thing is still running.
    """

    def __init__(self):
        self._held = {}

    def reserve(self):
        """Hold a port of the loopback and answer its number."""
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            sock.bind(("127.0.0.1", 0))
            sock.listen(1)
        except OSError:
            sock.close()
            raise
        port = sock.getsockname()[1]
        self._held[port] = sock
        return port

    def release(self, port):
        """Give a reserved port back to the system."""
        sock = self._held.pop(port, None)
        if sock is None:
            return
        try:
            sock.close()
        except OSError:
            pass

    def release_all(self):
        """Give every reserved port back to the system."""
        for port in list(self._held):
            self.release(port)


def port_is_free(port):
    """Tell whether nothing listens on the port of the loopback."""
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.settimeout(1.0)
        return sock.connect_ex(("127.0.0.1", port)) != 0


def with_a_port(ports, attempt, attempts=PORT_ATTEMPTS, cleanup=None):
    """Start a thing on a port of its own and answer the port and the failure.

    The attempt is a function of a port: it starts the thing on that
    port and answers a pair, the verdict and the evidence. A port that
    was taken between the release of the reservation and the start of
    the thing is a conflict and not a proof: the attempt fails, the
    resources of the attempt are removed and the next port is tried.
    The attempts are bounded, so a proof that cannot get a port fails
    instead of waiting for a port that may never come.
    """
    detail = "no attempt was made"
    for _ in range(max(1, attempts)):
        port = ports.reserve()
        ports.release(port)
        if not port_is_free(port):
            detail = "the port %d was taken before the start" % port
            continue
        try:
            ok, detail = attempt(port)
        except Exception as err:  # noqa: BLE001 - the proof decides what to do
            ok, detail = False, "the attempt on the port %d failed: %s" % (port, err)
        if ok:
            return port, True, detail
        if cleanup is not None:
            cleanup()
    return 0, False, detail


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

    The status is a structure: a healthy flag, nine counters and the codes of
    the state. A status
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
    if document.get("reason") not in SPOOL_REASON_CODES:
        raise ReadError("the status of the spool has no known reason code")
    if document.get("refused_reason") not in SPOOL_REFUSAL_CODES:
        raise ReadError("the status of the spool has no known refusal code")
    # The count of the refusals and the code of the bound belong to each
    # other: a count without a code and a code without a count are both a
    # state that cannot be read.
    refused = document["refused"]
    refusal_code = document["refused_reason"]
    if refused == 0 and refusal_code != "":
        raise ReadError("the status of the spool carries the code of a refusal without a refusal")
    if refused > 0 and refusal_code == "":
        raise ReadError("the status of the spool carries refusals without the code of the bound")
    # A spool that refused a record lost a usage event, and it is not
    # healthy: a status that says otherwise hides the loss.
    if refused > 0 and healthy:
        raise ReadError("the status of the spool is healthy and holds %d refusals" % refused)
    if refused > 0 and document["reason"] == "ok":
        raise ReadError("the status of the spool says ok and holds %d refusals" % refused)
    # The flag of the health and the code of the state say the same thing: a
    # status that disagrees with itself is not a status of a spool.
    if healthy and document["reason"] != "ok":
        raise ReadError("the status of the spool is healthy and its reason is %r" % document["reason"])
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
    if not isinstance(call.get("authorized"), bool):
        # The double answers whether the call carried the credential of the
        # run and keeps the credential itself nowhere.
        return "the call has no answer about the credential"
    return ""


class HttpClient:
    """The HTTP client of the proofs.

    The client is httpx: the proofs do not carry a hand written HTTP client
    of their own, and a request that failed is a request with the status
    zero and an error, not an exception that hides the rest of the proof.

    Every request is bounded in time. The client carries the timeout of the
    proofs and a request that names another timeout uses that one. A request
    that names no timeout at all never runs without one: httpx reads a
    timeout of None as no timeout at all, and a proof that waits for an
    answer that never comes must not wait for it.
    """

    def __init__(self, timeout=HTTP_TIMEOUT):
        if httpx is None:
            raise RuntimeError(
                "the proofs of the image need httpx: install the requirements of the proofs")
        self.timeout = timeout
        self.client = httpx.Client(timeout=timeout, trust_env=False)

    def request(self, method, url, body=None, headers=None, timeout=None):
        """Answer the status, the body and the error of a request."""
        content = None if body is None else json.dumps(body).encode()
        request_headers = {"Content-Type": "application/json"}
        request_headers.update(headers or {})
        limit = self.timeout if timeout is None else timeout
        try:
            response = self.client.request(
                method, url, content=content, headers=request_headers, timeout=limit
            )
        except httpx.TimeoutException as err:
            return 0, b"", "the request to %s timed out after %ss: %s" % (url, limit, err or "timeout")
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
    """Stop a process of the harness and report a process that would not stop.

    A process can end between the moment the harness looks at it and the
    moment it stops it: a process that ended is not a failure of the
    proof, and the error of a process that is already gone says nothing
    about the proof either. The report of a problem is for a process that
    is really still there and does not stop.
    """
    if process is None:
        return
    try:
        if process.poll() is not None:
            return
        process.terminate()
    except OSError as err:
        # The process ended between the two calls.
        if process.poll() is None:
            problem("the process %s could not be stopped: %s" % (process.pid, err))
        return
    try:
        process.wait(timeout=10)
    except subprocess.TimeoutExpired:
        try:
            process.kill()
        except OSError:
            pass
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            problem("the double of the Controller did not stop")


def remove_work(path, problem=None):
    """Remove the directory of a run and report what could not be removed.

    The removal of a directory that cannot be removed is a problem of the
    harness and not a detail that is swallowed: a run that leaves its
    directory behind is a run that is not over.
    """
    if not path or not os.path.isdir(path):
        return
    try:
        shutil.rmtree(path)
    except OSError as err:
        message = "the directory of the run %s was not removed: %s" % (path, err)
        if problem is not None:
            problem(message)
        else:
            print("HARNESS PROBLEM: %s" % message, file=sys.stderr, flush=True)


def cleanup_steps(steps, problem):
    """Run the steps of a cleanup and report the ones that failed.

    A cleanup runs on a proof that failed already, so a step that fails
    must not stop the other steps: every resource the proof took has to
    be given back. The failure of a step is a problem of the harness and
    not the reason the proof failed, so it never hides it.
    """
    for name, step in steps:
        try:
            step()
        except Exception as err:  # noqa: BLE001 - the cleanup goes on
            problem("the cleanup of the %s failed: %r" % (name, err))


def parse_docker_timestamp(text):
    """The moment of a Docker timestamp, in seconds, or None.

    Docker writes the moment the start of a container in RFC 3339 with
    nanoseconds: 2026-12-14T05:27:33.123456789Z. A timestamp that cannot
    be read is not a moment: the answer is None and not zero, because a
    zero is a moment and would compare with every status of the spool.
    """
    if not text:
        return None
    moment = text.strip()
    if moment.endswith("Z"):
        moment = moment[:-1] + "+00:00"
    # The nanoseconds of Docker are more than the microseconds of Python.
    moment = re.sub(r"(\.\d{6})\d+", r"\1", moment)
    try:
        parsed = datetime.datetime.fromisoformat(moment)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=datetime.timezone.utc)
    return parsed.timestamp()
