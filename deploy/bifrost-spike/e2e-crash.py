#!/usr/bin/env python3
"""Prove the crash matrix of the durable usage spool against the image.

The proof kills the gateway of the image at the points of the state machine
where a crash changes what the spool holds, and it looks at the state of the
spool after the restart:

  * a crash after the admission and before the confirmed arming leaves no
    usage event: the attempt never reached a provider;
  * a crash after the confirmed arming and before the terminal event leaves
    exactly one ambiguous event and no second provider call;
  * a crash inside the write of the terminal event - the content of the
    event is durable and the file does not carry the name of the record yet
    - leaves exactly one ambiguous event and no second provider call;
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
restart is proven by e2e-spool.py, and a graceful stop flushes what a
crash leaves behind.

The number of the provider calls is read from the double of the proof, so a
case cannot pass by not dispatching at all.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import threading
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from harness import (  # noqa: E402 - the module of the proof sits next to it
    cleanup_steps,
    DOCKER_RUN_TIMEOUT,
    DOCKER_TIMEOUT,
    HTTP_TIMEOUT,
    Observation,
    ReadError,
    Recorder,
    describe_provider_call,
    describe_usage_event,
    docker,
    HttpClient,
    Ports,
    remove_work,
    stop_process,
    validate_spool_status,
    with_a_port,
)

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFIG = os.path.join(REPO, "deploy", "bifrost-config.json")
STUB = os.path.join(REPO, "deploy", "bifrost-spike", "stub.py")
VIRTUAL_KEY = "sk-bf-e2e-test-key"
CONTROLLER_TOKEN = "e2e-controller-token"
# The credential of the upstream provider of the run. The gateway calls the
# provider with it, and the double of the provider compares the credential of
# a call with it and keeps the answer of the comparison, not the credential.
UPSTREAM_KEY = "stub-key"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"
# The gateway says in its log that it reached the seam of the crash. The
# proof waits for that line: the crash happens at a named point of the state
# machine and not at an arbitrary moment of the attempt.
CRASH_MARKER = "the crash point"

class Proof:
    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.recorder = Recorder()
        self.work = tempfile.mkdtemp(prefix="bifrost-crash-")
        self.container = ""
        self.containers = []
        self.stub = None
        self.ports = Ports()
        self.stub_port = 0
        self.gateway_port = 0
        self.client = HttpClient()

    def check(self, name, ok, detail):
        return self.recorder.check(name, ok, detail)

    def problem(self, message):
        """A problem of the harness itself: it is reported and never hidden."""
        self.recorder.problem(message)

    def cleanup(self):
        """Remove what the proof left behind and report what it could not remove.

        The cleanup runs on a proof that failed already: every resource
        the proof took is given back even when one of them does not come
        free, and a failure of the cleanup is a problem of the harness and
        not the reason of the failure of the proof.
        """
        try:
            cleanup_steps([
                ("containers", self.remove_containers),
                ("double of the Controller", lambda: stop_process(self.stub, self.problem)),
                ("ports", self.ports.release_all),
                ("directory of the run", lambda: remove_work(self.work, self.problem)),
                ("client", self.client.close),
            ], self.problem)
        except Exception as err:  # noqa: BLE001 - the cleanup never raises
            self.problem("the cleanup of the proof failed: %r" % (err,))

    def remove_containers(self):
        """Remove the containers of the run, one by one.

        A container that cannot be removed does not stop the removal of
        the other ones: every container of the run has to go.
        """
        for container in self.containers:
            _stdout, error = docker(["rm", "-f", container])
            if error and "No such container" not in error:
                self.problem("the container %s was not removed: %s" % (container, error))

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
            # The run of the proof leaves nothing behind that the proof cannot
            # take back: the container writes into the directory of the run as
            # the user of the proof, so the proof can remove the directory
            # with the files of the run in it. A container that writes as
            # another user leaves a directory the proof cannot remove, and a
            # cleanup that fails is a failure of the proof.
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % self.gateway_port,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=%s" % UPSTREAM_KEY,
            "-v", "%s:/app/data" % work,
        ]
        if crash_point:
            command += ["-e", "QUOTA_ROUTER_CRASH_POINT=%s" % crash_point]
        command.append(self.image)
        try:
            result = subprocess.run(command, capture_output=True, text=True, timeout=DOCKER_RUN_TIMEOUT)
        except subprocess.TimeoutExpired:
            return False, "docker run did not finish"
        except OSError as err:
            return False, "docker run failed: %s" % err
        if result.returncode != 0:
            return False, result.stderr.strip()[:300]
        os.chmod(work, 0o777)
        return True, "the container started"

    def container_runs(self):
        """Tell whether the container of the gateway runs.

        A container that started is not a gateway that lives: a gateway
        that cannot bind its port stops right away, and a proof that
        goes on with such a container measures nothing.
        """
        stdout, error = docker(["inspect", "--format", "{{.State.Running}}", self.container])
        if error:
            return False
        return stdout.strip() == "true"

    def remove_container(self):
        """Remove the container of the case and forget it.

        The container of a case is removed twice at most: once when the
        case replaces it and once at the end of the proof. A container
        that is not there any more is not a failure of the proof.
        """
        name = self.container
        if not name:
            return
        _stdout, error = docker(["rm", "-f", name])
        if error and "No such container" not in error:
            self.problem("the container %s was not removed: %s" % (name, error))

    def start_gateway(self, work, crash_point=""):
        """Start the gateway on a port of its own and prove that it listens.

        A container that starts is not a gateway that listens: the port
        can be taken in the window between the release of the reservation
        and the bind of the gateway, and the gateway dies then. The proof
        proves that the container runs and that the gateway answers on
        the port it was given, and it tries another port when it does not.
        """
        def attempt(port):
            self.gateway_port = port
            started, detail = self.start_container(work, crash_point)
            if not started:
                return False, detail
            if not self.container_runs():
                return False, "the container of the gateway stopped right after the start"
            if not self.wait_for_gateway():
                return False, "the gateway did not answer on the port %d" % port
            return True, "the gateway answers on the port %d" % port

        def cleanup():
            self.remove_container()

        port, ok, detail = with_a_port(self.ports, attempt, cleanup=cleanup)
        if ok:
            self.gateway_port = port
        return ok, detail

    def logs(self):
        # Only the tail of the log is read: the log of a gateway of a CI
        # runner can be long, and the proof polls it many times.
        stdout, _error = docker(["logs", "--tail", "200", self.container], together=True)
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
        _stdout, error = docker(["kill", self.container])
        if error:
            return False, error
        state, error = docker(["inspect", "--format", "{{.State.Running}}", self.container])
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
        _stdout, error = docker(["cp", "%s:/app/data/usage-outbox" % self.container, target])
        if error:
            remove_work(target, self.problem)
            return Observation(error=error)
        try:
            names = os.listdir(os.path.join(target, "usage-outbox"))
        except OSError as err:
            return Observation(error="the records of the spool cannot be listed: %s" % err)
        finally:
            remove_work(target, self.problem)
        return Observation(value=sorted(name for name in names if name and name not in ("status.json", "status.json.failed", "status.prom")))

    def spool_status(self):
        """Read the status of the spool from inside the container."""
        stdout, error = docker(["exec", self.container, "cat", "/app/data/usage-outbox/status.json"])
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
        stdout, error = docker(["exec", self.container, "ls", "/app/data/usage-outbox"])
        if error:
            return Observation(error=error)
        names = [name for name in stdout.split() if name and name not in ("status.json", "status.json.failed", "status.prom")]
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
        """Read the state of the double of the Controller.

        The state is a structure: the calls of the provider and the usage
        events are the two halves of the proof, and a state that does not
        carry them is not a state of the double. A missing list is not an
        empty list: a double that answers half of the question has not
        answered it.
        """
        document, error = self.client.json("GET", self.stub_url("/state"))
        if error:
            return Observation(error=error)
        if not isinstance(document, dict):
            return Observation(error="the state of the Controller is not an object")
        for field in ("calls", "usage"):
            value = document.get(field)
            if not isinstance(value, list):
                return Observation(error="the state of the Controller has no list of %s" % field)
        for call in document["calls"]:
            problem = describe_provider_call(call)
            if problem:
                return Observation(error="the Controller holds a provider call that is not one: %s" % problem)
        if UPSTREAM_KEY in json.dumps(document):
            # The state of the double is read by the proof and copied into the
            # report, so it holds no credential of the run.
            return Observation(error="the state of the Controller holds the credential of the run")
        return Observation(value=document)

    def usage_events(self, decision):
        """The usage events the Controller holds for a decision.

        Every event the double holds has to be an event the proof can read:
        an event that is not a structure is a damaged double, and it is not
        dropped on the way, because a dropped event is an event nobody
        counted. An event of another decision is not a mistake and is left
        alone.
        """
        state = self.stub_state()
        if not state.ok:
            return Observation(error=state.error)
        events = state.value["usage"]
        for event in events:
            problem = describe_usage_event(event)
            if problem:
                return Observation(error="the Controller holds a usage event that is not one: %s" % problem)
        return Observation(value=[
            event for event in events
            if event["decision_id"] == decision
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
        for field in ("dead_letter", "corrupt", "uncertain", "storage_errors", "recovery_errors", "refused"):
            if status[field] != 0:
                return False
        # The code of the state says the same thing as the flag of the
        # health: a terminal state is the state of a spool that holds
        # nothing that needs an operator.
        if status["reason"] != "ok":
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
            status, _body, _error = self.client.request("GET", self.gateway_url() + "/health")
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
        self.config(work)
        status, _body, error = self.client.request("POST", self.stub_url("/reset"), {})
        if error or status != 200:
            self.check("controller: the double of the Controller is reset", False,
                       error or "the reset of the double answered the status %d" % status)
            return None
        if usage_status:
            status, _body, error = self.client.request(
                "POST", self.stub_url("/control"), {"usage_status": usage_status})
            if error or status != 200:
                self.check("controller: the double of the Controller is told to refuse the usage", False,
                           error or "the control of the double answered the status %d" % status)
                return None

        started, detail = self.start_gateway(work, crash_point)
        if not self.check("gateway: the gateway answers before the crash", started, detail):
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
        # The request of the case has to end with the process of the
        # gateway. A request that is still running after the kill means the
        # harness lost the thread, and a case that goes on with a thread that
        # may still write is a case that proves nothing.
        thread.join(60)
        if thread.is_alive():
            self.check("gateway: the request of the case ended with the process", False,
                       "the request of the case is still running after the kill")
            return None
        records = self.records_of_the_crash()

        # The gateway starts again without the seam: the restart of a real
        # deployment has no crash point in its environment.
        self.remove_container()
        started, detail = self.start_gateway(work)
        if not self.check("gateway: the gateway answers after the crash", started, detail):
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
        if not self.start_stub():
            return False

        self.crash_before_the_dispatch()
        self.crash_after_the_arming()
        self.crash_during_the_write_of_the_event()
        self.crash_after_the_write_of_the_event()
        self.crash_while_the_controller_is_away()
        return self.recorder.ok

    def start_stub(self):
        """Start the double of the Controller on a port of its own.

        The double binds the port itself, so the port is free before it
        starts and the proof proves that it answers on it. A port that
        was taken in between is a conflict and not a proof: the attempt
        fails, the double is stopped and the next port is tried.
        """
        def attempt(port):
            self.stub_port = port
            process = subprocess.Popen(
                [sys.executable, STUB],
                env=dict(os.environ, STUB_PORT=str(port),
                         STUB_UPSTREAM_KEY=UPSTREAM_KEY),
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            self.stub = process
            if not self.wait_for_stub():
                return False, "the double of the Controller did not answer on the port %d" % port
            return True, "the double of the Controller answers on the port %d" % port

        def cleanup():
            stop_process(self.stub, self.problem)
            self.stub = None

        port, ok, detail = with_a_port(self.ports, attempt, cleanup=cleanup)
        if ok:
            self.stub_port = port
        else:
            self.check("stub: the double of the Controller answers", False, detail)
        return ok

    def wait_for_stub(self, timeout=60):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self.stub is not None and self.stub.poll() is not None:
                # The double stopped: it could not bind its port, and no
                # answer will ever come from it.
                return False
            status, _body, _error = self.client.request("GET", self.stub_url("/state"))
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

    # A crash inside the write of the terminal event: the content of the
    # event is durable in its temporary file and the file does not carry the
    # name of the record yet. The attempt reached the provider and its
    # outcome is unknown, so the attempt is reported once as ambiguous, the
    # temporary file is removed by the recovery and the provider is never
    # called again.
    def crash_during_the_write_of_the_event(self):
        decision = "dec-mc5"
        outcome = self.crash("during-the-write-of-the-event", "during-event-write",
                             decision, "sess-mc5",
                             {"events": 1, "pending": 0, "reservations": 0})
        if outcome is None:
            return
        state = outcome["state"]
        events = outcome["events"]
        records = outcome["records"]
        if not records.ok:
            self.check("crash during the write of the event: the records of the crash are readable",
                       False, records.describe())
            return
        if not state.ok:
            self.check("crash during the write of the event: the state of the Controller is readable",
                       False, state.describe())
            return
        if not events.ok:
            self.check("crash during the write of the event: the usage events are readable",
                       False, events.describe())
            return
        # The event was written and never named: the record of the attempt is
        # still a reservation on the disk, and the temporary file of the
        # write is there as well.
        self.check("crash during the write of the event: the event was never named",
                   not any(name.startswith("event-") for name in records.value),
                   ", ".join(records.value))
        self.check("crash during the write of the event: the reservation of the attempt is on the disk",
                   any(name.startswith("resv-") for name in records.value),
                   ", ".join(records.value))
        calls = state.value.get("calls", [])
        self.check("crash during the write of the event: the provider was called once",
                   len(calls) == 1, "%d provider calls" % len(calls))
        self.check("crash during the write of the event: exactly one usage event",
                   len(events.value) == 1, "%d usage events" % len(events.value))
        if events.value:
            self.check("crash during the write of the event: the event is ambiguous",
                       events.value[0].get("outcome") == "AMBIGUOUS",
                       "outcome %r" % events.value[0].get("outcome"))
        self.check("crash during the write of the event: the provider was not called again",
                   len(calls) == 1, "%d provider calls" % len(calls))
        spool = outcome["spool"]
        if not spool.ok:
            self.check("crash during the write of the event: the status of the spool is readable",
                       False, spool.describe())
            return
        self.check("crash during the write of the event: the reservation was dropped",
                   spool.value["reservations"] == 0, "reservations %r" % spool.value["reservations"])
        self.check("crash during the write of the event: the spool holds no record",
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
        # The provider was called with the credential of the run. The double
        # answers the question of the call and keeps the credential itself
        # nowhere, so the proof checks the answer and not a secret.
        calls = state.value.get("calls", [])
        self.check("crash after the write of the event: the provider was called with the credential of the run",
                   bool(calls) and calls[0].get("authorized") is True,
                   "authorized %r" % (calls[0].get("authorized") if calls else None))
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
        status, _body, error = self.client.request(
            "POST", self.stub_url("/control"), {"usage_status": 0})
        if error or status != 200:
            self.check("crash with the controller away: the Controller is told to answer again", False,
                       error or "the control of the double answered the status %d" % status)
            return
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
        calls = final_state.value.get("calls", [])
        self.check("crash with the controller away: the provider was called with the credential of the run",
                   bool(calls) and calls[0].get("authorized") is True,
                   "authorized %r" % (calls[0].get("authorized") if calls else None))
        self.check("crash with the controller away: the spool holds no record",
                   not final["records"].value, ", ".join(final["records"].value))

    def write_report(self):
        """Write the report of the proof and answer it.

        The report is written whatever the cleanup did: a proof that
        failed and a cleanup that failed are two facts and the report
        carries both of them.
        """
        try:
            return self.recorder.write_report(self.report_path, {"image": self.image})
        except OSError as err:
            self.problem("the report was not written: %s" % err)
            return {"checks": self.recorder.checks, "problems": self.recorder.problems,
                    "status": "failed", "image": self.image}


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
    # The status of the report is the status of the run: a cleanup that
    # failed is a failure of the proof, and the exit code says so.
    ok = ok and report.get("status") == "passed"
    print(json.dumps(report, indent=2))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
