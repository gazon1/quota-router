"""LiteLLM callback shim: one usage report per attempt (issue #69).

The proxy loads this file as a custom callback - ``litellm_settings.callbacks``
in the LiteLLM config names ``custom_callbacks.quota_router_usage`` - and calls
it when an attempt reaches a terminal state. Every call produces one report for
the controller's ``POST /v1/usage`` route, or none at all.

Four rules shape the whole file:

* **One attempt, one report.** The report is built from the terminal event, so
  a request that ends in a success, a failure or a cancellation produces one
  row. The identity is the caller's: the request id and the attempt number
  come from the request metadata (see docs/request-usage.md). Without a request
  id there is no report: an invented id would create a second row for an
  attempt somebody else already reported. The attempt number is 1-based: a
  request that names none - or names 0 - is its first attempt, and a number
  that cannot be an attempt - a negative one, a fraction, one too large for
  the controller to decode - is refused and logged rather than shipped.
* **Nothing is guessed.** A count is reported only when the response carried a
  usage object, and a count that was never observed stays missing - it is
  never stored as zero. The field names come from LiteLLM's
  ``StandardLoggingPayload``, measured against the pinned image
  ``v1.110.0`` rather than copied from the current docs.
* **Nothing is sent but the report.** The prompt, the messages and the
  response are never read, and the requester headers are never forwarded.
  An optional field the controller would refuse - a task class outside its
  vocabulary, an identifier too long for its column - is left out instead of
  taking the whole report down with it.
* **A broken stream is told from a failed one by the attempt's timing.** A
  stream that delivered a chunk before it broke is a partial stream, whether
  or not the attempt carries token counts: the counts say how much arrived,
  the timing says whether anything arrived at all. A broken stream whose
  error names no class of its own is a network failure - the answer was cut
  off.

The report leaves the request path: it is posted by a background task, so a
controller that is down, slow or busy delays nothing and breaks nothing. A
report the controller refuses is logged - the status only, never the report
itself and never the token.

One rule is an opt-in of its own (issue #123). A client that reports the
attempt itself says so in a request header (``x-quota-router-self-reported``),
and the shim stays silent for it: a row of the proxy's own would put the same
attempt on record twice. The header carries a credential, not a flag: the shim
believes it only when the header names the secret the deployment configured in
``QUOTA_ROUTER_SELF_REPORTED_SECRET``, so a client that may reach the proxy
cannot silence the proxy's accounting by setting a header. A client that names
nothing - MCode, for one - would
be missing from the accounting altogether, so a deployment can open a second
channel: the **proxy-origin** channel. It is closed by default and opened by
naming the aliases the proxy serves and the provider each one belongs to
(``QUOTA_ROUTER_PROXY_ORIGIN=fast=minimax``). A request that arrives without
metadata is then reported under an identity derived from the proxy's own call
id, with attempt 1 and no decision id: the proxy cannot know which decision
routed the request, and it never says that it does. The opt-in is either
wholly valid or refused: a repeated alias or a malformed entry leaves the
channel closed, because a row about a provider nobody can name would be a
guess, and half a channel is not a closed one.

A client that does know - a launcher that asked the controller for a route -
may say so in a request header (``x-quota-router-decision-id``). The shim
relays that claim and does not check it, and never invents one: the proxy
origin row keeps its own identity and one row per request either way (issue
#122).
"""
import asyncio
import hmac
import http.client
import json
import logging
import os
import re
import time
import urllib.parse

from litellm.integrations.custom_logger import CustomLogger

log = logging.getLogger("quota_router.usage_callback")

