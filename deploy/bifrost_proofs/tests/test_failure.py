"""The shared failure of the proofs (issue #251).

A proof that fails has to say why, and the reason of a command is not
always on the stream that carries the progress: a Docker Compose that
fails writes the reason to stderr and writes the progress to stdout. The
helper of the failure reads both streams, redacts them, writes them to the
log of the run and keeps a bounded detail for the report of the proof.

The tests below are the ways a failure hides its reason:

  * the reason is on stderr and stdout is empty;
  * both streams carry something and one of them is lost;
  * the output carries a credential;
  * the output is longer than the detail the report keeps.
"""
import io
import os
import time
from contextlib import redirect_stdout

import pytest

from bifrost_proofs import failure as failure_output
from bifrost_proofs import process


def result(stdout: str = "", stderr: str = "", code: int = 1) -> process.Result:
    """The answer of a command that failed."""
    return process.Result(returncode=code, stdout=stdout, stderr=stderr)


def test_the_reason_of_stderr_is_kept_when_stdout_is_empty():
    answer = result(stderr="quota-controller is unhealthy")
    assert "quota-controller is unhealthy" in failure_output.combined_output(answer)


def test_both_streams_are_kept_and_labelled():
    answer = result(stdout="the pull of the image", stderr="the service is unhealthy")
    merged = failure_output.combined_output(answer)
    assert "the pull of the image" in merged
    assert "the service is unhealthy" in merged
    assert "---- stderr ----" in merged


def test_the_same_text_on_both_streams_is_not_written_twice():
    answer = result(stdout="the same line", stderr="the same line")
    assert failure_output.combined_output(answer).count("the same line") == 1


def test_the_failure_writes_the_reason_of_the_command_to_the_log(capfd):
    answer = result(stderr="quota-controller is unhealthy")
    detail = failure_output.failure("overlay", "docker compose up", answer,
                                   reproduce="bash deploy/run-bifrost-ci.sh overlay")
    log = capfd.readouterr()
    assert "quota-controller is unhealthy" in log.err
    assert "docker compose up" in log.err
    assert detail


def test_no_credential_reaches_the_log_or_the_detail():
    secret = "s3cr3t-value-of-the-credential"
    answer = result(stderr="the pull failed: COMMANDCODE_API_KEY=%s" % secret)
    detail = failure_output.failure("overlay", "docker pull", answer)
    assert secret not in detail
    assert "<redacted>" in detail


def test_the_detail_of_the_report_is_bounded():
    answer = result(stderr="x" * 20000)
    detail = failure_output.failure("overlay", "docker pull", answer)
    assert len(detail) <= failure_output.DETAIL_LIMIT


def test_the_redaction_of_a_long_output_is_not_a_long_wait():
    # A pattern that matches a name of an unknown length backtracks on every
    # position of the output, and the log of a failed Docker command is
    # long: the proof has to answer while the operator waits.
    text = ("x" * 200000) + " COMMANDCODE_API_KEY=secret-value " + ("y" * 200000)
    start = time.monotonic()
    redacted = failure_output.redact(text)
    elapsed = time.monotonic() - start
    assert "secret-value" not in redacted
    assert elapsed < 10.0, elapsed


def test_the_password_of_a_url_is_removed_and_the_url_stays_readable():
    redacted = failure_output.redact("https://urlUSER555:urlPASS666@example.invalid/v2/")
    assert "urlPASS666" not in redacted
    assert "urlUSER555" in redacted
    assert "example.invalid/v2/" in redacted


def test_the_annotation_names_the_proof_the_file_and_the_command(monkeypatch):
    monkeypatch.setenv("GITHUB_ACTIONS", "true")
    answer = result(stderr="the service is unhealthy")
    with redirect_stdout(io.StringIO()) as out:
        failure_output.failure("overlay", "docker compose up", answer,
                               reproduce="bash deploy/run-bifrost-ci.sh overlay",
                               file=os.path.join("deploy", "bifrost-rollout",
                                                 "overlay-check.py"))
    text = out.getvalue()
    assert "::error title=overlay" in text
    assert "file=deploy/bifrost-rollout/overlay-check.py" in text
    assert "bash deploy/run-bifrost-ci.sh overlay" in text
    assert "the service is unhealthy" in text


def test_no_annotation_is_written_outside_of_actions(monkeypatch, capsys):
    monkeypatch.delenv("GITHUB_ACTIONS", raising=False)
    answer = result(stderr="the service is unhealthy")
    failure_output.failure("overlay", "docker compose up", answer)
    assert "::error" not in capsys.readouterr().out


def test_the_annotation_names_the_file_of_the_proof_that_failed(monkeypatch):
    monkeypatch.setenv("GITHUB_ACTIONS", "true")
    answer = result(stderr="the service is unhealthy")
    with redirect_stdout(io.StringIO()) as out:
        failure_output.failure("overlay", "docker compose up", answer)
    assert "file=" in out.getvalue()
    assert "test_failure.py" in out.getvalue()


@pytest.mark.parametrize("name", ["COMMANDCODE_API_KEY", "MINIMAX_TOKEN_PLAN_KEY",
                                   "X-Amz-Signature", "MYTOKEN", "GH_TOKEN"])
def test_a_compound_name_of_a_credential_is_a_credential(name):
    assert failure_output.is_credential_name(name)


@pytest.mark.parametrize("name", ["author", "keynote", "hostname", "deployment"])
def test_an_ordinary_name_is_not_a_credential(name):
    assert not failure_output.is_credential_name(name)
