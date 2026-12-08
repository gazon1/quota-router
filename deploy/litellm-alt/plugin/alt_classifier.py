"""ClassifierPlugin for the #144 comparison spike: the route-level decision.

The complexity router asks the classifier which tier (which route) the request
belongs to. This classifier applies the same #137 policy to the whole route
set and answers with the tier that holds the chosen deployment, so the
route-level choice is made by the policy and not by the router.
"""
from __future__ import annotations

import json
import os
import time

from spike_policy import evaluate, parse_state

STATE_FILE = os.environ.get("ALT_STATE_FILE", "/alt-out/state.json")
AUDIT_FILE = os.environ.get("ALT_AUDIT_FILE", "/alt-out/audit.jsonl")
TASK_CLASS = os.environ.get("ALT_TASK_CLASS", "routine")
# The tier table: tier name -> the deployments of that route.
TIERS = json.loads(os.environ.get("ALT_TIERS", "{}"))
# "raise" makes the classifier fail the way a broken extension would.
FAIL_MODE = os.environ.get("ALT_CLASSIFIER_FAIL", "")


def _audit(record: dict) -> None:
    try:
        with open(AUDIT_FILE, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
    except OSError:
        pass


def tier_of(deployment: str) -> str | None:
    for tier, deployments in TIERS.items():
        if deployment in deployments:
            return tier
    return None


class AltClassifier:
    """Chooses the tier of the route the policy picks for this request."""

    async def classify(self, context):
        started = time.time()
        metadata = context.metadata or {}
        task_class = metadata.get("task_class")
        task_class = task_class if isinstance(task_class, str) and task_class else TASK_CLASS
        session_id = metadata.get("session_id")
        session_id = session_id if isinstance(session_id, str) else None
        candidates = list(context.candidate_models or [])
        if FAIL_MODE == "raise":
            _audit({"kind": "classify", "started": started, "candidates": candidates,
                    "selected": None, "tier": None, "error": "raise"})
            raise RuntimeError("classifier failure mode")
        try:
            with open(STATE_FILE, encoding="utf-8") as handle:
                state = parse_state(json.load(handle))
            decision = evaluate(state, candidates, task_class, None, session_id=session_id)
        except Exception as exc:  # noqa: BLE001 - a broken snapshot must not pick a route
            decision = {"selected": None, "eligible": [], "reasons": [type(exc).__name__]}
        selected = decision["selected"]
        tier = tier_of(selected) if selected else None
        _audit({"kind": "classify", "started": started, "candidates": candidates,
                "selected": selected, "tier": tier, "reasons": decision["reasons"],
                "task_class": task_class, "session_id": session_id})
        return tier


classifier = AltClassifier()
