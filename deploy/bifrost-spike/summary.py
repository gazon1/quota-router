#!/usr/bin/env python3
"""The section of the summary of a run that belongs to one proof.

The summary of a run of GitHub Actions is what the next person reads
first: it has to say which proof domain failed, what the failure was and
how to reproduce it, without reading the log of the job.

The section is written from the report of the proof, so it says what the
proof measured and not what the workflow hopes it measured. A proof that
left no report says so: a missing report is a fact of the run, and it is
not turned into a verdict.

Usage:
  python deploy/bifrost-spike/summary.py --domain conformance \
    --report conformance-report.json --artifact bifrost-conformance-report \
    --reproduce "bash deploy/run-bifrost-ci.sh conformance"

One call writes one section. A proof that produces more than one report is
written more than once, and every report has its own section: the checks of
the image and the proof of the cancellation are two reports, and a
cancellation that failed is not hidden by an image check that passed.
"""
import argparse
import json
import os
import sys

SPIKE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(SPIKE)
sys.path.insert(0, DEPLOY)

from bifrost_proofs import failure as failure_output  # noqa: E402

FAILED_LIMIT = 20


def read_json(path):
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def failed_of(report):
    """The checks of the report that did not pass, with their detail.

    The detail is redacted before it reaches the summary: the summary of a
    run is published by the run, and a detail that carries a credential
    must not be published with it. The redaction is the one of the shared
    helper of the proofs, so the summary redacts the way every proof does
    and it does not know a rule of its own.
    """
    if not isinstance(report, dict):
        return []
    summary = report.get("summary") if isinstance(report.get("summary"), dict) else {}
    checks = summary.get("checks") if isinstance(summary.get("checks"), dict) else {}
    failed = []
    for name, ok in checks.items():
        if ok is not False:
            continue
        detail = ""
        for entry in report.get("checks") or []:
            if isinstance(entry, dict) and entry.get("check") == name:
                detail = str(entry.get("detail") or "")
                break
        failed.append((name, failure_output.redact(detail)))
    return failed


def section(domain, report, artifact, reproduce, commit, merge):
    """The section of the summary of the run of one proof domain."""
    lines = ["## %s" % domain]
    if report is None:
        lines.append("- verdict: the report of the run is missing")
    else:
        status = report.get("status") or (report.get("summary") or {}).get("status")
        lines.append("- verdict: %s" % (status or "unknown"))
        failed = failed_of(report)
        if failed:
            lines.append("- failed checks:")
            for name, detail in failed[:FAILED_LIMIT]:
                if detail:
                    lines.append("  - %s: %s" % (name, detail[:300]))
                else:
                    lines.append("  - %s" % (name,))
            if len(failed) > FAILED_LIMIT:
                lines.append("  - ... and %d more" % (len(failed) - FAILED_LIMIT))
    if artifact:
        lines.append("- artifact: %s" % artifact)
    if commit:
        lines.append("- commit: %s" % commit)
    if merge:
        lines.append("- merge: %s" % merge)
    if reproduce:
        lines.append("- reproduce: %s" % reproduce)
    lines.append("")
    return chr(10).join(lines)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--domain", required=True, help="the name of the proof domain")
    parser.add_argument("--report", default="", help="the report of the run")
    parser.add_argument("--artifact", default="", help="the artifact of the report")
    parser.add_argument("--reproduce", default="", help="the command that reproduces the proof")
    parser.add_argument("--commit", default="", help="the commit of the run")
    parser.add_argument("--merge", default="", help="the merge commit of the run")
    args = parser.parse_args()
    report = read_json(args.report) if args.report else None
    text = section(args.domain, report, args.artifact, args.reproduce,
                   args.commit, args.merge)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as handle:
            handle.write(text)
            handle.write(chr(10))
    else:
        print(text)
    return 0


if __name__ == "__main__":
    sys.exit(main())
