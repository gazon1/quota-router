#!/usr/bin/env python3
"""The report of the cancellation proof (issue #181).

    The measurements come from the run: the client of the cancellation, the
    provider barrier and the per-call lifecycle of the upstream double. The
    report holds the counts, the statuses and the digests, and nothing else:
    no prompt, no answer of the provider and no credential.

The report is a proof, not a collection of counters: every condition of the
gate is checked, and a condition that does not hold fails the report and the
run. A report that only copies the counters proves nothing.

The measurement of a case is the measurement of its own attempt: the usage
events of the attempt are the events of its decision, and the calls of the
provider are the calls of the instance of its decision. The requests the
gateway served at the same time do not belong to the attempt, and they must
not be counted as if they did.

The module reads the measurements the harness of the run wrote and turns
them into the report of the proof. The harness is
deploy/bifrost-bench/cancel_proof.py: it owns the containers of the run and
the clients of the cancellation, and it hands the measurements of the run
over as the files the report reads.
"""

import json
import os
import sys

# The decision of every case of the harness. The cases run one after the
# other, and every case carries a decision of its own.
DECISIONS = {
    "early": "dec-u1",
    "mid": "dec-u2",
}
# The instance of the double the decision of a case is dispatched to. The
# load of the run is dispatched to the other one.
INSTANCE = "a"


def load(path):
    """Read a JSON document of the run, or nothing when it cannot be read."""
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def case(work, mode, expected_load=None):
    """The measurements of one case of the harness.

    The state of the double is read after the load of the case ended. The
    cancelled attempt and the load are told apart by their provider call
    lifecycles and the dispatch identity that the supported Bifrost path
    propagates through admission, provider and usage.
    """
    client = load(os.path.join(work, "client-" + mode + ".json"))
    barrier = load(os.path.join(work, "barrier-" + mode + ".json"))
    cancellation = load(os.path.join(work, "cancel-" + mode + ".json"))
    state = load(os.path.join(work, "state-" + mode + ".json"))
    load_results = load(os.path.join(work, "load-" + mode + ".json"))
    errors = [name for name, value in (
        ("client", client), ("barrier", barrier), ("cancellation", cancellation),
        ("state", state), ("load results", load_results),
    ) if value is None]
    client = client or {}
    barrier = barrier or {}
    cancellation = cancellation or {}
    state = state or {}
    load_results = load_results or []
    decision = DECISIONS[mode]
    if expected_load is None:
        expected_load = int(os.environ.get("CANCEL_LOAD", "0") or 0)
    expected_load = int(expected_load or 0)
    calls = [call for call in (state.get("calls") or [])
             if call.get("instance") == INSTANCE]
    load_calls = [call for call in (state.get("calls") or [])
                  if call.get("instance") != INSTANCE]
    barrier_load_calls = [call for call in (barrier.get("calls") or [])
                          if call.get("instance") != INSTANCE]
    cancellation_load_calls = [call for call in (cancellation.get("calls") or [])
                               if call.get("instance") != INSTANCE]
    usage = [event for event in (state.get("usage") or [])
             if event.get("decision_id") == decision]
    consumes = [record for record in (state.get("consumes") or [])
                if record.get("id") == decision]
    admits = [record for record in (state.get("admits") or [])
              if record.get("id") == decision]
    outcomes = {}
    for event in usage:
        outcome = str(event.get("outcome") or "unknown")
        outcomes[outcome] = outcomes.get(outcome, 0) + 1
    cancelled_call = calls[0] if calls else {}
    admitted = admits[0] if admits else {}
    reported = usage[0] if usage else {}
    load_identities = sorted({
        (call.get("quota_request_id"), call.get("quota_attempt")) for call in load_calls
    })
    load_usage = [event for event in (state.get("usage") or [])
                  if str(event.get("decision_id") or "").startswith("dec-ubload")]
    load_admits = [record for record in (state.get("admits") or [])
                   if str(record.get("id") or "").startswith("dec-ubload")]
    load_usage_by_decision = {}
    for event in load_usage:
        load_usage_by_decision.setdefault(event.get("decision_id"), []).append(event)
    load_admits_by_decision = {}
    for record in load_admits:
        load_admits_by_decision.setdefault(record.get("id"), []).append(record)
    load_identity_errors = []
    for load_decision in sorted(set(load_usage_by_decision) | set(load_admits_by_decision)):
        events = load_usage_by_decision.get(load_decision) or []
        records = load_admits_by_decision.get(load_decision) or []
        if len(events) != 1 or len(records) != 1:
            load_identity_errors.append(load_decision)
            continue
        event, record = events[0], records[0]
        if (event.get("attempt_id") != record.get("attempt")
                or (event.get("request_id"), str(event.get("attempt")))
                != (record.get("request_id"), record.get("attempt_number"))):
            load_identity_errors.append(load_decision)
    return {
        "source_errors": errors,
        "client": client,
        "decision": decision,
        "barrier": {
            "load_calls": len(barrier_load_calls),
            "load_streams_open": len([call for call in barrier_load_calls if call.get("stream_open")]),
            "held": int(barrier.get("held") or 0),
        },
        "cancellation": {
            "load_streams_open": len([call for call in cancellation_load_calls if call.get("stream_open")]),
            "cancelled_call_id": cancelled_call.get("call_id"),
        },
        "upstream_calls": len(calls),
        "upstream_calls_of_the_instance": len(calls),
        "upstream_calls_in_the_run": len(state.get("calls") or []),
        "load_expected": expected_load,
        "load_requests_reached_provider": len(load_calls),
        "load_identities": load_identities,
        "load_results": load_results,
        "load_usage_events": len(load_usage),
        "load_usage_outcomes": sorted(str(event.get("outcome") or "unknown") for event in load_usage),
        "load_admissions": len(load_admits),
        "load_identity_errors": load_identity_errors,
        "admissions_total": len(state.get("admits") or []),
        "consumptions_total": len(state.get("consumes") or []),
        "consumptions_successful_total": len([record for record in (state.get("consumes") or [])
                                              if record.get("status") == 200]),
        "load_streams_completed": len([
            call for call in load_calls
            if call.get("stream_finished") is True and call.get("stream_open") is False
            and call.get("stream_disconnected") is False and call.get("lifecycle") == "completed"
        ]),
        "cancelled_stream_opened": cancelled_call.get("stream_opened") is True,
        "cancelled_stream_open": cancelled_call.get("stream_open") is True,
        "cancelled_stream_finished": cancelled_call.get("stream_finished") is True,
        "cancelled_stream_disconnected": cancelled_call.get("stream_disconnected") is True,
        "provider_identity": (cancelled_call.get("quota_request_id"), cancelled_call.get("quota_attempt")),
        "admission_identity": (admitted.get("request_id"), admitted.get("attempt_number")),
        "usage_identity": (reported.get("request_id"), str(reported.get("attempt"))),
        "usage_events": len(usage),
        "usage_outcomes": outcomes,
        # The decision of the case is one-shot: the Controller consumed it
        # once and admitted one attempt for it. A second consumption or a
        # second admission would mean that the cancellation was paid for
        # twice.
        "consumptions": len(consumes),
        "consumptions_spent": len([r for r in consumes if r.get("status") == 200]),
        "admissions": len(admits),
        "attempt_of_the_admission": admitted.get("attempt", ""),
        "attempt_of_the_usage": reported.get("attempt_id", ""),
        "attempt_number_of_the_admission": admitted.get("attempt_number", ""),
        "attempt_number_of_the_usage": str(reported.get("attempt", "")),
        "usage_decisions": sorted(str(event.get("decision_id") or "") for event in (state.get("usage") or [])),
    }


