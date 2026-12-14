#!/usr/bin/env python3
"""Controller + two-instance upstream double for the Bifrost #168 spike.

Each upstream instance has its own path (/a, /b) and its own recorded call
list. The controller returns instance-qualified deployment identities. Only
routing metadata and call counts are recorded; prompts and credentials are
never stored. The credential of a call is compared with the credential of the
run and forgotten: the state keeps the answer of the comparison.

The usage events are the events of the production ingestion: an event that
the Controller could not identify is refused and recorded nowhere, so a
double cannot accept an event that the Controller of the deployment would
reject.

The double is a Litestar application served by uvicorn, the same framework
the provider double of the end-to-end deployment uses
(deploy/e2e/stub_provider.py). The dependencies are declared in
deploy/bifrost-spike/requirements.txt.

The application is in two halves and no more:

  * the logic of the double: the decisions it knows and the state it keeps
    (StubState). The state has an owner - the class owns the data and the
    lock that guards it - and a life: it is created with the application
    and it ends with it;
  * the presentation layer: three controllers that read the request, hand
    the work to the state and answer.

The state is not a global variable: the state of the application owns the
instance and the dependency injection of the framework hands it to the
handlers. Two applications never share anything, so a test builds one and
gets a double of its own.

The contract of the double is the contract the proofs of the image rely on:
the paths, the methods, the statuses and the bodies of the answers do not
change because of the shape of the code behind them.
"""
import asyncio
import hmac
import json
import os
import threading
import time
from typing import Any, Dict, List, Optional, Tuple

import uvicorn
from litestar import Controller, Litestar, Request, Response, get, post
from litestar.datastructures import State
from litestar.di import NamedDependency, Provide
from litestar.params import FromPath, FromQuery, JSONBody
from litestar.response import Stream

# The wait of the timeout mode of an upstream instance. The mode has to
# answer like a provider that never answers, and the wait must not hold the
# event loop of the server: the other requests of the run go on while this
# one waits.
TIMEOUT_DELAY = 10.0

# The pause between two chunks of a streamed answer. The pause is what makes
# a caller able to walk away in the middle of an answer, so it is part of
# the behaviour of the double and not a detail of the test.
STREAM_DELAY = 0.05

# The instances of the upstream and their default behaviour.
INSTANCES = ("a", "b")
DEFAULT_BEHAVIOR = {"status": 0, "mode": "ok"}
SECOND_MODEL = "other-model:free"

# The credential the upstream double expects. The gateway of the run calls
# the upstream with this key, and the double compares the credential of a call
# with it: the state of the double holds the answer of the comparison and
# never the secret that answers it.
UPSTREAM_KEY = "stub-key"

# The fields of a usage event. The set is closed, like the report of the
# production ingestion (internal/server/usage.go): an unknown field is
# refused instead of ignored, so a report cannot slip a prompt or a
# conversation through an event.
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
    """The wait of the timeout mode, in seconds.

    The delay is read every time, so a test can shorten the wait of the
    mode without waiting for the whole of it.
    """
    try:
        return float(os.environ.get("STUB_TIMEOUT_DELAY", TIMEOUT_DELAY))
    except ValueError:
        return TIMEOUT_DELAY


def stream_delay() -> float:
    """The pause between two chunks of a streamed answer, in seconds.

    The pause is read every time, so a test can shorten it without
    waiting for the whole of the stream.
    """
    try:
        return float(os.environ.get("STUB_STREAM_DELAY", STREAM_DELAY))
    except ValueError:
        return STREAM_DELAY


