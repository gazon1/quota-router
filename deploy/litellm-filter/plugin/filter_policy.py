"""Pure per-deployment filtering policy for the LiteLLM routing plugin.

The Go Controller owns the quota state, the health observations and the
freshness verdicts; this module applies the routing policy to the verdicts Go
published. It reads no files, opens no sockets and imports nothing from
LiteLLM, so the differential tests can load it directly and the plugin can
mount it next to itself.

Every reason code here is a Go routing reason code. The Go selector is the
oracle: the corpus in corpus.json is written by the Go implementation and this
module must reproduce it exactly.

The parser is the only way into the policy, and it is strict: every field the
producer always publishes is required, every value is checked against the
contract, and a document that does not match is refused. A missing field is
never read with a default, because a default is a value the producer did not
say, and a value nobody said is not a constraint - it is the absence of one.
"""
from __future__ import annotations

import hashlib
import json
import math
from datetime import datetime, timezone
from zoneinfo import ZoneInfo

# The published snapshot fields. Anything else is a different contract, and a
# consumer that does not understand the contract must refuse the document.
SNAPSHOT_FIELDS = {
    "snapshot_version", "producer_epoch", "version", "observed_at", "reserve_fraction",
    "low_quota_threshold", "quota_max_age_seconds", "health_max_age_seconds",
    "deployments",
}
DEPLOYMENT_FIELDS = {
    "identity", "alias", "provider", "quota", "health", "capabilities",
    "tasks", "unavailable", "unknown_quota_opt_in",
}
QUOTA_FIELDS = {"state", "reason", "observed_at", "windows"}
HEALTH_FIELDS = {"verdict", "reason", "observed_at", "cooldown_until"}
WINDOW_FIELDS = {"name", "limit", "remaining"}
CAPABILITY_FIELDS = {"streaming", "tool_calling", "structured_output"}
UNAVAILABLE_FIELDS = {"timezone", "windows"}
SLOT_FIELDS = {"days", "start", "end"}

# The fields the producer always publishes. A field that is not required is
# one the producer leaves out when it has nothing to say; every required field
# that is missing is a broken document, and a broken document is refused
# instead of read with a default.
REQUIRED_SNAPSHOT_FIELDS = frozenset(SNAPSHOT_FIELDS)
REQUIRED_DEPLOYMENT_FIELDS = frozenset(DEPLOYMENT_FIELDS - {"unavailable"})
REQUIRED_QUOTA_FIELDS = frozenset({"state", "observed_at", "windows"})
REQUIRED_HEALTH_FIELDS = frozenset({"verdict", "observed_at"})
REQUIRED_CAPABILITY_FIELDS = frozenset(CAPABILITY_FIELDS)
REQUIRED_WINDOW_FIELDS = frozenset({"name"})
REQUIRED_UNAVAILABLE_FIELDS = frozenset({"timezone", "windows"})
REQUIRED_SLOT_FIELDS = frozenset({"days", "start", "end"})

QUOTA_STATES = {"AVAILABLE", "LOW_QUOTA", "EXHAUSTED", "UNKNOWN", "NOT_OBSERVED"}
HEALTH_VERDICTS = {"HEALTHY", "DEGRADED", "UNAVAILABLE", "UNKNOWN", "NOT_OBSERVED", "STALE"}
CAPABILITIES = {"supported", "unsupported", ""}
TASK_CLASSES = ("routine", "coding", "reasoning")

# The schema version this consumer understands. The document carries it apart
# from the update counter: a snapshot of an unknown schema is refused, not read
# with the meaning the version this consumer knows would give it.
SUPPORTED_SNAPSHOT_VERSION = 1

# The reason codes of the Go routing vocabulary (internal/routing/reasons.go).
CAPABILITY_MISMATCH = "capability_mismatch"
MODEL_UNAVAILABLE_WINDOW = "model_unavailable_window"
PROVIDER_UNAVAILABLE = "provider_unavailable"
HEALTH_UNKNOWN = "health_unknown"
HEALTH_NOT_OBSERVED = "health_not_observed"
HEALTH_STALE = "health_stale"
QUOTA_NOT_OBSERVED = "quota_not_observed"
QUOTA_UNKNOWN = "quota_unknown"
QUOTA_EXHAUSTED = "quota_exhausted"
QUOTA_RESERVED = "quota_reserved"
PROVIDER_COOLDOWN = "provider_cooldown"

