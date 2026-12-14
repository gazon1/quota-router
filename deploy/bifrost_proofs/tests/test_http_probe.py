"""The HTTP probe of the shell harnesses.

The shell harnesses of the repository read the endpoints of their own
containers through this probe, so the probe has to answer like the client
of the proofs: a bounded wait, the body of the answer, and the status of
the answer when the harness asks for it.
"""
import os
import subprocess
import sys

import pytest

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
PROBE = os.path.join(DEPLOY, "bifrost_proofs", "http_probe.py")


def probe(*args, timeout=60):
    """Run the probe of the command line and collect its answer."""
    command = [sys.executable, PROBE]
    command.extend(args)
    return subprocess.run(command, capture_output=True, text=True, timeout=timeout)


def test_the_wait_reports_an_endpoint_that_answers(stub_server):
    result = probe("wait", stub_server.url + "/health", "--timeout", "10")
    assert result.returncode == 0, result.stderr


def test_the_wait_of_an_endpoint_that_is_not_there_is_a_failure():
    result = probe("wait", "http://127.0.0.1:1/health", "--timeout", "2")
    assert result.returncode == 1
    assert "did not answer" in result.stderr


def test_the_body_of_the_answer_is_returned(stub_server):
    result = probe("get", stub_server.url + "/health")
    assert result.returncode == 0, result.stderr
    assert '"ok"' in result.stdout


def test_the_status_of_the_answer_is_returned(stub_server):
    result = probe("get", stub_server.url + "/health", "--status")
    assert result.returncode == 0, result.stderr
    assert result.stdout.strip() == "200"


def test_a_refusal_is_a_failure_of_the_probe_and_not_a_body(stub_server):
    result = probe("get", stub_server.url + "/nothing")
    assert result.returncode == 1
    assert "404" in result.stderr
    # The status of a refusal is still an answer: the harness of the
    # repository asks for the status of a request it expects to fail.
    result = probe("get", stub_server.url + "/nothing", "--status")
    assert result.returncode == 0, result.stderr
    assert result.stdout.strip() == "404"


def test_a_connection_that_fails_has_no_status():
    result = probe("get", "http://127.0.0.1:1/health", "--status")
    assert result.returncode == 0, result.stderr
    assert result.stdout.strip() == "000"


def test_the_body_of_the_answer_is_written_to_a_file(stub_server, tmp_path):
    target = tmp_path / "state.json"
    result = probe("get", stub_server.url + "/state", "--out", str(target))
    assert result.returncode == 0, result.stderr
    assert '"calls"' in target.read_text()
