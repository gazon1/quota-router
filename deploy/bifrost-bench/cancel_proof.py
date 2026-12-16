#!/usr/bin/env python3
"""The proof that a cancelled request leaves no open upstream request.

The proof runs the published image of the gateway against the upstream
double of the spike (deploy/bifrost-spike/stub.py, a Litestar
application) and measures two cancellations:

  early: the caller goes away before the first chunk of the answer;
  mid:   the caller goes away after the first chunk of the answer.

Both of them are measured while the gateway serves other requests: a
cancellation that only works on an idle gateway is not the cancellation a
deployment sees. The load of the run is held at the barrier of the double,
so the cancellation is measured while the provider really has the load in
flight.

The clients are HTTPX, the concurrency is AnyIO and the Docker resources
of the run are owned by the run: the containers, the network and the work
directory of the run have the name of the run and nothing else is ever
removed.
"""
import argparse
import asyncio
import json
import os
import signal
import shutil
import sys
import tempfile
import time
from typing import Any, Dict, List, Optional

import anyio
import httpx
from httpx_sse import aconnect_sse

BENCH = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(BENCH)
sys.path.insert(0, DEPLOY)
sys.path.insert(0, BENCH)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs import docker  # noqa: E402
from bifrost_proofs import failure as failure_output  # noqa: E402
from bifrost_proofs import stub as stub_proofs  # noqa: E402
from bifrost_proofs.signals import stop_on_signals  # noqa: E402
from bifrost_proofs.waiting import wait_for, wait_for_url  # noqa: E402

import cancel_client  # noqa: E402
import cancel_report  # noqa: E402

SPIKE = os.path.join(DEPLOY, "bifrost-spike")
STUB = os.path.join(SPIKE, "stub.py")
STUB_CONFIG = os.path.join(SPIKE, "config.stub.example.json")
IMAGE_ENV = os.path.join(DEPLOY, "bifrost-image.env")

GATEWAY_SERVICE_PORT = 8080
STUB_SERVICE_PORT = 8099
# The model of the load: the load runs on the second instance of the
# double, so the calls of the cancelled attempt are counted exactly.
LOAD_MODEL = "stub-account-b/alias-name"
# The model of the cancelled request: it runs on the first instance of the
# double.
CANCEL_MODEL = "stub-account-a/alias-name"
# The decisions of the cases of the proof and the decisions of the load.
# Every decision of the run is its own: a load that borrows the decision
# of a case spends the decision of the case, and the case is then refused
# for a reason that has nothing to do with the cancellation.
CASE_DECISIONS = {"early": "dec-u1", "mid": "dec-u2"}
CASE_SESSIONS = {"early": "sess-u1", "mid": "sess-u2"}
LOAD_DECISION = "dec-ubload%d"
LOAD_SESSION = "sess-ubload%d"


def image_from_the_environment() -> str:
    """The image of the run: the environment of the caller or the file."""
    image = os.environ.get("BIFROST_IMAGE", "").strip()
    if image:
        return image
    try:
        with open(IMAGE_ENV) as handle:
            for line in handle:
                if line.startswith("BIFROST_IMAGE="):
                    return line.split("=", 1)[1].strip()
    except OSError:
        pass
    return ""


def digest_from_the_environment(image: str) -> str:
    """The digest of the run: the environment of the caller or the file."""
    if "BIFROST_DIGEST" in os.environ:
        return os.environ["BIFROST_DIGEST"].strip()
    try:
        with open(IMAGE_ENV) as handle:
            for line in handle:
                if line.startswith("BIFROST_DIGEST="):
                    return line.split("=", 1)[1].strip()
    except OSError:
        pass
    if "@sha256:" in image:
        return image.split("@sha256:", 1)[1]
    return ""


