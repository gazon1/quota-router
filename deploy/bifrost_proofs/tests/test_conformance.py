"""The contract of the conformance proof of the providers of the catalogue.

The proof is an integration proof: it runs the gateway image of the
deployment against the double of the provider. The tests of this module are
the tests of the parts of the proof that decide what it measures - the pairs
of the catalogue, the identity of the upstream of every instance, the verdict
of the cleanup and the contract of the comparison of the report - so a proof
that measures the wrong thing fails here before it runs.
"""
import json
import os
import sys

import anyio
import pytest

from conftest import Server, load_module

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CONFORMANCE = os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")
COMPARE = os.path.join(DEPLOY, "bifrost-spike", "compare-report.py")

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio


@pytest.fixture(scope="module")
def conformance():
    """The conformance proof of the catalogue, loaded from the file of the tree."""
    return load_module("bifrost_conformance", CONFORMANCE)


@pytest.fixture(scope="module")
def compare():
    """The comparison of a report with the committed fixture."""
    return load_module("bifrost_compare_report", COMPARE)


def provider(models, key="env.ACCOUNT_KEY_A", allowed=None):
    """A provider instance of a catalogue, as the projection writes it."""
    return {
        "keys": [{"name": "account-a", "value": key, "models": list(models), "weight": 1.0}],
        "network_config": {"base_url": "https://example.invalid", "max_retries": 0},
        "custom_provider_config": {
            "base_provider_type": "openai",
            "allowed_requests": allowed if allowed is not None else {
                "chat_completion": True, "chat_completion_stream": True,
                "responses": True, "responses_stream": True,
            },
        },
    }


def catalogue(path, providers):
    """Write a catalogue and return its path."""
    document = {
        "plugins": [{"name": "quota-decision", "enabled": True, "config": {}}],
        "providers": providers,
    }
    path.write_text(json.dumps(document))
    return str(path)


# The verdict of the run.


async def test_a_cleanup_that_fails_fails_the_run(conformance, tmp_path):
    """The verdict of the run is the verdict of the cleanup.

    The run of the proof succeeds and the cleanup of the run fails: the run
    is a failed run, because it leaves a container or a network behind.
    """
    proof = conformance.Proof("image", str(tmp_path / "report.json"))

    async def run():
        proof.check("the proof runs to the end", True)
        return True

    async def cleanup():
        proof.check("conformance: the run leaves nothing behind", False,
                    "the container is left behind")

    proof.run = run
    proof.cleanup = cleanup
    assert await conformance.run(proof) is False
    report = proof.write_report()
    assert report["status"] == "failed"
    assert report["summary"]["status"] == "failed"
    assert report["failed"]


async def test_a_run_that_ends_and_a_cleanup_that_ends_passes(conformance, tmp_path):
    proof = conformance.Proof("image", str(tmp_path / "report.json"))

    async def run():
        proof.check("the proof runs to the end", True)
        return True

    proof.run = run
    assert await conformance.run(proof) is True
    report = proof.write_report()
    assert report["status"] == "passed"
    assert report["summary"]["status"] == "passed"
    assert report["failed"] == []
    assert report["summary"]["checks"]["conformance: the run leaves nothing behind"] is True


def test_the_exit_code_of_a_failed_run_is_not_zero(conformance, tmp_path, monkeypatch):
    """The exit code of the proof and the report of the proof agree."""

    class Broken(conformance.Proof):
        async def run(self):
            raise RuntimeError("the gateway did not start")

    monkeypatch.setattr(conformance, "Proof", Broken)
    report = str(tmp_path / "report.json")
    monkeypatch.setattr(sys, "argv", ["conformance.py", "image", "--report", report])
    assert conformance.main() == 1
    with open(report) as handle:
        document = json.load(handle)
    assert document["status"] == "failed"
    assert document["summary"]["status"] == "failed"
    assert document["failed"]


def test_the_exit_code_of_a_passed_run_is_zero(conformance, tmp_path, monkeypatch):

    class Passed(conformance.Proof):
        async def run(self):
            self.check("the proof runs to the end", True)
            return True

    monkeypatch.setattr(conformance, "Proof", Passed)
    report = str(tmp_path / "report.json")
    monkeypatch.setattr(sys, "argv", ["conformance.py", "image", "--report", report])
    assert conformance.main() == 0
    with open(report) as handle:
        document = json.load(handle)
    assert document["status"] == "passed"
    assert document["summary"]["status"] == "passed"


# The pairs of the catalogue.


def test_every_model_of_an_instance_is_proved_on_its_own(conformance, tmp_path):
    """A second model of an instance is a pair of its own."""
    path = catalogue(tmp_path / "config.json", {
        "commandcode-account-a": provider(["model-one", "model-two"]),
        "minimax-account-a": provider(["model-three"], key="env.ACCOUNT_KEY_B"),
    })
    proof = conformance.Proof("image", str(tmp_path / "report.json"), path)
    proof.config()
    pairs = [(target["instance"], target["model"]) for target in proof.targets]
    assert pairs == [
        ("commandcode-account-a", "model-one"),
        ("commandcode-account-a", "model-two"),
        ("minimax-account-a", "model-three"),
    ]
    # Every pair has its own label: the verdict of one pair is never the
    # verdict of another pair.
    labels = ["%s/%s" % (target["instance"], target["model"]) for target in proof.targets]
    assert len(set(labels)) == 3


