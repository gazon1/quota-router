#!/usr/bin/env python3
"""Prove the deployment overlay of the Bifrost gateway (issue #198).

The proof brings the overlay of the deployment up on a compose project of
its own, with the upstream double of the spike as the provider, and it
proves what the overlay promises:

  * the gateway starts next to a healthy Controller, and the spool of the
    usage events is healthy and empty;
  * a request without the virtual key is refused with zero provider calls,
    from the host and from a second container of the deployment network;
  * a managed request is dispatched exactly once, its usage event reaches
    the Controller, and the spool drains afterwards;
  * the published port of the gateway is bound to the loopback of the host;
  * the rollback is one stop: the LiteLLM baseline answers, the Controller
    stays healthy, the records of the volume survive the stop, and the
    gateway recovers them when it starts again on the same volume.

The proof needs no credential of a provider and no deploy/.env: the keys of
the run are generated, and the provider of the run is the double of the
spike (deploy/bifrost-spike/stub.py).

The report holds the counts, the statuses and the name of the image, and
nothing else: no prompt, no answer of the provider and no credential.
"""
import argparse
import json
import os
import re
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
DEPLOY = os.path.join(REPO, "deploy")
COMPOSE_FILE = os.path.join(DEPLOY, "compose.yaml")
OVERLAY_FILE = os.path.join(DEPLOY, "compose.bifrost.override.yaml")
GATEWAY_CONFIG = os.path.join(DEPLOY, "bifrost-config.json")
CONTROLLER_CONFIG = os.path.join(DEPLOY, "bifrost-config.source.yaml")
LITELLM_CONFIG = os.path.join(DEPLOY, "litellm-config.yaml")
STUB = os.path.join(DEPLOY, "bifrost-spike", "stub.py")
USAGE_ROWS = os.path.join(DEPLOY, "bifrost-rollout", "usage-rows.py")

# The ports inside the containers are the ports of the deployment, and they
# do not change: the proof publishes them on the ports of the host that
# Docker assigns, so two proofs of the overlay can run at the same time
# without fighting for a port. The binding of the published port is still
# one of the things the proof is about: the ports of the host are read from
# Docker after the run, and the binding of the ports of the deployment is
# read from the files of the deployment.
GATEWAY_SERVICE_PORT = 8080
CONTROLLER_SERVICE_PORT = 8080
LITELLM_SERVICE_PORT = 4000
STUB_SERVICE_PORT = 8099
# The image of the double of the provider. It is a python of the same shape
# as the one of the spike, so the proof pulls nothing that the deployment
# does not pull.
STUB_IMAGE = "python:3.12-slim"
ALIAS = "free-coding"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"


def http(method, url, body=None, headers=None, timeout=30):
    """One HTTP request of the proof. The status 0 is a failure to talk."""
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


def wait_for(url, timeout=180):
    deadline = time.time() + timeout
    while time.time() < deadline:
        status, _ = http("GET", url, timeout=5)
        if status == 200:
            return True
        time.sleep(2)
    return False


def reserve_ports(count):
    """Reserve the ports of the host the run publishes on.

    The ports are free right now, and they are reserved together, so two
    ports of the same run are never the same port. The run keeps them for
    its whole life: a service that is stopped and started again comes back
    on the same port of the host, and the proof keeps talking to it.
    """
    socks = []
    ports = []
    try:
        for _ in range(count):
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            sock.bind(("127.0.0.1", 0))
            ports.append(sock.getsockname()[1])
            socks.append(sock)
    finally:
        for sock in socks:
            sock.close()
    return ports


