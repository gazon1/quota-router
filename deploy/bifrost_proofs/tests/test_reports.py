"""The reports of the proofs.

A report is the evidence of a proof: it carries the verdicts of the
checks and nothing else. A report that carries a credential or the content
of a request is not a report.
"""
import json
import os

import pytest

from conftest import load_module

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
BENCH = os.path.join(DEPLOY, "bifrost-bench")
SPIKE = os.path.join(DEPLOY, "bifrost-spike")


@pytest.fixture(scope="module")
def cancel_report():
    return load_module("cancel_report", os.path.join(BENCH, "cancel_report.py"))


@pytest.fixture(scope="module")
def e2e_published():
    return load_module("e2e_published", os.path.join(SPIKE, "e2e-published.py"))


def test_the_summary_of_a_provider_call_carries_no_credential(e2e_published):
    summary = e2e_published.provider_call_summary({
        "call_id": 7, "instance": "a", "auth": "Bearer secret",
        "request_id": "request-1", "quota_attempt": "1", "lifecycle": "open",
    })
    assert summary["request_id"] == "request-1"
    assert "auth" not in summary


def test_the_load_of_the_cancellation_must_reach_the_provider_with_its_own_identity(
        cancel_report, tmp_path, monkeypatch):
    monkeypatch.setenv("CANCEL_LOAD", "1")
    work = str(tmp_path)
    client = {"status": 200, "cancelled": True, "closed_before_the_first_event": True,
              "closed_after_the_first_event": False, "sse_events": 0, "bytes_received": 0}
    cancelled_call = {
        "call_id": 1, "instance": "a", "request_id": "request-1",
        "quota_request_id": "request-1", "quota_attempt": "1", "stream": True,
        "lifecycle": "disconnected", "stream_opened": True, "stream_open": False,
        "stream_finished": False, "stream_disconnected": True,
    }
    load_call = {
        "call_id": 2, "instance": "b", "request_id": "load-1",
        "quota_request_id": "load-1", "quota_attempt": "1", "stream": True,
        "lifecycle": "completed", "stream_opened": True, "stream_open": False,
        "stream_finished": True, "stream_disconnected": False,
    }
    state = {
        "calls": [cancelled_call, load_call],
        "admits": [
            {"id": "dec-u1", "attempt": "attempt-1", "request_id": "request-1",
             "attempt_number": "1"},
            {"id": "dec-ubload1", "attempt": "attempt-load-1", "request_id": "load-1",
             "attempt_number": "1"},
        ],
        "consumes": [
            {"id": "dec-u1", "status": 200},
            {"id": "dec-ubload1", "status": 200},
        ],
        "usage": [
            {"decision_id": "dec-u1", "request_id": "request-1", "attempt": 1,
             "attempt_id": "attempt-1", "outcome": "CANCELLED"},
            {"decision_id": "dec-ubload1", "request_id": "load-1", "attempt": 1,
             "attempt_id": "attempt-load-1", "outcome": "SUCCESS"},
        ],
        # The global counters deliberately say nothing: the proof must use
        # the lifecycle of the calls themselves.
        "complete": 0, "open_streams": 0, "disconnects": 0,
    }
    barrier = {
        "calls": [dict(load_call, lifecycle="open", stream_open=True, stream_finished=False)],
        "held": 1,
    }
    cancellation = {
        "calls": [cancelled_call, dict(load_call, lifecycle="open", stream_open=True,
                                       stream_finished=False)],
    }
    for name, document in (
        ("client-early.json", client),
        ("state-early.json", state),
        ("barrier-early.json", barrier),
        ("cancel-early.json", cancellation),
        ("load-early.json", [{"index": 1, "exit_code": 0, "terminated": True}]),
    ):
        with open(os.path.join(work, name), "w") as handle:
            json.dump(document, handle)

    entry = cancel_report.case(work, "early")
    checks = cancel_report.conditions(entry, "early")
    assert all(checks.values()), checks

    # A decision that was consumed twice is not a proof of one consumption.
    state["consumes"].append({"id": "dec-u1", "status": 409})
    with open(os.path.join(work, "state-early.json"), "w") as handle:
        json.dump(state, handle)
    entry = cancel_report.case(work, "early")
    checks = cancel_report.conditions(entry, "early")
    assert not checks["the decision has exactly one successful consumption"], checks


def test_a_missing_state_is_a_failed_proof_and_not_an_empty_pass(cancel_report, tmp_path,
                                                                  monkeypatch):
    monkeypatch.setenv("CANCEL_LOAD", "1")
    entry = cancel_report.case(str(tmp_path), "early")
    checks = cancel_report.conditions(entry, "early")
    assert not checks["the proof state was read"], checks
    assert not all(checks.values()), checks
