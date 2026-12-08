"""RoutingPlugin for the #144 comparison spike: the #137 policy, without the poller.

The pure decision order comes from the #137 spike (spike_policy), so the
control and the alternative are judged by the same rules. This wrapper is
stateless on purpose: the complexity router deep-copies its own configuration
(the plugin instances included) when the deployment is loaded, so a plugin that
holds a lock cannot be installed there.
"""
from __future__ import annotations

import json
import os
import time

from litellm.types.router import RoutingContext

from spike_policy import evaluate, parse_state

STATE_FILE = os.environ.get("ALT_STATE_FILE", "/alt-out/state.json")
AUDIT_FILE = os.environ.get("ALT_AUDIT_FILE", "/alt-out/audit.jsonl")
TASK_CLASS = os.environ.get("ALT_TASK_CLASS", "routine")


def _state() -> dict:
    with open(STATE_FILE, encoding="utf-8") as handle:
        return parse_state(json.load(handle))


def _audit(record: dict) -> None:
    try:
        with open(AUDIT_FILE, "a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
    except OSError:
        pass


class AltPolicyPlugin:
    """Narrows the candidate set to the one deployment the policy allows."""

    async def run(self, context: RoutingContext) -> RoutingContext:
        started = time.time()
        candidates = list(context.candidate_models)
        metadata = context.metadata or {}
        task_class = metadata.get("task_class")
        task_class = task_class if isinstance(task_class, str) and task_class else TASK_CLASS
        session_id = metadata.get("session_id")
        session_id = session_id if isinstance(session_id, str) else None
        if not candidates:
            # A request the plugin cannot filter is refused, not served: a
            # request that names a deployment instead of a model group reaches
            # the plugin with no candidates.
            _audit({"kind": "plugin", "started": started, "candidates": candidates,
                    "selected": None, "reasons": ["empty_candidates"],
                    "task_class": task_class, "session_id": session_id})
            raise ValueError("the request named no model group to filter")
        try:
            decision = evaluate(_state(), candidates, task_class, None, session_id=session_id)
        except Exception as exc:  # noqa: BLE001 - a broken snapshot must fail closed
            decision = {"selected": None, "eligible": [], "rejected": {},
                        "reasons": [type(exc).__name__]}
        context.candidate_models = [decision["selected"]] if decision["selected"] else []
        _audit({"kind": "plugin", "started": started, "candidates": candidates,
                "selected": decision["selected"], "reasons": decision["reasons"],
                "task_class": task_class, "session_id": session_id})
        return context


plugin = AltPolicyPlugin()
