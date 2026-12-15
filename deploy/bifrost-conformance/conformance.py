#!/usr/bin/env python3
"""Prove that the Bifrost gateway serves every provider of the catalogue.

The proof runs the gateway image of the deployment with the configuration the
deployment runs - the generated one, not a copy of it - and gives every
provider instance of the catalogue its own upstream double, with its own path
and its own credential. One provider passes and the other one does not, so a
proof of one provider says nothing about the other one, and two instances of
the same provider are two doubles as well.

Every provider/model combination of the catalogue is proved on its own: the
model of a pair is the model the upstream call carries, and the verdict of one
model of an instance says nothing about the verdict of another model of the
same instance.

For every provider/model combination the proof measures:

  * the identity of the upstream: the path, the model and the credential of
    the call, and nothing else reaches the provider;
  * the non-streaming and the streaming answer, and the terminal event of
    the stream;
  * the tool call: the id, the name and the arguments of the tool survive
    the gateway;
  * the request the provider does not serve: it never reaches the provider
    in the form the provider cannot answer.

For every provider instance the proof measures:

  * the request no provider of the catalogue serves: it is refused, and no
    provider is called;
  * the decision: a missing, a foreign, a consumed, an expired and a
    malformed decision are refused before any provider is called;
  * the credential: the double of another instance refuses it.

The doubles are deterministic: a live provider is never called here, and a
proof of a double is never a proof of a provider.
"""
import argparse
import json
import os
import shutil
import sys
import tempfile
import time
from typing import Any, Dict, List, Optional

import anyio
import httpx

SPIKE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(SPIKE)
REPO = os.path.dirname(DEPLOY)
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs import docker  # noqa: E402
from bifrost_proofs import failure as failure_output  # noqa: E402
from bifrost_proofs.identity import (  # noqa: E402
    provider_identities,
    provider_calls,
    usage_identities,
    usage_events,
)
from bifrost_proofs.waiting import wait_for, wait_for_url  # noqa: E402

CONFIG = os.path.join(DEPLOY, "bifrost-config.json")
STUB = os.path.join(DEPLOY, "bifrost-spike", "stub.py")
GATEWAY_SERVICE_PORT = 8080
STUB_SERVICE_PORT = 8099
VIRTUAL_KEY = "sk-bf-conformance-key"
CONTROLLER_TOKEN = "conformance-controller-token"
# The statuses of the refusals of the gateway: a decision the Controller does
# not know is a decision that is not there, and a decision that is consumed
# already is a decision that may never be used again.
STATUS_UNKNOWN_DECISION = 404
STATUS_CONSUMED_DECISION = 403
STATUS_NO_KEY = 401

# The checks of one provider instance: the identity of its credential, the
# requests it refuses and the double of another instance.
INSTANCE_CHECKS = (
    "the instance has exactly one key",
    "a request no provider serves is refused",
    "a request no provider serves calls no provider",
    "a request no provider serves produces no usage event",
    "a request without a decision is refused",
    "a request without a decision calls no provider",
    "a foreign decision is refused",
    "a foreign decision calls no provider",
    "a consumed decision is refused",
    "a consumed decision calls no provider",
    "an expired decision is refused",
    "an expired decision calls no provider",
    "a malformed decision is refused",
    "a malformed decision calls no provider",
    "a caller without the virtual key is refused",
    "a caller without the virtual key calls no provider",
    "the double of another instance refuses the credential of this one",
)

# The checks of one provider/model combination: the identity of the
# upstream, the answers of the provider and the accounting of the attempt.
PAIR_CHECKS = (
    "the attempt has one provider call",
    "the attempt has one usage event",
    "the attempt has one admission",
    "the attempt identities agree",
    "the usage event names the decision",
    "the usage event names the instance and the model",
    "the non-streaming request is served",
    "the request reached the double of its own instance",
    "the upstream path is the one of the instance",
    "the upstream model is the model of the pair",
    "the upstream call carried the key of its own account",
    "the upstream call carried no fallback",
    "the decision was consumed once",
    "the streaming request is served",
    "the answer of the stream arrives event by event",
    "the terminal event of the stream reaches the client",
    "the tool call of the provider reaches the client",
    "the id, the name and the arguments of the tool survive",
    "the request the provider does not serve never reaches it in that form",
    "the request the provider does not serve is served through a form it serves",
)

# The checks of the run that do not belong to one instance or to one pair.
GLOBAL_CHECKS = (
    "config: the catalogue has more than one provider instance",
    "config: every provider instance serves a model",
    "config: every provider instance has its own upstream identity",
    "config: every provider/model combination is named once",
    "gateway: the health check answers",
    "redaction: the report holds no credential",
    "conformance: the run leaves nothing behind",
    "an instance the catalogue does not name is refused",
    "an instance the catalogue does not name calls no provider",
)


