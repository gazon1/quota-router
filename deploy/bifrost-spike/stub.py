#!/usr/bin/env python3
"""The Controller and the upstream double of the Bifrost proofs.

The double is a Litestar application. The routes are the HTTP contract the
proofs measure, the state of a run belongs to the instance of the
application and is reached through the application state, and the streams
that a proof holds at a barrier wait on an AnyIO event instead of a thread
of their own.

Every upstream instance has its own path, credential and recorded call list.
The instances of a run are named in the environment of the run
(STUB_INSTANCES), so a proof of three providers serves three instances and a
proof of two serves two: the double is not bound to two providers. The
controller returns instance-qualified deployment identities. Only routing
metadata and call counts are recorded; prompts are never stored.

The double is also the barrier of the proofs that need a stream to be in
flight at a known moment: an instance in the mode "hold" keeps its streams
open at a barrier after the first event, until the proof releases them. The
proof of the shutdown uses it to stop the gateway while a stream is really
open, instead of hoping that it is.
"""
import copy
import hmac
import json
import os
import time
from dataclasses import dataclass
from typing import Any, Dict, List, Optional, Tuple

import anyio
from litestar import Litestar, Request, Response, get, post
from litestar.datastructures import State
from litestar.params import FromPath, FromQuery, JSONBody
from litestar.response import Stream

# The headers that carry the identity of the request at the provider. The
# proof of the concurrency needs to tell which dispatch belongs to which
# request of the burst, and the identity of the request is the only thing
# the provider sees of it.
IDENTITY_HEADERS = ("x-quota-request-id", "x-request-id", "request-id",
                    "x-bf-request-id", "x-requestid")
# The longest a stream waits at the barrier. A proof that dies leaves no
# stream of the double waiting forever.
HOLD_TIMEOUT = 300
# The credential the upstream double expects of a call. The gateway of the
# run calls the upstream with this key, and the double compares the
# credential of a call with it: the state of the double keeps the answer of
# the comparison and never the secret that answers it.
UPSTREAM_KEY = "stub-key"
# The upstream instances of the run. The names are the first segment of the
# path of the double of an instance, and every instance has its own name,
# its own path and its own credential.
DEFAULT_INSTANCES = ("a", "b")
# The wait of the timeout mode and the pause between two chunks of a stream
# are read from the environment of the run, so a test shortens them without
# waiting for the whole of them.
TIMEOUT_DELAY = 10.0
STREAM_DELAY = 0.05
# The fields of a usage event. The set is closed, like the report of the
# production ingestion: an unknown field is refused instead of ignored, so
# a report cannot slip a prompt or a conversation through an event.
USAGE_FIELDS = frozenset({
    "request_id", "attempt", "provider", "model", "task_class", "route_source",
    "input_tokens", "output_tokens", "provenance", "input_provenance",
    "output_provenance", "source", "outcome", "error_class", "stream_state",
    "ttft_ms", "latency_ms", "decision_id", "attempt_id", "observed_at",
})
# The channels a token count can come from (internal/store/types.go).
TOKEN_PROVENANCE = frozenset({
    "provider_reported", "proxy_reported", "agent_reported", "estimated", "reported",
})


def timeout_delay() -> float:
    """The wait of the timeout mode, in seconds."""
    try:
        return float(os.environ.get("STUB_TIMEOUT_DELAY", TIMEOUT_DELAY))
    except ValueError:
        return TIMEOUT_DELAY


def stream_delay() -> float:
    """The pause between two chunks of a streamed answer, in seconds."""
    try:
        return float(os.environ.get("STUB_STREAM_DELAY", STREAM_DELAY))
    except ValueError:
        return STREAM_DELAY


def instances() -> List[str]:
    """The names of the upstream instances of this run.

    The names come from the environment of the run, so the double serves as
    many instances as the proof needs: the number of the providers of a
    catalogue is not a property of the double.
    """
    raw = os.environ.get("STUB_INSTANCES", "")
    names = [name.strip() for name in raw.split(",") if name.strip()]
    return names or list(DEFAULT_INSTANCES)


def expected_upstream_key(instance: str = "") -> str:
    """The credential the upstream double expects of a call.

    Every instance has its own credential: a proof of two providers needs
    two keys, and a call of one provider with the key of the other is a
    call of the wrong account.
    """
    if instance:
        specific = os.environ.get("STUB_UPSTREAM_KEY_%s" % instance.upper())
        if specific:
            return specific
    return os.environ.get("STUB_UPSTREAM_KEY", UPSTREAM_KEY)


