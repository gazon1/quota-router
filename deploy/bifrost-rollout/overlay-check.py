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

The HTTP calls of the proof are HTTPX, the concurrency is AnyIO and the
Docker commands are started without a shell: the proof owns the resources
of its own run and nothing else.
"""
import argparse
import asyncio
import json
import os
import re
import secrets
import shutil
import signal
import sys
import tempfile
import time
from typing import Any, Dict, List, Optional, Tuple

import anyio
import httpx

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
DEPLOY = os.path.join(REPO, "deploy")
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs import docker  # noqa: E402
from bifrost_proofs import process  # noqa: E402
from bifrost_proofs import stub as stub_proofs  # noqa: E402
from bifrost_proofs.signals import stop_on_signals  # noqa: E402
from bifrost_proofs.waiting import wait_for, wait_for_url  # noqa: E402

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
# The image of the double of the provider. It carries the locked
# environment of the proofs, so the double of every run is the same double
# and the proof pulls nothing that the deployment does not pull.
STUB_IMAGE = docker.STUB_IMAGE
ALIAS = "free-coding"
MODEL = "commandcode-account-a/stealth/glyph-cluster:free"

# The words of a credential in the name of a variable, of a field or of a
# query parameter. The name of a credential is a compound name: a real
# variable is COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY, GH_TOKEN or
# AWS_SECRET_ACCESS_KEY, and a signed URL carries X-Amz-Signature. A word
# boundary is therefore not the boundary of a credential name: an
# underscore is a word character, so \b never matches before the API_KEY of
# COMMANDCODE_API_KEY, and the name is looked for as a whole instead.
#
# The words are the segments of a name: a name that carries one of them
# names a credential. A word of a segment is bounded by a character that is
# not a letter and not a digit, so the AUTH of an author is not a
# credential, and the underscore of a compound name is a boundary. A name
# that ends with a credential word is a credential name too, even when it is
# written as one word: the rule is generous on purpose, because a secret
# must never be published because of a spelling.
CREDENTIAL_WORD = (
    r"API[_-]?KEY|ACCESS[_-]?KEY|SECRET[_-]?ACCESS[_-]?KEY|PRIVATE[_-]?KEY|"
    r"AUTHORIZATION|PASSWORD|PASSWD|PASS[_-]?WORD|PASSPHRASE|CREDENTIALS?|"
    r"TOKEN|SECRET|SIGNATURE|AUTH|PWD|KEY|SIG|PAT"
)

# A word that is bounded on both sides: the word of a segment of a name.
CREDENTIAL_WORD_SEGMENT = (
    r"(?<![A-Za-z0-9])(?:" + CREDENTIAL_WORD + r")(?![A-Za-z0-9])"
)

# A word at the end of a name, even when it is written as one word:
# MYTOKEN and GITHUBTOKEN are credentials too.
CREDENTIAL_WORD_TAIL = (
    r"(?:" + CREDENTIAL_WORD + r")(?![A-Za-z0-9])"
)

# The schemes of an Authorization header. The scheme names the kind of the
# credential and not the credential itself, so it stays visible.
CREDENTIAL_SCHEMES = frozenset({
    "bearer", "basic", "digest", "negotiate", "apikey", "token",
})

# The budget of the start of the project: the attempts of the pull share
# it, so a failure that is not transient does not spend the time of the run
# three times over. The attempts of the pull are bounded by it, and the
# diagnostics that follow are not: the evidence of a failure is worth more
# than the time that is left.
START_BUDGET = 30 * 60

# The time of one attempt of the pull. It is bounded by the budget that is
# left, so it is the upper bound and not the time of every attempt.
ATTEMPT_TIMEOUT = 900.0

# The least time an attempt is given. An attempt that cannot be given a
# minute is not started: it would fail on the clock and not on the registry.
MIN_ATTEMPT_BUDGET = 60.0

# The shape of the name of a credential: the name of a variable of the
# environment, of a field of a document or of a parameter of a URL. The name
# may be hyphenated, as the parameters of a signed URL are, and it is read
# as a whole, so the name of a compound name is the compound name.
CREDENTIAL_NAME = (
    r"[A-Za-z0-9_.-]*(?:"
    + CREDENTIAL_WORD_SEGMENT + r"|" + CREDENTIAL_WORD_TAIL + r")"
    r"[A-Za-z0-9_.-]*"
)


def is_credential_name(name: str) -> bool:
    """Whether the name of a field, of a variable or of a parameter names a
    credential.

    The name is read as a whole and split on the separators of a compound
    name, so COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY and X-Amz-Signature
    are recognized, and a word that only ends with a credential word
    (MYTOKEN) is recognized as well.
    """
    return bool(re.search(CREDENTIAL_WORD_SEGMENT, name, re.IGNORECASE)
                or re.search(CREDENTIAL_WORD_TAIL, name, re.IGNORECASE))


def parse_published_ports(document: Any, allow_dynamic: bool = False) -> List[Dict[str, Any]]:
    """Validate the normalized Compose view of every published port.

    Compose has already resolved short syntax, long syntax, variables and
    anchors. The proof consumes that document instead of parsing YAML. A
    missing host binding, a malformed port or an empty deployment is a
    failure, never a partial success.
    """
    services = document.get("services") if isinstance(document, dict) else None
    if not isinstance(services, dict) or not services:
        raise ValueError("the Compose configuration has no services")
    found = []
    for service, spec in services.items():
        ports = spec.get("ports", []) if isinstance(spec, dict) else None
        if ports in (None, []):
            continue
        if not isinstance(ports, list):
            raise ValueError("service %s has a malformed ports block" % service)
        for entry in ports:
            if not isinstance(entry, dict):
                raise ValueError("service %s has a malformed published port" % service)
            host_ip = str(entry.get("host_ip") or "")
            if not host_ip:
                raise ValueError("service %s has no host binding" % service)
            try:
                target = int(entry.get("target"))
            except (TypeError, ValueError):
                raise ValueError("service %s has no target port" % service)
            published = entry.get("published")
            if published in (None, "") and not allow_dynamic:
                raise ValueError("service %s has no published port" % service)
            found.append({"service": service, "host_ip": host_ip,
                          "published": str(published or "dynamic"), "target": target})
    if not found:
        raise ValueError("the Compose configuration publishes no ports")
    return found


def classify_baseline(status: int, body: bytes) -> str:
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


def combined_output(result: "process.Result") -> str:
    """Both streams of a command, labelled, so a registry error in stderr is
    not hidden by a non-empty stdout.

    process.Result.output returns stdout when both streams are set, which would
    drop a failure reason Docker Compose writes to stderr. This keeps both
    streams without changing process.Result for the rest of the proofs. Empty
    streams yield the other one; when the two are identical the text is not
    duplicated.
    """
    stdout = (getattr(result, "stdout", "") or "").strip()
    stderr = (getattr(result, "stderr", "") or "").strip()
    if stdout and stderr:
        if stdout == stderr:
            return stdout
        return stdout + "\n---- stderr ----\n" + stderr
    return stdout or stderr or ""


class Proof:
    """The run of the proof of the overlay."""

    def __init__(self, image: str, report: str):
        self.image = image
        self.report_path = report
        self.checks: List[Dict[str, Any]] = []
        self.work = tempfile.mkdtemp(prefix="bifrost-overlay-")
        self.project = "quota-router-overlay-%d-%d" % (os.getpid(), int(time.time()))
        self.volume = "%s_bifrost-data" % self.project
        self.virtual_key = "sk-bf-overlay-%s" % secrets.token_hex(12)
        self.token = "overlay-token-%s" % secrets.token_hex(12)
        self.master_key = "sk-litellm-overlay-%s" % secrets.token_hex(12)
        self.override = os.path.join(self.work, "overlay-proof.yaml")
        self.config_override = os.path.join(self.work, "config-env-proof.yaml")
        # The ports of the host the run publishes on. They are read from
        # Docker after the project is up, so a proof that runs next to
        # another one never fights for a port.
        self.ports: Dict[str, int] = {}
        self.bindings: Dict[str, Dict[str, Any]] = {}
        self.expected_ports: List[Dict[str, Any]] = []
        self.cleaned = False
        self.http: Optional[httpx.AsyncClient] = None

    # The verdict of the proof. Every condition of the gate is a check, and
    # a check that does not hold fails the report and the run.
    def check(self, name: str, ok: Any, detail: Any) -> bool:
        # The detail of a check is written to the log of the run and to the
        # report of the proof, so it is redacted like any other answer of a
        # command: a check that carries the answer of Docker must not
        # publish a credential of the environment of the run.
        text = Proof.redact(str(detail))
        self.checks.append({"check": name, "ok": bool(ok), "detail": text[:200]})
        print("%-58s %s %s" % (name, "ok" if ok else "FAILED", text[:120]), flush=True)
        return bool(ok)

    def compose(self, *args: Any) -> List[str]:
        return docker.compose(self.project, [COMPOSE_FILE, OVERLAY_FILE, self.override], *args)

    def deployment_compose(self, *args: Any) -> List[str]:
        """Compose of the committed deployment, without the proof override."""
        return docker.compose(self.project, [COMPOSE_FILE, OVERLAY_FILE, self.config_override], *args)

    def service_url(self, service: str, path: str = "") -> str:
        """The address of a service of the run on the loopback of the host."""
        return "http://127.0.0.1:%d%s" % (self.ports.get(service, 0), path)

    def gateway_url(self) -> str:
        return self.service_url("bifrost")

    def environment(self) -> Dict[str, str]:
        """The environment of the compose run of the proof."""
        environment = dict(os.environ)
        environment.update({
            "BIFROST_VIRTUAL_KEY": self.virtual_key,
            "COMMANDCODE_API_KEY_A": "overlay-proof-key",
            "MINIMAX_API_KEY_A": "overlay-proof-key",
            "QUOTA_ROUTER_AUTH__TOKEN": self.token,
            "LITELLM_MASTER_KEY": self.master_key,
            "COMMAND_CODE_API_KEY": "overlay-proof-key",
            "MINIMAX_TOKEN_PLAN_KEY": "overlay-proof-key",
            "QUOTA_ROUTER_SELF_REPORTED_SECRET": "",
        })
        return environment

    # The commands of the run. They are started without a shell, and the
    # arguments of the proof are the arguments of the command.
    async def compose_run(self, *args: Any, check: bool = True,
                          timeout: float = 600.0) -> process.Result:
        result = await process.run(self.compose(*args), env=self.environment(), timeout=timeout)
        if check and not result.ok:
            detail = Proof.redact(combined_output(result))[:400]
            raise RuntimeError("docker compose %s failed: %s" % (
                " ".join(str(arg) for arg in args), detail))
        return result

    @staticmethod
    def redact(text: str) -> str:
        """Remove the credentials from a registry answer before logging it.

        A pull failure can carry a short-lived signed blob URL or a token query
        parameter. The report stores no credential, so the diagnostic log does
        not either. The host, path, status and error class stay visible, which
        is what distinguishes auth, rate limit, network and disk.

        The name of a credential is a compound name, and it is matched as a
        whole: the name of a variable of the environment, of a field of a
        document or of a parameter of a URL is looked for in the text, and
        the value that follows it is removed. A word boundary is not used:
        an underscore is a word character, so a boundary is absent before
        the API_KEY of COMMANDCODE_API_KEY, and the credential of a compound
        name would survive the redaction.
        """
        if not text:
            return ""
        redacted = text
        # 1. Credentials in URL userinfo: scheme://user:password@host keeps the
        #    scheme, user, host and path, but the password is removed.
        redacted = re.sub(
            r'(?i)([a-z][a-z0-9+.-]*://[^:/@\s"\']+):([^@/\s"\']*)@',
            r"\1:<redacted>@", redacted)
        # 2. Authorization / Proxy-Authorization header, inline or at line
        #    start, including a quoted JSON field and Bearer/Basic/token
        #    credentials: keep the name and scheme, redact the credential.
        redacted = re.sub(
            r'(?i)((?:proxy-)?authorization"?\s*:\s*"?\s*'
            r'(?:bearer|basic|token|digest|negotiate|apikey)?\s*)'
            r'[^\s"\',;}&\]]+',
            r"\1<redacted>", redacted)
        # 3. A credential that is written as a token after the word that names
        #    it: Bearer, Basic, Digest or Negotiate.
        redacted = re.sub(
            r'(?i)\b(bearer|basic|digest|negotiate)\s+([A-Za-z0-9._~+/=\-]{8,})',
            r"\1 <redacted>", redacted)
        # 4. The tokens that are recognized by their own shape: the access key
        #    id of AWS, the tokens of GitHub.
        redacted = re.sub(
            r'\b(?:AKIA|ASIA|ABIA|ACCA|AIDA|AROA|AIPA|ANPA|ANVA|APKA)[A-Z0-9]{16}\b',
            "<redacted>", redacted)
        redacted = re.sub(r'\bgh[pousr]_[A-Za-z0-9]{16,}\b', "<redacted>", redacted)
        redacted = re.sub(r'\bgithub_pat_[A-Za-z0-9_]{20,}\b', "<redacted>", redacted)
        # 5. The fields of a document, the variables of the environment and the
        #    parameters of a URL that carry a credential.
        redacted = Proof.redact_fields(redacted)
        return redacted

    @staticmethod
    def redact_fields(text: str) -> str:
        """Remove the value of every field whose name names a credential.

        The name is matched as a whole and read with is_credential_name, so
        a compound name (COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY,
        AWS_ACCESS_KEY_ID, X-Amz-Signature) is recognized and an ordinary
        name is not touched.
        """

        def quoted_field(match: "re.Match[str]") -> str:
            # "NAME": "value", 'NAME': 'value'
            if not is_credential_name(match.group(2)):
                return match.group(0)
            return (match.group(1) + match.group(2) + match.group(3)
                    + match.group(4) + "<redacted>" + match.group(4))

        def quoted_value(match: "re.Match[str]") -> str:
            # NAME="value", NAME='value'
            if not is_credential_name(match.group(1)):
                return match.group(0)
            return (match.group(1) + match.group(2) + match.group(3)
                    + "<redacted>" + match.group(3))

        def bare_field(match: "re.Match[str]") -> str:
            # NAME=value, NAME: value, ?NAME=value
            if not is_credential_name(match.group(1)):
                return match.group(0)
            # The scheme of a header is not a credential: the rule of the
            # header has already redacted the credential that follows it.
            if match.group(3).lower() in CREDENTIAL_SCHEMES:
                return match.group(0)
            return match.group(1) + match.group(2) + "<redacted>"

        redacted = re.sub(
            r'(["\'])(' + CREDENTIAL_NAME + r')(["\']\s*[:=]\s*)(["\'])(.*?)\4',
            quoted_field, text, flags=re.IGNORECASE)
        redacted = re.sub(
            r'(' + CREDENTIAL_NAME + r')(\s*=\s*)(["\'])(.*?)\3',
            quoted_value, redacted, flags=re.IGNORECASE)
        redacted = re.sub(
            r'(' + CREDENTIAL_NAME + r')(\s*[:=]\s*)([^\s"\',;}&\]\[<>]+)',
            bare_field, redacted, flags=re.IGNORECASE)
        return redacted

    async def start_project(self) -> None:
        """Bring the overlay project up, retrying a transient registry pull.

        The only image the run fetches from a registry is the pinned LiteLLM
        image; a hosted runner pull can fail on a transient network, rate
        limit or registry answer (issue #239). `up -d` is declarative and
        idempotent, so it is safe to run again. A persistent failure prints
        the full redacted compose answer and the runner state: the truncated
        output used to end at the image reference and hid the actual registry
        error. The pin is never changed and a final failure still fails the
        proof, so an image that cannot be pulled is never promoted.

        The whole operation has one budget: the attempts of the pull share
        it, so a failure that is not transient (a wrong authorization, a
        wrong configuration, a Docker daemon that is not there) does not
        spend the time of the run three times over. The budget is thirty
        minutes; every attempt is bounded by the time that is left, a delay
        never reaches past the budget, and an attempt that cannot be given
        a minute is not started at all. When the budget is spent the
        diagnostics run and the proof fails: the evidence of the failure is
        worth more than the time that is left.

        The cancellation of the run is not a failure of the pull: it is
        never caught, never retried and never reported as a failure of the
        Compose.
        """
        attempts = 3
        tries = 0
        result: Optional[process.Result] = None
        deadline = time.monotonic() + START_BUDGET
        for attempt in range(1, attempts + 1):
            remaining = deadline - time.monotonic()
            if remaining < MIN_ATTEMPT_BUDGET:
                # The budget is spent: a new attempt would fail on the
                # clock and not on the registry.
                break
            tries += 1
            result = await self.compose_run("up", "-d", check=False,
                                           timeout=min(ATTEMPT_TIMEOUT, remaining))
            if result.ok:
                return
            if attempt < attempts:
                delay = min(10 * attempt, max(0.0, deadline - time.monotonic()))
                if delay <= 0:
                    break
                await anyio.sleep(delay)
        output = self.redact(combined_output(result) if result is not None else "")
        print("overlay: docker compose up -d failed after %d of %d attempts "
              "(budget %ds)" % (tries, attempts, START_BUDGET), flush=True)
        print("---- compose output (full, redacted) ----", flush=True)
        print(output[-6000:], flush=True)
        await self.dump_pull_diagnostics()
        raise RuntimeError("docker compose up -d failed: %s" % output[-1000:])

    async def dump_pull_diagnostics(self) -> None:
        """Log the runner state that tells auth, rate limit, disk and network apart.

        Best effort and never raises: the failure the proof reports is the
        compose failure, not a diagnostic that could not run.
        """
        diagnostics = [
            ("disk", ["df", "-h"]),
            ("docker", ["docker", "info", "--format",
                        "{{.ServerVersion}} driver={{.Driver}}"]),
            ("resolved images", self.compose("config", "--images")),
        ]
        for label, argv in diagnostics:
            try:
                result = await process.run(argv, env=self.environment(), timeout=60)
                print("---- %s ----" % label, flush=True)
                print(self.redact(combined_output(result)[-2000:]), flush=True)
            except Exception as error:  # noqa: BLE001 - diagnostics must not mask the failure
                # Type name only: str(error) could carry a command's output, and
                # a best-effort diagnostic must neither leak a secret nor
                # replace the original compose error that start_project raises.
                print("diagnostic %s failed: %s (skipped)"
                      % (label, type(error).__name__), flush=True)

    async def published_binding(self, service: str, container_port: int) -> Dict[str, Any]:
        """The host IP and port Docker assigned to a published service port."""
        result = await process.run(self.compose("port", service, str(container_port)),
                                   env=self.environment(), timeout=30)
        if not result.ok:
            return {}
        for line in result.stdout.splitlines():
            host, _, port = line.strip().rpartition(":")
            if not host or not port.isdigit():
                continue
            return {"host_ip": host.strip("[]"), "host_port": int(port)}
        return {}

    async def resolved_ports(self, include_proof: bool = False) -> List[Dict[str, Any]]:
        """Read the merged Compose configuration from Docker Compose."""
        command = (self.compose("config", "--format", "json") if include_proof
                   else self.deployment_compose("config", "--format", "json"))
        result = await process.run(command, env=self.environment(), timeout=120)
        if not result.ok:
            raise RuntimeError("docker compose config failed: %s"
                               % Proof.redact(result.output)[:300])
        try:
            document = json.loads(result.stdout)
        except ValueError as error:
            raise RuntimeError("docker compose config did not return complete JSON: %s" % error)
        return parse_published_ports(document, allow_dynamic=True)

    async def container_id(self, service: str) -> str:
        result = await process.run(self.compose("ps", "-q", service), timeout=30)
        lines = [line.strip() for line in result.stdout.splitlines() if line.strip()]
        return lines[0] if lines else ""

    async def health_of(self, service: str) -> str:
        container = await self.container_id(service)
        if not container:
            return "none"
        result = await process.run(
            ["docker", "inspect", "--format",
             "{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", container],
            timeout=30)
        return result.stdout.strip() or "none"

    async def wait_for_health(self, service: str, timeout: float = 180.0) -> str:
        """Wait for the health check of Docker of a service.

        The health check of the container reads the state of the spool, and
        it has a start period: the health of the container is not known
        before the first check of the check.
        """
        async def health() -> str:
            value = await self.health_of(service)
            return value if value in ("healthy", "unhealthy") else ""

        ready, value = await wait_for(health, timeout=timeout, interval=2)
        if ready:
            return str(value)
        return await self.health_of(service)

    async def spool_state(self) -> Dict[str, Any]:
        result = await process.run(
            self.compose("exec", "-T", "bifrost", "cat", "/app/data/usage-outbox/status.json"),
            env=self.environment(), timeout=30)
        if not result.ok:
            return {}
        try:
            return json.loads(result.stdout)
        except ValueError:
            return {}

    async def wait_for_spool(self, healthy: bool = True, timeout: float = 120.0,
                             after: Optional[int] = None) -> Dict[str, Any]:
        """Wait for the state of the spool, and only for a fresh one.

        The state of the previous cycle is not the state of this one: the
        wait refuses a state that was not written after the moment the
        caller named.
        """
        async def fresh_status() -> Dict[str, Any]:
            value = await self.spool_state()
            if not value or (value.get("healthy") is True) != healthy:
                return {}
            if after is not None:
                updated = value.get("updated_at_unix")
                if not isinstance(updated, int) or updated <= after:
                    return {}
            return value

        ready, spool = await wait_for(fresh_status, timeout=timeout, interval=2)
        if ready:
            return dict(spool)
        return await self.spool_state()

    async def volume_records(self) -> List[str]:
        """The records of the spool on the volume of the gateway.

        The volume is read with a container of its own: the files of the
        spool belong to the uid of the gateway, and the proof reads them the
        way an operator reads them.
        """
        result = await process.run(
            ["docker", "run", "--rm", "-v", "%s:/data" % self.volume, "alpine:3", "sh", "-c",
             "ls /data/usage-outbox 2>/dev/null | grep -E '^(event|dead|resv|corrupt)-' | sort"],
            timeout=60)
        if result.returncode not in (0, 1):
            raise RuntimeError("the volume of the gateway cannot be read: %s"
                               % Proof.redact(result.output)[:300])
        return [line.strip() for line in result.stdout.splitlines() if line.strip()]

    async def volume_events(self) -> List[Dict[str, Any]]:
        """Read the pending usage events from the volume by their content."""
        script = """import glob,json,os
events=[]
for path in sorted(glob.glob('/data/usage-outbox/event-*')):
    try:
        with open(path) as handle:
            event=json.load(handle)
    except (OSError, ValueError) as error:
        raise RuntimeError('the spool event %s cannot be read: %s' % (path, error))
    events.append({'file': os.path.basename(path),
                   'decision_id': event.get('decision_id'),
                   'request_id': event.get('request_id'),
                   'attempt': event.get('attempt'),
                   'attempt_id': event.get('attempt_id'),
                   'outcome': event.get('outcome')})
print(json.dumps(events))
"""
        result = await process.run(
            ["docker", "run", "--rm", "-v", "%s:/data" % self.volume,
             STUB_IMAGE, "python3", "-c", script],
            timeout=60)
        if not result.ok:
            raise RuntimeError("the usage events of the volume cannot be read: %s"
                               % Proof.redact(result.output)[:300])
        try:
            return json.loads(result.stdout)
        except ValueError as error:
            raise RuntimeError("the usage events of the volume are not JSON: %s" % error)

    # The state of the double of the provider. The proof reads it through
    # the HTTP client of the run.
    async def stub_state(self) -> Dict[str, Any]:
        try:
            response = await self.http.get(self.service_url("upstream", "/state"), timeout=10)
        except httpx.HTTPError:
            return {}
        if response.status_code != 200:
            return {}
        try:
            return response.json()
        except ValueError:
            return {}

    async def reset_stub(self) -> bool:
        # The double refuses a reset while a provider call of the case
        # before is not finished: the proof waits for the calls to end
        # instead of resetting a state that is still in flight.
        return await stub_proofs.reset(self.http, self.service_url("upstream"),
                                       timeout=30.0)

    async def stub_behavior(self, mode: str) -> bool:
        try:
            response = await self.http.post(self.service_url("upstream", "/control"),
                                            json={"instance": "a", "mode": mode}, timeout=10)
        except httpx.HTTPError:
            return False
        return response.status_code == 200

    async def wait_for_provider_call(self, timeout: float = 60.0) -> Tuple[bool, Any]:
        """Wait for the provider boundary event that starts the rollback."""
        async def calls() -> Any:
            state = await self.stub_state()
            return state.get("calls") or []

        return await wait_for(calls, timeout=timeout, interval=0.5)

    # The files of the run: the configuration of the gateway with the double
    # of the provider as its upstream, the configuration of the baseline with
    # the same upstream, the environment of the run and the override of the
    # compose project.
    def write_files(self) -> None:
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

        # The committed Compose file names deploy/.env. The proof supplies an
        # environment of its own so Compose can resolve the committed overlay
        # without reading a deploy/.env from the machine.
        with open(self.config_override, "w") as handle:
            handle.write("""services:
  litellm:
    env_file: !override
      - %s
""" % env_file)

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
      - "127.0.0.1::%d"
    volumes:
      - bifrost-data:/app/data
      - %s:/app/data/config.json:ro
  quota-controller:
    ports: !override
      - "127.0.0.1::%d"
    volumes:
      - controller-db:/var/lib/quota-router
      - %s:/etc/quota-router/config.yaml:ro
    environment:
      QUOTA_ROUTER_CONFIG_FILE: /etc/quota-router/config.yaml
      # The Controller reads the quota of a provider that names a quota
      # surface and refuses to start when the credential of that provider is
      # missing. The committed configuration enables CommandCode and MiniMax,
      # so the run of the proof gives both of them the key of the proof.
      QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY: "overlay-proof-key"
      QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY: "overlay-proof-key"
  litellm:
    ports: !override
      - "127.0.0.1::%d"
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
      - "127.0.0.1::%d"
    volumes:
      - %s:/app/stub.py:ro
    environment:
      STUB_PORT: "%d"
      STUB_HOST: "0.0.0.0"
""" % (self.image, GATEWAY_SERVICE_PORT, gateway_config,
       CONTROLLER_SERVICE_PORT, CONTROLLER_CONFIG,
       LITELLM_SERVICE_PORT, env_file,
       litellm_config,
       os.path.join(DEPLOY, "custom_callbacks.py"),
       os.path.join(plugin, "alias_slice_plugin.py"),
       os.path.join(plugin, "alias_slice_policy.py"),
       STUB_IMAGE,
       STUB_SERVICE_PORT,
       STUB, STUB_SERVICE_PORT))

    async def ask_decision(self, session: str) -> str:
        """Ask the Controller for one decision of the alias.

        The answer is not stored: only the identity of the decision is used.
        """
        payload = {"version": 1, "session_id": session, "capabilities": {},
                   "override": {"model_alias": ALIAS}}
        response = await self.http.post(
            self.service_url("quota-controller", "/v1/routing/select"), json=payload,
            headers={"authorization": "Bearer " + self.token}, timeout=30)
        if response.status_code != 200:
            return ""
        try:
            document = response.json()
        except ValueError:
            return ""
        decision = document.get("decision") or document
        return str(decision.get("decision_id") or "")

    async def usage_rows(self, decision: str) -> Dict[str, Any]:
        """The rows of the Controller for one decision."""
        empty = {"rows": 0, "attempts": [], "outcomes": [], "requests": [], "attempt_ids": []}
        response = await self.http.get(
            self.service_url("quota-controller", "/v1/usage"),
            headers={"authorization": "Bearer " + self.token}, timeout=30)
        if response.status_code != 200:
            result = dict(empty)
            result["error"] = "the Controller answered %d" % response.status_code
            return result
        result = await process.run([sys.executable, USAGE_ROWS, decision],
                                   stdin=response.content, timeout=30)
        if not result.ok:
            failed = dict(empty)
            failed["error"] = "the usage rows cannot be parsed: %s" % result.stderr.strip()[:200]
            return failed
        try:
            return json.loads(result.stdout)
        except ValueError as error:
            failed = dict(empty)
            failed["error"] = "the usage rows are not JSON: %s" % error
            return failed

    async def managed_request(self, decision: str, session: str,
                              timeout: float = 60.0) -> Tuple[int, bytes]:
        payload = {"model": MODEL, "messages": [{"role": "user", "content": "ping"}],
                   "max_tokens": 8}
        response = await self.http.post(
            self.gateway_url() + "/v1/chat/completions", json=payload,
            headers={"x-bf-vk": self.virtual_key, "x-qr-did": decision, "x-qr-sid": session},
            timeout=timeout)
        return response.status_code, response.content

    async def network_of(self, service: str) -> str:
        container = await self.container_id(service)
        if not container:
            return ""
        result = await process.run(
            ["docker", "inspect", "--format",
             "{{range $name, $network := .NetworkSettings.Networks}}{{$name}}{{end}}", container],
            timeout=30)
        return result.stdout.strip()

    async def request_from_a_container(self, network: str) -> int:
        """A request to the gateway from a second container of the network.

        The container is a python of the same image as the double of the
        provider, so the proof pulls nothing that it does not use already.
        The answer is the status of the request: the gateway refuses a
        caller without the virtual key, and the refusal is the proof.
        """
        script = (
            "import httpx\n"
            "try:\n"
            "    response = httpx.post('http://bifrost:8080/v1/chat/completions',\n"
            "        json={'model': '%s', 'messages': [{'role': 'user', 'content': 'ping'}]},\n"
            "        timeout=20)\n"
            "    print(response.status_code)\n"
            "except Exception:\n"
            "    print(0)\n" % MODEL)
        result = await process.run(
            ["docker", "run", "--rm", "--network", network, STUB_IMAGE, "python3", "-c", script],
            timeout=60)
        try:
            return int(result.stdout.strip().splitlines()[-1])
        except (ValueError, IndexError):
            return 0

    async def runtime_bindings(self, expected: List[Dict[str, Any]]) -> Tuple[List[Dict[str, Any]], List[str]]:
        """The actual published ports of every service Compose publishes."""
        bindings: List[Dict[str, Any]] = []
        errors: List[str] = []
        targets = sorted({(entry["service"], entry["target"]) for entry in expected})
        for service, target in targets:
            container = await self.container_id(service)
            if not container:
                errors.append("%s has no container" % service)
                continue
            result = await process.run(
                ["docker", "inspect", "--format", "{{json .NetworkSettings.Ports}}", container],
                timeout=30)
            if not result.ok:
                errors.append("%s cannot be inspected: %s" % (service, result.output[:120]))
                continue
            try:
                ports = json.loads(result.stdout)
            except ValueError as error:
                errors.append("%s has malformed runtime ports: %s" % (service, error))
                continue
            entries = ports.get("%d/tcp" % target) if isinstance(ports, dict) else None
            if not entries:
                errors.append("%s does not publish %d/tcp" % (service, target))
                continue
            for entry in entries:
                bindings.append({
                    "service": service,
                    "target": target,
                    "host_ip": str(entry.get("HostIp") or "").strip("[]"),
                    "host_port": str(entry.get("HostPort") or ""),
                })
        return bindings, errors

    @staticmethod
    def bindings_match(expected: List[Dict[str, Any]],
                       runtime: List[Dict[str, Any]]) -> Tuple[bool, List[str]]:
        """Whether every resolved publication has exactly one runtime binding."""
        problems: List[str] = []
        for entry in expected:
            matches = [binding for binding in runtime
                       if binding["service"] == entry["service"]
                       and binding["target"] == entry["target"]
                       and binding["host_ip"] == entry["host_ip"]
                       and binding["host_port"].isdigit()]
            if len(matches) != 1:
                problems.append("expected %s/%d on %s has %d runtime bindings" % (
                    entry["service"], entry["target"], entry["host_ip"], len(matches)))
            elif entry["published"] not in ("", "dynamic") and matches[0]["host_port"] != entry["published"]:
                problems.append("expected %s/%d on port %s, Docker bound %s" % (
                    entry["service"], entry["target"], entry["published"], matches[0]["host_port"]))
        expected_keys = {(entry["service"], entry["target"]) for entry in expected}
        extra = sorted({(binding["service"], binding["target"]) for binding in runtime} - expected_keys)
        if extra:
            problems.append("runtime published ports without a resolved publication: %s" % extra)
        return not problems, problems

    async def cleanup(self) -> None:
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
        errors: List[str] = []
        try:
            result = await process.run(self.compose("down", "-v", "--remove-orphans"),
                                       env=self.environment(), timeout=180)
            if not result.ok:
                errors.append("compose down: " + Proof.redact(result.output)[:200])
        except Exception as error:  # noqa: BLE001 - the cleanup reports the failure
            errors.append("compose down failed: %s" % Proof.redact(str(error)))

        label = "label=com.docker.compose.project=%s" % self.project
        inventory = {
            "container": ["docker", "ps", "-aq", "--filter", label],
            "network": ["docker", "network", "ls", "-q", "--filter", label],
            "volume": ["docker", "volume", "ls", "-q", "--filter", label],
        }
        remove = {
            "container": ["docker", "rm", "-f"],
            "network": ["docker", "network", "rm"],
            "volume": ["docker", "volume", "rm"],
        }
        leftovers: Dict[str, List[str]] = {}
        for kind, command in inventory.items():
            result = await process.run(command, timeout=60)
            if not result.ok:
                errors.append("%s inventory failed: %s" % (kind, result.output[:160]))
                continue
            leftovers[kind] = [line.strip() for line in result.stdout.splitlines() if line.strip()]
        for kind in ("container", "network", "volume"):
            names = leftovers.get(kind) or []
            if not names:
                continue
            result = await process.run(remove[kind] + names, timeout=120)
            if not result.ok:
                errors.append("leftover %ss: %s" % (kind, result.output[:200]))
        for kind, command in inventory.items():
            result = await process.run(command, timeout=60)
            if not result.ok or result.stdout.strip():
                errors.append("%s cleanup did not remove every project resource" % kind)

        shutil.rmtree(self.work, ignore_errors=True)
        if os.path.exists(self.work):
            errors.append("the work directory is still present")
        if errors:
            self.check("overlay: cleanup removed the resources of the run", False,
                       "; ".join(errors))

    async def read_ports(self) -> Dict[str, int]:
        """The ports of the host the services of the run are published on.

        The ports are the ones Docker assigned: the proof does not guess a
        port and does not fight for one with another run of the proof.
        """
        self.expected_ports = await self.resolved_ports(include_proof=True)
        bindings: Dict[str, Dict[str, Any]] = {}
        for entry in self.expected_ports:
            bindings[entry["service"]] = await self.published_binding(entry["service"],
                                                                        entry["target"])
        self.bindings = bindings
        self.ports = {service: binding.get("host_port", 0)
                      for service, binding in self.bindings.items()}
        return self.ports

    async def published_ports(self) -> List[Dict[str, Any]]:
        """The published ports of the merged committed deployment."""
        return await self.resolved_ports(include_proof=False)

    def running_on_loopback(self, services: Optional[List[str]] = None) -> bool:
        """The selected service ports are published on host loopback."""
        selected = ([self.bindings.get(service, {}) for service in services] if services
                    else list(self.bindings.values()))
        return bool(selected) and all(
            binding.get("host_ip") in ("127.0.0.1", "::1") and binding.get("host_port")
            for binding in selected)

    async def check_runtime_ports(self, label: str,
                                  services: Optional[List[str]] = None) -> bool:
        expected = [entry for entry in self.expected_ports
                    if services is None or entry["service"] in services]
        runtime, errors = await self.runtime_bindings(expected)
        matches, problems = self.bindings_match(expected, runtime)
        loopback = bool(runtime) and all(
            binding["host_ip"] in ("127.0.0.1", "::1") for binding in runtime)
        self.check("%s: every published service port was inspected" % label,
                   not errors, "; ".join(errors) or "%d bindings" % len(runtime))
        self.check("%s: every runtime published port is on loopback" % label,
                   loopback, "%s" % runtime)
        self.check("%s: runtime bindings match the resolved Compose configuration" % label,
                   matches, "; ".join(problems) or "%d bindings" % len(runtime))
        return not errors and loopback and matches

    async def run(self) -> bool:
        self.write_files()
        built = await docker.build_stub_image()
        if not built.ok:
            raise RuntimeError("the image of the upstream double is not built: %s"
                               % Proof.redact(built.output)[:300])
        await self.compose_run("build", "quota-controller")
        await self.start_project()
        ports = await self.read_ports()
        self.check("overlay: the run publishes the ports of the host",
                   all(ports.values()), "%s" % ports)
        if not all(ports.values()):
            return False
        self.check("overlay: Docker bound every published port to the loopback",
                   self.running_on_loopback(), "%s" % self.bindings)
        if not self.running_on_loopback():
            return False
        if not await self.check_runtime_ports("overlay"):
            return False

        controller = self.service_url("quota-controller")
        litellm = self.service_url("litellm")

        self.check("overlay: the controller becomes healthy",
                   await wait_for_url(self.http, controller + "/health"), controller + "/health")
        self.check("overlay: the gateway becomes healthy",
                   await wait_for_url(self.http, self.gateway_url() + "/health"),
                   self.gateway_url() + "/health")
        self.check("overlay: the baseline becomes healthy",
                   await wait_for_url(self.http, litellm + "/health/liveliness"),
                   litellm + "/health/liveliness")
        health = await self.wait_for_health("bifrost")
        self.check("overlay: the health check of the gateway is healthy",
                   health == "healthy", health)
        spool = await self.wait_for_spool()
        self.check("overlay: the spool of the usage events is healthy",
                   spool.get("healthy") is True, "healthy %r" % spool.get("healthy"))
        self.check("overlay: the spool of the usage events is empty",
                   spool.get("pending") == 0 and spool.get("dead_letter", 0) == 0,
                   "pending %r dead letter %r" % (spool.get("pending"), spool.get("dead_letter")))

        # The authentication is the boundary of the inference endpoint: a
        # caller without the virtual key is refused and reaches no provider.
        self.check("overlay: the authentication probe starts from an empty provider",
                   await self.reset_stub(), "reset")
        try:
            response = await self.http.post(
                self.gateway_url() + "/v1/chat/completions",
                json={"model": MODEL, "messages": [{"role": "user", "content": "ping"}]}, timeout=30)
            status = response.status_code
        except httpx.HTTPError:
            status = 0
        self.check("overlay: a caller without the virtual key is refused",
                   status == 401, "status %d" % status)
        calls = (await self.stub_state()).get("calls") or []
        self.check("overlay: the refused request calls no provider", len(calls) == 0,
                   "%d provider calls" % len(calls))

        network = await self.network_of("bifrost")
        status = await self.request_from_a_container(network) if network else 0
        self.check("overlay: a container of the network without the key is refused",
                   status == 401, "status %d" % status)
        calls = (await self.stub_state()).get("calls") or []
        self.check("overlay: the refused request of the container calls no provider",
                   len(calls) == 0, "%d provider calls" % len(calls))

        # The managed path: one decision, one dispatch, one usage event, and
        # a spool that drains afterwards.
        self.check("overlay: the managed request starts from an empty provider",
                   await self.reset_stub(), "reset")
        decision = await self.ask_decision("overlay-managed")
        self.check("overlay: the controller publishes a decision", bool(decision), decision)
        status, _ = await self.managed_request(decision, "overlay-managed")
        self.check("overlay: the managed request is served", status == 200, "status %d" % status)
        calls = (await self.stub_state()).get("calls") or []
        self.check("overlay: the managed request reached the provider once", len(calls) == 1,
                   "%d provider calls" % len(calls))
        # The provider instance of the request is the one the catalogue of
        # the deployment names for the model of the request: the request
        # does not reach a provider of its own.
        instance = calls[0].get("instance") if calls else ""
        self.check("overlay: the managed request reached the intended provider instance",
                   instance == "a", "instance %r" % instance)
        provider_identity = ((calls[0].get("quota_request_id"), calls[0].get("quota_attempt"))
                             if calls else ("", ""))
        self.check("overlay: the provider carries a request identity",
                   bool(provider_identity[0]) and provider_identity[1] == "1",
                   "provider %s" % (provider_identity,))
        rows = await self.usage_rows(decision)
        self.check("overlay: the usage event reaches the controller", rows.get("rows") == 1,
                   "%s" % rows)
        self.check("overlay: the usage event carries the attempt", rows.get("attempts") == ["1"],
                   "%s" % rows)
        self.check("overlay: the usage event carries the same request identity",
                   rows.get("requests") == [provider_identity[0]]
                   and rows.get("attempts") == [provider_identity[1]]
                   and bool(rows.get("attempt_ids")) and rows["attempt_ids"][0],
                   "%s of %s" % (rows, provider_identity))
        spool = await self.wait_for_spool()
        self.check("overlay: the spool drains after the managed request",
                   spool.get("healthy") is True and spool.get("pending") == 0,
                   "pending %r healthy %r" % (spool.get("pending"), spool.get("healthy")))

        # The published ports of the deployment itself are bound to the
        # loopback of the host. The proof reads them from the files of the
        # deployment: the run of the proof publishes its own ports
        # somewhere else, and the security of the deployment is a property
        # of the configuration, not of the run of the proof.
        try:
            published = await self.published_ports()
            publish_error = ""
        except Exception as error:  # noqa: BLE001 - the report records the failure
            published = []
            publish_error = "%s: %s" % (type(error).__name__, error)
        self.check("overlay: the deployment publishes its ports", bool(published),
                   "%s" % (published or publish_error))
        self.check("overlay: every published port of the deployment is bound to the loopback",
                   bool(published) and all(entry["host_ip"] in ("127.0.0.1", "::1")
                                           for entry in published),
                   "%s" % published)

        await self.rollback()
        return all(entry["ok"] for entry in self.checks)

    async def rollback(self) -> None:
        """The rollback: the gateway goes away and comes back.

        The events that the Controller did not accept stay on the volume, so
        the restart of the gateway has to deliver them. The proof makes one
        of them: the provider of the run is slow while the Controller is
        stopped, so the attempt is dispatched and its usage event cannot be
        delivered.
        """
        self.check("rollback: the provider starts from an empty state", await self.reset_stub(), "reset")
        self.check("rollback: the provider is made slow before the request",
                   await self.stub_behavior("timeout"), "timeout")
        decision = await self.ask_decision("overlay-undelivered")
        if not decision:
            self.check("rollback: the controller publishes a decision", False, "no decision")
            return

        outcome: Dict[str, Any] = {}
        finished = anyio.Event()

        async def send() -> None:
            try:
                status, _ = await self.managed_request(decision, "overlay-undelivered", timeout=90)
                outcome["status"] = status
            finally:
                finished.set()

        try:
            with anyio.move_on_after(180):
                async with anyio.create_task_group() as group:
                    group.start_soon(send)
                    # The Controller is stopped only after the provider call is an
                    # observed event. A started request is not a dispatch.
                    seen, calls = await self.wait_for_provider_call(timeout=60)
                    if not seen:
                        self.check("rollback: the dispatched request reached the provider", False,
                                   "no provider call within 60s")
                        return
                    provider_call = calls[0]
                    expected = (decision, provider_call.get("quota_request_id"),
                                str(provider_call.get("quota_attempt")))
                    self.check("rollback: the provider carries a request identity",
                               bool(expected[1]) and expected[2] == "1", "%s" % (expected,))

                    await self.compose_run("stop", "quota-controller", timeout=120)
                    with anyio.move_on_after(120):
                        await finished.wait()
                    hung = not finished.is_set()
                    self.check("rollback: the request worker finished before the state is read",
                               not hung, "%d worker(s) still running" % (1 if hung else 0))
                    if hung:
                        return
                    self.check("rollback: the dispatched request was served",
                               outcome.get("status") == 200, "status %r" % outcome.get("status"))
                    accepted_before_stop = [event for event in (await self.stub_state()).get("usage") or []
                                            if event.get("decision_id") == decision]
                    self.check("rollback: the stopped Controller accepted no usage event",
                               not accepted_before_stop, "%s" % accepted_before_stop)

                    events_seen, events = await wait_for(
                        lambda: self.volume_events_matching(expected), timeout=60)
                    self.check("rollback: the expected event is on the volume",
                               bool(events_seen) and len(events) == 1, "%s" % events)
                    if not events_seen or len(events) != 1:
                        return
                    expected_event = events[0]
                    self.check("rollback: the volume event carries the provider identity",
                               (expected_event.get("request_id"), str(expected_event.get("attempt")))
                               == (expected[1], expected[2]), "%s" % expected_event)
                    expected_event_identity = (
                        expected_event.get("file"), expected_event.get("decision_id"),
                        expected_event.get("request_id"), str(expected_event.get("attempt")),
                        expected_event.get("attempt_id"), expected_event.get("outcome"))

                    # The rollback: the gateway goes away. The Controller comes back
                    # and stays healthy, and the baseline answers again.
                    previous_spool_update = (await self.spool_state()).get("updated_at_unix")
                    if not isinstance(previous_spool_update, int):
                        self.check("rollback: the spool status before the stop has a timestamp", False,
                                   "%r" % previous_spool_update)
                        return
                    await self.compose_run("stop", "bifrost", timeout=120)
                    try:
                        await self.http.get(self.gateway_url() + "/health", timeout=10)
                        status = 200
                    except httpx.HTTPError:
                        status = 0
                    self.check("rollback: the gateway is gone after the stop", status == 0,
                               "status %d" % status)
                    await self.compose_run("up", "-d", "quota-controller", timeout=180)
                    await self.read_ports()
                    self.check("rollback: Docker republished the controller on loopback",
                               self.running_on_loopback(["quota-controller"]), "%s" % self.bindings)
                    await self.check_runtime_ports("rollback controller",
                                                   ["quota-controller", "litellm", "upstream"])
                    self.check("rollback: the controller answers after the stop",
                               await wait_for_url(self.http, self.service_url("quota-controller", "/health")),
                               "the health of the controller")
                    try:
                        response = await self.http.get(self.service_url("litellm", "/health/liveliness"),
                                                       timeout=30)
                        status = response.status_code
                    except httpx.HTTPError:
                        status = 0
                    self.check("rollback: the baseline answers after the stop", status == 200,
                               "status %d" % status)

                    baseline_decision = await self.ask_decision("overlay-rollback")
                    response = await self.http.post(
                        self.service_url("litellm", "/v1/chat/completions"),
                        json={"model": ALIAS,
                              "messages": [{"role": "user", "content": "ping"}],
                              "metadata": {"decision_id": baseline_decision,
                                           "session_id": "overlay-rollback"}},
                        headers={"authorization": "Bearer " + self.master_key}, timeout=60)
                    baseline = classify_baseline(response.status_code, response.content)
                    self.check("rollback: the baseline answers the request of the alias",
                               baseline in ("served", "refused_by_the_routing_contract"),
                               "%s (status %d)" % (baseline, response.status_code))

                    survived, after_stop = await wait_for(
                        lambda: self.volume_events_matching(expected), timeout=30)
                    self.check("rollback: exactly the expected event survives the stop",
                               bool(survived) and len(after_stop) == 1, "%s" % after_stop)
                    survived_identity = (
                        (after_stop[0].get("file"), after_stop[0].get("decision_id"),
                         after_stop[0].get("request_id"), str(after_stop[0].get("attempt")),
                         after_stop[0].get("attempt_id"), after_stop[0].get("outcome"))
                        if len(after_stop) == 1 else ())
                    self.check("rollback: the surviving event keeps its full identity",
                               survived_identity == expected_event_identity,
                               "%s of %s" % (survived_identity, expected_event_identity))

                    # The gateway comes back on the same volume and delivers exactly
                    # the event whose identity was observed on the volume.
                    await self.compose_run("up", "-d", "bifrost", timeout=180)
                    await self.read_ports()
                    self.check("rollback: Docker republished the gateway on loopback",
                               self.running_on_loopback(["bifrost", "quota-controller", "litellm"]),
                               "%s" % self.bindings)
                    await self.check_runtime_ports("rollback gateway")
                    self.check("rollback: the gateway starts again",
                               await wait_for_url(self.http, self.gateway_url() + "/health"),
                               "the health of the gateway")

                    async def recovered() -> Dict[str, Any]:
                        value = await self.usage_rows(decision)
                        if (value.get("requests") == [expected[1]]
                                and value.get("attempts") == [expected[2]]
                                and value.get("attempt_ids") == [expected_event.get("attempt_id")]):
                            return value
                        return {}

                    matched, rows = await wait_for(recovered, timeout=120, interval=1)
                    self.check("rollback: the recovered event is delivered exactly once",
                               bool(matched) and rows.get("rows") == 1, "%s" % rows)
                    removed, _ = await wait_for(self.volume_records_empty, timeout=60, interval=1)
                    self.check("rollback: the recovered spool event is removed", bool(removed),
                               "%s" % await self.volume_records())
                    spool = await self.wait_for_spool(after=previous_spool_update)
                    self.check("rollback: the spool drains after the recovery",
                               spool.get("healthy") is True and spool.get("pending") == 0,
                               "pending %r healthy %r" % (spool.get("pending"), spool.get("healthy")))
        finally:
            # Upstream behavior is restored on every path so a failed
            # rollback does not leave the double slow for the next check.
            await self.stub_behavior("ok")
            if not finished.is_set():
                with anyio.move_on_after(30):
                    await finished.wait()
                if not finished.is_set():
                    self.check("rollback: the request worker stopped during cleanup", False,
                               "1 worker(s) still running")

    async def volume_records_empty(self) -> bool:
        """Whether the volume of the gateway holds no record of the spool."""
        return not await self.volume_records()

    async def volume_events_matching(self, expected: Tuple[Any, Any, Any]) -> List[Dict[str, Any]]:
        """The events of the volume that carry the identity of the attempt."""
        events = await self.volume_events()
        return [event for event in events
                if (event.get("decision_id"), event.get("request_id"),
                    str(event.get("attempt"))) == expected]


