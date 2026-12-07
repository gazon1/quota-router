"""Test-only public RoutingPlugin for the #142 architecture spike.

This file is mounted at ``/app/fit_plugin.py`` next to the pinned Proxy's
config. It is not production code: policy mode and task class are server-owned
environment inputs, and the snapshot service is a deterministic fixture. The
pure validation/policy functions live in ``quota_policy.py``, mounted beside
it, so they can be tested without LiteLLM or Docker.
"""
from __future__ import annotations

import atexit
import json
import os
import threading
import time
import urllib.request
from pathlib import Path

from litellm.types.router import RoutingContext

from quota_policy import accept, eligible, parse_snapshot

GO_URL = os.environ.get("FIT_GO_URL", "http://127.0.0.1:18991")
POLICY_MODE = os.environ.get("FIT_POLICY_MODE", "exact")
TASK_CLASS = os.environ.get("FIT_TASK_CLASS", "routine")
POLICY_MODES = ("exact", "pool")
TASK_CLASSES = ("routine", "coding", "reasoning")

if POLICY_MODE not in POLICY_MODES:
    raise ValueError(f"unknown FIT_POLICY_MODE: {POLICY_MODE!r}")
if TASK_CLASS not in TASK_CLASSES:
    raise ValueError(f"unknown FIT_TASK_CLASS: {TASK_CLASS!r}")


class SnapshotCache:
    """Background snapshot publisher with producer-epoch semantics.

    The request path only takes the lock to read an immutable snapshot. Disk
    diagnostics happen outside that lock.
    """

    def __init__(self, url: str, cache_path: str = "/fit-out/cache.json",
                 audit_path: str = "/fit-out/plugin-calls.jsonl") -> None:
        self.url = url
        self.cache_path = Path(cache_path)
        self.audit_path = Path(audit_path)
        self.error_path = Path("/fit-out/snapshot-errors.log")
        self.lock = threading.Lock()
        self.snapshot = None
        self.seen = None
        self.retired_epochs: set[str] = set()
        self.audit = []
        self.stopping = False
        self.healthy = False
        self.thread = threading.Thread(target=self.loop, daemon=True)
        self.thread.start()

    def fetch(self) -> dict:
        with urllib.request.urlopen(self.url + "/v1/quota/snapshot", timeout=1) as response:
            return parse_snapshot(json.loads(response.read()))

    def loop(self) -> None:
        while not self.stopping:
            error = None
            try:
                candidate = self.fetch()
                with self.lock:
                    self.snapshot, self.healthy = accept(self.seen, candidate, self.retired_epochs)
                    if self.healthy and self.snapshot is not None:
                        if self.seen is not None and self.snapshot["producer_epoch"] != self.seen["producer_epoch"]:
                            self.retired_epochs.add(self.seen["producer_epoch"])
                        self.seen = self.snapshot
                    healthy = self.healthy
                cache_record = {"producer_epoch": candidate["producer_epoch"],
                                "version": candidate["version"], "healthy": healthy}
                if not healthy:
                    error = "snapshot rollback or same-version content conflict"
            except Exception as exc:  # noqa: BLE001 - any fetch fault fails closed
                with self.lock:
                    self.healthy = False
                    self.snapshot = None
                cache_record = {"healthy": False}
                error = f"fetch failed: {type(exc).__name__}: {exc}"
            try:
                self.cache_path.write_text(json.dumps(cache_record), encoding="utf-8")
                if error is not None:
                    self.error_path.open("a", encoding="utf-8").write(error + "\n")
            except OSError:
                pass
            with self.lock:
                pending, self.audit = self.audit, []
            if pending:
                try:
                    with self.audit_path.open("a", encoding="utf-8") as handle:
                        for record in pending:
                            handle.write(json.dumps(record) + "\n")
                except OSError:
                    pass
            time.sleep(0.2)

    def current(self):
        with self.lock:
            return self.snapshot if self.healthy else None

    def remember(self, record: dict) -> None:
        with self.lock:
            self.audit.append(record)

    def close(self) -> None:
        self.stopping = True
        self.thread.join(timeout=2)


class FitPlugin:
    cache = SnapshotCache(GO_URL)

    def __init__(self) -> None:
        self.initialised_at = time.time()

    async def run(self, context: RoutingContext) -> RoutingContext:
        snapshot = self.cache.current()
        candidates = list(context.candidate_models)
        eligible_candidates = []
        chosen = []
        version = 0
        if snapshot is not None:
            eligible_candidates = eligible(snapshot, candidates, TASK_CLASS)
            version = snapshot["version"]
            chosen = eligible_candidates[:1] if POLICY_MODE == "exact" else eligible_candidates
        self.cache.remember({"version": version, "mode": POLICY_MODE, "task_class": TASK_CLASS,
                             "candidates": candidates, "eligible": eligible_candidates, "chosen": chosen,
                             "initialised_at": self.initialised_at})
        context.candidate_models = chosen
        return context


plugin = FitPlugin()
atexit.register(plugin.cache.close)
