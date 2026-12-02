"""The smoke script must not spend the operator's subscription quota.

Command Code's paid models bill the subscription, which has a weekly quota; the
free tier is marked by the provider's own ":free" suffix on the model id. The
smoke script drives the paid models for the Anthropic-shaped routes, so without
a guard a plain smoke run spends the quota of the person who runs it.

These tests drive the guard of the script itself.
"""
import importlib.util
import os
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPT = os.path.join(REPO, "docs", "fixtures", "smoke", "probe_providers.py")

spec = importlib.util.spec_from_file_location("probe_providers", SCRIPT)
probe = importlib.util.module_from_spec(spec)
spec.loader.exec_module(probe)


class PaidModelTest(unittest.TestCase):
    """Which models the subscription pays for."""

    def test_the_free_tier_is_recognised(self):
        self.assertFalse(probe.is_paid_model("stealth/glyph-cluster:free"))
        self.assertFalse(probe.is_paid_model("recursive/flint-v1.0:free"))
        # Our own prefix carries no meaning for the tier.
        self.assertFalse(probe.is_paid_model("commandcode/stealth/glyph-cluster:free"))

    def test_a_paid_model_is_recognised(self):
        self.assertTrue(probe.is_paid_model("deepseek/deepseek-v4.1-flash"))
        self.assertTrue(probe.is_paid_model("commandcode/deepseek-v4.1-flash"))
        self.assertTrue(probe.is_paid_model("claude-sonnet-5"))

    def test_a_paid_model_is_refused_by_default(self):
        self.assertIsNone(probe.paid_refusal("stealth/glyph-cluster:free"))
        reason = probe.paid_refusal("deepseek/deepseek-v4.1-flash")
        self.assertIsNotNone(reason)
        self.assertIn("weekly", reason)

    def test_the_operator_can_opt_in(self):
        allowed = probe.ALLOW_PAID_MODELS
        probe.ALLOW_PAID_MODELS = True
        try:
            self.assertIsNone(probe.paid_refusal("deepseek/deepseek-v4.1-flash"))
        finally:
            probe.ALLOW_PAID_MODELS = allowed


class PaidCaseGuardTest(unittest.TestCase):
    """Every case that would drive a paid model asks the guard first."""

    def setUp(self):
        with open(SCRIPT, encoding="utf-8") as handle:
            self.source = handle.read()

    def test_the_opt_in_is_off_by_default(self):
        self.assertIn(
            'os.environ.get("QUOTA_ROUTER_ALLOW_PAID_MODELS", "0") == "1"', self.source
        )

    def test_the_paid_cases_are_guarded(self):
        for model in (
            "CC_ANTHROPIC_MODEL",
            "CC_MESSAGES_ONLY_MODEL",
            "CC_LITELLM_MESSAGES_MODEL",
            "CC_OPENAI_MODEL",
        ):
            self.assertIn(f"paid_refusal({model})", self.source, model)

    def test_a_skipped_case_is_not_a_pass(self):
        # The verdict of a case that did not run says so, and the run says it
        # out loud: "all expectations held" must not hide a case that is absent.
        self.assertIn('"verdict": "SKIPPED"', self.source)
        self.assertIn("SKIPPED and not verified", self.source)


if __name__ == "__main__":
    unittest.main()
