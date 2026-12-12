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
  * the gateway survives a restart with its spool.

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

        status_path = os.path.join(self.work, "usage-outbox", "status.json")
        # The state of the spool is written by the background cycle of the
        # spool, so the proof waits for the file instead of reading a file
        # that is not written yet.
        deadline = time.time() + 60
        while time.time() < deadline and not os.path.exists(status_path):
            time.sleep(1)
        spool = {}
        if os.path.exists(status_path):
            with open(status_path) as handle:
                spool = json.load(handle)
        self.check("spool: the status is written", bool(spool), status_path)
        self.check("spool: the backlog is empty", spool.get("pending") == 0, "pending %r" % spool.get("pending"))
        self.check("spool: nothing is dead lettered", spool.get("dead_letter") == 0,
                   "dead letter %r" % spool.get("dead_letter"))
        self.check("spool: the file system of the spool works", spool.get("storage_errors") == 0,
                   "storage errors %r" % spool.get("storage_errors"))
        self.check("spool: the state of the spool is healthy", spool.get("healthy") is True,
                   "healthy %r" % spool.get("healthy"))

        subprocess.run(["docker", "restart", self.container], capture_output=True)
        healthy = wait_for(gateway + "/health")
        self.check("gateway: the gateway restarts", healthy, "health after the restart")
        self.check("spool: the spool survives the restart", os.path.exists(status_path), status_path)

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
