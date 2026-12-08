#!/usr/bin/env python3
"""Differential test: the Python policy against the Go corpus.

The corpus is written by the Go implementation (go test ./internal/deployment
-update), so the Go selector stays the oracle. This test reads the same corpus
and fails when the Python policy answers differently: another eligible
deployment, another rejection reason or a different answer to the
no-eligible-deployment case.

Run it with: python3 deploy/litellm-filter/test_filter_policy.py
"""
from __future__ import annotations

import copy
import json
import pathlib
import sys
import unittest
from datetime import datetime
from unittest import mock
from zoneinfo import ZoneInfoNotFoundError

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent / "plugin"))

from filter_policy import (  # noqa: E402
    REQUIRED_CAPABILITY_FIELDS,
    REQUIRED_DEPLOYMENT_FIELDS,
    REQUIRED_HEALTH_FIELDS,
    REQUIRED_QUOTA_FIELDS,
    REQUIRED_SLOT_FIELDS,
    REQUIRED_SNAPSHOT_FIELDS,
    REQUIRED_UNAVAILABLE_FIELDS,
    REQUIRED_WINDOW_FIELDS,
    SnapshotError,
    accept_snapshot,
    filter_deployments,
    group_is_managed,
    group_is_published,
    parse_snapshot,
)

REPO = pathlib.Path(__file__).resolve().parents[2]
CORPUS = REPO / "deploy" / "litellm-filter" / "corpus.json"


def load_cases() -> list[dict]:
    document = json.loads(CORPUS.read_text(encoding="utf-8"))
    if document.get("snapshot_version") != 1:
        raise AssertionError(f"unknown corpus version: {document.get('snapshot_version')}")
    return document["cases"]


def case_by_name(name: str) -> dict:
    """One corpus case, by name."""
    for case in load_cases():
        if case["name"] == name:
            return case
    raise AssertionError(f"the corpus has no case named {name}")


class CorpusParityTest(unittest.TestCase):
    """Every corpus case must get the answer the Go oracle gave."""

    def test_every_case_matches_the_oracle(self) -> None:
        for case in load_cases():
            with self.subTest(case=case["name"]):
                snapshot = parse_snapshot(case["snapshot"])
                now = datetime.fromisoformat(case["now"].replace("Z", "+00:00"))
                request = case["request"]
                capabilities = {key: bool(value) for key, value in request["capabilities"].items()}
                eligible, rejected = filter_deployments(
                    snapshot, case["candidates"], request["task_class"], capabilities, now)
                expected = case["expected"]
                self.assertEqual(eligible, expected["eligible"])
                got = {key: value for key, value in rejected.items() if value != "not_in_snapshot"}
                self.assertEqual(got, expected["rejected"])


class StrictnessTest(unittest.TestCase):
    """A malformed snapshot must be refused, not filtered with."""

    def test_malformed_snapshots_are_refused(self) -> None:
        base = load_cases()[0]["snapshot"]
        broken = [
            ("unknown field", {**base, "surprise": 1}),
            ("missing schema version", {key: value for key, value in base.items()
                                         if key != "snapshot_version"}),
            ("unknown schema version", {**base, "snapshot_version": 2}),
            ("missing deployments", {key: value for key, value in base.items() if key != "deployments"}),
            ("unknown deployment field", {**base, "deployments": [{**base["deployments"][0], "surprise": 1}]}),
            ("unknown quota state", {**base, "deployments": [{**base["deployments"][0],
                                                              "quota": {**base["deployments"][0]["quota"], "state": "MAYBE"}}]}),
            ("unknown health verdict", {**base, "deployments": [{**base["deployments"][0],
                                                                  "health": {**base["deployments"][0]["health"], "verdict": "MAYBE"}}]}),
            ("version is not a number", {**base, "version": "seven"}),
            ("timestamp without a zone", {**base, "observed_at": "2026-12-08T10:00:00"}),
            ("duplicate identity", {**base, "deployments": [base["deployments"][0], base["deployments"][0]]}),
        ]
        for name, document in broken:
            with self.subTest(case=name):
                with self.assertRaises(SnapshotError):
                    parse_snapshot(document)

    def test_non_finite_numbers_are_refused(self) -> None:
        """json accepts NaN and Infinity by default; the contract does not."""
        base = load_cases()[0]["snapshot"]
        deployment = base["deployments"][0]
        broken = [
            ("nan limit", {**base, "deployments": [{**deployment, "quota": {
                **deployment["quota"],
                "windows": [{**deployment["quota"]["windows"][0], "limit": float("nan")}]}}]}),
            ("infinite remaining", {**base, "deployments": [{**deployment, "quota": {
                **deployment["quota"],
                "windows": [{**deployment["quota"]["windows"][0], "remaining": float("inf")}]}}]}),
            ("infinite reserve", {**base, "reserve_fraction": float("inf")}),
        ]
        for name, document in broken:
            with self.subTest(case=name):
                with self.assertRaises(SnapshotError):
                    parse_snapshot(document)

    def test_an_unknown_task_class_is_refused(self) -> None:
        case = load_cases()[0]
        snapshot = parse_snapshot(case["snapshot"])
        now = datetime.fromisoformat(case["now"].replace("Z", "+00:00"))
        with self.assertRaises(SnapshotError):
            filter_deployments(snapshot, case["candidates"], "poetry", {}, now)


