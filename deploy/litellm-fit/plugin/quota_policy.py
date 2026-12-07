"""Pure quota policy for the #142 LiteLLM routing spike.

No LiteLLM or network imports: differential checks and unit tests can load
this module directly, and the plugin mounts it next to ``fit_plugin.py``.
"""
from __future__ import annotations

import hashlib
import json
import math
from datetime import datetime, timezone

MAX_AGE_SECONDS = 30
TASK_CLASSES = ("routine", "coding", "reasoning")
SNAPSHOT_FIELDS = {"producer_epoch", "version", "observed_at", "reserve_fraction", "accounts", "content_hash"}
ACCOUNT_FIELDS = {"deployment", "status", "priority", "windows"}


def content_hash(snapshot: dict) -> str:
    """Canonical identity of the parsed snapshot, independent of the producer."""
    body = {key: value for key, value in snapshot.items()
            if key not in ("content_hash", "producer_hash")}
    body["observed_at"] = snapshot["observed_at"].astimezone(timezone.utc).isoformat()
    body["accounts"] = sorted(snapshot["accounts"], key=lambda account: account["deployment"])
    canonical = json.dumps(body, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def _number(value: object, low: float, high: float) -> bool:
    return (isinstance(value, (int, float)) and not isinstance(value, bool)
            and math.isfinite(value) and low <= value <= high)


def parse_snapshot(raw: object) -> dict:
    """Validate the fixture contract strictly; any malformed field is fatal."""
    if not isinstance(raw, dict):
        raise ValueError("snapshot")
    if set(raw) - SNAPSHOT_FIELDS:
        raise ValueError("unknown snapshot field")
    producer_epoch = raw.get("producer_epoch")
    if not isinstance(producer_epoch, str) or not producer_epoch:
        raise ValueError("producer_epoch")
    version = raw.get("version")
    if not isinstance(version, int) or isinstance(version, bool) or version <= 0:
        raise ValueError("version")
    try:
        observed = datetime.fromisoformat(str(raw.get("observed_at", "")).replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError("observed_at") from exc
    if observed.tzinfo is None:
        raise ValueError("observed_at")
    reserve_fraction = raw.get("reserve_fraction", 0.0)
    if not _number(reserve_fraction, 0, 1):
        raise ValueError("reserve_fraction")
    producer_hash = raw.get("content_hash")
    if not isinstance(producer_hash, str) or not producer_hash:
        raise ValueError("content_hash")
    accounts = raw.get("accounts")
    if not isinstance(accounts, list):
        raise ValueError("accounts")
    seen = set()
    checked = []
    for account in accounts:
        if not isinstance(account, dict):
            raise ValueError("account")
        if set(account) - ACCOUNT_FIELDS:
            raise ValueError("unknown account field")
        deployment = account.get("deployment")
        if not isinstance(deployment, str) or not deployment or deployment in seen:
            raise ValueError("deployment")
        seen.add(deployment)
        status = account.get("status")
        if status not in ("known", "unknown"):
            raise ValueError("status")
        priority = account.get("priority", 0)
        if not isinstance(priority, int) or isinstance(priority, bool) or priority < 0:
            raise ValueError("priority")
        windows = account.get("windows")
        if not isinstance(windows, dict):
            raise ValueError("windows")
        if set(windows) != {"5h", "weekly"}:
            raise ValueError("window")
        values = {}
        for name in ("5h", "weekly"):
            value = windows.get(name)
            if not _number(value, 0, 100):
                raise ValueError("window")
            values[name] = float(value)
        checked.append({"deployment": deployment, "status": status,
                        "priority": priority, "windows": values})
    parsed = {"producer_epoch": producer_epoch, "version": version,
              "observed_at": observed, "reserve_fraction": float(reserve_fraction),
              "accounts": checked, "producer_hash": producer_hash}
    parsed["content_hash"] = content_hash(parsed)
    return parsed


def accept(seen: dict | None, candidate: dict,
           retired_epochs: set[str] | frozenset[str] = frozenset()) -> tuple[dict | None, bool]:
    """Return the snapshot to publish and whether it is healthy.

    ``seen`` is the last accepted identity, kept even while the cache is
    unhealthy, so a producer that keeps replaying a stale version cannot be
    re-adopted as a fresh baseline. A producer restart is a new epoch. Within
    one epoch the version must not roll back, and one version must not name two
    different contents.
    """
    if seen is None:
        return candidate, True
    if candidate["producer_epoch"] != seen["producer_epoch"]:
        # A producer epoch that has already been retired must not come back:
        # that is a split-brain or stale-instance replay, not a restart.
        if candidate["producer_epoch"] in retired_epochs:
            return None, False
        return candidate, True
    if candidate["version"] < seen["version"]:
        return None, False
    if candidate["version"] == seen["version"] and candidate["content_hash"] != seen["content_hash"]:
        return None, False
    return candidate, True


def eligible(snapshot: dict, candidates: list[str], task_class: str) -> list[str]:
    """Pure quota eligibility; it does no I/O and does not mutate input."""
    if task_class not in TASK_CLASSES:
        return []
    age = (datetime.now(timezone.utc) - snapshot["observed_at"]).total_seconds()
    if age < -60 or age > MAX_AGE_SECONDS:
        return []
    by_id = {account["deployment"]: account for account in snapshot["accounts"]}
    reserve = snapshot["reserve_fraction"] if task_class in ("coding", "reasoning") else 0.0
    out = []
    for deployment in sorted(candidates, key=lambda name: (by_id.get(name, {}).get("priority", 10**9), name)):
        account = by_id.get(deployment)
        if not account or account["status"] != "known":
            continue
        if any(value <= 0 for value in account["windows"].values()):
            continue
        if reserve > 0 and any(0 < value <= 100 * reserve for value in account["windows"].values()):
            continue
        out.append(deployment)
    return out
