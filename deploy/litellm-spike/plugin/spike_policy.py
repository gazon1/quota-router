"""Pure route policy for the #137 in-process routing spike.

No LiteLLM and no network imports: the pinned-Proxy probe mounts this module
next to the plugin and the unit tests load it directly. It implements the
decision order of #17 (hard constraints first, preferences second) over one
immutable snapshot, and it never mutates its input.
"""
from __future__ import annotations

import json
import math
from datetime import datetime, timezone

TASK_CLASSES = ("routine", "coding", "reasoning")
HEALTH_STATES = ("healthy", "degraded", "unavailable", "unknown")
QUOTA_STATES = ("known", "unknown")
WINDOWS = ("5h", "weekly")
RESERVE_TASK_CLASSES = ("coding", "reasoning")
# An observation dated in the future is a clock skew or a broken producer, not
# a fresh observation. The same bound as the #142 policy.
MAX_FUTURE_SECONDS = 60

# Reason codes are stable strings: the same code means the same thing in the
# Go selector and in this spike.
DISABLED = "disabled"
TASK_INCOMPATIBLE = "task_incompatible"
HEALTH_UNAVAILABLE = "health_unavailable"
HEALTH_UNKNOWN = "health_unknown"
QUOTA_UNKNOWN = "quota_unknown"
QUOTA_EXHAUSTED = "quota_exhausted"
QUOTA_RESERVE = "quota_reserve"
COOLDOWN = "cooldown"
SCHEDULE_EXCLUSION = "schedule_exclusion"
SESSION_AFFINITY = "session_affinity"
MANUAL_OVERRIDE_REJECTED = "manual_override_rejected"
OVERRIDE_AFFINITY_CONFLICT = "override_affinity_conflict"
NOT_A_CANDIDATE = "not_a_candidate"
NO_ELIGIBLE_CANDIDATE = "no_eligible_candidate"
FUTURE_STATE = "future_state"

STATE_FIELDS = {"version", "observed_at", "max_age_seconds", "reserve_fraction",
                "deployments", "manual_override"}
DEPLOYMENT_FIELDS = {"enabled", "priority", "task_classes", "health", "quota",
                     "cooldown_until", "excluded_until"}
QUOTA_FIELDS = {"status", "windows"}


def _number(value: object, low: float, high: float) -> bool:
    return (isinstance(value, (int, float)) and not isinstance(value, bool)
            and math.isfinite(value) and low <= value <= high)


def _timestamp(value: object, name: str) -> datetime | None:
    if value is None:
        return None
    try:
        parsed = datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError(name) from exc
    if parsed.tzinfo is None:
        raise ValueError(name)
    return parsed.astimezone(timezone.utc)


