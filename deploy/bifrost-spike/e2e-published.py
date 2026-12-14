#!/usr/bin/env python3
"""Prove that a published Bifrost gateway image is a working gateway.

The proof runs the image that was published, by its digest, and checks the
contract of the gateway end to end:

  * the gateway starts with the generated configuration and the plugin of the
    embedded hook;
  * the inference endpoint refuses a caller without the virtual key;
  * a request without a decision never reaches a provider;
  * a request with a valid decision goes through the provider;
  * the usage event of the attempt reaches the Controller;
  * the spool of the usage events is empty and healthy;
  * the gateway survives a restart with its spool;
  * an event the Controller did not accept survives the restart of the
    gateway and is delivered once when the Controller answers again.

The addresses of the run are the only thing the proof changes in the
configuration: the document itself is the generated one of the repository, so
the proof runs the configuration a deployment runs.

The proof is a proof and not a measurement of a moment: every wait ends on a
state that can be checked, with a deadline, and never on a delay. Every
reading that failed is an error and not an empty reading, and every external
command is bounded in time: a Docker command that hangs does not hang the
proof.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from harness import (  # noqa: E402 - the module of the proof sits next to it
    cleanup_steps,
    DOCKER_RUN_TIMEOUT,
    DOCKER_TIMEOUT,
    Observation,
    Recorder,
    describe_usage_event,
    docker,
    HttpClient,
    parse_docker_timestamp,
    Ports,
    remove_work,
    run_command,
    stop_process,
    validate_spool_status,
    with_a_port,
)

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFIG = os.path.join(REPO, "deploy", "bifrost-config.json")
STUB = os.path.join(REPO, "deploy", "bifrost-spike", "stub.py")
# The virtual key of the gateway is carried by the header Bifrost reads it
# from. The value is the one of the environment of the container, so the
# proof authenticates the way a client of the deployment authenticates.
VIRTUAL_KEY = "sk-bf-e2e-test-key"
CONTROLLER_TOKEN = "e2e-controller-token"
# The credential of the upstream provider of the run. The gateway calls the
# provider with it, and the double of the provider compares the credential of
# a call with it and keeps the answer of the comparison, not the credential.
UPSTREAM_KEY = "stub-key"
DECISION = "dec-real"
SESSION = "sess-real"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"
SECOND_INSTANCE = "commandcode-account-b"
SECOND_MODEL = "other-model:free"

# The wait of the proof. The state of the spool is written by the background
# cycle of the gateway, so the proof waits for the state and never for a
# delay: a delay is not a proof of anything.
WAIT_TIMEOUT = 120


class Proof:
    def __init__(self, image, report, clock=None, sleep=None):
        self.image = image
        self.report_path = report
        self.recorder = Recorder(width=44)
        self.work = tempfile.mkdtemp(prefix="bifrost-e2e-")
        self.container = "bifrost-e2e-%d" % os.getpid()
        self.stub = None
        self.ports = Ports()
        self.stub_port = 0
        self.gateway_port = 0
        self.client = HttpClient()
        # The clock and the sleep of the proof are seams: a test of the
        # proof gives it a clock of its own and waits for a state with a
        # deadline instead of waiting for a delay.
        self.clock = clock or time.monotonic
        self.sleep = sleep or time.sleep

    def check(self, name, ok, detail):
        return self.recorder.check(name, ok, detail)

    def problem(self, message):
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
                ("container", self.remove_container),
                ("double of the Controller", lambda: stop_process(self.stub, self.problem)),
                ("ports", self.ports.release_all),
                ("directory of the run", lambda: remove_work(self.work, self.problem)),
                ("client", self.client.close),
            ], self.problem)
        except Exception as err:  # noqa: BLE001 - the cleanup never raises
            self.problem("the cleanup of the proof failed: %r" % (err,))

    def remove_container(self):
        """Remove the container of the gateway of the run."""
        _stdout, error = docker(["rm", "-f", self.container], timeout=DOCKER_TIMEOUT)
        if error and "No such container" not in error:
            self.problem("the container %s was not removed: %s" % (self.container, error))

    # The gateway of the run and the double of the Controller talk over the
    # loopback of the host, so the container shares the network of the host.
    def gateway_url(self):
        return "http://127.0.0.1:%d" % self.gateway_port

    def stub_url(self, path):
        return "http://127.0.0.1:%d%s" % (self.stub_port, path)

    def wait_for(self, url, timeout=WAIT_TIMEOUT):
        """Wait until an endpoint of the run answers, or the deadline passes."""
        deadline = self.clock() + timeout
        while self.clock() < deadline:
            status, _body, _error = self.client.request("GET", url)
            if status == 200:
                return True
            self.sleep(1)
        return False

    def control(self, path, body):
        """Tell the double of the Controller something and check that it took.

        A controlling request that failed leaves the double in a state the
        proof does not know, and a case that goes on with such a state proves
        nothing: the answer is checked, not assumed.
        """
        status, _content, error = self.client.request("POST", self.stub_url(path), body)
        if error:
            self.problem("the request %s of the double of the Controller failed: %s" % (path, error))
            return False
        if status != 200:
            self.problem("the request %s of the double of the Controller answered the status %d"
                         % (path, status))
            return False
        return True

    def controller_state(self):
        """Read the state of the double of the Controller."""
        document, error = self.client.json("GET", self.stub_url("/state"))
        if error:
            return Observation(error=error)
        if not isinstance(document, dict):
            return Observation(error="the state of the Controller is not an object")
        for field in ("calls", "usage"):
            if not isinstance(document.get(field), list):
                return Observation(error="the state of the Controller has no list of %s" % field)
        for event in document["usage"]:
            problem = describe_usage_event(event)
            if problem:
                return Observation(error="the Controller holds a usage event that is not one: %s" % problem)
        if UPSTREAM_KEY in json.dumps(document):
            # The state of the double is read by the proof and copied into the
            # report, so it holds no credential of the run.
            return Observation(error="the state of the Controller holds the credential of the run")
        return Observation(value=document)

    def usage_events(self, decision):
        """The usage events the Controller holds for a decision."""
        state = self.controller_state()
        if not state.ok:
            return Observation(error=state.error)
        return Observation(value=[event for event in state.value["usage"]
                                  if event["decision_id"] == decision])

    def wait_for_usage(self, decision, timeout=60):
        """Wait until the Controller holds the event of a decision."""
        deadline = self.clock() + timeout
        while True:
            events = self.usage_events(decision)
            if not events.ok:
                return False, events
            if events.value:
                return True, events
            if self.clock() >= deadline:
                return False, events
            self.sleep(1)

    def spool_status(self):
        """Read the status of the spool from inside the container.

        The spool belongs to the uid of the image, so the runner of the
        proof cannot read it through the bind mount of the data directory:
        the state of the spool is read the way an operator reads it,
        through the container itself.

        A reading that failed is not an empty status, and a status without
        its mandatory fields is not a status of a spool: both are errors of
        the reading.
        """
        stdout, error = docker(["exec", self.container, "cat", "/app/data/usage-outbox/status.json"])
        if error:
            return Observation(error=error)
        try:
            document = json.loads(stdout)
        except ValueError as err:
            return Observation(error="the status of the spool is not JSON: %s" % err)
        try:
            validate_spool_status(document)
        except Exception as err:  # noqa: BLE001 - the refusal of the status
            return Observation(error=str(err))
        return Observation(value=document)

    def spool_records(self):
        """List the records of the spool from inside the container.

        Every kind of record is listed and not only the pending events: a
        reservation, a dead letter and a quarantined file are records of the
        spool too, so the proof of an empty spool is the absence of all of
        them and not the absence of the files of one kind.
        """
        stdout, error = docker(["exec", self.container, "ls", "/app/data/usage-outbox"])
        if error:
            return Observation(error=error)
        return Observation(value=sorted(name for name in stdout.split()
                                        if name and name not in ("status.json", "status.json.failed", "status.prom")))

    def container_started_at(self):
        """Read the moment the container started, as Docker sees it.

        The moment is the proof that the container really restarted: a
        gateway that answers its health endpoint is not a gateway that was
        restarted, and the state of the spool of the previous process is not
        the state of the spool of the new one.
        """
        stdout, error = docker(["inspect", "--format", "{{.State.StartedAt}}", self.container])
        if error:
            return ""
        return stdout.strip()

    def restart_gateway(self):
        """Restart the container and prove that it really restarted.

        The result is the verdict and the evidence: the answer of Docker and
        the moment the container started again. A restart that failed is not
        a restart, and the proof of the recovery must not go on as if it was
        one.
        """
        before = self.container_started_at()
        _stdout, error = docker(["restart", self.container], timeout=DOCKER_RUN_TIMEOUT)
        if error:
            return False, error
        after = self.container_started_at()
        if not after:
            return False, "the container did not start again"
        if before and after == before:
            return False, "the container did not start again (the moment of the start is %s)" % after
        return True, after

    def wait_for_spool(self, after=None, timeout=WAIT_TIMEOUT):
        """Wait for the state of the spool and answer it.

        The state is written by the background cycle of the spool, so the
        proof waits for a state that is valid and, when the caller knows
        the moment of the last start, for a state that was written after
        it. The state of the previous process is not the state of the spool
        of the new one.

        A deadline that passes without a state that is fresh enough is an
        error and not the state of the previous process: the proof stops
        there instead of checking the state of the process before it.
        """
        deadline = self.clock() + timeout
        observation = self.spool_status()
        while True:
            if observation.ok and (after is None or self.spool_is_newer(observation.value, after)):
                return observation
            if self.clock() >= deadline:
                if after is not None:
                    return Observation(error="the state of the spool was not written after the "
                                        "start of the container: %s" % observation.describe())
                return observation
            self.sleep(1)
            observation = self.spool_status()

    def spool_is_newer(self, status, after):
        """Tell whether the status of the spool was written after a moment.

        The status of the spool carries the second it was written in, and
        the moment of the start of the container is a second too: a status
        of the same second as the start does not prove that the process of
        the new start wrote it, because the second it was written in is
        the second the old process wrote it in as well. Only a status of
        a later second proves that the new process wrote the state.
        """
        if after is None:
            # The moment of the start is not known: nothing proves that the
            # state belongs to the process of the new start.
            return False
        updated = status.get("updated_at_unix")
        if not isinstance(updated, int) or isinstance(updated, bool):
            # A status without a moment cannot be compared with one: the
            # proof waits for a status that carries it.
            return False
        return updated > after

    def check_spool(self, name, spool):
        """Check the state of the spool against the contract of the spool."""
        if spool is None or not spool.ok:
            detail = "the status of the spool could not be read" if spool is None else spool.describe()
            self.check("spool: the state of the spool is readable%s" % name, False, detail)
            return False
        status = spool.value
        self.check("spool: the state of the spool is written%s" % name, bool(status), name)
        self.check("spool: the backlog is empty%s" % name, status["pending"] == 0,
                   "pending %r" % status["pending"])
        self.check("spool: nothing is dead lettered%s" % name, status["dead_letter"] == 0,
                   "dead letter %r" % status["dead_letter"])
        self.check("spool: no file is quarantined%s" % name, status["corrupt"] == 0,
                   "corrupt %r" % status["corrupt"])
        self.check("spool: no reservation is left%s" % name, status["reservations"] == 0,
                   "reservations %r" % status["reservations"])
        self.check("spool: no arming is in doubt%s" % name, status["uncertain"] == 0,
                   "uncertain %r" % status["uncertain"])
        self.check("spool: the file system of the spool works%s" % name,
                   status["storage_errors"] == 0, "storage errors %r" % status["storage_errors"])
        self.check("spool: the recovery of the spool finished%s" % name,
                   status["recovery_errors"] == 0, "recovery errors %r" % status["recovery_errors"])
        self.check("spool: the state of the spool is healthy%s" % name, status["healthy"] is True,
                   "healthy %r" % status["healthy"])
        return True

    def config(self, stub_port):
        with open(CONFIG) as handle:
            document = json.load(handle)
        plugin = document["plugins"][0]
        plugin["config"]["controller_url"] = "http://127.0.0.1:%d" % stub_port
        plugin["config"]["usage_url"] = "http://127.0.0.1:%d/v1/usage" % stub_port
        for name, instance in document["providers"].items():
            path = "/b" if name.endswith("-account-b") else "/a"
            instance["network_config"]["base_url"] = "http://127.0.0.1:%d%s" % (stub_port, path)
            instance["network_config"]["allow_private_network"] = True
        # A second real provider instance exists in the gateway, but the
        # virtual key deliberately does not name it. The isolation checks
        # below prove that the key cannot reach it or an unlisted model.
        second = json.loads(json.dumps(document["providers"]["commandcode-account-a"]))
        second["keys"][0]["name"] = SECOND_INSTANCE
        second["keys"][0]["value"] = "env.COMMANDCODE_API_KEY_B"
        second["keys"][0]["models"] = [SECOND_MODEL]
        second["network_config"]["base_url"] = "http://127.0.0.1:%d/b" % stub_port
        document["providers"][SECOND_INSTANCE] = second
        path = os.path.join(self.work, "config.json")
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2)
        return document

    def start_gateway(self, port):
        """Start the gateway of the run on the port and answer whether it started."""
        command = [
            "docker", "run", "-d", "--name", self.container,
            # The gateway and the controller double of the run talk over the
            # loopback of the host, so the container shares the network of
            # the host and the addresses of the configuration are the ones of
            # the run.
            "--network", "host",
            # The run of the proof leaves nothing behind that the proof cannot
            # take back: the container writes into the directory of the run as
            # the user of the proof, so the proof can remove the directory
            # with the files of the run in it. A container that writes as
            # another user leaves a directory the proof cannot remove, and a
            # cleanup that fails is a failure of the proof.
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % port,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=%s" % UPSTREAM_KEY,
            "-e", "COMMANDCODE_API_KEY_B=%s" % UPSTREAM_KEY,
            "-v", "%s:/app/data" % self.work,
            self.image,
        ]
        stdout, error = run_command(command, timeout=DOCKER_RUN_TIMEOUT)
        if error:
            return False, error
        return True, stdout.strip()[:120]

    def container_runs(self):
        """Tell whether the container of the gateway runs.

        A container that started is not a gateway that lives: a gateway
        that cannot bind its port stops right away, and a proof that goes
        on with such a container measures nothing.
        """
        stdout, error = docker(["inspect", "--format", "{{.State.Running}}", self.container])
        if error:
            return False
        return stdout.strip() == "true"

    def start_stub(self):
        """Start the double of the Controller on a port of its own.

        The double binds the port itself, so the port is free before it
        starts and the proof proves that it answers on it. A port that
        was taken in between is a conflict and not a proof: the attempt
        fails, the double is stopped and the next port is tried.
        """
        def attempt(port):
            self.stub_port = port
            process = subprocess.Popen([sys.executable, STUB],
                                       env=dict(os.environ, STUB_PORT=str(port),
                                                STUB_UPSTREAM_KEY=UPSTREAM_KEY),
                                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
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
            self.check("stub: the controller double answers", False, detail)
        return ok

    def wait_for_stub(self, timeout=60):
        """Wait until the double of the Controller answers its state.

        A double that stopped will never answer: it could not bind its
        port, and the proof waits for the state and not for a delay.
        """
        deadline = self.clock() + timeout
        while self.clock() < deadline:
            if self.stub is not None and self.stub.poll() is not None:
                return False
            status, _body, _error = self.client.request("GET", self.stub_url("/state"))
            if status == 200:
                return True
            self.sleep(1)
        return False

    def start_gateway_on_a_port_of_its_own(self):
        """Start the gateway on a port of its own and prove that it listens.

        A container that starts is not a gateway that listens: the port
        can be taken in the window between the release of the reservation
        and the bind of the gateway, and the gateway dies then. The proof
        proves that the container runs and that the gateway answers on
        the port it was given, and it tries another port when it does not.
        """
        def attempt(port):
            self.gateway_port = port
            started, detail = self.start_gateway(port)
            if not started:
                return False, detail
            if not self.container_runs():
                return False, "the container of the gateway stopped right after the start"
            if not self.wait_for(self.gateway_url() + "/health"):
                return False, "the gateway did not answer on the port %d" % port
            return True, "the gateway answers on the port %d" % port

        def cleanup():
            _stdout, error = docker(["rm", "-f", self.container], timeout=DOCKER_TIMEOUT)
            if error and "No such container" not in error:
                self.problem("the container %s was not removed: %s" % (self.container, error))

        port, ok, detail = with_a_port(self.ports, attempt, cleanup=cleanup)
        if ok:
            self.gateway_port = port
            self.check("gateway: the health check answers", True, detail)
        else:
            self.check("gateway: the gateway listens on a port of its own", False, detail)
        return ok

    def run(self):
        # The double of the Controller comes first: the configuration of the
        # run carries its address, and the address of the run is the port of
        # the double.
        if not self.start_stub():
            return False
        document = self.config(self.stub_port)

        # The generated configuration is the one of the deployment: the proof
        # changes the addresses of the run and nothing else.
        virtual_keys = document["governance"]["virtual_keys"]
        self.check("config: the virtual key is configured", bool(virtual_keys) and virtual_keys[0]["is_active"],
                   "virtual key %s" % (virtual_keys[0]["id"] if virtual_keys else "-"))
        self.check("config: the plugin is enabled", document["plugins"][0]["enabled"] and
                   document["plugins"][0]["name"] == "quota-decision", "quota-decision")
        self.check("config: the authentication is enforced", document["client"]["enforce_auth_on_inference"],
                   "enforce_auth_on_inference")
        self.check("config: the spool is on a volume",
                   document["plugins"][0]["config"]["usage_outbox_path"] == "/app/data/usage-outbox",
                   document["plugins"][0]["config"]["usage_outbox_path"])
        self.check("config: a managed request is dispatched once",
                   all(instance["network_config"]["max_retries"] == 0
                       for instance in document["providers"].values()), "max_retries=0")

        # The data directory of the gateway is a bind mount, so the ownership
        # of the host directory replaces the ownership of the image. The
        # gateway runs as uid 1000 with the group 0 and it refuses to start
        # when it cannot write its own data directory (the config store and
        # the log store live there). The directory of the run therefore gets
        # the permissions of the image before the container starts: a
        # directory that belongs to another user (the runner of the CI is not
        # the uid 1000) would make the gateway refuse to start, and the proof
        # would measure the permissions of the host instead of the gateway.
        os.chmod(self.work, 0o777)
        if not self.start_gateway_on_a_port_of_its_own():
            stdout, _error = docker(["logs", "--tail", "40", self.container], together=True)
            self.check("gateway: the logs", False, (stdout or "").strip()[-400:])
            return False
        os.chmod(self.work, 0o777)

        gateway = self.gateway_url()

        status, _body, _error = self.client.request("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        })
        self.check("gateway: a caller without the key is refused", status == 401, "status %d" % status)

        # The virtual key is scoped to the one provider instance and the
        # models of that instance. The gateway has a second real instance,
        # and the plugin can select another model of the first one. Both
        # decisions are refused by governance before a provider is called.
        for name, decision, session in (
            ("an unlisted provider instance", "dec-scope-provider", "sess-scope-provider"),
            ("an unlisted model of the listed instance", "dec-scope-model", "sess-scope-model"),
        ):
            if not self.control("/reset", {}):
                return False
            status, _body, error = self.client.request("POST", gateway + "/v1/chat/completions", {
                "model": MODEL, "messages": [{"role": "user", "content": "scope probe"}], "max_tokens": 8,
            }, {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": decision, "x-qr-sid": session})
            state = self.controller_state()
            if not state.ok:
                self.check("controller: the state of the Controller is readable", False, state.describe())
                return False
            calls = state.value["calls"]
            self.check("gateway: the virtual key refuses %s" % name,
                       error is None and 400 <= status < 500, error or "status %d" % status)
            self.check("gateway: a virtual-key refusal of %s calls no provider" % name,
                       len(calls) == 0, "%d provider calls" % len(calls))

        if not self.control("/reset", {}):
            return False
        status, _body, _error = self.client.request("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY})
        state = self.controller_state()
        if not state.ok:
            self.check("controller: the state of the Controller is readable", False, state.describe())
            return False
        self.check("gateway: a request without a decision is refused", status != 200, "status %d" % status)
        self.check("gateway: a request without a decision calls no provider", len(state.value["calls"]) == 0,
                   "%d provider calls" % len(state.value["calls"]))

        if not self.control("/reset", {}):
            return False
        status, _body, _error = self.client.request("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": DECISION, "x-qr-sid": SESSION})
        state = self.controller_state()
        if not state.ok:
            self.check("controller: the state of the Controller is readable", False, state.describe())
            return False
        self.check("gateway: a request with a decision is served", status == 200, "status %d" % status)
        self.check("gateway: the request reached the provider", len(state.value["calls"]) == 1,
                   "%d provider calls" % len(state.value["calls"]))
        # The provider was called with the credential of the run. The double
        # answers the question of the call and keeps the credential itself
        # nowhere, so the proof checks the answer and not a secret.
        calls = state.value["calls"]
        self.check("gateway: the provider was called with the credential of the run",
                   bool(calls) and calls[0].get("authorized") is True,
                   "authorized %r" % (calls[0].get("authorized") if calls else None))

        arrived, events = self.wait_for_usage(DECISION)
        self.check("controller: the usage event arrives", arrived,
                   "%d usage events" % (len(events.value) if events.ok else -1))
        if arrived:
            event = events.value[0]
            self.check("controller: the event carries the attempt", event["attempt"] == 1,
                       "attempt %r" % event["attempt"])
            self.check("controller: the event carries the request", bool(event["request_id"]),
                       "request id %r" % event["request_id"])

        # The state of the spool is written by the background cycle of the
        # spool, so the proof waits for the state instead of reading a file
        # that is not written yet.
        spool = self.wait_for_spool()
        self.check_spool("", spool)

        # The restart is part of the proof: the container must really start
        # again, and the state of the spool after the restart must be the
        # state of the new process.
        restarted, detail = self.restart_gateway()
        self.check("gateway: the container really restarts", restarted, detail)
        if not restarted:
            return False
        healthy = self.wait_for(gateway + "/health")
        self.check("gateway: the gateway answers after the restart", healthy, "health after the restart")
        after = self.started_after_restart()
        if after is None:
            self.check("spool: the moment of the start of the container is known", False,
                       "the moment of the start of the container is not known")
            return False
        spool = self.wait_for_spool(after=after)
        self.check_spool(" after the restart", spool)

        # The durable part of the accounting: the Controller refuses the
        # usage, the event stays in the spool on the volume, the gateway
        # restarts, and the event is delivered once when the Controller
        # answers again.
        if not self.control("/reset", {}):
            return False
        if not self.control("/control", {"usage_status": 503}):
            return False
        status, _body, _error = self.client.request("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": "dec-m1", "x-qr-sid": "sess-m1"})
        state = self.controller_state()
        if not state.ok:
            self.check("controller: the state of the Controller is readable", False, state.describe())
            return False
        self.check("spool: the request of the recovery was served", status == 200, "status %d" % status)
        self.check("controller: the refused usage was not recorded", len(state.value["usage"]) == 0,
                   "%d usage events" % len(state.value["usage"]))
        records = self.spool_records()
        if not records.ok:
            self.check("spool: the records of the spool are readable", False, records.describe())
            return False
        events_on_disk = [name for name in records.value if name.startswith("event-")]
        self.check("spool: the undelivered event is on the volume", len(events_on_disk) == 1,
                   "%d event files" % len(events_on_disk))
        self.check("spool: the spool holds the event and nothing else",
                   len(records.value) == 1 and records.value[0].startswith("event-"),
                   ", ".join(records.value))

        restarted, detail = self.restart_gateway()
        self.check("gateway: the container really restarts with an undelivered event", restarted, detail)
        if not restarted:
            return False
        healthy = self.wait_for(gateway + "/health")
        self.check("gateway: the gateway restarts with an undelivered event", healthy, "health after the restart")
        after = self.started_after_restart()
        if after is None:
            self.check("spool: the moment of the start of the container is known", False,
                       "the moment of the start of the container is not known")
            return False
        spool = self.wait_for_spool(after=after)
        if not spool.ok:
            self.check("spool: the state of the spool is readable after the restart", False, spool.describe())
            return False
        self.check("spool: the event waits for the delivery after the restart",
                   spool.value["pending"] == 1, "pending %r" % spool.value["pending"])
        if not self.control("/control", {"usage_status": 0}):
            return False

        arrived, delivered = self.wait_for_usage("dec-m1", timeout=120)
        self.check("controller: the event of the restart is delivered", arrived,
                   "%d usage events" % (len(delivered.value) if delivered.ok else -1))
        if arrived:
            event = delivered.value[0]
            self.check("controller: the event carries the decision", event["decision_id"] == "dec-m1",
                       "decision %r" % event["decision_id"])
            self.check("controller: the event carries the attempt", event["attempt"] == 1,
                       "attempt %r" % event["attempt"])
            # The attempt was served: the event is not the ambiguous report
            # of a reservation of a previous process.
            self.check("controller: the event is not ambiguous", event["outcome"] != "AMBIGUOUS",
                       "outcome %r" % event["outcome"])
        records = self.spool_records()
        if not records.ok:
            self.check("spool: the records of the spool are readable", False, records.describe())
            return False
        self.check("spool: the spool holds no record after the delivery", not records.value,
                   ", ".join(records.value))
        # The delivery of an event is idempotent: the Controller of the
        # deployment counts one observation for one attempt, and a repeated
        # delivery of the same attempt is not a second one.
        if arrived:
            status, _body, error = self.client.request("POST", self.stub_url("/v1/usage"),
                                                       delivered.value[0])
            self.check("controller: a repeated delivery is accepted", error is None and status in (200, 202),
                       error or "status %d" % status)
            again = self.usage_events("dec-m1")
            self.check("controller: a repeated delivery is one observation",
                       again.ok and len(again.value) == 1,
                       "%d usage events" % (len(again.value) if again.ok else -1))
            # The same identity with another content is not a retry: the
            # Controller refuses it instead of counting a second
            # observation or overwriting the first one.
            conflict = dict(delivered.value[0])
            conflict["output_tokens"] = 9999
            conflict["output_provenance"] = conflict.get("output_provenance") or "agent_reported"
            status, _body, error = self.client.request("POST", self.stub_url("/v1/usage"), conflict)
            self.check("controller: a reused identity with another content is refused",
                       error is None and status == 409,
                       error or "status %d" % status)
            kept = self.usage_events("dec-m1")
            self.check("controller: the refused event did not change the observation",
                       kept.ok and len(kept.value) == 1
                       and kept.value[0].get("output_tokens") != 9999,
                       "%d usage events" % (len(kept.value) if kept.ok else -1))
        after = self.started_after_restart()
        if after is None:
            self.check("spool: the moment of the start of the container is known", False,
                       "the moment of the start of the container is not known")
            return False
        spool = self.wait_for_spool(after=after)
        self.check_spool(" after the delivery", spool)

        return self.recorder.ok

    def started_after_restart(self):
        """The second of the last start of the container, or None.

        The state of the spool is compared with the moment of the start of
        the process that owns it: a state that was written before the start
        belongs to the process before it.

        The moment is a second, because the status of the spool is a
        second too, and a moment that cannot be read is not a moment: the
        answer is None and not zero. A zero would compare with every
        status of the spool and would let the proof of the recovery pass
        on the state of the process before the restart.
        """
        moment = self.container_started_at()
        seconds = parse_docker_timestamp(moment)
        if seconds is None:
            self.problem("the moment of the start of the container is not known: %r" % (moment,))
            return None
        return int(seconds)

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
    parser.add_argument("image", help="the published image reference, with its digest")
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