class ProfileTest(unittest.TestCase):
    """One instance serves one class, and one class only.

    The plugin applies the profile of the instance to every request, because it
    cannot see the requirements of an individual request. A deployment whose
    alias serves several classes is therefore left out: the instance cannot say
    which of those classes the request belongs to. The Go selector would pick
    such a deployment for a request that names one of its classes, so this is
    a deliberate difference, and it is the safe direction: the deployment is
    left out instead of being filtered with the wrong class.
    """

    def snapshot(self) -> dict:
        case = load_cases()[0]
        snapshot = parse_snapshot(case["snapshot"])
        deployment = snapshot["deployments"][0]
        deployment["tasks"] = ["coding", "routine"]
        return snapshot

    def test_a_multi_class_alias_is_left_out(self) -> None:
        snapshot = self.snapshot()
        now = datetime.fromisoformat(load_cases()[0]["now"].replace("Z", "+00:00"))
        candidates = [snapshot["deployments"][0]["identity"]]
        eligible, rejected = filter_deployments(snapshot, candidates, "coding", {}, now)
        self.assertEqual(eligible, [])
        self.assertEqual(rejected, {candidates[0]: "capability_mismatch"})


class RequiredFieldTest(unittest.TestCase):
    """A field the producer always publishes is required.

    A missing field is not a value the consumer may invent: the reserve
    fraction, for one, decides whether the reserve rule applies at all, and a
    default of zero would turn a hard constraint off instead of refusing the
    document. Every required field is removed in turn here, and every removal
    must be refused.
    """

    def document(self) -> dict:
        """A snapshot that carries every field of the contract."""
        return copy.deepcopy(case_by_name("unavailable_overnight_window")["snapshot"])

    def refuse(self, document: dict, label: str) -> None:
        with self.subTest(case=label):
            with self.assertRaises(SnapshotError):
                parse_snapshot(document)

    def test_every_required_snapshot_field_is_required(self) -> None:
        for field in sorted(REQUIRED_SNAPSHOT_FIELDS):
            document = self.document()
            del document[field]
            self.refuse(document, f"snapshot without {field}")

    def test_every_required_deployment_field_is_required(self) -> None:
        for field in sorted(REQUIRED_DEPLOYMENT_FIELDS):
            document = self.document()
            del document["deployments"][0][field]
            self.refuse(document, f"deployment without {field}")

    def test_every_required_quota_field_is_required(self) -> None:
        for field in sorted(REQUIRED_QUOTA_FIELDS):
            document = self.document()
            del document["deployments"][0]["quota"][field]
            self.refuse(document, f"quota without {field}")

    def test_every_required_health_field_is_required(self) -> None:
        for field in sorted(REQUIRED_HEALTH_FIELDS):
            document = self.document()
            del document["deployments"][0]["health"][field]
            self.refuse(document, f"health without {field}")

    def test_every_required_capability_field_is_required(self) -> None:
        for field in sorted(REQUIRED_CAPABILITY_FIELDS):
            document = self.document()
            del document["deployments"][0]["capabilities"][field]
            self.refuse(document, f"capabilities without {field}")

    def test_every_required_window_field_is_required(self) -> None:
        for field in sorted(REQUIRED_WINDOW_FIELDS):
            document = self.document()
            del document["deployments"][0]["quota"]["windows"][0][field]
            self.refuse(document, f"window without {field}")

    def test_every_required_unavailable_field_is_required(self) -> None:
        for field in sorted(REQUIRED_UNAVAILABLE_FIELDS):
            document = self.document()
            del document["deployments"][0]["unavailable"][field]
            self.refuse(document, f"unavailable without {field}")

    def test_every_required_slot_field_is_required(self) -> None:
        for field in sorted(REQUIRED_SLOT_FIELDS):
            document = self.document()
            del document["deployments"][0]["unavailable"]["windows"][0][field]
            self.refuse(document, f"unavailable window without {field}")

    def test_the_reserve_fraction_is_not_optional(self) -> None:
        """A missing reserve fraction must not turn the reserve off."""
        document = self.document()
        del document["reserve_fraction"]
        self.refuse(document, "a snapshot without the reserve fraction")

    def test_the_quota_windows_are_not_optional(self) -> None:
        """A missing window list must not skip the reserve rule."""
        document = self.document()
        del document["deployments"][0]["quota"]["windows"]
        self.refuse(document, "a quota without windows")

