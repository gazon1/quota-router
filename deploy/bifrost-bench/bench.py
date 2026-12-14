#!/usr/bin/env python3
"""The workload driver of the gateway benchmark (issue #181).

The driver sends the same workload to a gateway and reports what it measured.
It stores no prompt, no answer, no tool payload and no credential: the prompt
is a fixed synthetic string, the answers are counted and dropped, and the
credential is read from the environment.

The managed path of the Bifrost gateway needs one decision of the Controller
per dispatch. The driver acquires it the way the Codex Router hook does and
measures the lookup separately, so the overhead of the hook is visible.

The transport is HTTPX and the concurrency is AnyIO: the client of the run
lives as long as the run, so the connections of the workload are pooled, and
the workers of the workload are tasks of one task group, so the run cannot
leave a worker behind when it ends.
"""

import argparse
import json
import math
import os
import statistics
import time
from typing import Any, Dict, List, Optional

import anyio
import httpx

PROMPT = "ping"


def percentile(values, p):
    """The p-th percentile of the values, nearest rank."""
    if not values:
        return None
    ordered = sorted(values)
    # The nearest rank is the ceil of the share of the sample: the value of
    # the rank-th element of the ordered sample. A rounding percentile is a
    # different number and reports a latency that was never measured.
    rank = max(1, min(len(ordered), int(math.ceil(p / 100.0 * len(ordered)))))
    return round(ordered[rank - 1], 2)


async def acquire_decision(client: httpx.AsyncClient, controller: str, token: str,
                           alias: str, session: str, timeout: float) -> tuple:
    """One decision of the Controller, the way the Codex Router hook asks for it."""
    started = time.monotonic()
    response = await client.post(
        controller.rstrip("/") + "/v1/routing/select",
        json={
            "version": 1,
            "session_id": session,
            "capabilities": {},
            "override": {"model_alias": alias},
        },
        headers={"authorization": "Bearer " + token},
        timeout=timeout,
    )
    elapsed = (time.monotonic() - started) * 1000.0
    if response.status_code != 200:
        raise RuntimeError("routing/select answered %d" % response.status_code)
    answer = response.json()
    decision = answer.get("decision", answer)
    if not decision.get("decision_id"):
        raise RuntimeError("routing/select answered without a decision id")
    return decision["decision_id"], round(elapsed, 2)


async def stream_request(client: httpx.AsyncClient, url: str, payload: Dict[str, Any],
                         headers: Dict[str, str], timeout: float, mode: str,
                         cancel_after: float, limit: int):
    """One streaming request. It returns (status, bytes, first_chunk_ms, error)."""
    started = time.monotonic()
    total = 0
    first = None
    try:
        async with client.stream("POST", url, json=payload, headers=headers,
                                 timeout=timeout) as response:
            if response.status_code != 200:
                await response.aread()
                return response.status_code, 0, None, "http %d" % response.status_code
            async for piece in response.aiter_bytes():
                # The deadline of the cancellation is the one of the run:
                # the client stops reading the stream and the connection is
                # closed with it.
                if mode == "cancel" and (time.monotonic() - started) * 1000.0 >= cancel_after:
                    # The client stops reading: the request is cancelled and
                    # the connection is closed with the stream.
                    return 200, total, first, "cancelled"
                total += len(piece)
                if first is None:
                    first = round((time.monotonic() - started) * 1000.0, 2)
                if mode == "partial" and total >= limit:
                    # The stream is consumed only in part and then dropped.
                    return 200, total, first, "partial"
    except httpx.HTTPError as error:
        return 200, total, first, str(error)
    return 200, total, first, None


class Measurements:
    """The measurements of a run.

    The tasks of the run share it, and every task writes it between two
    awaits: the measurements of the run need no lock of their own.
    """

    def __init__(self):
        self.latencies: List[float] = []
        self.first_chunks: List[float] = []
        self.decision_latencies: List[float] = []
        self.errors: List[str] = []
        self.statuses: Dict[int, int] = {}
        self.counter = 0

    def record(self, elapsed, status, first, error, decision_ms):
        self.counter += 1
        self.latencies.append(elapsed)
        if first is not None:
            self.first_chunks.append(first)
        if decision_ms is not None:
            self.decision_latencies.append(decision_ms)
        self.statuses[status] = self.statuses.get(status, 0) + 1
        if error and error not in ("cancelled", "partial"):
            self.errors.append(error)

    def record_failure(self, error):
        """A request that failed before it could be measured.

        The failure is a result of the run: a request that raised and left no
        trace would make the workload look smaller than it was.
        """
        self.counter += 1
        self.errors.append(error)
        self.statuses[0] = self.statuses.get(0, 0) + 1


