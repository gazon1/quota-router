#!/usr/bin/env python3
"""The fast contract preflight of the proofs of the Bifrost image.

A report of a proof and the committed fixture of that proof are one
contract, and the contract has to hold before the proofs run: a report
that lost its status, or a fixture that lost it, is found by the
comparison at the end of a long Docker proof, and the failure of the
comparison hides the failure that really happened.

So the contract is checked here, in seconds and without Docker:

  * every committed fixture of docs/fixtures/bifrost is checked with the
    contract of compare-report.py: the same summary_of, the same
    check_summary, the same shape;
  * the report of every proof is built through the code of the proof
    itself - the report_document of the conformance, the write_report of
    the managed path, of the overlay, of the image and of the cancellation
    - and the summary it produces is checked with the same contract and
    compared with the fixture.

The reports are built with the checks of the proof itself: every producer
declares the checks of a run that passed, and the preflight asks the
producer for them. The fixture is never the source of the checks of the
report, so the comparison of the preflight is a real one: a producer that
lost a check, a check of the fixture that the producer does not know, a
producer that lost the status of its summary, a summary that grew a field
the fixture does not know and a fixture that lost its status all fail
here, before a single container is started.

The declaration of a producer is read against its source as well: the
source of a producer emits a check as a literal or as a template of a
literal, so a producer that lost the emission of a check it declares is
found here too.

Usage:
  python deploy/bifrost-spike/preflight.py
"""
import ast
import glob
import contextlib
import io
import importlib.util
import json
import os
import shutil
import sys
import tempfile

SPIKE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(SPIKE)
REPO = os.path.dirname(DEPLOY)
FIXTURES = os.path.join(REPO, "docs", "fixtures", "bifrost")
sys.path.insert(0, DEPLOY)


MODULES = {}


def load_module(name, path):
    """The module of a proof, loaded from its path.

    The proofs are scripts and their names carry a dash, so they are
    loaded by their path and not by their name.
    """
    if name in MODULES:
        return MODULES[name]
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    MODULES[name] = module
    return module


COMPARE = load_module("compare_report", os.path.join(SPIKE, "compare-report.py"))


