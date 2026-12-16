#!/usr/bin/env python3
"""Prove the managed path of one request: hook, Go decision, gateway, provider.

The proof of issue #166 is a chain of four hops, and every hop of it is
exercised here:

  * the hook of the Codex Router asks the Controller for the decision of the
    request and hands the identity of that decision to the dispatch
    (deploy/bifrost-e2e/hook-client.mjs drives the reference hook of the
    upstream extension point);
  * the Controller is the real one: the program of
    deploy/bifrost-spike/e2e/controller starts the real server with one
    seeded alias, so the decision, the consumption and the admission are
    made by the Go code and not by a double of it;
  * the gateway is the image of the deployment with the configuration the
    deployment runs, and the plugin of that image enforces the decision;
  * the provider is a double with its own credential, so the proof measures
    the identity of the upstream and never calls a live provider.

The proof reads the state of the provider double and the ledger of the
Controller, and it reports verdicts and counts. It stores no prompt, no
answer, no tool payload and no credential.

The run interleaves the requests of four sessions and two more turns of one
of them: the turns of one session run at the same time as the other
sessions, so the proof measures that two turns of one session cannot take
the decision, the attempt or the accounting of each other.

The run proves two more things about the path: the Responses surface of the
gateway is refused without a decision as well, so it is not a way around
the decision, and the cancellation of a dispatch leaves the other
dispatches alone - the caller of one dispatch walks away in the middle of
the answer, the gateway closes the upstream request it owns, the dispatch of
another session is served and completes at the provider, and the two are
accounted apart.

The run proves the tool cycle of a continuation as well: the answer of the
provider carries a tool call, the next turn of the cycle sends the history
of the conversation - the tool call and the result of the tool - back to the
provider, the identity of the tool call arrives unchanged, and the two
turns of the cycle are accounted apart.

And it proves the Responses surface of the managed path: a dispatch over
/v1/responses carries its own decision, reaches the Responses path of the
deployment and is accounted once, so the surface the Codex Router speaks
natively is the managed path and not a way around it.

What the proof cannot prove is written down in the report of the run and in
docs/bifrost-managed-path-go-nogo.md: the hook of the upstream release
(#186) is not the reference hook of this repository, and a live provider is
never called here.
"""
import argparse
import json
import os
import shutil
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
from typing import Any, Dict, List, Optional

import anyio
import httpx

DEPLOY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(DEPLOY)
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs import docker  # noqa: E402
from bifrost_proofs import failure as failure_output  # noqa: E402
from bifrost_proofs import process  # noqa: E402
from bifrost_proofs.waiting import wait_for, wait_for_url  # noqa: E402

CONFIG = os.path.join(DEPLOY, "bifrost-config.json")
STUB = os.path.join(DEPLOY, "bifrost-spike", "stub.py")
HOOK_CLIENT = os.path.join(DEPLOY, "bifrost-e2e", "hook-client.mjs")

GATEWAY_SERVICE_PORT = 8080
STUB_SERVICE_PORT = 8099
VIRTUAL_KEY = "sk-bf-managed-path-key"
CONTROLLER_TOKEN = "managed-path-controller-token"
# The instance under test: the alias of the seeded Controller names it, and
# the deployment identity of the alias is the identity the gateway has to
# dispatch to.
INSTANCE = "commandcode-account-a"
MODEL = "stealth/glyph-cluster:free"
DEPLOYMENT = "%s/%s" % (INSTANCE, MODEL)
ALIAS = "free-coding"
SESSIONS = 4
# The turns of one session that run at the same time as the other sessions.
# One of them is the same session as one of the four, so the run holds both
# kinds of concurrency at once.
EXTRA_TURNS = 2