def write_report(path: str, image: str, checks: List[Dict[str, Any]]) -> Dict[str, Any]:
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


async def run(proof: Proof) -> int:
    """The run of the proof and the report of it."""
    report: Dict[str, Any] = {}
    try:
        await proof.run()
    except Exception as error:  # noqa: BLE001 - the report records the failure
        proof.check("overlay: the proof ran to the end", False,
                    "%s: %s" % (type(error).__name__, error))
    finally:
        # The cleanup owns the resources of the run: it runs whatever the
        # run did, and it is not cancelled by the cancellation of the run.
        with anyio.CancelScope(shield=True):
            await proof.cleanup()
        report = write_report(proof.report_path, proof.image, proof.checks)
    print(json.dumps(report["summary"], indent=2, sort_keys=True))
    return 0 if all(entry["ok"] for entry in proof.checks) else 1


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", help="the image of the gateway, with its digest")
    parser.add_argument("--report", default="", help="where the report is written")
    args = parser.parse_args(argv)
    proof = Proof(args.image, args.report)

    async def execute() -> int:
        async with http_client.client() as http:
            proof.http = http
            async with stop_on_signals(signal.SIGTERM, signal.SIGINT):
                return await run(proof)

    try:
        return anyio.run(execute)
    except KeyboardInterrupt:
        return 130
    except asyncio.CancelledError:
        return 130


if __name__ == "__main__":
    sys.exit(main())
