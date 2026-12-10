"""Pure policy for alias-slice proof: the "chosen alias" is injected into state (simulating Go decision),
so the plugin enforces that only the chosen deployment (for the model group under test) may be used.
"""

from __future__ import annotations

import json
from datetime import UTC, datetime

MAX_FUTURE_SECONDS = 60
NO_STATE = "no_state"
FUTURE_STATE = "future_state"
STALE_STATE = "stale_state"
NO_ELIGIBLE = "no_eligible_candidate"
CHOSEN_NOT_IN_CANDIDATES = "chosen_not_in_candidates"
CHOSEN_REJECTED = "chosen_rejected"
NO_DECISION_ID = "missing_decision_id"
NO_SESSION_ID = "missing_session_id"
DECISION_UNAVAILABLE = "decision_unavailable"


def _timestamp(value: object, name: str) -> datetime:
    try:
        parsed = datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError(name) from exc
    if parsed.tzinfo is None:
        raise ValueError(name)
    return parsed.astimezone(UTC)


def parse_state(raw: object) -> dict:
    if not isinstance(raw, dict):
        raise ValueError("state")
    # Forward-compatible: ignore unknown fields (Go publisher may add diagnostic
    # fields like decision_id/selected_reason_code). The handoff contract requires
    # only version, observed_at, max_age_seconds, chosen_deployment.
    missing = {"version", "observed_at", "max_age_seconds", "chosen_deployment"} - set(raw)
    if missing:
        raise ValueError("missing state field")
    version = raw.get("version")
    if not isinstance(version, int) or isinstance(version, bool) or version <= 0:
        raise ValueError("version")
    observed = _timestamp(raw.get("observed_at"), "observed_at")
    max_age = raw.get("max_age_seconds", 600)
    if not isinstance(max_age, int) or isinstance(max_age, bool) or max_age <= 0:
        raise ValueError("max_age_seconds")
    chosen = raw.get("chosen_deployment")
    if not isinstance(chosen, str) or not chosen:
        raise ValueError("chosen_deployment")
    return {
        "version": version,
        "observed_at": observed,
        "max_age_seconds": max_age,
        "chosen_deployment": chosen,
        "decision_id": raw.get("decision_id") if isinstance(raw.get("decision_id"), str) else "",
        "session_id": raw.get("session_id") if isinstance(raw.get("session_id"), str) else "",
    }


def load_state(text: str) -> dict:
    try:
        raw = json.loads(text)
    except ValueError as exc:
        raise ValueError("state json") from exc
    return parse_state(raw)


def fail_closed(candidates: list[str], reason: str) -> dict:
    """Refuse every candidate with one stable reason."""
    return {
        "selected": None,
        "eligible": [],
        "rejected": {name: [reason] for name in candidates},
        "reasons": [reason],
        "state_version": 0,
    }


def evaluate(state: dict | None, candidates: list[str], now: datetime | None = None) -> dict:
    """Allow only state.chosen_deployment if it is in candidates; else fail closed."""
    now = now or datetime.now(UTC)
    decision = {
        "selected": None,
        "eligible": [],
        "rejected": {},
        "reasons": [],
        "state_version": 0,
    }
    if state is None:
        return fail_closed(candidates, NO_STATE)
    decision["state_version"] = state["version"]
    age = (now - state["observed_at"]).total_seconds()
    if age < -MAX_FUTURE_SECONDS:
        decision["reasons"] = [FUTURE_STATE]
        for name in candidates:
            decision["rejected"][name] = [FUTURE_STATE]
        return decision
    if age > state["max_age_seconds"]:
        decision["reasons"] = [STALE_STATE]
        for name in candidates:
            decision["rejected"][name] = [STALE_STATE]
        return decision
    chosen = state["chosen_deployment"]
    if chosen not in candidates:
        decision["reasons"] = [CHOSEN_NOT_IN_CANDIDATES]
        for name in candidates:
            decision["rejected"][name] = [CHOSEN_NOT_IN_CANDIDATES]
        return decision
    # Enforce: only chosen may be selected (simulates Go-chosen alias locked)
    decision["selected"] = chosen
    decision["eligible"] = [chosen]
    for name in candidates:
        if name != chosen:
            decision["rejected"][name] = [CHOSEN_REJECTED]
    return decision