# The controller's usage route. The default names the controller service of the
# shipped compose deployment; an operator with another address sets it.
USAGE_URL = os.environ.get("QUOTA_ROUTER_USAGE_URL", "http://quota-controller:8080/v1/usage")
# The controller's bearer token. Without it the controller refuses every
# report, so there is no point in sending one.
TOKEN = os.environ.get("QUOTA_ROUTER_AUTH__TOKEN", "")
# The channel this reporter reports under (docs/request-usage.md).
SOURCE = "litellm.callback"
# The channel of a request the proxy served without metadata of its own
# (issue #123). A separate channel, so a deployment can tell the rows the
# proxy reported from the rows an agent reported.
SOURCE_PROXY = "litellm.proxy"
# The opt-in of the proxy-origin channel. It is closed while this is empty.
# A deployment opens it by naming the aliases its proxy serves and the
# provider each one belongs to, as "alias=provider" pairs. The names are the
# catalogue's own, so a proxy-origin row says the provider a routed row of
# the same model would say.
PROXY_ORIGIN = os.environ.get("QUOTA_ROUTER_PROXY_ORIGIN", "")
# The header a client sets when it reports the attempt itself. The proxy then
# keeps silent for that request: the client's row and a proxy-origin row would
# be two rows for one attempt.
SELF_REPORTED_HEADER = "x-quota-router-self-reported"
# The credential the header has to carry for the proxy to believe it. A header
# alone is not a trust boundary: every client that can reach the proxy may set
# any header it likes, so the header names a secret only the deployment's own
# clients know. A request that names nothing else is accounted like any other
# one. The deployment leaves this empty when no client of its own reports its
# attempts.
SELF_REPORTED_SECRET = os.environ.get("QUOTA_ROUTER_SELF_REPORTED_SECRET", "")
# A report must not hold a request hostage: the controller is local, and a
# slow one must not turn into a slow proxy. The bound covers the whole
# request - the connection, the answer and every piece of the body - not one
# blocking operation: a server that dribbles its answer out faster than the
# bound would keep a worker of the proxy busy for as long as it likes.
TIMEOUT_SECONDS = 5.0
# The answer of the usage route is small: a status and nothing else. The limit
# is there to keep a server that streams forever from filling the memory of
# the proxy, not to carry a large document.
MAX_RESPONSE_BYTES = 64 * 1024
# How much of the answer is read at a time, so the deadline is checked
# between the pieces and a piece may not be a whole document.
CHUNK_BYTES = 16 * 1024

# How many usage reports may wait for the controller at the same time.
#
# The reports are posted in the background, so a controller that stops
# answering would pile them up: the queue would grow with the traffic and the
# proxy would hold every report in memory. There is no durable outbox here -
# a report that is not posted is lost - so the limit is what keeps the memory
# bounded. A report above the limit is dropped and logged, and the inference
# it describes is served anyway: the accounting is not worth the proxy.
DEFAULT_MAX_PENDING_REPORTS = 64
# The largest limit a deployment may name: a queue of ten thousand reports is
# already more than the proxy should hold, and a number that large is a
# mistake rather than a decision.
MAX_PENDING_REPORTS_CEILING = 10000


def _pending_limit(value):
    """The limit of the pending reports, or None when the value is not one.

    A value that is not a whole number of reports is not turned into one: a
    deployment that named "many" does not get a queue of many reports, and a
    deployment that named 0 does not get a channel that reports nothing. The
    caller says what went wrong and uses the default.
    """
    try:
        number = int(value)
    except (TypeError, ValueError):
        return None
    if number < 1 or number > MAX_PENDING_REPORTS_CEILING:
        return None
    return number


_pending_limit_value = _pending_limit(
    os.environ.get("QUOTA_ROUTER_MAX_PENDING_REPORTS", str(DEFAULT_MAX_PENDING_REPORTS))
)
if _pending_limit_value is None:
    # The value is refused, and the deployment is told so: a limit that was
    # meant to hold the memory of the proxy and does not is worth a word. The
    # default is used, so the queue stays bounded either way.
    log.error(
        "QUOTA_ROUTER_MAX_PENDING_REPORTS is not a number between 1 and %d, "
        "so the reports wait for the controller in a queue of %d",
        MAX_PENDING_REPORTS_CEILING,
        DEFAULT_MAX_PENDING_REPORTS,
    )
    _pending_limit_value = DEFAULT_MAX_PENDING_REPORTS
MAX_PENDING_REPORTS = _pending_limit_value

# The bounded vocabulary the controller accepts (internal/store/types.go).
OUTCOME_SUCCESS = "SUCCESS"
OUTCOME_FAILED_BEFORE_FIRST_TOKEN = "FAILED_BEFORE_FIRST_TOKEN"
OUTCOME_PARTIAL_STREAM = "PARTIAL_STREAM"
OUTCOME_CANCELLED = "CANCELLED"

STATE_NOT_STREAMED = "not_streamed"
STATE_COMPLETE = "complete"
STATE_INTERRUPTED = "interrupted"

# Which channel produced a count. The upstream response's usage object is the
# provider's own accounting; a streamed response's counts are the proxy's,
# because the pinned release cannot say whether the provider sent them or the
# proxy counted them itself.
PROVENANCE_PROVIDER = "provider_reported"
PROVENANCE_PROXY = "proxy_reported"
# The row-level fallback, for the row as a whole: "reported" only when the
# response carried a usage object, "estimated" when the counts are the
# proxy's own accounting.
PROVENANCE_REPORTED = "reported"
PROVENANCE_ESTIMATED = "estimated"