def read_json(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def build_conformance(work):
    """The report of the conformance, built by the proof itself."""
    module = load_module("preflight_conformance",
                         os.path.join(DEPLOY, "bifrost-conformance", "conformance.py"))
    proof = module.Proof("bifrost-image:preflight",
                         os.path.join(work, "conformance-report.json"), module.CONFIG)
    try:
        for name in module.expected_checks():
            proof.check(name, True, "")
        return proof.report_document()
    finally:
        shutil.rmtree(proof.work, ignore_errors=True)


def build_managed_path(work):
    """The report of the managed path, built by the proof itself."""
    module = load_module("preflight_managed_path",
                         os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py"))
    proof = module.Proof("bifrost-image:preflight",
                         os.path.join(work, "managed-path-report.json"))
    try:
        for name in module.expected_checks():
            proof.check(name, True, "")
        return proof.write_report()
    finally:
        shutil.rmtree(proof.work, ignore_errors=True)


def build_overlay(work):
    """The report of the overlay, built by the proof itself."""
    module = load_module("preflight_overlay",
                         os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py"))
    return module.write_report(os.path.join(work, "overlay-report.json"),
                               "bifrost-image:preflight",
                               [{"check": name, "ok": True, "detail": ""}
                                for name in module.expected_checks()])


def build_image(work):
    """The report of the image, built by the proof itself."""
    module = load_module("preflight_image", os.path.join(SPIKE, "e2e-published.py"))
    proof = module.Proof("bifrost-image:preflight", os.path.join(work, "e2e-report.json"))
    try:
        for name in module.expected_checks():
            proof.check(name, True, "")
        return proof.write_report()
    finally:
        shutil.rmtree(proof.work, ignore_errors=True)


def cancellation_measurements(work):
    """The measurements of the cancellation proof.

    The report of the cancellation is built from the measurements of a
    run, so the preflight writes the measurements of a run that passed:
    the caller that goes away before the first event and the caller that
    goes away after it, with one load request beside them. The report the
    proof builds out of them is the report of the proof, not a document
    written by hand.
    """
    for mode, decision in (("early", "dec-u1"), ("mid", "dec-u2")):
        cancelled = {
            "call_id": 1, "instance": "a", "request_id": "req-1",
            "quota_request_id": "req-1", "quota_attempt": "1", "stream": True,
            "lifecycle": "disconnected", "stream_opened": True,
            "stream_open": False, "stream_finished": False,
            "stream_disconnected": True,
        }
        load = {
            "call_id": 2, "instance": "b", "request_id": "load-1",
            "quota_request_id": "load-1", "quota_attempt": "1", "stream": True,
            "lifecycle": "completed", "stream_opened": True,
            "stream_open": False, "stream_finished": True,
            "stream_disconnected": False,
        }
        held = dict(load, lifecycle="open", stream_open=True, stream_finished=False)
        state = {
            "calls": [cancelled, load],
            "admits": [
                {"id": decision, "attempt": "attempt-1", "request_id": "req-1",
                 "attempt_number": "1"},
                {"id": "dec-ubload1", "attempt": "attempt-load-1",
                 "request_id": "load-1", "attempt_number": "1"},
            ],
            "consumes": [
                {"id": decision, "status": 200},
                {"id": "dec-ubload1", "status": 200},
            ],
            "usage": [
                {"decision_id": decision, "request_id": "req-1", "attempt": 1,
                 "attempt_id": "attempt-1", "outcome": "CANCELLED"},
                {"decision_id": "dec-ubload1", "request_id": "load-1", "attempt": 1,
                 "attempt_id": "attempt-load-1", "outcome": "SUCCESS"},
            ],
        }
        client = {
            "cancelled": True, "status": 200,
            "closed_before_the_first_event": mode == "early",
            "closed_after_the_first_event": mode == "mid",
            "sse_events": 0 if mode == "early" else 1,
            "bytes_received": 0 if mode == "early" else 12,
        }
        documents = {
            "client-%s.json" % mode: client,
            "state-%s.json" % mode: state,
            "barrier-%s.json" % mode: {"calls": [held], "held": 1},
            "cancel-%s.json" % mode: {"calls": [held]},
            "load-%s.json" % mode: [{"index": 1, "exit_code": 0, "terminated": True}],
        }
        for name, document in documents.items():
            with open(os.path.join(work, name), "w", encoding="utf-8") as handle:
                json.dump(document, handle)


def build_cancellation(work):
    """The report of the cancellation, built by the proof itself."""
    module = load_module("preflight_cancellation",
                         os.path.join(DEPLOY, "bifrost-bench", "cancel_report.py"))
    measurements = os.path.join(work, "measurements")
    os.makedirs(measurements, exist_ok=True)
    cancellation_measurements(measurements)
    document, failed = module.build(measurements, 1)
    if failed:
        raise ValueError("the measurements of the preflight do not pass: %s"
                         % "; ".join(failed))
    return document


# The proofs of the image and the fixture of every one of them. Every proof
# but the cancellation names the module it is written in: the checks of the
# proof are declared by that module, and the declaration is read against the
# source of the module.
PAIRS = (
    ("conformance", "conformance-summary.json", build_conformance,
     "preflight_conformance",
     os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")),
    ("managed-path", "managed-path-summary.json", build_managed_path,
     "preflight_managed_path",
     os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")),
    ("overlay", "overlay-summary.json", build_overlay,
     "preflight_overlay",
     os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py")),
    ("image", "e2e-image-summary.json", build_image,
     "preflight_image",
     os.path.join(SPIKE, "e2e-published.py")),
    # The report of the cancellation is built from the measurements of a
    # run: the checks of that report are the conditions of the gate and not
    # the checks of a list of a producer.
    ("cancellation", "cancellation-summary.json", build_cancellation, None, None),
)


def check_fixture(path):
    """The fixture holds the contract of a proof: check it and return it."""
    fixture = read_json(path)
    summary = COMPARE.summary_of(fixture)
    COMPARE.check_summary(summary)
    return fixture, summary


def emitted_names(path):
    """The names of the checks that the source of a producer emits.

    A check is emitted by a call of the producer, and the name of the
    check is a literal or a template of a literal: the name of the
    instance or of the pair is added to it by the run itself. The names
    and the templates are read from the source of the producer, so a
    producer that lost the emission of a check does not emit it any more.
    """
    with open(path, encoding="utf-8") as handle:
        tree = ast.parse(handle.read())
    names = []
    templates = []
    for node in ast.walk(tree):
        if not (isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute)
                and node.func.attr == "check" and node.args):
            continue
        first = node.args[0]
        if isinstance(first, ast.Constant) and isinstance(first.value, str):
            names.append(first.value)
        elif (isinstance(first, ast.BinOp) and isinstance(first.op, ast.Mod)
              and isinstance(first.left, ast.Constant)
              and isinstance(first.left.value, str)
              and first.left.value.count("%s") == 1):
            templates.append(first.left.value)
    return names, templates


def emits(name, names, templates):
    """Whether the source of a producer emits the check of that name."""
    if name in names:
        return True
    for template in templates:
        head, _, tail = template.partition("%s")
        if (name.startswith(head) and name.endswith(tail)
                and len(name) >= len(head) + len(tail)):
            return True
    return False


def main():
    work = tempfile.mkdtemp(prefix="bifrost-preflight-")
    problems = []
    try:
        # Every committed fixture holds the contract of a proof.
        fixtures = {}
        for path in sorted(glob.glob(os.path.join(FIXTURES, "*-summary.json"))):
            name = os.path.basename(path)
            try:
                fixture, summary = check_fixture(path)
            except (OSError, ValueError) as error:
                problems.append("the fixture %s does not hold the contract: %s"
                                % (name, error))
                continue
            fixtures[name] = (fixture, summary)
            print("the fixture %s holds the contract: %d checks"
                  % (name, len(summary["checks"])))

        # Every proof builds a report that the comparison of the CI reads.
        for name, fixture_name, builder, module_name, module_path in PAIRS:
            if fixture_name not in fixtures:
                problems.append("the fixture %s is missing" % fixture_name)
                continue
            fixture, fixture_summary = fixtures[fixture_name]
            noise = io.StringIO()
            try:
                # The producers of the reports print every check of the run.
                # The preflight reads the reports, not the log of a run, so
                # the output of a producer is kept for a failure only.
                with contextlib.redirect_stdout(noise):
                    report = builder(work)
                summary = COMPARE.summary_of(report, require_summary=True)
                COMPARE.validate_summary_shape(summary)
            except Exception as error:  # noqa: BLE001 - the preflight reports it
                problems.append("the proof %s does not build a report of the contract: %s"
                                % (name, error))
                if noise.getvalue():
                    problems.append(noise.getvalue()[-2000:])
                continue
            for field in COMPARE.FIXTURE_FIELDS:
                if field == "checks":
                    continue
                if field in fixture_summary and summary.get(field) != fixture_summary[field]:
                    problems.append(
                        "the proof %s says %r: the fixture says %r, the report says %r"
                        % (name, field, fixture_summary[field], summary.get(field)))
            # The checks of the fixture and the checks of the producer are
            # compared in both directions: a check the producer does not
            # know and a check the producer lost are two different faults,
            # and neither of them is read as a pass.
            fixture_checks = set(fixture_summary["checks"])
            producer_checks = set(summary["checks"])
            for check in sorted(fixture_checks - producer_checks):
                problems.append("the check of the fixture of %s is not a check of the proof: %s"
                                % (name, check))
            for check in sorted(producer_checks - fixture_checks):
                problems.append("the check of the proof %s is not in the fixture: %s"
                                % (name, check))
            # The declaration of the producer is read against its source: a
            # producer that lost the emission of a check it declares lost
            # the check, and the preflight has to say so.
            if module_name:
                module = load_module(module_name, module_path)
                emitted, templates = emitted_names(module.__file__)
                for check in sorted(set(module.expected_checks())):
                    if not emits(check, emitted, templates):
                        problems.append(
                            "the proof %s declares the check and its source does not emit it: %s"
                            % (name, check))
            for check in sorted(name for name, ok in summary["checks"].items() if not ok):
                problems.append("the check of %s did not pass: %s" % (name, check))
            print("the proof %s builds the report of the contract: %d checks"
                  % (name, len(summary["checks"])))
    finally:
        shutil.rmtree(work, ignore_errors=True)
    if problems:
        for problem in problems:
            print("the preflight failed: " + problem, file=sys.stderr)
        return 1
    print("the preflight of the proofs of the image passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