class ValueTest(unittest.TestCase):
    """A value that is not the one the contract names is refused."""

    def document(self) -> dict:
        return copy.deepcopy(case_by_name("unavailable_overnight_window")["snapshot"])

    def refuse(self, document: dict, label: str) -> None:
        with self.subTest(case=label):
            with self.assertRaises(SnapshotError):
                parse_snapshot(document)

    def test_a_boolean_schema_version_is_refused(self) -> None:
        """True equals 1 in Python, and the contract is about the integer 1."""
        document = self.document()
        document["snapshot_version"] = True
        self.refuse(document, "a boolean schema version")

    def test_the_max_age_bounds_are_integers(self) -> None:
        for field in ("quota_max_age_seconds", "health_max_age_seconds"):
            for value in (900.5, "900", True, -1):
                document = self.document()
                document[field] = value
                self.refuse(document, f"{field} = {value!r}")

    def test_an_unknown_state_without_a_reason_is_refused(self) -> None:
        document = self.document()
        document["deployments"][0]["quota"]["state"] = "UNKNOWN"
        self.refuse(document, "an unknown state without a reason")

    def test_a_task_class_must_be_a_non_empty_string(self) -> None:
        for tasks in ([""], ["  "], "coding", [1], None):
            document = self.document()
            document["deployments"][0]["tasks"] = tasks
            self.refuse(document, f"tasks = {tasks!r}")


class AvailabilityTest(unittest.TestCase):
    """The recurring window is read strictly, when the document is read.

    A window that cannot be evaluated must not be ignored: the deployment
    inside it would then be served. An unknown zone, an unknown weekday and a
    bound that is not a time of day are therefore refused with the document,
    and the request path never has to decide what an unreadable window means.
    """

    def document(self) -> dict:
        return copy.deepcopy(case_by_name("unavailable_overnight_window")["snapshot"])

    def refuse(self, document: dict, label: str) -> None:
        with self.subTest(case=label):
            with self.assertRaises(SnapshotError):
                parse_snapshot(document)

    def test_an_unknown_timezone_is_refused(self) -> None:
        document = self.document()
        document["deployments"][0]["unavailable"]["timezone"] = "Mars/Olympus"
        self.refuse(document, "an unknown timezone")

    def test_a_missing_timezone_database_is_refused(self) -> None:
        """Without the database the schedule cannot be read, so the document is refused."""
        def no_database(name: str):
            raise ZoneInfoNotFoundError(f"no time zone data: {name}")

        with mock.patch("filter_policy.ZoneInfo", no_database):
            self.refuse(self.document(), "no timezone database")

    def test_a_bound_that_is_not_a_time_of_day_is_refused(self) -> None:
        for start, end in (("9:00", "10:00"), ("24:00", "10:00"), ("09:60", "10:00"),
                           ("0900", "1000"), ("09:00:00", "10:00"), ("09:00", "09:00")):
            document = self.document()
            document["deployments"][0]["unavailable"]["windows"][0]["start"] = start
            document["deployments"][0]["unavailable"]["windows"][0]["end"] = end
            self.refuse(document, f"the window {start}-{end}")

    def test_a_day_must_name_a_weekday(self) -> None:
        for days in ([], ["funday"], [""], "Monday", [1]):
            document = self.document()
            document["deployments"][0]["unavailable"]["windows"][0]["days"] = days
            self.refuse(document, f"the days {days!r}")

    def test_the_window_is_evaluated_in_the_local_zone(self) -> None:
        """The oracle's answer is reproduced, inside and outside the window."""
        case = case_by_name("unavailable_overnight_window")
        snapshot = parse_snapshot(case["snapshot"])
        candidates = case["candidates"]
        inside = datetime.fromisoformat("2026-12-12T21:30:00+00:00")
        eligible, rejected = filter_deployments(snapshot, candidates, "routine", {}, inside)
        self.assertEqual(eligible, [])
        self.assertEqual(rejected, {candidates[0]: "model_unavailable_window"})
        outside = datetime.fromisoformat("2026-12-12T12:00:00+00:00")
        eligible, rejected = filter_deployments(snapshot, candidates, "routine", {}, outside)
        self.assertEqual(eligible, candidates)
        self.assertEqual(rejected, {})


