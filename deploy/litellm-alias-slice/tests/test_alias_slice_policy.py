"""Unit tests for alias-slice policy; no Docker, no LiteLLM."""

from __future__ import annotations

import unittest
from datetime import UTC, datetime, timedelta

import alias_slice_policy as p

NOW = datetime(2026, 12, 9, 12, 0, tzinfo=UTC)
A = "openai/slice-upstream-a"
B = "openai/slice-upstream-b"


def state(chosen=A, version=1, observed_at=NOW, max_age=600):
    return p.parse_state(
        {
            "version": version,
            "observed_at": observed_at.isoformat().replace("+00:00", "Z"),
            "max_age_seconds": max_age,
            "chosen_deployment": chosen,
        }
    )


class ParseStateTest(unittest.TestCase):
    def test_accepts_valid(self):
        s = state()
        self.assertEqual(s["chosen_deployment"], A)
        self.assertEqual(s["version"], 1)

    def test_rejects_missing_chosen(self):
        with self.assertRaises(ValueError):
            p.parse_state({"version": 1, "observed_at": NOW.isoformat(), "max_age_seconds": 60})

    def test_ignores_unknown_fields_forward_compat(self):
        # Go publisher may add diagnostic fields (decision_id, reason codes).
        # Handoff contract requires the 4 core fields; unknown fields are ignored.
        doc = p.parse_state(
            {
                "version": 1,
                "observed_at": NOW.isoformat(),
                "max_age_seconds": 60,
                "chosen_deployment": A,
                "surprise": 1,
                "decision_id": "d1",
                "selected_reason_code": "stable_order",
            }
        )
        self.assertEqual(doc["chosen_deployment"], A)
        self.assertEqual(doc["version"], 1)

    def test_rejects_bad_version(self):
        for bad in (0, -1, True, "1"):
            with self.assertRaises(ValueError):
                p.parse_state(
                    {
                        "version": bad,
                        "observed_at": NOW.isoformat(),
                        "max_age_seconds": 60,
                        "chosen_deployment": A,
                    }
                )

    def test_rejects_naive_timestamp(self):
        with self.assertRaises(ValueError):
            p.parse_state(
                {
                    "version": 1,
                    "observed_at": "2026-12-09T12:00:00",
                    "max_age_seconds": 60,
                    "chosen_deployment": A,
                }
            )


class EvaluateTest(unittest.TestCase):
    def test_selects_chosen_only(self):
        d = p.evaluate(state(chosen=A), [A, B], now=NOW)
        self.assertEqual(d["selected"], A)
        self.assertEqual(d["eligible"], [A])
        self.assertEqual(d["rejected"][B], [p.CHOSEN_REJECTED])
        self.assertNotIn(A, d["rejected"])

    def test_chosen_not_in_candidates_fails_closed(self):
        d = p.evaluate(state(chosen="openai/nope"), [A, B], now=NOW)
        self.assertIsNone(d["selected"])
        self.assertEqual(d["reasons"], [p.CHOSEN_NOT_IN_CANDIDATES])
        self.assertEqual(d["rejected"][A], [p.CHOSEN_NOT_IN_CANDIDATES])

    def test_no_state_fails_closed(self):
        d = p.evaluate(None, [A, B], now=NOW)
        self.assertIsNone(d["selected"])
        self.assertEqual(d["reasons"], [p.NO_STATE])

    def test_stale_state_fails_closed(self):
        stale = state(observed_at=NOW - timedelta(hours=2), max_age=60)
        d = p.evaluate(stale, [A, B], now=NOW)
        self.assertIsNone(d["selected"])
        self.assertEqual(d["reasons"], [p.STALE_STATE])

    def test_future_state_fails_closed(self):
        future = state(observed_at=NOW + timedelta(minutes=10))
        d = p.evaluate(future, [A, B], now=NOW)
        self.assertIsNone(d["selected"])
        self.assertEqual(d["reasons"], [p.FUTURE_STATE])

    def test_small_clock_skew_not_future(self):
        skew = state(observed_at=NOW + timedelta(seconds=10))
        d = p.evaluate(skew, [A, B], now=NOW)
        self.assertEqual(d["selected"], A)

    def test_does_not_mutate_inputs(self):
        s = state()
        candidates = [A, B]
        before = (s.copy(), list(candidates))
        p.evaluate(s, candidates, now=NOW)
        self.assertEqual(s["chosen_deployment"], before[0]["chosen_deployment"])
        self.assertEqual(candidates, before[1])
