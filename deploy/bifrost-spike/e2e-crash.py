#!/usr/bin/env python3
"""Prove the crash matrix of the durable usage spool against the image.

The proof kills the gateway of the image at the points of the state machine
where a crash changes what the spool holds, and it looks at the state of the
spool after the restart:

  * a crash after the admission and before the confirmed arming leaves no
    usage event: the attempt never reached a provider;
  * a crash after the confirmed arming and before the terminal event leaves
    exactly one ambiguous event and no second provider call;
  * a crash after the durable write of the event and before the removal of
    the reservation delivers the event exactly once and drops the
    reservation;
  * a crash while the Controller is unavailable leaves the event on the
    volume and delivers it exactly once after the Controller is back.

Every case ends in a terminal state and not in a moment: the events of the
decision are delivered, the spool holds no record that waits, the status of
the spool agrees with the records of the disk and the spool is healthy. The
proof waits for that state with a deadline and reports the state it stopped
in when the state does not come: the log of the gateway, the state of the
Controller and the state of the spool are the three halves of the proof.

A reading that failed is never an empty reading. The proof does not accept
an unreadable spool as an empty spool and does not accept an unreadable
Controller as a Controller without events: an unknown state is a failure of
the proof and not a result of the case.

The crash is a kill of the process and not a graceful restart: the graceful
restart is proven by e2e-published.py, and a graceful stop flushes what a
crash leaves behind.

The number of the provider calls is read from the double of the proof, so a
case cannot pass by not dispatching at all.
"""
import argparse
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time

import httpx

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFIG = os.path.join(REPO, "deploy", "bifrost-config.json")
STUB = os.path.join(REPO, "deploy", "bifrost-spike", "stub.py")
VIRTUAL_KEY = "sk-bf-e2e-test-key"
CONTROLLER_TOKEN = "e2e-controller-token"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"
# The gateway says in its log that it reached the seam of the crash. The
# proof waits for that line: the crash happens at a named point of the state
# machine and not at an arbitrary moment of the attempt.
CRASH_MARKER = "the crash point"

# The commands of the proof are bounded in time: a docker command that hangs
# must not hang the proof of the crash.
DOCKER_TIMEOUT = 60
DOCKER_RUN_TIMEOUT = 180
HTTP_TIMEOUT = 20.0