def decision_for(decision_id: str, session_id: str) -> Tuple[int, Dict[str, Any]]:
    """The decision of a session, and the status of the answer.

    The decisions of the double are the ones the proofs use. A decision
    that is not known is a 404, and so is a decision that belongs to
    another session: the session is part of the identity of a decision.
    """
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
    if decision_id == "dec-a" and session_id == "sess-a":
        return 200, doc
    if decision_id == "dec-b" and session_id == "sess-b":
        doc["chosen_deployment"] = "stub-account-b/anything"
        return 200, doc
    if decision_id == "dec-real" and session_id == "sess-real":
        doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
        return 200, doc
    if decision_id == "dec-scope-provider" and session_id == "sess-scope-provider":
        doc["chosen_deployment"] = "commandcode-account-b/" + SECOND_MODEL
        return 200, doc
    if decision_id == "dec-scope-model" and session_id == "sess-scope-model":
        doc["chosen_deployment"] = "commandcode-account-a/" + SECOND_MODEL
        return 200, doc
    if decision_id == "dec-expired" and session_id == "sess-a":
        doc["observed_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - 1200))
        return 200, doc
    if decision_id == "dec-mismatch" and session_id == "sess-a":
        doc["decision_id"] = "dec-other"
        return 200, doc
    # A family of fresh decisions: every id of the family is a decision of
    # its own, so a concurrency proof can send many dispatches at once
    # without sharing one decision between them.
    if decision_id.startswith("dec-u") and session_id == "sess-" + decision_id[len("dec-"):]:
        doc["chosen_deployment"] = "stub-account-b/anything" if decision_id.startswith("dec-ub") else "stub-account-a/anything"
        return 200, doc
    # A family of fresh decisions that choose the managed provider of the
    # deployment: the proof of the recovery needs a request of the real
    # managed path, and every decision of the family is consumed once.
    if decision_id.startswith("dec-m") and session_id == "sess-" + decision_id[len("dec-"):]:
        doc["chosen_deployment"] = "commandcode-account-a/stealth/glyph-cluster:free"
        return 200, doc
    # The decision of an ambiguous consumption: the read of the decision
    # succeeds, the consumption fails in a way the gateway cannot interpret.
    if decision_id == "dec-ambiguous" and session_id == "sess-ambiguous":
        return 200, doc
    return 404, {"error": "not found"}


def usage_identity(body: Any) -> Tuple[Optional[str], Optional[int]]:
    """The identity of the attempt an event belongs to.

    The Controller of the deployment deduplicates on the request and the
    number of the attempt, so the double does the same: a delivery of the
    same attempt is the same observation, whatever the moment of the
    delivery is.

    An event that carries no usable identity has none: the answer is
    (None, None). Two events without an identity are not two deliveries of
    one attempt, so they are never deduplicated against each other - they
    are refused, because an event nobody can identify is not an
    observation of an attempt.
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


def token_problem(name: str, body: Dict[str, Any]) -> str:
    """Tell what is wrong with the count of a channel, or nothing.

    A count and the channel that produced it travel together: a count with
    no channel is an unsourced number, and a channel with no count names a
    number that was never observed. The rules are the ones of the production
    store (internal/store/types.go).
    """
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
        # A known channel without a count is dropped, not refused: it names
        # the channel of a number that was never observed.
        return ""
    if isinstance(count, bool) or not isinstance(count, int) or count < 0:
        return "the %s tokens must be a number that is not negative" % name
    return ""


def usage_event_problem(body: Any) -> str:
    """Tell what is wrong with a usage event, or nothing.

    The rules are the rules of the production ingestion: the body is a
    closed set of fields, the identity of the attempt is mandatory, and a
    report that breaks a rule is refused before anything is stored.

    The double does not copy the storage of the production: it checks the
    identity of the attempt and the shape of its body, which is what the
    proofs of the image need, and it refuses everything else.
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
        # The attempt numbers the attempt inside the request and the gateway
        # counts them from one (the first attempt is the attempt 1), so an
        # attempt below one is not an attempt of a request. The production
        # store accepts a zero for a reporter that counts from zero; the
        # double does not, because the reader of the events of the proofs
        # calls an attempt below one a damaged event.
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


def expected_upstream_key() -> str:
    """The credential the upstream double expects of a call.

    The credential is read from the environment of the run, so the proof and
    the double agree on it without the double keeping it in its state.
    """
    return os.environ.get("STUB_UPSTREAM_KEY", UPSTREAM_KEY)


def authorized_call(header: str, expected: str) -> bool:
    """Tell whether a call carries the expected credential.

    The comparison is in constant time and it answers a question: it does not
    keep the credential, not even a part of it.
    """
    if not expected or not header:
        return False
    prefix = "Bearer "
    if len(header) <= len(prefix) or header[:len(prefix)].lower() != prefix.lower():
        return False
    return hmac.compare_digest(header[len(prefix):].strip(), expected)


class StubState:
    """The state of the double: one owner, one lock, one life.

    The state is mutable and every handler of the application shares it,
    so it has an owner: this class owns the data and the lock that guards
    it. The lock is held for the short operations only - a record, a
    decision, a counter - so the event loop of the server is never held
    by the state.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._calls: List[Dict[str, Any]] = []
        self._controller: List[Dict[str, Any]] = []
        self._consumes: List[Dict[str, Any]] = []
        self._admits: List[Dict[str, Any]] = []
        self._consumed: Dict[str, Any] = {}
        self._disconnects = 0
        self._complete = 0
        self._usage: List[Dict[str, Any]] = []
        self._usage_conflicts = 0
        self._usage_duplicates = 0
        self._usage_status = 0
        self._behavior: Dict[str, Dict[str, Any]] = {name: dict(DEFAULT_BEHAVIOR) for name in INSTANCES}

    # The state as the proofs read it: one document with the same keys
    # every time, so a proof reads it without guessing what is in it.
    def snapshot(self) -> Dict[str, Any]:
        with self._lock:
            return {
                "calls": [dict(call) for call in self._calls],
                "controller": [dict(entry) for entry in self._controller],
                "consumes": [dict(entry) for entry in self._consumes],
                "admits": [dict(entry) for entry in self._admits],
                "consumed": dict(self._consumed),
                "disconnects": self._disconnects,
                "complete": self._complete,
                "usage": [dict(event) for event in self._usage],
                "usage_conflicts": self._usage_conflicts,
                "usage_duplicates": self._usage_duplicates,
                "usage_status": self._usage_status,
                "behavior": {name: dict(value) for name, value in self._behavior.items()},
            }

    def reset(self) -> None:
        """Forget everything the double holds.

        The reset is the state a proof starts from: the calls, the
        decisions, the consumptions and the events are gone, and the
        behaviour of the instances is the default one again.
        """
        with self._lock:
            self._calls.clear()
            self._controller.clear()
            self._consumes.clear()
            self._admits.clear()
            self._consumed.clear()
            self._disconnects = 0
            self._complete = 0
            self._usage.clear()
            self._usage_conflicts = 0
            self._usage_duplicates = 0
            self._usage_status = 0
            self._behavior = {name: dict(DEFAULT_BEHAVIOR) for name in INSTANCES}

    def record_read(self, decision_id: str, session_id: Any) -> None:
        """Record a read of a decision."""
        with self._lock:
            self._controller.append({"id": decision_id, "session": session_id})

    def record_call(self, instance: str, path: str, body: Dict[str, Any], authorized: bool) -> None:
        """Record a call of an upstream instance.

        Only the routing metadata of the call is recorded: the instance,
        the path, the model, whether the answer is a stream, whether the call
        carried the expected credential and the fallbacks. A credential and a
        prompt are never recorded.
        """
        with self._lock:
            self._calls.append({
                "instance": instance,
                "path": path,
                "model": body.get("model"),
                "stream": bool(body.get("stream")),
                "authorized": bool(authorized),
                "fallbacks": body.get("fallbacks"),
            })

    def record_admit(self, decision_id: str, session_id: Any, attempt_id: Any) -> None:
        with self._lock:
            self._admits.append({
                "id": decision_id,
                "session": session_id,
                "attempt": attempt_id,
            })

    def consume(self, decision_id: str, session_id: Any) -> Tuple[int, Dict[str, Any]]:
        """Consume a decision, exactly once.

        The consumption is atomic: the first caller of a decision wins it,
        the others are refused with the conflict answer. The answer of the
        winner carries the authoritative deployment.
        """
        status, doc = decision_for(decision_id, session_id)
        if status != 200 or doc.get("session_id") != session_id:
            with self._lock:
                self._consumes.append({"id": decision_id, "session": session_id, "status": 404})
            return 404, {"error": "not found"}
        if decision_id == "dec-ambiguous":
            # The Controller failed after it may have written the consumption.
            with self._lock:
                self._consumes.append({"id": decision_id, "session": session_id, "status": 500})
            return 500, {"error": "the controller failed"}
        with self._lock:
            if self._consumed.get(decision_id):
                self._consumes.append({"id": decision_id, "session": session_id, "status": 409})
                return 409, {"error": "decision already consumed"}
            self._consumed[decision_id] = session_id
            self._consumes.append({"id": decision_id, "session": session_id, "status": 200})
        provider_name = doc["chosen_deployment"].split("/", 1)[0]
        return 200, {
            "decision_id": decision_id,
            "session_id": session_id,
            "consumed": True,
            "selected_alias": provider_name,
            "selected_provider": provider_name,
            "selected_deployment": doc["chosen_deployment"],
        }

    def record_usage(self, body: Any) -> Tuple[int, Dict[str, Any]]:
        """Record a usage event, once per attempt of a request.

        The double keeps the contract of the Controller of the deployment:
        the identity of an attempt is the request and the number of the
        attempt, and a repeated delivery of that identity is not a second
        observation. A repeated delivery of the same identity with a
        different content is a conflict and not a retry, and it is refused.

        The proof of the crash matrix redelivers the events of the spool,
        and a double that counts every delivery would hide a double
        accounting.
        """
        problem = usage_event_problem(body)
        if problem:
            # The event is not an event: the production ingestion refuses the
            # report before it stores anything, so the double stores nothing
            # either and keeps no observation of it.
            return 400, {"error": problem}
        with self._lock:
            usage_status = self._usage_status
            if not usage_status:
                identity = usage_identity(body)
                for known in self._usage:
                    if usage_identity(known) != identity:
                        continue
                    if known == body:
                        # The same event, delivered again: one observation.
                        self._usage_duplicates += 1
                        return 202, {"ok": True, "duplicate": True}
                    # The same identity, another content: a conflict.
                    self._usage_conflicts += 1
                    return 409, {"error": "usage event id already reported with different content"}
                self._usage.append(dict(body))
        # A refusal of the Controller does not record the event: the gateway
        # has to keep it and deliver it again later.
        return usage_status or 202, {"ok": True}

    def behavior_of(self, instance: str) -> Dict[str, Any]:
        """The behaviour of an upstream instance."""
        with self._lock:
            return dict(self._behavior.get(instance, DEFAULT_BEHAVIOR))

    def set_behavior(self, instance: str, status: int, mode: str) -> Dict[str, Any]:
        """Set the behaviour of an upstream instance and answer all of them."""
        with self._lock:
            self._behavior[instance] = {"status": status, "mode": mode}
            return {name: dict(value) for name, value in self._behavior.items()}

    def set_usage_status(self, status: int) -> int:
        """Set the status the Controller refuses the usage events with."""
        with self._lock:
            self._usage_status = status
            return self._usage_status

    def record_disconnect(self) -> None:
        """Record that a caller walked away in the middle of an answer."""
        with self._lock:
            self._disconnects += 1

    def record_complete(self) -> None:
        """Record an answer that arrived whole."""
        with self._lock:
            self._complete += 1


def provide_stub(state: State) -> StubState:
    """The state of the double, out of the state of the application.

    The dependency is the way the handlers get the state: the application
    owns the instance and the framework hands it to every handler that
    asks for it.
    """
    return state["stub"]


def sse_chunk(model: Any, content: str, finish_reason: Optional[str] = None) -> bytes:
    """One chunk of an OpenAI-shaped stream."""
    chunk = {
        "id": "stub",
        "object": "chat.completion.chunk",
        "created": 1,
        "model": model,
        "choices": [{"index": 0, "delta": {"content": content}, "finish_reason": finish_reason}],
    }
    return b"data: " + json.dumps(chunk).encode() + b"\n\n"


class TruncatedStream(Exception):
    """The stream of the upstream stops in the middle of the answer."""


def stream_response(model: Any, limit: int, truncated: bool, stub: StubState) -> Stream:
    """A streamed answer of the upstream instance."""

    delay = stream_delay()

    async def whole():
        try:
            for index in range(limit):
                yield sse_chunk(model, "%d " % index)
                await asyncio.sleep(delay)
            if truncated:
                # The answer of the upstream stops in the middle: the
                # response is aborted, so the client sees a stream that
                # began and did not arrive whole.
                raise TruncatedStream()
            yield sse_chunk(model, "", "stop")
            yield b"data: [DONE]\n\n"
        except (asyncio.CancelledError, BrokenPipeError, ConnectionResetError):
            # The caller walked away in the middle of the answer.
            stub.record_disconnect()
            raise
        stub.record_complete()

    return Stream(whole(), status_code=200, media_type="text/event-stream",
                  headers={"Cache-Control": "no-cache"})


class ControllerApi(Controller):
    """The API of the Controller of the deployment.

    The endpoints of the Controller answer for the decisions of a session
    and for the usage events of the attempts. The handlers read the
    request, hand the work to the state and answer: the logic of the
    double is not in the presentation layer.
    """

    dependencies = {"stub": Provide(provide_stub, sync_to_thread=False)}

    @get("/state", status_code=200)
    async def state(self, stub: NamedDependency[StubState]) -> Response:
        """The whole state of the double, read by the proofs."""
        return Response(stub.snapshot(), status_code=200)

    @get("/v1/alias/decisions/{decision_id:str}", status_code=200)
    async def read_decision(self, decision_id: FromPath[str], stub: NamedDependency[StubState],
                            session_id: FromQuery[str] = "") -> Response:
        """The decision of a session."""
        stub.record_read(decision_id, session_id)
        status, doc = decision_for(decision_id, session_id)
        return Response(doc, status_code=status)

    @post("/v1/alias/decisions/{decision_id:str}/consume", status_code=200)
    async def consume_decision(self, decision_id: FromPath[str], stub: NamedDependency[StubState],
                               data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """Consume the decision of a session, exactly once."""
        session_id = data.get("session_id", "") if data else ""
        status, doc = stub.consume(decision_id, session_id)
        return Response(doc, status_code=status)

    @post("/v1/alias/decisions/{decision_id:str}/admit", status_code=200)
    async def admit_decision(self, decision_id: FromPath[str], stub: NamedDependency[StubState],
                             data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """Charge the attempt of a decision against the daily budget.

        The daily request budget of the account is charged before the
        dispatch. The double admits every attempt of a decision it knows
        and refuses the attempts of an unknown decision.
        """
        body = data if data is not None else {}
        session_id = body.get("session_id", "")
        status, _doc = decision_for(decision_id, session_id)
        if status != 200:
            return Response({"error": "not found"}, status_code=status)
        stub.record_admit(decision_id, session_id, body.get("attempt_id", ""))
        return Response({"admitted": True, "reason": "", "scope": "day", "reset_at": ""}, status_code=200)

    @post("/v1/usage", status_code=202)
    async def usage(self, stub: NamedDependency[StubState],
                    data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """Record a usage event, once per attempt of a request."""
        status, doc = stub.record_usage(data)
        return Response(doc, status_code=status)


class ControlApi(Controller):
    """The endpoints that tell the double what to do next.

    The proofs write the behaviour of the instances and the status of the
    Controller with them, and they reset the double between the cases.
    """

    dependencies = {"stub": Provide(provide_stub, sync_to_thread=False)}

    @post("/reset", status_code=200)
    async def reset(self, stub: NamedDependency[StubState]) -> Response:
        """Forget everything the double holds."""
        stub.reset()
        return Response({"ok": True}, status_code=200)

    @post("/control", status_code=200)
    async def control(self, stub: NamedDependency[StubState],
                      data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """Set the behaviour of an instance or the status of the Controller."""
        body = data or {}
        if "usage_status" in body:
            try:
                answer = stub.set_usage_status(int(body.get("usage_status") or 0))
            except (TypeError, ValueError):
                return Response({"error": "usage_status must be a number"}, status_code=400)
            return Response({"ok": True, "usage_status": answer}, status_code=200)
        instance = body.get("instance")
        if instance not in INSTANCES:
            return Response({"error": "instance must be a or b"}, status_code=400)
        try:
            status = int(body.get("status", 0))
        except (TypeError, ValueError):
            return Response({"error": "status must be a number"}, status_code=400)
        behavior = stub.set_behavior(instance, status, body.get("mode", "ok"))
        return Response({"ok": True, "behavior": behavior}, status_code=200)


class UpstreamApi(Controller):
    """The two instances of the upstream.

    Each instance has its own path, its own behaviour and its own recorded
    calls: the proofs read the calls of one instance and of the other and
    tell them apart.
    """

    dependencies = {"stub": Provide(provide_stub, sync_to_thread=False)}

    @post("/a/{path:path}", status_code=200)
    async def instance_a(self, request: Request, stub: NamedDependency[StubState],
                         data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """The answer of the first instance of the upstream."""
        return await self.answer(stub, "a", request, data if data is not None else {})

    @post("/b/{path:path}", status_code=200)
    async def instance_b(self, request: Request, stub: NamedDependency[StubState],
                         data: JSONBody[Optional[Dict[str, Any]]] = None) -> Response:
        """The answer of the second instance of the upstream."""
        return await self.answer(stub, "b", request, data if data is not None else {})

    async def answer(self, stub: StubState, instance: str, request: Request,
                     body: Dict[str, Any]) -> Response:
        """The answer of an upstream instance of the double."""
        behavior = stub.behavior_of(instance)
        # The credential of the call is compared and forgotten: the state
        # keeps the answer of the comparison, not the secret.
        authorized = authorized_call(request.headers.get("Authorization", ""),
                                      expected_upstream_key())
        stub.record_call(instance, request.url.path, body, authorized)
        if behavior["mode"] == "timeout":
            # The provider never answers. The wait is an await and not a
            # sleep: the other requests of the run go on while this one
            # waits, and the answer of this one is as late as it was.
            await asyncio.sleep(timeout_delay())
        if behavior["status"]:
            return Response({"error": {"type": "stub_error", "message": "stub returned an error"}},
                            status_code=behavior["status"])
        if body.get("stream"):
            limit = 3 if behavior["mode"] in ("stream_error", "partial") else 40
            return stream_response(body.get("model"), limit,
                                   behavior["mode"] in ("stream_error", "partial"), stub)
        return Response({
            "id": "stub",
            "object": "chat.completion",
            "created": 1,
            "model": body.get("model"),
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"},
                          "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
        }, status_code=200)


def create_app(state: Optional[StubState] = None) -> Litestar:
    """The application of the double.

    The application owns the state of the double: the instance is in the
    state of the application and the handlers get it through the
    dependency injection of the framework. A test that builds an
    application gets a double of its own.
    """
    return Litestar(
        route_handlers=[ControllerApi, ControlApi, UpstreamApi],
        state=State({"stub": state if state is not None else StubState()}),
    )


app = create_app()


def main() -> None:
    port = int(os.environ.get("STUB_PORT", "19090"))
    # The access log is off: it writes the path of the request back, and the
    # path is untrusted input.
    uvicorn.run(app, host="127.0.0.1", port=port, access_log=False, log_config=None)


if __name__ == "__main__":
    main()
