"""RoutingPlugin that filters the deployments of the model group the caller named.

The plugin narrows the candidate list of one request and nothing else. It does
not choose a route: Go keeps the alias selection, the durable lease, the quota
polling and the freshness verdicts, and the plugin reads the snapshot Go
published. The test-only publisher of that document is
deploy/litellm-filter/goservice; the Controller publishes the same shape.

The instance profile is server-owned configuration, not request data. One
proxy instance serves one task class and one set of capability requirements:
FILTER_TASK_CLASS is required, and the proxy refuses to start without it. The
plugin cannot see the requirements of an individual request (the request
metadata is client-controlled), so it applies the instance profile to every
request. A deployment whose alias does not serve exactly that class is refused
with capability_mismatch: a deployment that serves several classes could be
asked for a class this instance does not describe, and the filter would then
apply the wrong rule to it.

The fallback boundary is the model group. A group Go does not manage - the
agent's own fallback, used when the Controller is unreachable - has no state
and no hard constraint to enforce, so it is passed through unfiltered. The
operator names those groups in FILTER_EXCLUDED_GROUPS. The exclusion is
static: it does not depend on the Controller being up, and a group Go does
manage is never passed through - it is refused instead, so a wrong exclusion
cannot turn into a bypass of Go's constraints.

Every failure closes the door: a missing, corrupt, stale or rolled back
snapshot, a snapshot that does not match the published contract, a request the
plugin cannot filter, a deployment the snapshot does not know and an empty
eligible set all end the request without an upstream call. The request path
reads the cached snapshot and makes no call of its own.
"""
from __future__ import annotations

import atexit
import json
import os
import threading
import time
import urllib.request
from datetime import datetime, timezone

from litellm.types.router import RoutingContext

from filter_policy import (
    EXCLUDED_GROUP_IS_MANAGED,
    NO_MODEL_GROUP,
    SnapshotError,
    accept_snapshot,
    filter_deployments,
    group_is_managed,
    group_is_published,
    parse_snapshot,
)

GO_URL = os.environ.get("FILTER_GO_URL", "http://127.0.0.1:18992")
TASK_CLASS = os.environ.get("FILTER_TASK_CLASS", "")
REQUIRED_CAPABILITIES = os.environ.get("FILTER_REQUIRED_CAPABILITIES", "")
EXCLUDED_GROUPS = os.environ.get("FILTER_EXCLUDED_GROUPS", "")
MAX_AGE_SECONDS = int(os.environ.get("FILTER_SNAPSHOT_MAX_AGE_SECONDS", "30"))
AUDIT_PATH = os.environ.get("FILTER_AUDIT_FILE", "/filter-out/decisions.jsonl")
CACHE_PATH = os.environ.get("FILTER_CACHE_FILE", "")
TASK_CLASSES = ("routine", "coding", "reasoning")
CAPABILITY_NAMES = ("streaming", "tool_calling", "structured_output")


def _capabilities() -> dict:
    names = [name.strip() for name in REQUIRED_CAPABILITIES.split(",") if name.strip()]
    unknown = [name for name in names if name not in CAPABILITY_NAMES]
    if unknown:
        raise ValueError(f"unknown required capability: {unknown}")
    return {name: name in names for name in CAPABILITY_NAMES}


def _excluded_groups() -> tuple[str, ...]:
    return tuple(name.strip() for name in EXCLUDED_GROUPS.split(",") if name.strip())


if not TASK_CLASS:
    # The profile is not optional. A proxy that filtered with a default class
    # would apply the reserve rule of the wrong class to traffic of another
    # one, and it would do it silently.
    raise ValueError("FILTER_TASK_CLASS is required: one proxy instance serves one task class")
if TASK_CLASS not in TASK_CLASSES:
    raise ValueError(f"unknown FILTER_TASK_CLASS: {TASK_CLASS!r}")
if MAX_AGE_SECONDS <= 0:
    raise ValueError("FILTER_SNAPSHOT_MAX_AGE_SECONDS must be positive")
CAPABILITIES = _capabilities()
EXCLUDED = _excluded_groups()


def _reject_constant(name: str) -> float:
    """Refuse the non-finite numbers json accepts by default."""
    raise ValueError(f"the snapshot carries a non-finite number: {name}")


