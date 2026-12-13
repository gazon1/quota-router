#!/usr/bin/env python3
"""Exercise the static embedded Bifrost gateway and write a sanitized report."""
import json
import os
import sys
import time
from concurrent.futures import ThreadPoolExecutor

import httpx

GATEWAY = os.environ.get("GATEWAY_URL", "http://127.0.0.1:18081")
STUB = os.environ.get("STUB_URL", "http://127.0.0.1:19090")
REPORT = os.environ.get("REPORT", "docs/fixtures/bifrost/spike-report.json")
STATIC_CHECK = os.environ.get("STATIC_CHECK", "")


CLIENT = httpx.Client(timeout=10, trust_env=False)


def http(method, url, body=None, headers=None, timeout=10):
    """Answer the status, the body and the duration of a request.

    The client is httpx: the proof does not carry a hand written HTTP client
    of its own, and a request that fails is a request with the status zero
    and not an exception that hides the rest of the proof.
    """
    data = None if body is None else json.dumps(body).encode()
    request_headers = {"Content-Type": "application/json"}
    request_headers.update(headers or {})
    started = time.monotonic()
    try:
        response = CLIENT.request(method, url, content=data, headers=request_headers, timeout=timeout)
        return response.status_code, response.content, int((time.monotonic() - started) * 1000)
    except httpx.HTTPError as err:
        return 0, str(err).encode(), int((time.monotonic() - started) * 1000)


def reset():
    http("POST", STUB + "/reset", {})


def control(instance, status=0, mode="ok"):
    http("POST", STUB + "/control", {"instance": instance, "status": status, "mode": mode})


def state():
    status, body, _ = http("GET", STUB + "/state")
    if status != 200:
        raise RuntimeError(f"stub state returned {status}: {body[:200]!r}")
    return json.loads(body)


def chat(decision, session, body=None, stream=False, timeout=15):
    payload = body or {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "ping"}],
        "max_tokens": 8,
    }
    if stream:
        payload["stream"] = True
    # The transport headers of the identity contract of the gateway. They are
    # the names the example config of the gateway names, so the proof and the
    # gateway cannot disagree about them.
    headers = {"x-qr-did": decision, "x-qr-sid": session}
    return http("POST", GATEWAY + "/v1/chat/completions", payload, headers, timeout)


def calls_summary(calls):
    return [{"instance": c["instance"], "model": c["model"], "auth": c["auth"], "stream": c["stream"], "fallbacks": c["fallbacks"]} for c in calls]


def usage_summary(events):
    return [{
        "source": e.get("source"),
        "provider": e.get("provider"),
        "model": e.get("model"),
        "decision_id": e.get("decision_id"),
        "attempt": e.get("attempt"),
        "input_tokens": e.get("input_tokens"),
        "output_tokens": e.get("output_tokens"),
        "outcome": e.get("outcome"),
        "stream_state": e.get("stream_state"),
    } for e in events]


def consume_summary(consumes):
    return [{"id": c["id"], "session": c["session"], "status": c["status"]} for c in consumes]


