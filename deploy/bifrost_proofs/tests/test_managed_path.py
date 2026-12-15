"""The cleanup of the managed path proof."""

import os
import subprocess

import anyio
import pytest

from conftest import load_module


DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
MANAGED_PATH = os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")
PROCESS_CHECK = "controller: the process of the Controller finished"
LEFT_BEHIND_CHECK = "managed path: the run leaves nothing behind"

pytestmark = pytest.mark.anyio


@pytest.fixture(scope="module")
def managed_path():
    return load_module("managed_path", MANAGED_PATH)


class FakeDockerResult:
    def __init__(self, ok):
        self.ok = ok
        self.stdout = ""
        self.stderr = "" if ok else "docker failed"

    @property
    def output(self):
        return (self.stdout or self.stderr or "").strip()


class FakeDockerRunner:
    def __init__(self, ok=True, fail_commands=()):
        self.ok = ok
        self.fail_commands = set(fail_commands)
        self.calls = []

    async def run(self, argv, timeout=None):
        command = list(argv)
        self.calls.append((command, timeout))
        failed = not self.ok or any(
            part in self.fail_commands for part in command)
        return FakeDockerResult(not failed)


class FakePopen:
    def __init__(self, already_finished=False, terminate_hangs=False, kill_hangs=False):
        self.returncode = 0 if already_finished else None
        self.terminated = False
        self.killed = False
        self.wait_timeouts = []
        self.kill_hangs = kill_hangs
        self._wait_allowed = not terminate_hangs

    def poll(self):
        return self.returncode

    def terminate(self):
        self.terminated = True

    def kill(self):
        self.killed = True
        self._wait_allowed = not self.kill_hangs

    def wait(self, timeout=None):
        self.wait_timeouts.append(timeout)
        if not self._wait_allowed:
            raise subprocess.TimeoutExpired(cmd="fake controller", timeout=timeout)
        if self.killed:
            self.returncode = -9
        elif self.terminated:
            self.returncode = -15
        else:
            self.returncode = 0
        return (self.returncode,)


def make_proof(managed_path, process=None, *, gateway=False, stub=False,
               network=False):
    proof = managed_path.Proof("image", None)
    proof.controller_process = process
    proof.gateway_started = gateway
    proof.stub_started = stub
    proof.network_started = network
    return proof


def install_docker(monkeypatch, managed_path, runner):
    monkeypatch.setattr(managed_path.docker, "run", runner.run)


def checks_by_name(proof):
    return {check["check"]: check for check in proof.checks}


@pytest.mark.anyio
async def test_cleanup_accepts_a_process_finished_before_cleanup(managed_path):
    process = FakePopen(already_finished=True)
    proof = make_proof(managed_path, process)

    await proof.cleanup()

    assert process.terminated is False
    assert process.killed is False
    assert process.wait_timeouts == []
    assert checks_by_name(proof)[PROCESS_CHECK]["ok"] is True


@pytest.mark.anyio
async def test_cleanup_terminates_and_waits_for_a_running_process(managed_path):
    process = FakePopen()
    proof = make_proof(managed_path, process)

    await proof.cleanup()

    assert process.terminated is True
    assert process.killed is False
    assert process.wait_timeouts == [15]
    assert checks_by_name(proof)[PROCESS_CHECK]["ok"] is True


@pytest.mark.anyio
async def test_cleanup_kills_after_a_terminate_timeout_and_waits(managed_path):
    process = FakePopen(terminate_hangs=True)
    proof = make_proof(managed_path, process)

    await proof.cleanup()

    assert process.terminated is True
    assert process.killed is True
    assert process.wait_timeouts == [15, 15]
    assert checks_by_name(proof)[PROCESS_CHECK]["ok"] is True


@pytest.mark.anyio
async def test_cleanup_records_a_process_error_when_kill_does_not_finish(
        managed_path, monkeypatch):
    process = FakePopen(terminate_hangs=True, kill_hangs=True)
    proof = make_proof(managed_path, process)
    runner = FakeDockerRunner()
    install_docker(monkeypatch, managed_path, runner)

    with anyio.fail_after(1):
        await proof.cleanup()

    checks = checks_by_name(proof)
    assert checks[PROCESS_CHECK]["ok"] is False
    assert checks[LEFT_BEHIND_CHECK]["ok"] is False
    assert "it did not finish within 15 seconds after kill" in checks[LEFT_BEHIND_CHECK]["detail"]


