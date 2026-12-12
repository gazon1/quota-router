#!/usr/bin/env python3
"""The report of the cancellation proof (issue #181).

The measurements come from the run: the client of the cancellation and the
state of the upstream double. The report holds the counts, the statuses and
the digests, and nothing else: no prompt, no answer of the provider and no
credential.
"""

import json
import os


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


def main():
    work = os.environ["CANCEL_WORK"]
    document = {
        "issue": 181,
        "date": os.environ.get("BENCH_DATE", ""),
        "status": "measured",
        "gate": "a cancelled request leaves no open upstream request",
        "image": os.environ.get("CANCEL_IMAGE", ""),
        "digest": os.environ.get("CANCEL_DIGEST", ""),
        "upstream": "the upstream double of deploy/bifrost-spike/stub.py: one instance, one key, and a counter of the connections that broke in the middle of a stream",
        "cases": {
            "cancelled_before_the_first_chunk": case(work, "early"),
            "cancelled_after_the_first_chunk": case(work, "mid"),
        },
        "semantics": "the caller leaves in the middle of a stream: the gateway closes the upstream request it owns (the upstream counts the broken connection), no stream is left running at the upstream, and the attempt is reported once with the outcome CANCELLED",
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    report = os.environ["CANCEL_REPORT"]
    with open(report, "w") as handle:
        handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
    print("wrote", report)


if __name__ == "__main__":
    main()