def write_gateway_config(target: str) -> Dict[str, Any]:
    """The configuration of the gateway for this run.

    The configuration is the example of the spike with the addresses of the
    run: the double of the provider is reached by the name of its service
    in the network of the run, so the proof cannot measure the double of
    another run.
    """
    with open(STUB_CONFIG) as handle:
        document = json.load(handle)
    document["client"]["enforce_auth_on_inference"] = True
    document["governance"] = {
        "virtual_keys": [{
            "allow_all_providers": True,
            "id": "cancel-proof",
            "is_active": True,
            "name": "Cancellation proof",
            "value": "env.BIFROST_VIRTUAL_KEY",
        }]
    }
    upstream = "http://upstream:%d" % STUB_SERVICE_PORT
    document["plugins"][0]["config"]["controller_url"] = upstream
    document["plugins"][0]["config"]["usage_url"] = upstream + "/v1/usage"
    for name, provider in document["providers"].items():
        base = httpx.URL(provider["network_config"]["base_url"])
        provider["network_config"]["base_url"] = str(
            base.copy_with(host="upstream", port=STUB_SERVICE_PORT))
        # The held load outlives the bounded cancellation proof. A timeout
        # is not evidence that the gateway served the concurrent requests,
        # so only the harness timeout of instance B is extended, not the
        # production one.
        provider["network_config"]["default_request_timeout_in_seconds"] = (
            120 if name == "stub-account-b" else 30)
    with open(target, "w") as handle:
        json.dump(document, handle, indent=2)
    return document