@pytest.mark.anyio
async def test_cleanup_keeps_docker_cleanup_when_the_controller_cannot_finish(
        managed_path, monkeypatch):
    process = FakePopen(terminate_hangs=True, kill_hangs=True)
    proof = make_proof(managed_path, process, gateway=True, stub=True, network=True)
    runner = FakeDockerRunner()
    install_docker(monkeypatch, managed_path, runner)

    with anyio.fail_after(1):
        await proof.cleanup()

    commands = [command for command, _timeout in runner.calls]
    assert ["docker", "rm", "-f", proof.container] in commands
    assert ["docker", "rm", "-f", proof.stub_container] in commands
    assert ["docker", "network", "rm", proof.network] in commands
    assert checks_by_name(proof)[PROCESS_CHECK]["ok"] is False


@pytest.mark.anyio
async def test_cleanup_does_not_cancel_the_controller_when_docker_cleanup_fails(
        managed_path, monkeypatch):
    process = FakePopen()
    proof = make_proof(managed_path, process, gateway=True, stub=True)
    runner = FakeDockerRunner(fail_commands={proof.container})
    install_docker(monkeypatch, managed_path, runner)

    await proof.cleanup()

    assert process.terminated is True
    assert process.killed is False
    assert process.wait_timeouts == [15]
    checks = checks_by_name(proof)
    assert checks[PROCESS_CHECK]["ok"] is True
    assert checks[LEFT_BEHIND_CHECK]["ok"] is False
    assert ["docker", "rm", "-f", proof.container] in [command for command, _ in runner.calls]
    assert ["docker", "rm", "-f", proof.stub_container] in [command for command, _ in runner.calls]


@pytest.mark.anyio
async def test_cleanup_is_not_repeated(managed_path):
    process = FakePopen()
    proof = make_proof(managed_path, process)

    await proof.cleanup()
    await proof.cleanup()

    assert process.terminated is True
    assert process.killed is False
    assert process.wait_timeouts == [15]
    assert len(proof.checks) == 2
    checks = checks_by_name(proof)
    assert checks[PROCESS_CHECK]["ok"] is True
    assert checks[LEFT_BEHIND_CHECK]["ok"] is True


@pytest.mark.anyio
async def test_a_cleanup_process_error_makes_the_run_exit_code_fail(managed_path):
    async def successful_run():
        return True

    process = FakePopen(terminate_hangs=True, kill_hangs=True)
    proof = make_proof(managed_path, process)
    proof.run = successful_run

    result = await managed_path.run(proof)

    assert result == 1


def test_check_attempt_accounting_accepts_matching_rows(managed_path):
    proof = managed_path.Proof("image", None)
    usage = [{
        "request_id": "req-1",
        "attempt": 1,
        "provider": "instance",
        "model": "model",
        "admission_attempt_id": "attempt-1",
    }]
    admissions = [{
        "attempt_id": "attempt-1",
        "provider": "instance",
        "model": "model",
    }]

    proof.check_attempt_accounting(usage, admissions, 1)

    assert checks_by_name(proof)["accounting: usage events and admissions are linked"]["ok"] is True


def test_check_attempt_accounting_rejects_unlinked_usage(managed_path):
    proof = managed_path.Proof("image", None)
    usage = [{
        "request_id": "req-1",
        "attempt": 1,
        "provider": "instance",
        "model": "model",
        "admission_attempt_id": None,
    }]
    admissions = [{
        "attempt_id": "attempt-1",
        "provider": "instance",
        "model": "model",
    }]

    proof.check_attempt_accounting(usage, admissions, 1)

    assert checks_by_name(proof)["accounting: usage events and admissions are linked"]["ok"] is False


def test_the_report_summary_carries_the_status(managed_path):
    proof = managed_path.Proof("image", None)
    try:
        proof.check("managed path: the proof ran to the end", True)
        report = proof.write_report()
        assert report["status"] == "passed"
        assert report["summary"]["status"] == "passed"

        proof.check("managed path: the proof ran to the end", False)
        report = proof.write_report()
        assert report["status"] == "failed"
        assert report["summary"]["status"] == "failed"
    finally:
        os.rmdir(proof.work)
