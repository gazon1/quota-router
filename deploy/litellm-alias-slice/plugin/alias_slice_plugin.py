"""Routing plugin for alias-slice: enforces the Go decision for this request.

Go is the source of truth for which deployment is chosen. The agent puts the
route's ``decision_id`` and ``session_id`` in the LiteLLM request metadata; the
plugin fetches exactly that decision from the controller and narrows the
candidate set to its ``chosen_deployment``. There is no latest-state fallback:
a missing, unknown, stale, or cross-session decision fails closed.

A request-scoped decision serves one dispatch. The plugin cannot keep that
promise in its own memory: a restarted gateway forgets every claim and two
replicas keep two independent lists. The controller therefore owns the record
of the consumption, and the plugin asks it to consume the decision before it
dispatches. The session-scoped path keeps its own contract, where one decision
of a session may serve several requests of that session, so the consumption is
off unless it is asked for.
"""

from __future__ import annotations

import asyncio
import atexit
import json
import os
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

from alias_slice_policy import (
    DECISION_UNAVAILABLE,
    NO_DECISION_ID,
    NO_SESSION_ID,
    evaluate,
    fail_closed,
    load_state,
)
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
REJECT_EMPTY = os.environ.get("ALIAS_REJECT_EMPTY", "1") == "1"
FAIL_MODE = os.environ.get("ALIAS_FAIL_MODE", "fail_closed")
# Single use of a decision. The request-scoped path (the Codex Router hook)
# gives every dispatch its own decision, so the gateway consumes the decision
# in the controller before it dispatches. The session-scoped path keeps its own
# contract, where one decision of a session may serve several requests of that
# session, so the consumption is off unless it is asked for.
CONSUME_DECISION = os.environ.get("ALIAS_CONSUME_DECISION", "0") == "1"


def _positive_seconds(value: object, default: float) -> float:
    try:
        parsed = float(value)
    except (TypeError, ValueError):
        return default
    return parsed if parsed > 0 else default


GO_TIMEOUT_SECONDS = _positive_seconds(os.environ.get("ALIAS_GO_TIMEOUT_SECONDS", "5"), 5.0)
AUDIT_BUFFER_LIMIT = 1000


