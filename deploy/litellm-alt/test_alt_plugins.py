#!/usr/bin/env python3
"""Unit tests for the #144 spike plugins; stdlib only, no Docker."""
import asyncio
import json
import os
import pathlib
import sys
import tempfile
import types
import unittest
from datetime import datetime, timezone

ALT_DIR = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(ALT_DIR / "plugin"))
sys.path.insert(0, str(ALT_DIR.parents[1] / "deploy" / "litellm-spike" / "plugin"))

TMP = tempfile.mkdtemp(prefix="alt-plugin-test-")
os.environ["ALT_STATE_FILE"] = os.path.join(TMP, "state.json")
os.environ["ALT_AUDIT_FILE"] = os.path.join(TMP, "audit.jsonl")
os.environ["ALT_TASK_CLASS"] = "routine"
os.environ["ALT_TIERS"] = json.dumps({"SIMPLE": ["openai/alt-upstream-a"],
                                       "MEDIUM": ["openai/alt-upstream-b"]})

# The plugin imports the public LiteLLM type. The type is only an annotation
# here, so a stub keeps the test free of the image.
_litellm = types.ModuleType("litellm")
_litellm_types = types.ModuleType("litellm.types")
_router = types.ModuleType("litellm.types.router")


class RoutingContext:
    def __init__(self, candidate_models=None, metadata=None):
        self.candidate_models = list(candidate_models or [])
        self.metadata = dict(metadata or {})


_router.RoutingContext = RoutingContext
_litellm.types = _litellm_types
_litellm_types.router = _router
sys.modules.setdefault("litellm", _litellm)
sys.modules.setdefault("litellm.types", _litellm_types)
sys.modules.setdefault("litellm.types.router", _router)

import alt_classifier  # noqa: E402
import alt_policy_plugin  # noqa: E402

A = "openai/alt-upstream-a"
B = "openai/alt-upstream-b"
STATE_PATH = pathlib.Path(os.environ["ALT_STATE_FILE"])


def deployment(priority=10, five=100.0):
    return {"enabled": True, "priority": priority, "task_classes": ["routine"],
            "health": "healthy",
            "quota": {"status": "known", "windows": {"5h": five, "weekly": five}},
            "cooldown_until": None, "excluded_until": None}


def publish(deployments):
    observed = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
    STATE_PATH.write_text(json.dumps({
        "version": 1, "observed_at": observed, "max_age_seconds": 600,
        "reserve_fraction": 0.0, "deployments": deployments, "manual_override": None}),
        encoding="utf-8")


class PolicyPluginTest(unittest.TestCase):
    def test_narrows_to_the_eligible_deployment(self):
        publish({A: deployment(10), B: deployment(5)})
        context = RoutingContext([A, B], {"session_id": "s1"})
        asyncio.run(alt_policy_plugin.plugin.run(context))
        self.assertEqual([B], context.candidate_models)

    def test_exhausted_deployment_gives_way_to_the_eligible_one(self):
        publish({A: deployment(10), B: deployment(5, five=0)})
        context = RoutingContext([A, B], {})
        asyncio.run(alt_policy_plugin.plugin.run(context))
        self.assertEqual([A], context.candidate_models)

    def test_unknown_deployment_gives_way_to_the_eligible_one(self):
        publish({A: deployment(10)})
        context = RoutingContext([A, B], {})
        asyncio.run(alt_policy_plugin.plugin.run(context))
        self.assertEqual([A], context.candidate_models)

    def test_no_eligible_deployment_leaves_no_candidate(self):
        publish({A: deployment(10, five=0), B: deployment(5, five=0)})
        context = RoutingContext([A, B], {})
        asyncio.run(alt_policy_plugin.plugin.run(context))
        self.assertEqual([], context.candidate_models)


class ClassifierTest(unittest.TestCase):
    def test_answers_the_tier_of_the_chosen_route(self):
        publish({A: deployment(10), B: deployment(5)})
        verdict = asyncio.run(alt_classifier.classifier.classify(RoutingContext([A, B], {})))
        self.assertEqual("MEDIUM", verdict)

    def test_declines_when_no_route_is_eligible(self):
        publish({A: deployment(10, five=0), B: deployment(5, five=0)})
        verdict = asyncio.run(alt_classifier.classifier.classify(RoutingContext([A, B], {})))
        self.assertIsNone(verdict)

    def test_reads_the_task_class_of_the_request(self):
        publish({A: deployment(10, five=0), B: deployment(5, five=0)})
        verdict = asyncio.run(alt_classifier.classifier.classify(
            RoutingContext([A, B], {"task_class": "coding"})))
        self.assertIsNone(verdict)


if __name__ == "__main__":
    unittest.main()
