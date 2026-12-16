"""The summary of a run of GitHub Actions (issue #254).

The summary of a run is what the next person reads first: it names the
domain of the proof that failed, the checks that did not hold and the
command that reproduces the proof.

A proof can produce more than one report. The checks of the image and the
proof of the cancellation are two reports of one job, and each of them has
its own section: a cancellation that failed is not hidden by an image check
that passed, and the failed checks of a report belong to that report.

A report that is missing is a fact of the run and not a verdict: the summary
says that the report is missing and never calls it a success.

The tests below run without GitHub Actions: the summary is written to a file
of the test and not to the summary of a run.
"""
import json
import os
import sys

import pytest

from conftest import load_module

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SPIKE = os.path.join(DEPLOY, "bifrost-spike")


@pytest.fixture(scope="module")
def summary():
    """The script of the summary of a run, loaded from the file of the tree."""
    return load_module("bifrost_summary", os.path.join(SPIKE, "summary.py"))


def image_report(status="passed", failed=None, detail=""):
    """A report of the checks of the image.

    The report carries the checks of the run and the detail of every check,
    the way the proof of the image writes it.
    """
    names = ["the gateway answers", "the stream arrives"]
    for name in failed or []:
        if name not in names:
            names.append(name)
    checks = {name: name not in (failed or []) for name in names}
    entries = [{"check": name, "ok": ok, "detail": detail if not ok else ""}
               for name, ok in checks.items()]
    return {
        "status": status,
        "summary": {"status": status, "checks": checks},
        "checks": entries,
    }


def cancellation_report(status="passed", failed=None):
    """A report of the proof of the cancellation.

    The report names its failed conditions instead of a list of checks with
    a detail, the way the proof of the cancellation writes it.
    """
    checks = {
        "cancelled_before_the_first_event: the caller cancelled the request": True,
        "cancelled_after_the_first_event: every load stream completed at the provider": True,
    }
    conditions = []
    for name in failed or []:
        checks[name] = False
        conditions.append(name)
    return {
        "status": status,
        "verdict": "GO" if status == "passed" else "NO-GO",
        "failed_conditions": conditions,
        "summary": {
            "status": status,
            "verdict": "GO" if status == "passed" else "NO-GO",
            "checks": checks,
        },
    }


def write_report(directory, name, report):
    """The report of a proof, written next to the other reports of the run."""
    path = os.path.join(str(directory), name)
    with open(path, "w", encoding="utf-8") as handle:
        handle.write(json.dumps(report, indent=2, sort_keys=True))
    return path


def run_summary(module, tmp_path, monkeypatch, *arguments):
    """The summary of one report, written to the file of the test.

    The file is the summary of the run of the test, and the calls append to
    it: the workflow writes the sections of the reports of a job one after
    the other, and the sections of the reports are independent of each other.
    """
    summary_file = os.path.join(str(tmp_path), "step-summary.md")
    monkeypatch.setenv("GITHUB_STEP_SUMMARY", summary_file)
    monkeypatch.setattr(sys, "argv", ["summary.py"] + list(arguments))
    assert module.main() == 0
    if not os.path.exists(summary_file):
        return ""
    with open(summary_file, encoding="utf-8") as handle:
        return handle.read()


def image_arguments(report, artifact="bifrost-image-check-report"):
    """The arguments of the summary of the checks of the image."""
    return (
        "--domain", "image",
        "--report", report,
        "--artifact", artifact,
        "--reproduce", "bash deploy/run-bifrost-ci.sh image-check",
        "--commit", "abc123",
        "--merge", "def456",
    )


def cancellation_arguments(report, artifact="bifrost-image-check-report"):
    """The arguments of the summary of the proof of the cancellation."""
    return (
        "--domain", "cancellation",
        "--report", report,
        "--artifact", artifact,
        "--reproduce", "bash deploy/run-bifrost-ci.sh image-check",
        "--commit", "abc123",
        "--merge", "def456",
    )


def section_of(text, domain):
    """The section of the summary of one domain.

    The sections are separated by their heading, and the section of a domain
    is the text between its heading and the heading of the next one.
    """
    lines = text.splitlines()
    start = None
    end = len(lines)
    for position, line in enumerate(lines):
        if line.strip() == "## %s" % domain:
            start = position
            continue
        if start is not None and line.startswith("## "):
            end = position
            break
    if start is None:
        return ""
    return "\n".join(lines[start:end])


