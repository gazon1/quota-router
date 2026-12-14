"""The verdict of the canary is a gate, not a report (issue #182).

The report of the canary decides whether the demonstration passed. A check
that accepts every answer it does not understand turns a refusal of the
gateway into a proof of a working path, so the allowed answers are closed
and every one of them is proved here.
"""

import json
import os
import subprocess
import sys
import tempfile
import time
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPORT = os.path.join(REPO, "deploy", "bifrost-rollout", "report.py")

SPOOL = {
    "healthy": True,
    "reason": "ok",
    "pending": 0,
    "dead_letter": 0,
    "corrupt": 0,
    "reservations": 0,
    "storage_errors": 0,
    "recovery_errors": 0,
    "refused": 0,
    "updated_at_unix": int(time.time()),
}
USAGE = {"rows": 1, "attempts": ["1"]}
RECORD_NAME = "resv-canary-outbox-recovery-test-1-20b71f82.json"
RECORD = {
    "name": RECORD_NAME,
    "request_id": "canary-outbox-recovery-test",
    "attempt": 1,
    "sha256": "a" * 64,
    "state": "armed",
}
RECOVERED_USAGE = {"rows": 1, "attempts": ["1"], "outcomes": ["AMBIGUOUS"]}


def run_report(**overrides):
    """Run the report of the canary and return its exit code and its document."""
    environment = dict(os.environ)
    environment.update({
        "CANARY_REPORT": os.path.join(tempfile.mkdtemp(prefix="canary-report-"), "report.json"),
        "CANARY_UNAUTHENTICATED": "401",
        "CANARY_MANAGED": "200",
        "CANARY_OUTCOME": "served",
        "CANARY_SPOOL": json.dumps(SPOOL),
        "CANARY_USAGE_FOR_DECISION": json.dumps(USAGE),
        "CANARY_GATEWAY_AFTER": "0",
        "CANARY_GATEWAY_HEALTH": "healthy",
        "CANARY_LITELLM_AFTER": "200",
        "CANARY_LITELLM_REQUEST": "200",
        "CANARY_CONTROLLER_AFTER": "200",
        "CANARY_VOLUME_FILES": "1",
        "CANARY_VOLUME_PROBE": "1",
        "CANARY_VOLUME_PROBE_AFTER": "1",
        "CANARY_VOLUME_BEFORE": f"canary-probe.json\n{RECORD_NAME}\nstatus.json",
        "CANARY_VOLUME_AFTER": f"canary-probe.json\n{RECORD_NAME}\nstatus.json",
        "CANARY_VOLUME_RECORDS_BEFORE": RECORD_NAME,
        "CANARY_VOLUME_RECORDS_AFTER": RECORD_NAME,
        "CANARY_OUTBOX_RECORD_NAME": RECORD_NAME,
        "CANARY_OUTBOX_RECORD_CREATED": "1",
        "CANARY_OUTBOX_RECORD_BEFORE": json.dumps(RECORD),
        "CANARY_OUTBOX_RECORD_AFTER": json.dumps(RECORD),
        "CANARY_OUTBOX_RECOVERED": "1",
        "CANARY_RECOVERED_SPOOL": json.dumps(SPOOL),
        "CANARY_RECOVERED_USAGE_FOR_DECISION": json.dumps(RECOVERED_USAGE),
        "CANARY_SPOOL_MARKER": "0",
    })
    environment.update({key: str(value) for key, value in overrides.items()})
    run = subprocess.run([sys.executable, REPORT], env=environment, capture_output=True, text=True)
    with open(environment["CANARY_REPORT"]) as handle:
        document = json.load(handle)
    return run.returncode, document


