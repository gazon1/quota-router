"""Public RoutingPlugin for the #137 in-process routing spike.

The plugin is the whole point of the spike: it owns the route decision inside
the Proxy process. It reads one immutable snapshot published by a background
poller (no HTTP and no disk I/O on the request path), applies the #17 decision
order, narrows ``RoutingContext.candidate_models`` to the one chosen route and
records the decision for the probe.

Nothing here is production code: the state file is a fixture written by the
probe and the audit trail is a file the probe reads back.
"""
from __future__ import annotations

import atexit
import hashlib
import json
import os
import threading
import time

from litellm.types.router import RoutingContext

from spike_policy import evaluate, load_state

STATE_FILE = os.environ.get("SPIKE_STATE_FILE", "/spike-out/state.json")
AUDIT_FILE = os.environ.get("SPIKE_AUDIT_FILE", "/spike-out/audit.jsonl")
READS_FILE = os.environ.get("SPIKE_READS_FILE", "/spike-out/reads.jsonl")
CURRENT_FILE = os.environ.get("SPIKE_CURRENT_FILE", "/spike-out/current.json")
TASK_CLASS = os.environ.get("SPIKE_TASK_CLASS", "routine")
PIN_TTL_SECONDS = int(os.environ.get("SPIKE_PIN_TTL_SECONDS", "3600"))
# The pins are process memory: the number of live ones is bounded, so a stream
# of new session ids cannot grow the process without limit.
MAX_PINS = int(os.environ.get("SPIKE_MAX_PINS", "1000"))
FAIL_MODE = os.environ.get("SPIKE_FAIL_MODE", "fail_closed")
# A request that names a deployment instead of a model group reaches the plugin
# with no candidates; the plugin cannot filter it, so it may refuse the request.
REJECT_EMPTY = os.environ.get("SPIKE_REJECT_EMPTY", "1") == "1"
POLL_SECONDS = float(os.environ.get("SPIKE_POLL_SECONDS", "0.2"))


class StateStore:
    """Publishes the newest valid state document; the request path only reads.

    The poller thread is the only code that touches the disk. A malformed,
    missing or rolled-back document leaves the store without a snapshot, so the
    request path fails closed instead of serving a stale view.
    """

    def __init__(self, path: str) -> None:
        self.path = path
        self.lock = threading.Lock()
        self.state = None
        # The version high-water mark is process memory: it detects a rollback
        # inside the lifetime of one plugin process. A restart starts the mark
        # at zero, so a production implementation must persist it (the ADR
        # names this as not proved here).
        self.version = 0
        self.digest = ""
        self.error = ""
        self.reads: list[float] = []
        self.request_file_reads = 0
        self.audit: list[dict] = []
        self.stopping = False
        self.thread = threading.Thread(target=self.loop, daemon=True)
        self.thread.start()

    def loop(self) -> None:
        while not self.stopping:
            self.poll()
            self.flush()
            time.sleep(POLL_SECONDS)

    def read_text(self) -> str:
        """Read the state file, counting any read made off the poller thread."""
        if threading.current_thread() is not self.thread:
            with self.lock:
                self.request_file_reads += 1
        with open(self.path, encoding="utf-8") as handle:
            return handle.read()

    def poll(self) -> None:
        try:
            text = self.read_text()
            stamp = time.time()
            candidate = load_state(text)
        except Exception as exc:  # noqa: BLE001 - any read or parse fault fails closed
            with self.lock:
                self.state = None
                self.error = f"{type(exc).__name__}: {exc}"
            self.publish_current()
            return
        digest = hashlib.sha256(text.encode("utf-8")).hexdigest()
        with self.lock:
            self.reads.append(stamp)
            if candidate["version"] < self.version:
                # A version that goes backwards is a rollback: the snapshot is
                # dropped, not served.
                self.state = None
                self.error = "state rollback"
            elif candidate["version"] == self.version and digest != self.digest:
                # The same version must carry the same content: a version that
                # changed under the request path is not the snapshot that was
                # agreed on.
                self.state = None
                self.error = "state changed under the same version"
            else:
                self.state = candidate
                self.version = candidate["version"]
                self.digest = digest
                self.error = ""
        # The lock is not reentrant, so the version is published outside it.
        self.publish_current()

    def publish_current(self) -> None:
        with self.lock:
            record = {"version": self.version, "error": self.error}
        try:
            with open(CURRENT_FILE, "w", encoding="utf-8") as handle:
                json.dump(record, handle)
        except OSError:
            pass

    def current(self) -> dict | None:
        with self.lock:
            return self.state

    def remember(self, record: dict) -> None:
        with self.lock:
            self.audit.append(record)

    def flush(self) -> None:
        with self.lock:
            pending, self.audit = self.audit, []
            reads = list(self.reads)
            self.reads = []
        for path, records in ((AUDIT_FILE, pending), (READS_FILE, reads)):
            if not records:
                continue
            try:
                with open(path, "a", encoding="utf-8") as handle:
                    for record in records:
                        handle.write(json.dumps(record) + "\n")
            except OSError:
                pass

    def close(self) -> None:
        self.stopping = True
        self.thread.join(timeout=2)
        self.flush()