class Proof:
    """The run of the proof of the cancellation."""

    def __init__(self, image: str, digest: str, virtual_key: str, load: int,
                 work: str, report: str):
        self.image = image
        self.digest = digest
        self.virtual_key = virtual_key
        self.load = load
        self.work = work
        self.report_path = report
        self.failures: List[str] = []
        suffix = "%d-%d" % (os.getpid(), int(time.time() * 1000))
        self.container = "bifrost-cancel-gateway-%s" % suffix
        self.stub_container = "bifrost-cancel-stub-%s" % suffix
        self.network = "bifrost-cancel-net-%s" % suffix
        self.gateway_port = 0
        self.stub_port = 0
        self.network_started = False
        self.stub_started = False
        self.gateway_started = False
        self.cleaned = False
        self.http: Optional[httpx.AsyncClient] = None

    # The addresses of the run. The gateway and the double are published on
    # the loopback of the host by Docker, so two runs of the proof never
    # fight for a port.
    def gateway_url(self) -> str:
        return "http://127.0.0.1:%d" % self.gateway_port

    def stub_url(self) -> str:
        return "http://127.0.0.1:%d" % self.stub_port

    async def published_port(self, container: str, port: int) -> int:
        """The loopback port Docker assigned to a published container port."""

        async def published() -> Optional[int]:
            result = await docker.run(
                ["docker", "port", container, "%d/tcp" % port], timeout=30)
            for line in result.stdout.splitlines():
                host, _, value = line.strip().rpartition(":")
                if host in ("127.0.0.1", "::1") and value.isdigit():
                    return int(value)
            return None

        ready, value = await wait_for(published, timeout=30, interval=0.2)
        return int(value) if ready and value else 0

    # The state of the double. The proofs read the state of the double
    # through the HTTP client of the run.
    async def stub_state(self) -> Dict[str, Any]:
        response = await self.http.get(self.stub_url() + "/state")
        if response.status_code != 200:
            return {}
        return response.json()

    async def reset_stub(self) -> None:
        # The double refuses a reset while a provider call of the case
        # before is not finished: the proof waits for the calls to end
        # instead of resetting a state that is still in flight.
        if not await stub_proofs.reset(self.http, self.stub_url()):
            raise RuntimeError("the double of the proofs did not end its calls")

    async def control(self, body: Dict[str, Any]) -> None:
        response = await self.http.post(self.stub_url() + "/control", json=body)
        response.raise_for_status()

    async def release(self) -> None:
        response = await self.http.post(self.stub_url() + "/release", json={})
        response.raise_for_status()

    async def write_measurement(self, name: str, document: Any) -> None:
        """The measurement of the run, as the report of the proof reads it."""
        with open(os.path.join(self.work, name), "w") as handle:
            json.dump(document, handle)

    # The barrier of the load: every load stream is open at the provider
    # and the provider holds them there.
    async def barrier_state(self) -> Optional[Dict[str, Any]]:
        state = await self.stub_state()
        calls = [call for call in (state.get("calls") or [])
                 if call.get("instance") == "b"]
        open_calls = [call for call in calls if call.get("stream_open")]
        identities = {(call.get("quota_request_id"), call.get("quota_attempt"))
                      for call in calls}
        ready = (len(calls) == self.load
                 and len(open_calls) == self.load
                 and int(state.get("held") or 0) >= self.load
                 and len(identities) == self.load
                 and all(call.get("lifecycle") == "open" for call in open_calls))
        return state if ready else None

    # The confirmation of the cancellation: the lifecycle of the provider
    # call of the attempt and the usage event of the attempt.
    async def cancellation_state(self, decision: str) -> Optional[Dict[str, Any]]:
        state = await self.stub_state()
        calls = [call for call in (state.get("calls") or [])
                 if call.get("instance") == "a"]
        usage = [event for event in (state.get("usage") or [])
                 if event.get("decision_id") == decision]
        admits = [record for record in (state.get("admits") or [])
                  if record.get("id") == decision]
        consumes = [record for record in (state.get("consumes") or [])
                    if record.get("id") == decision]
        ready = (len(calls) == 1
                 and calls[0].get("stream_opened") is True
                 and calls[0].get("stream_open") is False
                 and calls[0].get("stream_disconnected") is True
                 and len(usage) == 1
                 and usage[0].get("outcome") == "CANCELLED"
                 and len(admits) == 1
                 and len(consumes) == 1)
        return state if ready else None

    async def settled_state(self, decision: str) -> Optional[Dict[str, Any]]:
        """The state of the double when every event of the case was delivered.

        The usage event of a request is written by the gateway after the
        answer of the provider and delivered to the Controller by its
        outbox after that: the client of the request and the event of its
        usage are two different moments, and the second one is later. The
        proof therefore waits for the events of the run instead of reading
        the state right after the last client of the load is done: a state
        that is read too early does not hold the events of the load, and
        the proof would fail a run that passed.

        The state has to be exact. The events of the case are the event of
        its decision and the events of the decisions of its load, and
        nothing else: an event of another case is a delivery that outlived
        its case, and the proof waits for the state to be complete instead
        of counting an event of another case into this one.

        The state has to be consistent as well. A count of the events is
        not a state: a decision that was admitted twice and a decision
        that was not admitted at all are the same number of admissions,
        and the report of the proof refuses the pair. The predicate is
        therefore the one of the report: every decision of the case is
        reported once, admitted once and consumed once, the admission
        and the usage event of a decision carry the identity of the same
        attempt, and the load ends with the outcome SUCCESS.
        """
        state = await self.stub_state()
        expected = {decision}
        expected.update(LOAD_DECISION % index for index in range(1, self.load + 1))
        usage = self.by_decision(state.get("usage") or [], "decision_id")
        admissions = self.by_decision(state.get("admits") or [], "id")
        consumptions = self.by_decision(state.get("consumes") or [], "id")
        # The decisions of the run are exactly the decisions of the case:
        # a decision that is not one of them is a decision of another case
        # or a decision that does not exist.
        if set(usage) != expected or set(admissions) != expected:
            return None
        if set(consumptions) != expected:
            return None
        for name in sorted(expected):
            events = usage[name]
            admits = admissions[name]
            spends = consumptions[name]
            # One decision is reported once, admitted once and consumed
            # once: a second admission or a second consumption means that
            # the decision was paid for twice.
            if len(events) != 1 or len(admits) != 1 or len(spends) != 1:
                return None
            event = events[0]
            admission = admits[0]
            if spends[0].get("status") != 200:
                return None
            # The usage event belongs to the attempt that was admitted: the
            # identity of the attempt is the same on both sides.
            if (event.get("attempt_id") != admission.get("attempt")
                    or (event.get("request_id"), str(event.get("attempt")))
                    != (admission.get("request_id"), admission.get("attempt_number"))):
                return None
            if name == decision:
                # The decision of the case is the cancelled one: it is
                # reported as a cancellation.
                if event.get("outcome") != "CANCELLED":
                    return None
            elif event.get("outcome") != "SUCCESS":
                return None
        return state

    @staticmethod
    def by_decision(records: List[Dict[str, Any]], field: str) -> Dict[str, List[Dict[str, Any]]]:
        """The records of the run, grouped by the decision they belong to."""
        grouped: Dict[str, List[Dict[str, Any]]] = {}
        for record in records:
            grouped.setdefault(str(record.get(field) or ""), []).append(record)
        return grouped

    async def load_request(self, index: int, results: List[Dict[str, Any]]) -> None:
        """One request of the load of the case.

        The load streams to the second instance of the double and is held
        at the barrier of the double until the proof releases it.
        """
        decision = LOAD_DECISION % index
        session = LOAD_SESSION % index
        payload = {"model": LOAD_MODEL,
                   "messages": [{"role": "user", "content": "ping"}],
                   "stream": True}
        headers = {"x-bf-vk": self.virtual_key,
                   "x-qr-did": decision,
                   "x-qr-sid": session}
        entry: Dict[str, Any] = {"index": index, "exit_code": 0, "terminated": False}
        try:
            async with aconnect_sse(
                    self.http, "POST", self.gateway_url() + "/v1/chat/completions",
                    json=payload, headers=headers,
                    timeout=http_client.timeouts(read=180.0)) as source:
                entry["status"] = source.response.status_code
                terminated = False
                async for event in source.aiter_sse():
                    if str(event.data or "").strip() == "[DONE]":
                        terminated = True
            entry["terminated"] = terminated
            if entry.get("status") != 200 or not terminated:
                entry["exit_code"] = 1
        except Exception as error:  # noqa: BLE001 - the report records the failure
            entry["exit_code"] = 1
            entry["error"] = "%s: %s" % (type(error).__name__, error)
        results.append(entry)

    async def run_case(self, mode: str) -> None:
        """One case of the proof: the cancellation and the load around it."""
        decision = CASE_DECISIONS[mode]
        session = CASE_SESSIONS[mode]
        await self.reset_stub()
        # The load of the case streams to instance B and is held after its
        # first event. The cancellation cannot start until every load
        # stream is open at the provider barrier.
        await self.control({"instance": "b", "mode": "hold", "after": 1})
        results: List[Dict[str, Any]] = []
        async with anyio.create_task_group() as group:
            for index in range(1, self.load + 1):
                group.start_soon(self.load_request, index, results)

            ready, barrier = await wait_for(self.barrier_state, timeout=60, interval=0.5)
            await self.write_measurement("barrier-%s.json" % mode, barrier or {})
            if not ready:
                self.failures.append("%s: the load did not open every provider stream "
                                     "at the barrier" % mode)
                await self.release()
                return

            measurement = await cancel_client.run(
                self.gateway_url() + "/v1/chat/completions", decision, session, mode,
                model=CANCEL_MODEL, client=self.http, virtual_key=self.virtual_key)
            await self.write_measurement("client-%s.json" % mode, measurement)
            if not measurement.get("cancelled"):
                self.failures.append("%s: the caller did not go away" % mode)

            confirmed, cancellation = await wait_for(
                lambda: self.cancellation_state(decision), timeout=120, interval=0.5)
            await self.write_measurement("cancel-%s.json" % mode, cancellation or {})
            if not confirmed:
                self.failures.append(
                    "%s: the cancellation was not confirmed while the load was held" % mode)
            # The barrier of the load is released after the cancellation was
            # confirmed: the load streams finish and the run ends.
            await self.release()

        await self.control({"instance": "b", "mode": "ok"})
        results.sort(key=lambda entry: entry["index"])
        await self.write_measurement("load-%s.json" % mode, results)
        # The state of the run is read when the events of the run were
        # delivered, and not when the clients of the load are done: the
        # usage events are delivered after the answers of the clients.
        settled, state = await wait_for(
            lambda: self.settled_state(decision), timeout=60, interval=0.5)
        if not settled:
            self.failures.append("%s: the usage events of the run were not delivered"
                                 % mode)
        await self.write_measurement("state-%s.json" % mode,
                                     state or await self.stub_state())

    async def prepare(self) -> bool:
        """The resources of the run: the image, the network and the containers."""
        built = await docker.build_stub_image()
        if not built.ok:
            print(failure_output.failure("cancellation", "docker build of the double", built,
                                 reproduce="bash deploy/run-bifrost-ci.sh image-check"), file=sys.stderr)
            return False
        network = await docker.run(["docker", "network", "create", self.network], timeout=60)
        if not network.ok:
            print(failure_output.failure("cancellation", "docker network create", network,
                                 reproduce="bash deploy/run-bifrost-ci.sh image-check"), file=sys.stderr)
            return False
        self.network_started = True
        stub = await docker.run([
            "docker", "run", "-d", "--name", self.stub_container,
            "--network", self.network, "--network-alias", "upstream",
            "-p", "127.0.0.1::%d" % STUB_SERVICE_PORT,
            "-e", "STUB_PORT=%d" % STUB_SERVICE_PORT,
            "-e", "STUB_HOST=0.0.0.0",
            "-v", "%s:/app/stub.py:ro" % STUB,
            docker.STUB_IMAGE,
        ], timeout=180)
        if not stub.ok:
            print(failure_output.failure("cancellation", "docker run of the double", stub,
                                 reproduce="bash deploy/run-bifrost-ci.sh image-check"), file=sys.stderr)
            return False
        self.stub_started = True
        self.stub_port = await self.published_port(self.stub_container, STUB_SERVICE_PORT)
        if not self.stub_port:
            print("Docker did not publish the upstream double", file=sys.stderr)
            return False

        write_gateway_config(os.path.join(self.work, "config.json"))
        # The data directory of the gateway is a bind mount: the gateway
        # runs as uid 1000 and refuses to start when it cannot write its own
        # data directory. The directory of the run gets the permissions of
        # the image before the container starts.
        os.chmod(self.work, 0o777)
        gateway = await docker.run([
            "docker", "run", "-d", "--name", self.container,
            "--network", self.network,
            "-p", "127.0.0.1::%d" % GATEWAY_SERVICE_PORT,
            # The container writes into the directory of the run as the user
            # of the proof, so the proof can read what the gateway wrote and
            # can remove the directory of the run afterwards. A container
            # that writes as another user leaves a directory the runner
            # cannot remove.
            "--user", "%d:%d" % (os.getuid(), os.getgid()),
            "-e", "APP_PORT=%d" % GATEWAY_SERVICE_PORT,
            "-e", "APP_DIR=/app/data",
            "-e", "BIFROST_VIRTUAL_KEY=%s" % self.virtual_key,
            "-v", "%s:/app/data" % self.work,
            self.image,
        ], timeout=180)
        if not gateway.ok:
            print(failure_output.failure("cancellation", "docker run of the gateway", gateway,
                                 reproduce="bash deploy/run-bifrost-ci.sh image-check"), file=sys.stderr)
            return False
        self.gateway_started = True
        os.chmod(self.work, 0o777)
        self.gateway_port = await self.published_port(self.container, GATEWAY_SERVICE_PORT)
        if not self.gateway_port:
            print("Docker did not publish the gateway", file=sys.stderr)
            return False
        return True

    async def wait_ready(self) -> bool:
        """The readiness of the run: the double and the gateway answer."""
        for url in (self.stub_url() + "/health", self.gateway_url() + "/health"):
            if not await wait_for_url(self.http, url, timeout=120, interval=1.0,
                                     request_timeout=5.0):
                return False
        return True

    async def cleanup(self) -> None:
        """Remove the resources of the run, and nothing else."""
        if self.cleaned:
            return
        self.cleaned = True
        if os.environ.get("CANCEL_KEEP"):
            print("the resources of the run are kept for the inspection of it")
            return
        errors: List[str] = []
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
        for error in errors:
            print("the cleanup of the cancellation proof failed: %s" % error, file=sys.stderr)