class CanaryReportTest(unittest.TestCase):
    def test_a_served_request_passes(self):
        code, document = run_report()
        self.assertEqual(code, 0, document.get("failed_conditions"))
        self.assertEqual(document["verdict"], "GO")

    def test_a_refusal_of_the_provider_passes(self):
        # The free tier of the provider rate-limits the canary. A refusal of
        # the provider is a refusal of the provider, not a fault of the
        # gateway.
        code, document = run_report(CANARY_OUTCOME="refused_by_the_provider", CANARY_MANAGED="429")
        self.assertEqual(code, 0, document.get("failed_conditions"))

    def test_an_unknown_outcome_fails(self):
        for outcome in ("internal_error", "provider_error", "rejected_by_the_gateway", "", "something_new"):
            with self.subTest(outcome=outcome):
                code, document = run_report(CANARY_OUTCOME=outcome)
                self.assertEqual(code, 1)
                self.assertEqual(document["verdict"], "NO-GO")
                self.assertIn("the managed request was dispatched", document["failed_conditions"])

    def test_the_baseline_must_answer(self):
        for status in (401, 404, 500):
            with self.subTest(status=status):
                code, document = run_report(CANARY_LITELLM_REQUEST=status)
                self.assertEqual(code, 1)
                self.assertIn("the litellm baseline answers the alias request after the stop", document["failed_conditions"])

    def test_the_baseline_outcome_is_closed(self):
        # The baseline is asked with the metadata of a decision, so its answer
        # is the answer of the provider. A served answer and a refusal of the
        # provider pass; a fault of the proxy fails.
        for outcome in ("served", "refused_by_the_provider", "refused_by_the_routing_contract"):
            with self.subTest(outcome=outcome):
                code, document = run_report(CANARY_LITELLM_OUTCOME=outcome, CANARY_LITELLM_REQUEST="200")
                self.assertEqual(code, 0, document.get("failed_conditions"))
        for outcome in ("internal_server_error", "rejected_by_the_gateway", "", "something_new"):
            with self.subTest(outcome=outcome):
                code, document = run_report(CANARY_LITELLM_OUTCOME=outcome, CANARY_LITELLM_REQUEST="500")
                self.assertEqual(code, 1)
                self.assertIn("the litellm baseline answers the alias request after the stop", document["failed_conditions"])

    def test_a_quarantined_file_fails(self):
        spool = dict(SPOOL)
        spool["corrupt"] = 1
        code, document = run_report(CANARY_SPOOL=json.dumps(spool))
        self.assertEqual(code, 1)
        self.assertIn("the spool holds no file it could not read", document["failed_conditions"])

    def test_the_attempt_must_be_on_record_once(self):
        code, document = run_report(CANARY_USAGE_FOR_DECISION=json.dumps({"rows": 0, "attempts": []}))
        self.assertEqual(code, 1)
        self.assertIn("the attempt of the canary is on record once", document["failed_conditions"])

    def test_a_stale_state_of_the_spool_fails(self):
        # A state file of an earlier moment is the state of a gateway that
        # stopped reporting. It is not evidence of a healthy spool.
        spool = dict(SPOOL)
        spool["updated_at_unix"] = int(time.time()) - 3600
        code, document = run_report(CANARY_SPOOL=json.dumps(spool))
        self.assertEqual(code, 1)
        self.assertIn("the state of the spool is fresh", document["failed_conditions"])

    def test_a_state_without_a_moment_fails(self):
        for value in (0, -1, None, "yesterday"):
            with self.subTest(value=value):
                spool = dict(SPOOL)
                spool["updated_at_unix"] = value
                code, document = run_report(CANARY_SPOOL=json.dumps(spool))
                self.assertEqual(code, 1)
                self.assertIn("the state of the spool is fresh", document["failed_conditions"])

    def test_a_state_that_could_not_be_written_fails(self):
        # The marker of a failed write of the state means the file on the disk
        # is the state of an earlier moment.
        code, document = run_report(CANARY_SPOOL_MARKER="1")
        self.assertEqual(code, 1)
        self.assertIn("the state of the spool could be written", document["failed_conditions"])

    def test_a_broken_state_of_the_spool_fails(self):
        code, document = run_report(CANARY_SPOOL="{not json")
        self.assertEqual(code, 1)
        self.assertIn("the spool of the usage events is healthy", document["failed_conditions"])
        self.assertIn("the state of the spool is fresh", document["failed_conditions"])

    def test_an_unhealthy_gateway_fails(self):
        # The health endpoint answers even when the accounting of the
        # gateway is broken: the health check of the container is the
        # evidence of the spool.
        for health in ("unhealthy", "starting", "none", "unknown", ""):
            with self.subTest(health=health):
                code, document = run_report(CANARY_GATEWAY_HEALTH=health)
                self.assertEqual(code, 1)
                self.assertIn("the gateway is healthy", document["failed_conditions"])

    def test_a_pending_reservation_fails(self):
        spool = dict(SPOOL)
        spool["reservations"] = 1
        code, document = run_report(CANARY_SPOOL=json.dumps(spool))
        self.assertEqual(code, 1)
        self.assertIn("the spool holds no reservation", document["failed_conditions"])

    def test_an_unfinished_recovery_fails(self):
        spool = dict(SPOOL)
        spool["recovery_errors"] = 1
        code, document = run_report(CANARY_SPOOL=json.dumps(spool))
        self.assertEqual(code, 1)
        self.assertIn("the recovery of the spool finished", document["failed_conditions"])

    def test_a_refused_record_fails(self):
        # The spool that refused a record is not healthy, whatever the
        # counters of the other states say.
        spool = dict(SPOOL)
        spool["refused"] = 1
        code, document = run_report(CANARY_SPOOL=json.dumps(spool))
        self.assertEqual(code, 1)
        self.assertIn("the spool refused no record", document["failed_conditions"])

    def test_a_state_that_is_not_the_healthy_one_fails(self):
        # The state of the spool carries the code of its state: a spool that
        # is not "ok" is not healthy, even when the counter of the health
        # flag says otherwise.
        for reason in ("backlog", "dead_letter", "corrupt", "uncertain", "storage_error"):
            with self.subTest(reason=reason):
                spool = dict(SPOOL)
                spool["reason"] = reason
                code, document = run_report(CANARY_SPOOL=json.dumps(spool))
                self.assertEqual(code, 1)
                self.assertIn("the state of the spool is the healthy one", document["failed_conditions"])

    def test_a_volume_that_kept_only_the_state_of_the_spool_fails(self):
        # A volume that holds nothing but the state file of the spool does
        # not prove that the data of the gateway survived the rollback: the
        # probe of the rollback is gone.
        code, document = run_report(
            CANARY_VOLUME_PROBE_AFTER="0",
            CANARY_VOLUME_BEFORE="canary-probe.json\nstatus.json",
            CANARY_VOLUME_AFTER="status.json",
        )
        self.assertEqual(code, 1)
        self.assertIn("the volume of the gateway keeps its content after the rollback", document["failed_conditions"])

    def test_a_probe_that_could_not_be_written_fails(self):
        # Without the probe there is no evidence of the content of the
        # volume, so the demonstration cannot prove the rollback.
        code, document = run_report(CANARY_VOLUME_PROBE="0")
        self.assertEqual(code, 1)
        self.assertIn("the volume of the gateway keeps its content after the rollback", document["failed_conditions"])

    def test_a_record_that_is_lost_by_the_rollback_fails(self):
        # A record of the spool that was on the volume before the stop and is
        # gone after it means the rollback took the data of the gateway away.
        code, document = run_report(
            CANARY_VOLUME_RECORDS_BEFORE="event-req-1-1-1a2b3c4d.json",
            CANARY_VOLUME_RECORDS_AFTER="",
            CANARY_VOLUME_BEFORE=f"canary-probe.json\n{RECORD_NAME}\nstatus.json",
            CANARY_VOLUME_AFTER="canary-probe.json\nstatus.json",
            CANARY_OUTBOX_RECORD_AFTER="{}",
        )
        self.assertEqual(code, 1)
        self.assertIn("the records of the spool survive the rollback", document["failed_conditions"])

    def test_empty_records_do_not_prove_the_rollback(self):
        code, document = run_report(
            CANARY_VOLUME_RECORDS_BEFORE="",
            CANARY_VOLUME_RECORDS_AFTER="",
            CANARY_OUTBOX_RECORD_CREATED="0",
            CANARY_OUTBOX_RECORD_BEFORE="{}",
            CANARY_OUTBOX_RECORD_AFTER="{}",
            CANARY_VOLUME_BEFORE="canary-probe.json\nstatus.json",
            CANARY_VOLUME_AFTER="canary-probe.json\nstatus.json",
        )
        self.assertEqual(code, 1)
        self.assertIn("the rollback record was created by the production outbox writer", document["failed_conditions"])
        self.assertIn("the records of the spool survive the rollback", document["failed_conditions"])
        self.assertIn("the rollback record has a valid outbox identity", document["failed_conditions"])

    def test_a_record_with_changed_content_fails(self):
        changed = dict(RECORD)
        changed["sha256"] = "b" * 64
        code, document = run_report(CANARY_OUTBOX_RECORD_AFTER=json.dumps(changed))
        self.assertEqual(code, 1)
        self.assertIn("the content of the rollback record survives the rollback", document["failed_conditions"])

    def test_a_record_with_changed_identity_fails(self):
        changed = dict(RECORD)
        changed["request_id"] = "canary-outbox-other"
        code, document = run_report(CANARY_OUTBOX_RECORD_AFTER=json.dumps(changed))
        self.assertEqual(code, 1)
        self.assertIn("the content of the rollback record survives the rollback", document["failed_conditions"])

    def test_the_reopened_gateway_must_recover_the_record(self):
        code, document = run_report(CANARY_OUTBOX_RECOVERED="0")
        self.assertEqual(code, 1)
        self.assertIn("the reopened gateway recovers the outbox record", document["failed_conditions"])

    def test_the_recovered_record_must_reach_the_controller_once(self):
        for usage in (
            {"rows": 0, "attempts": [], "outcomes": []},
            {"rows": 2, "attempts": ["1"], "outcomes": ["AMBIGUOUS"]},
            {"rows": 1, "attempts": ["1"], "outcomes": ["SUCCESS"]},
        ):
            with self.subTest(usage=usage):
                code, document = run_report(CANARY_RECOVERED_USAGE_FOR_DECISION=json.dumps(usage))
                self.assertEqual(code, 1)
                self.assertIn("the recovered outbox record reaches the controller once", document["failed_conditions"])

    def test_a_state_of_the_spool_that_is_gone_fails(self):
        code, document = run_report(
            CANARY_VOLUME_BEFORE="canary-probe.json\nstatus.json",
            CANARY_VOLUME_AFTER="canary-probe.json",
        )
        self.assertEqual(code, 1)
        self.assertIn("the state of the spool survives the rollback", document["failed_conditions"])


if __name__ == "__main__":
    unittest.main()