def test_the_two_reports_of_the_job_have_two_sections(summary, tmp_path, monkeypatch):
    # The checks of the image and the proof of the cancellation are two
    # reports of one job, and each of them has its own section.
    image = write_report(tmp_path, "e2e-report.json", image_report())
    cancel = write_report(tmp_path, "cancellation-report.json", cancellation_report())
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    text += run_summary(summary, tmp_path, monkeypatch, *cancellation_arguments(cancel))
    assert "## image" in text
    assert "## cancellation" in text
    assert section_of(text, "image") != section_of(text, "cancellation")


def test_a_failed_cancellation_is_not_hidden_by_a_passed_image_check(
        summary, tmp_path, monkeypatch):
    # The image check passed and the cancellation failed: the failure of the
    # cancellation is in the summary of the run.
    image = write_report(tmp_path, "e2e-report.json", image_report())
    cancel = write_report(tmp_path, "cancellation-report.json", cancellation_report(
        status="failed", failed=[
            "cancelled_after_the_first_event: every load stream completed at the provider"]))
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    text += run_summary(summary, tmp_path, monkeypatch, *cancellation_arguments(cancel))
    assert "- verdict: passed" in section_of(text, "image")
    assert "- verdict: failed" in section_of(text, "cancellation")
    assert ("every load stream completed at the provider"
            in section_of(text, "cancellation"))
    assert "every load stream completed at the provider" not in section_of(text, "image")


def test_a_failed_image_check_is_not_hidden_by_a_passed_cancellation(
        summary, tmp_path, monkeypatch):
    # The cancellation passed and the image check failed: the failure of the
    # image check is in the summary of the run.
    image = write_report(tmp_path, "e2e-report.json", image_report(
        status="failed", failed=["the stream arrives"], detail="the stream stopped"))
    cancel = write_report(tmp_path, "cancellation-report.json", cancellation_report())
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    text += run_summary(summary, tmp_path, monkeypatch, *cancellation_arguments(cancel))
    assert "- verdict: failed" in section_of(text, "image")
    assert "the stream arrives" in section_of(text, "image")
    assert "the stream arrives" not in section_of(text, "cancellation")
    assert "- verdict: passed" in section_of(text, "cancellation")


def test_the_detail_of_a_failed_check_is_kept(summary, tmp_path, monkeypatch):
    # The detail of a failed check is the reason of the failure, and it is
    # the reason the next person needs.
    image = write_report(tmp_path, "e2e-report.json", image_report(
        status="failed", failed=["the stream arrives"],
        detail="the client closed the connection after the first event"))
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    assert "the client closed the connection after the first event" in text


def test_a_missing_report_is_not_a_pass(summary, tmp_path, monkeypatch):
    # A report that the proof did not write is a fact of the run: the
    # summary says that the report is missing and never calls it a success.
    missing = os.path.join(str(tmp_path), "no-report.json")
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(missing))
    assert "the report of the run is missing" in text
    assert "passed" not in text


def test_both_reports_missing_are_two_missing_sections(summary, tmp_path, monkeypatch):
    # Both reports of the job are missing: both sections say so, and neither
    # of them is a success.
    missing = os.path.join(str(tmp_path), "no-report.json")
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(missing))
    text += run_summary(summary, tmp_path, monkeypatch, *cancellation_arguments(missing))
    assert "the report of the run is missing" in section_of(text, "image")
    assert "the report of the run is missing" in section_of(text, "cancellation")
    assert "passed" not in text


def test_the_summary_names_the_run_and_the_command_that_reproduces_it(
        summary, tmp_path, monkeypatch):
    # The summary names the commit of the run, the merge commit, the
    # artifact of the report and the command that reproduces the proof.
    image = write_report(tmp_path, "e2e-report.json", image_report())
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    assert "- commit: abc123" in text
    assert "- merge: def456" in text
    assert "- artifact: bifrost-image-check-report" in text
    assert "- reproduce: bash deploy/run-bifrost-ci.sh image-check" in text


def test_the_summary_carries_no_credential(summary, tmp_path, monkeypatch):
    # The summary of a run is published by the run: a detail that carries a
    # credential must not reach it. The redaction is the one of the shared
    # helper of the proofs.
    image = write_report(tmp_path, "e2e-report.json", image_report(
        status="failed", failed=["the stream arrives"],
        detail="the provider refused the call: COMMANDCODE_API_KEY=super-secret"))
    text = run_summary(summary, tmp_path, monkeypatch, *image_arguments(image))
    assert "super-secret" not in text
    assert "<redacted>" in text
    assert "the provider refused the call" in text
