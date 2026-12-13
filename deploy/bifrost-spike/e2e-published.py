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
import time

import httpx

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


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


CLIENT = httpx.Client(timeout=20, trust_env=False)


def http(method, url, body=None, headers=None, timeout=20):
    """Answer the status and the body of a request.

    The client is httpx: the proof does not carry a hand written HTTP client
    of its own, and a request that fails is a request with the status zero
    and not an exception that hides the rest of the proof.
    """
    data = None if body is None else json.dumps(body).encode()
    request_headers = {"Content-Type": "application/json"}
    request_headers.update(headers or {})
    try:
        response = CLIENT.request(method, url, content=data, headers=request_headers, timeout=timeout)
        return response.status_code, response.content
    except httpx.HTTPError as err:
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

        A reading that failed is not an empty status: the proof refuses to
        pass a spool it could not read, and an unknown state is not a
        healthy state.
        """
        result = subprocess.run(
            ["docker", "exec", self.container, "cat", "/app/data/usage-outbox/status.json"],
            capture_output=True, text=True, timeout=60)
        if result.returncode != 0:
            return None
        try:
            document = json.loads(result.stdout)
        except ValueError:
            return None
        if not isinstance(document, dict):
            return None
        return document

    def spool_events(self):
        """List the pending events of the spool from inside the container."""
        result = subprocess.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            capture_output=True, text=True, timeout=60)
        if result.returncode != 0:
            return None
        return [name for name in result.stdout.split() if name.startswith("event-")]

    def spool_records(self):
        """List the records of the spool from inside the container.

        Every kind of record is listed and not only the pending events: a
        reservation, a dead letter and a quarantined file are records of the
        spool too, so the proof of an empty spool is the absence of all of
        them and not the absence of the files of one kind.
        """
        result = subprocess.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            capture_output=True, text=True, timeout=60)
        if result.returncode != 0:
            return None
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
            if spool is None:
                time.sleep(1)
                continue
            updated = spool.get("updated_at_unix") or 0
            if spool and updated >= after:
                return spool
            time.sleep(1)
        return self.spool_status()

    def check_spool(self, name, spool):
        """Check the state of the spool against the contract of the spool."""
        if spool is None:
            self.check("spool: the state of the spool is readable%s" % name, False,
                       "the status of the spool could not be read")
            return False
        self.check("spool: the state of the spool is written", bool(spool), name)
        for field in ("healthy", "pending", "delivered", "dead_letter", "corrupt",
                      "reservations", "uncertain", "storage_errors", "recovery_errors"):
            if field not in spool:
                self.check("spool: the state of the spool is complete%s" % name, False,
                           "the status of the spool has no field %s" % field)
                return False
        self.check("spool: the backlog is empty%s" % name, spool.get("pending") == 0,
                   "pending %r" % spool.get("pending"))
        self.check("spool: nothing is dead lettered%s" % name, spool.get("dead_letter") == 0,
                   "dead letter %r" % spool.get("dead_letter"))
        self.check("spool: no file is quarantined%s" % name, spool.get("corrupt", 0) == 0,
                   "corrupt %r" % spool.get("corrupt"))
        self.check("spool: no reservation is left%s" % name, spool.get("reservations", 0) == 0,
                   "reservations %r" % spool.get("reservations"))
        self.check("spool: no arming is in doubt%s" % name, spool.get("uncertain", 0) == 0,
                   "uncertain %r" % spool.get("uncertain"))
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
        if events is None:
            self.check("spool: the records of the spool are readable", False,
                       "the records of the spool could not be read")
            return False
        self.check("spool: the undelivered event is on the volume", len(events) == 1,
                   "%d event files" % len(events))
        records = self.spool_records()
        if records is None:
            self.check("spool: the records of the spool are readable", False,
                       "the records of the spool could not be read")
            return False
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
        if spool is None:
            self.check("spool: the state of the spool is readable after the restart", False,
                       "the status of the spool could not be read")
            return False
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
        if records is None:
            self.check("spool: the records of the spool are readable", False,
                       "the records of the spool could not be read")
            return False
        self.check("spool: the spool holds no record after the delivery", not records,
                   ", ".join(records))
        spool = self.wait_for_spool(after=restarted_at)
        self.check_spool(" after the delivery", spool)

        return all(entry["ok"] for entry in self.checks)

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
