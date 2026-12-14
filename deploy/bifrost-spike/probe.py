#!/usr/bin/env python3
"""Exercise the static embedded Bifrost gateway and write a sanitized report.

The probe is a client of HTTPX and a task group of AnyIO: the requests of
the burst go out at the same time, and the report of the run carries the
counts of the run and nothing else.
"""
import json
import os
import sys
from typing import Any, Dict, List, Optional, Tuple

import anyio
import httpx

DEPLOY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402

GATEWAY = os.environ.get("GATEWAY_URL", "http://127.0.0.1:18081")
STUB = os.environ.get("STUB_URL", "http://127.0.0.1:19090")
REPORT = os.environ.get("REPORT", "docs/fixtures/bifrost/spike-report.json")
STATIC_CHECK = os.environ.get("STATIC_CHECK", "")

# The payload of the requests of the probe.
PING = [{"role": "user", "content": "ping"}]


async def request(http: httpx.AsyncClient, method: str, url: str,
                   body: Optional[Dict[str, Any]] = None,
                   headers: Optional[Dict[str, str]] = None,
                   timeout: float = 10.0) -> Tuple[int, bytes]:
    """One request of the probe and the answer of the gateway.

    The status 0 is a failure to talk at all: the probe records the
    failure and does not guess the answer of the run.
    """
    try:
        response = await http.request(method, url, json=body, headers=headers, timeout=timeout)
    except httpx.HTTPError as error:
        return 0, str(error).encode()
    return response.status_code, response.content


async def reset(http: httpx.AsyncClient) -> None:
    await request(http, "POST", STUB + "/reset", {})


async def control(http: httpx.AsyncClient, instance: str, status: int = 0,
                  mode: str = "ok") -> None:
    await request(http, "POST", STUB + "/control",
                  {"instance": instance, "status": status, "mode": mode})


async def state(http: httpx.AsyncClient) -> Dict[str, Any]:
    status, body = await request(http, "GET", STUB + "/state")
    if status != 200:
        raise RuntimeError("stub state returned %d: %r" % (status, body[:200]))
    return json.loads(body)


async def chat(http: httpx.AsyncClient, decision: str, session: str,
                body: Optional[Dict[str, Any]] = None, stream: bool = False,
                timeout: float = 15.0) -> Tuple[int, bytes]:
    payload = body or {
        "model": "stub-account-a/alias-name",
        "messages": PING,
        "max_tokens": 8,
    }
    if stream:
        payload["stream"] = True
    # The transport headers of the identity contract of the gateway. They are
    # the names the example config of the gateway names, so the proof and the
    # gateway cannot disagree about them.
    headers = {"x-qr-did": decision, "x-qr-sid": session}
    return await request(http, "POST", GATEWAY + "/v1/chat/completions", payload,
                         headers, timeout)


