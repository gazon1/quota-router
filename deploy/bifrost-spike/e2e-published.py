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

The HTTP clients are HTTPX and live as long as the run, the concurrency is
AnyIO, and the Docker commands are started without a shell. The proof owns
the containers, the network and the work directory of the run and nothing
else.
"""
import argparse
import json
import os
import shutil
import signal
import sys
import tempfile
import time
import traceback
from typing import Optional

import anyio
import httpx
from httpx_sse import aconnect_sse

SPIKE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(SPIKE)
BENCH = os.path.join(DEPLOY, "bifrost-bench")
REPO = os.path.dirname(DEPLOY)
sys.path.insert(0, DEPLOY)
sys.path.insert(0, BENCH)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs import docker  # noqa: E402
from bifrost_proofs import failure as failure_output  # noqa: E402
from bifrost_proofs.identity import (  # noqa: E402
    admission_identities,
    provider_calls,
    provider_identities,
    usage_by_decision,
    usage_events,
    usage_identities,
)
from bifrost_proofs.waiting import wait_for, wait_for_url  # noqa: E402

import cancel_client  # noqa: E402

CONFIG = os.path.join(DEPLOY, "bifrost-config.json")
STUB = os.path.join(SPIKE, "stub.py")
GATEWAY_SERVICE_PORT = 8080
STUB_SERVICE_PORT = 8099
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
# The decision of the mismatched case of the burst. It is a decision of its
# own: a request of the burst uses it with its own session, and the negative
# case of the proof reuses it with a foreign session after that request is
# over. A decision is never used by two requests at the same time.
MISMATCH_DECISION = "dec-mmis"
MISMATCH_SESSION = "sess-mmis"
# The status of a refusal of the gateway, as the contract of the hook
# defines it: a decision the Controller does not know is a decision that is
# not there (404), and a decision that is consumed already is a decision
# that may never be used again (403). Any other status is a fault of the
# gateway and not a refusal of the contract.
STATUS_UNKNOWN_DECISION = 404
STATUS_CONSUMED_DECISION = 403
# The grace period of the stop of the gateway, in seconds. It is the
# deadline of the proof of the shutdown, not a sleep: the proof polls the
# state of the container and never waits for a moment it does not measure.
SHUTDOWN_GRACE = 60
# The deadline of a burst of the concurrency proof. A request that does not
# finish inside it did not finish, and the state of the provider cannot be
# read as the result of that request.
BURST_DEADLINE = 180.0
# The moment of the stream the proof stops the gateway at. The proof runs
# with different moments, so a shutdown is not proved for one moment of a
# stream only.
SHUTDOWN_HOLD_AFTER = int(os.environ.get("BIFROST_SHUTDOWN_HOLD_AFTER", "1") or 1)

# The rounds of the spool the proof inspects: the state of the spool before
# the restart, the state of it after the delivery of the event and the
# state of it after the restart of the gateway. Every round is inspected on
# its own.
SPOOL_ROUNDS = ("", " after the delivery", " after the restart")

# The checks of the spool of a round, with the round they belong to.
SPOOL_CHECKS = (
    "spool: the backlog is empty%s",
    "spool: nothing is dead lettered%s",
    "spool: no file is quarantined%s",
    "spool: no reservation is left%s",
    "spool: the file system of the spool works%s",
    "spool: the recovery of the spool finished%s",
    "spool: the state of the spool is healthy%s",
)

# The decisions of the burst the gateway has to refuse: a decision of
# another session, a decision it does not know and a decision that is
# consumed already. Every decision is refused on its own.
REFUSED_DECISIONS = (
    "a decision of another session",
    "a foreign decision",
    "an already consumed decision",
)

# The checks of a decision the gateway refuses, with the decision they
# belong to.
REFUSED_CHECKS = (
    "concurrency: %s is refused",
    "concurrency: %s calls no provider",
    "concurrency: %s leaves no usage event",
)

# The checks of a run of the proof that passed. The list is the contract of
# the proof: the preflight builds the report of the proof with it and
# compares that report with the committed fixture, so a proof that lost a
# check is found before the first image is built and without Docker. A run
# that failed holds more names: the diagnostics of the failure are not part
# of the contract.
EXPECTED_CHECKS = (
    "config: the virtual key is configured",
    "config: the plugin is enabled",
    "config: the authentication is enforced",
    "config: the spool is on a volume",
    "config: a managed request is dispatched once",
    "gateway: the health check answers",
    "gateway: a caller without the key is refused",
    "gateway: a request without a decision is refused",
    "gateway: a request without a decision calls no provider",
    "gateway: a request with a decision is served",
    "gateway: the request reached the provider",
    "controller: the usage event arrives",
    "identity: the request with a forged identity is served",
    "identity: the forged identity does not reach the provider",
    "identity: the forged request still matches its usage event",
    "gateway: the container really restarts",
    "gateway: the gateway answers after the restart",
    "spool: the request of the recovery was served",
    "controller: the refused usage was not recorded",
    "spool: the undelivered event is on the volume",
    "spool: the spool holds the event and nothing else",
    "gateway: the container really restarts with an undelivered event",
    "gateway: the gateway restarts with an undelivered event",
    "spool: the event waits for the delivery after the restart",
    "controller: the event of the restart is delivered",
    "spool: the spool holds no record after the delivery",
    "stream: the request is served",
    "stream: the answer carries more than one event",
    "stream: the terminal event reaches the client",
    "stream: the first event reaches the client before the last one is produced",
    "concurrency: every request of the burst finished",
    "concurrency: the provider dispatches equal the size of the burst",
    "concurrency: every provider dispatch carries a distinct request identity",
    "concurrency: every request produced exactly one usage event",
    "concurrency: every attempt was admitted once",
    "concurrency: every provider dispatch correlates with its admission and usage event",
    "concurrency: the first attempt of every request is numbered once",
    "concurrency: every decision of the burst was consumed once",
    "concurrency: no failed consumption hides behind a successful one",
    "concurrency: every decision of the burst was accounted once",
    "concurrency: every decision of the burst was consumed by its own session",
    "concurrency: every attempt was admitted for its own session",
    "concurrency: every usage event belongs to the attempt of its own decision",
    "concurrency: every request of the burst but the cancelled one was served",
    "concurrency: the cancelled request was accounted once",
    "concurrency: the cancelled request keeps exactly its own provider and Controller identities",
    "concurrency: the client of the cancelled request went away",
    "concurrency: the decision of the mismatched case is a decision of the Controller",
    "shutdown: the request before the stop is served",
    "shutdown: the event of the request before the stop is on the volume",
    "shutdown: the container received the signal",
    "shutdown: the container stops inside the grace period",
    "shutdown: the container exited",
    "shutdown: the docker stop worker finished",
    "shutdown: the client of the stream in flight ends without hanging",
    "shutdown: the stream in flight ended as the shutdown documents it",
    "shutdown: the provider stream is no longer open",
    "shutdown: the stream in flight was not truncated",
    "shutdown: the undelivered events are on the volume",
    "shutdown: every undelivered event survives the stop",
    "shutdown: every event of the volume belongs to this round",
    "shutdown: Docker starts the gateway",
    "shutdown: the gateway starts again",
    "shutdown: the events of the volume wait for the delivery",
    "shutdown: the undelivered events wait on the volume",
    "shutdown: every undelivered event is delivered after the restart",
    "shutdown: no event is delivered twice",
    "shutdown: every other event is the report of the interrupted attempt",
    "shutdown: the spool holds no record after the delivery",
    "shutdown: the spool holds no pending event after the delivery",
    "shutdown: the spool holds no dead letter after the delivery",
    "shutdown: the spool holds no reservation after the delivery",
    "controller: the event carries the attempt",
    "controller: the event carries the request",
    "identity: the provider, the admission and the usage carry one identity",
    "controller: the event carries the decision",
    "controller: the event is not ambiguous",
    "shutdown: the first event of the stream reaches the client",
    "shutdown: the upstream holds the stream open",
    "shutdown: the open stream has one provider call identity",
    "spool: the state of the spool is written",
)


def expected_checks():
    """The names of the checks of a run of the proof that passed."""
    names = list(EXPECTED_CHECKS)
    for round_name in SPOOL_ROUNDS:
        for check in SPOOL_CHECKS:
            names.append(check % round_name)
    for decision in REFUSED_DECISIONS:
        for check in REFUSED_CHECKS:
            names.append(check % decision)
    return names


def provider_call_summary(call):
    """The non-secret fields of a provider call for the report."""
    if not isinstance(call, dict):
        return {}
    keys = ("call_id", "instance", "path", "model", "stream", "request_id",
            "quota_request_id", "quota_attempt", "fallbacks", "lifecycle",
            "stream_opened", "stream_open", "stream_finished", "stream_disconnected")
    return {key: call.get(key) for key in keys if key in call}


def read_json(path):
    """Read a JSON document, or nothing when it cannot be read."""
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


class Proof:
    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.checks = []
        self.work = tempfile.mkdtemp(prefix="bifrost-e2e-")
        suffix = "%d-%d" % (os.getpid(), int(time.time() * 1000))
        self.container = "bifrost-e2e-%s" % suffix
        self.stub_container = "bifrost-e2e-stub-%s" % suffix
        self.network = "bifrost-e2e-net-%s" % suffix
        self.gateway = ""
        self.controller = ""
        self.stub_port = 0
        self.network_started = False
        self.stub_started = False
        self.gateway_started = False
        self.cleaned = False
        self.http: Optional[httpx.AsyncClient] = None

    def check(self, name, ok, detail):
        self.checks.append({"check": name, "ok": bool(ok), "detail": detail})
        print("%s %-34s %s %s" % (time.strftime("%H:%M:%S"), name,
                                  "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    async def cleanup(self):
        if self.cleaned:
            return
        self.cleaned = True
        errors = []
        for name, started in ((self.container, self.gateway_started),
                              (self.stub_container, self.stub_started)):
            if not started:
                continue
            result = await docker.run(["docker", "rm", "-f", name], timeout=120)
            if not result.ok:
                errors.append("%s: %s" % (name, result.output[:120]))
            check = await docker.run(["docker", "container", "inspect", name], timeout=60)
            if check.ok:
                errors.append("%s is still present" % name)
        if self.network_started:
            result = await docker.run(["docker", "network", "rm", self.network], timeout=120)
            if not result.ok:
                errors.append("network: %s" % result.output[:120])
            check = await docker.run(["docker", "network", "inspect", self.network], timeout=60)
            if check.ok:
                errors.append("the network is still present")
        shutil.rmtree(self.work, ignore_errors=True)
        if os.path.exists(self.work):
            errors.append("the work directory is still present")
        if errors:
            self.check("gateway: cleanup removed the resources of the run", False,
                       "; ".join(errors))

    async def published_port(self, container, container_port):
        """The loopback port Docker assigned to a published container port."""

        async def published() -> Optional[int]:
            result = await docker.run(
                ["docker", "port", container, "%d/tcp" % container_port], timeout=30)
            for line in result.stdout.splitlines():
                host, _, port = line.strip().rpartition(":")
                if host in ("127.0.0.1", "::1") and port.isdigit():
                    return int(port)
            return None

        ready, value = await wait_for(published, timeout=30, interval=0.2)
        return int(value) if ready and value else 0

    def stub_url(self):
        return "http://127.0.0.1:%d" % self.stub_port

    async def spool_status(self):
        """Read the status of the spool from inside the container.

        The spool belongs to the uid of the image, so the runner of the
        proof cannot read it through the bind mount of the data
        directory: the state of the spool is read the way an operator
        reads it, through the container itself.
        """
        result = await docker.run(
            ["docker", "exec", self.container, "cat", "/app/data/usage-outbox/status.json"],
            timeout=60)
        if not result.ok:
            return {}
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {}

    async def spool_events(self):
        """List the pending events of the spool from inside the container."""
        result = await docker.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            timeout=60)
        if not result.ok:
            raise RuntimeError("the spool events cannot be listed: %s" % result.output[:200])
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
        except OSError as error:
            raise RuntimeError("the spool volume cannot be read: %s" % error)
        return sorted(name for name in names if name.startswith("event-"))

    async def spool_records(self):
        """List the records of the spool from inside the container.

        Every kind of record is listed and not only the pending events: a
        reservation, a dead letter and a quarantined file are records of the
        spool too, so the proof of an empty spool is the absence of all of
        them and not the absence of the files of one kind.
        """
        result = await docker.run(
            ["docker", "exec", self.container, "ls", "/app/data/usage-outbox"],
            timeout=60)
        if not result.ok:
            raise RuntimeError("the spool records cannot be listed: %s" % result.output[:200])
        # The status of the spool and its metrics are the state of the
        # spool, not records of it: a proof of an empty spool measures the
        # events, the dead letters, the reservations and the quarantined
        # files, and not the file that describes them.
        return [name for name in result.stdout.split()
                if name and not name.startswith("status.json")
                and name != "status.prom"]

    def pending_events(self):
        """The identity of every pending event of the spool on the volume.

        The identity of an event is its decision, its request and its
        attempt: the file of the event holds them, so the proof reads the
        event itself and does not guess its identity from its name.
        """
        directory = os.path.join(self.work, "usage-outbox")
        events = []
        try:
            names = sorted(os.listdir(directory))
        except OSError as error:
            raise RuntimeError("the spool volume cannot be read: %s" % error)
        for name in names:
            if not name.startswith("event-"):
                continue
            document = read_json(os.path.join(directory, name))
            if not isinstance(document, dict):
                raise RuntimeError("the spool event %s cannot be read" % name)
            events.append({
                "file": name,
                "decision_id": document.get("decision_id"),
                "request_id": document.get("request_id"),
                "attempt": document.get("attempt"),
            })
        return events

    async def container_started_at(self):
        """Read the moment the container started, as Docker sees it.

        The moment is the proof that the container really restarted: a
        gateway that answers its health endpoint is not a gateway that was
        restarted, and the state of the spool of the previous process is not
        the state of the spool of the new one.
        """
        result = await docker.run(
            ["docker", "inspect", "--format", "{{.State.StartedAt}}", self.container],
            timeout=60)
        if not result.ok:
            return ""
        return result.stdout.strip()

    async def restart_gateway(self):
        """Restart the container and prove that it really restarted.

        The result is the verdict and the evidence: the answer of Docker and
        the moment the container started again. A restart that failed is not
        a restart, and the proof of the recovery must not go on as if it was
        one.
        """
        before = await self.container_started_at()
        result = await docker.run(["docker", "restart", self.container], timeout=180)
        if not result.ok:
            return False, "docker restart failed: %s" % result.output[:200]
        after = await self.container_started_at()
        if not after:
            return False, "the container did not start again"
        if before and after == before:
            return False, "the container did not start again"
        return True, after

    async def wait_for_spool(self, after=None):
        """Wait for the state of the spool and return it.

        The state is written by the background cycle of the spool, so the
        proof waits for a state that was written after the moment it cares
        about: the state of the previous process is not the state of the
        spool of the new one.

        A wait that ran out of time is a failure of the proof and not the
        last state that was read before the deadline: a stale state is not
        a healthy spool.
        """
        async def fresh_status():
            value = await self.spool_status()
            if not value:
                return {}
            if after is None:
                return value
            updated = value.get("updated_at_unix")
            if not isinstance(updated, int) or updated <= after:
                return {}
            return value

        ready, spool = await wait_for(fresh_status, timeout=60, interval=1)
        if ready:
            return spool
        return {}

    def spool_status_on_volume(self):
        """Read the status file while the gateway container is stopped."""
        path = os.path.join(self.work, "usage-outbox", "status.json")
        document = read_json(path)
        return document if isinstance(document, dict) else {}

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

    def config(self):
        with open(CONFIG) as handle:
            document = json.load(handle)
        plugin = document["plugins"][0]
        stub = "http://stub:%d" % STUB_SERVICE_PORT
        plugin["config"]["controller_url"] = stub
        plugin["config"]["usage_url"] = stub + "/v1/usage"
        for instance in document["providers"].values():
            instance["network_config"]["base_url"] = stub + "/a"
            instance["network_config"]["allow_private_network"] = True
        path = os.path.join(self.work, "config.json")
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2)
        return document

    async def run(self):
        document = self.config()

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

        built = await docker.build_stub_image()
        if not built.ok:
            self.check("stub: the controller double starts", False,
                       failure_output.failure("image check", "docker build of the double",
                       built, reproduce="bash deploy/run-bifrost-ci.sh image-check"))
            return False
        network = await docker.run(["docker", "network", "create", self.network], timeout=60)
        if not network.ok:
            self.check("stub: the network starts", False,
                       failure_output.failure("image check", "docker network create",
                       network, reproduce="bash deploy/run-bifrost-ci.sh image-check"))
            return False
        self.network_started = True
        stub = await docker.run([
            "docker", "run", "-d", "--name", self.stub_container,
            "--network", self.network, "--network-alias", "stub",
            "-p", "127.0.0.1::%d" % STUB_SERVICE_PORT,
            "-e", "STUB_PORT=%d" % STUB_SERVICE_PORT,
            "-e", "STUB_HOST=0.0.0.0",
            "-v", "%s:/app/stub.py:ro" % STUB,
            docker.STUB_IMAGE,
        ], timeout=180)
        if not stub.ok:
            self.check("stub: the controller double starts", False,
                       failure_output.failure("image check", "docker run of the double",
                       stub, reproduce="bash deploy/run-bifrost-ci.sh image-check"))
            return False
        self.stub_started = True
        self.stub_port = await self.published_port(self.stub_container, STUB_SERVICE_PORT)
        if not self.stub_port or not await wait_for_url(self.http, self.stub_url() + "/state"):
            self.check("stub: the controller double answers", False, "no answer")
            return False
        # The gateway and the proof read the same double through the network
        # name and the Docker-assigned host port respectively.
        self.controller = self.stub_url()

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

        run_result = await docker.run([
            "docker", "run", "-d", "--name", self.container,
            "--network", self.network,
            "-p", "127.0.0.1::%d" % GATEWAY_SERVICE_PORT,
            # The container writes into the directory of the run as the user
            # of the proof, so the proof can read the spool of the volume and
            # can remove the directory of the run with the files of the run
            # in it. A container that writes as another user leaves files the
            # runner cannot read and a directory the runner cannot remove:
            # the proof of a runner that is not the user of the image fails
            # on the permissions of the host and not on the gateway.
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % GATEWAY_SERVICE_PORT,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=stub-key",
            "-v", "%s:/app/data" % self.work,
            self.image,
        ], timeout=180)
        if not run_result.ok:
            self.check("gateway: the container starts", False,
                       failure_output.failure("image check", "docker run of the gateway",
                       run_result, reproduce="bash deploy/run-bifrost-ci.sh image-check"))
            return False
        self.gateway_started = True
        os.chmod(self.work, 0o777)

        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            self.check("gateway: Docker publishes a loopback port", False, "no port")
            return False
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("gateway: the health check answers", healthy, self.gateway + "/health")
        if not healthy:
            logs = await docker.run(["docker", "logs", "--tail", "40", self.container],
                                     timeout=60)
            self.check("gateway: the logs", False, logs.stdout.strip()[-400:])
            return False

        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8})
        self.check("gateway: a caller without the key is refused",
                   response.status_code == 401, "status %d" % response.status_code)

        await self.reset_stub()
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY})
        state = await self.stub_state()
        self.check("gateway: a request without a decision is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("gateway: a request without a decision calls no provider",
                   len(state["calls"]) == 0, "%d provider calls" % len(state["calls"]))

        await self.reset_stub()
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": DECISION,
                                                 "x-qr-sid": SESSION})
        state = await self.stub_state()
        self.check("gateway: a request with a decision is served",
                   response.status_code == 200, "status %d" % response.status_code)
        self.check("gateway: the request reached the provider", len(state["calls"]) == 1,
                   "%d provider calls" % len(state["calls"]))

        usage = await self.wait_for_usage(1, timeout=30, decision=DECISION)
        self.check("controller: the usage event arrives", len(usage) == 1,
                   "%d usage events" % len(usage))
        if usage:
            event = usage[0]
            self.check("controller: the event carries the attempt", event.get("attempt") == 1,
                       "attempt %r" % event.get("attempt"))
            self.check("controller: the event carries the request", bool(event.get("request_id")),
                       "request id %r" % event.get("request_id"))
            call = (state.get("calls") or [{}])[0]
            admitted = (state.get("admits") or [{}])[0]
            identity = (event.get("request_id"), str(event.get("attempt")))
            self.check("identity: the provider, the admission and the usage carry one identity",
                       (call.get("quota_request_id"), call.get("quota_attempt")) == identity
                       and (admitted.get("request_id"), admitted.get("attempt_number")) == identity,
                       "provider %s admission %s usage %s" % (
                           (call.get("quota_request_id"), call.get("quota_attempt")),
                           (admitted.get("request_id"), admitted.get("attempt_number")), identity))

        # A caller cannot choose the identity the provider sees. The same
        # request carries a forged header, and the gateway replaces it with
        # the identity of the dispatch before the Controller and the provider
        # observe the request.
        await self.reset_stub()
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": "dec-mspoof",
                                                 "x-qr-sid": "sess-mspoof",
                                                 "x-quota-request-id": "caller-chosen",
                                                 "x-quota-attempt": "99"})
        self.check("identity: the request with a forged identity is served",
                   response.status_code == 200, "status %d" % response.status_code)
        forged_usage = await self.wait_for_usage(1, decision="dec-mspoof")
        forged_state = await self.stub_state()
        forged_call = (provider_calls(forged_state) or [{}])[0]
        forged_event = forged_usage[0] if forged_usage else {}
        forged_identity = (forged_event.get("request_id"), str(forged_event.get("attempt")))
        self.check("identity: the forged identity does not reach the provider",
                   forged_call.get("quota_request_id") not in ("", "caller-chosen")
                   and forged_call.get("quota_attempt") == "1",
                   "provider %s" % ((forged_call.get("quota_request_id"),
                                     forged_call.get("quota_attempt")),))
        self.check("identity: the forged request still matches its usage event",
                   (forged_call.get("quota_request_id"), forged_call.get("quota_attempt"))
                   == forged_identity,
                   "provider %s usage %s" % ((forged_call.get("quota_request_id"),
                                              forged_call.get("quota_attempt")), forged_identity))

        # The state of the spool is written by the background cycle of the
        # spool, so the proof waits for the state instead of reading a file
        # that is not written yet.
        spool = await self.wait_for_spool()
        self.check_spool("", spool)

        # The restart is part of the proof: the container must really start
        # again, and the state of the spool after the restart must be the
        # state of the new process.
        previous_spool_update = (await self.spool_status()).get("updated_at_unix")
        if not isinstance(previous_spool_update, int):
            self.check("spool: the status before the restart has a timestamp", False,
                       "%r" % previous_spool_update)
            return False
        restarted, detail = await self.restart_gateway()
        self.check("gateway: the container really restarts", restarted, detail)
        if not restarted:
            return False
        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            return False
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("gateway: the gateway answers after the restart", healthy, "health after the restart")
        # The state of the spool after the restart is the state of the new
        # process: the file of the previous process is not evidence of
        # anything.
        spool = await self.wait_for_spool(after=previous_spool_update)
        self.check_spool(" after the restart", spool)

        # The durable part of the accounting: the Controller refuses the
        # usage, the event stays in the spool on the volume, the gateway
        # restarts, and the event is delivered exactly once when the
        # Controller answers again.
        await self.reset_stub()
        await self.http.post(self.stub_url() + "/control", json={"usage_status": 503})
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": "dec-m1",
                                                 "x-qr-sid": "sess-m1"})
        state = await self.stub_state()
        self.check("spool: the request of the recovery was served",
                   response.status_code == 200, "status %d" % response.status_code)
        self.check("controller: the refused usage was not recorded", len(state["usage"]) == 0,
                   "%d usage events" % len(state["usage"]))
        events = await self.spool_events()
        self.check("spool: the undelivered event is on the volume", len(events) == 1,
                   "%d event files" % len(events))
        records = await self.spool_records()
        self.check("spool: the spool holds the event and nothing else",
                   len(records) == 1 and records[0].startswith("event-"),
                   ", ".join(records))

        previous_spool_update = (await self.spool_status()).get("updated_at_unix")
        if not isinstance(previous_spool_update, int):
            self.check("spool: the status before the second restart has a timestamp", False,
                       "%r" % previous_spool_update)
            return False
        restarted, detail = await self.restart_gateway()
        self.check("gateway: the container really restarts with an undelivered event",
                   restarted, detail)
        if not restarted:
            return False
        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            return False
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("gateway: the gateway restarts with an undelivered event", healthy,
                   "health after the restart")
        spool = await self.wait_for_spool(after=previous_spool_update)
        self.check("spool: the event waits for the delivery after the restart",
                   spool.get("pending") == 1, "pending %r" % spool.get("pending"))
        await self.http.post(self.stub_url() + "/control", json={"usage_status": 0})

        delivered = await self.wait_for_usage(1, timeout=120, decision="dec-m1")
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
        records = await self.spool_records()
        self.check("spool: the spool holds no record after the delivery", not records,
                   ", ".join(records))
        spool = await self.wait_for_spool(after=previous_spool_update)
        self.check_spool(" after the delivery", spool)

        # The properties of the image that the deployment depends on: the
        # answer arrives event by event, a burst of requests keeps its own
        # identity and a stop of the gateway keeps the events of the volume.
        await self.case_streaming()
        await self.case_concurrency()
        await self.case_shutdown()

        return all(entry["ok"] for entry in self.checks)

    # The state of the upstream double: the calls it got, the decisions it
    # consumed, the attempts it admitted and the usage events it recorded.
    async def stub_state(self):
        response = await self.http.get(self.stub_url() + "/state")
        if response.status_code != 200:
            return {}
        try:
            return response.json()
        except ValueError:
            return {}

    async def reset_stub(self):
        response = await self.http.post(self.stub_url() + "/reset", json={})
        if response.status_code != 200:
            raise RuntimeError("the upstream double did not reset: status %d %s" % (
                response.status_code, response.text[:200]))

    async def stub_behavior_after(self, mode, after):
        """Hold the streams of the provider at the barrier, or let them go.

        The barrier waits after the event the proof names: a proof that
        stops the gateway in the middle of a stream holds it at the moment
        it needs.
        """
        response = await self.http.post(self.stub_url() + "/control",
                                        json={"instance": "a", "mode": mode, "after": after})
        return response.status_code == 200

    async def stub_release(self):
        """Release the streams that wait at the barrier of the provider."""
        response = await self.http.post(self.stub_url() + "/release", json={})
        if response.status_code != 200:
            raise RuntimeError("the upstream barrier did not release: status %d"
                               % response.status_code)

    async def container_state(self):
        """The state of the container of the gateway, as Docker sees it."""
        result = await docker.run(
            ["docker", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}",
             self.container], timeout=60)
        return result.stdout.strip()

    async def wait_for_state(self, predicate, timeout, label):
        """Wait for the state of the container and report what it was.

        The wait is bounded and it prints the state it saw, so the report of
        a run that failed says what Docker saw and not only that something
        did not happen.
        """
        seen = ""

        async def poll():
            nonlocal seen
            state = await self.container_state()
            if state != seen:
                print("%s %s: %s" % (time.strftime("%H:%M:%S"), label, state), flush=True)
                seen = state
            return state if predicate(state) else ""

        ready, state = await wait_for(poll, timeout=timeout, interval=0.5)
        return ready, state or seen

    async def wait_for_usage(self, count, timeout=90, decision=""):
        """Wait until the upstream double holds the usage events of a request."""

        async def matching():
            events = (await self.stub_state()).get("usage") or []
            if decision:
                events = [event for event in events if event.get("decision_id") == decision]
            return events if len(events) >= count else []

        ready, events = await wait_for(matching, timeout=timeout, interval=1)
        return events

    async def stream_request(self, decision, session, model=MODEL, progress=None):
        """Read one streaming answer of the gateway, event by event.

        The answer is read with the transport of HTTPX: the status line, the
        headers and the chunked encoding are decoded by the library. The
        framing of the events of the stream is the framing of httpx-sse: an
        event that arrives in pieces is one event, and the marker of the end
        of the stream is not an event of the stream.
        """
        payload = {"model": model, "messages": [{"role": "user", "content": "ping"}],
                   "stream": True, "max_tokens": 16}
        headers = {"x-bf-vk": VIRTUAL_KEY, "x-qr-did": decision, "x-qr-sid": session}
        started = time.monotonic()
        moments = []
        terminal = False
        status = 0
        async with aconnect_sse(self.http, "POST", self.gateway + "/v1/chat/completions",
                                json=payload, headers=headers,
                                timeout=http_client.timeouts(read=120.0)) as source:
            status = source.response.status_code
            async for event in source.aiter_sse():
                data = str(event.data or "").strip()
                if not data:
                    continue
                if data == "[DONE]":
                    # The marker of the end of the stream is not an event
                    # of the stream.
                    terminal = True
                    continue
                try:
                    json.loads(data)
                except ValueError:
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

    async def stream_and_record(self, decision, session, sink):
        """One request of a burst, and what it ended up with."""
        try:
            sink[(decision, session)] = await self.stream_request(decision, session)
        except Exception as error:  # noqa: BLE001 - the report records the failure
            sink[(decision, session)] = {"status": 0, "events": 0, "terminal_event": False,
                                         "error": "%s: %s" % (type(error).__name__, error)}

    async def stream_and_record_progress(self, decision, session, sink, progress):
        """One streaming request whose first event the proof waits for."""
        try:
            sink[(decision, session)] = await self.stream_request(decision, session,
                                                                  progress=progress)
        except Exception as error:  # noqa: BLE001 - the report records the failure
            sink[(decision, session)] = {"status": 0, "events": 0, "terminal_event": False,
                                         "error": "%s: %s" % (type(error).__name__, error)}

    async def cancel_request(self, decision, session, sink):
        """One request of a burst that goes away in the middle of its stream.

        The client of the cancellation is the one of the bench: the proof
        does not write a second cancellation harness.
        """
        try:
            measurement = await cancel_client.run(
                self.gateway + "/v1/chat/completions", decision, session, "mid", MODEL,
                client=self.http, virtual_key=VIRTUAL_KEY)
            sink[(decision, session)] = measurement
        except Exception as error:  # noqa: BLE001 - the report records the failure
            sink[(decision, session)] = {"status": 0, "events": 0,
                                         "error": "%s: %s" % (type(error).__name__, error)}

    async def request_and_record(self, decision, session, sink):
        """One request of a burst that is not allowed to reach a provider."""
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}],
                   "max_tokens": 8}
        response = await self.http.post(self.gateway + "/v1/chat/completions", json=payload,
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        # The answer of a negative case is kept apart from the answer of the
        # request of the burst that carries the same decision: a consumed
        # decision is refused, and the request that used it first was
        # served.
        sink[("refused", decision, session)] = {"status": response.status_code}

    async def case_streaming(self):
        """The answer of the gateway reaches the client event by event.

        The upstream double produces its events over two seconds, so a body
        that arrives at once and a body that arrives event by event are not
        the same thing, and the proof tells them apart.
        """
        await self.reset_stub()
        result = await self.stream_request("dec-mstream", "sess-mstream")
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

    async def case_concurrency(self):
        """A burst of concurrent managed requests keeps its own identity.

        Every request of the burst carries a decision of its own, and every
        decision is consumed once: the requests of a burst cannot exchange
        their decisions, their attempts or their usage events.

        The negative cases run after the burst, one after the other, and each
        of them carries a decision of its own: a decision is never used by a
        positive and a negative request at the same time, so no request of
        the proof can take a decision away from another one.
        """
        await self.reset_stub()
        rounds = []
        for round_no in range(ROUNDS):
            names = []
            for index in range(CONCURRENCY):
                name = "mc%d%d" % (round_no, index)
                names.append(("dec-m" + name, "sess-m" + name))
            rounds.append(names)
        # The decision of the mismatched case is a decision of its own: a
        # request of the burst uses it with its own session, and the
        # mismatched request of the proof reuses it with a foreign session
        # after that request is over.
        rounds[-1][CONCURRENCY - 2] = (MISMATCH_DECISION, MISMATCH_SESSION)
        decisions = [decision for names in rounds for decision, _session in names]

        cancelled = []
        answers = {}
        hung = 0
        for round_no, names in enumerate(rounds):
            sink = {}
            try:
                with anyio.fail_after(BURST_DEADLINE):
                    async with anyio.create_task_group() as group:
                        for index, (decision, session) in enumerate(names):
                            if round_no == ROUNDS - 1 and index == CONCURRENCY - 1:
                                # The last request of the last round goes away in the
                                # middle of its stream: the cancellation of one request
                                # must not touch the others of the burst.
                                cancelled.append((decision, session))
                                group.start_soon(self.cancel_request, decision, session, sink)
                                continue
                            group.start_soon(self.stream_and_record, decision, session, sink)
            except TimeoutError:
                # A request of the burst did not finish inside the deadline
                # of the burst: the state of the provider cannot be read as
                # the result of that request.
                hung = 1
            answers.update(sink)
        self.check("concurrency: every request of the burst finished", not hung,
                   "%d requests did not finish" % hung)
        if hung:
            raise RuntimeError("the concurrency burst has a worker that did not finish")

        expected = CONCURRENCY * ROUNDS
        # The usage events of a burst arrive after the requests that caused
        # them: the proof waits for them instead of reading the state of a
        # moment that is too early.
        await self.wait_for_usage(expected)
        state = await self.stub_state()
        calls = provider_calls(state)
        usage = usage_events(state)
        admits = state.get("admits") or []
        consumes = state.get("consumes") or []
        identities = usage_identities(usage)
        provider_ids = provider_identities(state)
        admitted_ids = admission_identities(state)
        grouped = usage_by_decision(usage)
        consumed = [entry for entry in consumes if entry.get("status") == 200]

        # The aggregate count is one fact. It does not correlate a dispatch
        # with a request; the supported dispatch identity below does.
        self.check("concurrency: the provider dispatches equal the size of the burst",
                   len(provider_ids) == expected,
                   "%d provider dispatches for %d requests" % (len(provider_ids), expected))
        self.check("concurrency: every provider dispatch carries a distinct request identity",
                   len(set(provider_ids)) == expected,
                   "%d provider identities, %d distinct" % (len(provider_ids), len(set(provider_ids))))
        if os.environ.get("BIFROST_E2E_DEBUG"):
            print("DEBUG the first provider call: %s" % json.dumps(calls[0] if calls else {}),
                  flush=True)
            print("DEBUG the first usage event: %s" % json.dumps(usage[0] if usage else {}),
                  flush=True)
            print("DEBUG the first admit: %s" % json.dumps(admits[0] if admits else {}),
                  flush=True)
            print("DEBUG the first consume: %s" % json.dumps(consumes[0] if consumes else {}),
                  flush=True)
        self.check("concurrency: every request produced exactly one usage event",
                   len(identities) == expected and len(set(identities)) == expected,
                   "%d usage identities, %d distinct" % (len(identities), len(set(identities))))
        self.check("concurrency: every attempt was admitted once",
                   len(admitted_ids) == expected and len(set(admitted_ids)) == expected,
                   "%d admission identities, %d distinct" % (len(admitted_ids), len(set(admitted_ids))))
        self.check("concurrency: every provider dispatch correlates with its admission and usage event",
                   set(provider_ids) == set(admitted_ids) == set(identities),
                   "provider-only %s admission-only %s usage-only %s" % (
                       sorted(set(provider_ids) - set(identities))[:4],
                       sorted(set(admitted_ids) - set(identities))[:4],
                       sorted(set(identities) - set(provider_ids))[:4]))
        self.check("concurrency: the first attempt of every request is numbered once",
                   all(attempt == "1" for _request, attempt in identities),
                   "%s" % sorted(set(attempt for _request, attempt in identities)))
        # The decision is one-shot: the Controller consumed every decision of
        # the burst exactly once, and no decision of another request took it
        # away.
        self.check("concurrency: every decision of the burst was consumed once",
                   len(consumes) == expected and len(consumed) == expected and
                   sorted(entry.get("id") for entry in consumed) == sorted(decisions),
                   "%d consumptions, %d successful" % (len(consumes), len(consumed)))
        self.check("concurrency: no failed consumption hides behind a successful one",
                   all(entry.get("status") == 200 for entry in consumes),
                   "%s" % [entry for entry in consumes if entry.get("status") != 200][:4])
        # Every decision of the burst is accounted by exactly one usage event
        # and every usage event belongs to a decision of the burst: the events
        # of a burst cannot travel to another request of it.
        self.check("concurrency: every decision of the burst was accounted once",
                   sorted(grouped) == sorted(decisions) and
                   all(len(events) == 1 for events in grouped.values()),
                   "%d accounted decisions" % len(grouped))

        # The identity of every request of the burst: the decision it
        # carried and the session it carried with it.
        sessions = {decision: session for names in rounds for decision, session in names}
        # Every decision of the burst was consumed by the session of its own
        # request: a request of the burst did not consume the decision of
        # another one.
        wrong_consumption = [entry.get("id") for entry in consumed
                             if sessions.get(entry.get("id")) != entry.get("session")]
        self.check("concurrency: every decision of the burst was consumed by its own session",
                   not wrong_consumption, "%s" % wrong_consumption)
        wrong_admission = [entry.get("id") for entry in admits
                           if sessions.get(entry.get("id")) != entry.get("session")]
        self.check("concurrency: every attempt was admitted for its own session",
                   not wrong_admission, "%s" % wrong_admission)
        # Every usage event belongs to the attempt that was admitted for the
        # same decision: the identity of the attempt travels from the
        # admission to the event, so an event of another request cannot take
        # the place of the event of this one, and the counts of the events
        # cannot hide it.
        admits_by_attempt = {}
        for admit in admits:
            admits_by_attempt.setdefault(admit.get("attempt"), []).append(admit)
        mismatched = []
        for event in usage:
            matches = admits_by_attempt.get(event.get("attempt_id")) or []
            if len(matches) != 1:
                mismatched.append([event.get("decision_id"), len(matches)])
            elif matches[0].get("id") != event.get("decision_id"):
                mismatched.append([event.get("decision_id"), matches[0].get("id")])
            elif (event.get("request_id"), str(event.get("attempt"))) != (
                    matches[0].get("request_id"), matches[0].get("attempt_number")):
                mismatched.append([event.get("decision_id"), "identity"])
        self.check("concurrency: every usage event belongs to the attempt of its own decision",
                   not mismatched, "%s" % mismatched[:4])

        # The answer of every request of the burst is the answer of that
        # request: a burst of refusals is not a burst.
        unanswered = []
        for names in rounds:
            for entry in names:
                if entry in cancelled:
                    continue
                result = answers.get(entry) or {}
                if result.get("status") != 200 or (result.get("events") or 0) < 1:
                    unanswered.append((entry, result.get("status")))
        self.check("concurrency: every request of the burst but the cancelled one was served",
                   not unanswered, "%s" % unanswered)

        # The cancellation of one request is accounted once, and the client
        # of that request really went away.
        cancelled_id = cancelled[0][0] if cancelled else ""
        cancelled_session = cancelled[0][1] if cancelled else ""
        cancelled_events = grouped.get(cancelled_id) or []
        cancelled_answer = answers.get(cancelled[0]) if cancelled else {}
        self.check("concurrency: the cancelled request was accounted once",
                   len(cancelled_events) == 1,
                   "%s" % cancelled_events)
        cancelled_identity = ((cancelled_events[0].get("request_id"), str(cancelled_events[0].get("attempt")))
                              if cancelled_events else ("", ""))
        cancelled_admissions = [entry for entry in admits
                                if entry.get("id") == cancelled_id and entry.get("session") == cancelled_session
                                and (entry.get("request_id"), entry.get("attempt_number")) == cancelled_identity]
        self.check("concurrency: the cancelled request keeps exactly its own provider and Controller identities",
                   bool(cancelled_identity[0])
                   and provider_ids.count(cancelled_identity) == 1
                   and identities.count(cancelled_identity) == 1
                   and len(cancelled_admissions) == 1,
                   "identity %s provider %d usage %d admission %d" % (
                       cancelled_identity, provider_ids.count(cancelled_identity),
                       identities.count(cancelled_identity), len(cancelled_admissions)))
        self.check("concurrency: the client of the cancelled request went away",
                   bool(cancelled_answer.get("cancelled")), "%s" % cancelled_answer)

        # The negative cases of the burst. Every one of them runs after the
        # burst, with a decision of its own, and every one of them is
        # measured on the state of the provider before and after it.
        consumed_decision, consumed_session = rounds[0][0]
        await self.negative_case("a foreign decision", "dec-foreign", "sess-foreign",
                                  STATUS_UNKNOWN_DECISION)
        await self.negative_case("an already consumed decision", consumed_decision, consumed_session,
                                  STATUS_CONSUMED_DECISION)
        # The decision of the mismatched case is a real decision of the
        # Controller: the proof reads it for its own session before it
        # reuses it with a foreign one.
        response = await self.http.get("%s/v1/alias/decisions/%s" % (self.controller, MISMATCH_DECISION),
                                       params={"session_id": MISMATCH_SESSION})
        self.check("concurrency: the decision of the mismatched case is a decision of the Controller",
                   response.status_code == 200, "status %d" % response.status_code)
        await self.negative_case("a decision of another session", MISMATCH_DECISION,
                                  "sess-another-session", STATUS_UNKNOWN_DECISION)

    async def negative_case(self, name, decision, session, expected):
        """One negative case of the burst, measured on its own.

        The case runs after the burst, so no request of the burst shares its
        decision: the refusal the case measures is the refusal of the
        decision itself and not the result of a race between two requests.

        The status of the answer is the one of the contract of the gateway,
        and the provider and the Controller are measured before and after
        the request: a refusal that reached a provider or that left a usage
        event behind is not a refusal of the contract.
        """
        before = await self.stub_state()
        calls_before = set(provider_identities(before))
        usage_before = set(usage_identities(usage_events(before)))
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": MODEL,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        after = await self.stub_state()
        calls_after = set(provider_identities(after))
        usage_after = set(usage_identities(usage_events(after)))
        self.check("concurrency: %s is refused" % name,
                   response.status_code == expected, "status %d" % response.status_code)
        self.check("concurrency: %s calls no provider" % name, calls_after == calls_before,
                   "%s" % sorted(calls_after - calls_before))
        self.check("concurrency: %s leaves no usage event" % name, usage_after == usage_before,
                   "%s" % sorted(usage_after - usage_before))

    async def stop_gateway(self, stop_result):
        """Stop the gateway of the run and collect the answer of Docker."""
        stop_result["result"] = await docker.run(
            ["docker", "stop", "--timeout", str(SHUTDOWN_GRACE), self.container],
            timeout=SHUTDOWN_GRACE + 60)

    async def case_shutdown(self):
        """The gateway stops inside the grace period and keeps the events.

        The Controller refuses the usage of this round, so the events of the
        attempts stay on the volume.

        A stream is really in flight when the container is stopped: the
        upstream double holds the stream at a barrier, so the proof waits
        for the barrier instead of hoping that the stream was still
        running. The barrier is released only when the gateway did not stop
        on its own, so a gateway that drains the stream it owns can finish
        it, and the proof tells the two ways of ending apart.
        """
        await self.reset_stub()
        await self.http.post(self.stub_url() + "/control", json={"usage_status": 503})
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}],
                   "max_tokens": 8}
        response = await self.http.post(self.gateway + "/v1/chat/completions", json=payload,
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": "dec-mstop",
                                                 "x-qr-sid": "sess-mstop"})
        self.check("shutdown: the request before the stop is served",
                   response.status_code == 200, "status %d" % response.status_code)

        # The identity of the events that are on the volume before the
        # stop: the recovery has to deliver exactly these events, once
        # each, and the comparison is an identity and not a count.
        before = self.pending_events()
        self.check("shutdown: the event of the request before the stop is on the volume",
                   len(before) >= 1, "%s" % before)

        sink = {}
        progress = {}
        stop_result = {}
        # The upstream holds the stream at a barrier: the stream cannot end
        # before the proof releases it, so it is open when the container is
        # stopped.
        await self.stub_behavior_after("hold", SHUTDOWN_HOLD_AFTER)
        async with anyio.create_task_group() as group:
            group.start_soon(self.stream_and_record_progress,
                             "dec-mstopstream", "sess-mstopstream", sink, progress)
            first, _value = await wait_for(lambda: progress.get("first_event_ms"),
                                           timeout=60, interval=0.2)
            self.check("shutdown: the first event of the stream reaches the client",
                       bool(first),
                       "first event %s ms" % progress.get("first_event_ms"))

            async def held() -> bool:
                return int((await self.stub_state()).get("held") or 0) >= 1

            is_held, _value = await wait_for(held, timeout=60, interval=0.5)
            state = await self.stub_state()
            open_at_barrier = [call for call in provider_calls(state) if call.get("stream_open")]
            stream_call_id = open_at_barrier[0].get("call_id") if len(open_at_barrier) == 1 else None
            self.check("shutdown: the upstream holds the stream open", bool(is_held),
                       "held %r open streams %r (the barrier waits after the event %d)"
                       % (state.get("held"), state.get("open_streams"), SHUTDOWN_HOLD_AFTER))
            self.check("shutdown: the open stream has one provider call identity",
                       stream_call_id is not None,
                       "%s" % [provider_call_summary(call) for call in open_at_barrier])
            if not first or not is_held or stream_call_id is None:
                await self.stub_release()
                raise RuntimeError("the shutdown barrier was not observed")

            # The container is stopped while the stream is open. The stop
            # runs in a task of its own: the proof waits for the container
            # and does not block on the command of Docker.
            group.start_soon(self.stop_gateway, stop_result)
            started = time.monotonic()
            # The gateway has to stop on its own while the stream is open. A
            # gateway that drains the stream it owns does not, and the barrier
            # is released then: the request it owns can end.
            exited, _value = await self.wait_for_state(lambda state: state.startswith("exited"),
                                                       30, "the container")
            released = False
            if not exited:
                # The gateway did not stop on its own while the stream was
                # open: it drains the request it owns, as the deployment
                # promises. The barrier is released then, and the request it
                # owns can end.
                await self.stub_release()
                released = True
                exited, _value = await self.wait_for_state(lambda state: state.startswith("exited"),
                                                           90, "the container")
            # The gateway is gone. The upstream, if it still holds the stream,
            # sees the broken connection now. The lifecycle of this call, not a
            # global disconnect counter, says which of the two happened.
            await self.stub_release()
        elapsed = time.monotonic() - started
        result = stop_result.get("result")
        state = await self.container_state()
        exit_code = 0
        parts = state.split()
        if len(parts) > 1:
            try:
                exit_code = int(parts[-1])
            except ValueError:
                exit_code = 0
        # The stop of the deployment sends SIGTERM to the container and
        # waits for the grace period before it kills it. A container that
        # ends by itself inside the grace period received the signal and
        # handled it; a container that ends with the code of a kill (137)
        # was killed, and the shutdown of the deployment is not proved.
        self.check("shutdown: the container received the signal",
                   result is not None and result.ok and exit_code != 137,
                   "docker stop: %s, the exit code of the container: %s"
                   % ((result.stdout.strip() if result else "no answer"), exit_code))
        self.check("shutdown: the container stops inside the grace period",
                   bool(exited) and result is not None and result.ok
                   and elapsed < SHUTDOWN_GRACE + 30,
                   "%.1f s, the barrier was released: %s, the state of the container: %s"
                   % (elapsed, released, state))
        self.check("shutdown: the container exited", state.startswith("exited"), state)
        self.check("shutdown: the docker stop worker finished", result is not None,
                   "the worker of the stop of the container")

        # The client of the stream in flight must not hang: the answer was
        # drained or the connection ended, and one of the two is enough for
        # the caller. A client that waits for an answer that will never come
        # is a broken shutdown.
        answer = sink.get(("dec-mstopstream", "sess-mstopstream")) or {}
        self.check("shutdown: the client of the stream in flight ends without hanging",
                   bool(answer),
                   "%s" % ("the client is still waiting" if not answer else answer))
        after = await self.stub_state()
        stream_calls = [call for call in provider_calls(after) if call.get("call_id") == stream_call_id]
        stream_call = stream_calls[0] if len(stream_calls) == 1 else {}
        drained = stream_call.get("stream_finished") is True and stream_call.get("stream_disconnected") is False
        cut = stream_call.get("stream_disconnected") is True and stream_call.get("stream_finished") is False
        self.check("shutdown: the stream in flight ended as the shutdown documents it",
                   drained or cut,
                   "%s provider %s" % (answer, provider_call_summary(stream_call)))
        self.check("shutdown: the provider stream is no longer open",
                   stream_call.get("stream_open") is False,
                   "%s" % provider_call_summary(stream_call))
        # A body that ends without its terminal event is not an answer: it
        # is a truncated stream, and the shutdown does not turn it into a
        # complete one.
        self.check("shutdown: the stream in flight was not truncated",
                   answer.get("status") != 200 or bool(answer.get("terminal_event")),
                   "%s" % answer)

        # The events of the volume survive the stop of the gateway: they are
        # the events of the attempts the Controller did not accept, and they
        # are the ones the restart has to deliver.
        files = self.spool_events_on_the_volume()
        after_stop = self.pending_events()
        pending = [(event.get("decision_id"), event.get("request_id"), event.get("attempt"))
                   for event in after_stop]
        self.check("shutdown: the undelivered events are on the volume", len(pending) >= 1,
                   "%d event files" % len(files))
        # Every event of the volume before the stop is still there, with the
        # identity it had: the stop of the gateway loses nothing. The
        # attempt that was in flight may have added its own event, and that
        # event belongs to a decision of this round.
        before_identities = [(event.get("decision_id"), event.get("request_id"),
                              event.get("attempt")) for event in before]
        self.check("shutdown: every undelivered event survives the stop",
                   set(before_identities).issubset(set(pending)),
                   "%s of %s" % (pending, before_identities))
        self.check("shutdown: every event of the volume belongs to this round",
                   all(identity[0] in ("dec-mstop", "dec-mstopstream") for identity in pending),
                   "%s" % pending)

        previous_spool_update = self.spool_status_on_volume().get("updated_at_unix")
        if not isinstance(previous_spool_update, int):
            self.check("shutdown: the status before the restart has a timestamp", False,
                       "%r" % previous_spool_update)
            raise RuntimeError("the spool status before the shutdown restart has no timestamp")
        started_container = await docker.run(["docker", "start", self.container], timeout=180)
        self.check("shutdown: Docker starts the gateway", started_container.ok,
                   started_container.output[:200])
        if not started_container.ok:
            return
        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            self.check("shutdown: Docker publishes the gateway after the restart", False, "no port")
            return
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("shutdown: the gateway starts again", healthy, "health after the restart")
        # The volume is read again after the restart: the shutdown itself
        # may have written the report of the attempt it interrupted, and
        # that report is an event of the volume too. The recovery has to
        # deliver every event of the volume, and the events of the volume
        # are the ones the proof measures the delivery of.
        on_volume = self.pending_events()
        waiting = [(event.get("decision_id"), event.get("request_id"), event.get("attempt"))
                   for event in on_volume]
        self.check("shutdown: the events of the volume wait for the delivery",
                   set(pending).issubset(set(waiting))
                   and all(identity[0] in ("dec-mstop", "dec-mstopstream")
                           for identity in waiting),
                   "%s of %s" % (waiting, pending))
        spool = await self.wait_for_spool(after=previous_spool_update)
        self.check("shutdown: the undelivered events wait on the volume",
                   (spool.get("pending") or 0) == len(waiting) and len(waiting) > 0,
                   "pending %r of %d events" % (spool.get("pending"), len(waiting)))

        # The Controller accepts the events again: every event of the volume
        # is delivered, once, and the identity of every delivery is the
        # identity of the event it delivers.
        await self.http.post(self.stub_url() + "/control", json={"usage_status": 0})

        async def all_waiting_delivered():
            events = usage_events(await self.stub_state())
            identities = [(event.get("decision_id"), event.get("request_id"),
                           event.get("attempt")) for event in events]
            if waiting and all(identities.count(identity) == 1 for identity in waiting):
                return events
            return []

        _ready, delivered = await wait_for(all_waiting_delivered, timeout=120, interval=2)
        identities = [(event.get("decision_id"), event.get("request_id"),
                       event.get("attempt")) for event in delivered]
        self.check("shutdown: every undelivered event is delivered after the restart",
                   bool(waiting) and all(identities.count(identity) == 1 for identity in waiting),
                   "%s of %s" % (identities, waiting))
        self.check("shutdown: no event is delivered twice",
                   len(identities) == len(set(identities)), "%d events" % len(identities))
        # An event that is not on the volume is the ambiguous report of the
        # attempt the shutdown interrupted: nothing else may be delivered.
        extra = [event for event in delivered
                 if (event.get("decision_id"), event.get("request_id"), event.get("attempt"))
                 not in waiting]
        self.check("shutdown: every other event is the report of the interrupted attempt",
                   all(event.get("outcome") == "AMBIGUOUS" for event in extra),
                   "%s" % extra)
        records = await self.spool_records()
        self.check("shutdown: the spool holds no record after the delivery", not records,
                   ", ".join(records))
        spool = await self.wait_for_spool(after=previous_spool_update)
        self.check("shutdown: the spool holds no pending event after the delivery",
                   spool.get("pending") == 0, "pending %r" % spool.get("pending"))
        self.check("shutdown: the spool holds no dead letter after the delivery",
                   spool.get("dead_letter", 0) == 0, "dead letter %r" % spool.get("dead_letter"))
        self.check("shutdown: the spool holds no reservation after the delivery",
                   spool.get("reservations", 0) == 0, "reservations %r" % spool.get("reservations"))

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


async def run(proof: Proof) -> bool:
    """The run of the proof and the report of it."""
    async with http_client.client() as http:
        proof.http = http
        try:
            ok = await proof.run()
        except Exception as error:  # noqa: BLE001 - the report records the failure
            traceback.print_exc()
            proof.check("gateway: the proof ran to the end", False,
                        "%s: %s" % (type(error).__name__, error))
            ok = False
        finally:
            await proof.cleanup()
    return all(entry["ok"] for entry in proof.checks)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the published image reference, with its digest")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args()
    proof = Proof(args.image, args.report)

    def on_signal(number, _frame):
        # A proof that is killed leaves nothing behind: the container of the
        # run and the double of the Controller are removed before the proof
        # leaves.
        raise KeyboardInterrupt("the proof was asked to stop")

    for number in (signal.SIGTERM, signal.SIGINT):
        signal.signal(number, on_signal)
    try:
        ok = anyio.run(run, proof)
    except KeyboardInterrupt:
        ok = False
    report = proof.write_report()
    print(json.dumps(report, indent=2))
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()