class SnapshotAcceptanceTest(unittest.TestCase):
    """One revision, one content.

    A version that changes what it says is a producer that broke the contract,
    and the consumer refuses it instead of filtering with whichever copy
    arrived last.
    """

    def candidate(self, version: int, remaining: float = 42.0) -> dict:
        document = dict(load_cases()[0]["snapshot"])
        deployment = dict(document["deployments"][0])
        deployment["quota"] = dict(deployment["quota"])
        deployment["quota"]["windows"] = [dict(deployment["quota"]["windows"][0],
                                                 remaining=remaining)]
        document["deployments"] = [deployment]
        document["version"] = version
        return parse_snapshot(document)

    def test_a_newer_version_replaces_the_snapshot(self) -> None:
        seen = self.candidate(1)
        accepted, healthy = accept_snapshot(seen, self.candidate(2), set())
        self.assertTrue(healthy)
        self.assertEqual(accepted["version"], 2)

    def test_the_same_version_with_the_same_content_is_accepted(self) -> None:
        seen = self.candidate(1)
        accepted, healthy = accept_snapshot(seen, self.candidate(1), set())
        self.assertTrue(healthy)
        self.assertEqual(accepted["version"], 1)

    def test_the_same_version_with_another_content_is_refused(self) -> None:
        seen = self.candidate(1)
        accepted, healthy = accept_snapshot(seen, self.candidate(1, remaining=7.0), set())
        self.assertFalse(healthy)
        self.assertIsNone(accepted)

    def test_a_rolled_back_version_is_refused(self) -> None:
        seen = self.candidate(2)
        accepted, healthy = accept_snapshot(seen, self.candidate(1), set())
        self.assertFalse(healthy)
        self.assertIsNone(accepted)

    def test_a_retired_epoch_may_not_come_back(self) -> None:
        seen = self.candidate(1)
        other = self.candidate(1)
        other["producer_epoch"] = "another-epoch"
        accepted, healthy = accept_snapshot(seen, other, {"another-epoch"})
        self.assertFalse(healthy)
        self.assertIsNone(accepted)

    def test_an_older_document_does_not_come_back_after_a_fault(self) -> None:
        """A fetch fault empties the cache, and the revision it had is remembered.

        The plugin holds no snapshot while the controller is unreachable, and
        the document it had is not forgotten: a producer that goes back to an
        older revision after the fault is refused, not served.
        """
        seen = self.candidate(3)
        accepted, healthy = accept_snapshot(seen, self.candidate(2), set())
        self.assertFalse(healthy)
        self.assertIsNone(accepted)

    def test_a_retired_epoch_may_not_return_after_a_fault(self) -> None:
        seen = self.candidate(1)
        other = self.candidate(1)
        other["producer_epoch"] = "another-epoch"
        accepted, healthy = accept_snapshot(seen, other, set())
        self.assertTrue(healthy)
        self.assertEqual(accepted["producer_epoch"], "another-epoch")
        # The epoch the plugin came from was retired when the new one arrived.
        back = self.candidate(2)
        accepted, healthy = accept_snapshot(accepted, back, {"corpus-epoch"})
        self.assertFalse(healthy)
        self.assertIsNone(accepted)


class GroupTest(unittest.TestCase):
    """The fallback boundary is the group Go does not manage."""

    def test_a_group_go_knows_is_managed(self) -> None:
        snapshot = parse_snapshot(load_cases()[0]["snapshot"])
        known = snapshot["deployments"][0]["identity"]
        self.assertTrue(group_is_managed(snapshot, [known]))
        self.assertFalse(group_is_managed(snapshot, ["openai/not-published"]))

    def test_a_group_named_after_a_published_alias_is_managed(self) -> None:
        snapshot = parse_snapshot(load_cases()[0]["snapshot"])
        alias = snapshot["deployments"][0]["alias"]
        self.assertTrue(group_is_published(snapshot, alias))
        self.assertFalse(group_is_published(snapshot, "the-agent-fallback"))


if __name__ == "__main__":
    unittest.main()
