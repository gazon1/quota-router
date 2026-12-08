#!/usr/bin/env python3
"""Unit tests for the #137 spike policy; stdlib only, no Docker."""
import pathlib
import sys
import unittest
from datetime import datetime, timedelta, timezone

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent / "plugin"))

import spike_policy  # noqa: E402

NOW = datetime(2026, 12, 7, 12, 0, tzinfo=timezone.utc)


def deployment(weekly=None, five=None, status="known", **overrides):
    entry = {"enabled": True, "priority": 10, "task_classes": ["routine", "coding"],
             "health": "healthy", "quota": {"status": status, "windows": {"5h": 100, "weekly": 100}},
             "cooldown_until": None, "excluded_until": None}
    if status == "unknown":
        entry["quota"] = {"status": "unknown", "windows": {}}
    else:
        if five is not None:
            entry["quota"]["windows"]["5h"] = five
        if weekly is not None:
            entry["quota"]["windows"]["weekly"] = weekly
    entry.update(overrides)
    return entry


def state(deployments, **overrides):
    document = {"version": 1, "observed_at": NOW.isoformat(), "max_age_seconds": 60,
                "reserve_fraction": 0.0, "deployments": deployments, "manual_override": None}
    document.update(overrides)
    return spike_policy.parse_state(document)


class ParseStateTest(unittest.TestCase):
    def test_rejects_unknown_fields(self):
        with self.assertRaises(ValueError):
            state({"a": deployment()}, surprise=1)
        with self.assertRaises(ValueError):
            spike_policy.parse_state({"version": 1, "observed_at": NOW.isoformat(),
                                      "deployments": {"a": deployment(unexpected=1)}})

    def test_rejects_bad_versions_and_timestamps(self):
        for bad in (0, -1, True, "1"):
            with self.assertRaises(ValueError):
                state({"a": deployment()}, version=bad)
        with self.assertRaises(ValueError):
            state({"a": deployment()}, observed_at="2026-12-07T12:00:00")

    def test_rejects_out_of_range_windows(self):
        for bad in (-1, 101, float("nan"), True):
            with self.assertRaises(ValueError):
                state({"a": deployment(quota={"status": "known",
                                                "windows": {"5h": bad, "weekly": 100}})})

    def test_rejects_windows_under_an_unknown_quota(self):
        for windows in ({"5h": 100}, {"weekly": 100}, {"5h": 100, "weekly": 100}):
            with self.assertRaises(ValueError):
                state({"a": deployment(quota={"status": "unknown", "windows": windows})})

    def test_rejects_an_unknown_window(self):
        with self.assertRaises(ValueError):
            state({"a": deployment(quota={"status": "known",
                                            "windows": {"5h": 100, "weekly": 100,
                                                        "monthly": 100}})})

    def test_accepts_a_valid_document(self):
        parsed = state({"a": deployment()})
        self.assertEqual(parsed["version"], 1)
        self.assertEqual(parsed["deployments"]["a"]["quota"]["windows"]["5h"], 100.0)