async def one(args, index: int, m: Measurements, client: httpx.AsyncClient) -> None:
    """One request of the workload. It measures the request and drops the answer."""
    headers = {}
    if args.virtual_key:
        # The Bifrost gateway authenticates the inference endpoint with its
        # virtual key, in its own header.
        headers["x-bf-vk"] = args.virtual_key
    if args.api_key:
        # The LiteLLM baseline authenticates with its master key, in the
        # authorization header. The credential is read from the environment
        # and never stored.
        headers["authorization"] = "Bearer " + args.api_key
    decision_ms = None
    if args.controller:
        session = "%s-%d-%d" % (args.session_prefix, index, m.counter)
        decision_id, decision_ms = await acquire_decision(
            client, args.controller, args.token, args.alias, session, args.timeout
        )
        headers["x-qr-did"] = decision_id
        headers["x-qr-sid"] = session
    payload = {
        "model": args.model,
        "messages": [{"role": "user", "content": PROMPT}],
    }
    if args.stream:
        payload["stream"] = True
    started = time.monotonic()
    first = None
    if args.stream:
        status, _total, first, error = await stream_request(
            client, args.url, payload, headers, args.timeout, args.mode,
            args.cancel_after, args.partial_bytes
        )
    else:
        response = await client.post(args.url, json=payload, headers=headers,
                                     timeout=args.timeout)
        status = response.status_code
        error = None if status == 200 else "http %d" % status
    elapsed = round((time.monotonic() - started) * 1000.0, 2)
    m.record(elapsed, status, first, error, decision_ms)


async def worker(args, index: int, m: Measurements, client: httpx.AsyncClient) -> None:
    """The requests of one worker of the workload."""
    for _ in range(args.requests):
        try:
            await one(args, index, m, client)
        except Exception as error:  # noqa: BLE001 - the failure is a result
            # Every planned request has an outcome: a task that dies
            # silently would leave the report claiming a workload that
            # was never run.
            m.record_failure("%s: %s" % (type(error).__name__, error))


async def run(args) -> Dict[str, Any]:
    """The workload. It returns the measurements of the run."""
    m = Measurements()
    timeout = httpx.Timeout(connect=10.0, read=args.timeout, write=30.0, pool=30.0)
    started = time.monotonic()
    async with httpx.AsyncClient(timeout=timeout) as client:
        async with anyio.create_task_group() as group:
            for index in range(args.concurrency):
                group.start_soon(worker, args, index, m, client)
    elapsed = time.monotonic() - started
    total = len(m.latencies)
    expected = args.concurrency * args.requests
    completed = m.counter
    ok = sum(count for status, count in m.statuses.items() if status == 200)
    return {
        "label": args.label,
        "url": args.url,
        "model": args.model,
        "mode": args.mode,
        "stream": args.stream,
        "concurrency": args.concurrency,
        "expected": expected,
        "completed": completed,
        # A workload that did not run to the end measures nothing: the
        # verdict of the run is a NO-GO when the plan and the result differ.
        "complete": completed == expected,
        "requests": total,
        "ok": ok,
        "errors": len(m.errors),
        "error_samples": m.errors[:5],
        "statuses": {str(status): count for status, count in m.statuses.items()},
        "elapsed_s": round(elapsed, 3),
        "throughput_rps": round(total / elapsed, 2) if elapsed > 0 else None,
        "p50_ms": percentile(m.latencies, 50),
        "p95_ms": percentile(m.latencies, 95),
        "p99_ms": percentile(m.latencies, 99),
        "max_ms": round(max(m.latencies), 2) if m.latencies else None,
        "mean_ms": round(statistics.fmean(m.latencies), 2) if m.latencies else None,
        "first_chunk_p95_ms": percentile(m.first_chunks, 95),
        "decision_lookup": {
            "calls": len(m.decision_latencies),
            "p50_ms": percentile(m.decision_latencies, 50),
            "p95_ms": percentile(m.decision_latencies, 95),
        },
        "content_policy": "No prompt, answer or credential is stored.",
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="the base URL of the gateway")
    parser.add_argument("--model", required=True)
    parser.add_argument("--label", default="gateway")
    parser.add_argument("--requests", type=int, default=20, help="requests per worker")
    parser.add_argument("--concurrency", type=int, default=1)
    parser.add_argument("--stream", action="store_true")
    parser.add_argument("--mode", default="full", choices=["full", "partial", "cancel"])
    parser.add_argument("--partial-bytes", type=int, default=64)
    parser.add_argument("--cancel-after", type=float, default=0.2, help="seconds")
    parser.add_argument("--controller", default="", help="the Controller of the managed path")
    parser.add_argument("--token", default=os.environ.get("QUOTA_ROUTER_TOKEN", ""))
    parser.add_argument("--api-key", default=os.environ.get("BIFROST_BENCH_API_KEY", ""),
                        help="the key the inference endpoint is authenticated with")
    parser.add_argument("--virtual-key", default=os.environ.get("BIFROST_BENCH_VIRTUAL_KEY", ""),
                        help="the virtual key of the Bifrost gateway")
    parser.add_argument("--alias", default="free-coding")
    parser.add_argument("--session-prefix", default="bench")
    parser.add_argument("--timeout", type=float, default=120.0)
    parser.add_argument("--out", default="")
    args = parser.parse_args()

    result = anyio.run(run, args)
    document = json.dumps(result, indent=2, sort_keys=True)
    if args.out:
        with open(args.out, "w") as handle:
            handle.write(document + "\n")
    print(document)


if __name__ == "__main__":
    main()