# The checks of a run of the proof that passed. The list is the contract of
# the proof: the preflight builds the report of the proof with it and
# compares that report with the committed fixture, so a proof that lost a
# check is found before the first image is built and without Docker. A run
# that failed holds more names: the diagnostics of the failure are not part
# of the contract.
EXPECTED_CHECKS = (
    "accounting: usage events and admissions are linked",
    "controller: the real Controller answers",
    "controller: the process of the Controller finished",
    "gateway: the health check answers",
    "managed path: every dispatch of the run has an answer",
    "managed path: every dispatch was served",
    "managed path: every dispatch carries its own decision",
    "managed path: the provider was called once per dispatch",
    "managed path: every call reached the deployment of the decision",
    "managed path: every call carried the key of the account",
    "managed path: no call carried a fallback",
    "managed path: every dispatch has its own attempt identity",
    "managed path: the run leaves nothing behind",
    "concurrency: the turns of one session have their own decisions",
    "concurrency: the turns of one session are accounted apart",
    "accounting: the Controller holds one usage event per attempt",
    "accounting: the Controller holds one admission per attempt",
    "accounting: every usage event has its own attempt identity",
    "accounting: every usage event names the decision of its dispatch",
    "accounting: every usage event carries attempt one",
    "no exchange: the decision of another session is refused",
    "no exchange: the decision of another session calls no provider",
    "no replay: a consumed decision is refused",
    "no replay: a consumed decision calls no provider",
    "no bypass: a request without a decision is refused",
    "no bypass: a request without a decision calls no provider",
    "no bypass: a Responses request without a decision is refused",
    "no bypass: a Responses request without a decision calls no provider",
    "cancellation: the cancelled dispatch left in the middle of the answer",
    "cancellation: the dispatch of the other session was served",
    "streaming: the answer of the stream arrives event by event",
    "streaming: the terminal event of the stream reaches the client",
    "cancellation: the upstream of the cancelled dispatch was closed",
    "cancellation: the dispatch of the other session completed at the provider",
    "cancellation: the cancelled dispatch and the other one are accounted apart",
    "cancellation: every dispatch of the pair names its own decision",
    "continuation: the first turn of the cycle was served",
    "continuation: the answer of the provider carries the tool call",
    "continuation: the second turn of the cycle was served",
    "continuation: the two turns of the cycle have their own decisions",
    "continuation: the history of the cycle carries the tool call and its result",
    "continuation: the two turns of the cycle are accounted apart",
    "continuation: each turn of the cycle is accounted once",
    "responses: the dispatch of the Responses surface was served",
    "responses: the provider was called on the Responses path of the deployment",
    "responses: the dispatch of the Responses surface is accounted once",
    "redaction: the report holds no credential",
)


def expected_checks():
    """The names of the checks of a run of the proof that passed."""
    return list(EXPECTED_CHECKS)


def read_json(path):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def free_port():
    """A port of the host that nothing listens on."""
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


