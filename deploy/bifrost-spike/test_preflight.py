"""The tests of the contract preflight of the proofs of the image.

The preflight is the answer to a failure that cost a run of the CI: the
comparison of a report with its fixture failed because the report held no
status, and the failure was found after the whole Docker proof had run.
The preflight checks the contract before the proofs run, so the tests
below are about the three ways the contract can break:

  * a producer of a report that does not say the status of its summary;
  * a committed fixture that does not hold the status;
  * a summary that grew a field the fixture does not know.

Every one of them has to fail the preflight, and the preflight of a
repository that holds the contract has to pass.

The fourth fault is the one of a producer that lost a check: the preflight
builds the reports with the checks of the producers themselves and never
with the checks of the fixtures, so a producer that lost a check is found
here instead of after the build of the image.
"""
import importlib.util
import contextlib
import io
import json
import os
import shutil
import sys
import tempfile
import unittest

SPIKE = os.path.dirname(os.path.abspath(__file__))
DEPLOY = os.path.dirname(SPIKE)
REPO = os.path.dirname(DEPLOY)
FIXTURES = os.path.join(REPO, "docs", "fixtures", "bifrost")
sys.path.insert(0, DEPLOY)


def load_module(name, path):
    """The module of the preflight, loaded by its path."""
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


PREFLIGHT = load_module("preflight", os.path.join(SPIKE, "preflight.py"))


class PreflightTest(unittest.TestCase):
    """The contract of the reports of the proofs."""

    def setUp(self):
        self.work = tempfile.mkdtemp(prefix="bifrost-preflight-test-")
        self.addCleanup(shutil.rmtree, self.work, True)

    def fixture(self, name):
        path = os.path.join(FIXTURES, name)
        with open(path, encoding="utf-8") as handle:
            return json.load(handle)

    def test_the_preflight_of_the_repository_passes(self):
        # The proof of the image reads the events of a stream with the client
        # of the locked environment of the proofs. The CI runs this discovery
        # with that environment; a machine without it has nothing to prove
        # here, so the test is skipped instead of failing on an import.
        if importlib.util.find_spec("httpx_sse") is None:
            self.skipTest("the locked environment of the proofs is not installed")
        self.assertEqual(PREFLIGHT.main(), 0)

    def test_a_producer_without_the_status_of_its_summary_fails_the_preflight(self):
        conformance = PREFLIGHT.load_module(
            "preflight_conformance",
            os.path.join(DEPLOY, "bifrost-conformance", "conformance.py"))
        original = conformance.Proof.report_document

        def without_the_status(self):
            document = original(self)
            document["summary"].pop("status")
            return document

        conformance.Proof.report_document = without_the_status
        try:
            with contextlib.redirect_stdout(io.StringIO()):
                report = PREFLIGHT.build_conformance(self.work)
            summary = PREFLIGHT.COMPARE.summary_of(report, require_summary=True)
            with self.assertRaises(ValueError):
                PREFLIGHT.COMPARE.validate_summary_shape(summary)
        finally:
            conformance.Proof.report_document = original

    def test_a_fixture_without_the_status_fails_the_preflight(self):
        path = os.path.join(self.work, "summary.json")
        fixture = self.fixture("conformance-summary.json")
        fixture.pop("status")
        with open(path, "w", encoding="utf-8") as handle:
            json.dump(fixture, handle)
        with self.assertRaises(ValueError):
            PREFLIGHT.check_fixture(path)

    def test_a_summary_with_an_unknown_field_fails_the_preflight(self):
        fixture = self.fixture("conformance-summary.json")
        report = {"summary": dict(fixture, unknown="a field the fixture does not know")}
        summary = PREFLIGHT.COMPARE.summary_of(report, require_summary=True)
        with self.assertRaises(ValueError):
            PREFLIGHT.COMPARE.validate_summary_shape(summary)

    def test_a_producer_that_lost_a_check_fails_the_preflight(self):
        # The check is removed from the set of the checks of the producer
        # itself and not from a report that was built already: the fault of
        # the producer is the fault of the proof, and the preflight has to
        # see it.
        producers = (
            ("preflight_conformance",
             os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")),
            ("preflight_managed_path",
             os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")),
            ("preflight_overlay",
             os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py")),
            ("preflight_image",
             os.path.join(SPIKE, "e2e-published.py")),
        )
        for name, path in producers:
            module = PREFLIGHT.load_module(name, path)
            original = module.expected_checks
            lost = original()[-1]

            def without_one_check(original=original):
                return original()[:-1]

            module.expected_checks = without_one_check
            try:
                errors = io.StringIO()
                with contextlib.redirect_stdout(io.StringIO()):
                    with contextlib.redirect_stderr(errors):
                        self.assertEqual(PREFLIGHT.main(), 1)
                self.assertIn(lost, errors.getvalue())
            finally:
                module.expected_checks = original

    def without_one_emission(self, source, declared):
        """The source of a producer without the emission of one check."""
        lines = source.splitlines(keepends=True)
        for index, line in enumerate(lines):
            stripped = line.strip()
            if not stripped.startswith("self.check(") or not stripped.endswith(")"):
                continue
            if stripped.count("(") != stripped.count(")"):
                continue
            name = stripped[len("self.check("):].split("\"")[1]
            if name not in declared:
                continue
            return "".join(lines[:index] + lines[index + 1:]), name
        raise AssertionError("the producer emits no check of its contract")

    def test_a_producer_that_lost_an_emission_fails_the_preflight(self):
        # The check is removed from the source of the producer: the producer
        # still declares it, and the preflight reads the declaration of the
        # producer against its source.
        producers = (
            ("preflight_conformance",
             os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")),
            ("preflight_managed_path",
             os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")),
            ("preflight_overlay",
             os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py")),
            ("preflight_image",
             os.path.join(SPIKE, "e2e-published.py")),
        )
        for name, path in producers:
            original = PREFLIGHT.load_module(name, path)
            with open(path, encoding="utf-8") as handle:
                source = handle.read()
            patched_source, lost = self.without_one_emission(
                source, set(original.expected_checks()))
            copy = os.path.join(self.work, "patched-%s.py" % name)
            with open(copy, "w", encoding="utf-8") as handle:
                handle.write(patched_source)
            patched = load_module("patched_%s" % name, copy)
            # The paths of the proof are the paths of the repository and not
            # the paths of the copy of the proof.
            for attribute in ("SPIKE", "DEPLOY", "REPO", "BENCH", "CONFIG",
                              "STUB", "HOOK_CLIENT"):
                if hasattr(original, attribute):
                    setattr(patched, attribute, getattr(original, attribute))
            PREFLIGHT.MODULES[name] = patched
            try:
                errors = io.StringIO()
                with contextlib.redirect_stdout(io.StringIO()):
                    with contextlib.redirect_stderr(errors):
                        self.assertEqual(PREFLIGHT.main(), 1)
                self.assertIn(lost, errors.getvalue())
            finally:
                PREFLIGHT.MODULES[name] = original


if __name__ == "__main__":
    unittest.main()