def test_three_instances_have_three_upstream_identities(conformance, tmp_path):
    """Every instance of the catalogue has its own double and its own key."""
    path = catalogue(tmp_path / "config.json", {
        "commandcode-account-a": provider(["model"], key="env.ACCOUNT_KEY_A"),
        "commandcode-account-b": provider(["model"], key="env.ACCOUNT_KEY_B"),
        "minimax-account-a": provider(["model"], key="env.ACCOUNT_KEY_C"),
    })
    proof = conformance.Proof("image", str(tmp_path / "report.json"), path)
    document = proof.config()
    paths = [instance["path"] for instance in proof.instances]
    credentials = [instance["credential"] for instance in proof.instances]
    assert len(set(paths)) == 3
    assert len(set(credentials)) == 3
    # The base url of an instance is the path of its own double, and the two
    # instances of the same provider are two doubles.
    base_urls = [document["providers"][name]["network_config"]["base_url"]
                 for name in sorted(document["providers"])]
    assert len(set(base_urls)) == 3
    for instance, base_url in zip(proof.instances, base_urls):
        assert base_url.endswith("/" + instance["path"])
    # The managed instances are the instances of the catalogue, one by one.
    assert document["plugins"][0]["config"]["provider_instances"] == [
        "commandcode-account-a", "commandcode-account-b", "minimax-account-a"]


def test_two_instances_of_the_same_provider_have_their_own_credential(conformance, tmp_path):
    path = catalogue(tmp_path / "config.json", {
        "commandcode-account-a": provider(["model"], key="env.ACCOUNT_KEY_A"),
        "commandcode-account-b": provider(["model"], key="env.ACCOUNT_KEY_B"),
    })
    proof = conformance.Proof("image", str(tmp_path / "report.json"), path)
    proof.config()
    first, second = proof.instances
    assert first["name"] != second["name"]
    assert first["path"] != second["path"]
    assert first["credential"] != second["credential"]
    assert first["key_env"] != second["key_env"]


def test_an_instance_without_a_model_is_not_a_pair(conformance, tmp_path):
    path = catalogue(tmp_path / "config.json", {
        "commandcode-account-a": provider(["model"]),
        "minimax-account-a": provider([]),
    })
    proof = conformance.Proof("image", str(tmp_path / "report.json"), path)
    proof.config()
    assert [target["model"] for target in proof.targets] == ["model"]
    assert proof.instances[1]["models"] == []


def test_an_instance_with_two_keys_is_rejected(conformance, tmp_path):
    path = catalogue(tmp_path / "config.json", {
        "commandcode-account-a": provider(["model"]),
        "minimax-account-a": provider([]),
    })
    with open(path) as handle:
        document = json.load(handle)
    document["providers"]["minimax-account-a"]["keys"].append(
        {"name": "extra", "value": "env.ACCOUNT_KEY_B", "models": ["extra-model"], "weight": 1.0})
    with open(path, "w") as handle:
        json.dump(document, handle)

    proof = conformance.Proof("image", str(tmp_path / "report.json"), path)
    proof.config()
    checks = {check["check"]: check for check in proof.checks}
    assert checks["minimax-account-a: the instance has exactly one key"]["ok"] is False
    assert proof.instances[1]["models"] == []
    assert all(target["instance"] != "minimax-account-a" for target in proof.targets)


def test_check_attempt_accounting_accepts_one_matching_attempt(conformance):
    proof = conformance.Proof("image", None)
    state = {
        "calls": [{"quota_request_id": "req-1", "quota_attempt": 1}],
        "usage": [{
            "request_id": "req-1",
            "attempt": 1,
            "decision_id": "dec-1",
            "provider": "instance",
            "model": "model",
        }],
        "admits": [{"id": "dec-1", "request_id": "req-1", "attempt_number": 1}],
    }

    proof.check_attempt_accounting(state, "label", "dec-1", {"name": "instance"}, "model")

    checks = {check["check"]: check for check in proof.checks}
    assert checks["label: the attempt has one provider call"]["ok"] is True
    assert checks["label: the attempt has one usage event"]["ok"] is True
    assert checks["label: the attempt has one admission"]["ok"] is True
    assert checks["label: the attempt identities agree"]["ok"] is True


def test_check_attempt_accounting_rejects_a_mismatched_identity(conformance):
    proof = conformance.Proof("image", None)
    state = {
        "calls": [{"quota_request_id": "req-1", "quota_attempt": 1}],
        "usage": [{
            "request_id": "req-2",
            "attempt": 1,
            "decision_id": "dec-1",
            "provider": "instance",
            "model": "model",
        }],
        "admits": [{"id": "dec-1", "request_id": "req-1", "attempt_number": 1}],
    }

    proof.check_attempt_accounting(state, "label", "dec-1", {"name": "instance"}, "model")

    checks = {check["check"]: check for check in proof.checks}
    assert checks["label: the attempt identities agree"]["ok"] is False