async def run(proof: Proof) -> int:
    """The run of the proof and the report of it."""
    async with http_client.client() as http:
        proof.http = http
        try:
            async with stop_on_signals(signal.SIGTERM, signal.SIGINT):
                if not await proof.prepare():
                    proof.failures.append("the run of the proof is not prepared")
                elif not await proof.wait_ready():
                    proof.failures.append("the gateway of the run did not become healthy")
                else:
                    for mode in ("early", "mid"):
                        await proof.run_case(mode)
        finally:
            # The report of the run and the cleanup of its resources happen
            # even when the run was stopped: the report is the evidence of
            # the run and the resources of the run belong to the run. The
            # scope is shielded, so a cancellation does not interrupt them.
            with anyio.CancelScope(shield=True):
                # The report is written before the cleanup: the measurements
                # of the run are the files of the work directory, and the
                # cleanup of the run removes them.
                document, failed = cancel_report.write_report(
                    proof.work, proof.report_path, image=proof.image,
                    digest=proof.digest, load_expected=proof.load,
                    failures=proof.failures)
                await proof.cleanup()
    print("wrote", proof.report_path)
    if failed:
        for reason in failed:
            print("the proof failed: " + reason, file=sys.stderr)
        return 1
    print(json.dumps(document["summary"], indent=2, sort_keys=True))
    return 0


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image", default="", help="the image of the gateway")
    parser.add_argument("--report", default="", help="where the report is written")
    parser.add_argument("--load", type=int, default=0, help="the requests the gateway serves")
    parser.add_argument("--work", default="", help="the work directory of the run")
    args = parser.parse_args(argv)

    # The date of the run is the date of the day of the run, unless the
    # caller names one: the report of a run of another day is a report of
    # that day.
    os.environ.setdefault("BENCH_DATE", time.strftime("%Y-%m-%d", time.gmtime()))

    image = args.image or image_from_the_environment()
    digest = digest_from_the_environment(image)
    report = args.report or os.environ.get("CANCEL_REPORT", "")
    if not report:
        report = os.path.join(DEPLOY, os.pardir, "docs", "fixtures", "bifrost",
                              "cancellation-report.json")
    load = args.load or int(os.environ.get("CANCEL_LOAD", "2") or 2)
    virtual_key = os.environ.get("BIFROST_VIRTUAL_KEY", "").strip()
    if not virtual_key:
        virtual_key = "sk-bf-cancel-%d" % os.getpid()
    if not image:
        print("deploy/bifrost-image.env names no image", file=sys.stderr)
        return 2
    if load < 1:
        print("the load of the proof must be a positive integer", file=sys.stderr)
        return 2
    work = args.work or os.environ.get("CANCEL_WORK", "")
    if not work:
        work = tempfile.mkdtemp(prefix="bifrost-cancel-")
    else:
        os.makedirs(work, exist_ok=True)

    proof = Proof(image, digest, virtual_key, load, work, report)
    try:
        return anyio.run(run, proof)
    except KeyboardInterrupt:
        return 130
    except asyncio.CancelledError:
        return 130


if __name__ == "__main__":
    sys.exit(main())