def parse_state(raw: object) -> dict:
    """Validate the state document strictly; any malformed field is fatal."""
    if not isinstance(raw, dict):
        raise ValueError("state")
    if set(raw) - STATE_FIELDS:
        raise ValueError("unknown state field")
    version = raw.get("version")
    if not isinstance(version, int) or isinstance(version, bool) or version <= 0:
        raise ValueError("version")
    observed = _timestamp(raw.get("observed_at"), "observed_at")
    if observed is None:
        raise ValueError("observed_at")
    max_age = raw.get("max_age_seconds", 30)
    if not isinstance(max_age, int) or isinstance(max_age, bool) or max_age <= 0:
        raise ValueError("max_age_seconds")
    reserve = raw.get("reserve_fraction", 0.0)
    if not _number(reserve, 0, 1):
        raise ValueError("reserve_fraction")
    deployments = raw.get("deployments")
    if not isinstance(deployments, dict) or not deployments:
        raise ValueError("deployments")
    checked: dict[str, dict] = {}
    for name, entry in deployments.items():
        if not isinstance(name, str) or not name or not isinstance(entry, dict):
            raise ValueError("deployment")
        if set(entry) - DEPLOYMENT_FIELDS:
            raise ValueError("unknown deployment field")
        enabled = entry.get("enabled", True)
        if not isinstance(enabled, bool):
            raise ValueError("enabled")
        priority = entry.get("priority", 0)
        if not isinstance(priority, int) or isinstance(priority, bool) or priority < 0:
            raise ValueError("priority")
        task_classes = entry.get("task_classes", list(TASK_CLASSES))
        if (not isinstance(task_classes, list) or not task_classes
                or any(item not in TASK_CLASSES for item in task_classes)):
            raise ValueError("task_classes")
        health = entry.get("health", "unknown")
        if health not in HEALTH_STATES:
            raise ValueError("health")
        quota = entry.get("quota")
        if not isinstance(quota, dict) or set(quota) - QUOTA_FIELDS:
            raise ValueError("quota")
        status = quota.get("status", "unknown")
        if status not in QUOTA_STATES:
            raise ValueError("quota status")
        windows = quota.get("windows", {})
        if not isinstance(windows, dict):
            raise ValueError("windows")
        if set(windows) - set(WINDOWS):
            # An unknown window is not a window the policy knows how to hold.
            raise ValueError("window")
        if status == "unknown" and windows:
            # An unobserved quota carries no window values at all.
            raise ValueError("window")
        values = {}
        for window in WINDOWS:
            value = windows.get(window)
            if status == "unknown":
                continue
            if not _number(value, 0, 100):
                raise ValueError("window")
            values[window] = float(value)
        checked[name] = {
            "enabled": enabled,
            "priority": priority,
            "task_classes": list(task_classes),
            "health": health,
            "quota": {"status": status, "windows": values},
            "cooldown_until": _timestamp(entry.get("cooldown_until"), "cooldown_until"),
            "excluded_until": _timestamp(entry.get("excluded_until"), "excluded_until"),
        }
    override = raw.get("manual_override")
    if override is not None:
        if not isinstance(override, dict) or set(override) - {"deployment", "session_id"}:
            raise ValueError("manual_override")
        target = override.get("deployment")
        if not isinstance(target, str) or not target:
            raise ValueError("manual_override deployment")
        session = override.get("session_id")
        if session is not None and (not isinstance(session, str) or not session):
            raise ValueError("manual_override session_id")
        override = {"deployment": target, "session_id": session}
    return {"version": version, "observed_at": observed, "max_age_seconds": max_age,
            "reserve_fraction": float(reserve), "deployments": checked,
            "manual_override": override}


def load_state(text: str) -> dict:
    try:
        raw = json.loads(text)
    except ValueError as exc:
        raise ValueError("state json") from exc
    return parse_state(raw)


def hard_failures(state: dict, name: str, task_class: str,
                  now: datetime) -> tuple[list[str], list[str]]:
    """Return the durable and transient eliminations of one deployment."""
    entry = state["deployments"].get(name)
    if entry is None:
        return [NOT_A_CANDIDATE], []
    durable: list[str] = []
    transient: list[str] = []
    if not entry["enabled"]:
        durable.append(DISABLED)
    if task_class not in entry["task_classes"]:
        durable.append(TASK_INCOMPATIBLE)
    if entry["health"] == "unavailable":
        durable.append(HEALTH_UNAVAILABLE)
    elif entry["health"] == "unknown":
        transient.append(HEALTH_UNKNOWN)
    quota = entry["quota"]
    if quota["status"] != "known":
        transient.append(QUOTA_UNKNOWN)
    else:
        windows = quota["windows"]
        if any(value <= 0 for value in windows.values()):
            durable.append(QUOTA_EXHAUSTED)
        elif task_class in RESERVE_TASK_CLASSES and state["reserve_fraction"] > 0:
            floor = 100 * state["reserve_fraction"]
            if any(0 < value <= floor for value in windows.values()):
                durable.append(QUOTA_RESERVE)
    if entry["cooldown_until"] is not None and entry["cooldown_until"] > now:
        durable.append(COOLDOWN)
    if entry["excluded_until"] is not None and entry["excluded_until"] > now:
        durable.append(SCHEDULE_EXCLUSION)
    return durable, transient


