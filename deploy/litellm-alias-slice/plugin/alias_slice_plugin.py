"""Routing plugin for alias-slice: enforces Go-chosen deployment.

Wiring (end-to-end): Go is the source of truth for which deployment (alias identity)
is chosen. Go publishes the decision via ALIAS_GO_URL (HTTP GET returning JSON with
version, observed_at, max_age_seconds, chosen_deployment) OR, for offline/local
slices, via a file at ALIAS_STATE_FILE. This plugin polls the source in the
background and applies it on the request path (fail-closed). It never chooses a
route, never polls quota, never owns a lease—only applies the Go decision.

Request path reads only the in-memory snapshot published by the poller thread.
Missing/stale/corrupt/rolled-back state => no usable snapshot => fail closed.
"""

from __future__ import annotations

import atexit
import hashlib
import json
import os
import threading
import time
import urllib.request

from alias_slice_policy import evaluate, load_state
from litellm.types.router import RoutingContext

GO_URL = os.environ.get("ALIAS_GO_URL", "").strip()
# Bearer token for the controller, read from the environment or from a mounted
# secret file (the controller supports the same file-based form). The file wins
# only when the variable is unset, and both are read when the plugin starts.
def _go_token() -> str:
    value = os.environ.get("ALIAS_GO_TOKEN", "").strip()
    if value:
        return value
    path = os.environ.get("ALIAS_GO_TOKEN_FILE", "").strip()
    if path:
        try:
            with open(path, encoding="utf-8") as handle:
                return handle.read().strip()
        except OSError:
            return ""
    return ""


GO_TOKEN = _go_token()
STATE_FILE = os.environ.get("ALIAS_STATE_FILE", "/slice-out/state.json")
AUDIT_FILE = os.environ.get("ALIAS_AUDIT_FILE", "/slice-out/audit.jsonl")
READS_FILE = os.environ.get("ALIAS_READS_FILE", "/slice-out/reads.jsonl")
CURRENT_FILE = os.environ.get("ALIAS_CURRENT_FILE", "/slice-out/current.json")
POLL_SECONDS = float(os.environ.get("ALIAS_POLL_SECONDS", "0.2"))
REJECT_EMPTY = os.environ.get("ALIAS_REJECT_EMPTY", "1") == "1"
FAIL_MODE = os.environ.get("ALIAS_FAIL_MODE", "fail_closed")


class StateStore:
    """Publishes the newest valid state from Go (HTTP) or file; request path reads memory only."""

    def __init__(self, go_url: str, state_file: str) -> None:
        self.go_url = go_url
        self.state_file = state_file
        self.lock = threading.Lock()
        self.state = None
        self.version = 0
        self.digest = ""
        self.error = ""
        self.reads: list[float] = []
        self.request_file_reads = 0  # for diagnostics parity
        self.audit: list[dict] = []
        self.stopping = False
        self.thread = threading.Thread(target=self.loop, daemon=True)
        self.thread.start()

    def loop(self) -> None:
        while not self.stopping:
            self.poll()
            self.flush()
            time.sleep(POLL_SECONDS)

    def fetch(self) -> tuple[str, dict]:
        if self.go_url:
            url = self.go_url.rstrip("/") + "/v1/alias/state"
            request = urllib.request.Request(url)
            if GO_TOKEN:
                request.add_header("Authorization", f"Bearer {GO_TOKEN}")
            with urllib.request.urlopen(request, timeout=1) as resp:
                raw = resp.read()
            text = raw.decode("utf-8") if isinstance(raw, (bytes, bytearray)) else str(raw)
            candidate = load_state(text)
            return text, candidate
        # file mode
        if threading.current_thread() is not self.thread:
            with self.lock:
                self.request_file_reads += 1
        with open(self.state_file, encoding="utf-8") as handle:
            text = handle.read()
        candidate = load_state(text)
        return text, candidate

    def poll(self) -> None:
        try:
            text, candidate = self.fetch()
            stamp = time.time()
        except Exception as exc:  # noqa: BLE001
            with self.lock:
                self.state = None
                self.error = str(exc)[:200]
            return
        digest = hashlib.sha256(text.encode()).hexdigest()
        with self.lock:
            if candidate["version"] < self.version:
                self.state = None
                self.error = f"rollback: seen {self.version}, got {candidate['version']}"
                return
            if candidate["version"] == self.version and digest != self.digest:
                self.state = None
                self.error = "state changed under the same version"
                return
            self.state = candidate
            self.version = candidate["version"]
            self.digest = digest
            self.error = ""
            self.reads.append(stamp)

    def current(self):
        with self.lock:
            return self.state

    def remember(self, record: dict) -> None:
        with self.lock:
            self.audit.append(record)

    def flush(self) -> None:
        with self.lock:
            audit = list(self.audit)
            self.audit.clear()
            reads = list(self.reads)
            self.reads.clear()
            state = self.state
            error = self.error
            request_file_reads = self.request_file_reads
        if audit:
            try:
                with open(AUDIT_FILE, "a", encoding="utf-8") as handle:
                    for record in audit:
                        handle.write(json.dumps(record, sort_keys=True) + "\n")
            except OSError:
                pass
        if reads:
            try:
                with open(READS_FILE, "a", encoding="utf-8") as handle:
                    for stamp in reads:
                        handle.write(json.dumps({"read_at": stamp}) + "\n")
            except OSError:
                pass
        current = {
            "version": state["version"] if state else 0,
            "error": error,
            "request_file_reads": request_file_reads,
            "source": "go" if self.go_url else "file",
        }
        try:
            tmp = CURRENT_FILE + ".tmp"
            with open(tmp, "w", encoding="utf-8") as handle:
                json.dump(current, handle)
            os.replace(tmp, CURRENT_FILE)
        except OSError:
            pass

    def close(self) -> None:
        self.stopping = True
        self.thread.join(timeout=2)
        self.flush()