# The one unknown-quota reason an operator's opt-in may accept. Every other
# unknown reason is a missing measurement, not an accepted one.
OPT_IN_REASON = "UNSUPPORTED_NO_DOCUMENTED_QUOTA_API"

# The reason codes of the plugin itself. They are not routing verdicts: they
# say that the plugin refused the request before it could filter it.
NO_MODEL_GROUP = "no_model_group"
EXCLUDED_GROUP_IS_MANAGED = "excluded_group_is_managed"

WEEKDAYS = ("Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday")
# The weekday names a window may name, in lower case.
DAY_NAMES = {day.lower() for day in WEEKDAYS}


class SnapshotError(ValueError):
    """The published snapshot is not the contract this module understands."""


def _require(condition: bool, message: str) -> None:
    if not condition:
        raise SnapshotError(message)


def _object(raw: object, fields: frozenset[str], required: frozenset[str], what: str) -> dict:
    """Check the shape of a published object before reading anything out of it.

    An unknown field is a contract this consumer does not know, and a missing
    required field is a contract the producer did not keep. Both are refused.
    """
    _require(isinstance(raw, dict), f"{what} must be an object")
    _require(not set(raw) - fields, f"unknown {what} field")
    missing = sorted(field for field in required if field not in raw)
    _require(not missing, f"{what} is missing {missing}")
    return raw


def _timestamp(raw: object, field: str) -> datetime:
    _require(isinstance(raw, str) and raw, f"{field} must be a timestamp")
    try:
        value = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    except ValueError as exc:
        raise SnapshotError(f"{field} must be a timestamp") from exc
    _require(value.tzinfo is not None, f"{field} must carry a timezone")
    return value.astimezone(timezone.utc)


def _number(raw: object, field: str) -> float:
    _require(isinstance(raw, (int, float)) and not isinstance(raw, bool), f"{field} must be a number")
    # json.loads accepts NaN and Infinity by default, and a bound that is not
    # finite would compare like a real number. Such a document is refused
    # instead of filtered with.
    _require(math.isfinite(float(raw)), f"{field} must be a finite number")
    return float(raw)


def _integer(raw: object, field: str) -> int:
    _require(isinstance(raw, int) and not isinstance(raw, bool), f"{field} must be an integer")
    _require(raw >= 0, f"{field} must not be negative")
    return raw


def _optional_number(raw: object, field: str) -> float | None:
    if raw is None:
        return None
    return _number(raw, field)


def digest_of(raw: object) -> str:
    """The fingerprint of a published document.

    Two publications of one revision must carry the same content: a version
    that changes what it says is a broken producer, and the consumer refuses
    it instead of filtering with whichever copy arrived last.
    """
    encoded = json.dumps(raw, sort_keys=True, separators=(",", ":"), default=str)
    return hashlib.sha256(encoded.encode("utf-8")).hexdigest()