def evaluate(state: dict | None, candidates: list[str], task_class: str,
             pinned: str | None = None, now: datetime | None = None,
             session_id: str | None = None) -> dict:
    """Evaluate the candidates against one snapshot and return the decision.

    ``state`` is ``None`` when no usable snapshot exists: the decision is then
    no-route, because missing state must not widen eligibility.
    """
    now = now or datetime.now(timezone.utc)
    decision = {"selected": None, "eligible": [], "rejected": {}, "reasons": [],
                "affinity_influenced": False, "affinity_dropped": False,
                "manual_override_rejected": False, "state_version": 0}
    if state is None:
        decision["reasons"] = ["no_state"]
        for name in candidates:
            decision["rejected"][name] = ["no_state"]
        return decision
    decision["state_version"] = state["version"]
    age = (now - state["observed_at"]).total_seconds()
    if age < -MAX_FUTURE_SECONDS:
        decision["reasons"] = [FUTURE_STATE]
        for name in candidates:
            decision["rejected"][name] = [FUTURE_STATE]
        return decision
    if age > state["max_age_seconds"]:
        decision["reasons"] = ["stale_state"]
        for name in candidates:
            decision["rejected"][name] = ["stale_state"]
        return decision

    failures: dict[str, tuple[list[str], list[str]]] = {}
    for name in candidates:
        failures[name] = hard_failures(state, name, task_class, now)
    eligible = [name for name in candidates if not any(failures[name])]
    decision["eligible"] = sorted(
        eligible, key=lambda name: (state["deployments"][name]["priority"], name))

    override = state["manual_override"]
    if override is not None and (override["session_id"] is None
                                 or override["session_id"] == session_id):
        target = override["deployment"]
        durable, transient = failures.get(target, ([NOT_A_CANDIDATE], []))
        if durable or transient or target not in candidates:
            decision["manual_override_rejected"] = True
            decision["reasons"] = [MANUAL_OVERRIDE_REJECTED]
            for name in candidates:
                decision["rejected"][name] = failures[name][0] + failures[name][1]
            return decision
        if pinned is not None and target != pinned and not failures.get(pinned, ([], []))[0]:
            # The session holds a viable lease on another route: the override
            # is refused, not applied. The Go selector does the same
            # (`overrideAffinityConflict` in internal/routing/override.go):
            # a session is migrated at a turn boundary, not by an override.
            decision["manual_override_rejected"] = True
            decision["reasons"] = [OVERRIDE_AFFINITY_CONFLICT]
            for name in candidates:
                decision["rejected"][name] = (failures[name][0] + failures[name][1]
                                             or [OVERRIDE_AFFINITY_CONFLICT])
            return decision
        decision["selected"] = target
        decision["reasons"] = ["manual_override"]
        for name in candidates:
            if name != target:
                decision["rejected"][name] = ["manual_override"]
        return decision

    if pinned is not None:
        durable, transient = failures.get(pinned, ([NOT_A_CANDIDATE], []))
        if not durable:
            # A transient elimination still holds the pin (#19); a durable one
            # drops it and the session moves.
            decision["selected"] = pinned
            decision["affinity_influenced"] = True
            decision["reasons"] = [SESSION_AFFINITY]
            for name in candidates:
                if name != pinned:
                    decision["rejected"][name] = (failures[name][0] + failures[name][1]
                                                 or [SESSION_AFFINITY])
            return decision
        decision["affinity_dropped"] = True

    for name in candidates:
        durable, transient = failures[name]
        if durable or transient:
            decision["rejected"][name] = durable + transient
    if not decision["eligible"]:
        decision["reasons"] = [NO_ELIGIBLE_CANDIDATE]
        return decision
    decision["selected"] = decision["eligible"][0]
    return decision