# The task classes the controller knows (internal/routing/request.go). A task
# class outside this vocabulary is refused whole.
TASK_CLASSES = ("routine", "coding", "reasoning")
# The bound the controller puts on an identifier column
# (internal/store/types.go). An identifier above it is refused whole.
MAX_KEY_BYTES = 256
# The range of the integers the controller decodes a report into (Go's int and
# int64, 64 bits wide on the platforms the deployment runs on). A number above
# it overflows the decode and takes the whole report down with it.
MAX_INT64 = 2**63 - 1


def _text(value):
    """A trimmed string, or "" for anything that is not a string."""
    return value.strip() if isinstance(value, str) else ""


def _number(value):
    """A whole number the controller can decode, or None for anything else.

    A fraction is not a count, and a negative number is not one a reporter may
    send: the controller refuses a negative count, so it is dropped here
    instead of taking the whole report down with it. A number above the
    controller's integer range overflows its decode and takes the whole report
    down with it, so it is dropped here as well.
    """
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        number = value
    elif isinstance(value, float):
        if not value.is_integer():
            return None
        number = int(value)
    elif isinstance(value, str) and value.strip().isdigit():
        number = int(value.strip())
    else:
        return None
    if number < 0 or number > MAX_INT64:
        return None
    return number


def _safe(value):
    """A value fit for a log line: no control characters, and short.

    The request id comes from the caller, so it is untrusted input: it must
    not be able to write lines of its own into the proxy's log.
    """
    return "".join(ch for ch in str(value) if ch.isprintable())[:64]


def _fits_key(value):
    """Whether an identifier fits the controller's identifier column."""
    return len(value.encode("utf-8")) <= MAX_KEY_BYTES


def _attempt(requester):
    """The attempt number of the request, or None when it names no valid one.

    The contract is 1-based: the first attempt of a request is 1. A request
    that names no attempt is its first attempt, and so is one that names 0 -
    that is what the route means by 0. A number that cannot be an attempt at
    all (a negative one, a fraction, something that is not a number, a number
    too large for the controller to decode) is a mistake of the caller: the
    controller refuses the whole report for it, so the report is dropped and
    the mistake is logged rather than shipped.
    """
    raw = requester.get("attempt")
    if raw is None:
        return 1
    value = _number(raw)
    if value is None:
        return None
    return value if value >= 1 else 1


def _requester_metadata(payload):
    """The metadata the caller sent with the request.

    LiteLLM puts the request body's "metadata" object here, next to the
    request headers. Only the keys this shim reads are used; the headers are
    never forwarded.
    """
    metadata = payload.get("metadata")
    if not isinstance(metadata, dict):
        return {}
    requester = metadata.get("requester_metadata")
    return requester if isinstance(requester, dict) else {}


def _error_information(payload):
    """The failure information of the event, or an empty object."""
    info = payload.get("error_information")
    return info if isinstance(info, dict) else {}


def _cancelled(payload, info):
    """Whether the caller walked away from the attempt.

    A cancelled request reaches the proxy as a success event with the
    disconnect recorded in it, so the error information is what tells it apart
    from an attempt that completed.
    """
    if _text(info.get("error_code")) == "499":
        return True
    if "ClientDisconnected" in _text(info.get("error_class")):
        return True
    metadata = payload.get("metadata")
    if isinstance(metadata, dict) and metadata.get("client_disconnected") is True:
        return True
    return False


def _error_class(info):
    """The normalized reason an attempt failed.

    A class is what an operator aggregates on, so the provider's own message
    is never read - only the status code and the error's own name.
    """
    code = _text(info.get("error_code"))
    name = _text(info.get("error_class"))
    if code == "429" or "RateLimit" in name:
        return "rate_limited"
    if code in ("401", "403") or "Auth" in name:
        return "auth"
    if code in ("400", "422") or "BadRequest" in name or "InvalidRequest" in name:
        return "invalid_request"
    if code in ("408", "504") or "Timeout" in name:
        return "timeout"
    if code.isdigit() and int(code) >= 500:
        return "provider_error"
    if "InternalServer" in name or "ServiceUnavailable" in name:
        return "provider_error"
    if "Protocol" in name or "Connection" in name or "Network" in name:
        return "network"
    if "ReadError" in name:
        # The proxy names a transport failure that happened while it read the
        # answer this way, with no status code of its own.
        return "network"
    return "unknown"


