#!/usr/bin/env python3
"""Unit tests for the #142 quota policy; stdlib only, no Docker."""
import pathlib
import sys
import unittest
from datetime import datetime, timezone

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent / "plugin"))

import quota_policy  # noqa: E402


def raw_snapshot(**overrides):
    snap = {
        "producer_epoch": "e1",
        "version": 7,
        "observed_at": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
        "reserve_fraction": 0.1,
        "content_hash": "h",
        "accounts": [
            {"deployment": "a", "status": "known", "priority": 1, "windows": {"5h": 8, "weekly": 50}},
            {"deployment": "b", "status": "known", "priority": 2, "windows": {"5h": 50, "weekly": 50}},
        ],
    }
    snap.update(overrides)
    return snap


class ParseSnapshotTest(unittest.TestCase):
    def test_rejects_non_finite_reserve(self):
        for bad in (float("nan"), float("inf"), -0.1, 1.1, True):
            with self.assertRaises(ValueError):
                quota_policy.parse_snapshot(raw_snapshot(reserve_fraction=bad))

    def test_rejects_non_finite_window(self):
        accounts = [{"deployment": "a", "status": "known", "windows": {"5h": float("nan"), "weekly": 50}}]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(accounts=accounts))

    def test_rejects_duplicate_deployment_and_bad_status(self):
        duplicate = [{"deployment": "a", "status": "known", "windows": {"5h": 1, "weekly": 1}},
                     {"deployment": "a", "status": "known", "windows": {"5h": 1, "weekly": 1}}]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(accounts=duplicate))
        bad_status = [{"deployment": "a", "status": "maybe", "windows": {"5h": 1, "weekly": 1}}]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(accounts=bad_status))

    def test_rejects_unknown_window_name(self):
        accounts = [{"deployment": "a", "status": "known",
                     "windows": {"5h": 1, "weekly": 1, "monthly": 1}}]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(accounts=accounts))

    def test_rejects_unknown_snapshot_field(self):
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(extra="surprise"))

    def test_rejects_unknown_account_field(self):
        accounts = [{"deployment": "a", "status": "known", "priority": 1,
                     "windows": {"5h": 1, "weekly": 1}, "extra": 1}]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw_snapshot(accounts=accounts))

    def test_requires_content_hash(self):
        raw = raw_snapshot()
        del raw["content_hash"]
        with self.assertRaises(ValueError):
            quota_policy.parse_snapshot(raw)

    def test_accepts_valid_snapshot(self):
        parsed = quota_policy.parse_snapshot(raw_snapshot())
        self.assertEqual(parsed["version"], 7)
        self.assertTrue(parsed["content_hash"])
        self.assertEqual(parsed["producer_hash"], "h")

    def test_content_identity_ignores_producer_hash(self):
        fixed = "2026-12-07T12:00:00Z"
        one = quota_policy.parse_snapshot(raw_snapshot(content_hash="producer-one", observed_at=fixed))
        two = quota_policy.parse_snapshot(raw_snapshot(content_hash="producer-two", observed_at=fixed))
        self.assertEqual(one["content_hash"], two["content_hash"])

    def test_content_identity_changes_with_same_version_payload(self):
        fixed = "2026-12-07T12:00:00Z"
        one = quota_policy.parse_snapshot(raw_snapshot(content_hash="same", observed_at=fixed))
        changed = raw_snapshot(content_hash="same", observed_at=fixed)
        changed["accounts"][1]["windows"]["weekly"] = 10
        two = quota_policy.parse_snapshot(changed)
        self.assertNotEqual(one["content_hash"], two["content_hash"])

    def test_content_identity_ignores_account_order(self):
        fixed = "2026-12-07T12:00:00Z"
        forward = raw_snapshot(observed_at=fixed)
        backward = raw_snapshot(observed_at=fixed, accounts=list(reversed(forward["accounts"])))
        self.assertEqual(quota_policy.parse_snapshot(forward)["content_hash"],
                         quota_policy.parse_snapshot(backward)["content_hash"])

    def test_content_identity_normalizes_timestamp_offsets(self):
        zulu = raw_snapshot(observed_at="2026-12-07T12:00:00Z")
        offset = raw_snapshot(observed_at="2026-12-07T15:00:00+03:00")
        self.assertEqual(quota_policy.parse_snapshot(zulu)["content_hash"],
                         quota_policy.parse_snapshot(offset)["content_hash"])


class AcceptTest(unittest.TestCase):
    def snap(self, version, epoch="e1", content_hash=None):
        return {"producer_epoch": epoch, "version": version,
                "content_hash": content_hash or f"h{version}"}

    def test_first_snapshot_is_healthy(self):
        self.assertEqual(quota_policy.accept(None, self.snap(1)), (self.snap(1), True))

    def test_same_epoch_rollback_fails_closed(self):
        self.assertEqual(quota_policy.accept(self.snap(9), self.snap(1)), (None, False))

    def test_repeated_rollback_stays_closed_until_a_newer_version(self):
        seen = self.snap(9)
        for _ in range(3):
            self.assertEqual(quota_policy.accept(seen, self.snap(1)), (None, False))
        recovered = self.snap(10)
        self.assertEqual(quota_policy.accept(seen, recovered), (recovered, True))

    def test_same_version_different_content_fails_closed(self):
        current = self.snap(9, content_hash="one")
        other = self.snap(9, content_hash="two")
        self.assertEqual(quota_policy.accept(current, other), (None, False))

    def test_same_version_same_content_republishes(self):
        current = self.snap(9, content_hash="same")
        self.assertEqual(quota_policy.accept(current, self.snap(9, content_hash="same")),
                         (self.snap(9, content_hash="same"), True))

    def test_new_epoch_may_restart_versions(self):
        current = self.snap(900)
        candidate = self.snap(1, epoch="e2")
        self.assertEqual(quota_policy.accept(current, candidate), (candidate, True))

    def test_retired_epoch_cannot_return(self):
        current = self.snap(1, epoch="e2")
        stale = self.snap(900, epoch="e1")
        self.assertEqual(quota_policy.accept(current, stale, {"e1"}), (None, False))
        self.assertEqual(quota_policy.accept(current, self.snap(2, epoch="e2")),
                         (self.snap(2, epoch="e2"), True))


class EligibleTest(unittest.TestCase):
    def test_reserve_only_applies_to_coding_and_reasoning(self):
        snap = quota_policy.parse_snapshot(raw_snapshot())
        candidates = ["a", "b"]
        self.assertEqual(quota_policy.eligible(snap, candidates, "routine"), ["a", "b"])
        self.assertEqual(quota_policy.eligible(snap, candidates, "coding"), ["b"])
        self.assertEqual(quota_policy.eligible(snap, candidates, "reasoning"), ["b"])

    def test_unknown_task_class_is_ineligible(self):
        snap = quota_policy.parse_snapshot(raw_snapshot())
        self.assertEqual(quota_policy.eligible(snap, ["a", "b"], "admin"), [])

    def test_unknown_status_is_ineligible(self):
        accounts = [{"deployment": "a", "status": "unknown", "priority": 1, "windows": {"5h": 100, "weekly": 100}}]
        snap = quota_policy.parse_snapshot(raw_snapshot(accounts=accounts))
        self.assertEqual(quota_policy.eligible(snap, ["a"], "routine"), [])

    def test_stale_snapshot_is_ineligible(self):
        snap = quota_policy.parse_snapshot(raw_snapshot(observed_at="2020-01-01T00:00:00Z"))
        self.assertEqual(quota_policy.eligible(snap, ["a", "b"], "routine"), [])


if __name__ == "__main__":
    unittest.main()
