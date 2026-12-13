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

    def wait_for_crash_point(self, point, timeout=120):
        """Wait until the gateway says that it reached the seam.

        The proof kills the container at a named point of the state machine.
        A gateway that never reached the seam is not a crash at that point,
        and the proof says so instead of killing it anywhere.
        """
        deadline = time.time() + timeout
        while time.time() < deadline:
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
        deadline = time.time() + timeout
        while time.time() < deadline:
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

    def wait_for_usage(self, decision, timeout=120):
        """Wait until the Controller holds the events of a decision.

        The delivery of the spool is a background cycle of the gateway, so
        the event of a recovered attempt arrives a moment after the restart
        and not with it. The proof waits for the delivery instead of
        measuring the moment it happened to look.
        """
        deadline = time.time() + timeout
        events = self.usage_events(decision)
        while time.time() < deadline and not events:
            time.sleep(2)
            events = self.usage_events(decision)
        return events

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

    def crash(self, name, crash_point, decision, session, usage_status=0):
        """Run one case of the matrix: crash at the seam and start again.

        The observations of the case are returned: the records the crash left
        on the disk, the state of the spool after the restart and the state
        of the double of the Controller.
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
        return {
            "records": records,
            "spool": spool,
            "state": self.stub_state(),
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
        outcome = self.crash("before-the-dispatch", "after-admission", decision, "sess-mc1")
        if outcome is None:
            return
        state = outcome["state"]
        events = self.usage_events(decision)
        self.check("crash before the dispatch: the provider was never called",
                   len(state.get("calls", [])) == 0, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash before the dispatch: no usage event was reported",
                   len(events) == 0, "%d usage events" % len(events))
        self.check("crash before the dispatch: the reservation was dropped",
                   outcome["spool"].get("reservations", 0) == 0,
                   "reservations %r" % outcome["spool"].get("reservations"))
        self.check("crash before the dispatch: the spool holds no record",
                   not self.spool_records(), ", ".join(self.spool_records()))

    # A crash after the confirmed arming and before the terminal event: the
    # attempt reached the provider and its outcome is unknown, so the
    # attempt is reported once and the provider is never called again.
    def crash_after_the_arming(self):
        decision = "dec-mc2"
        outcome = self.crash("after-the-arming", "after-arming", decision, "sess-mc2")
        if outcome is None:
            return
        state = outcome["state"]
        events = self.wait_for_usage(decision)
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
                   not self.spool_records(), ", ".join(self.spool_records()))

    # A crash after the durable write of the event and before the removal of
    # the reservation: both files are on the disk, the event wins and the
    # reservation is dropped.
    def crash_after_the_write_of_the_event(self):
        decision = "dec-mc3"
        outcome = self.crash("after-the-write-of-the-event", "after-event-write", decision, "sess-mc3")
        if outcome is None:
            return
        state = outcome["state"]
        events = self.wait_for_usage(decision)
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
                   not self.spool_records(), ", ".join(self.spool_records()))

    # A crash while the Controller is unavailable: the event stays on the
    # volume and it is delivered exactly once when the Controller is back.
    def crash_while_the_controller_is_away(self):
        decision = "dec-mc4"
        outcome = self.crash("while-the-controller-is-away", "after-event-write",
                              decision, "sess-mc4", usage_status=503)
        if outcome is None:
            return
        state = outcome["state"]
        self.check("crash with the controller away: the event is on the volume",
                   any(name.startswith("event-") for name in outcome["records"]),
                   ", ".join(outcome["records"]))
        self.check("crash with the controller away: the event was not delivered",
                   len(self.usage_events(decision)) == 0,
                   "%d usage events" % len(self.usage_events(decision)))
        spool = outcome["spool"]
        self.check("crash with the controller away: the event waits for the delivery",
                   spool.get("pending") == 1, "pending %r" % spool.get("pending"))

        http("POST", self.stub_url("/control"), {"usage_status": 0})
        delivered = []
        deadline = time.time() + 120
        while time.time() < deadline and not delivered:
            delivered = self.usage_events(decision)
            if not delivered:
                time.sleep(2)
        self.check("crash with the controller away: the event was delivered exactly once",
                   len(delivered) == 1, "%d usage events" % len(delivered))
        if delivered:
            self.check("crash with the controller away: the event is not ambiguous",
                       delivered[0].get("outcome") != "AMBIGUOUS", "outcome %r" % delivered[0].get("outcome"))
        self.check("crash with the controller away: the provider was called once",
                   len(state.get("calls", [])) == 1, "%d provider calls" % len(state.get("calls", [])))
        self.check("crash with the controller away: the spool holds no record",
                   not self.spool_records(), ", ".join(self.spool_records()))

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
