"""The identity of a dispatch, as the proofs measure it.

A request of the deployment is one decision, one attempt and one request
identity. The proofs compare these identities across the provider, the
admission and the usage event: a dispatch that cannot be correlated with
its own usage event is a dispatch the accounting lost.
"""
from typing import Any, Dict, List, Tuple


def provider_calls(state: Dict[str, Any]) -> List[Dict[str, Any]]:
    """The calls the provider double received."""
    return list(state.get("calls") or [])


def provider_identities(state: Dict[str, Any]) -> List[Tuple[Any, Any]]:
    """The (request id, attempt) identities of the provider dispatches."""
    return [(call.get("quota_request_id"), call.get("quota_attempt"))
            for call in provider_calls(state)]


def usage_events(state: Dict[str, Any]) -> List[Dict[str, Any]]:
    """The usage events the provider double received."""
    return list(state.get("usage") or [])


def usage_identities(events: List[Dict[str, Any]]) -> List[Tuple[Any, str]]:
    """The (request id, attempt) identities of the usage events."""
    return [(event.get("request_id"), str(event.get("attempt"))) for event in events]


def admission_identities(state: Dict[str, Any]) -> List[Tuple[Any, Any]]:
    """The (request id, attempt) identities of the Controller admissions."""
    return [(admit.get("request_id"), admit.get("attempt_number"))
            for admit in (state.get("admits") or [])]


def usage_by_decision(events: List[Dict[str, Any]]) -> Dict[Any, List[Dict[str, Any]]]:
    """The usage events of every decision of the burst."""
    grouped: Dict[Any, List[Dict[str, Any]]] = {}
    for event in events:
        grouped.setdefault(event.get("decision_id"), []).append(event)
    return grouped