def parse_snapshot(raw: object) -> dict:
    """Validate the published snapshot strictly.

    Every malformed field is fatal: a document the plugin cannot read is a
    document it must not filter with. Every field the producer always
    publishes is required, so a missing field is a broken document and not a
    value this consumer may invent.
    """
    document = _object(raw, SNAPSHOT_FIELDS, REQUIRED_SNAPSHOT_FIELDS, "snapshot")
    schema = document["snapshot_version"]
    _require(isinstance(schema, int) and not isinstance(schema, bool)
             and schema == SUPPORTED_SNAPSHOT_VERSION,
             f"snapshot_version must be {SUPPORTED_SNAPSHOT_VERSION}")
    epoch = document["producer_epoch"]
    _require(isinstance(epoch, str) and epoch, "producer_epoch must be a string")
    version = document["version"]
    _require(isinstance(version, int) and not isinstance(version, bool) and version > 0,
             "version must be a positive integer")
    observed_at = _timestamp(document["observed_at"], "observed_at")
    reserve = _number(document["reserve_fraction"], "reserve_fraction")
    _require(0 <= reserve <= 1, "reserve_fraction must be in [0,1]")
    low = _number(document["low_quota_threshold"], "low_quota_threshold")
    _require(0 <= low <= 1, "low_quota_threshold must be in [0,1]")
    quota_max_age = _integer(document["quota_max_age_seconds"], "quota_max_age_seconds")
    health_max_age = _integer(document["health_max_age_seconds"], "health_max_age_seconds")
    deployments = document["deployments"]
    _require(isinstance(deployments, list), "deployments must be a list")

    parsed: list[dict] = []
    seen: set[str] = set()
    for entry in deployments:
        published = _object(entry, DEPLOYMENT_FIELDS, REQUIRED_DEPLOYMENT_FIELDS, "deployment")
        identity = published["identity"]
        _require(isinstance(identity, str) and identity, "identity must be a string")
        _require(identity not in seen, "identity must be unique")
        seen.add(identity)
        alias = published["alias"]
        _require(isinstance(alias, str) and alias, "alias must be a string")
        provider = published["provider"]
        _require(isinstance(provider, str) and provider, "provider must be a string")
        quota = _parse_quota(published["quota"])
        health = _parse_health(published["health"])
        capabilities = _parse_capabilities(published["capabilities"])
        tasks = _parse_tasks(published["tasks"])
        unavailable = _parse_unavailable(published.get("unavailable"))
        opt_in = published["unknown_quota_opt_in"]
        _require(isinstance(opt_in, bool), "unknown_quota_opt_in must be a boolean")
        parsed.append({
            "identity": identity, "alias": alias, "provider": provider,
            "quota": quota, "health": health, "capabilities": capabilities,
            "tasks": list(tasks), "unavailable": unavailable,
            "unknown_quota_opt_in": opt_in,
        })

    return {
        "snapshot_version": schema,
        "producer_epoch": epoch, "version": version, "observed_at": observed_at,
        "reserve_fraction": reserve, "low_quota_threshold": low,
        "quota_max_age_seconds": quota_max_age,
        "health_max_age_seconds": health_max_age,
        "deployments": parsed,
        "digest": digest_of(raw),
    }


def _parse_quota(raw: object) -> dict:
    quota = _object(raw, QUOTA_FIELDS, REQUIRED_QUOTA_FIELDS, "quota")
    state = quota["state"]
    _require(state in QUOTA_STATES, "unknown quota state")
    reason = quota.get("reason", "")
    _require(isinstance(reason, str), "quota reason must be a string")
    if state == "UNKNOWN":
        # An unknown state without a reason cannot be checked against the one
        # opt-in the operator may grant.
        _require(reason != "", "an unknown quota state must name its reason")
    observed_at = _timestamp(quota["observed_at"], "quota observed_at")
    windows = quota["windows"]
    _require(isinstance(windows, list), "quota windows must be a list")
    parsed = []
    for window in windows:
        published = _object(window, WINDOW_FIELDS, REQUIRED_WINDOW_FIELDS, "window")
        name = published["name"]
        _require(isinstance(name, str) and name, "window name must be a string")
        limit = _optional_number(published.get("limit"), "window limit")
        remaining = _optional_number(published.get("remaining"), "window remaining")
        parsed.append({"name": name, "limit": limit, "remaining": remaining})
    return {"state": state, "reason": reason, "observed_at": observed_at, "windows": parsed}


def _parse_health(raw: object) -> dict:
    health = _object(raw, HEALTH_FIELDS, REQUIRED_HEALTH_FIELDS, "health")
    verdict = health["verdict"]
    _require(verdict in HEALTH_VERDICTS, "unknown health verdict")
    reason = health.get("reason", "")
    _require(isinstance(reason, str), "health reason must be a string")
    observed_at = _timestamp(health["observed_at"], "health observed_at")
    cooldown_until = health.get("cooldown_until")
    if cooldown_until is not None:
        cooldown_until = _timestamp(cooldown_until, "cooldown_until")
    return {"verdict": verdict, "reason": reason, "observed_at": observed_at,
            "cooldown_until": cooldown_until}


def _parse_capabilities(raw: object) -> dict:
    capabilities = _object(raw, CAPABILITY_FIELDS, REQUIRED_CAPABILITY_FIELDS, "capabilities")
    out = {}
    for name in sorted(CAPABILITY_FIELDS):
        value = capabilities[name]
        _require(value in CAPABILITIES, "unknown capability claim")
        out[name] = value
    return out


def _parse_tasks(raw: object) -> list[str]:
    _require(isinstance(raw, list), "tasks must be a list")
    for task in raw:
        _require(isinstance(task, str) and task.strip(), "a task class must be a non-empty string")
    return list(raw)


