#!/usr/bin/env python3
"""The report of the cancellation proof (issue #181).

The measurements come from the run: the client of the cancellation and the
state of the upstream double. The report holds the counts, the statuses and
the digests, and nothing else: no prompt, no answer of the provider and no
credential.

The report is a proof, not a collection of counters: every condition of the
gate is checked, and a condition that does not hold fails the report and the
run. A report that only copies the counters proves nothing.
"""

import json
import os
import sys


def load(path):
    try:
        with open(path) as handle:
            return json.load(handle)
    except Exception:
        return {}


def case(work, mode):
    client = load(os.path.join(work, "client-" + mode + ".json"))
    state = load(os.path.join(work, "state-" + mode + ".json"))
    usage = state.get("usage") or []
    outcomes = {}
    for event in usage:
        outcome = str(event.get("outcome") or "unknown")
        outcomes[outcome] = outcomes.get(outcome, 0) + 1
    return {
        "client": client,
        "upstream_calls": len(state.get("calls") or []),
        "streams_finished_at_the_upstream": state.get("complete", 0),
        "upstream_connections_broken": state.get("disconnects", 0),
        "usage_events": len(usage),
        "usage_outcomes": outcomes,
    }


def conditions(entry, mode):
    """The conditions of the gate of one case.

    Every condition is a fact about the run: the caller went away where it
    claims to have gone away, the upstream saw exactly one request, the
    connection of the upstream broke instead of finishing, and the attempt was
    reported once as a cancellation.
    """
    client = entry["client"]
    checks = {
        "the caller cancelled the request": bool(client.get("cancelled")),
        "the upstream got exactly one request": entry["upstream_calls"] == 1,
        "the connection of the upstream broke": entry["upstream_connections_broken"] >= 1,
        "no stream was left running at the upstream": entry["streams_finished_at_the_upstream"] == 0,
        "the attempt was reported once": entry["usage_events"] == 1,
        "the attempt was reported as a cancellation": entry["usage_outcomes"].get("CANCELLED") == 1,
    }
    if mode == "early":
        checks["the caller left before the first event of the stream"] = bool(
            client.get("closed_before_the_first_event")
        ) and not client.get("sse_events")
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
