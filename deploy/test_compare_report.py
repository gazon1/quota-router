"""The fixtures of the proofs are refreshed deliberately (issue #223).

The fixture is the contract of a proof: the CI compares the report of a run
with the fixture in both directions, and it never rewrites the fixture. A
contributor who changes the behaviour of a proof needs a way to see what
changed and a way to write the new fixture, and a contributor who does not
want to change it needs to see the difference too.
"""

import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
COMPARE = os.path.join(REPO, "deploy", "bifrost-spike", "compare-report.py")
FIXTURES = os.path.join(REPO, "docs", "fixtures", "bifrost")

REPORT = {
    "status": "passed",
    "image": "bifrost-image:ci",
    "summary": {
        "status": "passed",
        "checks": {
            "the gateway answers": True,
            "the request without a key is refused": True,
        },
    },
}
FIXTURE = {
    "checks": {
        "the gateway answers": True,
        "the request without a key is refused": True,
    },
    "status": "passed",
}


class CompareReportTest(unittest.TestCase):
    """The comparison is strict in both directions."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        self.write(self.report_path, REPORT)
        self.write(self.fixture_path, FIXTURE)

    def write(self, path, document):
        with open(path, "w", encoding="utf-8") as handle:
            json.dump(document, handle)

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def compare(self):
        return self.run_tool(self.report_path, self.fixture_path)

    def test_a_report_that_matches_the_fixture_passes(self):
        run = self.compare()
        self.assertEqual(run.returncode, 0, run.stderr)

    def test_a_missing_check_fails(self):
        document = json.loads(json.dumps(REPORT))
        del document["summary"]["checks"]["the request without a key is refused"]
        self.write(self.report_path, document)
        run = self.compare()
        self.assertEqual(run.returncode, 1)
        self.assertIn("the check is missing from the report", run.stderr)

    def test_an_unknown_check_fails(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"]["a check nobody knows"] = True
        self.write(self.report_path, document)
        run = self.compare()
        self.assertEqual(run.returncode, 1)
        self.assertIn("the check is not in the fixture", run.stderr)

    def test_a_changed_verdict_fails(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"]["the gateway answers"] = False
        self.write(self.report_path, document)
        run = self.compare()
        self.assertEqual(run.returncode, 1)
        self.assertIn("the verdict of the check changed", run.stderr)

    def test_a_failed_report_never_passes(self):
        document = json.loads(json.dumps(REPORT))
        document["status"] = "failed"
        self.write(self.report_path, document)
        run = self.compare()
        self.assertEqual(run.returncode, 1)
        self.assertIn("is not a passed proof", run.stderr)

    def test_the_failure_names_the_command_that_shows_the_difference(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"]["a check nobody knows"] = True
        self.write(self.report_path, document)
        run = self.compare()
        self.assertEqual(run.returncode, 1)
        self.assertIn("--diff %s %s" % (self.report_path, self.fixture_path), run.stderr)

    def test_the_difference_names_the_added_the_removed_and_the_changed(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"]["the gateway answers"] = False
        document["summary"]["checks"]["a check of the run"] = True
        del document["summary"]["checks"]["the request without a key is refused"]
        self.write(self.report_path, document)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertIn("added:   a check of the run", run.stdout)
        self.assertIn("removed: the request without a key is refused", run.stdout)
        self.assertIn("changed: the gateway answers", run.stdout)

    def test_the_fixture_is_written_from_the_summary_of_the_report(self):
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 0, run.stderr)
        with open(self.fixture_path, encoding="utf-8") as handle:
            written = json.load(handle)
        # The fixture is the summary and not the report: the fields of the
        # report that the summary does not name are the evidence of one run.
        self.assertEqual(written, FIXTURE)
        self.assertNotIn("image", written)

    def test_a_failed_report_writes_no_fixture(self):
        document = json.loads(json.dumps(REPORT))
        document["status"] = "failed"
        self.write(self.report_path, document)
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("is not a passed proof", run.stderr)
        with open(self.fixture_path, encoding="utf-8") as handle:
            self.assertEqual(json.load(handle), FIXTURE)

    def test_a_summary_with_an_unknown_field_writes_no_fixture(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["a field nobody knows"] = 1
        self.write(self.report_path, document)
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("a field nobody knows", run.stderr)
        with open(self.fixture_path, encoding="utf-8") as handle:
            self.assertEqual(json.load(handle), FIXTURE)


class TheWrittenFixtureTest(unittest.TestCase):
    """The written fixture is a rendering, and the rendering is stable."""

    def test_the_fixture_is_written_the_same_way_every_time(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        report = os.path.join(directory.name, "report.json")
        with open(report, "w", encoding="utf-8") as handle:
            json.dump(REPORT, handle)
        first = os.path.join(directory.name, "first.json")
        second = os.path.join(directory.name, "second.json")
        for path in (first, second):
            run = subprocess.run(
                [sys.executable, COMPARE, "--write", report, path],
                capture_output=True,
                text=True,
            )
            self.assertEqual(run.returncode, 0, run.stderr)
        with open(first, encoding="utf-8") as handle:
            written = handle.read()
        with open(second, encoding="utf-8") as handle:
            self.assertEqual(handle.read(), written)
        self.assertEqual(
            written,
            json.dumps(FIXTURE, indent=2, sort_keys=True) + "\n",
        )


class TheShapeOfTheReportTest(unittest.TestCase):
    """Only a report that holds the contract of a fixture can be written."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump(FIXTURE, handle)
        with open(self.fixture_path, "rb") as handle:
            self.before = handle.read()

    def write(self, path, document):
        with open(path, "w", encoding="utf-8") as handle:
            json.dump(document, handle)

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def write_fixture(self, document):
        self.write(self.report_path, document)
        return self.run_tool("--write", self.report_path, self.fixture_path)

    def fixture_bytes(self):
        with open(self.fixture_path, "rb") as handle:
            return handle.read()

    def assert_the_fixture_is_untouched(self):
        self.assertEqual(self.fixture_bytes(), self.before)

    def test_a_report_that_is_not_an_object_is_refused(self):
        run = self.write_fixture(["not", "an", "object"])
        self.assertEqual(run.returncode, 1)
        self.assertIn("is not a JSON object", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_a_report_without_the_checks_is_refused(self):
        document = json.loads(json.dumps(REPORT))
        del document["summary"]["checks"]
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("the summary holds no checks", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_checks_that_are_not_an_object_are_refused(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"] = "the gateway answers"
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("the checks of the summary are not a JSON object", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_a_summary_without_a_check_is_refused(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"] = {}
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("the summary holds no check", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_a_verdict_that_is_not_a_boolean_is_refused(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"]["the gateway answers"] = "yes"
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("is not a boolean", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_a_status_that_is_not_a_string_is_refused(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["status"] = 1
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("the status of the summary is not a string", run.stderr)
        self.assert_the_fixture_is_untouched()

    def test_a_summary_that_is_not_an_object_is_refused(self):
        document = json.loads(json.dumps(REPORT))
        document["summary"] = "passed"
        run = self.write_fixture(document)
        self.assertEqual(run.returncode, 1)
        self.assertIn("is not a JSON object", run.stderr)
        self.assert_the_fixture_is_untouched()


class TheReportAndTheFixtureTest(unittest.TestCase):
    """The report is the evidence and the fixture is the contract."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        with open(self.report_path, "w", encoding="utf-8") as handle:
            json.dump(REPORT, handle)

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def bytes_of(self, path):
        with open(path, "rb") as handle:
            return handle.read()

    def test_the_report_may_not_be_written_over_itself(self):
        before = self.bytes_of(self.report_path)
        run = self.run_tool("--write", self.report_path, self.report_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("are the same file", run.stderr)
        self.assertEqual(self.bytes_of(self.report_path), before)

    def test_the_report_may_not_be_written_over_itself_through_a_link(self):
        link = os.path.join(self.directory.name, "link.json")
        os.symlink(self.report_path, link)
        before = self.bytes_of(self.report_path)
        run = self.run_tool("--write", self.report_path, link)
        self.assertEqual(run.returncode, 1)
        self.assertIn("are the same file", run.stderr)
        self.assertEqual(self.bytes_of(self.report_path), before)

    def test_the_report_may_not_be_written_over_a_hard_link_of_itself(self):
        link = os.path.join(self.directory.name, "hard.json")
        os.link(self.report_path, link)
        before = self.bytes_of(self.report_path)
        run = self.run_tool("--write", self.report_path, link)
        self.assertEqual(run.returncode, 1)
        self.assertIn("are the same file", run.stderr)
        self.assertEqual(self.bytes_of(self.report_path), before)


class TheAtomicWriteTest(unittest.TestCase):
    """A failed write leaves the old fixture as it was."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        with open(self.report_path, "w", encoding="utf-8") as handle:
            json.dump(REPORT, handle)
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def the_fixture(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump(FIXTURE, handle)

    def the_files_of_the_directory(self):
        return sorted(os.listdir(self.directory.name))

    def test_a_failed_write_leaves_the_fixture_and_no_temporary_file(self):
        self.the_fixture()
        with open(self.fixture_path, "rb") as handle:
            before = handle.read()
        # The write has to fail. A directory that may not be written does it
        # for everybody but a root, and a root may write to it whatever its
        # mode says - so the root gets a name that leaves no room for the
        # temporary file: the fixture is still a legal name, and the
        # temporary file beside it is not.
        if os.geteuid() != 0:
            os.chmod(self.directory.name, 0o555)
            self.addCleanup(os.chmod, self.directory.name, 0o755)
        else:
            limit = os.pathconf(self.directory.name, "PC_NAME_MAX")
            self.fixture_path = os.path.join(self.directory.name, "f" * limit)
            self.the_fixture()
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("was not written", run.stderr)
        with open(self.fixture_path, "rb") as handle:
            self.assertEqual(handle.read(), before)
        # The directory holds the fixture and nothing else: the temporary
        # file of a failed write is not left behind.
        self.assertEqual(
            [name for name in self.the_files_of_the_directory() if name != "report.json"],
            [os.path.basename(self.fixture_path)],
        )

    def test_a_successful_write_leaves_no_temporary_file(self):
        self.the_fixture()
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 0, run.stderr)
        self.assertEqual(
            self.the_files_of_the_directory(),
            ["fixture.json", "report.json"],
        )

    def test_the_diff_does_not_change_the_fixture(self):
        self.the_fixture()
        with open(self.fixture_path, "rb") as handle:
            before = handle.read()
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 0, run.stderr)
        with open(self.fixture_path, "rb") as handle:
            self.assertEqual(handle.read(), before)


class TheTemporaryFileTest(unittest.TestCase):
    """The temporary file of a write that fails is removed.

    The failure cannot be made in the filesystem on every machine, so the
    step that replaces the fixture is the one that is made to fail here.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump(FIXTURE, handle)
        with open(self.fixture_path, "rb") as handle:
            self.before = handle.read()

    def the_module(self):
        spec = importlib.util.spec_from_file_location("compare_report", COMPARE)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def test_the_temporary_file_is_removed_when_the_replace_fails(self):
        module = self.the_module()
        original = module.os.replace

        def fail(temporary, path):
            raise OSError(28, "No space left on device")

        # The patch is scoped: the module holds the os of the interpreter,
        # so a patch that is not undone would leave the os.replace of every
        # test that follows broken.
        with mock.patch.object(module.os, "replace", fail):
            with self.assertRaises(OSError):
                module.write_fixture(self.fixture_path, FIXTURE)
        self.assertIs(module.os.replace, original)
        self.assertEqual(
            sorted(os.listdir(self.directory.name)),
            ["fixture.json"],
        )
        with open(self.fixture_path, "rb") as handle:
            self.assertEqual(handle.read(), self.before)

    def test_the_replace_of_the_process_is_restored_after_the_test(self):
        # The state of the interpreter is the state of every test that runs
        # after this one, so the test that breaks the os of the process has
        # to give it back.
        original = os.replace
        module = self.the_module()

        def fail(temporary, path):
            raise OSError(28, "No space left on device")

        with mock.patch.object(module.os, "replace", fail):
            with self.assertRaises(OSError):
                module.write_fixture(self.fixture_path, FIXTURE)
        self.assertIs(os.replace, original)


class TheFailedCheckTest(unittest.TestCase):
    """A fixture describes a proof that passed, so every check of it is true."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        self.write(self.fixture_path, FIXTURE)
        with open(self.fixture_path, "rb") as handle:
            self.before = handle.read()

    def write(self, path, document):
        with open(path, "w", encoding="utf-8") as handle:
            json.dump(document, handle)

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def report_with(self, checks):
        document = json.loads(json.dumps(REPORT))
        document["summary"]["checks"] = checks
        self.write(self.report_path, document)
        return document

    def fixture_bytes(self):
        with open(self.fixture_path, "rb") as handle:
            return handle.read()

    def test_a_write_refuses_a_report_with_a_failed_check(self):
        self.report_with({"the gateway answers": False,
                          "the request without a key is refused": True})
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("did not pass", run.stderr)
        self.assertIn("the gateway answers", run.stderr)

    def test_a_refused_write_leaves_the_fixture_as_it_was(self):
        self.report_with({"the gateway answers": False,
                          "the request without a key is refused": True})
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertEqual(self.fixture_bytes(), self.before)

    def test_a_refused_write_leaves_no_temporary_file(self):
        self.report_with({"the gateway answers": False,
                          "the request without a key is refused": True})
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertEqual(
            sorted(os.listdir(self.directory.name)),
            ["fixture.json", "report.json"],
        )

    def test_the_comparison_refuses_a_report_and_a_fixture_with_a_failed_check(self):
        # The report and the fixture hold the same failed check: the
        # comparison has nothing to complain about, and the check that did
        # not pass is the reason the run failed.
        failed = {"the gateway answers": False,
                  "the request without a key is refused": True}
        self.report_with(failed)
        self.write(self.fixture_path, {"checks": failed, "status": "passed"})
        run = self.run_tool(self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("did not pass", run.stderr)
        self.assertIn("the gateway answers", run.stderr)

    def test_the_failed_checks_are_named_one_by_one(self):
        failed = {"the gateway answers": False,
                  "the request without a key is refused": False}
        self.report_with(failed)
        run = self.run_tool("--write", self.report_path, self.fixture_path)
        self.assertEqual(run.returncode, 1)
        self.assertIn("the gateway answers", run.stderr)
        self.assertIn("the request without a key is refused", run.stderr)

    def test_the_committed_fixtures_hold_no_failed_check(self):
        # The contract of a proof is a proof that passed: every check of the
        # committed fixtures is true, and the comparison of a report that
        # holds them passes.
        for name in ("e2e-image-summary.json", "cancellation-summary.json",
                     "overlay-summary.json"):
            with self.subTest(fixture=name):
                path = os.path.join(FIXTURES, name)
                with open(path, encoding="utf-8") as handle:
                    fixture = json.load(handle)
                checks = fixture["checks"]
                self.assertTrue(checks)
                self.assertEqual(
                    [check for check, verdict in checks.items() if verdict is not True],
                    [],
                    "a committed fixture holds a check that did not pass",
                )
                report = {"status": "passed",
                          "summary": {"status": fixture["status"],
                                       "checks": checks}}
                if "verdict" in fixture:
                    report["summary"]["verdict"] = fixture["verdict"]
                self.write(self.report_path, report)
                self.write(self.fixture_path, fixture)
                run = self.run_tool(self.report_path, self.fixture_path)
                self.assertEqual(run.returncode, 0, run.stderr)


class TheInputShapeTest(unittest.TestCase):
    """A malformed input is refused, never read as an empty summary."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.report_path = os.path.join(self.directory.name, "report.json")
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        with open(self.report_path, "w", encoding="utf-8") as handle:
            json.dump(REPORT, handle)
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump(FIXTURE, handle)

    def run_tool(self, *arguments):
        return subprocess.run(
            [sys.executable, COMPARE] + list(arguments),
            capture_output=True,
            text=True,
        )

    def write(self, path, document):
        with open(path, "w", encoding="utf-8") as handle:
            json.dump(document, handle)

    def refuse_with_reason(self, run, reason):
        self.assertEqual(run.returncode, 1, run.stderr)
        self.assertIn(reason, run.stderr)
        self.assertNotIn("Traceback", run.stderr)

    def test_a_fixture_that_is_not_an_object_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump([], handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the summary is not a JSON object")

    def test_a_missing_report_is_refused(self):
        missing = os.path.join(self.directory.name, "missing.json")
        run = self.run_tool("--diff", missing, self.fixture_path)
        self.refuse_with_reason(run, "is missing or is not a document")

    def test_a_report_that_is_not_an_object_is_refused_in_diff(self):
        with open(self.report_path, "w", encoding="utf-8") as handle:
            json.dump([], handle)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "is not a JSON object")

    def test_a_missing_fixture_is_refused(self):
        missing = os.path.join(self.directory.name, "missing.json")
        run = self.run_tool(self.report_path, missing)
        self.refuse_with_reason(run, "is missing or is not a document")

    def test_an_invalid_fixture_json_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            handle.write("{")
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "is missing or is not a document")

    def test_a_fixture_with_an_invalid_summary_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"summary": "not an object"}, handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the summary is not a JSON object")

    def test_a_fixture_with_invalid_checks_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"checks": "the checks", "status": "passed"}, handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the checks of the summary are not a JSON object")

    def test_an_empty_fixture_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"checks": {}, "status": "passed"}, handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the summary holds no check")

    def test_a_fixture_with_a_non_boolean_verdict_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"checks": {"a check": "yes"}, "status": "passed"}, handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "is not a boolean")

    def test_a_fixture_with_a_non_string_status_is_refused(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"checks": {"a check": True}, "status": 1}, handle)
        run = self.run_tool(self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the status of the summary is not a string")

    def test_a_report_without_a_summary_is_refused_in_diff(self):
        document = {"status": "passed"}
        self.write(self.report_path, document)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the report holds no summary that is a JSON object")

    def test_a_report_with_an_invalid_summary_is_refused_in_diff(self):
        document = {"status": "passed", "summary": "passed"}
        self.write(self.report_path, document)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the summary is not a JSON object")

    def test_a_report_with_invalid_checks_is_refused_in_diff(self):
        document = {"status": "passed", "summary": {"status": "passed", "checks": "no"}}
        self.write(self.report_path, document)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the checks of the summary are not a JSON object")

    def test_an_invalid_report_json_is_refused_in_diff(self):
        with open(self.report_path, "w", encoding="utf-8") as handle:
            handle.write("{")
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "is missing or is not a document")

    def test_a_fixture_with_an_invalid_summary_is_refused_in_diff(self):
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump({"summary": []}, handle)
        run = self.run_tool("--diff", self.report_path, self.fixture_path)
        self.refuse_with_reason(run, "the summary is not a JSON object")

    def test_check_summary_rejects_a_non_string_check_name(self):
        spec = importlib.util.spec_from_file_location("compare_report", COMPARE)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        with self.assertRaises(ValueError) as raised:
            module.check_summary({"checks": {1: True}, "status": "passed"})
        self.assertIn("the name of a check is not a string", str(raised.exception))


class TheAtomicWriteFailuresTest(unittest.TestCase):
    """Every filesystem step that fails cleans the temporary file."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.fixture_path = os.path.join(self.directory.name, "fixture.json")
        with open(self.fixture_path, "w", encoding="utf-8") as handle:
            json.dump(FIXTURE, handle)

    def the_module(self):
        spec = importlib.util.spec_from_file_location("compare_report", COMPARE)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        return module

    def assert_clean(self, before):
        with open(self.fixture_path, "rb") as handle:
            self.assertEqual(handle.read(), before)
        self.assertEqual(os.listdir(self.directory.name), ["fixture.json"])

    def test_a_failed_fsync_leaves_the_fixture_and_removes_the_temporary_file(self):
        with open(self.fixture_path, "rb") as handle:
            before = handle.read()
        module = self.the_module()

        def fail(*_):
            raise OSError(5, "Input/output error")

        with mock.patch.object(module.os, "fsync", fail):
            with self.assertRaises(OSError):
                module.write_fixture(self.fixture_path, FIXTURE)
        self.assert_clean(before)

    def test_a_failed_chmod_leaves_the_fixture_and_removes_the_temporary_file(self):
        with open(self.fixture_path, "rb") as handle:
            before = handle.read()
        module = self.the_module()

        def fail(*_):
            raise OSError(1, "Operation not permitted")

        with mock.patch.object(module.os, "chmod", fail):
            with self.assertRaises(OSError):
                module.write_fixture(self.fixture_path, FIXTURE)
        self.assert_clean(before)


class CommittedFixturesTest(unittest.TestCase):
    """Every committed summary fixture holds the contract the CI checks."""

    def test_every_summary_fixture_holds_the_fixture_contract(self):
        spec = importlib.util.spec_from_file_location("compare_report", COMPARE)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        names = sorted(name for name in os.listdir(FIXTURES)
                       if name.endswith("-summary.json"))
        self.assertTrue(names)
        for name in names:
            with self.subTest(fixture=name):
                with open(os.path.join(FIXTURES, name), encoding="utf-8") as handle:
                    document = json.load(handle)
                module.check_summary(module.summary_of(document))


if __name__ == "__main__":
    unittest.main()