# The fields of the status of the spool the proof reads. Every one of them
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
            return json.dumps(self.value)[:800]
        return "unreadable (%s)" % self.error


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def run_docker(args, timeout=DOCKER_TIMEOUT, together=False):
    """Run a docker command and answer its output or the error that stopped it."""
    command = ["docker"] + list(args)
    try:
        result = subprocess.run(command, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        return None, "docker %s did not finish in %ds" % (" ".join(args), timeout)
    except OSError as err:
        return None, "docker %s could not start: %s" % (" ".join(args), err)
    if result.returncode != 0:
        detail = (result.stderr or result.stdout or "").strip()[:600]
        return None, "docker %s failed (%d): %s" % (" ".join(args), result.returncode, detail)
    if together:
        # The log of the gateway is written on its standard error, so the
        # two streams are read together when the log is what is wanted.
        return result.stdout + result.stderr, None
    return result.stdout, None


def validate_spool_status(document):
    """Check the status of the spool and answer it, or refuse it."""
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


class Client:
    """The HTTP client of the proof.

    The client is httpx: the proof does not carry a hand written HTTP client
    of its own, and the answer of the API is parsed as JSON or refused.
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


class Proof:
    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.checks = []
        self.problems = []
        self.work = tempfile.mkdtemp(prefix="bifrost-crash-")
        self.container = ""
        self.containers = []
        self.stub = None
        self.stub_port = free_port()
        self.gateway_port = free_port()
        self.client = Client()

    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": str(detail)})
        print("%-56s %s %s" % (name, "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    def problem(self, message):
        """A problem of the harness itself: it is reported and never hidden."""
        self.problems.append(str(message))
        print("HARNESS PROBLEM: %s" % message, file=sys.stderr, flush=True)

    def cleanup(self):
        """Remove what the proof left behind and report what it could not remove."""
        for container in self.containers:
            _stdout, error = run_docker(["rm", "-f", container])
            if error:
                self.problem("the container %s was not removed: %s" % (container, error))
        if self.stub is not None:
            self.stub.terminate()
            try:
                self.stub.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.stub.kill()
                try:
                    self.stub.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    self.problem("the double of the Controller did not stop")
        shutil.rmtree(self.work, ignore_errors=True)
        self.client.close()

    # The gateway of the run and the double of the Controller talk over the
    # loopback of the host, so the container shares the network of the host.
    def gateway_url(self):
        return "http://127.0.0.1:%d" % self.gateway_port

    def stub_url(self, path):
        return "http://127.0.0.1:%d%s" % (self.stub_port, path)

    def config(self, work):
        """Write the configuration of the run into the volume of the gateway.

        The generated configuration is the one of the deployment: the proof
        changes the addresses of the run and nothing else.
        """
        with open(CONFIG) as handle:
            document = json.load(handle)
        plugin = document["plugins"][0]
        plugin["config"]["controller_url"] = "http://127.0.0.1:%d" % self.stub_port
        plugin["config"]["usage_url"] = "http://127.0.0.1:%d/v1/usage" % self.stub_port
        for instance in document["providers"].values():
            instance["network_config"]["base_url"] = "http://127.0.0.1:%d/a" % self.stub_port
            instance["network_config"]["allow_private_network"] = True
        with open(os.path.join(work, "config.json"), "w") as handle:
            json.dump(document, handle, indent=2)

    def start_container(self, work, crash_point=""):
        """Start the gateway, with the seam of the crash when it is named.

        The data directory of the gateway is a bind mount, so the ownership
        of the host directory replaces the ownership of the image. The
        directory of the run therefore gets the permissions of the image
        before the container starts.
        """
        os.chmod(work, 0o777)
        command = [
            "docker", "run", "-d", "--name", self.container,
            "--network", "host",
            "-e", "APP_PORT=%d" % self.gateway_port,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=stub-key",
            "-v", "%s:/app/data" % work,
        ]
        if crash_point:
            command += ["-e", "QUOTA_ROUTER_CRASH_POINT=%s" % crash_point]
        command.append(self.image)
        try:
            result = subprocess.run(command, capture_output=True, text=True, timeout=DOCKER_RUN_TIMEOUT)
        except subprocess.TimeoutExpired:
            self.check("gateway: the container starts", False, "docker run did not finish")
            return False
        except OSError as err:
            self.check("gateway: the container starts", False, "docker run failed: %s" % err)
            return False
        if result.returncode != 0:
            self.check("gateway: the container starts", False, result.stderr.strip()[:300])
            return False
        os.chmod(work, 0o777)
        return True

    def logs(self):
        stdout, _error = run_docker(["logs", self.container], together=True)
        return stdout or ""

    def wait_for_crash_point(self, point, timeout=300):
        """Wait until the gateway says that it reached the seam.

        The proof kills the container at a named point of the state machine.
        A gateway that never reached the seam is not a crash at that point,
        and the proof says so instead of killing it anywhere. The gateway
        reaches the seam after the round trip to the provider, and a slow
        runner makes that round trip slow, so the wait is generous and the
        proof never mistakes a slow gateway for a gateway that never
        reached the seam.
        """
        deadline = time.monotonic() + timeout
        marker = '%s "%s"' % (CRASH_MARKER, point)
        while time.monotonic() < deadline:
            if marker in self.logs():
                return True
            time.sleep(1)
        return False

    def kill_container(self):
        """Kill the process of the gateway and prove that it stopped.

        The kill is not a stop: the process of a stopped container flushes
        what it holds, and a crash does not. The proof checks that the
        container does not run any more before it reads the disk of the
        crash: a gateway that is still alive would write behind the back
        of the proof.
        """
        _stdout, error = run_docker(["kill", self.container])
        if error:
            return False, error
        state, error = run_docker(["inspect", "--format", "{{.State.Running}}", self.container])
        if error:
            return False, "the container cannot be inspected: %s" % error
        if state.strip() != "false":
            return False, "the container still runs after the kill (state %r)" % state.strip()
        return True, "the container was killed and it does not run any more"

    def records_of_the_crash(self):
        """List the records of the spool of the killed container.

        The files of the spool belong to the uid of the image, so the runner
        of the proof cannot read them through the bind mount. The daemon of
        Docker can: the copy leaves the container as it was, and the files
        are the files the crash left behind. A copy that fails is an error
        of the reading and not an empty spool.
        """
        target = tempfile.mkdtemp(prefix="bifrost-crash-copy-")
        _stdout, error = run_docker(["cp", "%s:/app/data/usage-outbox" % self.container, target])
        if error:
            shutil.rmtree(target, ignore_errors=True)
            return Observation(error=error)
        try:
            names = os.listdir(os.path.join(target, "usage-outbox"))
        except OSError as err:
            return Observation(error="the records of the spool cannot be listed: %s" % err)
        finally:
            shutil.rmtree(target, ignore_errors=True)
        return Observation(value=sorted(name for name in names if name and not name.startswith("status.json")))

    def spool_status(self):
        """Read the status of the spool from inside the container."""
        stdout, error = run_docker(["exec", self.container, "cat", "/app/data/usage-outbox/status.json"])
        if error:
            return Observation(error=error)
        try:
            document = json.loads(stdout)
        except ValueError as err:
            return Observation(error="the status of the spool is not JSON: %s" % err)
        try:
            validate_spool_status(document)
        except ReadError as err:
            return Observation(error=str(err))
        return Observation(value=document)

    def spool_records(self):
        """List the records of the spool from inside the container."""
        stdout, error = run_docker(["exec", self.container, "ls", "/app/data/usage-outbox"])
        if error:
            return Observation(error=error)
        names = [name for name in stdout.split() if name and not name.startswith("status.json")]
        return Observation(value=sorted(names))

    def wait_for_spool(self, timeout=60):
        """Wait until the spool writes a status that can be read."""
        deadline = time.monotonic() + timeout
        observation = self.spool_status()
        while not observation.ok and time.monotonic() < deadline:
            time.sleep(1)
            observation = self.spool_status()
        return observation

    def stub_state(self):
        """Read the state of the double of the Controller."""
        document, error = self.client.json("GET", self.stub_url("/state"))
        if error:
            return Observation(error=error)
        if not isinstance(document, dict):
            return Observation(error="the state of the Controller is not an object")
        return Observation(value=document)

    def usage_events(self, decision):
        """The usage events the Controller holds for a decision."""
        state = self.stub_state()
        if not state.ok:
            return Observation(error=state.error)
        events = state.value.get("usage", [])
        if not isinstance(events, list):
            return Observation(error="the usage events of the Controller are not a list")
        return Observation(value=[
            event for event in events
            if isinstance(event, dict) and event.get("decision_id") == decision
        ])

    def state_of(self, decision):
        """Read the state a case ends in: the Controller, the spool, the disk.

        The reading is a consistent observation and not a snapshot: the three
        halves are read one after the other, and the proof polls until they
        agree. Every half is valid on its own: a half that could not be
        read is an error of the reading and not an empty half.
        """
        return {
            "events": self.usage_events(decision),
            "spool": self.spool_status(),
            "records": self.spool_records(),
        }

    def is_terminal(self, state, expected):
        """Tell whether a state is the terminal state of a case.

        The terminal state is a healthy spool with nothing left in it: no
        event waits, no record is on the disk, no reservation is open, no
        event was lost, no file was quarantined and the arming of no attempt
        is in doubt. A state that could not be read is not a terminal state.
        """
        events = state["events"]
        spool = state["spool"]
        records = state["records"]
        if not (events.ok and spool.ok and records.ok):
            return False
        if len(events.value) != expected["events"]:
            return False
        if records.value:
            return False
        status = spool.value
        if status["healthy"] is not True:
            return False
        for field in ("dead_letter", "corrupt", "uncertain", "storage_errors", "recovery_errors"):
            if status[field] != 0:
                return False
        if status["pending"] != expected.get("pending", 0):
            return False
        if status["reservations"] != expected.get("reservations", 0):
            return False
        if status["delivered"] != expected["events"]:
            return False
        return True

    def wait_for_terminal(self, decision, expected, timeout=180):
        """Wait for the terminal state of a case.

        The terminal state of a case is a state and not a moment: the events
        of the decision are delivered, the spool holds no record that waits,
        and the status of the spool agrees with the records of the disk. The
        delivery of the spool is a background cycle of the gateway, so the
        state of a case is reached a moment after the restart and not with
        it: the proof waits for the state instead of measuring the moment it
        happened to look.

        The answer is the state itself and whether it was reached, so a case
        that never reaches it is reported with the state it stopped in.
        """
        deadline = time.monotonic() + timeout
        while True:
            state = self.state_of(decision)
            if self.is_terminal(state, expected):
                return True, state
            if time.monotonic() >= deadline:
                return False, state
            time.sleep(2)

    def wait_for_state(self, decision, predicate, timeout=180):
        """Wait for a state of a case that is named by the caller.

        The proof waits for a state and never for a delay: a delay is not a
        proof of anything, and the state is the thing the case is about.
        """
        deadline = time.monotonic() + timeout
        while True:
            state = self.state_of(decision)
            if predicate(state):
                return True, state
            if time.monotonic() >= deadline:
                return False, state
            time.sleep(2)

    def describe_state(self, state):
        parts = []
        for name in ("events", "spool", "records"):
            observation = state.get(name)
            if observation is None:
                parts.append("%s: not read" % name)
            else:
                parts.append("%s: %s" % (name, observation.describe()))
        return "; ".join(parts)

    def diagnostics(self, decision, state):
        """Describe the state a case stopped in.

        A case that does not reach its terminal state has to say where it
        stopped: the log of the gateway, the state of the Controller and the
        state of the spool are the three halves of the proof, and a timeout
        without them is a timeout nobody can act on.
        """
        tail = "\n".join(self.logs().splitlines()[-25:])
        controller = self.stub_state()
        return ("the gateway said:\n%s\nthe Controller said: %s\nthe case reads: %s"
                % (tail, controller.describe(), self.describe_state(state)))

    def send_request(self, decision, session):
        """Send a request with a decision and wait for its answer.

        The answer of a request that reached a seam of the crash never comes:
        the proof kills the container instead of waiting for a timeout that
        would prove nothing.
        """
        answer = {}

        def run():
            status, body, error = self.client.request(
                "POST", self.gateway_url() + "/v1/chat/completions",
                {"model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8},
                {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": decision, "x-qr-sid": session},
                timeout=180,
            )
            answer["status"] = status
            answer["body"] = body
            answer["error"] = error

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        return thread

    def wait_for_gateway(self, timeout=90):
        """Wait until the gateway of the run answers its health check."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            status, _body, _error = self.client.request("GET", self.gateway_url() + "/health", timeout=5)
            if status == 200:
                return True
            time.sleep(1)
        return False

    def crash(self, name, crash_point, decision, session, expected, usage_status=0):
        """Run one case of the matrix: crash at the seam and start again.

        The observations of the case are returned: the records the crash
        left on the disk, the state of the spool after the restart and the
        state of the double of the Controller. The case ends in its terminal
        state or it does not end at all: a case that waits for a state that
        never comes is a case that failed, and it says where it stopped.
        """
        work = os.path.join(self.work, name)
        os.makedirs(work, exist_ok=True)
        # Every case has a container of its own: the gateway of a case is
        # still running when the next case starts, and two containers of
        # the same name cannot live at the same time. Every case has a port
        # of its own as well: the containers share the network of the host,
        # and two gateways cannot listen on the same port.
        self.container = "bifrost-crash-%d-%s" % (os.getpid(), name)
        self.containers.append(self.container)
        self.gateway_port = free_port()
        self.config(work)
        self.client.request("POST", self.stub_url("/reset"), {})
        if usage_status:
            self.client.request("POST", self.stub_url("/control"), {"usage_status": usage_status})

        if not self.start_container(work, crash_point):
            return None
        healthy = self.wait_for_gateway()
        if not self.check("gateway: the gateway answers before the crash", healthy,
                          self.gateway_url() + "/health"):
            return None

        thread = self.send_request(decision, session)
        reached = self.wait_for_crash_point(crash_point)
        self.check("gateway: the gateway reached the crash point %s" % crash_point,
                   reached, crash_point)
        if not reached:
            return None

        killed, detail = self.kill_container()
        self.check("gateway: the process of the gateway is killed", killed, detail)
        if not killed:
            return None
        thread.join(30)
        records = self.records_of_the_crash()

        # The gateway starts again without the seam: the restart of a real
        # deployment has no crash point in its environment.
        _stdout, error = run_docker(["rm", "-f", self.container])
        if error:
            self.check("gateway: the container of the crash is removed", False, error)
            return None
        if not self.start_container(work):
            return None
        healthy = self.wait_for_gateway()
        self.check("gateway: the gateway answers after the crash", healthy,
                   self.gateway_url() + "/health")
        if not healthy:
            return None
        spool = self.wait_for_spool()
        if expected is None:
            # The case does not end here: the Controller is away and the
            # event waits for it. The state of the case is read by the case
            # itself, which knows what it waits for.
            return {
                "records": records,
                "spool": spool,
                "state": self.stub_state(),
                "events": self.usage_events(decision),
            }
        reached, state = self.wait_for_terminal(decision, expected)
        self.check("%s: the case reached its terminal state" % name, reached,
                   "%s" % self.describe_state(state))
        if not reached:
            self.check("%s: the state the case stopped in" % name, False,
                       self.diagnostics(decision, state))
            return None
        return {
            "records": records,
            "terminal": state,
            "spool": state["spool"],
            "state": self.stub_state(),
            "events": state["events"],
        }

    def run(self):
        self.stub = subprocess.Popen(
            [sys.executable, STUB],
            env=dict(os.environ, STUB_PORT=str(self.stub_port)),
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        if not self.wait_for_stub():
            self.check("stub: the double of the Controller answers", False, "no answer")
            return False

        self.crash_before_the_dispatch()
        self.crash_after_the_arming()
        self.crash_after_the_write_of_the_event()
        self.crash_while_the_controller_is_away()
        return all(entry["ok"] for entry in self.checks)

    def wait_for_stub(self, timeout=60):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            status, _body, _error = self.client.request("GET", self.stub_url("/state"), timeout=5)
            if status == 200:
                return True
            time.sleep(1)
        return False

    # A crash after the admission and before the confirmed arming: the
    # attempt never reached a provider, so nothing is reported for it.
    def crash_before_the_dispatch(self):
        decision = "dec-mc1"
        outcome = self.crash("before-the-dispatch", "after-admission", decision, "sess-mc1",
                             {"events": 0, "pending": 0, "reservations": 0})
        if outcome is None:
            return
        state = outcome["state"]
        events = outcome["events"]
        if not state.ok:
            self.check("crash before the dispatch: the state of the Controller is readable",
                       False, state.describe())
            return
        if not events.ok:
            self.check("crash before the dispatch: the usage events are readable", False, events.describe())
            return
        self.check("crash before the dispatch: the provider was never called",
                   len(state.value.get("calls", [])) == 0,
                   "%d provider calls" % len(state.value.get("calls", [])))
        self.check("crash before the dispatch: no usage event was reported",
                   len(events.value) == 0, "%d usage events" % len(events.value))
        spool = outcome["spool"]
        if not spool.ok:
            self.check("crash before the dispatch: the status of the spool is readable", False, spool.describe())
            return
        self.check("crash before the dispatch: the reservation was dropped",
                   spool.value["reservations"] == 0, "reservations %r" % spool.value["reservations"])
        self.check("crash before the dispatch: the spool holds no record",
                   not outcome["terminal"]["records"].value,
                   ", ".join(outcome["terminal"]["records"].value))

    # A crash after the confirmed arming and before the terminal event: the
    # attempt reached the provider and its outcome is unknown, so the
    # attempt is reported once and the provider is never called again.
    def crash_after_the_arming(self):
        decision = "dec-mc2"
        outcome = self.crash("after-the-arming", "after-arming", decision, "sess-mc2",
                             {"events": 1, "pending": 0, "reservations": 0})
        if outcome is None:
            return
        state = outcome["state"]
        events = outcome["events"]
        if not state.ok:
            self.check("crash after the arming: the state of the Controller is readable",
                       False, state.describe())
            return
        if not events.ok:
            self.check("crash after the arming: the usage events are readable", False, events.describe())
            return
        calls = state.value.get("calls", [])
        self.check("crash after the arming: the provider was called once",
                   len(calls) == 1, "%d provider calls" % len(calls))
        self.check("crash after the arming: exactly one usage event",
                   len(events.value) == 1, "%d usage events" % len(events.value))
        if events.value:
            self.check("crash after the arming: the event is ambiguous",
                       events.value[0].get("outcome") == "AMBIGUOUS",
                       "outcome %r" % events.value[0].get("outcome"))
            self.check("crash after the arming: the event carries the attempt",
                       events.value[0].get("attempt") == 1, "attempt %r" % events.value[0].get("attempt"))
        self.check("crash after the arming: the provider was not called again",
                   len(calls) == 1, "%d provider calls" % len(calls))
        self.check("crash after the arming: the spool holds no record",
                   not outcome["terminal"]["records"].value,
                   ", ".join(outcome["terminal"]["records"].value))

    # A crash after the durable write of the event and before the removal of
    # the reservation: both files are on the disk, the event wins and the
    # reservation is dropped.
    def crash_after_the_write_of_the_event(self):
        decision = "dec-mc3"
        outcome = self.crash("after-the-write-of-the-event", "after-event-write", decision, "sess-mc3",
                             {"events": 1, "pending": 0, "reservations": 0})
        if outcome is None:
            return
        state = outcome["state"]
        events = outcome["events"]
        records = outcome["records"]
        if not records.ok:
            self.check("crash after the write of the event: the records of the crash are readable",
                       False, records.describe())
            return
        if not state.ok:
            self.check("crash after the write of the event: the state of the Controller is readable",
                       False, state.describe())
            return
        if not events.ok:
            self.check("crash after the write of the event: the usage events are readable",
                       False, events.describe())
            return
        self.check("crash after the write of the event: the event and the reservation were on the disk",
                   any(name.startswith("event-") for name in records.value) and
                   any(name.startswith("resv-") for name in records.value),
                   ", ".join(records.value))
        self.check("crash after the write of the event: the provider was called once",
                   len(state.value.get("calls", [])) == 1,
                   "%d provider calls" % len(state.value.get("calls", [])))
        self.check("crash after the write of the event: the event was delivered exactly once",
                   len(events.value) == 1, "%d usage events" % len(events.value))
        if events.value:
            self.check("crash after the write of the event: the event is not ambiguous",
                       events.value[0].get("outcome") != "AMBIGUOUS",
                       "outcome %r" % events.value[0].get("outcome"))
        spool = outcome["spool"]
        if not spool.ok:
            self.check("crash after the write of the event: the status of the spool is readable",
                       False, spool.describe())
            return
        self.check("crash after the write of the event: the reservation was dropped",
                   spool.value["reservations"] == 0, "reservations %r" % spool.value["reservations"])
        self.check("crash after the write of the event: the spool holds no record",
                   not outcome["terminal"]["records"].value,
                   ", ".join(outcome["terminal"]["records"].value))

    # A crash while the Controller is unavailable: the event stays on the
    # volume and it is delivered exactly once when the Controller is back.
    def crash_while_the_controller_is_away(self):
        decision = "dec-mc4"
        outcome = self.crash("while-the-controller-is-away", "after-event-write",
                              decision, "sess-mc4", None, usage_status=503)
        if outcome is None:
            return
        records = outcome["records"]
        if not records.ok:
            self.check("crash with the controller away: the records of the crash are readable",
                       False, records.describe())
            return
        self.check("crash with the controller away: the event is on the volume",
                   any(name.startswith("event-") for name in records.value),
                   ", ".join(records.value))

        # The Controller is away: the event waits on the volume and nothing
        # is delivered. The proof waits for that state, so the case shows
        # that the event survived the crash while the Controller was
        # unavailable, and not only that it was delivered afterwards.
        def waiting(state):
            events, spool, disk = state["events"], state["spool"], state["records"]
            if not (events.ok and spool.ok and disk.ok):
                return False
            status = spool.value
            return (status["healthy"] is False and
                    status["pending"] == 1 and
                    status["delivered"] == 0 and
                    len(events.value) == 0 and
                    any(name.startswith("event-") for name in disk.value))

        reached, held = self.wait_for_state(decision, waiting)
        self.check("crash with the controller away: the event waits on the volume",
                   reached, "%s" % self.describe_state(held))
        if not reached:
            self.check("crash with the controller away: the state the case stopped in",
                       False, self.diagnostics(decision, held))
            return
        self.check("crash with the controller away: the event was not delivered",
                   len(held["events"].value) == 0, "%d usage events" % len(held["events"].value))
        self.check("crash with the controller away: the event waits for the delivery",
                   held["spool"].value["pending"] == 1,
                   "pending %r" % held["spool"].value["pending"])

        # The Controller is back: the event is delivered exactly once and
        # the spool holds no record any more.
        self.client.request("POST", self.stub_url("/control"), {"usage_status": 0})
        reached, final = self.wait_for_terminal(decision, {"events": 1, "pending": 0, "reservations": 0})
        self.check("crash with the controller away: the case reached its terminal state",
                   reached, "%s" % self.describe_state(final))
        if not reached:
            self.check("crash with the controller away: the state the case stopped in",
                       False, self.diagnostics(decision, final))
            return
        delivered = final["events"].value
        self.check("crash with the controller away: the event was delivered exactly once",
                   len(delivered) == 1, "%d usage events" % len(delivered))
        if delivered:
            self.check("crash with the controller away: the event is not ambiguous",
                       delivered[0].get("outcome") != "AMBIGUOUS",
                       "outcome %r" % delivered[0].get("outcome"))
        final_state = self.stub_state()
        if not final_state.ok:
            self.check("crash with the controller away: the state of the Controller is readable",
                       False, final_state.describe())
            return
        self.check("crash with the controller away: the provider was called once",
                   len(final_state.value.get("calls", [])) == 1,
                   "%d provider calls" % len(final_state.value.get("calls", [])))
        self.check("crash with the controller away: the spool holds no record",
                   not final["records"].value, ", ".join(final["records"].value))

    def write_report(self):
        report = {
            "image": self.image,
            "checks": self.checks,
            "problems": self.problems,
            "status": "passed" if all(entry["ok"] for entry in self.checks) and not self.problems else "failed",
        }
        if self.report_path:
            os.makedirs(os.path.dirname(os.path.abspath(self.report_path)), exist_ok=True)
            with open(self.report_path, "w") as handle:
                json.dump(report, handle, indent=2)
                handle.write("\n")
        return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the image reference, with its digest")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args()
    proof = Proof(args.image, args.report)
    ok = False
    try:
        ok = proof.run()
    except Exception as err:  # noqa: BLE001 - the report records the failure
        proof.problem("the proof stopped with an error: %r" % (err,))
        proof.check("the proof ran to the end", False, repr(err))
        ok = False
    finally:
        proof.cleanup()
        report = proof.write_report()
    print(json.dumps(report, indent=2))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