class Proof:
    """One run of the proof of the managed path."""

    def __init__(self, image, report):
        self.image = image
        self.report_path = report
        self.checks = []
        self.work = tempfile.mkdtemp(prefix="bifrost-managed-path-")
        suffix = "%d-%d" % (os.getpid(), int(time.time() * 1000))
        self.container = "bifrost-managed-path-%s" % suffix
        self.stub_container = "bifrost-managed-path-stub-%s" % suffix
        self.network = "bifrost-managed-path-net-%s" % suffix
        self.controller_process = None
        self.network_attempted = False
        self.network_started = False
        self.stub_attempted = False
        self.stub_started = False
        self.gateway_attempted = False
        self.gateway_started = False
        self.cleaned = False
        self.http = None
        self.controller_port = 0
        self.stub_port = 0
        self.gateway = ""
        self.database = os.path.join(self.work, "controller.db")
        self.upstream_key = "managed-path-key"

    def check(self, name, ok, detail=""):
        self.checks.append({"check": name, "ok": bool(ok), "detail": str(detail)[:300]})
        print("%-64s %s %s" % (name, "ok" if ok else "FAILED", str(detail)[:120]), flush=True)
        return bool(ok)

    async def cleanup(self):
        """Remove the resources of this run and report the result.

        Cleanup is a check of the proof, not a best-effort side effect. A
        resource is attempted as soon as Docker is asked to create it: a
        failed or timed-out create command may still have left the resource
        behind. The absence of a resource is not an error, and a Docker
        command whose result cannot be confirmed is.
        """
        if self.cleaned:
            return
        self.cleaned = True
        errors: List[str] = []

        async def remove_container(name: str) -> None:
            removed = None
            try:
                removed = await docker.run(["docker", "rm", "-f", name], timeout=120)
            except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
                errors.append("%s: removal failed: %s" % (name, error))
            if removed is not None and not removed.ok:
                if "no such container" not in removed.output.lower():
                    errors.append("%s: removal failed: %s"
                                  % (name, removed.output[:120] or "no output"))
            try:
                inventory = await docker.run([
                    "docker", "ps", "-a",
                    "--filter", "name=^/%s$" % name,
                    "--format", "{{.Names}}",
                ], timeout=60)
            except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
                errors.append("%s: cleanup could not be confirmed: %s" % (name, error))
                return
            if not inventory.ok:
                detail = inventory.output[:120] or "no output"
                errors.append("%s: cleanup could not be confirmed: %s" % (name, detail))
                return
            present = {line.strip() for line in inventory.stdout.splitlines() if line.strip()}
            if name in present:
                errors.append("%s: still present" % name)

        async def remove_network(name: str) -> None:
            removed = None
            try:
                removed = await docker.run(["docker", "network", "rm", name], timeout=120)
            except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
                errors.append("network: removal failed: %s" % error)
            if removed is not None and not removed.ok:
                output = removed.output.lower()
                gone = "no such network" in output or ("network " in output and "not found" in output)
                if not gone:
                    errors.append("network: removal failed: %s"
                                  % (removed.output[:120] or "no output"))
            try:
                inventory = await docker.run([
                    "docker", "network", "ls",
                    "--filter", "name=^%s$" % name,
                    "--format", "{{.Names}}",
                ], timeout=60)
            except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
                errors.append("network: cleanup could not be confirmed: %s" % error)
                return
            if not inventory.ok:
                detail = inventory.output[:120] or "no output"
                errors.append("network: cleanup could not be confirmed: %s" % detail)
                return
            present = {line.strip() for line in inventory.stdout.splitlines() if line.strip()}
            if name in present:
                errors.append("network: still present")

        try:
            for name, attempted, started in (
                    (self.container, self.gateway_attempted, self.gateway_started),
                    (self.stub_container, self.stub_attempted, self.stub_started)):
                if attempted or started:
                    await remove_container(name)
            if self.network_attempted or self.network_started:
                await remove_network(self.network)
            if self.controller_process is not None:
                process = self.controller_process
                confirmed = False
                process_error = None
                try:
                    confirmed = process.poll() is not None
                    if not confirmed:
                        process.terminate()
                        try:
                            process.wait(timeout=15)
                            confirmed = process.poll() is not None
                        except subprocess.TimeoutExpired:
                            process.kill()
                            try:
                                process.wait(timeout=15)
                                confirmed = process.poll() is not None
                            except subprocess.TimeoutExpired:
                                process_error = (
                                    "controller process: it did not finish "
                                    "within 15 seconds after kill")
                except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
                    process_error = "controller process: %s" % error
                if not confirmed:
                    if process_error is None:
                        process_error = "controller process: it did not finish"
                    errors.append(process_error)
                self.check(
                    "controller: the process of the Controller finished", confirmed,
                    "poll() confirmed the process of the Controller"
                    if confirmed else (process_error or "the process did not finish"))
            try:
                shutil.rmtree(self.work)
            except FileNotFoundError:
                pass
            except OSError as error:
                errors.append("work directory: %s" % error)
            if os.path.exists(self.work):
                errors.append("the work directory is still present")
        except Exception as error:  # noqa: BLE001 - the cleanup never masks the proof
            errors.append("cleanup failed: %s" % error)
        finally:
            self.check("managed path: the run leaves nothing behind", not errors,
                       "; ".join(errors) if errors else "all resources of the run are gone")

    # The configuration of the run is the configuration of the deployment
    # with the addresses of the run: the Controller is on the host, the
    # provider double is on the network of the run, and the gateway reaches
    # both of them.
    def config(self):
        document = read_json(CONFIG)
        if not isinstance(document, dict):
            raise RuntimeError("the generated configuration of the deployment cannot be read")
        plugin = document["plugins"][0]
        controller = "http://host.docker.internal:%d" % self.controller_port
        plugin["config"]["controller_url"] = controller
        plugin["config"]["usage_url"] = controller + "/v1/usage"
        # The proof manages one instance: a decision of another instance is
        # refused, and the conformance of every instance is the proof of the
        # catalogue, not this one.
        plugin["config"]["provider_instances"] = [INSTANCE]
        upstream = "http://stub:%d/a" % STUB_SERVICE_PORT
        for instance in document["providers"].values():
            instance["network_config"]["base_url"] = upstream
            instance["network_config"]["allow_private_network"] = True
        path = os.path.join(self.work, "config.json")
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2)
        return document

    def hook_config(self):
        """The configuration of the hook, as the router reads it."""
        path = os.path.join(self.work, "hook.json")
        with open(path, "w") as handle:
            json.dump({
                "version": 1,
                "url": "http://127.0.0.1:%d" % self.controller_port,
                "alias": ALIAS,
                "managed_providers": ["quota-bifrost"],
                "unmanaged_providers": [],
            }, handle)
        return path

    async def stub_state(self):
        response = await self.http.get("http://127.0.0.1:%d/state" % self.stub_port)
        if response.status_code != 200:
            raise RuntimeError("the double of the provider answers %d" % response.status_code)
        return response.json()

    def rows(self, table):
        """The rows of a table of the Controller, read from its own ledger."""
        if not os.path.exists(self.database):
            return []
        connection = sqlite3.connect("file:%s?mode=ro" % self.database, uri=True)
        try:
            connection.row_factory = sqlite3.Row
            try:
                return [dict(row) for row in connection.execute("SELECT * FROM %s" % table)]
            except sqlite3.Error:
                return []
        finally:
            connection.close()

    def check_attempt_accounting(self, usage, admissions, expected_count):
        """Check that every expected attempt has one admission and one usage."""
        problems = []
        if len(usage) != expected_count:
            problems.append("usage=%d, expected=%d" % (len(usage), expected_count))
        if len(admissions) != expected_count:
            problems.append("admissions=%d, expected=%d" % (len(admissions), expected_count))
        identities = []
        for row in usage:
            request_id = row.get("request_id")
            attempt = row.get("attempt")
            if (not isinstance(request_id, str) or not request_id or
                    isinstance(attempt, bool) or not isinstance(attempt, int) or attempt < 1):
                problems.append("invalid identity %r" % ((request_id, attempt),))
                continue
            identity = (request_id, attempt)
            if identity in identities:
                problems.append("duplicate identity %r" % (identity,))
            identities.append(identity)
        admission_ids = [row.get("attempt_id") for row in admissions]
        linked_ids = [row.get("admission_attempt_id") for row in usage]
        if set(admission_ids) != set(linked_ids) or len(set(linked_ids)) != len(linked_ids):
            problems.append("usage and admission attempt links do not match")
        admissions_by_id = {row.get("attempt_id"): row for row in admissions}
        for row in usage:
            admission = admissions_by_id.get(row.get("admission_attempt_id"))
            if (admission is None or
                    admission.get("provider") != row.get("provider") or
                    admission.get("model") != row.get("model")):
                problems.append("admission does not match usage for %r" % ((row.get("request_id"), row.get("attempt")),))
        self.check(
            "accounting: usage events and admissions are linked", not problems,
            "; ".join(problems[:10]))

    async def wait_for_rows(self, table, count, timeout=30.0):
        """The rows of a table, once the spool of the gateway delivered them.

        The usage events leave the gateway through its durable spool and a
        background flusher, so they arrive a moment after the answer of the
        provider. The wait is bounded and the rows are read again and again:
        a proof that counted the rows of a moment that was too early would
        report a missing event that the gateway did deliver.
        """
        deadline = time.time() + timeout
        rows = self.rows(table)
        while len(rows) < count and time.time() < deadline:
            await anyio.sleep(0.2)
            rows = self.rows(table)
        return rows
    async def start_controller(self):
        """Start the real Controller with one seeded alias."""
        binary = os.path.join(self.work, "quota-controller-e2e")
        build = await process.run(
            ["go", "build", "-o", binary, "./deploy/bifrost-spike/e2e/controller"], timeout=600)
        if not build.ok:
            self.check("controller: the real Controller is built", False,
                       failure_output.failure("managed path", "go build of the Controller",
                       build, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return False
        self.controller_port = free_port()
        environment = dict(os.environ)
        environment.update({
            "CONTROLLER_ADDR": "0.0.0.0:%d" % self.controller_port,
            "CONTROLLER_TOKEN": CONTROLLER_TOKEN,
            "CONTROLLER_DB": self.database,
            "CONTROLLER_DEPLOYMENT": DEPLOYMENT,
            "CONTROLLER_PROVIDER": INSTANCE,
        })
        self.controller_process = subprocess.Popen(
            [binary], env=environment, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        url = "http://127.0.0.1:%d/health" % self.controller_port

        async def healthy():
            try:
                response = await self.http.get(url)
                return response.status_code == 200
            except httpx.HTTPError:
                return False

        ready, _ = await wait_for(healthy, timeout=60, interval=0.2)
        self.check("controller: the real Controller answers", ready, url)
        return bool(ready)

    async def published_port(self, container, container_port):
        async def published():
            result = await docker.run(["docker", "port", container, "%d/tcp" % container_port], timeout=30)
            for line in result.stdout.splitlines():
                host, _, port = line.strip().rpartition(":")
                if host in ("127.0.0.1", "::1") and port.isdigit():
                    return int(port)
            return None

        ready, value = await wait_for(published, timeout=30, interval=0.2)
        return int(value) if ready and value else 0

    async def start_stub(self):
        built = await docker.build_stub_image()
        if not built.ok:
            self.check("provider: the double of the provider is built", False,
                       failure_output.failure("managed path", "docker build of the double",
                       built, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return False
        self.network_attempted = True
        network = await docker.run(["docker", "network", "create", self.network], timeout=60)
        if not network.ok:
            self.check("provider: the network of the run starts", False,
                       failure_output.failure("managed path", "docker network create",
                       network, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return False
        self.network_started = True
        self.stub_attempted = True
        stub = await docker.run([
            "docker", "run", "-d", "--name", self.stub_container,
            "--network", self.network, "--network-alias", "stub",
            "-p", "127.0.0.1::%d" % STUB_SERVICE_PORT,
            "-e", "STUB_PORT=%d" % STUB_SERVICE_PORT,
            "-e", "STUB_HOST=0.0.0.0",
            "-e", "STUB_UPSTREAM_KEY_A=%s" % self.upstream_key,
            "-v", "%s:/app/stub.py:ro" % STUB,
            docker.STUB_IMAGE,
        ], timeout=180)
        if not stub.ok:
            self.check("provider: the double of the provider starts", False,
                       failure_output.failure("managed path", "docker run of the double",
                       stub, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return False
        self.stub_started = True
        self.stub_port = await self.published_port(self.stub_container, STUB_SERVICE_PORT)
        if not self.stub_port or not await wait_for_url(self.http, "http://127.0.0.1:%d/state" % self.stub_port):
            self.check("provider: the double of the provider answers", False, "no answer")
            return False
        return True

    async def start_gateway(self):
        document = self.config()
        os.chmod(self.work, 0o777)
        self.gateway_attempted = True
        started = await docker.run([
            "docker", "run", "-d", "--name", self.container,
            "--network", self.network, "--network-alias", "gateway",
            # The Controller runs on the host of the run, and the gateway
            # reaches it through the name the host answers to.
            "--add-host", "host.docker.internal:host-gateway",
            "-p", "127.0.0.1::%d" % GATEWAY_SERVICE_PORT,
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % GATEWAY_SERVICE_PORT,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
            "-e", "COMMANDCODE_API_KEY_A=%s" % self.upstream_key,
            "-e", "MINIMAX_API_KEY_A=%s" % self.upstream_key,
            "-v", "%s:/app/data" % self.work,
            self.image,
        ], timeout=180)
        if not started.ok:
            self.check("gateway: the container starts", False,
                       failure_output.failure("managed path", "docker run of the gateway",
                       started, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return False
        self.gateway_started = True
        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            self.check("gateway: Docker publishes a loopback port", False, "no port")
            return False
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("gateway: the health check answers", healthy, self.gateway)
        return bool(healthy)

    async def dispatch(self, turns):
        """Send the requests of the turns through the hook and the gateway."""
        path = os.path.join(self.work, "sessions.json")
        with open(path, "w") as handle:
            json.dump(turns, handle)
        environment = dict(os.environ)
        environment.update({
            "QUOTA_ROUTER_HOOK_FILE": self.hook_config(),
            "QUOTA_ROUTER_URL": "http://127.0.0.1:%d" % self.controller_port,
            "QUOTA_ROUTER_TOKEN": CONTROLLER_TOKEN,
            "QUOTA_ROUTER_ALIAS": ALIAS,
            "GATEWAY_URL": self.gateway,
            "GATEWAY_MODEL": DEPLOYMENT,
            "BIFROST_VIRTUAL_KEY": VIRTUAL_KEY,
        })
        result = await process.run(["node", HOOK_CLIENT, path], env=environment, timeout=180)
        if not result.ok:
            self.check("hook: the client of the router runs", False,
                       failure_output.failure("managed path", "node hook-client.mjs",
                       result, reproduce="bash deploy/run-bifrost-ci.sh managed-path"))
            return []
        parsed = []
        for line in result.stdout.splitlines():
            if not line.strip():
                continue
            try:
                parsed.append(json.loads(line))
            except ValueError:
                self.check("hook: the answer of the client is a document", False, line[:120])
        return parsed

    async def run(self):
        if not await self.start_controller():
            return False
        if not await self.start_stub():
            return False
        if not await self.start_gateway():
            return False

        # 1. The managed path of a request: the hook asks the Controller, the
        #    Controller decides, the gateway dispatches to the deployment of
        #    the decision and the provider double records the call.
        #
        #    The run holds two kinds of concurrency at once: the requests of
        #    four sessions, and the turns of one session that run at the same
        #    time as the other sessions. A turn is a request of a session, so
        #    the turns of one session share the session and nothing else.
        sessions = ["sess-%d" % index for index in range(SESSIONS)]
        turns = [{"session": session, "turn": "1"} for session in sessions]
        turns += [{"session": sessions[0], "turn": str(index + 2)}
                  for index in range(EXTRA_TURNS)]
        results = await self.dispatch(turns)
        dispatches = len(turns)
        self.check("managed path: every dispatch of the run has an answer",
                   len(results) == dispatches, "%d answers" % len(results))
        if not results:
            return False
        self.check("managed path: every dispatch was served",
                   all(entry.get("status") == 200 for entry in results),
                   "%s" % [entry.get("status") for entry in results])
        if not all(entry.get("status") == 200 for entry in results):
            print("the reasons of the refusals: %s" % [entry.get("reason") for entry in results], flush=True)
            logs = await docker.run(["docker", "logs", "--tail", "40", self.container], timeout=60)
            print(logs.stdout[-4000:], flush=True)
        decisions = [entry.get("decision_id", "") for entry in results]
        self.check("managed path: every dispatch carries its own decision",
                   all(decisions) and len(set(decisions)) == len(decisions),
                   "%d decisions" % len(set(decisions)))

        state = await self.stub_state()
        calls = state.get("calls") or []
        self.check("managed path: the provider was called once per dispatch",
                   len(calls) == dispatches, "%d calls" % len(calls))
        self.check("managed path: every call reached the deployment of the decision",
                   all(call.get("model") == MODEL for call in calls),
                   "%s" % sorted({str(call.get("model")) for call in calls}))
        self.check("managed path: every call carried the key of the account",
                   all(call.get("authorized") is True for call in calls),
                   "%s" % sorted({str(call.get("authorized")) for call in calls}))
        self.check("managed path: no call carried a fallback",
                   all(not call.get("fallbacks") for call in calls),
                   "%s" % [call.get("fallbacks") for call in calls])
        identities = set((call.get("request_id"), call.get("attempt")) for call in calls)
        self.check("managed path: every dispatch has its own attempt identity",
                   len(identities) == dispatches, "%d identities" % len(identities))

        # 1a. The turns of one session: two turns of one session that run at
        #     the same time do not take the decision, the attempt or the
        #     accounting of each other. The session is shared on purpose:
        #     the identity that has to stay apart is the one of the turn.
        shared = sessions[0]
        shared_results = [entry for entry in results if entry.get("session") == shared]
        shared_decisions = [entry.get("decision_id") for entry in shared_results]
        self.check("concurrency: the turns of one session have their own decisions",
                   len(shared_results) == EXTRA_TURNS + 1 and
                   len(set(shared_decisions)) == len(shared_results),
                   "%d turns, %d decisions" % (len(shared_results), len(set(shared_decisions))))

        # 2. The ledger of the Controller: one admission and one usage event
        #    per attempt, and the decision of the hook is the decision of the
        #    row.
        usage = await self.wait_for_rows("usage_records", dispatches)
        admissions = await self.wait_for_rows("budget_admissions", dispatches)
        self.check("accounting: the Controller holds one usage event per attempt",
                   len(usage) == dispatches, "%d rows" % len(usage))
        self.check("accounting: the Controller holds one admission per attempt",
                   len(admissions) == dispatches, "%d rows" % len(admissions))
        identities = [(row.get("request_id"), row.get("attempt")) for row in usage]
        self.check("accounting: every usage event has its own attempt identity",
                   len(set(identities)) == len(identities), "%d identities" % len(identities))
        self.check_attempt_accounting(usage, admissions, dispatches)
        self.check("accounting: every usage event names the decision of its dispatch",
                   set(row.get("decision_id") for row in usage) == set(decisions),
                   "%s" % sorted({str(row.get("decision_id")) for row in usage}))
        self.check("accounting: every usage event carries attempt one",
                   all(row.get("attempt") == 1 for row in usage),
                   "%s" % sorted({str(row.get("attempt")) for row in usage}))
        shared_rows = [row for row in usage if row.get("decision_id") in set(shared_decisions)]
        self.check("concurrency: the turns of one session are accounted apart",
                   len(shared_rows) == len(shared_results) and
                   len(set((row.get("request_id"), row.get("attempt")) for row in shared_rows))
                   == len(shared_results),
                   "%d rows" % len(shared_rows))

        # 2a. No decision exchange: the decision of one session does not
        #     serve the turn of another one, even when the turn runs at the
        #     same time.
        foreign = next((entry for entry in results if entry.get("session") != shared), None)
        response = await self.http.post(
            self.gateway + "/v1/chat/completions",
            json={"model": DEPLOYMENT,
                  "messages": [{"role": "user", "content": "ping"}],
                  "max_tokens": 8},
            headers={"x-bf-vk": VIRTUAL_KEY,
                     "x-qr-did": foreign.get("decision_id", ""),
                     "x-qr-sid": shared})
        after = await self.stub_state()
        self.check("no exchange: the decision of another session is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("no exchange: the decision of another session calls no provider",
                   len(after.get("calls") or []) == len(calls),
                   "%d calls" % len(after.get("calls") or []))

        # 3. The decisions are single use: a replay reaches no provider.
        response = await self.http.post(
            self.gateway + "/v1/chat/completions",
            json={"model": DEPLOYMENT,
                  "messages": [{"role": "user", "content": "ping"}],
                  "max_tokens": 8},
            headers={"x-bf-vk": VIRTUAL_KEY,
                     "x-qr-did": decisions[0],
                     "x-qr-sid": sessions[0]})
        after = await self.stub_state()
        self.check("no replay: a consumed decision is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("no replay: a consumed decision calls no provider",
                   len(after.get("calls") or []) == len(calls),
                   "%d calls" % len(after.get("calls") or []))

        # 4. No decision, no dispatch: the gateway refuses the request before
        #    any provider is called.
        response = await self.http.post(
            self.gateway + "/v1/chat/completions",
            json={"model": DEPLOYMENT,
                  "messages": [{"role": "user", "content": "ping"}],
                  "max_tokens": 8},
            headers={"x-bf-vk": VIRTUAL_KEY, "x-qr-sid": sessions[0]})
        after = await self.stub_state()
        self.check("no bypass: a request without a decision is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("no bypass: a request without a decision calls no provider",
                   len(after.get("calls") or []) == len(calls),
                   "%d calls" % len(after.get("calls") or []))

        # 4a. The Responses surface of the gateway is the same managed path:
        #     a request without a decision never reaches a provider there
        #     either, so the surface is not a way around the decision.
        response = await self.http.post(
            self.gateway + "/v1/responses",
            json={"model": DEPLOYMENT, "input": "ping"},
            headers={"x-bf-vk": VIRTUAL_KEY, "x-qr-sid": sessions[0]})
        after = await self.stub_state()
        self.check("no bypass: a Responses request without a decision is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("no bypass: a Responses request without a decision calls no provider",
                   len(after.get("calls") or []) == len(calls),
                   "%d calls" % len(after.get("calls") or []))

        # 5. The cancellation of one dispatch leaves the others alone. The
        #    caller of one dispatch walks away in the middle of the answer,
        #    while the dispatch of another session is served: the upstream of
        #    the cancelled dispatch is closed, the other dispatch completes at
        #    the provider, and the two are accounted apart.
        cancel_session = "sess-cancel"
        alive_session = "sess-alive"
        cancel_results = await self.dispatch([
            {"session": cancel_session, "turn": "1", "cancel": True},
            {"session": alive_session, "turn": "1", "stream": True},
        ])
        cancelled = next((entry for entry in cancel_results
                          if entry.get("session") == cancel_session), {})
        alive = next((entry for entry in cancel_results
                      if entry.get("session") == alive_session), {})
        self.check("cancellation: the cancelled dispatch left in the middle of the answer",
                   cancelled.get("cancelled") is True and cancelled.get("events") == 1,
                   "%s" % cancelled)
        self.check("cancellation: the dispatch of the other session was served",
                   alive.get("status") == 200, "%s" % alive)
        self.check("streaming: the answer of the stream arrives event by event",
                   (alive.get("events") or 0) > 1, "%s events" % alive.get("events"))
        self.check("streaming: the terminal event of the stream reaches the client",
                   alive.get("terminal") is True, "%s" % alive.get("terminal"))

        async def disconnected():
            """The state of the double, once the upstream is closed."""
            state = await self.stub_state()
            calls = state.get("calls") or []
            if any(call.get("stream_disconnected") for call in calls):
                return state
            return None

        confirmed, state = await wait_for(disconnected, timeout=60, interval=0.5)
        state = state or await self.stub_state()
        calls = state.get("calls") or []
        self.check("cancellation: the upstream of the cancelled dispatch was closed",
                   bool(confirmed) and
                   any(call.get("stream_disconnected") for call in calls),
                   "%d disconnects" % state.get("disconnects"))
        self.check("cancellation: the dispatch of the other session completed at the provider",
                   state.get("complete") == 1, "%d completed" % state.get("complete"))

        usage = await self.wait_for_rows("usage_records", dispatches + 2)
        admissions = await self.wait_for_rows("budget_admissions", dispatches + 2)
        self.check("cancellation: the cancelled dispatch and the other one are accounted apart",
                   len(usage) == dispatches + 2 and
                   len(set((row.get("request_id"), row.get("attempt")) for row in usage))
                   == dispatches + 2,
                   "%d rows, %d admissions" % (len(usage), len(admissions)))
        self.check_attempt_accounting(usage, admissions, dispatches + 2)
        cancel_decision = cancelled.get("decision_id", "")
        alive_decision = alive.get("decision_id", "")
        cancel_rows = [row for row in usage if row.get("decision_id") == cancel_decision]
        alive_rows = [row for row in usage if row.get("decision_id") == alive_decision]
        self.check("cancellation: every dispatch of the pair names its own decision",
                   len(cancel_rows) == 1 and len(alive_rows) == 1 and
                   cancel_rows[0].get("request_id") != alive_rows[0].get("request_id"),
                   "%s, %s" % (cancel_rows, alive_rows))

        # 6. The continuation of a turn: the answer carries a tool call, and
        #    the next turn of the cycle sends the history of the conversation
        #    - the tool call and the result of the tool - back to the
        #    provider. The identity of the tool call survives the round
        #    trip, and the two turns of the cycle are accounted apart.
        cycle_results = await self.dispatch([
            {"session": "sess-cycle", "turn": "1", "continuation": True},
        ])
        cycle = cycle_results[0] if cycle_results else {}
        tool = cycle.get("tool") or {}
        first_decision = cycle.get("decision_id", "")
        second_decision = cycle.get("continuation_decision_id", "")
        self.check("continuation: the first turn of the cycle was served",
                   cycle.get("first_status") == 200, "%s" % cycle)
        self.check("continuation: the answer of the provider carries the tool call",
                   bool(tool.get("id")) and bool(tool.get("name")),
                   "%s" % tool)
        self.check("continuation: the second turn of the cycle was served",
                   cycle.get("status") == 200, "%s" % cycle)
        self.check("continuation: the two turns of the cycle have their own decisions",
                   bool(first_decision) and first_decision != second_decision,
                   "%s, %s" % (first_decision, second_decision))
        state = await self.stub_state()
        calls = state.get("calls") or []
        history = [call for call in calls
                   if tool.get("id") in (call.get("tool_call_ids") or [])]
        self.check("continuation: the history of the cycle carries the tool call and its result",
                   len(history) == 1 and (history[0].get("tool_results") or 0) >= 1,
                   "%s" % [call.get("tool_call_ids") for call in calls])

        usage = await self.wait_for_rows("usage_records", dispatches + 4)
        admissions = await self.wait_for_rows("budget_admissions", dispatches + 4)
        self.check("continuation: the two turns of the cycle are accounted apart",
                   len(usage) == dispatches + 4 and
                   len(set((row.get("request_id"), row.get("attempt")) for row in usage))
                   == dispatches + 4,
                   "%d rows" % len(usage))
        self.check_attempt_accounting(usage, admissions, dispatches + 4)
        first_rows = [row for row in usage if row.get("decision_id") == first_decision]
        second_rows = [row for row in usage if row.get("decision_id") == second_decision]
        self.check("continuation: each turn of the cycle is accounted once",
                   len(first_rows) == 1 and len(second_rows) == 1 and
                   first_rows[0].get("request_id") != second_rows[0].get("request_id"),
                   "%d, %d rows" % (len(first_rows), len(second_rows)))

        # 7. The Responses surface of the managed path: the surface the Codex
        #    Router speaks natively. The dispatch carries its own decision,
        #    reaches the Responses path of the deployment and is accounted
        #    once, so the surface is the managed path and not a way around
        #    it.
        responses_results = await self.dispatch([
            {"session": "sess-responses", "turn": "1", "responses": True},
        ])
        response_dispatch = responses_results[0] if responses_results else {}
        self.check("responses: the dispatch of the Responses surface was served",
                   response_dispatch.get("status") == 200, "%s" % response_dispatch)
        state = await self.stub_state()
        calls = state.get("calls") or []
        responses_calls = [call for call in calls
                           if str(call.get("path", "")).endswith("/v1/responses")]
        self.check("responses: the provider was called on the Responses path of the deployment",
                   len(responses_calls) == 1, "%s" % [call.get("path") for call in calls])
        usage = await self.wait_for_rows("usage_records", dispatches + 5)
        admissions = await self.wait_for_rows("budget_admissions", dispatches + 5)
        self.check_attempt_accounting(usage, admissions, dispatches + 5)
        responses_rows = [row for row in usage
                          if row.get("decision_id") == response_dispatch.get("decision_id")]
        self.check("responses: the dispatch of the Responses surface is accounted once",
                   len(usage) == dispatches + 5 and
                   len(set((row.get("request_id"), row.get("attempt")) for row in usage))
                   == dispatches + 5 and len(responses_rows) == 1,
                   "%d rows, %d response rows" % (len(usage), len(responses_rows)))

        # 8. The evidence of the run holds no secret of the request.
        report = self.write_report()
        text = json.dumps(report)
        leaked = [secret for secret in (VIRTUAL_KEY, CONTROLLER_TOKEN, self.upstream_key) if secret in text]
        self.check("redaction: the report holds no credential", not leaked, "%s" % leaked)
        return all(check["ok"] for check in self.checks)

    def write_report(self):
        checks = dict((check["check"], check["ok"]) for check in self.checks)
        failed = [check for check in self.checks if not check["ok"]]
        status = "failed" if failed else "passed"
        return {
            "status": status,
            "image": self.image,
            "summary": {"status": status, "checks": checks},
            "failed": [{"check": check["check"], "detail": check["detail"]} for check in failed],
        }


async def run(proof):
    report = {}
    try:
        await proof.run()
    except Exception as error:  # noqa: BLE001 - the report records the failure
        proof.check("managed path: the proof ran to the end", False,
                    "%s: %s" % (type(error).__name__, error))
    finally:
        with anyio.CancelScope(shield=True):
            await proof.cleanup()
        report = proof.write_report()
        if proof.report_path:
            with open(proof.report_path, "w") as handle:
                json.dump(report, handle, indent=2, sort_keys=True)
    print(json.dumps(report["summary"], indent=2, sort_keys=True))
    return 0 if all(entry["ok"] for entry in proof.checks) else 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the gateway image of the run")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args()
    proof = Proof(args.image, args.report)

    async def execute():
        async with http_client.client() as http:
            proof.http = http
            return await run(proof)

    try:
        return anyio.run(execute)
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    sys.exit(main())
