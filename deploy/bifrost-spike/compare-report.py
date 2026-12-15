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

The fixture is the contract of a proof, so a change of it is a change of the
behaviour and not of the bytes. The two commands below make that change
deliberate:

  * --diff prints the difference between the committed fixture and the report
    of a run: the checks that were added, the ones that were removed and the
    ones whose verdict changed;
  * --write writes the fixture of a report. The new fixture is a rendering of
    the proof - the summary of the report and nothing else - and not a
    hand-made document.

The write is deliberate in three more ways: only a report that passed and
whose summary holds the contract of a fixture can be written, the fixture is
replaced in one step (a write that fails leaves the old fixture as it was),
and the report is never written over itself.

The fixture describes a proof that passed, so every check of it is true. A
report with a check that did not pass is refused by the write, and the
comparison refuses it too: a fixture and a report that hold the same failed
check are not a proof of anything, and a fixture that holds it is a contract
of a failure.

Usage:
  compare-report.py <report.json> <fixture.json>
  compare-report.py --diff <report.json> <fixture.json>
  compare-report.py --write <report.json> <fixture.json>
"""
import json
import os
import sys
import tempfile

# The fields a fixture holds. The fixture is the summary of a report and
# nothing else: the other fields of the report are the evidence of one run
# and not the contract of the proof.
FIXTURE_FIELDS = ("checks", "status", "verdict")

# The fields a fixture cannot do without. The committed fixtures hold them
# all: the checks are the proof and the status says the proof passed. The
# verdict is the name of the gate, and a proof without a gate does not have
# one - the cancellation proof has one, the image proof does not.
REQUIRED_FIXTURE_FIELDS = ("checks", "status")


def load(path):
    """The document at the path, or None when it cannot be read."""
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


def summary_of(document, require_summary=False):
    """The summary of a report or of a fixture.

    A document that is not an object, and a summary that is not an object,
    is an error: no document is allowed to become an empty summary.

    A fixture is itself a summary. A report has to name its summary.
    """
    if not isinstance(document, dict):
        raise ValueError("the summary is not a JSON object")
    if "summary" in document:
        summary = document["summary"]
        if not isinstance(summary, dict):
            raise ValueError("the summary is not a JSON object")
        return summary
    if require_summary:
        raise ValueError("the report holds no summary that is a JSON object")
    return document


def validate_summary_shape(summary):
    """Check the shape of a summary without judging the verdicts of checks."""
    if not isinstance(summary, dict):
        raise ValueError("the summary is not a JSON object")
    unknown = sorted(name for name in summary if name not in FIXTURE_FIELDS)
    if unknown:
        raise ValueError(
            "the summary holds fields the fixture does not know: %s" % ", ".join(unknown)
        )
    missing = [name for name in REQUIRED_FIXTURE_FIELDS if name not in summary]
    if missing:
        raise ValueError("the summary holds no %s" % " and no ".join(missing))
    checks = summary["checks"]
    if not isinstance(checks, dict):
        raise ValueError("the checks of the summary are not a JSON object")
    if not checks:
        raise ValueError("the summary holds no check")
    for name, verdict in checks.items():
        if not isinstance(name, str):
            raise ValueError("the name of a check is not a string: %r" % (name,))
        if not isinstance(verdict, bool):
            raise ValueError(
                "the verdict of the check %r is not a boolean: %r" % (name, verdict)
            )
    if not isinstance(summary["status"], str):
        raise ValueError("the status of the summary is not a string: %r" % (summary["status"],))
    if "verdict" in summary and not isinstance(summary["verdict"], str):
        raise ValueError("the verdict of the summary is not a string: %r" % (summary["verdict"],))


def failed_checks(checks):
    """The names of the checks that did not pass.

    The names are sorted, so the message that names them is the same every
    time, and only a verdict that is the boolean false counts: a verdict that
    is not a boolean at all is a shape the summary check refuses.
    """
    if not isinstance(checks, dict):
        return []
    return sorted(name for name, verdict in checks.items() if verdict is False)


def check_summary(summary):
    """The summary is the contract of a fixture: check it before it is used.

    The contract is the one of the committed fixtures: the checks are a
    mapping of a name to a boolean verdict, the status says the proof
    passed, and the verdict is the name of the gate. A summary that does not
    hold that shape describes no proof, and a fixture written from it would
    be a document that looks like a contract and is not one.
    """
    validate_summary_shape(summary)
    checks = summary["checks"]
    if summary["status"] != "passed":
        raise ValueError(
            "the status of the summary is not 'passed': %r" % (summary["status"],)
        )
    failed = failed_checks(checks)
    if failed:
        # The fixture is the contract of a proof that passed: a check that
        # did not pass describes a failure, and a failure written as a
        # contract turns the proof of a run into the promise of the next
        # one.
        raise ValueError(
            "the checks of the summary did not pass: %s" % ", ".join(failed)
        )


def same_file(first, second):
    """Whether two paths are one file.

    The names are not enough: a link and a hard link are one file too, and a
    write over such a pair destroys the report it was made from.
    """
    if os.path.abspath(first) == os.path.abspath(second):
        return True
    try:
        one = os.stat(first)
        two = os.stat(second)
    except OSError:
        return False
    return one.st_dev == two.st_dev and one.st_ino == two.st_ino


def write_fixture(path, rendered):
    """Write the fixture, atomically.

    The whole content is written to a temporary file beside the fixture and
    the fixture is replaced by it in one step, so a write that fails leaves
    the old fixture as it was: a fixture is never half written.
    """
    content = json.dumps(rendered, indent=2, sort_keys=True) + "\n"
    directory = os.path.dirname(os.path.abspath(path))
    handle, temporary = tempfile.mkstemp(
        prefix="." + os.path.basename(path) + ".", dir=directory
    )
    try:
        with os.fdopen(handle, "w", encoding="utf-8") as stream:
            stream.write(content)
            stream.flush()
            os.fsync(stream.fileno())
        # The fixture keeps the permissions it had: a committed fixture is a
        # file of the repository, and a new one gets the permissions of a
        # file anybody may read.
        try:
            mode = os.stat(path).st_mode & 0o777
        except OSError:
            mode = 0o644
        os.chmod(temporary, mode)
        os.replace(temporary, path)
    except BaseException:
        # The temporary file is not left behind: the directory of the
        # fixture holds the fixture and nothing else.
        try:
            os.unlink(temporary)
        except OSError:
            pass
        raise


def render(report):
    """The fixture of a report: the summary, and nothing else.

    A summary with a field the fixture does not know is refused: a field
    that is dropped silently is a field nobody looked at.
    """
    summary = summary_of(report, require_summary=True)
    check_summary(summary)
    return {name: summary[name] for name in FIXTURE_FIELDS if name in summary}


def difference(expected, actual):
    """The lines that tell the two summaries apart."""
    expected_checks = expected["checks"]
    actual_checks = actual["checks"]
    lines = []
    for name in sorted(actual_checks):
        if name not in expected_checks:
            lines.append("added:   %s" % name)
    for name in sorted(expected_checks):
        if name not in actual_checks:
            lines.append("removed: %s" % name)
    for name in sorted(expected_checks):
        if name in actual_checks and expected_checks[name] != actual_checks[name]:
            lines.append("changed: %s: the fixture says %r, the report says %r"
                         % (name, expected_checks[name], actual_checks[name]))
    for name in sorted(set(expected) | set(actual)):
        if name != "checks" and expected.get(name) != actual.get(name):
            lines.append("changed: %s: the fixture says %r, the report says %r"
                         % (name, expected.get(name), actual.get(name)))
    return lines


def main():
    arguments = sys.argv[1:]
    mode = "compare"
    if arguments and arguments[0] in ("--diff", "--write"):
        mode = arguments[0][2:]
        arguments = arguments[1:]
    if len(arguments) != 2:
        print("usage: compare-report.py [--diff|--write] <report.json> <fixture.json>",
              file=sys.stderr)
        return 2
    report_path, fixture_path = arguments
    report = load(report_path)
    if report is None:
        print("the report %s is missing or is not a document" % report_path, file=sys.stderr)
        return 1
    if not isinstance(report, dict):
        print("the report %s is not a JSON object" % report_path, file=sys.stderr)
        return 1
    try:
        summary = summary_of(report, require_summary=True)
    except ValueError as error:
        print(str(error), file=sys.stderr)
        return 1
    fixture = None
    fixture_summary = None
    if not os.path.lexists(fixture_path):
        if mode != "write":
            print("the fixture %s is missing or is not a document" % fixture_path,
                  file=sys.stderr)
            return 1
    else:
        fixture = load(fixture_path)
        if fixture is None:
            print("the fixture %s is missing or is not a document" % fixture_path,
                  file=sys.stderr)
            return 1
        try:
            fixture_summary = summary_of(fixture)
            check_summary(fixture_summary)
        except ValueError as error:
            print(str(error), file=sys.stderr)
            return 1
    if mode == "diff":
        try:
            validate_summary_shape(summary)
        except ValueError as error:
            print(str(error), file=sys.stderr)
            return 1
        if fixture_summary is None:
            print("the fixture %s is missing or is not a document" % fixture_path,
                  file=sys.stderr)
            return 1
        lines = difference(fixture_summary, summary)
        if not lines:
            print("the fixture %s and the report %s are the same: %d checks"
                  % (fixture_path, report_path, len(summary["checks"])))
            return 0
        print("the fixture %s and the report %s differ:" % (fixture_path, report_path))
        for line in lines:
            print(line)
        return 0

    if mode == "write":
        if report.get("status") != "passed":
            print("the report %s is not a passed proof: status %r"
                  % (report_path, report.get("status")), file=sys.stderr)
            return 1
        # The report is the evidence of a run and the fixture is its
        # contract: a write that puts one over the other destroys the
        # evidence and keeps a contract of nothing.
        if same_file(report_path, fixture_path):
            print("the report %s and the fixture %s are the same file: "
                  "the write would destroy the report" % (report_path, fixture_path),
                  file=sys.stderr)
            return 1
        try:
            rendered = render(report)
        except ValueError as error:
            print(str(error), file=sys.stderr)
            return 1
        if rendered.get("status") != "passed":
            print("the summary of the report %s is not a passed proof: status %r"
                  % (report_path, rendered.get("status")), file=sys.stderr)
            return 1
        existing_summary = (
            {"checks": {}, "status": "passed"}
            if fixture_summary is None else fixture_summary
        )
        lines = difference(existing_summary, rendered)
        try:
            write_fixture(fixture_path, rendered)
        except OSError as error:
            # The old fixture is still there: the write is atomic.
            print("the fixture %s was not written: %s" % (fixture_path, error),
                  file=sys.stderr)
            return 1
        print("the fixture %s was written from the report %s: %d checks"
              % (fixture_path, report_path, len(rendered["checks"])))
        for line in lines:
            print(line)
        if not lines:
            print("the fixture did not change")
        return 0

    if report.get("status") != "passed":
        print("the report %s is not a passed proof: status %r"
              % (report_path, report.get("status")), file=sys.stderr)
        return 1
    try:
        validate_summary_shape(summary)
    except ValueError as error:
        print(str(error), file=sys.stderr)
        return 1
    # The fixture is the summary of the report of a reviewed run, and the
    # report is the whole document: both are read as a summary, so a
    # fixture that holds a whole report is read as well.
    expected_summary = fixture_summary
    checks = summary["checks"]
    expected = expected_summary["checks"]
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
        print("run 'python %s --diff %s %s' to see the difference"
              % (sys.argv[0], report_path, fixture_path), file=sys.stderr)
        return 1
    # The report and the fixture hold the same verdicts, so the comparison
    # says nothing: the check that did not pass is the reason the run
    # failed, and a fixture that holds it is a contract of a failure. The
    # comparison refuses it instead of accepting it twice.
    failed = failed_checks(checks)
    failed_fixture = failed_checks(expected)
    if failed or failed_fixture:
        for name in failed:
            print("the report does not match the fixture: the check did not pass: %s"
                  % name, file=sys.stderr)
        for name in failed_fixture:
            print("the report does not match the fixture: the fixture holds a check "
                  "that did not pass: %s" % name, file=sys.stderr)
        return 1
    print("the report %s matches the fixture %s: %d checks"
          % (report_path, fixture_path, len(checks)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