def published_ports(paths):
    """The published ports of the deployment, as its own files name them.

    The proof reads the ports of the deployment from the files of the
    deployment: the binding of a published port is a property of the
    configuration, and the proof of the overlay says so even when the run
    of the proof publishes its own ports somewhere else.
    """
    found = []
    for path in paths:
        try:
            with open(path) as handle:
                text = handle.read()
        except OSError:
            continue
        for match in re.finditer(r'^\s*-\s*"([0-9a-zA-Z_.:\[\]-]+):(\d+):(\d+)"\s*$',
                                 text, re.MULTILINE):
            found.append({"file": os.path.basename(path),
                          "host_ip": match.group(1),
                          "host_port": int(match.group(2)),
                          "container_port": int(match.group(3))})
    return found


def classify_baseline(status, body):
    """The class of the answer of the baseline.

    The baseline of the deployment carries the alias-slice plugin, and the
    plugin compares the deployment of the decision with the deployment of
    LiteLLM. The catalogue of a Bifrost deployment names the instance of
    the gateway, so the baseline refuses the alias request by its own
    routing contract. Such an answer proves that the proxy is up and
    enforcing its contract, and it is told apart from a fault of the proxy
    by the message of the proxy.
    """
    if status == 0:
        return "no_answer"
    if 200 <= status < 300:
        return "served"
    try:
        document = json.loads(body or b"{}")
    except ValueError:
        document = {}
    error = document.get("error") or {}
    message = str(error.get("message") or "")
    kind = str(error.get("type") or "")
    if kind == "rate_limit_error" or status == 429:
        return "refused_by_the_provider"
    if "routing-plugin filtering" in message:
        return "refused_by_the_routing_contract"
    return "unknown"


