#!/usr/bin/env python3
"""The report of the cancellation proof (issue #181).

The measurements come from the run: the client of the cancellation and the
state of the upstream double. The report holds the counts, the statuses and
the digests, and nothing else: no prompt, no answer of the provider and no
credential.

The report is a proof, not a collection of counters: every condition of the
gate is checked, and a condition that does not hold fails the report and the
run. A report that only copies the counters proves nothing.

The measurement of a case is the measurement of its own attempt: the usage
events of the attempt are the events of its decision, and the calls of the
provider are the calls of the instance of its decision. The requests the
gateway served at the same time do not belong to the attempt, and they must
not be counted as if they did.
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
    try:
        with open(path) as handle:
            return json.load(handle)
    except Exception:
        return {}


def case(work, mode):
    """The measurements of one case of the harness.

    The state of the double is the state after the load of the case ended,
    so the counters of the streams are the counters of the cancelled
    attempt and not the counters of the load.
    """
    client = load(os.path.join(work, "client-" + mode + ".json"))
    state = load(os.path.join(work, "state-" + mode + ".json"))
    decision = DECISIONS[mode]
    calls = [call for call in (state.get("calls") or [])
             if call.get("instance") == INSTANCE]
    other_calls = [call for call in (state.get("calls") or [])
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
    return {
        "client": client,
        "decision": decision,
        "upstream_calls": len(calls),
        "upstream_calls_of_the_instance": len(calls),
        "upstream_calls_in_the_run": len(state.get("calls") or []),
        "other_calls_in_the_run": len(other_calls),
        "load_expected": int(os.environ.get("CANCEL_LOAD", "0") or 0),
        "load_requests_reached_provider": len(other_calls),
        "load_identities": sorted({
            (call.get("quota_request_id"), call.get("quota_attempt")) for call in other_calls
        }),
        "provider_identity": ((calls[0].get("quota_request_id"), calls[0].get("quota_attempt"))
                              if calls else ("", "")),
        "admission_identity": ((admits[0].get("request_id"), admits[0].get("attempt_number"))
                               if admits else ("", "")),
        "usage_identity": ((usage[0].get("request_id"), str(usage[0].get("attempt")))
                           if usage else ("", "")),
        "streams_finished_at_the_upstream": state.get("complete", 0),
        "streams_open_at_the_upstream": state.get("open_streams", 0),
        "upstream_connections_broken": state.get("disconnects", 0),
        "usage_events": len(usage),
        "usage_outcomes": outcomes,
        # The decision of the case is one-shot: the Controller consumed it
        # once and admitted one attempt for it. A second consumption or a
        # second admission would mean that the cancellation was paid for
        # twice.
        "consumptions": len(consumes),
        "consumptions_spent": len([r for r in consumes if r.get("status") == 200]),
        "admissions": len(admits),
        "attempt_of_the_admission": (admits[0].get("attempt") if admits else ""),
        "attempt_of_the_usage": (usage[0].get("attempt_id") if usage else ""),
        "attempt_number_of_the_usage": (str(usage[0].get("attempt")) if usage else ""),
    }


def conditions(entry, mode):
    """The conditions of the gate of one case.

    Every condition is a fact about the run: the caller went away where it
    claims to have gone away, the upstream saw exactly one request of the
    attempt, the connection of the upstream broke instead of finishing, the
    attempt was reported once as a cancellation and no stream of it was
    left running.
    """
    client = entry["client"]
    checks = {
        "the caller cancelled the request": bool(client.get("cancelled")),
        "the upstream got exactly one request": entry["upstream_calls"] == 1,
        # The cancellation is measured while the gateway serves its load.
        # The load has to reach the provider with its own authenticated
        # identities: a refused curl is not evidence of concurrency.
        "the gateway was serving the load at the provider":
            entry["load_requests_reached_provider"] == entry["load_expected"],
        "every load request had its own identity":
            len(entry["load_identities"]) == entry["load_expected"]
            and all(request_id and attempt for request_id, attempt in entry["load_identities"])
            and entry["provider_identity"] not in entry["load_identities"],
        "the connection of the upstream broke": entry["upstream_connections_broken"] >= 1,
        "no stream was left running at the upstream":
            entry["streams_finished_at_the_upstream"] == 0
            and entry["streams_open_at_the_upstream"] == 0,
        "the attempt was reported once": entry["usage_events"] == 1,
        "the attempt was reported as a cancellation": entry["usage_outcomes"].get("CANCELLED") == 1,
        # The decision of the case was spent once: one consumption and one
        # admission. A cancellation that was paid for twice would show two
        # consumptions or two admissions here.
        "the decision was consumed once": entry["consumptions_spent"] == 1,
        "the attempt was admitted once": entry["admissions"] == 1,
        # The usage event belongs to the attempt that was admitted: the
        # identity of the attempt is the same on both sides of the report.
        "the usage event carries the attempt of the admission":
            bool(entry["attempt_of_the_admission"])
            and entry["attempt_of_the_usage"] == entry["attempt_of_the_admission"],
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


def main():
    work = os.environ["CANCEL_WORK"]
    cases = {
        "cancelled_before_the_first_event": case(work, "early"),
        "cancelled_after_the_first_event": case(work, "mid"),
    }
    checks = {}
    failed = []
    for name, entry in cases.items():
        mode = "early" if "before" in name else "mid"
        checks[name] = conditions(entry, mode)
        for condition, ok in checks[name].items():
            if not ok:
                failed.append("%s: %s" % (name, condition))
    document = {
        "issue": 181,
        "date": os.environ.get("BENCH_DATE", ""),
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
        "image": os.environ.get("CANCEL_IMAGE", ""),
        "digest": os.environ.get("CANCEL_DIGEST", ""),
        "upstream": "the upstream double of deploy/bifrost-spike/stub.py: one instance, one key, and a counter of the connections that broke in the middle of a stream",
        "load": os.environ.get("CANCEL_LOAD", ""),
        "cases": cases,
        "semantics": "the caller leaves in the middle of a stream: the gateway closes the upstream request it owns (the upstream counts the broken connection), no stream is left running at the upstream, and the attempt is reported once with the outcome CANCELLED",
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    report = os.environ["CANCEL_REPORT"]
    with open(report, "w") as handle:
        handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
    print("wrote", report)
    if failed:
        for reason in failed:
            print("the proof failed: " + reason, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