def main():
    report = {
        "issue": 168,
        "bifrost_transports": "transports/v2.9.0 (0b3f2a6bef7a6fe52f31fd7a7bde524d96a9492e)",
        "bifrost_core": "core/v1.19.0 (9a5ee4ced43c6d1b1f7c2629826c67ad09b6a0c1)",
        "go": "1.27.4",
        "static_binary_check": STATIC_CHECK,
        "embedded_plugin": True,
        "real_ui": False,
    }

    status, body, _ = http("GET", GATEWAY + "/")
    report["real_ui"] = status == 200 and b"Bifrost" in body and b"/assets/" in body

    reset()
    valid_a = chat("dec-a", "sess-a")
    a_state = state()
    report["valid_a"] = {"status": valid_a[0], "calls": calls_summary(a_state["calls"]), "usage": usage_summary(a_state["usage"])}

    reset()
    valid_b = chat("dec-b", "sess-b", {
        "model": "stub-account-b/alias-name",
        "messages": [{"role": "user", "content": "ping"}],
        "max_tokens": 8,
    })
    b_state = state()
    report["valid_b"] = {"status": valid_b[0], "calls": calls_summary(b_state["calls"]), "usage": usage_summary(b_state["usage"])}

    reset()
    failures = {}
    for name, decision, session in (
        ("missing_identity", "", ""),
        ("unknown", "dec-unknown", "sess-a"),
        ("expired", "dec-expired", "sess-a"),
        ("mismatch", "dec-mismatch", "sess-a"),
    ):
        if name == "missing_identity":
            status, _, _ = http("POST", GATEWAY + "/v1/chat/completions", {
                "model": "stub-account-a/alias-name",
                "messages": [{"role": "user", "content": "ping"}],
                "max_tokens": 8,
            })
        else:
            status, _, _ = chat(decision, session)
        failures[name] = {"status": status, "upstream_calls": len(state()["calls"])}
    failures["semantics"] = (
        "real dispatches through the static Bifrost gateway: the request without a decision "
        "identity and the refused decisions are answered by the gateway and the upstream stub "
        "counts zero provider calls, so no request reaches a provider without a decision"
    )
    report["fail_closed"] = failures

    reset()
    def unique(index):
        # Every dispatch carries a decision of its own, the way the router
        # acquires one decision per dispatch. The decisions of the two
        # instances are mixed, so the load reaches both of them.
        if index % 2 == 0:
            return chat("dec-u%d" % index, "sess-u%d" % index)
        return chat("dec-ub%d" % index, "sess-ub%d" % index, {
            "model": "stub-account-b/alias-name",
            "messages": [{"role": "user", "content": "ping"}],
            "max_tokens": 8,
        })
    with ThreadPoolExecutor(max_workers=10) as pool:
        unique_status = list(pool.map(unique, range(20)))
    unique_calls = state()["calls"]
    report["concurrent_unique_decisions"] = {
        "requests": 20,
        "statuses": sorted({s[0] for s in unique_status}),
        "instances": {k: sum(1 for c in unique_calls if c["instance"] == k) for k in ("a", "b")},
        "models": sorted({c["model"] for c in unique_calls}),
        "semantics": "one decision per dispatch: every dispatch carries a decision of its own, so the "
                     "concurrency proof does not share a decision between the dispatches",
    }

    reset()
    with ThreadPoolExecutor(max_workers=10) as pool:
        same_status = list(pool.map(lambda _: chat("dec-a", "sess-a"), range(10)))
    same_state = state()
    same_calls = same_state["calls"]
    report["concurrent_same_decision"] = {
        "requests": 10,
        "statuses": sorted({s[0] for s in same_status}),
        "instances": {k: sum(1 for c in same_calls if c["instance"] == k) for k in ("a", "b")},
        "upstream_calls": len(same_calls),
        "consumptions": consume_summary(same_state["consumes"]),
        "semantics": "the dispatches of one decision race for it: exactly one of them consumes it and "
                     "reaches the provider, the others are refused before any provider is called",
    }

    reset()
    first = chat("dec-a", "sess-a")
    second = chat("dec-a", "sess-a")
    replay_state = state()
    report["decision_replay"] = {
        "first_status": first[0],
        "second_status": second[0],
        "upstream_calls": len(replay_state["calls"]),
        "consumptions": consume_summary(replay_state["consumes"]),
        "semantics": "the decision is one-shot: the Controller consumes it for the first dispatch, so the "
                     "replay is refused before any provider is called",
    }

    reset()
    fresh = chat("dec-u1", "sess-u1")
    fresh_state = state()
    report["fresh_decision_after_a_replay"] = {
        "status": fresh[0],
        "upstream_calls": len(fresh_state["calls"]),
        "semantics": "a new dispatch carries a new decision, so it is dispatched normally",
    }

    reset()
    ambiguous = chat("dec-ambiguous", "sess-ambiguous")
    ambiguous_state = state()
    report["ambiguous_consumption"] = {
        "status": ambiguous[0],
        "upstream_calls": len(ambiguous_state["calls"]),
        "consumptions": consume_summary(ambiguous_state["consumes"]),
        "semantics": "the consumption of the Controller failed in a way the gateway cannot interpret: the "
                     "request is refused, no provider is called and the consumption is not repeated",
    }

    errors = {}
    for code in (401, 402, 403, 429, 500):
        reset()
        control("a", status=code)
        result = chat("dec-a", "sess-a")
        err_state = state()
        err_calls = err_state["calls"]
        errors[str(code)] = {
            "status": result[0],
            "upstream_calls": len(err_calls),
            "instances": [c["instance"] for c in err_calls],
            "usage": usage_summary(err_state["usage"]),
        }
    reset()
    control("a", mode="timeout")
    timeout_result = chat("dec-a", "sess-a", timeout=8)
    timeout_state = state()
    timeout_calls = timeout_state["calls"]
    errors["timeout"] = {
        "status": timeout_result[0],
        "upstream_calls": len(timeout_calls),
        "instances": [c["instance"] for c in timeout_calls],
        "usage": usage_summary(timeout_state["usage"]),
    }
    report["error_dispatch"] = errors

    reset()
    stream_ok = chat("dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "stream"}],
        "max_tokens": 16,
    }, stream=True)
    stream_ok_state = state()
    report["successful_stream"] = {
        "status": stream_ok[0],
        "has_done": b"[DONE]" in stream_ok[1],
        "usage": usage_summary(stream_ok_state["usage"]),
    }

    reset()
    control("a", mode="stream_error")
    stream_result = chat("dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "stream"}],
        "max_tokens": 16,
    }, stream=True)
    stream_end_state = state()
    stream_calls = stream_end_state["calls"]
    report["stream_error"] = {
        "status": stream_result[0],
        "body_has_error": b"provider_connection_failed" in stream_result[1] or b"unexpected EOF" in stream_result[1],
        "upstream_calls": len(stream_calls),
        "instances": [c["instance"] for c in stream_calls],
        "usage": usage_summary(stream_end_state["usage"]),
    }

    reset()
    control("a", status=500)
    fallback_result = chat("dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "ping"}],
        "max_tokens": 8,
        "fallbacks": ["stub-account-b/anything"],
    })
    fallback_calls = state()["calls"]
    report["fallback"] = {
        "status": fallback_result[0],
        "upstream_calls": len(fallback_calls),
        "instances": [c["instance"] for c in fallback_calls],
        "fallbacks_seen_by_upstream": [c["fallbacks"] for c in fallback_calls],
    }

    os.makedirs(os.path.dirname(REPORT), exist_ok=True)
    with open(REPORT, "w") as handle:
        json.dump(report, handle, indent=2)
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    try:
        main()
    except Exception as err:  # noqa: BLE001 - fail the spike with a clear message
        print(f"probe failed: {err}", file=sys.stderr)
        raise
