#!/usr/bin/env python3
"""The helpers the proofs of the gateway share.

The proof of the image, the proof of the cancellation and the proof of the
overlay of the deployment measure the same things in the same way: a bounded
wait that never guesses, a thread that has really finished, the state of the
provider double, the identities of the usage events and a cleanup that
removes the resources of the run and nothing else.

The helpers live here so the three proofs cannot drift apart. They are the
standard library only: a proof is a script, not a framework.
"""
import json
import time
import urllib.error
import urllib.request


def http(method, url, body=None, headers=None, timeout=20):
    """One HTTP request. The status 0 is a failure to talk at all."""
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(url, data=data, method=method)
    request.add_header("Content-Type", "application/json")
    for key, value in (headers or {}).items():
        request.add_header(key, value)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as err:
        return err.code, err.read()
    except Exception as err:  # noqa: BLE001 - the report records the failure
        return 0, str(err).encode()


def wait_for(predicate, timeout=60, interval=0.5):
    """Bounded polling of a condition.

    The predicate is called until it holds or the deadline passes. The wait
    returns the value of the last call and whether it held: a proof that
    waited too long says so, and never takes a moment that is too early for
    the answer of the run.
    """
    deadline = time.monotonic() + timeout
    value = None
    while True:
        value = predicate()
        if value:
            return True, value
        if time.monotonic() >= deadline:
            return False, value
        time.sleep(interval)


def wait_for_url(url, timeout=60, interval=1.0):
    """Bounded polling of an endpoint that answers with 200."""
    def reachable():
        status, _ = http("GET", url, timeout=5)
        return status == 200

    return wait_for(reachable, timeout=timeout, interval=interval)[0]


def join_threads(threads, timeout):
    """Wait for the threads of a burst and report the ones that hung.

    A thread that is still running when the deadline passes did not finish
    its request, and the state of the provider cannot be read as the result
    of that request: the caller of this helper has to fail the scenario.
    """
    deadline = time.monotonic() + timeout
    for thread in threads:
        remaining = max(0.0, deadline - time.monotonic())
        thread.join(remaining)
    return [thread for thread in threads if thread.is_alive()]


def provider_calls(state):
    """The calls the provider double received."""
    return list(state.get("calls") or [])


def provider_identities(state):
    """The (request id, attempt) identities of the provider dispatches."""
    return [(call.get("quota_request_id"), call.get("quota_attempt"))
            for call in provider_calls(state)]


def usage_events(state):
    """The usage events the provider double received."""
    return list(state.get("usage") or [])


def usage_identities(events):
    """The (request id, attempt) identities of the usage events."""
    return [(event.get("request_id"), str(event.get("attempt"))) for event in events]


def admission_identities(state):
    """The (request id, attempt) identities of the Controller admissions."""
    return [(admit.get("request_id"), admit.get("attempt_number"))
            for admit in (state.get("admits") or [])]


def usage_by_decision(events):
    """The usage events of every decision of the burst."""
    grouped = {}
    for event in events:
        grouped.setdefault(event.get("decision_id"), []).append(event)
    return grouped


def read_json(path):
    """Read a JSON document, or nothing when it cannot be read."""
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError):
        return None