def _parse_unavailable(raw: object) -> dict | None:
    """Parse the recurring window and resolve its zone.

    The zone is resolved here, once, when the document is read: a schedule
    that cannot be evaluated must not be silently ignored on the request path,
    because a deployment inside its window would then be served. An unknown
    zone, an unknown weekday and a bound that is not a time of day are
    refused here, so the request path only ever sees a schedule it can read.
    """
    if raw is None:
        return None
    unavailable = _object(raw, UNAVAILABLE_FIELDS, REQUIRED_UNAVAILABLE_FIELDS, "unavailable")
    timezone_name = unavailable["timezone"]
    _require(isinstance(timezone_name, str) and timezone_name, "timezone must be a string")
    try:
        zone = ZoneInfo(timezone_name)
    except Exception as exc:  # noqa: BLE001 - an unknown zone is a broken document
        raise SnapshotError(f"the unavailable timezone {timezone_name!r} cannot be resolved") from exc
    slots = unavailable["windows"]
    _require(isinstance(slots, list), "unavailable windows must be a list")
    parsed = []
    for slot in slots:
        published = _object(slot, SLOT_FIELDS, REQUIRED_SLOT_FIELDS, "unavailable window")
        days = published["days"]
        _require(isinstance(days, list) and days, "days must be a non-empty list")
        for day in days:
            _require(isinstance(day, str) and day.strip().lower() in DAY_NAMES,
                     "a day must name a weekday")
        start = _clock(published["start"], "unavailable window start")
        end = _clock(published["end"], "unavailable window end")
        _require(start != end, "the bounds of an unavailable window must differ")
        parsed.append({"days": {day.strip().lower() for day in days}, "start": start, "end": end})
    return {"timezone": timezone_name, "zone": zone, "windows": parsed}


def _clock(value: object, field: str) -> int:
    """Minutes since midnight of a local wall-clock bound.

    The bound is read here, where the document is read: a bound that does not
    parse is a broken document, not a window that is quietly skipped.
    """
    _require(isinstance(value, str), f"{field} must be a string")
    parts = value.split(":")
    _require(len(parts) == 2 and len(parts[0]) == 2 and len(parts[1]) == 2
             and parts[0].isdigit() and parts[1].isdigit(),
             f"{field} must be a wall-clock time")
    hour, minute = int(parts[0]), int(parts[1])
    _require(hour <= 23 and minute <= 59, f"{field} must be a time of day")
    return hour * 60 + minute


def in_unavailable_window(unavailable: dict | None, now: datetime) -> bool:
    """Whether the instant is inside one of the recurring windows.

    The window is the model's own local time, so it is evaluated in the
    configured zone. The zone and the bounds were resolved when the document
    was read, so there is nothing left to guess here.
    """
    if not unavailable or not unavailable["windows"]:
        return False
    local = now.astimezone(unavailable["zone"])
    minute = local.hour * 60 + local.minute
    weekday = WEEKDAYS[local.weekday()]
    yesterday = WEEKDAYS[(local.weekday() - 1) % 7]
    for slot in unavailable["windows"]:
        start = slot["start"]
        end = slot["end"]
        days = slot["days"]
        starts_today = weekday.lower() in days
        starts_yesterday = yesterday.lower() in days
        if start < end:
            if start <= minute < end and starts_today:
                return True
            continue
        # An overnight window runs into the following day.
        if minute >= start and starts_today:
            return True
        if minute < end and starts_yesterday:
            return True
    return False


def _capabilities_satisfied(deployment: dict, task_class: str, capabilities: dict) -> bool:
    required = {
        "streaming": bool(capabilities.get("streaming")),
        "tool_calling": bool(capabilities.get("tool_calling")),
        "structured_output": bool(capabilities.get("structured_output")),
    }
    claims = deployment["capabilities"]
    for name, wanted in required.items():
        if wanted and claims.get(name) != "supported":
            return False
    # The instance serves exactly one task class, and the deployment must
    # serve exactly that class. A model that serves several classes could be
    # routed to for a class this instance does not describe, and the filter
    # would then apply the wrong rule to it: such a deployment is not filtered
    # with here, it is left out.
    if task_class and set(deployment["tasks"]) != {task_class}:
        return False
    return True


