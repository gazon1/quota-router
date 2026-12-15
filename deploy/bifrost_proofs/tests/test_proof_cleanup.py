"""The cleanup of the Bifrost proofs.

The cleanup is part of the verdict of a proof: a run that leaves a
container, a network or its work directory behind is a failed run, and a
run that cannot confirm the state of a resource has not proved that it
left nothing behind. These tests drive both proof implementations with a
Docker double that keeps the real set of resources, and with real temporary
directories.
"""
import json
import os
import shutil
import sys
from pathlib import Path

import anyio
import pytest

from bifrost_proofs.process import Result
from conftest import load_module


DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
REPO = os.path.dirname(DEPLOY)
CONFORMANCE = os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")
MANAGED_PATH = os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")
COMPARE = os.path.join(DEPLOY, "bifrost-spike", "compare-report.py")

CONFORMANCE_CLEANUP = "conformance: the run leaves nothing behind"
MANAGED_PATH_CLEANUP = "managed path: the run leaves nothing behind"
PROCESS_CHECK = "controller: the process of the Controller finished"

pytestmark = pytest.mark.anyio


class FakeDocker:
    """A Docker CLI whose resources are real sets of names.

    The creation commands add the resource before they answer, so a
    command that times out or fails after the daemon created the resource
    is modelled as what it is: a resource that exists even though the
    command did not succeed.
    """

    def __init__(self):
        self.containers = set()
        self.networks = set()
        self.calls = []
        self.fail_create_after = set()
        self.fail_remove = set()
        self.fail_inventory = set()
        self.daemon_error = ""

    @staticmethod
    def _flag_value(command, flag):
        index = command.index(flag)
        return command[index + 1]

    @staticmethod
    def _filter_name(command):
        for argument in command:
            if argument.startswith("name=^") and argument.endswith("$"):
                name = argument[len("name=^"):-1]
                return name[1:] if name.startswith("/") else name
        raise AssertionError("the command carries no name filter: %r" % (command,))

    def _answer(self, returncode, stdout="", stderr=""):
        return Result(returncode, stdout, stderr)

    async def run(self, argv, timeout=None):
        command = [str(part) for part in argv]
        self.calls.append(tuple(command))
        if self.daemon_error:
            return self._answer(1, "", self.daemon_error)

        if command[:3] == ["docker", "network", "create"]:
            name = command[3]
            self.networks.add(name)
            if name in self.fail_create_after:
                return self._answer(1, "", "the command failed after the network was created")
            return self._answer(0, name, "")

        if command[:3] == ["docker", "network", "rm"]:
            name = command[3]
            if name in self.fail_remove:
                return self._answer(1, "", "the network removal failed")
            if name not in self.networks:
                return self._answer(1, "", "Error response from daemon: network %s not found" % name)
            self.networks.remove(name)
            return self._answer(0, name, "")

        if command[:3] == ["docker", "network", "ls"]:
            name = self._filter_name(command)
            if name in self.fail_inventory:
                return self._answer(1, "", "the Docker daemon is unavailable")
            return self._answer(0, name + "\n" if name in self.networks else "", "")

        if command[:2] == ["docker", "run"]:
            name = self._flag_value(command, "--name")
            self.containers.add(name)
            if name in self.fail_create_after:
                return self._answer(1, "", "the command failed after the container was created")
            return self._answer(0, "container-id\n", "")

        if command[:3] == ["docker", "rm", "-f"]:
            name = command[3]
            if name in self.fail_remove:
                return self._answer(1, "", "the container removal failed")
            if name not in self.containers:
                return self._answer(1, "", "Error response from daemon: No such container: %s" % name)
            self.containers.remove(name)
            return self._answer(0, name, "")

        if command[:3] == ["docker", "ps", "-a"]:
            name = self._filter_name(command)
            if name in self.fail_inventory:
                return self._answer(1, "", "the Docker daemon is unavailable")
            return self._answer(0, name + "\n" if name in self.containers else "", "")

        raise AssertionError("unexpected Docker command: %r" % (command,))


class FinishedProcess:
    """A Controller process that has already finished."""

    def poll(self):
        return 0


@pytest.fixture(scope="module")
def conformance():
    return load_module("cleanup_conformance", CONFORMANCE)


@pytest.fixture(scope="module")
def managed_path():
    return load_module("cleanup_managed_path", MANAGED_PATH)


@pytest.fixture(params=["conformance", "managed_path"])
def proof_case(request, conformance, managed_path):
    if request.param == "conformance":
        return conformance, CONFORMANCE_CLEANUP
    return managed_path, MANAGED_PATH_CLEANUP


def make_proof(module, tmp_path):
    proof = module.Proof("image", None)
    original = proof.work
    proof.work = str(tmp_path / "work")
    os.makedirs(proof.work)
    shutil.rmtree(original)
    if hasattr(proof, "database"):
        proof.database = os.path.join(proof.work, "controller.db")
    if hasattr(proof, "controller_process"):
        proof.controller_process = FinishedProcess()
    return proof


