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
    gateway and is delivered exactly once when the Controller answers again.

The addresses of the run are the only thing the proof changes in the
configuration: the document itself is the generated one of the repository, so
the proof runs the configuration a deployment runs.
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
import urllib.error
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFIG = os.path.join(REPO, "deploy", "bifrost-config.json")
STUB = os.path.join(REPO, "deploy", "bifrost-spike", "stub.py")
# The virtual key of the gateway is carried by the header Bifrost reads it
# from. The value is the one of the environment of the container, so the
# proof authenticates the way a client of the deployment authenticates.
VIRTUAL_KEY = "sk-bf-e2e-test-key"
CONTROLLER_TOKEN = "e2e-controller-token"
DECISION = "dec-real"
SESSION = "sess-real"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"
# The size of a burst of the concurrency proof: eight requests at a time,
# in two rounds.
CONCURRENCY = 8
ROUNDS = 2


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def http(method, url, body=None, headers=None, timeout=20):
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(url, data=data, method=method)
    request.add_header("Content-Type", "application/json")
    for key, value in (headers or {}).items():
        request.add_header(key, value)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as err:
        return err.code, err.read()
    except Exception as err:  # noqa: BLE001 - the report records the failure
        return 0, str(err).encode()


def wait_for(url, timeout=60):
    deadline = time.time() + timeout
    while time.time() < deadline:
        status, _ = http("GET", url, timeout=5)
        if status == 200:
            return True
        time.sleep(1)
    return False