def _provider(payload, requester):
    """The provider that served the attempt.

    The catalogue's provider names live in the controller, not in the proxy, so
    the caller names the provider in the request metadata. Without one the
    served model name is used: "minimax/MiniMax-M2.7" names the provider
    "minimax", while a routing alias ("fast") names none.
    """
    named = _text(requester.get("provider"))
    if named:
        return named
    group = _text(payload.get("model_group"))
    if "/" in group:
        return group.split("/", 1)[0]
    return "unknown"


def _model(payload):
    """The model the proxy served: the name the caller asked for."""
    group = _text(payload.get("model_group"))
    if group:
        return group
    return _text(payload.get("model"))


# The name of an alias or a provider: the catalogue's own characters, so a
# name in the opt-in is a name and nothing else. The pattern is matched
# whole: an anchored match would accept a trailing newline, because "$" may
# match before the last character of the string.
PROXY_ORIGIN_NAME = re.compile(r"[A-Za-z0-9._/-]{1,128}")

# The parsed opt-in, cached by the value it was parsed from: the value is read
# from the environment when the module is loaded, so a deployment that changes
# it needs a restart of the proxy to be seen by the next request.
_PROXY_ORIGIN_CACHE = (None, None)


def _parse_proxy_origin(value):
    """The alias -> provider pairs of the opt-in, or an error.

    The mapping is either wholly valid or refused. A repeated alias, an empty
    alias or provider and an entry that is not an alias=provider pair all make
    the whole opt-in unusable: keeping the first provider of a repeated alias
    would report the usage of one provider under the name of another, and
    skipping a malformed entry would read as an alias nobody named.
    """
    pairs = {}
    if not value.strip():
        return pairs, None
    for entry in value.split(","):
        entry = entry.strip()
        if not entry:
            return {}, "an entry is empty"
        alias, separator, provider = entry.partition("=")
        if not separator:
            return {}, "the entry %r is not an alias=provider pair" % (entry,)
        # Only spaces and tabs are trimmed around a name: a newline is a
        # character of the name, and a name that holds one is not a name.
        alias = alias.strip(" \t")
        provider = provider.strip(" \t")
        if not alias or not provider:
            return {}, "the entry %r names no alias or no provider" % (entry,)
        if not PROXY_ORIGIN_NAME.fullmatch(alias) or not PROXY_ORIGIN_NAME.fullmatch(provider):
            return {}, "the entry %r holds a name that is not an alias or a provider" % (entry,)
        if alias in pairs:
            return {}, "the alias %s is named twice" % (alias,)
        pairs[alias] = provider
    return pairs, None


def _proxy_origin():
    """The alias -> provider pairs the deployment opted in with, and their state.

    The state is whether the opt-in is usable at all. A refused opt-in leaves
    the mapping empty **and** the channel closed: a deployment that named a
    broken mapping gets no proxy-origin row at all, not even for a model that
    names its own provider. Half a channel is not a closed one - the operator
    was told that the mapping is either wholly valid or refused, and a model id
    that happens to carry a provider would otherwise keep the channel open
    behind the operator's back.
    """
    global _PROXY_ORIGIN_CACHE
    value = PROXY_ORIGIN
    cached_value, cached_state = _PROXY_ORIGIN_CACHE
    if cached_value == value:
        return cached_state
    pairs, error = _parse_proxy_origin(value)
    if error:
        log.error("the proxy-origin opt-in is refused, so no row is attributed: %s", error)
        state = ({}, False)
    else:
        state = (pairs, True)
    _PROXY_ORIGIN_CACHE = (value, state)
    return state


def _header(headers, name):
    """The value of a header, whatever its spelling.

    Header names are case-insensitive, and the client spells them as it
    likes, so the lookup is too.
    """
    if not isinstance(headers, dict):
        return ""
    for key, value in headers.items():
        if isinstance(key, str) and key.lower() == name and isinstance(value, str):
            return value.strip()
    return ""