def accept_snapshot(seen: dict | None, candidate: dict, retired: set[str]) -> tuple[dict | None, bool]:
    """Whether the candidate may replace the accepted snapshot.

    A producer epoch that was retired may not come back, a version may not
    roll back inside one epoch, and one revision may not change its content:
    the same version with a different document is a producer that broke the
    contract, and the consumer refuses it instead of filtering with whichever
    copy arrived last.
    """
    if seen is None:
        return candidate, True
    if candidate["producer_epoch"] != seen["producer_epoch"]:
        if candidate["producer_epoch"] in retired:
            return None, False
        return candidate, True
    if candidate["version"] < seen["version"]:
        return None, False
    if candidate["version"] == seen["version"] and candidate["digest"] != seen["digest"]:
        return None, False
    return candidate, True


def group_is_managed(snapshot: dict, candidates: list[str]) -> bool:
    """Whether Go knows the deployments of this group.

    A group whose deployments the snapshot knows is a group Go manages, and
    Go's verdicts are the hard constraints of that traffic. A group Go does
    not know is the agent's own fallback: there is no state for it, so there
    is nothing to filter it with.
    """
    known = {deployment["identity"] for deployment in snapshot["deployments"]}
    return any(candidate in known for candidate in candidates)


def group_is_published(snapshot: dict, group: str) -> bool:
    """Whether the group names an alias Go publishes.

    The proxy serves an alias under the name of that alias, so a group named
    after one of them is a group Go manages - whatever deployments it holds.
    """
    return any(deployment["alias"] == group for deployment in snapshot["deployments"])


def _quota_blocks(deployment: dict, task_class: str, reserve: float) -> str | None:
    quota = deployment["quota"]
    state = quota["state"]
    if state == "NOT_OBSERVED":
        return QUOTA_NOT_OBSERVED
    if state == "EXHAUSTED":
        return QUOTA_EXHAUSTED
    if state == "UNKNOWN":
        # The operator's opt-in accepts one situation only: a provider that
        # documents no quota source at all. Every other unknown reason is a
        # missing measurement, and the deployment stays ineligible.
        if deployment["unknown_quota_opt_in"] and quota["reason"] == OPT_IN_REASON:
            return None
        return QUOTA_UNKNOWN
    if state not in ("AVAILABLE", "LOW_QUOTA"):
        return QUOTA_UNKNOWN
    if reserve > 0 and task_class in ("coding", "reasoning"):
        for window in quota["windows"]:
            limit = window["limit"]
            remaining = window["remaining"]
            if limit is None or remaining is None or limit <= 0:
                continue
            if remaining <= limit * reserve:
                return QUOTA_RESERVED
    return None


def _health_blocks(deployment: dict) -> str | None:
    verdict = deployment["health"]["verdict"]
    if verdict == "UNAVAILABLE":
        return PROVIDER_UNAVAILABLE
    if verdict == "UNKNOWN":
        return HEALTH_UNKNOWN
    if verdict == "NOT_OBSERVED":
        return HEALTH_NOT_OBSERVED
    if verdict == "STALE":
        return HEALTH_STALE
    return None


def filter_deployments(snapshot: dict, candidates: list[str], task_class: str,
                       capabilities: dict, now: datetime) -> tuple[list[str], dict[str, str]]:
    """Filter the deployments of one group.

    The result is the eligible deployments in the order the group listed them,
    and the reason code of every deployment that was removed. A deployment the
    snapshot does not know is removed as well: a deployment without Go's state
    is a deployment without a hard constraint.
    """
    if task_class and task_class not in TASK_CLASSES:
        raise SnapshotError("unknown task class")
    by_identity = {deployment["identity"]: deployment for deployment in snapshot["deployments"]}
    eligible: list[str] = []
    rejected: dict[str, str] = {}
    for identity in candidates:
        deployment = by_identity.get(identity)
        if deployment is None:
            rejected[identity] = "not_in_snapshot"
            continue
        # The stages keep the order of the Go selector: capabilities, the
        # availability window, health, quota and finally the cooldown.
        if not _capabilities_satisfied(deployment, task_class, capabilities):
            rejected[identity] = CAPABILITY_MISMATCH
            continue
        if in_unavailable_window(deployment["unavailable"], now):
            rejected[identity] = MODEL_UNAVAILABLE_WINDOW
            continue
        code = _health_blocks(deployment)
        if code is not None:
            rejected[identity] = code
            continue
        code = _quota_blocks(deployment, task_class, snapshot["reserve_fraction"])
        if code is not None:
            rejected[identity] = code
            continue
        cooldown_until = deployment["health"]["cooldown_until"]
        if cooldown_until is not None and cooldown_until > now:
            rejected[identity] = PROVIDER_COOLDOWN
            continue
        eligible.append(identity)
    return eligible, rejected
