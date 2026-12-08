#!/usr/bin/env python3
"""Comparison spike for the public LiteLLM Proxy extension points (#144).

The probe answers one question: does an extension point other than the
RoutingPlugin own the route-level choice better on the pinned image? It runs
the same behavioural fixtures against

* the control - the public RoutingPlugin of #137, and
* the alternative - the complexity router with a public custom classifier,

and records whether the third candidate (CustomRoutingStrategyBase) can be
configured through a public surface at all.

It writes a sanitized report and exits non-zero when an assertion fails.

It is deliberately outside the ordinary test discovery: it needs Docker and
the pinned image. Run it with "sh deploy/litellm-alt/run-alt.sh".
"""

from __future__ import annotations

import importlib.util
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

ALT_DIR = pathlib.Path(__file__).resolve().parent
REPO = ALT_DIR.parents[1]
REPORT = REPO / "docs" / "fixtures" / "litellm-alt" / "alt-report.json"
PARTIAL_REPORT = REPORT.with_name("alt-report-partial.json")
PLUGIN_DIR = ALT_DIR / "plugin"
SPIKE_PLUGIN_DIR = REPO / "deploy" / "litellm-spike" / "plugin"


def _load(name: str, path: pathlib.Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


FIT = _load("litellm_fit_probe", REPO / "deploy" / "litellm-fit" / "probe.py")
# The fit sanitizer rewrites the Go service URL; this spike has none.
FIT.GO = "http://go-service-unused"
# The sanitizer rewrites the proxy URL too. It must not be empty: an empty
# needle would be inserted between every character of the report.
FIT.PROXY = "http://proxy-service-unused"
# The #137 spike owns the pure policy and the snapshot format: the control and
# the alternative are judged by the same rules.
SPIKE = _load("litellm_spike_probe", REPO / "deploy" / "litellm-spike" / "probe.py")
IMAGE = FIT.IMAGE
DIGEST = FIT.DIGEST
MASTER_KEY = FIT.MASTER_KEY

A = "openai/alt-upstream-a"
B = "openai/alt-upstream-b"

# The two routes of the fixture set. The policy prefers B (the lower priority
# number), so every fixture can tell "the mechanism moved the request to the
# route the policy wants" from "the mechanism served the route it was given".
TIERS = {"SIMPLE": [A], "MEDIUM": [B]}

PLUGIN_ENV = {
    "ALT_STATE_FILE": "/alt-out/state.json",
    "ALT_AUDIT_FILE": "/alt-out/audit.jsonl",
    "ALT_TASK_CLASS": "routine",
    "ALT_TIERS": json.dumps(TIERS),
}


def deployment(priority: int = 10, status: str = "known", five: float = 100) -> dict:
    windows = {} if status == "unknown" else {"5h": five, "weekly": five}
    return {"enabled": True, "priority": priority,
            "task_classes": ["routine", "coding", "reasoning"],
            "health": "healthy", "quota": {"status": status, "windows": windows},
            "cooldown_until": None, "excluded_until": None}


def state(deployments: dict[str, dict], version: int = 1) -> dict:
    return SPIKE.state(version, deployments, max_age_seconds=600)


def all_eligible() -> dict:
    return {A: deployment(priority=10), B: deployment(priority=5)}


def preferred_exhausted() -> dict:
    return {A: deployment(priority=10), B: deployment(priority=5, five=0)}


def none_eligible() -> dict:
    return {A: deployment(priority=10, five=0), B: deployment(priority=5, five=0)}


def read_audit(path: pathlib.Path) -> list[dict]:
    if not path.exists():
        return []
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]


# Why the Proxy refused to start. The class is the finding: the message is
# the evidence for it.
STARTUP_CLASSES = (
    ("Invalid routing_strategy", "invalid_routing_strategy"),
    ("cannot pickle", "unpicklable_plugin"),
    ("ModuleNotFoundError", "module_not_found"),
    ("ImportError", "import_error"),
    ("ValidationError", "config_validation_error"),
    ("cannot be combined with tier_definitions", "tier_conflict"),
)


def classify_startup(log: str) -> str:
    """The class of a start fault, from the Proxy's own log."""
    for needle, name in STARTUP_CLASSES:
        if needle in log:
            return name
    return "startup_error"


def error_lines(log: str, limit: int = 4) -> list[str]:
    """The lines of the log that carry the fault, without the noise."""
    lines = [line.strip() for line in log.splitlines()
             if "Error" in line or "error" in line]
    return lines[:limit]