def _self_reported(payload, requester):
    """Whether a trusted caller says it reports the attempt itself.

    A caller that reports its own attempt must say so, or the proxy-origin
    channel would put the same attempt on record twice: the caller's row and
    the proxy's row are two rows for one attempt.

    The header is the marker, and the credential in it is the proof. The proxy
    trusts a request only when the header names the secret the deployment
    configured: any client that can reach the proxy may set the header, so the
    header name alone decides nothing. A deployment that configured no secret
    trusts nobody, and every request it serves is accounted.

    A request id the client put in a header is not a promise to report the
    attempt - a client may name its request and report nothing - so it does not
    silence the proxy: such a request would be missing from the accounting
    altogether.
    """
    if not SELF_REPORTED_SECRET:
        return False
    metadata = payload.get("metadata")
    for headers in (requester.get("headers"), metadata.get("headers") if isinstance(metadata, dict) else None):
        value = _header(headers, SELF_REPORTED_HEADER)
        if value and hmac.compare_digest(value.encode("utf-8"), SELF_REPORTED_SECRET.encode("utf-8")):
            return True
    return False


def _client_decision_id(payload, requester):
    """The decision id the client put in its own headers, if any.

    A client that knows which decision routed its request can say so in a
    header, the way the agent channel says it in the request metadata. The
    proxy relays the claim and does not check it: it is the client's own
    statement, and the controller stores it as one. A proxy-origin row is
    uncorrelated otherwise, so this is the only way a request that carries no
    metadata can be tied to the decision that routed it (issue #122).
    """
    metadata = payload.get("metadata")
    for headers in (requester.get("headers"), metadata.get("headers") if isinstance(metadata, dict) else None):
        value = _header(headers, "x-quota-router-decision-id")
        if value:
            return value
    return ""


def _proxy_identity(payload, requester, call_id):
    """The identity of a request the proxy served without metadata, or None.

    The identity is the proxy's own call id, which is stable for the call
    and unique across calls, so a repeated callback for the same call is the
    same report and the store absorbs it. The request id is prefixed, so a
    proxy-origin row can never be mistaken for a row an agent reported.

    None means the request is not the proxy's to report: the channel is
    closed, the caller reports the attempt itself, or the payload carries no
    call id to name the request by.
    """
    if not PROXY_ORIGIN.strip():
        return None
    # A refused opt-in closes the channel, not only the mapping: a model id
    # that carries a provider must not keep the channel open behind the
    # operator's back.
    _pairs, valid = _proxy_origin()
    if not valid:
        return None
    if _self_reported(payload, requester):
        return None
    call_id = _text(call_id)
    if not call_id:
        return None
    return "proxy-" + call_id


def _proxy_provider(payload):
    """The provider of a proxy-origin request, or None when it is unknown.

    A bare alias ("fast") names no provider, so the deployment has to name
    it. A model id that carries one ("minimax/MiniMax-M2.7") names its own.
    Nothing is guessed: a request whose provider cannot be named is not
    reported at all.

    The name is the one the request was routed under: the model group if the
    proxy set one, and the model otherwise. The callback can read the model
    when the group is missing, so the provider has to be read from the same
    place - otherwise the request of a model that names its own provider
    would be dropped for a reason that does not hold.

    The prefix of a name is only read when the opt-in is usable: a refused
    opt-in closes the channel, and the channel is closed before any name is
    read.
    """
    name = _text(payload.get("model_group"))
    if not name:
        name = _text(payload.get("model"))
    if not name:
        return None
    pairs, valid = _proxy_origin()
    if not valid:
        return None
    mapped = pairs.get(name)
    if mapped:
        return mapped
    if "/" in name:
        return name.split("/", 1)[0]
    return None


def _counts(payload):
    """The counts of the response's usage object, or None when there is none.

    A response without a usage object reaches the callback as a usage object
    full of zeros (measured on the pinned image), so a zero count is no
    evidence of a usage object: the count stays missing, it is never stored as
    zero.
    """
    prompt = _number(payload.get("prompt_tokens"))
    completion = _number(payload.get("completion_tokens"))
    prompt = prompt if prompt else None
    completion = completion if completion else None
    if prompt is None and completion is None:
        return None
    return prompt, completion


def _first_token_measured(payload):
    """Whether the attempt measured a first token of its own.

    The pinned release measures the time of the first token
    (``completionStartTime``). It differs from the end of the attempt exactly
    when a chunk was delivered before the attempt ended - the rule LiteLLM's
    own proxy uses to tell a measured first token from none. None means the
    attempt carries no timing at all.
    """
    first = payload.get("completionStartTime")
    end = payload.get("endTime")
    if isinstance(first, (int, float)) and isinstance(end, (int, float)):
        return first != end
    return None