class Proof:
    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.checks = []
        self.work = tempfile.mkdtemp(prefix="bifrost-e2e-")
        self.container = "bifrost-e2e-%d" % os.getpid()
        self.stub = None
        self.gateway = ""
        self.stub_port = 0

    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": detail})
        print("%-34s %s %s" % (name, "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    def cleanup(self):
        subprocess.run(["docker", "rm", "-f", self.container], capture_output=True)
        if self.stub:
            self.stub.terminate()
            try:
                self.stub.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.stub.kill()
        shutil.rmtree(self.work, ignore_errors=True)

    def spool_status(self):
        """Read the status of the spool from inside the container.

        The spool belongs to the uid of the image, so the runner of the
        proof cannot read it through the bind mount of the data
        directory: the state of the spool is read the way an operator
        reads it, through the container itself.
        """
        result = subprocess.run(
            ["docker", "exec", self.container, "cat", "/app/data/usage-outbox/status.json"],
            capture_output=True, text=True)
        if result.returncode != 0:
            return {}
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {}

    def spool_events(self):
        """List the pending events of the spool from inside the container."""
        result = subprocess.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            capture_output=True, text=True)
        if result.returncode != 0:
            return []
        return [name for name in result.stdout.split() if name.startswith("event-")]

    def spool_events_on_the_volume(self):
        """List the pending events of the spool from the host.

        A stopped container cannot be asked, and the events of a stopped
        gateway are exactly the ones the proof is about: the volume of the
        run is the bind mount of the data directory of the gateway, so the
        host reads the same files the container reads.
        """
        directory = os.path.join(self.work, "usage-outbox")
        try:
            names = os.listdir(directory)
        except OSError:
            return []
        return sorted(name for name in names if name.startswith("event-"))

    def spool_records(self):
        """List the records of the spool from inside the container.

        Every kind of record is listed and not only the pending events: a
        reservation, a dead letter and a quarantined file are records of the
        spool too, so the proof of an empty spool is the absence of all of
        them and not the absence of the files of one kind.
        """
        result = subprocess.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            capture_output=True, text=True)
        if result.returncode != 0:
            return []
        return [name for name in result.stdout.split()
                if name and not name.startswith("status.json")]

    def container_started_at(self):
        """Read the moment the container started, as Docker sees it.

        The moment is the proof that the container really restarted: a
        gateway that answers its health endpoint is not a gateway that was
        restarted, and the state of the spool of the previous process is not
        the state of the spool of the new one.
        """
        result = subprocess.run(
            ["docker", "inspect", "--format", "{{.State.StartedAt}}", self.container],
            capture_output=True, text=True)
        if result.returncode != 0:
            return ""
        return result.stdout.strip()

    def restart_gateway(self):
        """Restart the container and prove that it really restarted.

        The result is the verdict and the evidence: the answer of Docker and
        the moment the container started again. A restart that failed is not
        a restart, and the proof of the recovery must not go on as if it was
        one.
        """
        before = self.container_started_at()
        result = subprocess.run(["docker", "restart", self.container],
                                capture_output=True, text=True)
        if result.returncode != 0:
            return False, "docker restart failed: %s" % result.stderr.strip()[:200]
        after = self.container_started_at()
        if not after:
            return False, "the container did not start again"
        if before and after == before:
            return False, "the container did not start again"
        return True, after

    def wait_for_spool(self, after=0):
        """Wait for the state of the spool and return it.

        The state is written by the background cycle of the spool, so the
        proof waits for a state that was written after the moment it cares
        about: the state of the previous process is not the state of the
        spool of the new one.
        """
        deadline = time.time() + 60
        while time.time() < deadline:
            spool = self.spool_status()
            updated = spool.get("updated_at_unix") or 0
            if spool and updated >= after:
                return spool
            time.sleep(1)
        return self.spool_status()

    def check_spool(self, name, spool):
        """Check the state of the spool against the contract of the spool."""
        self.check("spool: the state of the spool is written", bool(spool), name)
        self.check("spool: the backlog is empty%s" % name, spool.get("pending") == 0,
                   "pending %r" % spool.get("pending"))
        self.check("spool: nothing is dead lettered%s" % name, spool.get("dead_letter") == 0,
                   "dead letter %r" % spool.get("dead_letter"))
        self.check("spool: no file is quarantined%s" % name, spool.get("corrupt", 0) == 0,
                   "corrupt %r" % spool.get("corrupt"))
        self.check("spool: no reservation is left%s" % name, spool.get("reservations", 0) == 0,
                   "reservations %r" % spool.get("reservations"))
        self.check("spool: the file system of the spool works%s" % name,
                   spool.get("storage_errors", 0) == 0, "storage errors %r" % spool.get("storage_errors"))
        self.check("spool: the recovery of the spool finished%s" % name,
                   spool.get("recovery_errors", 0) == 0, "recovery errors %r" % spool.get("recovery_errors"))
        self.check("spool: the state of the spool is healthy%s" % name, spool.get("healthy") is True,
                   "healthy %r" % spool.get("healthy"))

    def config(self, stub_port):
        with open(CONFIG) as handle:
            document = json.load(handle)
        plugin = document["plugins"][0]
        plugin["config"]["controller_url"] = "http://127.0.0.1:%d" % stub_port
        plugin["config"]["usage_url"] = "http://127.0.0.1:%d/v1/usage" % stub_port
        for instance in document["providers"].values():
            instance["network_config"]["base_url"] = "http://127.0.0.1:%d/a" % stub_port
            instance["network_config"]["allow_private_network"] = True
        path = os.path.join(self.work, "config.json")
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2)
        return document

    def run(self):
        stub_port = free_port()
        gateway_port = free_port()
        self.stub_port = stub_port
        document = self.config(stub_port)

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

        self.stub = subprocess.Popen([sys.executable, STUB],
                                     env=dict(os.environ, STUB_PORT=str(stub_port)),
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if not wait_for("http://127.0.0.1:%d/state" % stub_port):
            self.check("stub: the controller double answers", False, "no answer")
            return False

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

        run = subprocess.run([
            "docker", "run", "-d", "--name", self.container,
            # The gateway and the controller double of the run talk over the
            # loopback of the host, so the container shares the network of the
            # host and the addresses of the configuration are the ones of the
            # run.
            "--network", "host",
            "-e", "APP_PORT=%d" % gateway_port,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=stub-key",
            "-v", "%s:/app/data" % self.work,
            self.image,
        ], capture_output=True, text=True)
        if run.returncode != 0:
            self.check("gateway: the container starts", False, run.stderr.strip()[:200])
            return False
        os.chmod(self.work, 0o777)

        gateway = "http://127.0.0.1:%d" % gateway_port
        self.gateway = gateway
        healthy = wait_for(gateway + "/health")
        self.check("gateway: the health check answers", healthy, gateway + "/health")
        if not healthy:
            logs = subprocess.run(["docker", "logs", "--tail", "40", self.container],
                                  capture_output=True, text=True).stdout
            self.check("gateway: the logs", False, logs.strip()[-400:])
            return False

        status, _ = http("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        })
        self.check("gateway: a caller without the key is refused", status == 401, "status %d" % status)

        http("POST", "http://127.0.0.1:%d/reset" % stub_port, {})
        status, _ = http("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY})
        state = json.loads(http("GET", "http://127.0.0.1:%d/state" % stub_port)[1])
        self.check("gateway: a request without a decision is refused", status != 200, "status %d" % status)
        self.check("gateway: a request without a decision calls no provider", len(state["calls"]) == 0,
                   "%d provider calls" % len(state["calls"]))

        http("POST", "http://127.0.0.1:%d/reset" % stub_port, {})
        status, _ = http("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": DECISION, "x-qr-sid": SESSION})
        state = json.loads(http("GET", "http://127.0.0.1:%d/state" % stub_port)[1])
        self.check("gateway: a request with a decision is served", status == 200, "status %d" % status)
        self.check("gateway: the request reached the provider", len(state["calls"]) == 1,
                   "%d provider calls" % len(state["calls"]))

        usage = []
        deadline = time.time() + 30
        while time.time() < deadline and not usage:
            state = json.loads(http("GET", "http://127.0.0.1:%d/state" % stub_port)[1])
            usage = [event for event in state["usage"] if event.get("decision_id") == DECISION]
            if not usage:
                time.sleep(1)
        self.check("controller: the usage event arrives", len(usage) == 1,
                   "%d usage events" % len(usage))
        if usage:
            event = usage[0]
            self.check("controller: the event carries the attempt", event.get("attempt") == 1,
                       "attempt %r" % event.get("attempt"))
            self.check("controller: the event carries the request", bool(event.get("request_id")),
                       "request id %r" % event.get("request_id"))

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
        restarted_at = int(time.time())
        healthy = wait_for(gateway + "/health")
        self.check("gateway: the gateway answers after the restart", healthy, "health after the restart")
        # The state of the spool after the restart is the state of the new
        # process: the file of the previous process is not evidence of
        # anything.
        spool = self.wait_for_spool(after=restarted_at)
        self.check_spool(" after the restart", spool)

        # The durable part of the accounting: the Controller refuses the
        # usage, the event stays in the spool on the volume, the gateway
        # restarts, and the event is delivered exactly once when the
        # Controller answers again.
        http("POST", "http://127.0.0.1:%d/reset" % stub_port, {})
        http("POST", "http://127.0.0.1:%d/control" % stub_port, {"usage_status": 503})
        status, _ = http("POST", gateway + "/v1/chat/completions", {
            "model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8,
        }, {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": "dec-m1", "x-qr-sid": "sess-m1"})
        state = json.loads(http("GET", "http://127.0.0.1:%d/state" % stub_port)[1])
        self.check("spool: the request of the recovery was served", status == 200, "status %d" % status)
        self.check("controller: the refused usage was not recorded", len(state["usage"]) == 0,
                   "%d usage events" % len(state["usage"]))
        events = self.spool_events()
        self.check("spool: the undelivered event is on the volume", len(events) == 1,
                   "%d event files" % len(events))
        records = self.spool_records()
        self.check("spool: the spool holds the event and nothing else",
                   len(records) == 1 and records[0].startswith("event-"),
                   ", ".join(records))

        restarted, detail = self.restart_gateway()
        self.check("gateway: the container really restarts with an undelivered event", restarted, detail)
        if not restarted:
            return False
        restarted_at = int(time.time())
        healthy = wait_for(gateway + "/health")
        self.check("gateway: the gateway restarts with an undelivered event", healthy, "health after the restart")
        spool = self.wait_for_spool(after=restarted_at)
        self.check("spool: the event waits for the delivery after the restart",
                   spool.get("pending") == 1, "pending %r" % spool.get("pending"))
        http("POST", "http://127.0.0.1:%d/control" % stub_port, {"usage_status": 0})

        delivered = []
        deadline = time.time() + 120
        while time.time() < deadline and not delivered:
            state = json.loads(http("GET", "http://127.0.0.1:%d/state" % stub_port)[1])
            delivered = [event for event in state["usage"] if event.get("decision_id") == "dec-m1"]
            if not delivered:
                time.sleep(2)
        self.check("controller: the event of the restart is delivered", len(delivered) == 1,
                   "%d usage events" % len(delivered))
        if delivered:
            event = delivered[0]
            self.check("controller: the event carries the decision", event.get("decision_id") == "dec-m1",
                       "decision %r" % event.get("decision_id"))
            self.check("controller: the event carries the attempt", event.get("attempt") == 1,
                       "attempt %r" % event.get("attempt"))
            # The attempt was served: the event is not the ambiguous report
            # of a reservation of a previous process.
            self.check("controller: the event is not ambiguous", event.get("outcome") != "AMBIGUOUS",
                       "outcome %r" % event.get("outcome"))
        records = self.spool_records()
        self.check("spool: the spool holds no record after the delivery", not records,
                   ", ".join(records))
        spool = self.wait_for_spool(after=restarted_at)
        self.check_spool(" after the delivery", spool)

        # The properties of the image that the deployment depends on: the
        # answer arrives event by event, a burst of requests keeps its own
        # identity and a stop of the gateway keeps the events of the volume.
        self.case_streaming()
        self.case_concurrency()
        self.case_shutdown()

        return all(entry["ok"] for entry in self.checks)

    # The state of the upstream double: the calls it got, the decisions it
    # consumed, the attempts it admitted and the usage events it recorded.
    def stub_state(self):
        status, body = http("GET", "http://127.0.0.1:%d/state" % self.stub_port)
        if status != 200:
            return {}
        try:
            return json.loads(body)
        except ValueError:
            return {}

    def reset_stub(self):
        http("POST", "http://127.0.0.1:%d/reset" % self.stub_port, {})

    def wait_for_usage(self, count, timeout=90):
        """Wait until the upstream double holds the number of usage events."""
        deadline = time.time() + timeout
        events = []
        while time.time() < deadline:
            events = self.stub_state().get("usage") or []
            if len(events) >= count:
                return events
            time.sleep(1)
        return events

    def stream_request(self, decision, session, model=MODEL, progress=None):
        """Read one streaming answer of the gateway, event by event.

        The answer is read with the parser of the standard library, one byte
        at a time, so the moment of every event is the moment it reached the
        client and not the moment the whole body was there.
        """
        payload = {"model": model, "messages": [{"role": "user", "content": "ping"}],
                   "stream": True, "max_tokens": 16}
        request = urllib.request.Request(self.gateway + "/v1/chat/completions",
                                         data=json.dumps(payload).encode(), method="POST")
        request.add_header("Content-Type", "application/json")
        request.add_header("x-bf-vk", VIRTUAL_KEY)
        request.add_header("x-qr-did", decision)
        request.add_header("x-qr-sid", session)
        started = time.monotonic()
        moments = []
        terminal = False
        body = b""
        with urllib.request.urlopen(request, timeout=120) as response:
            status = response.status
            while True:
                piece = response.read(1)
                if not piece:
                    break
                body += piece
                while b"\n\n" in body:
                    frame, body = body.split(b"\n\n", 1)
                    data = frame.strip()
                    if not data.startswith(b"data:"):
                        continue
                    data = data[len("data:"):].strip()
                    if data == b"[DONE]":
                        terminal = True
                        continue
                    moments.append(round((time.monotonic() - started) * 1000, 1))
                    if progress is not None and len(moments) == 1:
                        # The caller of the proof learns that the stream is
                        # really in flight, and not only that it was started.
                        progress["first_event_ms"] = moments[0]
        return {
            "status": status,
            "events": len(moments),
            "first_event_ms": moments[0] if moments else None,
            "last_event_ms": moments[-1] if moments else None,
            "terminal_event": terminal,
            "elapsed_ms": round((time.monotonic() - started) * 1000, 1),
        }

    def stream_and_record(self, decision, session, sink):
        """One request of a burst, and what it ended up with."""
        try:
            sink[(decision, session)] = self.stream_request(decision, session)
        except Exception as error:  # noqa: BLE001 - the report records the failure
            sink[(decision, session)] = {"status": 0, "events": 0, "terminal_event": False,
                                         "error": "%s: %s" % (type(error).__name__, error)}

    def stream_and_record_progress(self, decision, session, sink, progress):
        """One streaming request whose first event the proof waits for."""
        try:
            sink[(decision, session)] = self.stream_request(decision, session, progress=progress)
        except Exception as error:  # noqa: BLE001 - the report records the failure
            sink[(decision, session)] = {"status": 0, "events": 0, "terminal_event": False,
                                         "error": "%s: %s" % (type(error).__name__, error)}

    def cancel_request(self, decision, session, sink):
        """One request of a burst that goes away in the middle of its stream.

        The client of the cancellation is the one of the bench: the proof
        does not write a second cancellation harness.
        """
        command = [sys.executable, os.path.join(REPO, "deploy", "bifrost-bench", "cancel-client.py"),
                   self.gateway + "/v1/chat/completions", decision, session, "mid", MODEL]
        # The client of the cancellation authenticates itself the way a
        # client of the deployment does: a gateway that refuses a caller
        # without the virtual key never reaches the provider, and the proof
        # would measure a refusal instead of a cancellation.
        result = subprocess.run(command, capture_output=True, text=True,
                                env=dict(os.environ, BIFROST_VIRTUAL_KEY=VIRTUAL_KEY))
        try:
            sink[(decision, session)] = json.loads(result.stdout)
        except ValueError:
            sink[(decision, session)] = {"status": 0, "error": result.stderr.strip()[:200]}

    def request_and_record(self, decision, session, sink):
        """One request of a burst that is not allowed to reach a provider."""
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8}
        status, _ = http("POST", self.gateway + "/v1/chat/completions", payload,
                         {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": decision, "x-qr-sid": session})
        # The answer of a negative case is kept apart from the answer of the
        # request of the burst that carries the same decision: a consumed
        # decision is refused, and the request that used it first was
        # served.
        sink[("refused", decision, session)] = {"status": status}

    def case_streaming(self):
        """The answer of the gateway reaches the client event by event.

        The upstream double produces its events over two seconds, so a body
        that arrives at once and a body that arrives event by event are not
        the same thing, and the proof tells them apart.
        """
        self.reset_stub()
        result = self.stream_request("dec-mstream", "sess-mstream")
        gap = None
        if result["first_event_ms"] is not None and result["last_event_ms"] is not None:
            gap = result["last_event_ms"] - result["first_event_ms"]
        self.check("stream: the request is served", result["status"] == 200,
                   "status %d" % result["status"])
        self.check("stream: the answer carries more than one event", result["events"] > 1,
                   "%d events" % result["events"])
        self.check("stream: the terminal event reaches the client", result["terminal_event"],
                   "terminal event")
        self.check("stream: the first event reaches the client before the last one is produced",
                   gap is not None and gap > 500,
                   "%s ms between the first and the last event" % gap)

    def case_concurrency(self):
        """A burst of concurrent managed requests keeps its own identity.

        Every request of the burst carries a decision of its own, and every
        decision is consumed once: the requests of a burst cannot exchange
        their decisions, their attempts or their usage events.
        """
        self.reset_stub()
        rounds = []
        for round_no in range(ROUNDS):
            names = []
            for index in range(CONCURRENCY):
                name = "mc%d%d" % (round_no, index)
                names.append(("dec-m" + name, "sess-m" + name))
            rounds.append(names)

        refused = []
        cancelled = []
        # The answer of every request of the burst, whatever the round it
        # belongs to: the proof looks at the whole burst and not only at the
        # last round of it.
        answers = {}
        for round_no, names in enumerate(rounds):
            sink = {}
            threads = []
            for index, (decision, session) in enumerate(names):
                if round_no == ROUNDS - 1 and index == CONCURRENCY - 1:
                    # The last request of the last round goes away in the
                    # middle of its stream: the cancellation of one request
                    # must not touch the others of the burst.
                    cancelled.append((decision, session))
                    threads.append(threading.Thread(target=self.cancel_request,
                                                     args=(decision, session, sink)))
                    continue
                threads.append(threading.Thread(target=self.stream_and_record,
                                                 args=(decision, session, sink)))
            if round_no == ROUNDS - 1:
                # The negative cases of the burst: a decision the Controller
                # does not know, a decision that is already consumed and a
                # decision of another session.
                refused = [
                    ("dec-foreign", "sess-foreign"),
                    (rounds[0][0][0], rounds[0][0][1]),
                    (names[1][0], "sess-another-session"),
                ]
                for decision, session in refused:
                    threads.append(threading.Thread(target=self.request_and_record,
                                                     args=(decision, session, sink)))
            for thread in threads:
                thread.start()
            for thread in threads:
                thread.join(180)
            answers.update(sink)

        expected = CONCURRENCY * ROUNDS
        # The usage events of a burst arrive after the requests that caused
        # them: the proof waits for them instead of reading the state of a
        # moment that is too early.
        self.wait_for_usage(expected)
        state = self.stub_state()
        calls = state.get("calls") or []
        usage = state.get("usage") or []
        admits = state.get("admits") or []
        identities = {(event.get("request_id"), event.get("attempt")) for event in usage}
        served = {}
        for event in usage:
            served.setdefault(event.get("decision_id"), []).append(event)

        self.check("concurrency: every request reached the provider exactly once",
                   len(calls) == expected, "%d provider calls" % len(calls))
        self.check("concurrency: every request produced exactly one usage event",
                   len(usage) == expected, "%d usage events" % len(usage))
        self.check("concurrency: the usage events carry distinct identities",
                   len(identities) == expected, "%d distinct identities" % len(identities))
        self.check("concurrency: every attempt was admitted once",
                   len(admits) == expected, "%d admissions" % len(admits))
        self.check("concurrency: every decision of the burst was accounted once",
                   len(served) == expected and all(len(events) == 1 for events in served.values()),
                   "%d accounted decisions" % len(served))
        self.check("concurrency: the foreign, the consumed and the mismatched decision were refused",
                   len(refused) == 3 and all(
                       (answers.get(("refused",) + entry) or {}).get("status") not in (200, 0)
                       for entry in refused),
                   "%s" % [((answers.get(("refused",) + entry) or {}).get("status")) for entry in refused])
        # The cancellation of one request does not change the outcome of the
        # others: every other request of the burst was served and accounted.
        cancelled_id = cancelled[0][0] if cancelled else ""
        outcomes = {}
        for decision, events in served.items():
            for event in events:
                outcomes[str(event.get("outcome"))] = outcomes.get(str(event.get("outcome")), 0) + 1
        self.check("concurrency: the cancelled request was accounted once",
                   len(served.get(cancelled_id) or []) == 1,
                   "%s / %s" % (served.get(cancelled_id), answers.get(cancelled[0] if cancelled else None)))
        self.check("concurrency: every other request of the burst was accounted once",
                   len([decision for decision in served if decision != cancelled_id]) == expected - 1,
                   "%s" % outcomes)
        # Every request of the burst but the cancelled one is served: the
        # cancellation of one request leaves the other requests alone, and
        # they are not merely accounted, they are answered.
        others = [entry for names in rounds for entry in names if entry not in cancelled]
        answered = [answers.get(entry) or {} for entry in others]
        self.check("concurrency: every other request of the burst was served",
                   len(others) == expected - 1 and all(
                       entry.get("status") == 200 and (entry.get("events") or 0) > 0
                       for entry in answered),
                   "%s" % [entry.get("status") for entry in answered])

    def case_shutdown(self):
        """The gateway stops inside the grace period and keeps the events.

        The Controller refuses the usage of this round, so the events of the
        attempts stay on the volume. A stream is in flight when the container
        is stopped: the client of the stream must not hang, and the events
        that were not delivered have to be delivered after the restart.
        """
        self.reset_stub()
        http("POST", "http://127.0.0.1:%d/control" % self.stub_port, {"usage_status": 503})
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8}
        status, _ = http("POST", self.gateway + "/v1/chat/completions", payload,
                         {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": "dec-mstop", "x-qr-sid": "sess-mstop"})
        self.check("shutdown: the request before the stop is served", status == 200,
                   "status %d" % status)

        sink = {}
        progress = {}
        thread = threading.Thread(target=self.stream_and_record_progress,
                                   args=("dec-mstopstream", "sess-mstopstream", sink, progress))
        thread.start()
        # The stream is in flight when the container is stopped: the proof
        # waits for the first event of the stream instead of sleeping and
        # hoping that the request was already there.
        deadline = time.time() + 60
        while time.time() < deadline and not progress.get("first_event_ms"):
            time.sleep(0.2)
        self.check("shutdown: the stream is in flight when the container is stopped",
                   bool(progress.get("first_event_ms")),
                   "first event %s ms" % progress.get("first_event_ms"))

        started = time.monotonic()
        stop = subprocess.run(["docker", "stop", "--timeout", "60", self.container],
                              capture_output=True, text=True)
        elapsed = time.monotonic() - started
        self.check("shutdown: the container stops inside the grace period",
                   stop.returncode == 0 and elapsed < 60, "%.1f s" % elapsed)
        state = subprocess.run(["docker", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}",
                                 self.container], capture_output=True, text=True).stdout.strip()
        self.check("shutdown: the container exited", state.startswith("exited"), state)

        # The client of the stream in flight must not hang: the answer was
        # drained or the connection ended, and one of the two is enough for
        # the caller. A client that waits for an answer that will never come
        # is a broken shutdown.
        thread.join(60)
        hung = thread.is_alive()
        result = sink.get(("dec-mstopstream", "sess-mstopstream")) or {}
        self.check("shutdown: the client of the stream in flight ends without hanging",
                   not hung, "%s" % ("the client is still waiting" if hung else result))
        drained = bool(result.get("terminal_event"))
        clean = not result.get("error") and int(result.get("events") or 0) > 0
        self.check("shutdown: the stream in flight was drained or ended cleanly",
                   drained or clean, "%s" % result)

        # The events of the volume survive the stop of the gateway: they are
        # the events of the attempts the Controller did not accept, and they
        # are the ones the restart has to deliver.
        pending = len(self.spool_events_on_the_volume())
        self.check("shutdown: the undelivered events are on the volume", pending >= 1,
                   "%d event files" % pending)

        started = int(time.time())
        subprocess.run(["docker", "start", self.container], capture_output=True, text=True)
        healthy = wait_for(self.gateway + "/health")
        self.check("shutdown: the gateway starts again", healthy, "health after the restart")
        spool = self.wait_for_spool(after=started)
        self.check("shutdown: the undelivered events wait on the volume",
                   (spool.get("pending") or 0) == pending, "pending %r" % spool.get("pending"))

        http("POST", "http://127.0.0.1:%d/control" % self.stub_port, {"usage_status": 0})
        delivered = []
        deadline = time.time() + 120
        while time.time() < deadline and len(delivered) < pending:
            delivered = self.stub_state().get("usage") or []
            if not delivered:
                time.sleep(2)
        self.check("shutdown: every undelivered event is delivered after the restart",
                   len(delivered) == pending, "%d usage events of %d" % (len(delivered), pending))
        records = self.spool_records()
        self.check("shutdown: the spool holds no record after the delivery", not records,
                   ", ".join(records))

    def write_report(self):
        report = {
            "image": self.image,
            "checks": self.checks,
            "status": "passed" if all(entry["ok"] for entry in self.checks) else "failed",
            # The summary is the part of the report that does not change from
            # one run to the next: the committed fixture is compared with it,
            # so a proof that lost a check fails the job.
            "summary": {
                "status": "passed" if all(entry["ok"] for entry in self.checks) else "failed",
                "checks": {entry["check"]: entry["ok"] for entry in self.checks},
            },
        }
        if self.report_path:
            os.makedirs(os.path.dirname(os.path.abspath(self.report_path)), exist_ok=True)
            with open(self.report_path, "w") as handle:
                json.dump(report, handle, indent=2)
                handle.write("\n")
        return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the published image reference, with its digest")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args()
    proof = Proof(args.image, args.report)
    try:
        ok = proof.run()
    finally:
        proof.cleanup()
        report = proof.write_report()
    print(json.dumps(report, indent=2))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