class Proof:
    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.checks = []
        self.work = tempfile.mkdtemp(prefix="bifrost-overlay-")
        self.project = "quota-router-overlay-%d-%d" % (os.getpid(), int(time.time()))
        self.volume = "%s_bifrost-data" % self.project
        self.virtual_key = "sk-bf-overlay-%s" % secrets.token_hex(12)
        self.token = "overlay-token-%s" % secrets.token_hex(12)
        self.master_key = "sk-litellm-overlay-%s" % secrets.token_hex(12)
        self.override = os.path.join(self.work, "overlay-proof.yaml")
        # The ports of the host the run publishes on. They are read from
        # Docker after the project is up, so a proof that runs next to
        # another one never fights for a port.
        self.ports = {}
        self.cleaned = False
        # The ports of the host the run publishes on. They are free right
        # now and they belong to the run for its whole life.
        reserved = reserve_ports(4)
        self.host_ports = {
            "bifrost": reserved[0],
            "quota-controller": reserved[1],
            "litellm": reserved[2],
            "upstream": reserved[3],
        }

    # The verdict of the proof. Every condition of the gate is a check, and
    # a check that does not hold fails the report and the run.
    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": str(detail)[:200]})
        print("%-58s %s %s" % (name, "ok" if ok else "FAILED", str(detail)[:120]), flush=True)
        return bool(ok)

    def published_port(self, service, container_port):
        """The port of the host the service is published on.

        The port is read from Docker and not from the configuration of the
        run: Docker is the one that assigns it, and the proof uses the
        port it really got.
        """
        result = subprocess.run(self.compose("port", service, str(container_port)),
                                capture_output=True, text=True)
        if result.returncode != 0:
            return 0
        for line in result.stdout.splitlines():
            value = line.strip().rsplit(":", 1)[-1]
            try:
                return int(value)
            except ValueError:
                continue
        return 0

    def service_url(self, service, path=""):
        """The address of a service of the run on the loopback of the host."""
        return "http://127.0.0.1:%d%s" % (self.ports.get(service, 0), path)

    def gateway_url(self):
        return self.service_url("bifrost")

    def compose(self, *args):
        return ["docker", "compose", "-p", self.project,
                "-f", COMPOSE_FILE, "-f", OVERLAY_FILE, "-f", self.override] + list(args)

    def compose_run(self, *args, check=True):
        result = subprocess.run(self.compose(*args), capture_output=True, text=True,
                                env=self.environment())
        if check and result.returncode != 0:
            raise RuntimeError("docker compose %s failed: %s" % (
                " ".join(args), (result.stderr or result.stdout).strip()[:400]))
        return result

    def container_id(self, service):
        result = subprocess.run(self.compose("ps", "-q", service), capture_output=True, text=True)
        return result.stdout.strip().splitlines()[0] if result.stdout.strip() else ""

    def health_of(self, service):
        container = self.container_id(service)
        if not container:
            return "none"
        result = subprocess.run(
            ["docker", "inspect", "--format",
             "{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", container],
            capture_output=True, text=True)
        return result.stdout.strip()

    def wait_for_health(self, service, timeout=180):
        """Wait for the health check of Docker of a service.

        The health check of the container reads the state of the spool, and
        it has a start period: the health of the container is not known
        before the first check of the check.
        """
        deadline = time.time() + timeout
        while time.time() < deadline:
            health = self.health_of(service)
            if health in ("healthy", "unhealthy"):
                return health
            time.sleep(2)
        return self.health_of(service)

    def spool_state(self):
        result = subprocess.run(
            self.compose("exec", "-T", "bifrost", "cat", "/app/data/usage-outbox/status.json"),
            capture_output=True, text=True)
        if result.returncode != 0:
            return {}
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {}

    def wait_for_spool(self, healthy=True, timeout=120):
        deadline = time.time() + timeout
        while time.time() < deadline:
            spool = self.spool_state()
            if spool and (spool.get("healthy") is True) == healthy:
                return spool
            time.sleep(2)
        return self.spool_state()

    def volume_records(self):
        """The records of the spool on the volume of the gateway.

        The volume is read with a container of its own: the files of the
        spool belong to the uid of the gateway, and the proof reads them the
        way an operator reads them.
        """
        result = subprocess.run(
            ["docker", "run", "--rm", "-v", "%s:/data" % self.volume, "alpine:3", "sh", "-c",
             "ls /data/usage-outbox 2>/dev/null | grep -E '^(event|dead|resv|corrupt)-' | sort"],
            capture_output=True, text=True)
        return [line.strip() for line in result.stdout.splitlines() if line.strip()]

    def stub_state(self):
        status, body = http("GET", self.service_url("upstream", "/state"), timeout=10)
        if status != 200:
            return {}
        try:
            return json.loads(body)
        except ValueError:
            return {}

    def reset_stub(self):
        http("POST", self.service_url("upstream", "/reset"), {}, timeout=10)

    def stub_behavior(self, mode):
        http("POST", self.service_url("upstream", "/control"),
             {"instance": "a", "mode": mode}, timeout=10)

    def environment(self):
        """The environment of the compose run of the proof."""
        environment = dict(os.environ)
        environment.update({
            "BIFROST_VIRTUAL_KEY": self.virtual_key,
            "COMMANDCODE_API_KEY_A": "overlay-proof-key",
            "QUOTA_ROUTER_AUTH__TOKEN": self.token,
            "LITELLM_MASTER_KEY": self.master_key,
            "COMMAND_CODE_API_KEY": "overlay-proof-key",
            "MINIMAX_TOKEN_PLAN_KEY": "overlay-proof-key",
            "QUOTA_ROUTER_SELF_REPORTED_SECRET": "",
        })
        return environment

    # The files of the run: the configuration of the gateway with the double
    # of the provider as its upstream, the configuration of the baseline with
    # the same upstream, the environment of the run and the override of the
    # compose project.
    def write_files(self):
        with open(GATEWAY_CONFIG) as handle:
            document = json.load(handle)
        upstream = "http://upstream:%d/a" % STUB_SERVICE_PORT
        for instance in document["providers"].values():
            instance["network_config"]["base_url"] = upstream
            instance["network_config"]["allow_private_network"] = True
        gateway_config = os.path.join(self.work, "gateway-config.json")
        with open(gateway_config, "w") as handle:
            json.dump(document, handle, indent=2)

        with open(LITELLM_CONFIG) as handle:
            litellm = handle.read()
        # The baseline of the proof talks to the double as well: the proof
        # measures the deployment, not the provider of the deployment.
        litellm = re.sub(r"https://api\.commandcode\.ai/provider(/v1)?", upstream + r"\1", litellm)
        litellm_config = os.path.join(self.work, "litellm-config.yaml")
        with open(litellm_config, "w") as handle:
            handle.write(litellm)

        env_file = os.path.join(self.work, ".env")
        with open(env_file, "w") as handle:
            handle.write("LITELLM_MASTER_KEY=%s\n" % self.master_key)
            handle.write("COMMAND_CODE_API_KEY=overlay-proof-key\n")
            handle.write("MINIMAX_TOKEN_PLAN_KEY=overlay-proof-key\n")

        plugin = os.path.join(DEPLOY, "litellm-alias-slice", "plugin")
        with open(self.override, "w") as handle:
            handle.write("""# The override of the proof of the overlay (issue #198).
#
# It changes the addresses and the files of the run and nothing else: the
# overlay of the deployment is the overlay of the repository, and the
# services of the run are the services of the deployment.
services:
  bifrost:
    image: %s
    ports: !override
      - "127.0.0.1:%d:%d"
    volumes:
      - bifrost-data:/app/data
      - %s:/app/data/config.json:ro
  quota-controller:
    ports: !override
      - "127.0.0.1:%d:%d"
    volumes:
      - controller-db:/var/lib/quota-router
      - %s:/etc/quota-router/config.yaml:ro
    environment:
      QUOTA_ROUTER_CONFIG_FILE: /etc/quota-router/config.yaml
      QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY: "overlay-proof-key"
  litellm:
    ports: !override
      - "127.0.0.1:%d:%d"
    env_file: !override
      - %s
    volumes:
      - %s:/app/config.yaml:ro
      - %s:/app/custom_callbacks.py:ro
      - %s:/app/alias_slice_plugin.py:ro
      - %s:/app/alias_slice_policy.py:ro
  upstream:
    image: %s
    command: ["python3", "/app/stub.py"]
    networks: [internal]
    ports:
      - "127.0.0.1:%d:%d"
    volumes:
      - %s:/app/stub.py:ro
    environment:
      STUB_PORT: "%d"
      STUB_HOST: "0.0.0.0"
""" % (self.image, self.host_ports["bifrost"], GATEWAY_SERVICE_PORT, gateway_config,
       self.host_ports["quota-controller"], CONTROLLER_SERVICE_PORT, CONTROLLER_CONFIG,
       self.host_ports["litellm"], LITELLM_SERVICE_PORT, env_file,
       litellm_config,
       os.path.join(DEPLOY, "custom_callbacks.py"),
       os.path.join(plugin, "alias_slice_plugin.py"),
       os.path.join(plugin, "alias_slice_policy.py"),
       STUB_IMAGE,
       self.host_ports["upstream"], STUB_SERVICE_PORT,
       STUB, STUB_SERVICE_PORT))

    def ask_decision(self, session):
        """Ask the Controller for one decision of the alias.

        The answer is not stored: only the identity of the decision is used.
        """
        payload = {"version": 1, "session_id": session, "capabilities": {},
                   "override": {"model_alias": ALIAS}}
        status, body = http("POST", self.service_url("quota-controller", "/v1/routing/select"),
                            payload, {"authorization": "Bearer " + self.token}, timeout=30)
        if status != 200:
            return ""
        try:
            document = json.loads(body)
        except ValueError:
            return ""
        decision = document.get("decision") or document
        return str(decision.get("decision_id") or "")

    def usage_rows(self, decision):
        """The rows of the Controller for one decision."""
        status, body = http("GET", self.service_url("quota-controller", "/v1/usage"),
                            None, {"authorization": "Bearer " + self.token}, timeout=30)
        if status != 200:
            return {"rows": 0, "attempts": [], "outcomes": []}
        result = subprocess.run([sys.executable, USAGE_ROWS, decision], input=body.decode("utf-8", "replace"),
                                capture_output=True, text=True)
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {"rows": 0, "attempts": [], "outcomes": []}

    def managed_request(self, decision, session, timeout=60):
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}],
                   "max_tokens": 8}
        return http("POST", self.gateway_url() + "/v1/chat/completions", payload,
                    {"x-bf-vk": self.virtual_key, "x-qr-did": decision, "x-qr-sid": session},
                    timeout=timeout)

    def network_of(self, service):
        container = self.container_id(service)
        if not container:
            return ""
        result = subprocess.run(
            ["docker", "inspect", "--format",
             "{{range $name, $network := .NetworkSettings.Networks}}{{$name}}{{end}}", container],
            capture_output=True, text=True)
        return result.stdout.strip()

    def request_from_a_container(self, network):
        """A request to the gateway from a second container of the network.

        The container is a python of the same image as the double of the
        provider, so the proof pulls nothing that it does not use already.
        The answer is the status of the request: the gateway refuses a
        caller without the virtual key, and the refusal is the proof.
        """
        script = (
            "import urllib.request,urllib.error\n"
            "body=b'{\"model\":\"%s\",\"messages\":[{\"role\":\"user\",\"content\":\"ping\"}]}'\n"
            "request=urllib.request.Request('http://bifrost:8080/v1/chat/completions',"
            "data=body,method='POST')\n"
            "request.add_header('Content-Type','application/json')\n"
            "try:\n"
            "    urllib.request.urlopen(request,timeout=20)\n"
            "    print(200)\n"
            "except urllib.error.HTTPError as error:\n"
            "    print(error.code)\n"
            "except Exception:\n"
            "    print(0)\n" % MODEL)
        result = subprocess.run(
            ["docker", "run", "--rm", "--network", network, STUB_IMAGE, "python3", "-c", script],
            capture_output=True, text=True)
        try:
            return int(result.stdout.strip().splitlines()[-1])
        except (ValueError, IndexError):
            return 0

    def port_bindings(self):
        container = self.container_id("bifrost")
        if not container:
            return []
        result = subprocess.run(
            ["docker", "inspect", "--format", "{{json .NetworkSettings.Ports}}", container],
            capture_output=True, text=True)
        try:
            ports = json.loads(result.stdout)
        except ValueError:
            return []
        bindings = []
        for entries in (ports or {}).values():
            for entry in entries or []:
                bindings.append({"host_ip": entry.get("HostIp", ""),
                                 "host_port": entry.get("HostPort", "")})
        return bindings

    def cleanup(self):
        """Remove the resources of the run, and nothing else.

        The cleanup runs whatever the run did: an error in the files, in
        the start of the project or in a check of the proof leaves the same
        resources behind as a run that passed. The project of the run has a
        name of its own, so the cleanup never touches the resources of
        another run.
        """
        if self.cleaned:
            return
        self.cleaned = True
        if os.environ.get("OVERLAY_KEEP"):
            print("the project %s is kept for the inspection of the run" % self.project, flush=True)
            return
        # The containers of the project go away first: a container that is
        # still running keeps its volume and its ports.
        subprocess.run(self.compose("down", "-v", "--remove-orphans"), capture_output=True, text=True,
                       env=self.environment())
        # A container that survived the stop of the project is removed by its
        # name, and only by its name: the resources of another run are not
        # touched.
        leftovers = subprocess.run(
            ["docker", "ps", "-aq", "--filter",
             "label=com.docker.compose.project=%s" % self.project],
            capture_output=True, text=True)
        names = [line.strip() for line in leftovers.stdout.splitlines() if line.strip()]
        if names:
            subprocess.run(["docker", "rm", "-f"] + names,
                           capture_output=True, text=True)
        shutil.rmtree(self.work, ignore_errors=True)

    def read_ports(self):
        """The ports of the host the services of the run are published on.

        The ports are the ones Docker assigned: the proof does not guess a
        port and does not fight for one with another run of the proof.
        """
        self.ports = {
            "bifrost": self.published_port("bifrost", GATEWAY_SERVICE_PORT),
            "quota-controller": self.published_port("quota-controller", CONTROLLER_SERVICE_PORT),
            "litellm": self.published_port("litellm", LITELLM_SERVICE_PORT),
            "upstream": self.published_port("upstream", STUB_SERVICE_PORT),
        }
        return self.ports

    def ports_match(self):
        """The ports of the host are the ones the run asked for.

        The proof asks for the ports of the host it reserved, and it reads
        the ports Docker published. The two are the same, and a proof that
        talks to another port talks to another run.
        """
        return self.ports == self.host_ports

    def run(self):
        self.write_files()
        self.compose_run("build", "quota-controller")
        self.compose_run("up", "-d")
        ports = self.read_ports()
        self.check("overlay: the run publishes the ports of the host",
                   all(ports.values()), "%s" % ports)
        if not all(ports.values()):
            return False
        self.check("overlay: the run publishes the ports it reserved",
                   self.ports_match(), "%s of %s" % (self.ports, self.host_ports))
        if not self.ports_match():
            return False

        controller = self.service_url("quota-controller")
        litellm = self.service_url("litellm")

        self.check("overlay: the controller becomes healthy",
                   wait_for(controller + "/health"), controller + "/health")
        self.check("overlay: the gateway becomes healthy",
                   wait_for(self.gateway_url() + "/health"), self.gateway_url() + "/health")
        self.check("overlay: the baseline becomes healthy",
                   wait_for(litellm + "/health/liveliness"), litellm + "/health/liveliness")
        health = self.wait_for_health("bifrost")
        self.check("overlay: the health check of the gateway is healthy",
                   health == "healthy", health)
        spool = self.wait_for_spool()
        self.check("overlay: the spool of the usage events is healthy",
                   spool.get("healthy") is True, "healthy %r" % spool.get("healthy"))
        self.check("overlay: the spool of the usage events is empty",
                   spool.get("pending") == 0 and spool.get("dead_letter", 0) == 0,
                   "pending %r dead letter %r" % (spool.get("pending"), spool.get("dead_letter")))

        # The authentication is the boundary of the inference endpoint: a
        # caller without the virtual key is refused and reaches no provider.
        self.reset_stub()
        status, _ = http("POST", self.gateway_url() + "/v1/chat/completions",
                         {"model": MODEL, "messages": [{"role": "user", "content": "ping"}]}, timeout=30)
        self.check("overlay: a caller without the virtual key is refused", status == 401,
                   "status %d" % status)
        calls = self.stub_state().get("calls") or []
        self.check("overlay: the refused request calls no provider", len(calls) == 0,
                   "%d provider calls" % len(calls))

        network = self.network_of("bifrost")
        status = self.request_from_a_container(network) if network else 0
        self.check("overlay: a container of the network without the key is refused",
                   status == 401, "status %d" % status)
        calls = self.stub_state().get("calls") or []
        self.check("overlay: the refused request of the container calls no provider",
                   len(calls) == 0, "%d provider calls" % len(calls))

        # The managed path: one decision, one dispatch, one usage event, and
        # a spool that drains afterwards.
        self.reset_stub()
        decision = self.ask_decision("overlay-managed")
        self.check("overlay: the controller publishes a decision", bool(decision), decision)
        status, _ = self.managed_request(decision, "overlay-managed")
        self.check("overlay: the managed request is served", status == 200, "status %d" % status)
        calls = self.stub_state().get("calls") or []
        self.check("overlay: the managed request reached the provider once", len(calls) == 1,
                   "%d provider calls" % len(calls))
        # The provider instance of the request is the one the catalogue of
        # the deployment names for the model of the request: the request
        # does not reach a provider of its own.
        instance = calls[0].get("instance") if calls else ""
        self.check("overlay: the managed request reached the intended provider instance",
                   instance == "a", "instance %r" % instance)
        rows = self.usage_rows(decision)
        self.check("overlay: the usage event reaches the controller", rows.get("rows") == 1,
                   "%s" % rows)
        self.check("overlay: the usage event carries the attempt", rows.get("attempts") == ["1"],
                   "%s" % rows)
        spool = self.wait_for_spool()
        self.check("overlay: the spool drains after the managed request",
                   spool.get("healthy") is True and spool.get("pending") == 0,
                   "pending %r healthy %r" % (spool.get("pending"), spool.get("healthy")))

        # The published ports of the deployment itself are bound to the
        # loopback of the host. The proof reads them from the files of the
        # deployment: the run of the proof publishes its own ports
        # somewhere else, and the security of the deployment is a property
        # of the configuration, not of the run of the proof.
        published = published_ports([COMPOSE_FILE, OVERLAY_FILE])
        self.check("overlay: the deployment publishes its ports", bool(published),
                   "%s" % published)
        self.check("overlay: every published port of the deployment is bound to the loopback",
                   bool(published) and all(entry["host_ip"] in ("127.0.0.1", "::1")
                                           for entry in published),
                   "%s" % published)

        # The port of the gateway is published on the loopback of the host.
        # The network of the deployment is not an isolation boundary: the
        # key is the authentication boundary.
        bindings = self.port_bindings()
        self.check("overlay: the gateway publishes a port", bool(bindings), "%s" % bindings)
        self.check("overlay: the published port is bound to the loopback of the host",
                   bool(bindings) and all(entry["host_ip"] in ("127.0.0.1", "::1") for entry in bindings),
                   "%s" % bindings)

        self.rollback()
        return all(entry["ok"] for entry in self.checks)

    def rollback(self):
        """The rollback: the gateway goes away and comes back.

        The events that the Controller did not accept stay on the volume, so
        the restart of the gateway has to deliver them. The proof makes one
        of them: the provider of the run is slow while the Controller is
        stopped, so the attempt is dispatched and its usage event cannot be
        delivered.
        """
        # The Controller is stopped while the provider is slow: the attempt
        # is dispatched, and the event of the attempt cannot be delivered.
        self.reset_stub()
        self.stub_behavior("timeout")
        decision = self.ask_decision("overlay-undelivered")
        if not decision:
            self.check("rollback: the controller publishes a decision", False, "no decision")
            return
        outcome = {}

        def send():
            outcome["status"] = self.managed_request(decision, "overlay-undelivered", timeout=90)[0]

        thread = threading.Thread(target=send)
        thread.start()
        # The proof waits for the call of the provider: the request is
        # dispatched, and only then the Controller goes away.
        deadline = time.time() + 60
        while time.time() < deadline and not (self.stub_state().get("calls") or []):
            time.sleep(0.5)
        self.compose_run("stop", "quota-controller")
        thread.join(120)
        self.stub_behavior("ok")
        self.check("rollback: the dispatched request was served", outcome.get("status") == 200,
                   "status %r" % outcome.get("status"))

        # The event of the attempt is on the volume and cannot be delivered:
        # the Controller is gone.
        records = self.volume_records()
        self.check("rollback: the undelivered event is on the volume", len(records) >= 1,
                   "%d records" % len(records))

        # The rollback: the gateway goes away. The Controller comes back and
        # stays healthy, and the baseline of the deployment answers again.
        self.compose_run("stop", "bifrost")
        status, _ = http("GET", self.gateway_url() + "/health", timeout=10)
        self.check("rollback: the gateway is gone after the stop", status == 0, "status %d" % status)
        self.compose_run("up", "-d", "quota-controller")
        self.check("rollback: the controller answers after the stop",
                   wait_for(self.service_url("quota-controller", "/health")),
                   "the health of the controller")
        status, _ = http("GET", self.service_url("litellm", "/health/liveliness"), timeout=30)
        self.check("rollback: the baseline answers after the stop", status == 200, "status %d" % status)

        baseline_decision = self.ask_decision("overlay-rollback")
        status, body = http("POST", self.service_url("litellm", "/v1/chat/completions"),
                            {"model": ALIAS, "messages": [{"role": "user", "content": "ping"}],
                             "metadata": {"decision_id": baseline_decision, "session_id": "overlay-rollback"}},
                            {"authorization": "Bearer " + self.master_key}, timeout=60)
        outcome = classify_baseline(status, body)
        self.check("rollback: the baseline answers the request of the alias",
                   outcome in ("served", "refused_by_the_routing_contract"),
                   "%s (status %d)" % (outcome, status))

        # The records of the volume survive the stop of the gateway.
        records_after = self.volume_records()
        self.check("rollback: the records of the spool survive the stop",
                   bool(records) and set(records).issubset(set(records_after)),
                   "%s" % records_after)

        # The gateway comes back on the same volume and recovers the records
        # it did not deliver: the event of the undelivered attempt reaches
        # the Controller exactly once.
        self.compose_run("up", "-d", "bifrost")
        self.check("rollback: the gateway starts again",
                   wait_for(self.gateway_url() + "/health"), "the health of the gateway")
        rows = {"rows": 0, "attempts": [], "outcomes": []}
        deadline = time.time() + 120
        while time.time() < deadline and rows.get("rows") != 1:
            time.sleep(2)
            rows = self.usage_rows(decision)
        self.check("rollback: the recovered event reaches the controller", rows.get("rows") == 1,
                   "%s" % rows)
        # The event of the attempt is delivered once: the recovery of the
        # volume does not repeat a delivery, and the row carries the
        # request of the attempt it belongs to.
        requests = rows.get("requests") or []
        self.check("rollback: the recovered event is delivered exactly once",
                   len(requests) == 1 and len(set(requests)) == 1,
                   "%s" % rows)
        spool = self.wait_for_spool()
        self.check("rollback: the spool drains after the recovery",
                   spool.get("healthy") is True and spool.get("pending") == 0,
                   "pending %r healthy %r" % (spool.get("pending"), spool.get("healthy")))


