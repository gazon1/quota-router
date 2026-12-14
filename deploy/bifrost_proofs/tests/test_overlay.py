"""The helpers of the proof of the overlay.

The proof of the overlay reads the resolved Compose configuration and the
bindings Docker really made. A missing binding, a malformed port or a
runtime binding that does not match the configuration is a failure of the
proof and never a partial success.
"""
import os

import pytest

from conftest import load_module

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
OVERLAY = os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py")


@pytest.fixture(scope="module")
def overlay():
    return load_module("overlay_check", OVERLAY)


def test_every_normalized_service_port_is_read(overlay):
    document = {"services": {
        "one": {"ports": [{"host_ip": "127.0.0.1", "published": "8080", "target": 8080}]},
        "two": {"ports": [{"host_ip": "::1", "published": 9000, "target": 4000}]},
    }}
    ports = overlay.parse_published_ports(document)
    assert {"one", "two"} == {entry["service"] for entry in ports}
    assert ["127.0.0.1", "::1"] == [entry["host_ip"] for entry in ports]


@pytest.mark.parametrize("document", [
    {},
    {"services": {}},
    {"services": {"one": {"ports": [{"published": "8080", "target": 8080}]}}},
    {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "target": 8080}]}}},
    {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "published": "8080"}]}}},
    {"services": {"one": {"ports": "8080"}}},
])
def test_a_missing_binding_is_a_failure_and_not_a_partial_success(overlay, document):
    with pytest.raises(ValueError):
        overlay.parse_published_ports(document)


def test_a_dynamic_publication_is_a_failure_unless_the_caller_allows_it(overlay):
    document = {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "target": 8080}]}}}
    with pytest.raises(ValueError):
        overlay.parse_published_ports(document)
    ports = overlay.parse_published_ports(document, allow_dynamic=True)
    assert ports == [{"service": "one", "host_ip": "127.0.0.1", "published": "dynamic",
                      "target": 8080}]


def test_runtime_bindings_must_match_every_resolved_publication(overlay):
    expected = [
        {"service": "one", "host_ip": "127.0.0.1", "published": "dynamic", "target": 8080},
        {"service": "two", "host_ip": "::1", "published": "9000", "target": 4000},
    ]
    runtime = [
        {"service": "one", "target": 8080, "host_ip": "127.0.0.1", "host_port": "49100"},
        {"service": "two", "target": 4000, "host_ip": "::1", "host_port": "9000"},
    ]
    assert (True, []) == overlay.Proof.bindings_match(expected, runtime)
    missing = runtime[:1]
    assert not overlay.Proof.bindings_match(expected, missing)[0]
    extra = runtime + [{"service": "three", "target": 5000, "host_ip": "127.0.0.1",
                        "host_port": "49101"}]
    assert not overlay.Proof.bindings_match(expected, extra)[0]


@pytest.mark.parametrize("status,body,expected", [
    (0, b"", "no_answer"),
    (200, b"{}", "served"),
    (429, b"{}", "refused_by_the_provider"),
    (400, b'{"error":{"type":"rate_limit_error"}}', "refused_by_the_provider"),
    (400, b'{"error":{"message":"routing-plugin filtering"}}', "refused_by_the_routing_contract"),
    (400, b'{"error":{"message":"something else"}}', "unknown"),
    (400, b"not json", "unknown"),
])
def test_the_class_of_the_answer_of_the_baseline(overlay, status, body, expected):
    assert overlay.classify_baseline(status, body) == expected


async def test_the_overlay_times_out_waiting_for_a_provider_call(overlay):
    """A provider that never calls back is a timeout, not a stale state."""
    proof = object.__new__(overlay.Proof)

    async def stub_state():
        return {"calls": []}

    proof.stub_state = stub_state
    seen, calls = await proof.wait_for_provider_call(timeout=0.1)
    assert not seen
    assert calls == []
