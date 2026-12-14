#!/usr/bin/env python3
"""The usage rows of one decision of the Controller.

The rows of the Controller carry the rows of every request of the
deployment, so a check of the canary needs the rows of its own decision:
the number of the rows of the decision and the attempts they carry.

The rows are read from the standard input and the decision id is the first
argument. Nothing of the rows is stored but the counts.
"""
import json
import sys


def main():
    decision = sys.argv[1] if len(sys.argv) > 1 else ""
    try:
        document = json.load(sys.stdin)
    except Exception:
        document = []
    if isinstance(document, dict):
        document = document.get("usage", document.get("records", []))
    rows = [row for row in (document or []) if row.get("decision_id") == decision]
    print(json.dumps({
        "rows": len(rows),
        "attempts": sorted({str(row.get("attempt")) for row in rows}),
        "outcomes": sorted({str(row.get("outcome")) for row in rows}),
        "attempt_ids": sorted({str(row.get("attempt_id")) for row in rows}),
        # The identity of the request of every row: a delivery that is
        # made twice has two rows with the same request, and a delivery
        # that belongs to another request has a request that is not the
        # one of the attempt.
        "requests": sorted({str(row.get("request_id")) for row in rows}),
    }))


if __name__ == "__main__":
    main()