def authorized_call(header: str, expected: str) -> bool:
    """Tell whether a call carries the expected credential.

    The comparison is in constant time and it answers a question: it does
    not keep the credential, not even a part of it.
    """
    if not expected or not header:
        return False
    prefix = "Bearer "
    if len(header) <= len(prefix) or header[:len(prefix)].lower() != prefix.lower():
        return False
    return hmac.compare_digest(header[len(prefix):].strip(), expected)


def usage_identity(body: Any) -> Tuple[Optional[str], Optional[int]]:
    """The identity of the attempt an event belongs to.

    The Controller of the deployment deduplicates on the request and the
    number of the attempt, so the double does the same: a delivery of the
    same attempt is the same observation, whatever the moment of the
    delivery is.
    """
    if not isinstance(body, dict):
        return (None, None)
    request_id = body.get("request_id")
    attempt = body.get("attempt")
    if not isinstance(request_id, str) or not request_id.strip():
        return (None, None)
    if isinstance(attempt, bool) or not isinstance(attempt, int) or attempt < 1:
        return (None, None)
    return (request_id.strip(), attempt)


def tool_call_ids(body: Any) -> List[str]:
    """The ids of the tool calls of the history of a request.

    The identity of a tool is metadata and the content of a message is
    not: the state of the double keeps the ids of the tool calls and
    never a message.
    """
    ids: List[str] = []
    if not isinstance(body, dict):
        return ids
    for message in body.get("messages") or []:
        if not isinstance(message, dict):
            continue
        for call in message.get("tool_calls") or []:
            if isinstance(call, dict) and isinstance(call.get("id"), str):
                ids.append(call["id"])
    return ids


def tool_results(body: Any) -> int:
    """The number of the results of the tools of the history of a request."""
    if not isinstance(body, dict):
        return 0
    count = 0
    for message in body.get("messages") or []:
        if isinstance(message, dict) and message.get("role") == "tool":
            count += 1
    return count


def token_problem(name: str, body: Dict[str, Any]) -> str:
    """Tell what is wrong with the count of a channel, or nothing."""
    count = body.get("%s_tokens" % name)
    specific = body.get("%s_provenance" % name)
    fallback = body.get("provenance")
    channel = specific if isinstance(specific, str) and specific.strip() else fallback
    if isinstance(channel, str):
        channel = channel.strip()
    if not channel:
        if count is None:
            return ""
        return "the %s tokens must state their provenance" % name
    if channel not in TOKEN_PROVENANCE:
        return "the %s provenance %r is not a documented provenance" % (name, channel)
    if count is None:
        return ""
    if isinstance(count, bool) or not isinstance(count, int) or count < 0:
        return "the %s tokens must be a number that is not negative" % name
    return ""


def usage_event_problem(body: Any) -> str:
    """Tell what is wrong with a usage event, or nothing.

    The rules are the rules of the production ingestion: the body is a
    closed set of fields, the identity of the attempt is mandatory, and a
    report that breaks a rule is refused before anything is stored.
    """
    if body is None:
        return "the usage event has no body"
    if not isinstance(body, dict):
        return "the usage event is not an object"
    unknown = sorted(set(body) - USAGE_FIELDS)
    if unknown:
        return "the usage event has an unknown field %r" % unknown[0]
    request_id = body.get("request_id")
    if not isinstance(request_id, str) or not request_id.strip():
        return "the usage event has no request id"
    attempt = body.get("attempt")
    if isinstance(attempt, bool) or not isinstance(attempt, int):
        return "the attempt of the usage event is not a number"
    if attempt < 1:
        return "the attempt of the usage event must be 1 or more"
    for field in ("provider", "source"):
        value = body.get(field)
        if not isinstance(value, str) or not value.strip():
            return "the usage event has no %s" % field
    for name in ("input", "output"):
        problem = token_problem(name, body)
        if problem:
            return problem
    return ""


@dataclass
class ControlBody:
    """The body of the control of the double."""

    instance: Optional[str] = None
    decision: Optional[str] = None
    deployment: Optional[str] = None
    session: Optional[str] = None
    status: int = 0
    mode: str = "ok"
    after: int = 1
    delay: Optional[int] = None
    usage_status: Optional[int] = None
    # The stamp of a decision the proof registers: an old one is an expired
    # decision, and a malformed one is a document the gateway cannot trust.
    observed_at: Optional[str] = None
    max_age_seconds: Optional[int] = None
    malformed: Optional[bool] = None