class EvaluateTest(unittest.TestCase):
    def test_priority_orders_the_candidates(self):
        parsed = state({"a": deployment(priority=10), "b": deployment(priority=5)})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertEqual(decision["selected"], "b")

    def test_tie_break_is_stable(self):
        parsed = state({"a": deployment(), "b": deployment()})
        first = spike_policy.evaluate(parsed, ["b", "a"], "routine", now=NOW)
        second = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertEqual(first["selected"], second["selected"])

    def test_disabled_and_incompatible_are_durable_eliminations(self):
        parsed = state({"a": deployment(enabled=False),
                        "b": deployment(task_classes=["reasoning"])})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertEqual(decision["reasons"], [spike_policy.NO_ELIGIBLE_CANDIDATE])
        self.assertIn(spike_policy.DISABLED, decision["rejected"]["a"])
        self.assertIn(spike_policy.TASK_INCOMPATIBLE, decision["rejected"]["b"])

    def test_unknown_quota_is_transient_and_exhausted_quota_is_durable(self):
        unknown = state({"a": deployment(status="unknown")})
        self.assertEqual(spike_policy.hard_failures(unknown, "a", "routine", NOW)[1],
                         [spike_policy.QUOTA_UNKNOWN])
        exhausted = state({"a": deployment(quota={"status": "known",
                                                   "windows": {"5h": 100, "weekly": 0}})})
        self.assertEqual(spike_policy.hard_failures(exhausted, "a", "routine", NOW)[0],
                         [spike_policy.QUOTA_EXHAUSTED])

    def test_the_worst_window_wins(self):
        parsed = state({"a": deployment(weekly=0)})
        decision = spike_policy.evaluate(parsed, ["a"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])

    def test_reserve_only_applies_to_coding_and_reasoning(self):
        parsed = state({"a": deployment(weekly=5)},
                       reserve_fraction=0.1)
        self.assertEqual(spike_policy.evaluate(parsed, ["a"], "routine", now=NOW)["selected"], "a")
        self.assertIsNone(spike_policy.evaluate(parsed, ["a"], "coding", now=NOW)["selected"])

    def test_cooldown_and_schedule_exclusions(self):
        later = (NOW + timedelta(hours=1)).isoformat()
        parsed = state({"a": deployment(cooldown_until=later),
                        "b": deployment(excluded_until=later)})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertIn(spike_policy.COOLDOWN, decision["rejected"]["a"])
        self.assertIn(spike_policy.SCHEDULE_EXCLUSION, decision["rejected"]["b"])

    def test_an_observation_from_the_future_fails_closed(self):
        parsed = state({"a": deployment()},
                       observed_at=(NOW + timedelta(seconds=spike_policy.MAX_FUTURE_SECONDS + 1)
                                    ).isoformat())
        decision = spike_policy.evaluate(parsed, ["a"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertEqual(decision["reasons"], ["future_state"])

    def test_missing_and_stale_state_fail_closed(self):
        decision = spike_policy.evaluate(None, ["a"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertEqual(decision["reasons"], ["no_state"])
        stale = state({"a": deployment()}, observed_at=(NOW - timedelta(hours=1)).isoformat())
        decision = spike_policy.evaluate(stale, ["a"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertEqual(decision["reasons"], ["stale_state"])

    def test_a_viable_pin_is_held_over_the_priority(self):
        parsed = state({"a": deployment(priority=10), "b": deployment(priority=5)})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertEqual(decision["selected"], "a")
        self.assertTrue(decision["affinity_influenced"])

    def test_a_transient_elimination_holds_the_pin_and_a_durable_one_drops_it(self):
        transient = state({"a": deployment(health="unknown"), "b": deployment(priority=5)})
        decision = spike_policy.evaluate(transient, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertEqual(decision["selected"], "a")
        self.assertFalse(decision["affinity_dropped"])

        durable = state({"a": deployment(weekly=0), "b": deployment(priority=5)})
        decision = spike_policy.evaluate(durable, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertEqual(decision["selected"], "b")
        self.assertTrue(decision["affinity_dropped"])

    def test_an_unknown_quota_holds_the_pin_like_the_go_selector(self):
        # An unknown quota is a transient elimination, and the #19 rule is that
        # a session is not moved for missing information: the Go selector
        # holds the pin in the same case (`heldThroughTransient` in
        # internal/routing/affinity.go, the "unknown quota" case of
        # internal/routing/select_test.go).
        parsed = state({"a": deployment(status="unknown"), "b": deployment(priority=5)})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertEqual(decision["selected"], "a")
        self.assertTrue(decision["affinity_influenced"])
        self.assertFalse(decision["affinity_dropped"])

    def test_a_stale_snapshot_fails_closed_even_for_a_pinned_session(self):
        # The spike's snapshot carries one observation time for the whole
        # document, so a stale document is not a transient elimination of one
        # deployment but an unusable global state: it fails closed for every
        # session, pinned or not. The Go selector treats a stale observation
        # as transient and keeps the lease, so this is a limit of the spike
        # design, not a rule of the selector: the ADR says so.
        stale = state({"a": deployment(), "b": deployment(priority=5)},
                      observed_at=(NOW - timedelta(hours=1)).isoformat())
        decision = spike_policy.evaluate(stale, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertEqual(decision["reasons"], ["stale_state"])

    def test_a_session_scoped_override_applies_to_its_session_only(self):
        parsed = state({"a": deployment(priority=10), "b": deployment(priority=5)},
                       manual_override={"deployment": "a", "session_id": "s1"})
        mine = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW, session_id="s1")
        other = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW, session_id="s2")
        self.assertEqual(mine["selected"], "a")
        self.assertEqual(other["selected"], "b")

    def test_a_manual_override_is_applied_and_validated(self):
        parsed = state({"a": deployment(priority=10), "b": deployment(priority=5)},
                       manual_override={"deployment": "a"})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertEqual(decision["selected"], "a")

        invalid = state({"a": deployment(weekly=0), "b": deployment(priority=5)},
                        manual_override={"deployment": "a"})
        decision = spike_policy.evaluate(invalid, ["a", "b"], "routine", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertTrue(decision["manual_override_rejected"])


    def test_an_override_that_conflicts_with_a_viable_lease_is_refused(self):
        # The Go selector refuses an override that names another route than
        # the session's viable lease (`overrideAffinityConflict` in
        # internal/routing/override.go): a session is migrated at a turn
        # boundary, not by an override.
        parsed = state({"a": deployment(priority=10), "b": deployment(priority=5)},
                       manual_override={"deployment": "a"})
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", pinned="b", now=NOW)
        self.assertIsNone(decision["selected"])
        self.assertTrue(decision["manual_override_rejected"])
        self.assertEqual(decision["reasons"], [spike_policy.OVERRIDE_AFFINITY_CONFLICT])

        # The same override is applied when the session holds no lease, and
        # when the lease names the override's own route.
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", now=NOW)
        self.assertEqual(decision["selected"], "a")
        decision = spike_policy.evaluate(parsed, ["a", "b"], "routine", pinned="a", now=NOW)
        self.assertEqual(decision["selected"], "a")

        # A lease that is gone for a durable reason does not block the
        # override: the session has to move anyway.
        gone = state({"a": deployment(priority=10), "b": deployment(weekly=0)},
                     manual_override={"deployment": "a"})
        decision = spike_policy.evaluate(gone, ["a", "b"], "routine", pinned="b", now=NOW)
        self.assertEqual(decision["selected"], "a")


if __name__ == "__main__":
    unittest.main()