def install_docker(monkeypatch, module, state):
    monkeypatch.setattr(module.docker, "run", state.run)

    async def build_stub_image(timeout=900.0):
        return Result(0, "", "")

    monkeypatch.setattr(module.docker, "build_stub_image", build_stub_image)


def set_resources(proof, state, *resources):
    for resource in resources:
        if resource == "network":
            state.networks.add(proof.network)
            proof.network_started = True
        elif resource == "stub":
            state.containers.add(proof.stub_container)
            proof.stub_started = True
        elif resource == "gateway":
            state.containers.add(proof.container)
            proof.gateway_started = True
        else:
            raise AssertionError("unknown resource: %s" % resource)


def checks_by_name(proof):
    return {check["check"]: check for check in proof.checks}


def cleanup_checks(proof, name):
    return [check for check in proof.checks if check["check"] == name]


async def test_cleanup_after_a_successful_run_removes_everything(
        proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub", "gateway")
    Path(proof.work, "state.txt").write_text("state")

    await proof.cleanup()

    assert state.containers == set()
    assert state.networks == set()
    assert not os.path.exists(proof.work)
    checks = checks_by_name(proof)
    assert checks[cleanup_name]["ok"] is True
    assert len(cleanup_checks(proof, cleanup_name)) == 1
    if hasattr(proof, "controller_process"):
        assert checks[PROCESS_CHECK]["ok"] is True


async def test_cleanup_after_a_partial_start_removes_the_created_resources(
        proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub")

    await proof.cleanup()

    assert state.containers == set()
    assert state.networks == set()
    assert not os.path.exists(proof.work)
    assert checks_by_name(proof)[cleanup_name]["ok"] is True


@pytest.mark.parametrize("resource", ["network", "container"])
async def test_cleanup_removes_a_resource_created_by_a_failed_start_command(
        proof_case, tmp_path, monkeypatch, resource):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    name = proof.network if resource == "network" else proof.stub_container
    state.fail_create_after.add(name)
    install_docker(monkeypatch, module, state)

    if hasattr(proof, "start_stub"):
        started = await proof.start_stub()
    else:
        started = await proof.run()

    assert started is False
    if resource == "network":
        assert name in state.networks
        assert proof.network_started is False
    else:
        assert name in state.containers
        assert proof.stub_started is False

    await proof.cleanup()

    assert state.containers == set()
    assert state.networks == set()
    assert not os.path.exists(proof.work)
    assert checks_by_name(proof)[cleanup_name]["ok"] is True


async def test_cleanup_does_not_treat_an_absent_resource_as_an_error(
        proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    proof.network_started = True
    proof.stub_started = True
    proof.gateway_started = True

    await proof.cleanup()

    assert checks_by_name(proof)[cleanup_name]["ok"] is True
    assert ("docker", "rm", "-f", proof.container) in state.calls
    assert ("docker", "network", "rm", proof.network) in state.calls


async def test_cleanup_reports_a_container_removal_error(
        proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub", "gateway")
    state.fail_remove.add(proof.container)

    await proof.cleanup()

    check = checks_by_name(proof)[cleanup_name]
    assert check["ok"] is False
    assert proof.container in state.containers
    assert proof.stub_container not in state.containers
    assert state.networks == set()
    assert ("docker", "network", "rm", proof.network) in state.calls
    assert not os.path.exists(proof.work)


async def test_cleanup_reports_a_network_removal_error(
        proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub", "gateway")
    state.fail_remove.add(proof.network)

    await proof.cleanup()

    check = checks_by_name(proof)[cleanup_name]
    assert check["ok"] is False
    assert state.containers == set()
    assert proof.network in state.networks
    assert ("docker", "network", "rm", proof.network) in state.calls
    assert not os.path.exists(proof.work)


@pytest.mark.parametrize("resource", ["container", "network"])
async def test_cleanup_fails_when_removal_cannot_be_confirmed(
        proof_case, tmp_path, monkeypatch, resource):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub")
    name = proof.stub_container if resource == "container" else proof.network
    state.fail_inventory.add(name)

    await proof.cleanup()

    assert name not in state.containers
    assert name not in state.networks
    check = checks_by_name(proof)[cleanup_name]
    assert check["ok"] is False
    assert "could not be confirmed" in check["detail"]
    assert not os.path.exists(proof.work)


@pytest.mark.parametrize("failure", ["raises", "leaves"])
async def test_cleanup_reports_a_work_directory_removal_error(
        proof_case, tmp_path, monkeypatch, failure):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    Path(proof.work, "state.txt").write_text("state")
    real_rmtree = shutil.rmtree
    calls = []

    def broken_rmtree(path, *args, **kwargs):
        calls.append((path, args, kwargs))
        if kwargs.get("ignore_errors"):
            raise AssertionError("the cleanup hid an error of the work directory")
        if failure == "raises":
            raise PermissionError("the work directory cannot be removed")
        return None

    monkeypatch.setattr(shutil, "rmtree", broken_rmtree)
    try:
        await proof.cleanup()
        assert os.path.exists(proof.work)
        check = checks_by_name(proof)[cleanup_name]
        assert check["ok"] is False
        assert "work" in check["detail"] or "directory" in check["detail"]
        assert calls and calls[0][0] == proof.work
        assert calls[0][2].get("ignore_errors") is not True
    finally:
        real_rmtree(proof.work, ignore_errors=True)


async def test_cleanup_is_idempotent(proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub", "gateway")

    await proof.cleanup()
    calls = list(state.calls)
    await proof.cleanup()

    assert state.calls == calls
    assert len(cleanup_checks(proof, cleanup_name)) == 1
    assert checks_by_name(proof)[cleanup_name]["ok"] is True
    if hasattr(proof, "controller_process"):
        assert len([check for check in proof.checks if check["check"] == PROCESS_CHECK]) == 1


async def test_cleanup_runs_after_cancellation(proof_case, tmp_path, monkeypatch):
    module, cleanup_name = proof_case
    proof = make_proof(module, tmp_path)
    proof.report_path = str(tmp_path / "report.json")
    state = FakeDocker()
    install_docker(monkeypatch, module, state)
    set_resources(proof, state, "network", "stub", "gateway")
    entered = anyio.Event()

    async def blocked_run():
        entered.set()
        await anyio.sleep_forever()

    proof.run = blocked_run
    with anyio.fail_after(5):
        async with anyio.create_task_group() as group:
            group.start_soon(module.run, proof)
            await entered.wait()
            group.cancel_scope.cancel()

    assert proof.cleaned is True
    assert state.containers == set()
    assert state.networks == set()
    assert not os.path.exists(proof.work)
    assert checks_by_name(proof)[cleanup_name]["ok"] is True
    if hasattr(proof, "report_path") and os.path.exists(proof.report_path):
        report = json.loads(Path(proof.report_path).read_text())
        assert report["summary"]["checks"][cleanup_name] is True


async def test_cleanup_error_does_not_hide_the_original_failure_conformance(
        conformance, tmp_path, monkeypatch):
    proof = make_proof(conformance, tmp_path)
    proof.report_path = str(tmp_path / "report.json")
    state = FakeDocker()
    install_docker(monkeypatch, conformance, state)
    set_resources(proof, state, "network", "stub", "gateway")
    state.fail_remove.add(proof.container)

    async def failing_run():
        raise RuntimeError("original failure")

    proof.run = failing_run
    with pytest.raises(RuntimeError, match="original failure"):
        await conformance.run(proof)
    assert checks_by_name(proof)[CONFORMANCE_CLEANUP]["ok"] is False
    assert proof.container in state.containers


def test_main_records_the_original_failure_and_the_cleanup_failure(
        conformance, tmp_path, monkeypatch):
    proof = make_proof(conformance, tmp_path)
    proof.report_path = str(tmp_path / "report.json")
    state = FakeDocker()
    install_docker(monkeypatch, conformance, state)
    set_resources(proof, state, "network", "stub", "gateway")
    state.fail_remove.add(proof.container)

    async def failing_run():
        raise RuntimeError("original failure")

    proof.run = failing_run
    monkeypatch.setattr(conformance, "Proof", lambda *args, **kwargs: proof)
    monkeypatch.setattr(sys, "argv", ["conformance.py", "image", "--report", proof.report_path])
    assert conformance.main() == 1
    report = json.loads(Path(proof.report_path).read_text())
    assert report["summary"]["checks"]["conformance: the proof ran to the end"] is False
    assert report["summary"]["checks"][CONFORMANCE_CLEANUP] is False
    assert "original failure" in json.dumps(report["failed"])
    assert proof.container in state.containers


async def test_cleanup_error_does_not_hide_the_original_failure_managed_path(
        managed_path, tmp_path, monkeypatch):
    proof = make_proof(managed_path, tmp_path)
    proof.report_path = str(tmp_path / "report.json")
    state = FakeDocker()
    install_docker(monkeypatch, managed_path, state)
    set_resources(proof, state, "network", "stub", "gateway")
    state.fail_remove.add(proof.container)

    async def failing_run():
        raise RuntimeError("original failure")

    proof.run = failing_run
    assert await managed_path.run(proof) == 1
    report = json.loads(Path(proof.report_path).read_text())
    checks = report["summary"]["checks"]
    assert checks["managed path: the proof ran to the end"] is False
    assert checks[MANAGED_PATH_CLEANUP] is False
    failed = {entry["check"]: entry["detail"] for entry in report["failed"]}
    assert "original failure" in failed["managed path: the proof ran to the end"]
    assert proof.container in state.containers


def test_fixtures_require_the_cleanup_check():
    conformance_fixture = json.loads(
        Path(REPO, "docs", "fixtures", "bifrost", "conformance-summary.json").read_text())
    managed_fixture = json.loads(
        Path(REPO, "docs", "fixtures", "bifrost", "managed-path-summary.json").read_text())
    assert conformance_fixture["checks"][CONFORMANCE_CLEANUP] is True
    assert managed_fixture["checks"][MANAGED_PATH_CLEANUP] is True