def conditions(entry, mode):
    """The conditions of the gate of one case.

    Every condition is a fact about the run: the caller went away where it
    claims to have gone away, the call of the attempt has its own provider
    lifecycle, the load was open at the barrier when the cancellation was
    confirmed, and every load call finished successfully.
    """
    client = entry["client"]
    checks = {
        "the proof state was read": not entry["source_errors"],
        "the caller cancelled the request": bool(client.get("cancelled")),
        "the gateway started a successful streaming response":
            200 <= int(client.get("status") or 0) < 300,
        # The provider call of the cancelled request is identified by the
        # request identity that the supported Bifrost path propagates through
        # the admission, the provider and the usage event.
        "the cancelled request made exactly one provider call": entry["upstream_calls"] == 1,
        "the provider stream of the cancelled request was opened": entry["cancelled_stream_opened"],
        "the provider stream of the cancelled request was disconnected":
            entry["cancelled_stream_disconnected"],
        "the provider stream of the cancelled request is no longer open":
            not entry["cancelled_stream_open"] and not entry["cancelled_stream_finished"],
        "exactly the configured load requests reached instance B":
            entry["load_requests_reached_provider"] == entry["load_expected"],
        "every load request had its own identity":
            len(entry["load_identities"]) == entry["load_expected"]
            and all(request_id and attempt for request_id, attempt in entry["load_identities"])
            and entry["provider_identity"] not in entry["load_identities"],
        "every load stream was open at the provider barrier":
            entry["barrier"]["load_calls"] == entry["load_expected"]
            and entry["barrier"]["load_streams_open"] == entry["load_expected"]
            and entry["barrier"]["held"] >= entry["load_expected"],
        "every load stream was still open when the cancellation was confirmed":
            entry["cancellation"]["load_streams_open"] == entry["load_expected"],
        "every load client completed successfully":
            len(entry["load_results"]) == entry["load_expected"]
            and all(result.get("exit_code") == 0 and result.get("terminated") is True
                    for result in entry["load_results"]),
        "every load stream completed at the provider":
            entry["load_streams_completed"] == entry["load_expected"],
        "every load request produced one successful usage event":
            entry["load_usage_events"] == entry["load_expected"]
            and entry["load_usage_outcomes"] == ["SUCCESS"] * entry["load_expected"],
        "every load attempt was admitted once and matches its usage identity":
            entry["load_admissions"] == entry["load_expected"]
            and not entry["load_identity_errors"],
        "every decision of the run was consumed exactly once successfully":
            entry["consumptions_total"] == entry["load_expected"] + 1
            and entry["consumptions_successful_total"] == entry["load_expected"] + 1,
        "every attempt of the run was admitted exactly once":
            entry["admissions_total"] == entry["load_expected"] + 1,
        "no usage event belongs to an unknown decision":
            entry["usage_decisions"] == sorted(
                [entry["decision"]] + ["dec-ubload%d" % index
                                       for index in range(1, entry["load_expected"] + 1)]),
        "the attempt was reported once": entry["usage_events"] == 1,
        "the attempt was reported as a cancellation": entry["usage_outcomes"].get("CANCELLED") == 1,
        # A successful consumption beside a refused retry is still a second
        # attempt to spend the decision, and is not a one-shot consumption.
        "the decision has exactly one successful consumption":
            entry["consumptions"] == 1 and entry["consumptions_spent"] == 1,
        "the attempt was admitted once": entry["admissions"] == 1,
        # The usage event belongs to the attempt that was admitted: the
        # identity of the attempt is the same on both sides of the report.
        "the usage event carries the attempt of the admission":
            bool(entry["attempt_of_the_admission"])
            and entry["attempt_of_the_usage"] == entry["attempt_of_the_admission"]
            and entry["attempt_number_of_the_usage"] == entry["attempt_number_of_the_admission"],
        "the provider, the admission and the usage carry one request identity":
            bool(entry["provider_identity"][0])
            and entry["provider_identity"] == entry["admission_identity"] == entry["usage_identity"],
    }
    if mode == "early":
        checks["the caller left before the first event of the stream"] = bool(
            client.get("closed_before_the_first_event")
        ) and not client.get("sse_events")
        # The caller of the early mode read nothing at all: it looked at the
        # status of the answer and closed the connection without taking a
        # byte of the stream.
        checks["the caller read nothing of the answer"] = int(
            client.get("bytes_received") or 0) == 0
    else:
        checks["the caller left after the first event of the stream"] = bool(
            client.get("closed_after_the_first_event")
        ) and int(client.get("sse_events") or 0) >= 1
    return checks


