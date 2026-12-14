"""The tests of the freshness of the spool and of the cleanup of the proofs.

The proof of the recovery of the gateway is a proof about the state of the
spool of the process that runs after the restart: a state that was written
before the restart proves nothing about the new process. The tests below
are about that proof and about the cleanup of the run:

  * a moment that cannot be read is not a moment, and a status of the same
    second as the restart is not a proof of a new process;
  * a deadline that passes without a fresh status is a failure and not the
    status of the process before the restart;
  * a cleanup gives every resource back even when one of them does not come
    free, and a failure of the cleanup is a problem of the report and never
    the reason of the failure of the proof.

The tests wait for a state and never for a delay: the clock of the proof is
a clock of the test, so the deadline of the proof is reached in the test
and not in the wall of the machine.
"""
import importlib.util
import datetime
import os
import shutil
import stat
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from harness import (  # noqa: E402 - the module of the proof sits next to it
    HAS_HTTPX,
    cleanup_steps,
    Observation,
    parse_docker_timestamp,
    Recorder,
    remove_work,
    stop_process,
)


def load_proof():
    """The module of the published proof.

    The name of the file of the proof has a dash in it, so the module is
    loaded by its path and not by its name.
    """
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "e2e-published.py")
    spec = importlib.util.spec_from_file_location("e2e_published", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


PUBLISHED = load_proof()


class FakeClock:
    """A clock of the test: it moves when the proof sleeps."""

    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


class TimestampTest(unittest.TestCase):
    """The moment of the start of the container, as the proof reads it."""

    def test_a_timestamp_of_docker_is_read(self):
        moment = parse_docker_timestamp("2026-12-14T05:27:33.123456789Z")
        self.assertIsNotNone(moment, "the moment of Docker was not read")
        expected = datetime.datetime(2026, 12, 14, 5, 27, 33, tzinfo=datetime.timezone.utc).timestamp()
        self.assertAlmostEqual(expected, moment, delta=1.0)

    def test_a_timestamp_without_a_fraction_is_read(self):
        self.assertIsNotNone(parse_docker_timestamp("2026-12-14T05:27:33Z"))

    def test_a_timestamp_that_is_not_a_timestamp_is_not_a_moment(self):
        self.assertIsNone(parse_docker_timestamp("whenever"))

    def test_a_missing_timestamp_is_not_a_moment(self):
        self.assertIsNone(parse_docker_timestamp(""))
        self.assertIsNone(parse_docker_timestamp(None))


@unittest.skipUnless(HAS_HTTPX, "httpx is not installed: the proof of the image needs it")
class FreshnessTest(unittest.TestCase):
    """The proof that the state of the spool belongs to the new process."""

    def setUp(self):
        self.clock = FakeClock()
        self.proof = PUBLISHED.Proof("image", "", clock=self.clock, sleep=self.clock.sleep)
        self.addCleanup(remove_work, self.proof.work, None)
        self.addCleanup(self.proof.client.close)

    def test_a_moment_that_cannot_be_read_is_not_a_moment(self):
        self.proof.container_started_at = lambda: "whenever"
        self.assertIsNone(self.proof.started_after_restart())
        self.assertTrue(self.proof.recorder.problems,
                        "the moment that could not be read was not a problem of the proof")

    def test_a_missing_moment_is_not_a_moment(self):
        self.proof.container_started_at = lambda: ""
        self.assertIsNone(self.proof.started_after_restart())
        self.assertTrue(self.proof.recorder.problems,
                        "the moment that could not be read was not a problem of the proof")

    def test_the_moment_of_the_start_is_the_second_of_the_start(self):
        self.proof.container_started_at = lambda: "2026-12-14T05:27:33.987654321Z"
        self.assertEqual(int(parse_docker_timestamp("2026-12-14T05:27:33.987654321Z")),
                         self.proof.started_after_restart())

    def test_a_status_of_the_same_second_is_not_a_proof(self):
        after = 1000
        self.assertFalse(self.proof.spool_is_newer({"updated_at_unix": after}, after))

    def test_an_older_status_is_not_a_proof(self):
        self.assertFalse(self.proof.spool_is_newer({"updated_at_unix": 999}, 1000))

    def test_a_status_of_a_later_second_is_a_proof(self):
        self.assertTrue(self.proof.spool_is_newer({"updated_at_unix": 1001}, 1000))

    def test_a_status_without_a_moment_is_not_a_proof(self):
        self.assertFalse(self.proof.spool_is_newer({}, 1000))

    def test_a_status_with_a_moment_that_is_not_a_number_is_not_a_proof(self):
        self.assertFalse(self.proof.spool_is_newer({"updated_at_unix": "1001"}, 1000))
        self.assertFalse(self.proof.spool_is_newer({"updated_at_unix": True}, 1000))

    def test_a_moment_that_is_not_known_proves_nothing(self):
        self.assertFalse(self.proof.spool_is_newer({"updated_at_unix": 1001}, None))

    def test_the_wait_answers_the_status_that_is_fresh(self):
        answers = [Observation(value={"updated_at_unix": 1000}),
                   Observation(value={"updated_at_unix": 1001})]
        self.proof.spool_status = lambda: answers.pop(0)
        observation = self.proof.wait_for_spool(after=1000, timeout=60)
        self.assertTrue(observation.ok, observation.describe())
        self.assertEqual(1001, observation.value["updated_at_unix"])

    def test_the_wait_fails_when_the_status_stays_old(self):
        self.proof.spool_status = lambda: Observation(value={"updated_at_unix": 1000})
        observation = self.proof.wait_for_spool(after=1000, timeout=5)
        self.assertFalse(observation.ok, "the status of the process before the restart was accepted")
        self.assertIn("not written after the start", observation.error)

    def test_the_wait_fails_when_the_status_cannot_be_read(self):
        self.proof.spool_status = lambda: Observation(error="the container is gone")
        observation = self.proof.wait_for_spool(after=1000, timeout=5)
        self.assertFalse(observation.ok)

    def test_the_wait_without_a_moment_answers_the_status_it_reads(self):
        self.proof.spool_status = lambda: Observation(value={"updated_at_unix": 1000})
        observation = self.proof.wait_for_spool(timeout=5)
        self.assertTrue(observation.ok, observation.describe())

    def test_the_proof_fails_on_a_status_that_is_not_fresh(self):
        self.proof.spool_status = lambda: Observation(value={"updated_at_unix": 1000})
        observation = self.proof.wait_for_spool(after=1000, timeout=5)
        self.assertFalse(self.proof.check_spool(" after the restart", observation))
        failed = [entry for entry in self.proof.recorder.checks if not entry["ok"]]
        self.assertTrue(failed, "the proof of the recovery passed on an old status")


class CleanupTest(unittest.TestCase):
    """The cleanup of a proof that failed already."""

    def test_a_failing_step_does_not_stop_the_other_steps(self):
        problems = []
        done = []

        def failing():
            raise OSError("the disk is full")

        cleanup_steps([("the container", failing), ("the ports", lambda: done.append(True))],
                      problems.append)
        self.assertEqual(1, len(problems), "the failure of the cleanup was hidden")
        self.assertTrue(done, "a failing step stopped the other steps")

    def test_the_failures_of_the_cleanup_are_problems_of_the_report(self):
        recorder = Recorder()

        def failing():
            raise OSError("the disk is full")

        cleanup_steps([("the container", failing)], recorder.problem)
        report = recorder.write_report("")
        self.assertEqual("failed", report["status"], "the failure of the cleanup was not in the report")
        self.assertEqual(1, len(report["problems"]))

    def test_the_removal_of_a_directory_that_cannot_be_removed_is_reported(self):
        work = tempfile.mkdtemp(prefix="bifrost-cleanup-")
        inside = os.path.join(work, "the-run")
        os.mkdir(inside)
        os.chmod(work, stat.S_IRUSR | stat.S_IXUSR)
        problems = []
        try:
            remove_work(inside, problems.append)
        finally:
            os.chmod(work, stat.S_IRWXU)
            shutil.rmtree(work, ignore_errors=True)
        self.assertEqual(1, len(problems), "the directory that stayed behind was not reported")

    def test_the_removal_of_a_directory_that_is_not_there_is_not_a_problem(self):
        problems = []
        remove_work(os.path.join(tempfile.gettempdir(), "bifrost-nothing-here"), problems.append)
        self.assertEqual([], problems)

    def test_a_process_that_ended_is_not_a_problem(self):
        class Ended:
            pid = 1

            def poll(self):
                return 0

        problems = []
        stop_process(Ended(), problems.append)
        self.assertEqual([], problems)

    def test_a_process_that_ends_while_it_is_stopped_is_not_a_problem(self):
        class Raced:
            pid = 1

            def __init__(self):
                self.ended = False

            def poll(self):
                return 0 if self.ended else None

            def terminate(self):
                self.ended = True
                raise ProcessLookupError("the process ended")

        problems = []
        stop_process(Raced(), problems.append)
        self.assertEqual([], problems, "a process that ended was reported as a problem")

    def test_a_process_that_cannot_be_stopped_is_a_problem(self):
        class Stuck:
            pid = 1

            def poll(self):
                return None

            def terminate(self):
                raise OSError("the process is not ours")

        problems = []
        stop_process(Stuck(), problems.append)
        self.assertEqual(1, len(problems), "a process that could not be stopped was not reported")


@unittest.skipUnless(HAS_HTTPX, "httpx is not installed: the proof of the image needs it")
class ReportTest(unittest.TestCase):
    """The report of a proof whose cleanup failed."""

    def setUp(self):
        self.work = tempfile.mkdtemp(prefix="bifrost-report-")
        self.addCleanup(shutil.rmtree, self.work, True)
        self.path = os.path.join(self.work, "report.json")

    def test_the_report_is_written_whatever_the_cleanup_did(self):
        proof = PUBLISHED.Proof("image", self.path)
        self.addCleanup(remove_work, proof.work, None)
        self.addCleanup(proof.client.close)

        def failing():
            raise OSError("docker is gone")

        proof.remove_container = failing
        proof.cleanup()
        report = proof.write_report()
        self.assertTrue(os.path.exists(self.path), "the report was not written")
        self.assertEqual("failed", report["status"], "the failure of the cleanup was not in the report")
        self.assertTrue(report["problems"], "the failure of the cleanup was hidden")

    def test_the_failure_of_the_proof_is_not_hidden_by_the_cleanup(self):
        proof = PUBLISHED.Proof("image", self.path)
        self.addCleanup(remove_work, proof.work, None)
        self.addCleanup(proof.client.close)

        def failing():
            raise OSError("docker is gone")

        proof.remove_container = failing
        proof.check("the proof of the recovery", False, "the reason of the failure")
        proof.cleanup()
        report = proof.write_report()
        failed = [entry for entry in report["checks"] if not entry["ok"]]
        self.assertEqual(1, len(failed))
        self.assertEqual("the reason of the failure", failed[0]["detail"])
        self.assertEqual("failed", report["status"])


if __name__ == "__main__":
    unittest.main()