class SpikePlugin:
    """The public RoutingPlugin: one decision per request, one snapshot."""

    def __init__(self) -> None:
        self.store = StateStore(STATE_FILE)
        # A pin belongs to a session *and* to the candidate set it was made in.
        # The candidate set is the model group as the plugin sees it: the
        # public RoutingContext carries no model-group name, so the set of
        # candidate deployments is the identity of the group (the catalogue
        # keeps each group's deployment set distinct, see the ADR guardrail).
        # The same session id in another group must not inherit the pin.
        self.pins: dict[tuple, dict] = {}
        self.pin_lock = threading.Lock()

    def _prune(self, now: float) -> None:
        """Drop the expired pins; the caller holds the lock."""
        for key in [key for key, pin in self.pins.items() if pin["expires_at"] <= now]:
            del self.pins[key]

    def _pinned(self, key: tuple | None, now: float) -> str | None:
        """The live pin of this session and group; the caller holds the lock."""
        if key is None:
            return None
        pin = self.pins.get(key)
        if pin is None:
            return None
        if pin["expires_at"] <= now:
            del self.pins[key]
            return None
        return pin["deployment"]

    async def run(self, context: RoutingContext) -> RoutingContext:
        started = time.time()
        candidates = list(context.candidate_models)
        session_id = context.metadata.get("session_id") if context.metadata else None
        session_id = session_id if isinstance(session_id, str) else None
        if FAIL_MODE == "raise":
            raise RuntimeError("spike plugin failure mode")
        if REJECT_EMPTY and not candidates:
            # The refusal is a decision too: it goes into the audit trail, so
            # the probe can see that the plugin saw the request.
            self.store.remember({
                "started": started,
                "finished": time.time(),
                "state_version": 0,
                "candidates": candidates,
                "selected": None,
                "eligible": [],
                "rejected": {},
                "reasons": ["empty_candidates"],
                "affinity_influenced": False,
                "affinity_dropped": False,
                "manual_override_rejected": False,
                "session_id": session_id,
                "pinned": None,
                "request_file_reads": self.store.request_file_reads,
            })
            raise ValueError("the request named no model group to filter")
        key = (session_id, tuple(sorted(candidates))) if session_id else None
        # One lock over read-snapshot-decide-write: two concurrent turns of one
        # session must not both read "no pin" and pick two different
        # deployments, and an older snapshot must not drop a pin that a newer
        # snapshot established.
        with self.pin_lock:
            state = self.store.current()
            now = time.time()
            self._prune(now)
            pinned = self._pinned(key, now)
            decision = evaluate(state, candidates, TASK_CLASS, pinned, session_id=session_id)
            if decision["affinity_dropped"] and key is not None:
                self.pins.pop(key, None)
            if decision["selected"] and key is not None:
                if key not in self.pins and len(self.pins) >= MAX_PINS:
                    # The pin that expires first makes room for the new one.
                    oldest = min(self.pins, key=lambda item: self.pins[item]["expires_at"])
                    del self.pins[oldest]
                self.pins[key] = {"deployment": decision["selected"],
                                  "expires_at": now + PIN_TTL_SECONDS}
        context.candidate_models = [decision["selected"]] if decision["selected"] else []
        self.store.remember({
            "started": started,
            "finished": time.time(),
            "state_version": decision["state_version"],
            "candidates": candidates,
            "selected": decision["selected"],
            "eligible": decision["eligible"],
            "rejected": decision["rejected"],
            "reasons": decision["reasons"],
            "affinity_influenced": decision["affinity_influenced"],
            "affinity_dropped": decision["affinity_dropped"],
            "manual_override_rejected": decision["manual_override_rejected"],
            "session_id": session_id,
            "pinned": pinned,
            "request_file_reads": self.store.request_file_reads,
        })
        return context


plugin = SpikePlugin()
atexit.register(plugin.store.close)