def _delivered(payload, counts):
    """Whether the attempt delivered output to the caller.

    An attempt can fail after it has delivered something: the caller got part
    of the answer and the attempt still ended badly. Whether that happened is
    a fact of the attempt's own timing, not of its token counts - a stream
    that broke can carry no counts at all.

    The counts are the second witness, and only where the attempt carries no
    timing at all: a proxy that counted tokens saw them arrive, so a failed
    attempt that carries counts delivered something.
    """
    measured = _first_token_measured(payload)
    if measured is None:
        return counts is not None
    return measured


def _milliseconds(start, end):
    """The distance between two epoch timestamps, or None.

    A distance the controller cannot decode is no measurement: the report
    carries nothing rather than a number that takes it down.
    """
    if not isinstance(start, (int, float)) or not isinstance(end, (int, float)):
        return None
    if end < start:
        return None
    milliseconds = int((end - start) * 1000)
    if milliseconds > MAX_INT64:
        return None
    return milliseconds


def build_report(payload, stream, failed, call_id=""):
    """The report for one terminal event, or None when there is nothing to report.

    The caller opts in with a request id in the request metadata: without one
    the shim stays silent, because a report of its own would be a second row
    for an attempt the caller may have reported already. A deployment that
    opened the proxy-origin channel (issue #123) hears about the requests
    that named nothing at all.
    """
    requester = _requester_metadata(payload)
    request_id = _text(requester.get("request_id"))
    proxy_origin = False
    provider = None
    if not request_id:
        # No metadata: the request is either the proxy's to report (the
        # proxy-origin channel) or nobody's.
        request_id = _proxy_identity(
            payload,
            requester,
            call_id or _text(payload.get("litellm_call_id")),
        )
        if not request_id:
            return None
        proxy_origin = True
        provider = _proxy_provider(payload)
        if provider is None:
            # The alias names no provider and the deployment named none
            # either: the row would be about a provider nobody can name,
            # so it is left out rather than guessed.
            log.warning(
                "the request for %s names no provider, so its usage is not reported",
                _safe(_model(payload)),
            )
            return None
    if not _fits_key(request_id):
        # The controller refuses a report whose identity it cannot store, so
        # nothing of it would be kept: the report is dropped and the mistake
        # is logged rather than silently losing the usage.
        log.warning(
            "the request id is longer than %d bytes, so its usage is not reported",
            MAX_KEY_BYTES,
        )
        return None

    attempt = 1 if proxy_origin else _attempt(requester)
    if attempt is None:
        # The identity is incomplete: an attempt number that is not positive
        # is refused by the controller, so the report is dropped and the
        # mistake is logged rather than silently losing the usage.
        log.warning(
            "the request %s names no valid attempt number, so its usage is not reported",
            _safe(request_id),
        )
        return None

    info = _error_information(payload)
    cancelled = _cancelled(payload, info)
    counts = _counts(payload)
    prompt = counts[0] if counts else None
    completion = counts[1] if counts else None

    report = {
        "request_id": request_id,
        "attempt": attempt,
        "provider": provider or _provider(payload, requester),
        "model": _model(payload),
        "source": SOURCE_PROXY if proxy_origin else SOURCE,
    }

    if not proxy_origin:
        # The proxy-origin channel is uncorrelated by design: the proxy never
        # saw the routing decision, so the row says nothing about one rather
        # than naming a decision it cannot know.
        decision_id = _text(requester.get("decision_id"))
        if decision_id:
            if _fits_key(decision_id):
                report["decision_id"] = decision_id
            else:
                # The controller refuses the whole report for an identifier it
                # cannot store, so the decision is left out: the usage of the
                # attempt matters more than the decision that routed it.
                log.warning(
                    "the decision id of %s is too long, so it is not reported",
                    _safe(request_id),
                )
        task_class = _text(requester.get("task_class"))
        if task_class:
            if task_class in TASK_CLASSES:
                report["task_class"] = task_class
            else:
                # A task class outside the vocabulary is refused whole, so an
                # unknown one is left out rather than taking the report with it.
                log.warning(
                    "the task class of %s is not a known one, so it is not reported",
                    _safe(request_id),
                )
    else:
        # The proxy never saw the routing decision, so it names none. A client
        # that knows the decision can say so in a header, and that claim is
        # relayed: a request without metadata is still attributable to the
        # decision that routed it (issue #122).
        decision_id = _client_decision_id(payload, requester)
        if decision_id:
            if _fits_key(decision_id):
                report["decision_id"] = decision_id
            else:
                log.warning(
                    "the decision id of %s is too long, so it is not reported",
                    _safe(request_id),
                )

    if cancelled:
        # The caller stopped the attempt, so no failure class applies: the
        # caller is not the provider. A cancelled stream has no usage object
        # at all, so its counts are missing, not zero.
        report["outcome"] = OUTCOME_CANCELLED
        report["stream_state"] = STATE_INTERRUPTED if stream else STATE_NOT_STREAMED
        # The estimate the proxy made for the delivered part of the stream is
        # not a usage object, so the counts stay missing.
        counts = None
        prompt = completion = None
    elif failed:
        if stream and _delivered(payload, counts):
            # The provider answered and the answer stopped before its end.
            # Whether it answered at all is decided by the attempt's timing,
            # not by its counts: a stream that broke can carry none.
            report["outcome"] = OUTCOME_PARTIAL_STREAM
            report["stream_state"] = STATE_INTERRUPTED
        else:
            # Nothing was delivered, so the attempt failed before its first
            # token. The counts of a failure are not a usage object: they stay
            # missing.
            report["outcome"] = OUTCOME_FAILED_BEFORE_FIRST_TOKEN
            report["stream_state"] = STATE_NOT_STREAMED
            counts = None
            prompt = completion = None
        error_class = _error_class(info)
        if error_class == "unknown" and report["outcome"] == OUTCOME_PARTIAL_STREAM:
            # A stream that delivered output and then ended badly has only
            # one explanation the payload does not spell out: the answer was
            # cut off, so the connection broke. A class the payload does not
            # name would hide that.
            error_class = "network"
        report["error_class"] = error_class
    else:
        report["outcome"] = OUTCOME_SUCCESS
        report["stream_state"] = STATE_COMPLETE if stream else STATE_NOT_STREAMED

    if counts:
        # A count that was never observed is left out, not sent as zero.
        if prompt is not None:
            report["input_tokens"] = prompt
        if completion is not None:
            report["output_tokens"] = completion
        # A non-streaming response carried the usage object, so the counts are
        # the provider's own. A streamed response's counts are the proxy's:
        # the pinned release does not say whether the provider sent them or
        # the proxy counted them, so the proxy is named as the channel and
        # the row is not claimed as reported.
        if stream:
            report["input_provenance"] = PROVENANCE_PROXY
            report["output_provenance"] = PROVENANCE_PROXY
            report["provenance"] = PROVENANCE_ESTIMATED
        else:
            report["input_provenance"] = PROVENANCE_PROVIDER
            report["output_provenance"] = PROVENANCE_PROVIDER
            report["provenance"] = PROVENANCE_REPORTED

    latency = _milliseconds(payload.get("startTime"), payload.get("endTime"))
    if latency is not None:
        report["latency_ms"] = latency
    # The time to the first token is a measurement of a delivered token, so it
    # is reported only where the proxy measured one. A whole answer has no
    # first token: the proxy reports the end of the attempt as its completion
    # time, so a ttft there would be the request duration under the wrong
    # name. An attempt that delivered nothing has no first token either.
    if stream and _first_token_measured(payload) is True:
        ttft = _milliseconds(payload.get("startTime"), payload.get("completionStartTime"))
        if ttft is not None:
            report["ttft_ms"] = ttft

    # No observed_at: the controller stamps the arrival, and a report without
    # one is a byte-identical repeat of the same attempt, which the store
    # absorbs instead of reading as a disagreement.
    return report


