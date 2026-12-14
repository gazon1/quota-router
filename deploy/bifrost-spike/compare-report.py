#!/usr/bin/env python3
"""Compare the summary of a report of a proof with the committed fixture.

The comparison is strict, and it says why it failed:

  * a report that failed never passes the comparison, whatever the fixture
    says;
  * every check of the fixture must be in the report, with the same verdict:
    a proof that lost a check is not the proof the fixture describes;
  * a check of the report that the fixture does not know is an error too: a
    proof that grew a check is not silently accepted, it is reviewed;
  * the fixture is never written by the comparison. The fixture is the
    evidence of a reviewed run, and the CI never updates it: a change of the
    fixture is a change of the repository, and it is reviewed like any other
    change.

Usage:
  compare-report.py <report.json> <fixture.json>
"""
import json
import sys


def load(path):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def main():
    if len(sys.argv) != 3:
        print("usage: compare-report.py <report.json> <fixture.json>", file=sys.stderr)
        return 2
    report = load(sys.argv[1])
    fixture = load(sys.argv[2])
    if report is None:
        print("the report %s is missing or is not a document" % sys.argv[1], file=sys.stderr)
        return 1
    if fixture is None:
        print("the fixture %s is missing or is not a document" % sys.argv[2], file=sys.stderr)
        return 1
    if report.get("status") != "passed":
        print("the report %s is not a passed proof: status %r"
              % (sys.argv[1], report.get("status")), file=sys.stderr)
        return 1
    # The fixture is the summary of the report of a reviewed run, and the
    # report is the whole document: both are read as a summary, so a
    # fixture that holds a whole report is read as well.
    summary = report.get("summary") or report
    expected_summary = fixture.get("summary") or fixture
    checks = summary.get("checks") or {}
    expected = expected_summary.get("checks") or {}
    problems = []
    for name, verdict in expected_summary.items():
        if name == "checks":
            continue
        if summary.get(name) != verdict:
            problems.append("the summary says %r: the fixture says %r, the report says %r"
                            % (name, verdict, summary.get(name)))
    missing = sorted(name for name in expected if name not in checks)
    extra = sorted(name for name in checks if name not in expected)
    changed = sorted(name for name in expected
                     if name in checks and checks[name] != expected[name])
    for name in missing:
        problems.append("the check is missing from the report: %s" % name)
    for name in extra:
        problems.append("the check is not in the fixture: %s" % name)
    for name in changed:
        problems.append("the verdict of the check changed: %s: the fixture says %r, the report says %r"
                        % (name, expected[name], checks[name]))
    if problems:
        for problem in problems:
            print("the report does not match the fixture: " + problem, file=sys.stderr)
        return 1
    print("the report %s matches the fixture %s: %d checks"
          % (sys.argv[1], sys.argv[2], len(checks)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