def write_report(path, image, checks):
    passed = all(entry["ok"] for entry in checks)
    document = {
        "image": image,
        "checks": checks,
        "status": "passed" if passed else "failed",
        "summary": {
            "status": "passed" if passed else "failed",
            "checks": {entry["check"]: entry["ok"] for entry in checks},
        },
        "gate": "the overlay starts, the managed path works, and the rollback is one stop",
        "upstream": "the upstream double of deploy/bifrost-spike/stub.py",
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    if path:
        os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2, sort_keys=True)
            handle.write("\n")
    return document


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the image of the gateway, with its digest")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args()
    proof = Proof(args.image, args.report)

    def on_signal(number, _frame):
        # A proof that is killed leaves nothing behind: the resources of
        # the run are removed before the proof leaves.
        proof.cleanup()
        os.kill(os.getpid(), number)

    for number in (signal.SIGTERM, signal.SIGINT):
        signal.signal(number, on_signal)
    try:
        ok = proof.run()
    except Exception as error:  # noqa: BLE001 - the report records the failure
        proof.check("overlay: the proof ran to the end", False,
                    "%s: %s" % (type(error).__name__, error))
        ok = False
    finally:
        proof.cleanup()
        report = write_report(args.report, args.image, proof.checks)
    print(json.dumps(report["summary"], indent=2, sort_keys=True))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