def read_json(path: str) -> Any:
    """Read a JSON document, or nothing when it cannot be read."""
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


class Proof:
    """One run of the conformance proof."""

    def __init__(self, image: str, report: str, config_path: str = CONFIG) -> None:
        self.image = image
        self.report_path = report
        self.config_path = config_path
        self.checks: List[Dict[str, Any]] = []
        self.work = tempfile.mkdtemp(prefix="bifrost-conformance-")
        suffix = "%d-%d" % (os.getpid(), int(time.time() * 1000))
        self.container = "bifrost-conformance-%s" % suffix
        self.stub_container = "bifrost-conformance-stub-%s" % suffix
        self.network = "bifrost-conformance-net-%s" % suffix
        self.gateway = ""
        self.stub_url = ""
        self.stub_port = 0
        self.network_attempted = False
        self.network_started = False
        self.stub_attempted = False
        self.stub_started = False
        self.gateway_attempted = False
        self.gateway_started = False
        self.cleaned = False
        self.http: Optional[httpx.AsyncClient] = None
        # The instances of the catalogue and the double that serves each of
        # them. The path and the credential of a double are the identity of
        # the instance: a call of one provider with the key of the other one
        # is a call of the wrong account.
        self.instances: List[Dict[str, Any]] = []
        # The provider/model combinations of the catalogue: every pair is
        # proved on its own, and the verdict of one pair says nothing about
        # the verdict of another pair.
        self.targets: List[Dict[str, Any]] = []

    def check(self, name: str, ok: bool, detail: Any = "") -> bool:
        self.checks.append({"check": name, "ok": bool(ok), "detail": str(detail)[:300]})
        print("%s %-52s %s %s" % (time.strftime("%H:%M:%S"), name,
                                  "ok" if ok else "FAILED", detail), flush=True)
        return bool(ok)

    async def cleanup(self) -> None:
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
            self.check("conformance: the run leaves nothing behind", not errors,
                       "; ".join(errors) if errors else "all resources of the run are gone")

    async def published_port(self, container: str, container_port: int) -> int:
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

    # The configuration of the run is the configuration of the deployment with
    # the addresses of the run: every instance of the catalogue is sent to
    # its own double, and the double of the Controller answers the decisions.
    def config(self) -> Dict[str, Any]:
        document = read_json(self.config_path)
        if not isinstance(document, dict):
            raise RuntimeError("the generated configuration of the deployment cannot be read")
        plugin = document["plugins"][0]
        stub = "http://stub:%d" % STUB_SERVICE_PORT
        plugin["config"]["controller_url"] = stub
        plugin["config"]["usage_url"] = stub + "/v1/usage"
        plugin["config"]["provider_instances"] = []
        self.instances = []
        for index, name in enumerate(sorted(document["providers"])):
            instance = document["providers"][name]
            # The path of the double is the identity of the instance, and it
            # is its own: two instances never share a path, and the number of
            # the instances is not a property of the proof.
            path = "u%d" % index
            instance["network_config"]["base_url"] = "%s/%s" % (stub, path)
            instance["network_config"]["allow_private_network"] = True
            keys = instance.get("keys") or []
            if len(keys) == 1:
                self.check("%s: the instance has exactly one key" % name,
                           True, "1 key")
                models = self.models_of(keys)
            else:
                self.check("%s: the instance has exactly one key" % name,
                           False, "%d keys" % len(keys))
                models = []
            self.instances.append({
                "name": name,
                "path": path,
                # The credential of the double of the instance: the gateway
                # holds the key of the account of the instance, and the
                # double refuses a call that carries the key of another one.
                "credential": "stub-key-%s" % path,
                "models": models,
                "key_env": (keys[0].get("value") if len(keys) == 1 else "") or "",
                "allowed": instance["custom_provider_config"]["allowed_requests"],
            })
            plugin["config"]["provider_instances"].append(name)
            for model in models:
                self.targets.append({"instance": name, "model": model, "path": path,
                                     "index": len(self.targets)})
        path = os.path.join(self.work, "config.json")
        with open(path, "w") as handle:
            json.dump(document, handle, indent=2)
        return document

    @staticmethod
    def models_of(keys: List[Dict[str, Any]]) -> List[str]:
        """Every model the instance serves.

        One instance is one account and one credential, and the models of the
        instance are the models of that account: a model that is not in the
        list is not a model of the instance, and a model that is in the list
        is proved on its own.
        """
        models = set()
        for key in keys or []:
            for model in key.get("models") or []:
                if isinstance(model, str) and model.strip():
                    models.add(model.strip())
        return sorted(models)

    async def stub_state(self) -> Dict[str, Any]:
        response = await self.http.get(self.stub_url + "/state")
        if response.status_code != 200:
            raise RuntimeError("the double of the Controller answers %d" % response.status_code)
        return response.json()

    async def register(self, decision: str, session: str, deployment: str,
                       observed_at: str = "", malformed: bool = False) -> bool:
        """Register the decision of a case of the proof with the double.

        The stamp of a decision is the moment the Controller issued it, and
        an old one is an expired decision: the gateway refuses it instead of
        using it.
        """
        body = {"decision": decision, "session": session, "deployment": deployment}
        if observed_at:
            body["observed_at"] = observed_at
        if malformed:
            body["malformed"] = True
        response = await self.http.post(self.stub_url + "/control", json=body)
        return response.status_code == 200

    async def reset(self) -> None:
        response = await self.http.post(self.stub_url + "/reset", json={})
        if response.status_code != 200:
            raise RuntimeError("the double of the Controller does not start a new case")

    async def wait_for_usage(self, count: int = 1, timeout: float = 30.0,
                            decision: Optional[str] = None) -> List[Dict[str, Any]]:
        """Wait for the usage events of the Controller.

        Only events whose decision_id matches the expected decision count:
        a late event of a previous case never satisfies the wait of the
        current one.
        """

        async def enough() -> List[Dict[str, Any]]:
            state = await self.stub_state()
            events = usage_events(state)
            if decision is not None:
                events = [e for e in events if e.get("decision_id") == decision]
            return events if len(events) >= count else []

        ready, value = await wait_for(enough, timeout=timeout, interval=0.5)
        return list(value) if ready and value else []

    def check_attempt_accounting(self, state: Dict[str, Any], label: str,
                                 decision: str, instance: Dict[str, Any],
                                 model: str) -> None:
        """Check one provider attempt in the double of the Controller."""
        calls = provider_identities(state)
        usage = [e for e in usage_events(state)
                 if e.get("decision_id") == decision]
        admits = [(a.get("request_id"), a.get("attempt_number"))
                  for a in (state.get("admits") or [])
                  if a.get("id") == decision]
        self.check("%s: the attempt has one provider call" % label,
                   len(calls) == 1, "%d calls" % len(calls))
        self.check("%s: the attempt has one usage event" % label,
                   len(usage) == 1, "%d events" % len(usage))
        self.check("%s: the attempt has one admission" % label,
                   len(admits) == 1, "%d admissions" % len(admits))
        def identity_key(identity):
            return (identity[0], str(identity[1]))

        usage_identities_list = usage_identities(usage)
        if len(calls) == len(usage_identities_list) == len(admits) == 1:
            self.check("%s: the attempt identities agree" % label,
                       {identity_key(identity) for identity in calls} ==
                       {identity_key(identity) for identity in usage_identities_list} ==
                       {identity_key(identity) for identity in admits},
                       "%s, %s, %s" % (set(calls), set(usage_identities_list), set(admits)))
            event = usage[0]
            self.check("%s: the usage event names the decision" % label,
                       event.get("decision_id") == decision,
                       "%s" % event.get("decision_id"))
            self.check("%s: the usage event names the instance and the model" % label,
                       event.get("provider") == instance["name"] and
                       event.get("model") == model,
                       "%s / %s" % (event.get("provider"), event.get("model")))

    async def run(self) -> bool:
        document = self.config()
        self.check("config: the catalogue has more than one provider instance",
                   len(self.instances) > 1, "%d instances" % len(self.instances))
        if len(self.instances) < 2:
            return False
        serves_a_model = all(instance["models"] for instance in self.instances)
        self.check("config: every provider instance serves a model", serves_a_model,
                   "%s" % [(instance["name"], instance["models"])
                            for instance in self.instances])
        if not serves_a_model:
            return False
        self.check("config: every provider instance has its own upstream identity",
                   len({instance["path"] for instance in self.instances}) == len(self.instances)
                   and len({instance["credential"] for instance in self.instances}) == len(self.instances),
                   "%s" % [(instance["path"], instance["credential"])
                            for instance in self.instances])
        self.check("config: every provider/model combination is named once",
                   len({(target["instance"], target["model"]) for target in self.targets})
                   == len(self.targets),
                   "%d combinations" % len(self.targets))

        built = await docker.build_stub_image()
        if not built.ok:
            self.check("double: the upstream double is built", False,
                       failure_output.failure("conformance", "docker build of the double",
                                                 built, reproduce="bash deploy/run-bifrost-ci.sh conformance"))
            return False
        # The credential of every instance is the credential of its own
        # double: the gateway holds the key of the account, and the double
        # refuses a call that carries the key of another account.
        env = []
        for instance in self.instances:
            key = instance["credential"]
            env += ["-e", "STUB_UPSTREAM_KEY_%s=%s" % (instance["path"].upper(), key)]
            if instance["key_env"]:
                env += ["-e", "%s=%s" % (instance["key_env"].replace("env.", ""), key)]
        # The double serves the instances of the run and not a fixed pair of
        # them: the number of the instances is the number of the providers of
        # the catalogue.
        env += ["-e", "STUB_INSTANCES=%s" % ",".join(instance["path"]
                                                        for instance in self.instances)]
        self.network_attempted = True
        network = await docker.run(["docker", "network", "create", self.network], timeout=60)
        if not network.ok:
            self.check("double: the network starts", False,
                       failure_output.failure("conformance", "docker network create",
                                                 network, reproduce="bash deploy/run-bifrost-ci.sh conformance"))
            return False
        self.network_started = True

        self.stub_attempted = True
        stub = await docker.run([
            "docker", "run", "-d", "--name", self.stub_container,
            "--network", self.network, "--network-alias", "stub",
            "-p", "127.0.0.1::%d" % STUB_SERVICE_PORT,
            "-e", "STUB_PORT=%d" % STUB_SERVICE_PORT,
            "-e", "STUB_HOST=0.0.0.0",
        ] + env + [
            "-v", "%s:/app/stub.py:ro" % STUB,
            docker.STUB_IMAGE,
        ], timeout=180)
        if not stub.ok:
            self.check("double: the upstream double starts", False,
                       failure_output.failure("conformance", "docker run of the double",
                                                 stub, reproduce="bash deploy/run-bifrost-ci.sh conformance"))
            return False
        self.stub_started = True
        self.stub_port = await self.published_port(self.stub_container, STUB_SERVICE_PORT)
        self.stub_url = "http://127.0.0.1:%d" % self.stub_port
        if not self.stub_port or not await wait_for_url(self.http, self.stub_url + "/state"):
            self.check("double: the upstream double answers", False, "no answer")
            return False

        os.chmod(self.work, 0o777)
        self.gateway_attempted = True
        started = await docker.run([
            "docker", "run", "-d", "--name", self.container,
            "--network", self.network,
            "-p", "127.0.0.1::%d" % GATEWAY_SERVICE_PORT,
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % GATEWAY_SERVICE_PORT,
            "-e", "BIFROST_VIRTUAL_KEY=%s" % VIRTUAL_KEY,
            "-e", "QUOTA_ROUTER_TOKEN=%s" % CONTROLLER_TOKEN,
        ] + env + [
            "-v", "%s:/app/data" % self.work,
            self.image,
        ], timeout=180)
        if not started.ok:
            self.check("gateway: the container starts", False,
                       failure_output.failure("conformance", "docker run of the gateway",
                                                 started, reproduce="bash deploy/run-bifrost-ci.sh conformance"))
            return False
        self.gateway_started = True

        port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not port:
            self.check("gateway: Docker publishes a loopback port", False, "no port")
            return False
        self.gateway = "http://127.0.0.1:%d" % port
        healthy = await wait_for_url(self.http, self.gateway + "/health")
        self.check("gateway: the health check answers", healthy, self.gateway + "/health")
        if not healthy:
            logs = await docker.run(["docker", "logs", "--tail", "40", self.container], timeout=60)
            self.check("gateway: the logs of the gateway", False, logs.stdout.strip()[-400:])
            return False

        for instance in self.instances:
            await self.case_instance(instance)
        await self.case_unknown_instance()
        self.case_redaction()
        return all(check["ok"] for check in self.checks)

    def case_redaction(self) -> None:
        """The evidence of the run holds no secret.

        The report carries the verdict of every check and nothing else: the
        credential of an account, the key of the gateway and the token of the
        Controller are not in it.
        """
        text = json.dumps(self.report_document())
        secrets = [VIRTUAL_KEY, CONTROLLER_TOKEN]
        secrets += [instance["credential"] for instance in self.instances]
        leaked = [secret for secret in secrets if secret and secret in text]
        self.check("redaction: the report holds no credential", not leaked,
                   "%d of %d secrets" % (len(leaked), len(secrets)))

    async def case_instance(self, instance: Dict[str, Any]) -> None:
        """The cases of one provider instance of the catalogue.

        Every model of the instance is proved on its own: the pair of the
        instance and the model is the identity of the case, and the verdict of
        one pair says nothing about the verdict of another pair.
        """
        for target in self.targets:
            if target["instance"] == instance["name"]:
                await self.case_model(instance, target)
        await self.case_no_provider(instance)
        await self.case_decisions(instance)
        await self.case_credential(instance)

    async def case_no_provider(self, instance: Dict[str, Any]) -> None:
        """A request that no provider of the catalogue serves.

        The case does not depend on the definition of the provider: the
        embedding is served by none of them, so the request never reaches an
        upstream.
        """
        name = instance["name"]
        deployment = "%s/%s" % (name, instance["models"][0])
        decision = "dec-np-%s" % instance["path"]
        session = "sess-np-%s" % instance["path"]
        await self.reset()
        await self.register(decision, session, deployment)
        before = len(provider_calls(await self.stub_state()))
        response = await self.http.post(self.gateway + "/v1/embeddings",
                                        json={"model": deployment, "input": "ping"},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        state = await self.stub_state()
        after = len(provider_calls(state))
        self.check("%s: a request no provider serves is refused" % name,
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("%s: a request no provider serves calls no provider" % name,
                   after == before, "%d calls" % after)
        current_usage = [e for e in usage_events(state)
                         if e.get("decision_id") == decision]
        self.check("%s: a request no provider serves produces no usage event" % name,
                   len(current_usage) == 0, "%d events" % len(current_usage))

    async def case_model(self, instance: Dict[str, Any], target: Dict[str, Any]) -> None:
        """The cases of one provider/model combination."""
        name = instance["name"]
        model = target["model"]
        path = target["path"]
        # The label of the case is the deployment identity of the pair: the
        # instance and the model. Two pairs never share a label, so the
        # verdict of one of them is never the verdict of the other one.
        label = "%s/%s" % (name, model)
        deployment = label
        session = "sess-t%d" % target["index"]

        # 1. The non-streaming answer, the identity of the upstream and the
        #    accounting of the attempt.
        decision = "dec-t%d-chat" % target["index"]
        await self.reset()
        await self.register(decision, session, deployment)
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        self.check("%s: the non-streaming request is served" % label,
                   response.status_code == 200, "status %d" % response.status_code)
        state = await self.stub_state()
        calls = provider_calls(state)
        mine = [call for call in calls if call.get("instance") == path]
        self.check("%s: the request reached the double of its own instance" % label,
                   len(mine) == 1 and len(calls) == 1,
                   "%d calls, %d of them its own" % (len(calls), len(mine)))
        if not mine:
            return
        call = mine[0]
        self.check("%s: the upstream path is the one of the instance" % label,
                   call.get("path", "").startswith("/%s/" % path),
                   "%s" % call.get("path"))
        self.check("%s: the upstream model is the model of the pair" % label,
                   call.get("model") == model, "%s" % call.get("model"))
        self.check("%s: the upstream call carried the key of its own account" % label,
                   call.get("authorized") is True, "%s" % call.get("authorized"))
        self.check("%s: the upstream call carried no fallback" % label,
                   not call.get("fallbacks"), "%s" % call.get("fallbacks"))

        await self.wait_for_usage(1, decision=decision)
        state = await self.stub_state()
        self.check_attempt_accounting(state, label, decision, instance, model)
        consumes = state.get("consumes") or []
        self.check("%s: the decision was consumed once" % label,
                   len([c for c in consumes if c.get("id") == decision]) == 1,
                   "%s" % consumes)

        # 2. The streaming answer.
        decision = "dec-t%d-stream" % target["index"]
        await self.reset()
        await self.register(decision, session, deployment)
        events, status, terminal = await self.stream(deployment, decision, session)
        self.check("%s: the streaming request is served" % label,
                   status == 200, "status %d" % status)
        self.check("%s: the answer of the stream arrives event by event" % label,
                   events > 1, "%d events" % events)
        self.check("%s: the terminal event of the stream reaches the client" % label,
                   terminal, "terminal event")
        await self.wait_for_usage(1, decision=decision)
        state = await self.stub_state()
        self.check_attempt_accounting(state, label, decision, instance, model)

        # 3. The tool call: the id, the name and the arguments survive.
        decision = "dec-t%d-tool" % target["index"]
        await self.reset()
        await self.register(decision, session, deployment)
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "tools": [{"type": "function",
                                                         "function": {"name": "read_file",
                                                                      "parameters": {}}}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        tool = self.tool_of(response)
        self.check("%s: the tool call of the provider reaches the client" % label,
                   tool is not None, "%s" % response.status_code)
        if tool:
            self.check("%s: the id, the name and the arguments of the tool survive" % label,
                       tool.get("id") == "call_stub_1" and tool.get("name") == "read_file"
                       and tool.get("arguments") == '{"path":"a.txt"}',
                       "%s" % tool)
        if response.status_code == 200:
            await self.wait_for_usage(1, decision=decision)
            state = await self.stub_state()
            self.check_attempt_accounting(state, label, decision, instance, model)

        # 4. The request the provider does not serve never reaches the
        #    provider in the form the provider cannot answer: the gateway
        #    either refuses it or serves it through the request the provider
        #    does serve.
        unsupported = self.unsupported_request(instance, model)
        if unsupported:
            decision = "dec-t%d-unsupported" % target["index"]
            await self.reset()
            await self.register(decision, session, deployment)
            before = len(provider_calls(await self.stub_state()))
            response = await self.http.post(self.gateway + unsupported["path"],
                                            json=unsupported["payload"],
                                            headers={"x-bf-vk": VIRTUAL_KEY,
                                                     "x-qr-did": decision,
                                                     "x-qr-sid": session})
            calls = provider_calls(await self.stub_state())
            after = len(calls)
            # The form the provider does not serve: the path of the call and
            # whether the call is a stream.
            forbidden = [call for call in calls[before:]
                         if call.get("path", "").endswith(unsupported["forbidden_path"])
                         and (not unsupported["forbidden_stream"] or call.get("stream"))]
            self.check("%s: the request the provider does not serve never reaches it in that form" % label,
                       not forbidden,
                       "%d calls, %s" % (after, ["%s stream=%s" % (call.get("path"), call.get("stream"))
                                               for call in calls[before:]]))
            if response.status_code == 200:
                self.check("%s: the request the provider does not serve is served through a form it serves" % label,
                           after == before + 1,
                           "status %d, %d calls, %s" % (response.status_code, after,
                                                       [call.get("path") for call in calls[before:]]))
                await self.wait_for_usage(1, decision=decision)
                state = await self.stub_state()
                self.check_attempt_accounting(state, label, decision, instance, model)
            else:
                self.check("%s: the refused request calls no provider" % label,
                           after == before, "%d calls" % after)
                state = await self.stub_state()
                current_usage = [e for e in usage_events(state)
                                 if e.get("decision_id") == decision]
                self.check("%s: the refused request produces no usage event" % label,
                           len(current_usage) == 0,
                           "%d events" % len(current_usage))

    async def case_decisions(self, instance: Dict[str, Any]) -> None:
        """The decisions of one provider instance.

        The decisions are the property of the instance and not of the model:
        a missing, a foreign, a consumed, an expired and a malformed decision
        is refused before any provider is called, for every model of the
        instance.
        """
        name = instance["name"]
        deployment = "%s/%s" % (name, instance["models"][0])
        decision = "dec-%s" % instance["path"]
        session = "sess-%s" % instance["path"]
        other = self.other_instance(instance)

        # 5. The decisions: a missing, a foreign, a consumed, an expired and
        #    a malformed decision are refused before any provider is called.
        await self.reset()
        await self.register(decision, session, deployment)
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: a request without a decision is refused" % name,
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("%s: a request without a decision calls no provider" % name,
                   after == 0, "%d calls" % after)

        # A foreign decision is a decision that exists and belongs to another
        # session: the Controller refuses it, and the gateway never calls a
        # provider with it.
        await self.reset()
        await self.register(decision, session, deployment)
        if other is not None:
            await self.register("dec-%s" % other["path"], "sess-%s" % other["path"],
                                "%s/%s" % (other["name"], other["models"][0]))
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": "dec-%s" % (other["path"] if other else "foreign"),
                                                 "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: a foreign decision is refused" % name,
                   response.status_code == STATUS_UNKNOWN_DECISION,
                   "status %d" % response.status_code)
        self.check("%s: a foreign decision calls no provider" % name,
                   after == 0, "%d calls" % after)

        # A consumed decision is a decision that may never be used again.
        await self.reset()
        await self.register(decision, session, deployment)
        for _ in range(2):
            response = await self.http.post(self.gateway + "/v1/chat/completions",
                                            json={"model": deployment,
                                                  "messages": [{"role": "user", "content": "ping"}],
                                                  "max_tokens": 8},
                                            headers={"x-bf-vk": VIRTUAL_KEY,
                                                     "x-qr-did": decision,
                                                     "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: a consumed decision is refused" % name,
                   response.status_code == STATUS_CONSUMED_DECISION,
                   "status %d" % response.status_code)
        self.check("%s: a consumed decision calls no provider" % name,
                   after == 1, "%d calls" % after)

        # An expired decision is a decision the Controller issued too long
        # ago: the gateway refuses it instead of using it.
        await self.reset()
        await self.register(decision, session, deployment,
                            observed_at=time.strftime("%Y-%m-%dT%H:%M:%SZ",
                                                     time.gmtime(time.time() - 1200)))
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: an expired decision is refused" % name,
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("%s: an expired decision calls no provider" % name,
                   after == 0, "%d calls" % after)

        # A malformed decision is a document the gateway cannot trust: it is
        # refused as well.
        await self.reset()
        await self.register(decision, session, deployment, malformed=True)
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": decision,
                                                 "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: a malformed decision is refused" % name,
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("%s: a malformed decision calls no provider" % name,
                   after == 0, "%d calls" % after)

        # 6. The authentication: a caller without the virtual key never
        #    reaches a provider.
        await self.reset()
        await self.register(decision, session, deployment)
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": deployment,
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-qr-did": decision,
                                                 "x-qr-sid": session})
        after = len(provider_calls(await self.stub_state()))
        self.check("%s: a caller without the virtual key is refused" % name,
                   response.status_code == STATUS_NO_KEY, "status %d" % response.status_code)
        self.check("%s: a caller without the virtual key calls no provider" % name,
                   after == 0, "%d calls" % after)

    async def case_credential(self, instance: Dict[str, Any]) -> None:
        """The credential of one provider instance.

        The credential of an instance is the credential of its own double and
        of no other one: the double of another instance refuses it.
        """
        other = self.other_instance(instance)
        if other is None:
            return
        await self.reset()
        response = await self.http.post(
            self.stub_url + "/%s/v1/chat/completions" % other["path"],
            json={"model": "%s/%s" % (other["name"], other["models"][0]),
                  "messages": [{"role": "user", "content": "ping"}]},
            headers={"Authorization": "Bearer %s" % instance["credential"]})
        calls = provider_calls(await self.stub_state())
        mine = [call for call in calls if call.get("instance") == other["path"]]
        self.check("%s: the double of another instance refuses the credential of this one" % instance["name"],
                   len(mine) == 1 and mine[0].get("authorized") is False,
                   "%d calls, %s" % (len(mine), [call.get("authorized") for call in mine]))

    async def case_unknown_instance(self) -> None:
        """An instance the catalogue does not name.

        The gateway manages the instances the configuration names. A decision
        of an instance that is not one of them names a deployment the gateway
        does not manage, and the request is refused before any provider is
        called.
        """
        await self.reset()
        await self.register("dec-unknown", "sess-unknown", "unknown-account-a/unknown-model")
        response = await self.http.post(self.gateway + "/v1/chat/completions",
                                        json={"model": "unknown-account-a/unknown-model",
                                              "messages": [{"role": "user", "content": "ping"}],
                                              "max_tokens": 8},
                                        headers={"x-bf-vk": VIRTUAL_KEY,
                                                 "x-qr-did": "dec-unknown",
                                                 "x-qr-sid": "sess-unknown"})
        after = len(provider_calls(await self.stub_state()))
        self.check("an instance the catalogue does not name is refused",
                   response.status_code != 200, "status %d" % response.status_code)
        self.check("an instance the catalogue does not name calls no provider",
                   after == 0, "%d calls" % after)

    def other_instance(self, instance: Dict[str, Any]) -> Optional[Dict[str, Any]]:
        """Another instance of the catalogue, the first one that is not this one."""
        for other in self.instances:
            if other["name"] != instance["name"]:
                return other
        return None

    async def stream(self, model: str, decision: str, session: str):
        """The events of a streamed answer, the status and the terminal event."""
        events = 0
        terminal = False
        status = 0
        payload = {"model": model,
                   "messages": [{"role": "user", "content": "ping"}],
                   "max_tokens": 8,
                   "stream": True}
        headers = {"x-bf-vk": VIRTUAL_KEY,
                   "x-qr-did": decision,
                   "x-qr-sid": session}
        async with self.http.stream("POST", self.gateway + "/v1/chat/completions",
                                    json=payload, headers=headers,
                                    timeout=60.0) as response:
            status = response.status_code
            async for line in response.aiter_lines():
                if not line.startswith("data:"):
                    continue
                events += 1
                if "[DONE]" in line:
                    terminal = True
        return events, status, terminal

    @staticmethod
    def tool_of(response: httpx.Response) -> Optional[Dict[str, Any]]:
        """The tool call of an answer of the gateway, if it carries one."""
        try:
            body = response.json()
        except ValueError:
            return None
        for choice in body.get("choices") or []:
            message = choice.get("message") or {}
            for call in message.get("tool_calls") or []:
                function = call.get("function") or {}
                return {"id": call.get("id"), "name": function.get("name"),
                        "arguments": function.get("arguments")}
        return None

    @staticmethod
    def unsupported_request(instance: Dict[str, Any], model: str) -> Optional[Dict[str, Any]]:
        """A request the provider of the instance does not serve.

        The catalogue names the requests of every provider, and a request
        that is not named never reaches the provider in that form: the
        gateway refuses it, or serves it through the request the provider
        does serve. The proof sends one of them, so a provider that cannot
        answer it is never asked to.

        The answer names the form the provider does not serve: the path of
        the call, and whether the call is a stream. A provider that serves no
        Responses request at all, and a provider that serves the Responses
        request but not its stream, are two different cases, and the proof
        sends the one that fits the provider.
        """
        allowed = instance.get("allowed") or {}
        deployment = "%s/%s" % (instance["name"], model)
        responses = bool(allowed.get("responses", True))
        responses_stream = bool(allowed.get("responses_stream", False))
        if not responses:
            return {"path": "/v1/responses",
                    "payload": {"model": deployment, "input": "ping"},
                    "forbidden_path": "/v1/responses",
                    "forbidden_stream": False}
        if not responses_stream:
            return {"path": "/v1/responses",
                    "payload": {"model": deployment, "input": "ping", "stream": True},
                    "forbidden_path": "/v1/responses",
                    "forbidden_stream": True}
        return None

    def report_document(self) -> Dict[str, Any]:
        """The report of the run, in the shape the committed fixture uses.

        The report carries the verdict of every check and nothing else: the
        identity of the upstream, the model and the credential of a call are
        not in it, and neither is a prompt, an answer or a token count.
        """
        checks = {check["check"]: check["ok"] for check in self.checks}
        failed = [check for check in self.checks if not check["ok"]]
        status = "failed" if failed else "passed"
        return {
            "status": status,
            "image": self.image,
            "providers": [instance["name"] for instance in self.instances],
            # The provider/model combinations the run proved, one by one.
            "pairs": ["%s/%s" % (target["instance"], target["model"])
                      for target in self.targets],
            "summary": {"status": status, "checks": checks},
            "failed": [{"check": check["check"], "detail": check["detail"]} for check in failed],
        }

    def write_report(self) -> Dict[str, Any]:
        """The report of the run, written after the cleanup of the run."""
        report = self.report_document()
        with open(self.report_path, "w") as handle:
            json.dump(report, handle, indent=2, sort_keys=True)
        return report


def expected_checks(config_path: Optional[str] = None) -> List[str]:
    """The names of the checks of a run of the proof that passed.

    The list is the contract of the proof: the preflight builds the report
    of the proof with it and compares that report with the committed
    fixture, so a proof that lost a check is found before the first image
    is built and without Docker. A run that failed holds more names: the
    diagnostics of the failure are not part of the contract.

    The names of the checks of an instance and of a pair are the names of
    the catalogue of the deployment: the proof proves every instance and
    every provider/model combination of it, and the checks of one instance
    say nothing about the checks of another one.
    """
    document = read_json(config_path or CONFIG)
    if not isinstance(document, dict) or not isinstance(document.get("providers"), dict):
        raise RuntimeError("the generated configuration of the deployment cannot be read")
    names = list(GLOBAL_CHECKS)
    for name in sorted(document["providers"]):
        instance = document["providers"][name]
        names.extend("%s: %s" % (name, check) for check in INSTANCE_CHECKS)
        for model in Proof.models_of(instance.get("keys") or []):
            label = "%s/%s" % (name, model)
            names.extend("%s: %s" % (label, check) for check in PAIR_CHECKS)
    return names


async def run(proof: Proof) -> bool:
    """The run of the proof and its verdict.

    The verdict of the run is the verdict of every check, and the verdict of
    the cleanup is one of the checks: a run that leaves a container or a
    network behind is a failed run, and the exit code of the proof says so.
    The cleanup runs in every case - the run succeeded, the run failed and
    the run was cancelled - and the shield keeps it alive when the run is
    cancelled.
    """
    proof.http = http_client.client(timeout=60.0)
    try:
        await proof.run()
    finally:
        with anyio.CancelScope(shield=True):
            await proof.cleanup()
            await proof.http.aclose()
    return all(check["ok"] for check in proof.checks)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the gateway image of the run")
    parser.add_argument("--report", default="conformance-report.json",
                        help="the report of the run")
    parser.add_argument("--config", default=CONFIG,
                        help="the generated configuration of the deployment")
    args = parser.parse_args()
    proof = Proof(args.image, args.report, args.config)
    try:
        anyio.run(run, proof)
    except Exception as error:  # noqa: BLE001 - the report records the failure
        proof.check("conformance: the proof ran to the end", False,
                    "%s: %s" % (type(error).__name__, error))
    # The report is written after the cleanup, and the exit code is the
    # verdict of the report: the two never disagree.
    report = proof.write_report()
    print("%d checks, %d failed" % (len(report["summary"]["checks"]), len(report["failed"])))
    return 0 if report["status"] == "passed" else 1


if __name__ == "__main__":
    sys.exit(main())