class DecisionSource:
    """Fetches one request-scoped decision and records the plugin's audit trail."""

    def __init__(self, go_url: str, state_file: str) -> None:
        self.go_url = go_url
        self.state_file = state_file
        self.lock = threading.Lock()
        # One writer at a time: audit, reads and current.json share file paths,
        # and current.json uses one temporary name.
        self.write_lock = threading.Lock()
        self.last = None
        self.error = ""
        self.reads: list[float] = []
        self.request_file_reads = 0
        self.audit: list[dict] = []

    def fetch(self, decision_id: str, session_id: str) -> dict:
        if self.go_url:
            url = (
                self.go_url.rstrip("/")
                + "/v1/alias/decisions/"
                + urllib.parse.quote(decision_id, safe="")
                + "?session_id="
                + urllib.parse.quote(session_id, safe="")
            )
            request = urllib.request.Request(url)
            if GO_TOKEN:
                request.add_header("Authorization", f"Bearer {GO_TOKEN}")
            with urllib.request.urlopen(request, timeout=GO_TIMEOUT_SECONDS) as resp:
                raw = resp.read()
            text = raw.decode("utf-8") if isinstance(raw, (bytes, bytearray)) else str(raw)
        else:
            with self.lock:
                self.request_file_reads += 1
            with open(self.state_file, encoding="utf-8") as handle:
                text = handle.read()

        candidate = load_state(text)
        if candidate.get("decision_id") != decision_id:
            raise ValueError("decision id does not match the request")
        if candidate.get("session_id") != session_id:
            raise ValueError("decision session does not match the request")
        with self.lock:
            self.last = candidate
            self.error = ""
            self.reads.append(time.time())
        return candidate

    def remember(self, record: dict) -> None:
        with self.lock:
            self.audit.append(record)

    def consume(self, decision_id: str, session_id: str) -> dict:
        """Consumes one decision for one request in the controller.

        The controller owns the record, so exactly one caller of many wins:
        the losers are refused with a conflict and fail closed before any
        provider is called. A restart of this gateway and another replica of
        it share the record, because it does not live in their memory.

        The answer is the authoritative selection. A refusal of the controller
        itself is ambiguous: the consumption may have been written before the
        answer was lost, so the decision is treated as possibly consumed and
        the request fails closed without an upstream call.
        """
        if not self.go_url:
            raise ValueError("the controller cannot consume a decision: no controller url")
        url = (
            self.go_url.rstrip("/")
            + "/v1/alias/decisions/"
            + urllib.parse.quote(decision_id, safe="")
            + "/consume"
        )
        request = urllib.request.Request(
            url, data=json.dumps({"session_id": session_id}).encode("utf-8"), method="POST"
        )
        request.add_header("Content-Type", "application/json")
        if GO_TOKEN:
            request.add_header("Authorization", "Bearer " + GO_TOKEN)
        try:
            with urllib.request.urlopen(request, timeout=GO_TIMEOUT_SECONDS) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as exc:
            try:
                detail = exc.read().decode("utf-8", "replace")[:200]
            except Exception:  # noqa: BLE001
                detail = ""
            if exc.code == 409:
                raise ValueError("the decision was already consumed or is not consumable") from exc
            if exc.code == 404:
                raise ValueError("the decision is unknown for this session") from exc
            if exc.code == 400:
                raise ValueError("the consumption request was refused as malformed") from exc
            if exc.code == 401:
                raise ValueError("the controller refused the consumption request") from exc
            raise ValueError(f"the controller could not confirm the consumption: {exc.code} {detail}") from exc
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            # The consumption may have been written before the answer was
            # lost: the outcome is ambiguous, so the request fails closed.
            raise ValueError(f"the controller could not confirm the consumption: {exc}") from exc
        text = raw.decode("utf-8") if isinstance(raw, (bytes, bytearray)) else str(raw)
        try:
            answer = json.loads(text)
        except ValueError as exc:
            raise ValueError("the consumption answer is not json") from exc
        if not isinstance(answer, dict):
            raise ValueError("the consumption answer is not an object")
        if answer.get("decision_id") != decision_id or answer.get("session_id") != session_id:
            raise ValueError("the consumption answer names another decision")
        if answer.get("consumed") is not True:
            raise ValueError("the consumption answer does not prove the consumption")
        return answer

    def flush(self) -> None:
        # current.json is best-effort "last completed" diagnostics, never a
        # request history. audit.jsonl carries each request's decision identity
        # and outcome.
        with self.write_lock:
            with self.lock:
                audit = list(self.audit)
                self.audit.clear()
                reads = list(self.reads)
                self.reads.clear()
                state = self.last
                error = self.error
                request_file_reads = self.request_file_reads
            audit_failed = False
            if audit:
                try:
                    with open(AUDIT_FILE, "a", encoding="utf-8") as handle:
                        for record in audit:
                            handle.write(json.dumps(record, sort_keys=True) + "\n")
                except OSError:
                    audit_failed = True
            if reads:
                try:
                    with open(READS_FILE, "a", encoding="utf-8") as handle:
                        for stamp in reads:
                            handle.write(json.dumps({"read_at": stamp}) + "\n")
                except OSError:
                    pass
            current = {
                "version": state["version"] if state else 0,
                "decision_id": state.get("decision_id") if state else None,
                "session_id": state.get("session_id") if state else None,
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
            if audit_failed:
                # Keep a bounded failed batch for the next successful flush.
                with self.lock:
                    self.audit = (audit + self.audit)[-AUDIT_BUFFER_LIMIT:]

    def close(self) -> None:
        self.flush()


def _text(value: object) -> str:
    return value.strip() if isinstance(value, str) else ""


class AliasSlicePlugin:
    def __init__(self) -> None:
        self.store = DecisionSource(GO_URL, STATE_FILE)

    async def run(self, context: RoutingContext) -> RoutingContext:
        started = time.time()
        candidates = list(context.candidate_models)
        metadata = context.metadata if isinstance(context.metadata, dict) else {}
        session_id = _text(metadata.get("session_id"))
        decision_id = _text(metadata.get("decision_id"))
        if FAIL_MODE == "raise":
            raise RuntimeError("alias slice plugin failure mode")
        if REJECT_EMPTY and not candidates:
            self.store.remember(
                {
                    "started": started,
                    "finished": time.time(),
                    "state_version": 0,
                    "decision_id": decision_id or None,
                    "session_id": session_id or None,
                    "candidates": candidates,
                    "selected": None,
                    "eligible": [],
                    "rejected": {},
                    "reasons": ["empty_candidates"],
                    "request_file_reads": self.store.request_file_reads,
                    "consumed": False,
                    "consume_attempted": False,
                }
            )
            await asyncio.to_thread(self.store.flush)
            raise ValueError("the request named no model group to filter")

        error = ""
        consumed = False
        consume_attempted = False
        state = None
        if not decision_id:
            decision = fail_closed(candidates, NO_DECISION_ID)
            error = "request metadata has no decision_id"
        elif not session_id:
            decision = fail_closed(candidates, NO_SESSION_ID)
            error = "request metadata has no session_id"
        else:
            try:
                state = await asyncio.to_thread(self.store.fetch, decision_id, session_id)
                decision = evaluate(state, candidates)
                # The decision is consumed only when it can be applied to this
                # request. A request that the decision does not serve fails
                # closed without consuming the decision, so it cannot take
                # the decision of another dispatch away.
                if decision["selected"] and CONSUME_DECISION:
                    consume_attempted = True
                    answer = await asyncio.to_thread(self.store.consume, decision_id, session_id)
                    chosen = answer.get("selected_deployment")
                    if chosen and chosen != state["chosen_deployment"]:
                        raise ValueError("the consumed decision names another deployment")
                    consumed = True
            except Exception as exc:  # noqa: BLE001
                error = str(exc)[:200]
                with self.store.lock:
                    self.store.error = error
                decision = fail_closed(candidates, DECISION_UNAVAILABLE)

        context.candidate_models = [decision["selected"]] if decision["selected"] else []
        audit = {
            "started": started,
            "finished": time.time(),
            "state_version": decision["state_version"],
            "decision_id": decision_id or None,
            "session_id": session_id or None,
            "candidates": candidates,
            "selected": decision["selected"],
            "eligible": decision["eligible"],
            "rejected": decision["rejected"],
            "reasons": decision["reasons"],
            "request_file_reads": self.store.request_file_reads,
            "consumed": consumed,
            "consume_attempted": consume_attempted,
        }
        if error:
            audit["error"] = error
        self.store.remember(audit)
        await asyncio.to_thread(self.store.flush)
        return context


plugin = AliasSlicePlugin()
atexit.register(plugin.store.close)