class Proxy:
    """The pinned image with the spike plugins mounted next to its config."""

    def __init__(self, name: str, cfg: str, out_dir: pathlib.Path,
                 env: dict[str, str] | None = None) -> None:
        self.name = f"{name}-{FIT.RUN_ID}"
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-alt-")
        self.path = pathlib.Path(self.dir.name) / "config.yaml"
        self.path.write_text(cfg, encoding="utf-8")
        self.out_dir = out_dir
        # The Proxy's own log: a start fault is evidence, so it is kept.
        self.log_path = out_dir / "proxy.log"
        # Every run gets the plugin environment; a scenario adds to it.
        self.env = {**PLUGIN_ENV, **(env or {})}
        self.proc: subprocess.Popen | None = None
        self.log_handle = None

    def __enter__(self) -> "Proxy":
        mounts = ["-v", f"{self.path}:/app/config.yaml:ro"]
        for plugin_file in sorted(PLUGIN_DIR.glob("*.py")):
            mounts += ["-v", f"{plugin_file}:/app/{plugin_file.name}:ro"]
        # The pure policy of #137 is mounted under its own name: both the
        # control and the alternative import it.
        mounts += ["-v", f"{SPIKE_PLUGIN_DIR}/spike_policy.py:/app/spike_policy.py:ro"]
        mounts += ["-v", f"{self.out_dir}:/alt-out:rw"]
        environment = ["-e", "LITELLM_MASTER_KEY=" + MASTER_KEY]
        for key, value in self.env.items():
            environment += ["-e", f"{key}={value}"]
        last_error: Exception | None = None
        for attempt in range(3):
            FIT.PROXY_PORT = FIT.free_port()
            FIT.PROXY = f"http://127.0.0.1:{FIT.PROXY_PORT}"
            if self.log_handle is not None:
                self.log_handle.close()
            self.log_handle = self.log_path.open("w", encoding="utf-8")
            self.proc = subprocess.Popen([
                "docker", "run", "--rm", "--name", self.name, "--network", "host",
                *environment, *mounts, IMAGE,
                "--config", "/app/config.yaml", "--port", str(FIT.PROXY_PORT),
            ], stdout=subprocess.DEVNULL, stderr=self.log_handle, text=True)
            try:
                FIT.wait_ready(self.proc)
            except Exception as exc:  # noqa: BLE001 - a start fault is evidence too
                last_error = exc
                self.stop()
                if attempt == 2:
                    self.cleanup()
                    raise
                continue
            return self
        raise RuntimeError("proxy did not start") from last_error

    def startup_log(self) -> str:
        """The Proxy's log, as far as it wrote it."""
        if self.log_handle is not None:
            self.log_handle.flush()
        if not self.log_path.exists():
            return ""
        return self.log_path.read_text(encoding="utf-8", errors="replace")

    def stop(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            subprocess.run(["docker", "stop", "-t", "2", self.name], check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if self.proc is not None:
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
        subprocess.run(["docker", "rm", "-f", self.name], check=False,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def __exit__(self, *args) -> None:
        self.cleanup()

    def cleanup(self) -> None:
        self.stop()
        if self.log_handle is not None:
            self.log_handle.close()
            self.log_handle = None
        self.dir.cleanup()


def route_models(shared: bool = False) -> list[dict]:
    """Two route groups; with shared=True a second deployment of routeB carries
    the same provider model, the identity collapse of #137."""
    models = [
        {"model_name": "alt/routeA", "litellm_params": {"model": A,
            "api_base": FIT.STUB + "/a/v1", "api_key": "sk-stub-provider-key"}},
        {"model_name": "alt/routeB", "litellm_params": {"model": B,
            "api_base": FIT.STUB + "/b/v1", "api_key": "sk-stub-provider-key"}},
    ]
    if shared:
        models.append({"model_name": "alt/routeB2", "litellm_params": {"model": B,
            "api_base": FIT.STUB + "/b/v1", "api_key": "sk-stub-provider-key"}})
    return models


def router_model(plugins: list[str] | None = None) -> dict:
    """The complexity router deployment: the route-level mechanism."""
    return {"model_name": "alt/router", "litellm_params": {
        "model": "auto_router/complexity_router",
        "complexity_router_config": {
            "tiers": {"SIMPLE": [A], "MEDIUM": [B]},
            "classifier_type": "custom",
            "classifier_plugin": "alt_classifier.classifier",
            "plugins": plugins or ["alt_policy_plugin.plugin"],
        },
    }}


def control_config(models: list[dict] | None = None) -> str:
    return FIT.config(models or route_models(), router={
        "plugins": ["alt_policy_plugin.plugin"],
        "num_retries": 0,
        "disable_cooldowns": True,
    })


def alternative_config(models: list[dict] | None = None,
                       plugins: list[str] | None = None) -> str:
    return FIT.config((models or route_models()) + [router_model(plugins)], router={
        "num_retries": 0,
        "disable_cooldowns": True,
    })


def post_path(path: str, body: dict, timeout: float = 20) -> dict:
    req = urllib.request.Request(
        FIT.PROXY + path, data=json.dumps(body).encode(), method="POST",
        headers={"Authorization": "Bearer " + MASTER_KEY, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
            try:
                decoded = json.loads(raw)
            except ValueError:
                decoded = {"non_json": raw.decode("utf-8", "replace")[:300]}
            return {"status": resp.status, "body": decoded}
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        try:
            decoded = json.loads(raw)
        except ValueError:
            decoded = {"non_json": raw.decode("utf-8", "replace")[:300]}
        return {"status": exc.code, "body": decoded}
    except Exception as exc:  # noqa: BLE001 - a connection fault is evidence too
        return {"status": 0, "error": type(exc).__name__, "message": str(exc)[:200]}


def lanes(before: int) -> list[str]:
    return [call["lane"] for call in FIT.STATE.snapshot()["calls"][before:]]


def call_count() -> int:
    return FIT.call_count_before()


class Session:
    """One proxy run: the fixtures share it, the snapshot changes between them."""

    def __init__(self, name: str, cfg: str, env: dict[str, str] | None = None) -> None:
        self.dir = tempfile.TemporaryDirectory(prefix="litellm-alt-out-")
        self.out_dir = pathlib.Path(self.dir.name)
        self.state_path = self.out_dir / "state.json"
        self.audit_path = self.out_dir / "audit.jsonl"
        self.publish(all_eligible())
        self.proxy = Proxy(name, cfg, self.out_dir, env)

    def publish(self, deployments: dict[str, dict], version: int = 1) -> None:
        tmp = self.state_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(state(deployments, version)), encoding="utf-8")
        os.replace(tmp, self.state_path)

    def clear_audit(self) -> None:
        self.audit_path.write_text("", encoding="utf-8")

    def audit(self) -> list[dict]:
        return read_audit(self.audit_path)

    def __enter__(self) -> "Session":
        self.proxy.__enter__()
        return self

    def __exit__(self, *args) -> None:
        self.proxy.__exit__()
        self.dir.cleanup()


def decide(session: Session, request: dict, label: str) -> dict:
    """One request, with the decision records it produced."""
    session.clear_audit()
    before = call_count()
    result = post_path("/v1/chat/completions", request)
    records = session.audit()
    body = result.get("body")
    message = ""
    if isinstance(body, dict) and isinstance(body.get("error"), dict):
        message = str(body["error"].get("message", ""))[:200]
    return {"label": label, "status": result.get("status"),
            "upstream_calls": lanes(before), "decisions": records, "error": message}


def fixture_set(session: Session, address) -> dict:
    """The behavioural fixtures, in the order they run.

    address maps a fixture to the model the request names. The control names
    the route group it wants (the route-level choice is not its job), the
    alternative names the router group (the route-level choice is its job).
    """
    results: dict = {}

    # 1. The route-level choice: the policy prefers routeB.
    session.publish(all_eligible())
    results["route_choice"] = decide(session, {
        "model": address["route_choice"],
        "messages": [{"role": "user", "content": "ping"}],
        "metadata": {"session_id": "s1", "task_class": "routine"}},
        "the policy prefers routeB")

    # 2. The preferred route is exhausted: the request must not reach it.
    session.publish(preferred_exhausted(), version=2)
    results["hard_constraint"] = decide(session, {
        "model": address["constraint"],
        "messages": [{"role": "user", "content": "ping"}],
        "metadata": {"session_id": "s1", "task_class": "routine"}},
        "routeB is exhausted")

    # 3. No route is eligible: the request must fail closed.
    session.publish(none_eligible(), version=3)
    results["no_eligible"] = decide(session, {
        "model": address["constraint"],
        "messages": [{"role": "user", "content": "ping"}],
        "metadata": {"session_id": "s1", "task_class": "routine"}},
        "every route is exhausted")

    # 4. The request names a deployment instead of a route group.
    session.publish(all_eligible(), version=4)
    results["deployment_bypass"] = decide(session, {
        "model": B,
        "messages": [{"role": "user", "content": "ping"}]},
        "the request names a deployment")

    # 5. The request names a route group of its own: the bypass of the
    #    route-level mechanism.
    results["group_bypass"] = decide(session, {
        "model": address["group_bypass"],
        "messages": [{"role": "user", "content": "ping"}]},
        "the request names a route group directly")

    # 6. The provider of the chosen route fails: one call, no other route.
    session.publish(all_eligible(), version=5)
    FIT.control(a="ok", b="down503")
    results["provider_failure"] = decide(session, {
        "model": address["constraint"],
        "messages": [{"role": "user", "content": "ping"}]},
        "the provider answers 503")
    FIT.control(a="ok", b="ok")

    # 7. A streaming request with tools: the payload is not rewritten.
    before = call_count()
    session.clear_audit()
    FIT.control(a="ok", b="stream_tool_partial")
    body = {"model": address["constraint"], "stream": True,
            "messages": [{"role": "user", "content": "ping"}],
            "tools": [{"type": "function", "function": {"name": "write_file",
                        "parameters": {"type": "object", "properties": {}}}}]}
    streamed = FIT.post(body, stream=True)
    FIT.control(a="ok", b="ok")
    calls = FIT.STATE.snapshot()["calls"][before:]
    results["streaming_tools"] = {
        "label": "a streaming request with tools",
        "status": streamed.get("status"),
        "upstream_calls": [call["lane"] for call in calls],
        "tool_payload_seen": bool(calls and calls[0]["body"].get("tools")),
        "messages_seen": calls[0]["body"].get("messages") if calls else None,
    }

    return results


def run_control(report: dict) -> None:
    """The control: the public RoutingPlugin of #137."""
    results: dict = {}
    with Session("litellm-alt-control", control_config()) as session:
        results = fixture_set(session, {"route_choice": "alt/routeA",
                                       "constraint": "alt/routeB",
                                       "group_bypass": "alt/routeB"})
    report["control"] = {
        "mechanism": "RoutingPlugin (litellm.types.router.RoutingPlugin)",
        "configuration": "router_settings.plugins: [alt_policy_plugin.plugin]",
        "fixtures": results,
    }
    # The control decides inside the group the caller named: it cannot move
    # the request to the route the policy prefers.
    if results["route_choice"]["upstream_calls"] != ["a"]:
        raise AssertionError(f"the control did not serve the group it was given: {results['route_choice']}")
    # An exhausted route fails closed: no upstream call at all.
    for fixture in ("hard_constraint", "no_eligible"):
        if results[fixture]["upstream_calls"]:
            raise AssertionError(f"the control called the provider on {fixture}: {results[fixture]}")
        if results[fixture]["status"] == 200:
            raise AssertionError(f"the control served {fixture}: {results[fixture]}")
    # The default guardrail refuses a request it cannot filter.
    if results["deployment_bypass"]["status"] != 500:
        raise AssertionError(f"the control served the deployment-name request: {results['deployment_bypass']}")
    if results["deployment_bypass"]["upstream_calls"]:
        raise AssertionError(f"the control called the provider on the deployment-name request: {results['deployment_bypass']}")
    # A request that names a group is decided inside that group: the plugin
    # ran, and the group was served.
    if not results["group_bypass"]["decisions"]:
        raise AssertionError(f"the control did not decide inside the named group: {results['group_bypass']}")
    if results["group_bypass"]["upstream_calls"] != ["b"]:
        raise AssertionError(f"the control did not serve the named group: {results['group_bypass']}")
    # No replay: the provider fails once and the client sees the failure.
    if len(results["provider_failure"]["upstream_calls"]) != 1:
        raise AssertionError(f"the control replayed the request: {results['provider_failure']}")


def run_alternative(report: dict) -> None:
    """The alternative: the complexity router with a custom classifier."""
    results: dict = {}
    with Session("litellm-alt-alternative", alternative_config()) as session:
        results = fixture_set(session, {"route_choice": "alt/router",
                                       "constraint": "alt/router",
                                       "group_bypass": "alt/routeB"})
    report["alternative"] = {
        "mechanism": "complexity router (auto_router/complexity_router) with a custom ClassifierPlugin",
        "configuration": (
            "model_list deployment litellm_params.model: auto_router/complexity_router, "
            "complexity_router_config: {tiers, classifier_type: custom, "
            "classifier_plugin: alt_classifier.classifier, plugins: [alt_policy_plugin.plugin]}"),
        "fixtures": results,
    }
    # The route-level choice: the policy decides the route, not the caller.
    if results["route_choice"]["upstream_calls"] != ["b"]:
        raise AssertionError(f"the alternative did not make the route-level choice: {results['route_choice']}")
    # The exhausted route is skipped for an eligible one, never called.
    if results["hard_constraint"]["upstream_calls"] == ["b"]:
        raise AssertionError(f"the alternative called the exhausted route: {results['hard_constraint']}")
    # No route is eligible: the request fails closed, no upstream call.
    if results["no_eligible"]["upstream_calls"]:
        raise AssertionError(f"the alternative called the provider without an eligible route: {results['no_eligible']}")
    if results["no_eligible"]["status"] == 200:
        raise AssertionError(f"the alternative served a request without an eligible route: {results['no_eligible']}")
    # No replay: the provider fails once and no other route is tried.
    if len(results["provider_failure"]["upstream_calls"]) != 1:
        raise AssertionError(f"the alternative replayed the request: {results['provider_failure']}")
    # The bypass paths: the request is served and the policy never ran.
    for fixture in ("deployment_bypass", "group_bypass"):
        result = results[fixture]
        if result["status"] != 200:
            raise AssertionError(f"the alternative refused {fixture}: {result}")
        if result["upstream_calls"] != ["b"]:
            raise AssertionError(f"the alternative served another route on {fixture}: {result}")
        if result["decisions"]:
            raise AssertionError(f"the alternative decided on {fixture}: {result}")


def run_classifier_failure(report: dict) -> None:
    """The classifier fails: where does the request go?"""
    env = dict(PLUGIN_ENV)
    env["ALT_CLASSIFIER_FAIL"] = "raise"
    with Session("litellm-alt-classifier-failure", alternative_config(), env) as session:
        # Every route is eligible, so the fallback tier can serve the request.
        session.publish(all_eligible())
        failed = decide(session, {"model": "alt/router",
                                 "messages": [{"role": "user", "content": "ping"}]},
                        "the classifier raises")
        # The fallback tier is exhausted: the fallback cannot serve either.
        session.publish({A: deployment(priority=10, five=0), B: deployment(priority=5)}, version=2)
        closed = decide(session, {"model": "alt/router",
                                 "messages": [{"role": "user", "content": "ping"}]},
                        "the classifier raises and the fallback tier is exhausted")
    report["classifier_failure"] = {"failed": failed, "closed": closed}
    # The fallback: the classifier chose nothing and the request was served
    # anyway, by the built-in fallback tier.
    classified = [record for record in failed["decisions"]
                  if record["kind"] == "classify"]
    if not classified or classified[0]["selected"] is not None:
        raise AssertionError(f"the classifier did not fail: {failed}")
    if failed["status"] != 200 or not failed["upstream_calls"]:
        raise AssertionError(f"the classifier failure was not served: {failed}")
    # With the fallback tier exhausted the request fails closed: no upstream
    # call at all.
    if closed["status"] == 200 or closed["upstream_calls"]:
        raise AssertionError(f"the classifier failure served without an eligible route: {closed}")


def run_endpoint_coverage(report: dict) -> None:
    """Which request paths reach the decision of each mechanism."""
    endpoints = [
        ("POST /v1/chat/completions", "/v1/chat/completions",
         {"messages": [{"role": "user", "content": "ping"}]}),
        ("POST /v1/completions", "/v1/completions",
         {"prompt": "ping"}),
        ("POST /v1/embeddings", "/v1/embeddings",
         {"input": "ping"}),
        ("POST /v1/messages", "/v1/messages",
         {"max_tokens": 16, "messages": [{"role": "user", "content": "ping"}]}),
        ("POST /v1/responses", "/v1/responses",
         {"input": "ping"}),
        ("POST /v1/rerank", "/v1/rerank",
         {"query": "q", "documents": ["d"]}),
    ]
    coverage: dict = {}
    for label, model, config, session_name in (
            ("control", "alt/routeA", control_config, "litellm-alt-cov-control"),
            ("alternative", "alt/router", alternative_config, "litellm-alt-cov-alt")):
        with Session(session_name, config()) as session:
            session.publish(all_eligible())
            per_path: dict = {}
            for name, path, body in endpoints:
                payload = dict(body)
                payload["model"] = model
                session.clear_audit()
                result = post_path(path, payload)
                records = session.audit()
                per_path[name] = {"status": result.get("status"),
                                  "decision_taken": bool(records),
                                  "kinds": sorted({record["kind"] for record in records})}
            coverage[label] = per_path
    report["endpoint_coverage"] = coverage


def run_shared_identity(report: dict) -> None:
    """Two deployments of one route that share the provider model.

    The state names provider models, so the two deployments of routeB have one
    identity. Excluding it takes out both of them: the control loses the whole
    route, the alternative still has routeA to fall back to.
    """
    shared_models = route_models(shared=True)
    exhausted = {A: deployment(priority=10), B: deployment(priority=5, five=0)}
    findings: dict = {}
    with Session("litellm-alt-shared-control", control_config(shared_models)) as session:
        session.publish(exhausted)
        control = decide(session, {"model": "alt/routeB",
                                 "messages": [{"role": "user", "content": "ping"}]},
                        "the shared provider model of routeB is exhausted")
    alt_models = shared_models + [router_model()]
    with Session("litellm-alt-shared-alternative", alternative_config(alt_models)) as session:
        session.publish(exhausted)
        alternative = decide(session, {"model": "alt/router",
                                      "messages": [{"role": "user", "content": "ping"}]},
                            "the shared provider model of routeB is exhausted")
    findings["control"] = control
    findings["alternative"] = alternative
    report["shared_identity"] = findings
    # The control: one identity for the two deployments of the route, and the
    # excluded identity takes out both of them.
    plugin_records = [record for record in control["decisions"]
                      if record["kind"] == "plugin"]
    candidates = plugin_records[0]["candidates"] if plugin_records else []
    if candidates != [B]:
        raise AssertionError(f"the control did not collapse the two deployments: {control}")
    if control["upstream_calls"]:
        raise AssertionError(f"the control served the exhausted identity: {control}")
    # The alternative: the candidates are provider models, the deployment ids
    # of the model list are never visible.
    classified = [record for record in alternative["decisions"]
                  if record["kind"] == "classify"]
    alt_candidates = classified[0]["candidates"] if classified else []
    if sorted(alt_candidates) != sorted([A, B]):
        raise AssertionError(f"the alternative saw other candidates: {alternative}")
    if any("routeB2" in candidate for candidate in alt_candidates):
        raise AssertionError(f"the alternative saw a deployment id: {alternative}")


def run_custom_strategy(report: dict) -> None:
    """Can a custom routing strategy be configured through a public surface?"""
    strategy = {"model_name": "alt/strategy", "litellm_params": {
        "model": A, "api_base": FIT.STUB + "/a/v1", "api_key": "sk-stub-provider-key"}}
    cfg = FIT.config(route_models() + [strategy], router={
        "routing_strategy": "alt_strategy.AltStrategy", "num_retries": 0,
        "disable_cooldowns": True})
    result: dict = {"configuration": "router_settings.routing_strategy: alt_strategy.AltStrategy"}
    session = Session("litellm-alt-strategy", cfg)
    try:
        with session:
            session.publish(all_eligible())
            served = decide(session, {"model": "alt/routeA",
                                     "messages": [{"role": "user", "content": "ping"}]},
                            "the strategy that was configured")
        result["proxy_started"] = True
        result["served"] = served
    except Exception as exc:  # noqa: BLE001 - a refusal is the finding
        result["proxy_started"] = False
        result["error"] = f"{type(exc).__name__}: {exc}"[:300]
        log = session.proxy.startup_log()
        result["startup_class"] = classify_startup(log)
        result["startup_errors"] = error_lines(log)
    # The public source of the pinned image: the router's own init arguments
    # and the strategy names it accepts.
    result["public_surface"] = {
        "strategy_base": "litellm.types.router.CustomRoutingStrategyBase",
        "init_arguments": "litellm.router_api.ROUTER_INIT_ARGS (routing_strategy is a string)",
        "strategy_names": ("simple-shuffle, lar1, least-busy, latency-based-routing, "
                           "cost-based-routing, usage-based-routing-v2, usage-based-routing, "
                           "provider-budget-routing"),
        "installation": ("Router.set_custom_routing_strategy()/register_plugin() - a Python call, "
                         "not a config.yaml key the proxy reads"),
    }
    report["custom_strategy"] = result


STATEFUL_PLUGIN = '''"""A plugin that holds a lock: it cannot survive a copy of the config."""
import threading

from litellm.types.router import RoutingContext


class StatefulPlugin:
    def __init__(self) -> None:
        self.lock = threading.Lock()

    async def run(self, context: RoutingContext) -> RoutingContext:
        with self.lock:
            return context


plugin = StatefulPlugin()
'''


def run_stateful_plugin(report: dict) -> None:
    """Can a stateful plugin live inside the complexity router?

    The deployment is copied when it is loaded, so a plugin that holds
    process-wide state (a lease, a lock) cannot be installed there.
    """
    with tempfile.TemporaryDirectory(prefix="litellm-alt-stateful-") as work_dir:
        work = pathlib.Path(work_dir)
        plugin_file = work / "stateful_plugin.py"
        plugin_file.write_text(STATEFUL_PLUGIN, encoding="utf-8")
        cfg_file = work / "config.yaml"
        cfg_file.write_text(alternative_config(plugins=["stateful_plugin.plugin"]),
                            encoding="utf-8")
        environment = ["-e", "LITELLM_MASTER_KEY=" + MASTER_KEY]
        for key, value in PLUGIN_ENV.items():
            environment += ["-e", f"{key}={value}"]
        name = f"litellm-alt-stateful-{FIT.RUN_ID}"
        try:
            proc = subprocess.run([
                "docker", "run", "--rm", "--name", name,
                "--network", "host", *environment,
                "-v", f"{cfg_file}:/app/config.yaml:ro",
                "-v", f"{plugin_file}:/app/stateful_plugin.py:ro",
                "-v", f"{PLUGIN_DIR / 'alt_classifier.py'}:/app/alt_classifier.py:ro",
                "-v", f"{SPIKE_PLUGIN_DIR / 'spike_policy.py'}:/app/spike_policy.py:ro",
                IMAGE, "--config", "/app/config.yaml", "--port", str(FIT.free_port()),
            ], capture_output=True, text=True, timeout=180)
        except subprocess.TimeoutExpired:
            subprocess.run(["docker", "rm", "-f", name], check=False,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            raise AssertionError("the stateful plugin run did not finish in time")
    stderr = proc.stderr or ""
    report["stateful_plugin"] = {
        "configuration": "the complexity router with a plugin that holds a lock",
        "proxy_started": proc.returncode == 0,
        "exit_code": proc.returncode,
        "startup_class": classify_startup(stderr),
        "startup_errors": error_lines(stderr),
    }
    if proc.returncode == 0:
        raise AssertionError("the complexity router accepted a stateful plugin")


def main() -> int:
    only = {name for name in (os.environ.get("ALT_ONLY") or "").split(",") if name}
    scenarios = [
        ("control", run_control),
        ("alternative", run_alternative),
        ("classifier_failure", run_classifier_failure),
        ("endpoint_coverage", run_endpoint_coverage),
        ("shared_identity", run_shared_identity),
        ("custom_strategy", run_custom_strategy),
        ("stateful_plugin", run_stateful_plugin),
    ]
    server, thread = FIT.start_stub()
    report = {
        "issue": "gazon1/quota-router#144",
        "image": IMAGE,
        "digest": DIGEST,
        "litellm_version": "1.110.0",
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "disclaimer": ("Test-only configs; no production config, credential or runtime dependency "
                       "was changed."),
        "baseline": {
            "control_evidence": "docs/fixtures/litellm-spike/spike-report.json",
            "adr": "docs/litellm-inprocess-routing-adr.md",
        },
    }
    try:
        for name, scenario in scenarios:
            if only and name not in only:
                continue
            scenario(report)
        report["status"] = "PARTIAL" if only else "PASS"
        if only:
            report["scenarios_run"] = sorted(only)
    except Exception as exc:  # noqa: BLE001 - the report records the failure
        report["status"] = "FAIL"
        report["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        report["finished_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        path = PARTIAL_REPORT if only else REPORT
        report["partial_run"] = bool(only)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(FIT.stable(report), indent=2, sort_keys=True) + "\n",
                        encoding="utf-8")
        print(f"wrote {path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