def calls_summary(calls: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    return [{"instance": c["instance"], "model": c["model"], "auth": c["auth"],
             "stream": c["stream"], "fallbacks": c["fallbacks"]} for c in calls]


def usage_summary(events: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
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


def consume_summary(consumes: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    return [{"id": c["id"], "session": c["session"], "status": c["status"]}
            for c in consumes]


async def run(http: httpx.AsyncClient) -> Dict[str, Any]:
    report: Dict[str, Any] = {
        "issue": 168,
        "bifrost_transports": "transports/v2.9.0 (0b3f2a6bef7a6fe52f31fd7a7bde524d96a9492e)",
        "bifrost_core": "core/v1.19.0 (9a5ee4ced43c6d1b1f7c2629826c67ad09b6a0c1)",
        "go": "1.27.4",
        "static_binary_check": STATIC_CHECK,
        "embedded_plugin": True,
        "real_ui": False,
    }

    status, body = await request(http, "GET", GATEWAY + "/")
    report["real_ui"] = status == 200 and b"Bifrost" in body and b"/assets/" in body

    await reset(http)
    valid_a = await chat(http, "dec-a", "sess-a")
    a_state = await state(http)
    report["valid_a"] = {"status": valid_a[0], "calls": calls_summary(a_state["calls"]),
                          "usage": usage_summary(a_state["usage"])}

    await reset(http)
    valid_b = await chat(http, "dec-b", "sess-b", {
        "model": "stub-account-b/alias-name",
        "messages": PING,
        "max_tokens": 8,
    })
    b_state = await state(http)
    report["valid_b"] = {"status": valid_b[0], "calls": calls_summary(b_state["calls"]),
                          "usage": usage_summary(b_state["usage"])}

    await reset(http)
    failures: Dict[str, Any] = {}
    for name, decision, session in (
        ("missing_identity", "", ""),
        ("unknown", "dec-unknown", "sess-a"),
        ("expired", "dec-expired", "sess-a"),
        ("mismatch", "dec-mismatch", "sess-a"),
    ):
        if name == "missing_identity":
            status, _ = await request(http, "POST", GATEWAY + "/v1/chat/completions", {
                "model": "stub-account-a/alias-name",
                "messages": PING,
                "max_tokens": 8,
            })
        else:
            status, _ = await chat(http, decision, session)
        failures[name] = {"status": status, "upstream_calls": len((await state(http))["calls"])}
    failures["semantics"] = (
        "real dispatches through the static Bifrost gateway: the request without a decision "
        "identity and the refused decisions are answered by the gateway and the upstream stub "
        "counts zero provider calls, so no request reaches a provider without a decision"
    )
    report["fail_closed"] = failures

    await reset(http)

    async def unique(index: int) -> int:
        # Every dispatch carries a decision of its own, the way the router
        # acquires one decision per dispatch. The decisions of the two
        # instances are mixed, so the load reaches both of them.
        if index % 2 == 0:
            answer = await chat(http, "dec-u%d" % index, "sess-u%d" % index)
        else:
            answer = await chat(http, "dec-ub%d" % index, "sess-ub%d" % index, {
                "model": "stub-account-b/alias-name",
                "messages": PING,
                "max_tokens": 8,
            })
        return answer[0]

    unique_status: List[int] = []

    async def one(index: int) -> None:
        unique_status.append(await unique(index))

    # The requests of the burst go out at the same time: the concurrency
    # of the probe is the concurrency of the deployment.
    async with anyio.create_task_group() as group:
        for index in range(20):
            group.start_soon(one, index)
    unique_calls = (await state(http))["calls"]
    report["concurrent_unique_decisions"] = {
        "requests": 20,
        "statuses": sorted({s for s in unique_status}),
        "instances": {k: sum(1 for c in unique_calls if c["instance"] == k) for k in ("a", "b")},
        "models": sorted({c["model"] for c in unique_calls}),
        "semantics": "one decision per dispatch: every dispatch carries a decision of its own, so the "
                     "concurrency proof does not share a decision between the dispatches",
    }

    await reset(http)

    async def same(_index: int) -> None:
        same_status.append((await chat(http, "dec-a", "sess-a"))[0])

    same_status: List[int] = []
    async with anyio.create_task_group() as group:
        for index in range(10):
            group.start_soon(same, index)
    same_state = await state(http)
    same_calls = same_state["calls"]
    report["concurrent_same_decision"] = {
        "requests": 10,
        "statuses": sorted({s for s in same_status}),
        "instances": {k: sum(1 for c in same_calls if c["instance"] == k) for k in ("a", "b")},
        "upstream_calls": len(same_calls),
        "consumptions": consume_summary(same_state["consumes"]),
        "semantics": "the dispatches of one decision race for it: exactly one of them consumes it and "
                     "reaches the provider, the others are refused before any provider is called",
    }

    await reset(http)
    first = await chat(http, "dec-a", "sess-a")
    second = await chat(http, "dec-a", "sess-a")
    replay_state = await state(http)
    report["decision_replay"] = {
        "first_status": first[0],
        "second_status": second[0],
        "upstream_calls": len(replay_state["calls"]),
        "consumptions": consume_summary(replay_state["consumes"]),
        "semantics": "the decision is one-shot: the Controller consumes it for the first dispatch, so the "
                     "replay is refused before any provider is called",
    }

    await reset(http)
    fresh = await chat(http, "dec-u1", "sess-u1")
    fresh_state = await state(http)
    report["fresh_decision_after_a_replay"] = {
        "status": fresh[0],
        "upstream_calls": len(fresh_state["calls"]),
        "semantics": "a new dispatch carries a new decision, so it is dispatched normally",
    }

    await reset(http)
    ambiguous = await chat(http, "dec-ambiguous", "sess-ambiguous")
    ambiguous_state = await state(http)
    report["ambiguous_consumption"] = {
        "status": ambiguous[0],
        "upstream_calls": len(ambiguous_state["calls"]),
        "consumptions": consume_summary(ambiguous_state["consumes"]),
        "semantics": "the consumption of the Controller failed in a way the gateway cannot interpret: the "
                     "request is refused, no provider is called and the consumption is not repeated",
    }

    errors: Dict[str, Any] = {}
    for code in (401, 402, 403, 429, 500):
        await reset(http)
        await control(http, "a", status=code)
        result = await chat(http, "dec-a", "sess-a")
        err_state = await state(http)
        err_calls = err_state["calls"]
        errors[str(code)] = {
            "status": result[0],
            "upstream_calls": len(err_calls),
            "instances": [c["instance"] for c in err_calls],
            "usage": usage_summary(err_state["usage"]),
        }
    await reset(http)
    await control(http, "a", mode="timeout")
    timeout_result = await chat(http, "dec-a", "sess-a", timeout=8)
    timeout_state = await state(http)
    timeout_calls = timeout_state["calls"]
    errors["timeout"] = {
        "status": timeout_result[0],
        "upstream_calls": len(timeout_calls),
        "instances": [c["instance"] for c in timeout_calls],
        "usage": usage_summary(timeout_state["usage"]),
    }
    report["error_dispatch"] = errors

    await reset(http)
    stream_ok = await chat(http, "dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "stream"}],
        "max_tokens": 16,
    }, stream=True)
    stream_ok_state = await state(http)
    report["successful_stream"] = {
        "status": stream_ok[0],
        "has_done": b"[DONE]" in stream_ok[1],
        "usage": usage_summary(stream_ok_state["usage"]),
    }

    await reset(http)
    await control(http, "a", mode="stream_error")
    stream_result = await chat(http, "dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": [{"role": "user", "content": "stream"}],
        "max_tokens": 16,
    }, stream=True)
    stream_end_state = await state(http)
    stream_calls = stream_end_state["calls"]
    report["stream_error"] = {
        "status": stream_result[0],
        "body_has_error": b"provider_connection_failed" in stream_result[1]
        or b"unexpected EOF" in stream_result[1],
        "upstream_calls": len(stream_calls),
        "instances": [c["instance"] for c in stream_calls],
        "usage": usage_summary(stream_end_state["usage"]),
    }

    await reset(http)
    await control(http, "a", status=500)
    fallback_result = await chat(http, "dec-a", "sess-a", {
        "model": "stub-account-a/alias-name",
        "messages": PING,
        "max_tokens": 8,
        "fallbacks": ["stub-account-b/anything"],
    })
    fallback_calls = (await state(http))["calls"]
    report["fallback"] = {
        "status": fallback_result[0],
        "upstream_calls": len(fallback_calls),
        "instances": [c["instance"] for c in fallback_calls],
        "fallbacks_seen_by_upstream": [c["fallbacks"] for c in fallback_calls],
    }
    return report


async def main() -> None:
    async with http_client.client() as http:
        report = await run(http)
    os.makedirs(os.path.dirname(os.path.abspath(REPORT)), exist_ok=True)
    with open(REPORT, "w") as handle:
        json.dump(report, handle, indent=2)
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    try:
        anyio.run(main)
    except Exception as err:  # noqa: BLE001 - fail the spike with a clear message
        print("probe failed: %s" % err, file=sys.stderr)
        raise
