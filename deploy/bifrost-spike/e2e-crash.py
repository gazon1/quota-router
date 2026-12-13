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
decision are delivered, the spool holds no record that waits and the status
of the spool agrees with the records of the disk. The proof waits for that
state with a deadline and reports the state it stopped in when the state
does not come: the log of the gateway, the state of the Controller and the
state of the spool are the three halves of the proof.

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
import urllib.error
import urllib.request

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
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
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
        self.work = tempfile.mkdtemp(prefix="bifrost-crash-")
        self.container = "bifrost-crash-%d" % os.getpid()
        self.containers = []
        self.stub = None
        self.stub_port = free_port()
        self.gateway_port = free_port()

    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": detail})
        print("%-52s %s %s" % (name, "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    def cleanup(self):
        for container in self.containers:
            subprocess.run(["docker", "rm", "-f", container], capture_output=True)
        if self.stub:
            self.stub.terminate()
            try:
                self.stub.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.stub.kill()
        shutil.rmtree(self.work, ignore_errors=True)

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
        result = subprocess.run(command, capture_output=True, text=True)
        if result.returncode != 0:
            self.check("gateway: the container starts", False, result.stderr.strip()[:200])
            return False
        os.chmod(work, 0o777)
        return True

    def logs(self):
        result = subprocess.run(["docker", "logs", self.container], capture_output=True, text=True)
        return result.stdout + result.stderr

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
        while time.monotonic() < deadline:
            logs = self.logs()
            if ('%s "%s"' % (CRASH_MARKER, point)) in logs:
                return True
            time.sleep(1)
        return False

    def kill_container(self):
        """Kill the process of the gateway.

        The kill is not a stop: the process of a stopped container flushes
        what it holds, and a crash does not.
        """
        result = subprocess.run(["docker", "kill", self.container], capture_output=True, text=True)
        if result.returncode != 0:
            return False, result.stderr.strip()[:200]
        return True, "the container was killed"

    def records_of_the_crash(self):
        """List the records of the spool of the killed container.

        The files of the spool belong to the uid of the image, so the runner
        of the proof cannot read them through the bind mount. The daemon of
        Docker can: the copy leaves the container as it was, and the files
        are the files the crash left behind.
        """
        target = tempfile.mkdtemp(prefix="bifrost-crash-copy-")
        result = subprocess.run(["docker", "cp", "%s:/app/data/usage-outbox" % self.container, target],
                                capture_output=True, text=True)
        if result.returncode != 0:
            return []
        names = []
        for name in os.listdir(os.path.join(target, "usage-outbox")):
            if name and not name.startswith("status.json"):
                names.append(name)
        shutil.rmtree(target, ignore_errors=True)
        return sorted(names)

    def spool_status(self):
        """Read the status of the spool from inside the container."""
        result = subprocess.run(
            ["docker", "exec", self.container, "cat", "/app/data/usage-outbox/status.json"],
            capture_output=True, text=True)
        if result.returncode != 0:
            return {}
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {}

    def spool_records(self):
        """List the records of the spool from inside the container."""
        result = subprocess.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            capture_output=True, text=True)
        if result.returncode != 0:
            return []
        return [name for name in result.stdout.split()
                if name and not name.startswith("status.json")]

    def wait_for_spool(self, timeout=60):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            spool = self.spool_status()
            if spool:
                return spool
            time.sleep(1)
        return self.spool_status()

    def stub_state(self):
        status, body = http("GET", self.stub_url("/state"))
        if status != 200:
            return {}
        try:
            return json.loads(body)
        except ValueError:
            return {}

    def usage_events(self, decision):
        return [event for event in self.stub_state().get("usage", [])
                if event.get("decision_id") == decision]

    def state_of(self, decision):
        """Read the state a case ends in: the Controller, the spool, the disk.

        The state of a case is one reading: the events the Controller holds,
        the status of the spool and the records of the spool are read
        together, so a state that is never held by the gateway is never seen
        as a state of the case.
        """
        return {
            "events": self.usage_events(decision),
            "spool": self.spool_status(),
            "records": self.spool_records(),
        }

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

    def is_terminal(self, state, expected):
        """Tell whether a state is the terminal state of a case."""
        if len(state["events"]) != expected["events"]:
            return False
        if state["records"]:
            return False
        spool = state["spool"]
        if spool.get("pending", 0) != expected.get("pending", 0):
            return False
        if spool.get("reservations", 0) != expected.get("reservations", 0):
            return False
        return True

    def diagnostics(self, decision, state):
        """Describe the state a case stopped in.

        A case that does not reach its terminal state has to say where it
        stopped: the log of the gateway, the state of the Controller and the
        state of the spool are the three halves of the proof, and a timeout
        without them is a timeout nobody can act on.
        """
        logs = self.logs().splitlines()
        tail = "\n".join(logs[-25:])
        controller = json.dumps(self.stub_state(), indent=2)[:2000]
        spool = json.dumps(state.get("spool", {}), indent=2)
        records = ", ".join(state.get("records", []))
        events = len(self.usage_events(decision))
        return ("the gateway said:\n%s\nthe Controller holds %d usage events:\n%s\n"
                "the spool says:\n%s\nthe records of the spool: %s"
                % (tail, events, controller, spool, records))

    def send_request(self, decision, session):
        """Send a request with a decision and wait for its answer.

        The answer of a request that reached a seam of the crash never comes:
        the proof kills the container instead of waiting for a timeout that
        would prove nothing.
        """
        answer = {}

        def run():
            answer["status"], answer["body"] = http(
                "POST", self.gateway_url() + "/v1/chat/completions",
                {"model": MODEL, "messages": [{"role": "user", "content": "ping"}], "max_tokens": 8},
                {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": decision, "x-qr-sid": session},
                timeout=180)

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        return thread

    def crash(self, name, crash_point, decision, session, expected, usage_status=0):
        """Run one case of the matrix: crash at the seam and start again.

        The observations of the case are returned: the records the crash left
        on the disk, the state of the spool after the restart and the state
        of the double of the Controller. The case ends in its terminal state
        or it does not end at all: a case that waits for a state that never
        comes is a case that failed, and it says where it stopped.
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
        http("POST", self.stub_url("/reset"), {})
        if usage_status:
            http("POST", self.stub_url("/control"), {"usage_status": usage_status})

        if not self.start_container(work, crash_point):
            return None
        healthy = wait_for(self.gateway_url() + "/health")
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
        thread.join(30)
        records = self.records_of_the_crash()

        # The gateway starts again without the seam: the restart of a real
        # deployment has no crash point in its environment.
        subprocess.run(["docker", "rm", "-f", self.container], capture_output=True)
        if not self.start_container(work):
            return None
        healthy = wait_for(self.gateway_url() + "/health")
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
                "terminal": self.state_of(decision),
                "spool": spool,
                "state": self.stub_state(),
                "events": self.usage_events(decision),
            }
        reached, state = self.wait_for_terminal(decision, expected)
        self.check("%s: the case reached its terminal state" % name, reached,
                   "%d usage events, %d records, spool %s"
                   % (len(state["events"]), len(state["records"]), state["spool"]))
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
        self.stub = subprocess.Popen([sys.executable, STUB],
                                     env=dict(os.environ, STUB_PORT=str(self.stub_port)),
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if not wait_for(self.stub_url("/state")):
            self.check("stub: the controller double answers", False, "no answer")
            return False

        self.crash_before_the_dispatch()
        self.crash_after_the_arming()
        self.crash_after_the_write_of_the_event()
        self.crash_while_the_controller_is_away()
        return all(entry["ok"] for entry in self.checks)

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
        self.check("crash before the dispatch: the provider was never called",
                   len(state.get("calls", [])) == 0, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash before the dispatch: no usage event was reported",
                   len(events) == 0, "%d usage events" % len(events))
        self.check("crash before the dispatch: the reservation was dropped",
                   outcome["spool"].get("reservations", 0) == 0,
                   "reservations %r" % outcome["spool"].get("reservations"))
        self.check("crash before the dispatch: the spool holds no record",
                   not outcome["terminal"]["records"], ", ".join(outcome["terminal"]["records"]))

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
        self.check("crash after the arming: the provider was called once",
                   len(state.get("calls", [])) == 1, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash after the arming: exactly one usage event",
                   len(events) == 1, "%d usage events" % len(events))
        if events:
            self.check("crash after the arming: the event is ambiguous",
                       events[0].get("outcome") == "AMBIGUOUS", "outcome %r" % events[0].get("outcome"))
            self.check("crash after the arming: the event carries the attempt",
                       events[0].get("attempt") == 1, "attempt %r" % events[0].get("attempt"))
        self.check("crash after the arming: the provider was not called again",
                   len(state.get("calls", [])) == 1, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash after the arming: the spool holds no record",
                   not outcome["terminal"]["records"], ", ".join(outcome["terminal"]["records"]))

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
        self.check("crash after the write of the event: the event and the reservation were on the disk",
                   any(name.startswith("event-") for name in outcome["records"]) and
                   any(name.startswith("resv-") for name in outcome["records"]),
                   ", ".join(outcome["records"]))
        self.check("crash after the write of the event: the provider was called once",
                   len(state.get("calls", [])) == 1, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash after the write of the event: the event was delivered exactly once",
                   len(events) == 1, "%d usage events" % len(events))
        if events:
            self.check("crash after the write of the event: the event is not ambiguous",
                       events[0].get("outcome") != "AMBIGUOUS", "outcome %r" % events[0].get("outcome"))
        self.check("crash after the write of the event: the reservation was dropped",
                   outcome["spool"].get("reservations", 0) == 0,
                   "reservations %r" % outcome["spool"].get("reservations"))
        self.check("crash after the write of the event: the spool holds no record",
                   not outcome["terminal"]["records"], ", ".join(outcome["terminal"]["records"]))

    # A crash while the Controller is unavailable: the event stays on the
    # volume and it is delivered exactly once when the Controller is back.
    def crash_while_the_controller_is_away(self):
        decision = "dec-mc4"
        outcome = self.crash("while-the-controller-is-away", "after-event-write",
                              decision, "sess-mc4", None, usage_status=503)
        if outcome is None:
            return
        state = outcome["state"]
        self.check("crash with the controller away: the event is on the volume",
                   any(name.startswith("event-") for name in outcome["records"]),
                   ", ".join(outcome["records"]))

        # The Controller is away: the event waits on the volume and nothing
        # is delivered. The proof waits for that state, so the case shows
        # that the event survived the crash while the Controller was
        # unavailable, and not only that it was delivered afterwards.
        waiting, held = self.wait_for_state(
            decision,
            lambda state: (state["spool"].get("pending") == 1 and
                           len(state["events"]) == 0 and
                           any(name.startswith("event-") for name in state["records"])))
        self.check("crash with the controller away: the event waits on the volume",
                   waiting, "pending %r, %d usage events, %s"
                   % (held["spool"].get("pending"), len(held["events"]),
                      ", ".join(held["records"])))
        if not waiting:
            self.check("crash with the controller away: the state the case stopped in",
                       False, self.diagnostics(decision, held))
            return
        self.check("crash with the controller away: the event was not delivered",
                   len(held["events"]) == 0,
                   "%d usage events" % len(held["events"]))
        spool = outcome["spool"]
        self.check("crash with the controller away: the event waits for the delivery",
                   spool.get("pending") == 1, "pending %r" % spool.get("pending"))

        # The Controller is back: the event is delivered exactly once and
        # the spool holds no record any more.
        http("POST", self.stub_url("/control"), {"usage_status": 0})
        reached, final = self.wait_for_terminal(decision, {"events": 1, "pending": 0, "reservations": 0})
        self.check("crash with the controller away: the case reached its terminal state",
                   reached, "%d usage events, %d records, spool %s"
                   % (len(final["events"]), len(final["records"]), final["spool"]))
        if not reached:
            self.check("crash with the controller away: the state the case stopped in",
                       False, self.diagnostics(decision, final))
            return
        delivered = final["events"]
        self.check("crash with the controller away: the event was delivered exactly once",
                   len(delivered) == 1, "%d usage events" % len(delivered))
        if delivered:
            self.check("crash with the controller away: the event is not ambiguous",
                       delivered[0].get("outcome") != "AMBIGUOUS", "outcome %r" % delivered[0].get("outcome"))
        final_state = self.stub_state()
        self.check("crash with the controller away: the provider was called once",
                   len(final_state.get("calls", [])) == 1,
                   "%d provider calls" % len(final_state.get("calls", [])))
        self.check("crash with the controller away: the spool holds no record",
                   not final["records"], ", ".join(final["records"]))

    def write_report(self):
        report = {
            "image": self.image,
            "checks": self.checks,
            "status": "passed" if all(entry["ok"] for entry in self.checks) else "failed",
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
    try:
        ok = proof.run()
    finally:
        proof.cleanup()
        report = proof.write_report()
    print(json.dumps(report, indent=2))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