_TICKET_METADATA_KEYS = ("decision_ticket", "alias_decision_ticket", "ticket")
_TICKET_HEADER_KEYS = (
    "x-decision-ticket",
    "x-alias-decision-ticket",
    "x-quota-router-decision-ticket",
)


def request_ticket(metadata: dict) -> str | None:
    """Return the exact ticket the caller presented.

    Metadata keys are the primary contract. Codex Router can preserve a static
    generic-provider header but has no public request-scoped metadata hook yet,
    so LiteLLM's request metadata also exposes the inbound headers under
    ``metadata["headers"]``. Accept that path only as an exact-match source; a
    wrong metadata ticket still wins over a matching header and fails closed.
    """
    for key in _TICKET_METADATA_KEYS:
        value = metadata.get(key)
        if isinstance(value, str) and value.strip():
            return value.strip()
    headers = metadata.get("headers")
    if isinstance(headers, dict):
        normalized = {str(key).lower(): value for key, value in headers.items()}
        for key in _TICKET_HEADER_KEYS:
            value = normalized.get(key)
            if isinstance(value, str) and value.strip():
                return value.strip()
    return None


class AliasSlicePlugin:
    def __init__(self) -> None:
        self.store = StateStore(GO_URL, STATE_FILE)

    async def run(self, context: RoutingContext) -> RoutingContext:
        started = time.time()
        candidates = list(context.candidate_models)
        session_id = context.metadata.get("session_id") if context.metadata else None
        session_id = session_id if isinstance(session_id, str) else None
        if FAIL_MODE == "raise":
            raise RuntimeError("alias slice plugin failure mode")
        if REJECT_EMPTY and not candidates:
            self.store.remember(
                {
                    "started": started,
                    "finished": time.time(),
                    "state_version": 0,
                    "candidates": candidates,
                    "selected": None,
                    "eligible": [],
                    "rejected": {},
                    "reasons": ["empty_candidates"],
                    "session_id": session_id,
                    "request_file_reads": self.store.request_file_reads,
                }
            )
            raise ValueError("the request named no model group to filter")
        state = self.store.current()
        metadata = context.metadata if isinstance(context.metadata, dict) else {}
        presented_ticket = request_ticket(metadata)
        if state is not None:
            state_ticket = state.get("ticket") if isinstance(state, dict) else ""
            ticket_mismatch = presented_ticket is None or not state_ticket or presented_ticket != state_ticket
        else:
            ticket_mismatch = False
        if ticket_mismatch:
            self.store.remember(
                {
                    "started": started,
                    "finished": time.time(),
                    "state_version": state.get("version", 0) if isinstance(state, dict) else 0,
                    "candidates": candidates,
                    "selected": None,
                    "eligible": [],
                    "rejected": {},
                    "reasons": ["invalid_ticket"],
                    "session_id": session_id,
                    "request_file_reads": self.store.request_file_reads,
                }
            )
            context.candidate_models = []
            return context
        decision = evaluate(state, candidates)
        context.candidate_models = [decision["selected"]] if decision["selected"] else []
        self.store.remember(
            {
                "started": started,
                "finished": time.time(),
                "state_version": decision["state_version"],
                "candidates": candidates,
                "selected": decision["selected"],
                "eligible": decision["eligible"],
                "rejected": decision["rejected"],
                "reasons": decision["reasons"],
                "session_id": session_id,
                "request_file_reads": self.store.request_file_reads,
            }
        )
        return context


plugin = AliasSlicePlugin()
atexit.register(plugin.store.close)