class _NoAnswer(Exception):
    """The controller did not answer in time, or answered too much."""


def _left(deadline):
    """The time that is left, or None when it is gone."""
    left = deadline - time.monotonic()
    return left if left > 0 else None


def _post(body):
    """One report to the controller.

    Returns the status the controller answered with, or None when it could not
    be reached at all.

    The answer is bounded three times: one deadline covers the whole request,
    the body is read in pieces, and the body may not be larger than the answer
    of a usage route may be. A server that dribbles its answer out faster than
    the deadline would otherwise hold a worker of the proxy for as long as it
    likes, and a server that streams a document would fill the memory of the
    proxy. The connection is closed either way.
    """
    parts = urllib.parse.urlsplit(USAGE_URL)
    if parts.scheme not in ("http", "https"):
        log.warning("the usage url %s names no http scheme", USAGE_URL)
        return None
    host = parts.hostname
    if not host:
        log.warning("the usage url %s names no host", USAGE_URL)
        return None
    path = parts.path or "/"
    if parts.query:
        path = path + "?" + parts.query
    deadline = time.monotonic() + TIMEOUT_SECONDS
    # The report is serialized before the connection is opened: a report that
    # cannot be written is not a report the controller refused.
    payload = json.dumps(body).encode("utf-8")
    if parts.scheme == "https":
        connection = http.client.HTTPSConnection(
            host, parts.port or 443, timeout=TIMEOUT_SECONDS
        )
    else:
        connection = http.client.HTTPConnection(
            host, parts.port or 80, timeout=TIMEOUT_SECONDS
        )
    try:
        connection.request(
            "POST",
            path,
            body=payload,
            headers={
                "Content-Type": "application/json",
                "Authorization": "Bearer " + TOKEN,
            },
        )
        # The connection took part of the deadline, and the rest of the answer
        # shares what is left of it.
        left = _left(deadline)
        if left is None:
            raise _NoAnswer("the controller at %s did not answer in time" % USAGE_URL)
        if connection.sock is not None:
            connection.sock.settimeout(left)
        response = connection.getresponse()
        if 200 <= response.status < 300:
            # Only the answer of an accepted report is read: the answer of a
            # refusal repeats nothing this shim needs.
            size = 0
            while True:
                left = _left(deadline)
                if left is None:
                    raise _NoAnswer(
                        "the controller at %s did not answer in time" % USAGE_URL
                    )
                if connection.sock is not None:
                    connection.sock.settimeout(left)
                chunk = response.read1(CHUNK_BYTES)
                if not chunk:
                    break
                size += len(chunk)
                if size > MAX_RESPONSE_BYTES:
                    raise _NoAnswer(
                        "the answer of the controller at %s is larger than the allowed %d bytes"
                        % (USAGE_URL, MAX_RESPONSE_BYTES)
                    )
        return response.status
    except Exception as exc:  # a controller that is down is not the caller's problem
        log.warning("the usage report did not reach the controller: %s", exc)
        return None
    finally:
        connection.close()