def test_check_attempt_accounting_ignores_another_decision(conformance):
    proof = conformance.Proof("image", None)
    state = {
        "calls": [{"quota_request_id": "req-1", "quota_attempt": 1}],
        "usage": [
            {
                "request_id": "req-1",
                "attempt": 1,
                "decision_id": "dec-1",
                "provider": "instance",
                "model": "model",
            },
            {
                "request_id": "req-old",
                "attempt": 1,
                "decision_id": "dec-old",
                "provider": "instance",
                "model": "model",
            },
        ],
        "admits": [
            {"id": "dec-1", "request_id": "req-1", "attempt_number": 1},
            {"id": "dec-old", "request_id": "req-old", "attempt_number": 1},
        ],
    }

    proof.check_attempt_accounting(state, "label", "dec-1", {"name": "instance"}, "model")

    checks = {check["check"]: check for check in proof.checks}
    assert checks["label: the attempt has one usage event"]["ok"] is True
    assert checks["label: the attempt has one admission"]["ok"] is True
    assert checks["label: the attempt identities agree"]["ok"] is True


# The double of the providers.


async def test_the_double_serves_every_instance_of_the_run(stub_module, client, monkeypatch):
    """The double is not bound to two providers."""
    monkeypatch.setenv("STUB_INSTANCES", "u0,u1,u2")
    app = stub_module.create_app()
    server = Server(app)
    async with anyio.create_task_group() as group:
        group.start_soon(server.serve)
        await server.wait_ready()
        try:
            for name in ("u0", "u1", "u2"):
                response = await client.post(server.url + "/%s/v1/chat/completions" % name,
                                             json={"model": "model"})
                assert response.status_code == 200
            state = (await client.get(server.url + "/state")).json()
            assert [call["instance"] for call in state["calls"]] == ["u0", "u1", "u2"]
            # The control of the double knows the instances of the run.
            refused = await client.post(server.url + "/control",
                                        json={"instance": "u9", "mode": "hold"})
            assert refused.status_code == 400
        finally:
            await server.stop(force=True)


async def test_the_double_refuses_the_credential_of_another_instance(stub_module, client,
                                                                     monkeypatch):
    """The credential of an account is not the credential of another one."""
    monkeypatch.setenv("STUB_INSTANCES", "u0,u1")
    monkeypatch.setenv("STUB_UPSTREAM_KEY_U0", "key-of-u0")
    monkeypatch.setenv("STUB_UPSTREAM_KEY_U1", "key-of-u1")
    app = stub_module.create_app()
    server = Server(app)
    async with anyio.create_task_group() as group:
        group.start_soon(server.serve)
        await server.wait_ready()
        try:
            response = await client.post(server.url + "/u1/v1/chat/completions",
                                         json={"model": "model"},
                                         headers={"Authorization": "Bearer key-of-u0"})
            assert response.status_code == 200
            state = (await client.get(server.url + "/state")).json()
            call = state["calls"][0]
            assert call["instance"] == "u1"
            assert call["authorized"] is False
            # The own credential of the instance is accepted.
            response = await client.post(server.url + "/u1/v1/chat/completions",
                                         json={"model": "model"},
                                         headers={"Authorization": "Bearer key-of-u1"})
            assert response.status_code == 200
            state = (await client.get(server.url + "/state")).json()
            assert state["calls"][1]["authorized"] is True
        finally:
            await server.stop(force=True)


# The comparison of the report with the fixture.


def compare_code(compare, tmp_path, checks, fixture_checks):
    """The exit code of the comparison of a report with a fixture."""
    report = tmp_path / "report.json"
    fixture = tmp_path / "fixture.json"
    report.write_text(json.dumps({"status": "passed",
                                   "summary": {"status": "passed", "checks": checks}}))
    fixture.write_text(json.dumps({"status": "passed", "checks": fixture_checks}))
    old = sys.argv
    sys.argv = ["compare-report.py", str(report), str(fixture)]
    try:
        return compare.main()
    finally:
        sys.argv = old


def test_a_report_that_matches_the_fixture_passes(compare, tmp_path):
    assert compare_code(compare, tmp_path, {"a": True, "b": True}, {"a": True, "b": True}) == 0


def test_a_report_with_an_extra_check_fails(compare, tmp_path):
    assert compare_code(compare, tmp_path, {"a": True, "b": True, "c": True},
                         {"a": True, "b": True}) == 1


def test_a_report_with_a_missing_check_fails(compare, tmp_path):
    assert compare_code(compare, tmp_path, {"a": True}, {"a": True, "b": True}) == 1


def test_a_report_with_a_changed_verdict_fails(compare, tmp_path):
    assert compare_code(compare, tmp_path, {"a": True, "b": False}, {"a": True, "b": True}) == 1