class SnapshotCache:
    """The published snapshot, refreshed in the background.

    The request path only takes the lock to read an immutable snapshot. A
    refresh that fails invalidates the cache: the plugin serves no snapshot it
    cannot vouch for.
    """

    def __init__(self, url: str, max_age: int) -> None:
        self.url = url
        self.max_age = max_age
        self.lock = threading.Lock()
        self.snapshot: dict | None = None
        self.seen: dict | None = None
        self.retired_epochs: set[str] = set()
        # The groups Go was seen to manage. It is not a second copy of the
        # state: it names the groups, and it exists so a wrong exclusion is
        # caught even while the Controller is unreachable.
        self.managed_groups: set[str] = set()
        self.healthy = False
        self.stopping = False
        self.thread = threading.Thread(target=self.loop, daemon=True)
        self.thread.start()

    def report(self, snapshot: dict | None, healthy: bool) -> None:
        """Write the state of the cache, when a path was configured.

        The file is a diagnostic for the probe: it says which snapshot the
        plugin is filtering with, without a request having to be made to find
        out. It carries no request data.
        """
        if not CACHE_PATH:
            return
        record = {"healthy": healthy, "version": snapshot["version"] if snapshot else None}
        try:
            with open(CACHE_PATH, "w", encoding="utf-8") as handle:
                json.dump(record, handle)
        except OSError:
            pass

    def fetch(self) -> dict:
        with urllib.request.urlopen(self.url + "/v1/deployments/snapshot", timeout=1) as response:
            raw = response.read()
        return parse_snapshot(json.loads(raw, parse_constant=_reject_constant))

    def loop(self) -> None:
        while not self.stopping:
            try:
                candidate = self.fetch()
                with self.lock:
                    self.snapshot, self.healthy = accept_snapshot(self.seen, candidate, self.retired_epochs)
                    if self.healthy and self.snapshot is not None:
                        if self.seen is not None and self.snapshot["producer_epoch"] != self.seen["producer_epoch"]:
                            self.retired_epochs.add(self.seen["producer_epoch"])
                        self.seen = self.snapshot
                    accepted, healthy = self.snapshot, self.healthy
                self.report(accepted, healthy)
            except Exception:  # noqa: BLE001 - any fetch fault fails closed
                with self.lock:
                    self.healthy = False
                    self.snapshot = None
                self.report(None, False)
            time.sleep(0.2)

    def current(self) -> dict | None:
        """The snapshot to filter with, or nothing when there is none."""
        with self.lock:
            if not self.healthy or self.snapshot is None:
                return None
            age = (datetime.now(timezone.utc) - self.snapshot["observed_at"]).total_seconds()
            if age < -60 or age > self.max_age:
                return None
            return self.snapshot

    def manages(self, group: str) -> bool:
        """Whether Go was seen to manage this group."""
        with self.lock:
            return group in self.managed_groups

    def note_managed(self, group: str) -> None:
        with self.lock:
            self.managed_groups.add(group)

    def close(self) -> None:
        self.stopping = True
        self.thread.join(timeout=2)


def _audit(record: dict) -> None:
    try:
        with open(AUDIT_PATH, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
    except OSError:
        pass


class FilterPlugin:
    """Narrows the candidate set to the deployments Go says may serve."""

    cache = SnapshotCache(GO_URL, MAX_AGE_SECONDS)

    async def run(self, context: RoutingContext) -> RoutingContext:
        candidates = list(context.candidate_models)
        started = time.time()
        metadata = getattr(context, "metadata", None) or {}
        group = metadata.get("model_group")
        if not candidates:
            # A request that names a deployment instead of a model group reaches
            # the plugin with no candidates. There is nothing to filter, and
            # serving it would be a bypass of every hard constraint.
            _audit({"kind": "refused", "reason": "empty_candidates", "group": group,
                    "candidates": candidates, "started": started})
            raise ValueError("the request named no model group to filter")
        if len(set(candidates)) != len(candidates):
            # Two deployments of one model are one identity to the plugin: it
            # cannot filter them apart, so it refuses the group instead of
            # collapsing them.
            _audit({"kind": "refused", "reason": "duplicate_identity", "group": group,
                    "candidates": candidates, "started": started})
            raise ValueError("the model group holds deployments the plugin cannot tell apart")
        if not isinstance(group, str) or not group:
            # The group is server-stamped: the router puts the name of the
            # group the request resolved into the metadata, and a client that
            # sends a metadata of its own cannot change it.
            _audit({"kind": "refused", "reason": NO_MODEL_GROUP, "candidates": candidates,
                    "started": started})
            raise ValueError("the request named no model group")
        if group in EXCLUDED:
            return self._excluded(context, group, candidates, started)
        snapshot = self.cache.current()
        if snapshot is None:
            _audit({"kind": "refused", "reason": "no_snapshot", "group": group,
                    "candidates": candidates, "started": started})
            raise ValueError("no usable deployment snapshot")
        if group_is_managed(snapshot, candidates):
            self.cache.note_managed(group)
        try:
            eligible, rejected = filter_deployments(
                snapshot, candidates, TASK_CLASS, CAPABILITIES, datetime.now(timezone.utc))
        except SnapshotError as exc:
            _audit({"kind": "refused", "reason": f"snapshot_error: {exc}", "group": group,
                    "candidates": candidates, "started": started})
            raise ValueError(f"the deployment snapshot is not usable: {exc}") from exc
        _audit({"kind": "decision", "version": snapshot["version"], "group": group,
                "candidates": candidates, "eligible": eligible, "rejected": rejected,
                "task_class": TASK_CLASS, "started": started})
        if not eligible:
            # No eligible deployment: the request ends here. An empty candidate
            # set is not a fallback to another group.
            raise ValueError("no deployment of the group may serve this request")
        context.candidate_models = eligible
        return context

    def _excluded(self, context: RoutingContext, group: str, candidates: list[str],
                  started: float) -> RoutingContext:
        """Serve a group Go does not manage, and refuse one it does.

        The excluded groups are the agent's own fallback: Go has no state for
        them, so there is no hard constraint to enforce and no snapshot to
        filter them with. A group Go does manage is never served this way: the
        exclusion would be a bypass of Go's constraints, and it is refused
        instead - loudly, and while the Controller is reachable as well as
        after it went away.
        """
        snapshot = self.cache.current()
        managed = self.cache.manages(group)
        if not managed and snapshot is not None:
            if group_is_managed(snapshot, candidates) or group_is_published(snapshot, group):
                managed = True
                self.cache.note_managed(group)
        if managed:
            _audit({"kind": "refused", "reason": EXCLUDED_GROUP_IS_MANAGED, "group": group,
                    "candidates": candidates, "started": started})
            raise ValueError("the excluded group is managed by the controller")
        _audit({"kind": "passthrough", "group": group, "candidates": candidates,
                "started": started})
        return context


plugin = FilterPlugin()
atexit.register(plugin.cache.close)