async def _send(report):
    """Post one report off the request path."""
    try:
        status = await asyncio.to_thread(_post, report)
    except Exception as exc:  # a report never breaks the request it describes
        log.warning("the usage report was not sent: %s", exc)
        return
    if status is None or 200 <= status < 300:
        return
    # The controller refused the report: a wrong token, a report it does not
    # accept, or a conflict with a row it already holds. The status is the
    # only thing that is logged: the report itself and the token are not.
    request_id = _safe(report.get("request_id", ""))
    if 400 <= status < 500:
        log.warning(
            "the controller refused the usage report of %s with %d, so it is not on record",
            request_id,
            status,
        )
    else:
        log.warning(
            "the controller answered %d to the usage report of %s, so it is not on record",
            status,
            request_id,
        )


# The pending reports, so the garbage collector cannot drop a task that has
# not run yet.
_pending = set()


def _schedule(report):
    """Post a report in the background."""
    if not TOKEN:
        log.warning("no controller token is configured, so no usage report is sent")
        return
    if len(_pending) >= MAX_PENDING_REPORTS:
        # The controller is not answering and the queue is full. The report is
        # dropped and the drop is logged: the proxy keeps serving inference,
        # and the memory it holds stays bounded.
        log.warning(
            "the usage report of %s was dropped: %d reports are already waiting "
            "for the controller",
            _safe(report.get("request_id", "")),
            len(_pending),
        )
        return
    task = asyncio.create_task(_send(report))
    _pending.add(task)
    task.add_done_callback(_pending.discard)


class QuotaRouterUsageLogger(CustomLogger):
    """Reports one usage row per terminal event to the controller."""

    async def async_log_success_event(self, kwargs, response_obj, start_time, end_time):
        self._report(kwargs, failed=False)

    async def async_log_failure_event(self, kwargs, response_obj, start_time, end_time):
        self._report(kwargs, failed=True)

    def _report(self, kwargs, failed):
        payload = kwargs.get("standard_logging_object")
        if not isinstance(payload, dict):
            return
        report = build_report(
            payload,
            bool(kwargs.get("stream")),
            failed,
            _text(kwargs.get("litellm_call_id")),
        )
        if report is None:
            return
        _schedule(report)


# The proxy resolves "custom_callbacks.quota_router_usage" to this instance.
quota_router_usage = QuotaRouterUsageLogger()