def build(work, load_expected, image="", digest="", date="", failures=None):
    """The document of the report and the conditions that did not hold.

    The document is the report of the proof: the checks of every case of
    the run and the verdict of the gate. The failures of the harness are
    the conditions of the run itself: a run that did not measure what it
    claims to have measured failed, even if the numbers it did measure
    look right.
    """
    cases = {
        "cancelled_before_the_first_event": case(work, "early", load_expected),
        "cancelled_after_the_first_event": case(work, "mid", load_expected),
    }
    checks = {}
    failed = []
    for name, entry in cases.items():
        mode = "early" if "before" in name else "mid"
        checks[name] = conditions(entry, mode)
        for condition, ok in checks[name].items():
            if not ok:
                failed.append("%s: %s" % (name, condition))
    for reason in failures or []:
        if reason not in failed:
            failed.append(reason)
    document = {
        "issue": 181,
        "date": date,
        "status": "passed" if not failed else "failed",
        "verdict": "GO" if not failed else "NO-GO",
        "failed_conditions": failed,
        # The summary is the part of the report that does not change from one
        # run to the next: the committed fixture is compared with it, so a
        # proof that lost a condition fails the job.
        "summary": {
            "status": "passed" if not failed else "failed",
            "verdict": "GO" if not failed else "NO-GO",
            "checks": {"%s: %s" % (case, condition): ok
                       for case, entry in checks.items()
                       for condition, ok in entry.items()},
        },
        "gate": "a cancelled request leaves no open upstream request",
        "conditions": checks,
        "image": image,
        "digest": digest,
        "upstream": "the upstream double of deploy/bifrost-spike/stub.py with a per-call lifecycle: registered, stream opened, completed or disconnected",
        "load": str(load_expected),
        "cases": cases,
        "semantics": "the caller leaves in the middle of a stream while named load streams are held at the provider: the provider call of the cancelled request is opened and disconnected, every load call is open at the barrier and then completes, and the attempt is reported once with the outcome CANCELLED",
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    return document, failed


def write_report(work, report, image="", digest="", load_expected="", failures=None):
    """Write the report of the run and return it with its failed conditions.

    The report of the run is written where the caller of the proof asked
    for it, and the failed conditions are returned to the caller: the
    report of a failed proof is written too, because the report is the
    evidence of the failure.
    """
    document, failed = build(work, load_expected, image=image, digest=digest,
                             date=os.environ.get("BENCH_DATE", ""), failures=failures)
    directory = os.path.dirname(os.path.abspath(report))
    if directory:
        os.makedirs(directory, exist_ok=True)
    with open(report, "w") as handle:
        handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
    return document, failed


def main():
    work = os.environ["CANCEL_WORK"]
    report = os.environ["CANCEL_REPORT"]
    document, failed = write_report(
        work, report,
        image=os.environ.get("CANCEL_IMAGE", ""),
        digest=os.environ.get("CANCEL_DIGEST", ""),
        load_expected=os.environ.get("CANCEL_LOAD", ""),
    )
    print("wrote", report)
    if failed:
        for reason in failed:
            print("the proof failed: " + reason, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