class TruncatedStream(Exception):
    """The stream of the upstream stops in the middle of the answer."""


class StubState:
    """The state of one run of the double.

    The state belongs to the instance of the application: two applications
    in the same process do not share a decision, a consumption or a call.

    Every mutation of the state is synchronous and happens between two
    awaits, so the event loop cannot interleave two of them: the
    consumption of a decision is atomic without a lock of its own.

    A case of a proof is a generation of the state. A reset starts a new
    generation, and a stream of the generation before it does not touch
    the counters of the generation after it.

    Every operation of the state is synchronous and happens between two
    awaits, so the event loop cannot interleave two of them: a check and
    the change that follows it are one piece of work, and the lock of the
    state is the event loop itself.
    """

    def __init__(self) -> None:
        self._instances = instances()
        self._holds = {name: False for name in self._instances}
        self._hold_events: Dict[str, anyio.Event] = {}
        self._generation = 0
        # The streams that are open now: the token of the stream and the
        # generation it belongs to.
        self._streams: Dict[int, int] = {}
        self._next_token = 0
        self._clear()

    # The state of the double, and its reset. The reset is the beginning of
    # a case of a proof: the calls, the admissions, the consumptions and the
    # usage events of the case before it are not the state of this one.
    def _clear(self) -> None:
        self.calls: List[Dict[str, Any]] = []
        self.next_call_id = 0
        self.controller: List[Dict[str, Any]] = []
        self.consumes: List[Dict[str, Any]] = []
        self.admits: List[Dict[str, Any]] = []
        self.consumed: Dict[str, str] = {}
        self.disconnects = 0
        self.complete = 0
        self.open_streams = 0
        self.held = 0
        self.usage: List[Dict[str, Any]] = []
        self.usage_conflicts = 0
        self.usage_duplicates = 0
        self.usage_status = 0
        self.behavior = {name: {"status": 0, "mode": "ok", "delay": 0}
                         for name in self._instances}
        # The decisions a proof registered for its own cases.
        self.decisions: Dict[str, Dict[str, str]] = {}
        # The barrier of the case before is not the barrier of this one:
        # a stream of the new case does not wait at a barrier that the
        # case before held.
        self._holds = {name: False for name in self._instances}
        self._hold_events = {}

    def unfinished_calls(self) -> List[Dict[str, Any]]:
        """The provider calls of the case that are not finished yet.

        A call is registered before its stream is opened, and it ends
        when the stream of it ends: a call that is registered or open
        belongs to the case of the proof that made it.
        """
        return [call for call in self.calls
                if call.get("lifecycle") in ("registered", "open")]

    def reset(self) -> bool:
        """Start a new case of a proof and report whether it started.

        The reset refuses itself while a provider call of the case before
        is not finished: a call is registered before its stream is opened,
        and a reset that cleared the state under such a call would count
        the stream of the old case into the counters of the new one and
        would close it into a negative number of open streams.

        The check and the reset are one piece of work: there is no await
        between them, so no other operation of the double can slip in
        between the two.

        A reset does not release the streams that wait at the barrier:
        the release is a step of its own (/release), and a reset that
        released them would end the case of the proof in the middle of
        its stream.

        False means that the reset was refused: the state of the case
        before is still the state of the double, and the caller of the
        reset has to say so.
        """
        if self.unfinished_calls():
            return False
        self._generation += 1
        self._clear()
        return True

    def snapshot(self) -> Dict[str, Any]:
        """The state of the double, as the proofs read it.

        The snapshot is a copy: the state of the double goes on without it,
        and a proof that reads the snapshot reads the state of the moment
        it asked for and not the state of the moment it looks at it.
        """
        return {
            "calls": copy.deepcopy(self.calls),
            "next_call_id": self.next_call_id,
            "controller": copy.deepcopy(self.controller),
            "consumes": copy.deepcopy(self.consumes),
            "admits": copy.deepcopy(self.admits),
            "consumed": dict(self.consumed),
            "disconnects": self.disconnects,
            "complete": self.complete,
            "open_streams": self.open_streams,
            "held": self.held,
            "usage": copy.deepcopy(self.usage),
            "usage_conflicts": self.usage_conflicts,
            "usage_duplicates": self.usage_duplicates,
            "usage_status": self.usage_status,
            "behavior": copy.deepcopy(self.behavior),
        }

    # The barrier of the held streams. A stream of a held instance waits on
    # it after its first event, and the state of the double says how many
    # streams wait there, so the proof can wait for the barrier instead of
    # sleeping.
    def _hold_event(self, instance: str) -> anyio.Event:
        event = self._hold_events.get(instance)
        if event is None:
            event = anyio.Event()
            self._hold_events[instance] = event
        return event

    def hold_streams(self, instance: str, hold: bool) -> None:
        """Hold the streams of an instance at the barrier, or let them go."""
        previous = self._hold_events.get(instance)
        if hold:
            self._hold_events[instance] = anyio.Event()
        self._holds[instance] = hold
        if previous is not None:
            # The streams that waited at the previous barrier of the
            # instance wake up and read the new state of the barrier.
            previous.set()

    def release_streams(self) -> None:
        """Release every stream that waits at the barrier."""
        for instance in self._holds:
            self._holds[instance] = False
        events = list(self._hold_events.values())
        for event in events:
            event.set()

    async def wait_for_release(self, instance: str) -> bool:
        """Wait at the barrier. False when the wait ran out of time."""
        while True:
            if not self._holds.get(instance):
                return True
            event = self._hold_event(instance)
            try:
                with anyio.fail_after(HOLD_TIMEOUT):
                    await event.wait()
            except TimeoutError:
                return False

    def enter_barrier(self, token: int) -> None:
        if self._streams.get(token) == self._generation:
            self.held += 1

    def leave_barrier(self, token: int) -> None:
        if self._streams.get(token) == self._generation:
            self.held -= 1

    def set_decision(self, decision_id: str, session_id: str, deployment: str,
                     observed_at: str = "", max_age_seconds: int = 0,
                     malformed: bool = False) -> None:
        """Register the decision of a proof.

        A proof that serves several providers needs a decision per
        provider instance, and the decision names the deployment the
        request is bound to. The decision is bound to the session that
        registered it, like every other decision of the Controller.
        """
        self.decisions[decision_id] = {
            "session": session_id,
            "deployment": deployment,
            "observed_at": observed_at,
            "max_age_seconds": int(max_age_seconds or 0),
            "malformed": bool(malformed),
        }

    # The decision of the controller. A decision of the family of the proof
    # is a decision of its own, so a concurrency proof can send many
    # dispatches at once without sharing one decision between them.
    def decision_for(self, decision_id: str, session_id: str) -> Tuple[int, Dict[str, Any]]:
        now = time.time()
        doc = {
            "document_version": 1,
            "version": 1,
            "observed_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now)),
            "max_age_seconds": 600,
            "chosen_deployment": "stub-account-a/anything",
            "decision_id": decision_id,
            "session_id": session_id,
        }
        registered = self.decisions.get(decision_id)
        if registered is not None:
            if registered["session"] != session_id:
                return 404, {"error": "not found"}
            doc["chosen_deployment"] = registered["deployment"]
            if registered.get("observed_at"):
                # A decision that is already old when the gateway reads it:
                # the stamp of the document is the moment the Controller
                # issued it.
                doc["observed_at"] = registered["observed_at"]
            if registered.get("max_age_seconds"):
                doc["max_age_seconds"] = int(registered["max_age_seconds"])
            if registered.get("malformed"):
                # A document of a state the gateway does not trust: the
                # version of the document is not the supported one.
                doc["version"] = 0
            return 200, doc
        if decision_id == "dec-a" and session_id == "sess-a":
            return 200, doc
        if decision_id == "dec-b" and session_id == "sess-b":
            doc["chosen_deployment"] = "stub-account-b/anything"
            return 200, doc
        if decision_id == "dec-real" and session_id == "sess-real":
            doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
            return 200, doc
        if decision_id == "dec-expired" and session_id == "sess-a":
            doc["observed_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - 1200))
            return 200, doc
        if decision_id == "dec-mismatch" and session_id == "sess-a":
            doc["decision_id"] = "dec-other"
            return 200, doc
        if decision_id.startswith("dec-u") and session_id == "sess-" + decision_id[len("dec-"):]:
            if decision_id.startswith("dec-ub"):
                doc["chosen_deployment"] = "stub-account-b/anything"
            else:
                doc["chosen_deployment"] = "stub-account-a/anything"
            return 200, doc
        # A family of fresh decisions that choose the managed provider of the
        # deployment: the proof of the recovery needs a request of the real
        # managed path, and every decision of the family is consumed once.
        if decision_id.startswith("dec-m") and session_id == "sess-" + decision_id[len("dec-"):]:
            doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
            return 200, doc
        # The decision of an ambiguous consumption: the read of the decision
        # succeeds, the consumption fails in a way the gateway cannot
        # interpret.
        if decision_id == "dec-ambiguous" and session_id == "sess-ambiguous":
            return 200, doc
        return 404, {"error": "not found"}

    def record_controller_read(self, decision_id: str, session_id: str) -> None:
        self.controller.append({"id": decision_id, "session": session_id})

    def consume(self, decision_id: str, session_id: str) -> Tuple[int, Dict[str, Any]]:
        """Consume a decision, exactly once.

        The consumption is atomic: the first caller of a decision wins it,
        the others are refused with the conflict answer. The answer of the
        winner carries the authoritative deployment.
        """
        status, doc = self.decision_for(decision_id, session_id)
        if status != 200 or doc.get("session_id") != session_id:
            self.consumes.append({"id": decision_id, "session": session_id, "status": 404})
            return 404, {"error": "not found"}
        if decision_id == "dec-ambiguous":
            # The controller failed after it may have written the consumption.
            self.consumes.append({"id": decision_id, "session": session_id, "status": 500})
            return 500, {"error": "the controller failed"}
        if self.consumed.get(decision_id):
            self.consumes.append({"id": decision_id, "session": session_id, "status": 409})
            return 409, {"error": "decision already consumed"}
        self.consumed[decision_id] = session_id
        self.consumes.append({"id": decision_id, "session": session_id, "status": 200})
        provider = doc["chosen_deployment"].split("/", 1)[0]
        return 200, {
            "decision_id": decision_id,
            "session_id": session_id,
            "consumed": True,
            "selected_alias": provider,
            "selected_provider": provider,
            "selected_deployment": doc["chosen_deployment"],
        }

    def admit(self, decision_id: str, session_id: str, attempt: str,
              request_id: str, attempt_number: str) -> bool:
        """Admit an attempt of a decision the controller knows."""
        status, _doc = self.decision_for(decision_id, session_id)
        if status != 200:
            return False
        self.admits.append({
            "id": decision_id,
            "session": session_id,
            "attempt": attempt,
            "request_id": request_id[:256],
            "attempt_number": attempt_number[:16],
        })
        return True

    def record_usage(self, event: Any) -> Tuple[int, Dict[str, Any]]:
        """Record a usage event, once per attempt of a request.

        The double keeps the contract of the Controller of the deployment:
        the identity of an attempt is the request and the number of the
        attempt, and a repeated delivery of that identity is not a second
        observation. A repeated delivery of the same identity with another
        content is a conflict and is refused.

        An event that is not an event is refused before the store is
        touched, and a refusal of the Controller does not record the event:
        the gateway has to keep it and deliver it again later.
        """
        problem = usage_event_problem(event)
        if problem:
            return 400, {"error": problem}
        usage_status = self.usage_status
        if usage_status:
            return usage_status, {"ok": True}
        identity = usage_identity(event)
        for known in self.usage:
            if usage_identity(known) != identity:
                continue
            if known == event:
                # The same event, delivered again: one observation.
                self.usage_duplicates += 1
                return 202, {"ok": True, "duplicate": True}
            # The same identity, another content: a conflict.
            self.usage_conflicts += 1
            return 409, {"error": "usage event id already reported with different content"}
        self.usage.append(copy.deepcopy(event))
        return 202, {"ok": True}

    def set_usage_status(self, status: int) -> None:
        self.usage_status = int(status or 0)

    def set_behavior(self, instance: str, behavior: Dict[str, Any]) -> None:
        self.behavior[instance] = behavior

    def instance_names(self) -> List[str]:
        """The names of the upstream instances of this run."""
        return list(self._instances)

    def behavior_of(self, instance: str) -> Dict[str, Any]:
        return dict(self.behavior.get(instance, {"status": 0, "mode": "ok", "delay": 0}))

    def register_call(self, call: Dict[str, Any]) -> Dict[str, Any]:
        """Register a provider call and return it.

        The lifecycle of the call is the identity of the proof: a global
        counter cannot say which request broke or finished, but the call
        itself can.
        """
        self.next_call_id += 1
        call["call_id"] = self.next_call_id
        self.calls.append(call)
        return call

    def open_stream(self, call: Dict[str, Any]) -> int:
        """Open a stream and return the token of the stream."""
        token = self._next_token
        self._next_token += 1
        self._streams[token] = self._generation
        self.open_streams += 1
        call["lifecycle"] = "open"
        call["stream_opened"] = True
        call["stream_open"] = True
        return token

    def finish_stream(self, token: int, call: Dict[str, Any], outcome: str) -> None:
        """Close a stream and say how it ended.

        A stream of the case before a reset does not touch the counters of
        the case after it: the state of a new case is not the state of the
        streams that ended in the middle of it.

        The outcome is "completed" for an answer that arrived whole,
        "disconnected" for a caller that went away and "truncated" for an
        answer that stopped in the middle: a truncated answer is neither a
        complete answer nor a caller that walked away.
        """
        generation = self._streams.pop(token, None)
        if generation is None:
            return
        if generation == self._generation:
            if outcome == "completed":
                self.complete += 1
                call["lifecycle"] = "completed"
                call["stream_finished"] = True
            elif outcome == "disconnected":
                self.disconnects += 1
                call["lifecycle"] = "disconnected"
                call["stream_disconnected"] = True
            else:
                call["lifecycle"] = "truncated"
            call["stream_open"] = False
            self.open_streams -= 1

    def complete_call(self, call: Dict[str, Any]) -> None:
        call["lifecycle"] = "completed"


@get("/health")
async def health() -> Dict[str, Any]:
    """The readiness of the double.

    A proof waits for this endpoint instead of sleeping for a moment and
    hoping that the double is up.
    """
    return {"ok": True}


@get("/state")
async def read_state(state: State) -> Dict[str, Any]:
    """The state of the double: the calls, the decisions, the usage."""
    return state.stub.snapshot()


@post("/reset", status_code=200)
async def reset(state: State) -> Response:
    """Reset the double and start a new case of a proof.

    The reset refuses itself while a provider call of the case before is
    not finished: the answer is 409 and the state of the double is the
    state of the case before, unchanged. A reset does not release the
    streams that wait at the barrier: the release is a step of its own
    (/release).
    """
    if not state.stub.reset():
        return Response(content={"error": "the calls of the double are not finished"},
                        status_code=409)
    return Response(content={"ok": True})


@post("/release", status_code=200)
async def release(state: State) -> Dict[str, Any]:
    """Release the streams that wait at the barrier."""
    state.stub.release_streams()
    return {"ok": True}


@post("/control", status_code=200)
async def control(data: JSONBody[ControlBody], state: State) -> Response:
    """Change the behavior of the double."""
    stub = state.stub
    if data.usage_status is not None:
        stub.set_usage_status(int(data.usage_status or 0))
        return Response(content={"ok": True, "usage_status": data.usage_status})
    if data.decision:
        if not data.deployment:
            return Response(content={"error": "a decision needs a deployment"}, status_code=400)
        stub.set_decision(data.decision, data.session or "", data.deployment,
                          observed_at=data.observed_at or "",
                          max_age_seconds=int(data.max_age_seconds or 0),
                          malformed=bool(data.malformed))
        return Response(content={"ok": True, "decision": data.decision})
    instance = data.instance
    if instance not in stub.instance_names():
        return Response(content={"error": "instance must be one of %s"
                                  % ", ".join(stub.instance_names())}, status_code=400)
    behavior = {
        "status": int(data.status or 0),
        "mode": data.mode or "ok",
        "after": int(data.after or 1),
        "delay": int(data.delay or 0),
    }
    stub.set_behavior(instance, behavior)
    # A held instance keeps its streams at the barrier after the first
    # event, so a proof can stop the gateway while a stream is really in
    # flight.
    stub.hold_streams(instance, behavior["mode"] == "hold")
    return Response(content={"ok": True, "behavior": stub.snapshot()["behavior"]})


@get("/v1/alias/decisions/{decision_id:str}")
async def read_decision(decision_id: FromPath[str], state: State,
                        session_id: FromQuery[str] = "") -> Response:
    """The decision of the controller for a session."""
    stub = state.stub
    stub.record_controller_read(decision_id, session_id)
    status, doc = stub.decision_for(decision_id, session_id)
    return Response(content=doc, status_code=status)


@post("/v1/alias/decisions/{decision_id:str}/consume", status_code=200)
async def consume_decision(decision_id: FromPath[str], state: State,
                           data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
    """Consume a decision, exactly once."""
    stub = state.stub
    session = data.get("session_id", "") if isinstance(data, dict) else ""
    if not isinstance(session, str):
        # A session that is not a string is not a session: the decision is
        # not consumed and the caller is told that it is not found.
        session = ""
    status, doc = stub.consume(decision_id, session)
    return Response(content=doc, status_code=status)


@post("/v1/alias/decisions/{decision_id:str}/admit", status_code=200)
async def admit_decision(request: Request, decision_id: FromPath[str], state: State,
                         data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
    """Admit an attempt of a decision the controller knows."""
    stub = state.stub
    body = data if isinstance(data, dict) else {}
    admitted = stub.admit(
        decision_id,
        str(body.get("session_id") or ""),
        str(body.get("attempt_id") or ""),
        request.headers.get("x-quota-request-id", "") or "",
        request.headers.get("x-quota-attempt", "") or "",
    )
    if not admitted:
        return Response(content={"error": "not found"}, status_code=404)
    return Response(content={"admitted": True, "reason": "", "scope": "day", "reset_at": ""})


@post("/v1/usage", status_code=202)
async def usage(state: State, data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
    """Record a usage event, unless the controller refuses it."""
    stub = state.stub
    status, body = stub.record_usage(data)
    return Response(content=body, status_code=status)


async def provider_call(request: Request, data: JSONBody[Dict[str, Any]],
                        state: State) -> Response:
    """A call of a provider instance.

    The call is registered before the answer is produced: the lifecycle of
    the call is what a proof measures, and a call that was never registered
    cannot be told apart from a call that never happened.
    """
    stub = state.stub
    # The instance is the first segment of the path of the call: the double
    # serves one path per instance, and the path is the identity of the
    # instance the call reached.
    segments = request.url.path.split("/")
    instance = segments[1] if len(segments) > 2 else ""
    body = data
    identity = ""
    for name in IDENTITY_HEADERS:
        value = request.headers.get(name)
        if value:
            identity = value[:64]
            break
    call = {
        "instance": instance,
        "path": request.url.path,
        "model": body.get("model"),
        "stream": bool(body.get("stream")),
        # The credential of the call is compared and forgotten: the state
        # keeps the answer of the comparison and never the secret.
        "authorized": authorized_call(request.headers.get("Authorization", "") or "",
                                      expected_upstream_key(instance)),
        "request_id": identity,
        "quota_request_id": (request.headers.get("x-quota-request-id", "") or "")[:256],
        "quota_attempt": (request.headers.get("x-quota-attempt", "") or "")[:16],
        "header_names": sorted(name.lower() for name in request.headers.keys()),
        "fallbacks": body.get("fallbacks"),
        # The tool calls of the history of the request and the results of
        # the tools: the identity of a tool is metadata, and the content of
        # a message is never stored.
        "tool_call_ids": tool_call_ids(body),
        "tool_results": tool_results(body),
        "lifecycle": "registered",
        "stream_opened": False,
        "stream_open": False,
        "stream_finished": False,
        "stream_disconnected": False,
    }
    call = stub.register_call(call)
    behavior = stub.behavior_of(instance)

    if behavior["mode"] == "timeout":
        # A gateway that does not answer: the proof of a bounded wait has to
        # see the failure of the wait and not a hang.
        await anyio.sleep(behavior.get("delay") or timeout_delay())
    if behavior["status"]:
        stub.complete_call(call)
        return Response(content={"error": {"type": "stub_error", "message": "stub returned an error"}},
                        status_code=behavior["status"])

    if body.get("stream"):
        return Stream(content=_events(stub, call, body, behavior),
                      media_type="text/event-stream", status_code=200)

    stub.complete_call(call)
    if request.url.path.endswith("/responses"):
        # The Responses surface of the provider: the answer of the double is
        # the shape of the Responses API, so a gateway that speaks it can be
        # proved against it.
        return Response(content={
            "id": "resp_stub",
            "object": "response",
            "created_at": 1,
            "status": "completed",
            "model": body.get("model"),
            "output": [{"id": "msg_stub", "type": "message", "role": "assistant",
                        "status": "completed",
                        "content": [{"type": "output_text", "text": "pong"}]}],
            "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
        }, status_code=200)
    if body.get("tools"):
        # The tool call of the double: the identity of the tool and its
        # arguments are the payload a proof measures, so they are fixed and
        # they never carry a prompt.
        return Response(content={
            "id": "stub",
            "object": "chat.completion",
            "created": 1,
            "model": body.get("model"),
            "choices": [{"index": 0, "message": {"role": "assistant", "content": None,
                                                   "tool_calls": [{"id": "call_stub_1",
                                                                   "type": "function",
                                                                   "function": {"name": "read_file",
                                                                                "arguments": "{\"path\":\"a.txt\"}"}}]},
                         "finish_reason": "tool_calls"}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
        }, status_code=200)
    return Response(content={
        "id": "stub",
        "object": "chat.completion",
        "created": 1,
        "model": body.get("model"),
        "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"},
                     "finish_reason": "stop"}],
        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
    }, status_code=200)


async def _events(stub: StubState, call: Dict[str, Any], body: Dict[str, Any],
                  behavior: Dict[str, Any]) -> Any:
    """The events of a stream of a provider instance.

    The generator ends when the stream is over and is cancelled when the
    caller goes away: the cancellation is the disconnect the proofs
    measure, and it is recorded on the call of the request itself.
    """
    instance = call["instance"]
    limit = 3 if behavior["mode"] in ("stream_error", "partial") else 40
    held = behavior["mode"] == "hold"
    # The barrier of a held instance waits after the event the proof names:
    # a proof that stops the gateway in the middle of a stream holds it at
    # the moment it needs.
    hold_after = max(1, int(behavior.get("after", 1) or 1))
    token = stub.open_stream(call)
    completed = False
    truncated = behavior["mode"] in ("stream_error", "partial")
    try:
        for index in range(limit):
            payload = json.dumps({
                "id": "stub",
                "object": "chat.completion.chunk",
                "created": 1,
                "model": body.get("model"),
                "choices": [{"index": 0, "delta": {"content": "%d " % index},
                             "finish_reason": None}],
            })
            yield ("data: " + payload + "\n\n").encode()
            if held and index == hold_after - 1:
                # The barrier: the stream is open and cannot finish until
                # the proof releases it, so the proof can stop the gateway
                # while the stream is really in flight.
                stub.enter_barrier(token)
                try:
                    await stub.wait_for_release(instance)
                finally:
                    stub.leave_barrier(token)
            await anyio.sleep(stream_delay())
        if truncated:
            # The answer of the instance stops in the middle: the response
            # is cut, so the client sees a stream that began and did not
            # arrive whole.
            raise TruncatedStream()
        finish = json.dumps({
            "id": "stub",
            "object": "chat.completion.chunk",
            "created": 1,
            "model": body.get("model"),
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
        })
        yield ("data: " + finish + "\n\n").encode()
        usage = json.dumps({"id": "stub", "object": "chat.completion.chunk", "created": 1,
                            "model": body.get("model"), "choices": [],
                            "usage": {"prompt_tokens": 1, "completion_tokens": 1,
                                      "total_tokens": 2}})
        yield ("data: " + usage + "\n\n").encode()
        yield b"data: [DONE]\n\n"
        completed = True
    finally:
        if completed:
            stub.finish_stream(token, call, "completed")
        elif truncated:
            stub.finish_stream(token, call, "truncated")
        else:
            stub.finish_stream(token, call, "disconnected")


def create_app() -> Litestar:
    """The application of one run of the double.

    Every run gets its own state: the state of the double belongs to the
    instance of the application and is reached through the application
    state and the dependency of the routes.
    """
    handlers = [
            health,
            read_state,
            reset,
            release,
            control,
            read_decision,
            consume_decision,
            admit_decision,
            usage,
    ]
    # One route per upstream instance of the run: the double serves the
    # instances the proof names, and not a fixed pair of them.
    for name in instances():
        handlers.append(post("/%s/{path:path}" % name)(provider_call))
    return Litestar(
        route_handlers=handlers,
        state=State({"stub": StubState()}),
    )


def main() -> None:
    import uvicorn

    port = int(os.environ.get("STUB_PORT", "19090"))
    # The address of the double is the loopback of the host by default. A
    # double that runs in a container of a deployment is reached by the name
    # of the service, so it has to listen on every address of the container.
    host = os.environ.get("STUB_HOST", "127.0.0.1")
    uvicorn.run(create_app(), host=host, port=port, log_level="warning")


if __name__ == "__main__":
    main()
