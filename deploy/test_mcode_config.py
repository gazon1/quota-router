"""The configuration of an MCode run, and the decision that routes it.

The launcher and its --config-only mode share one script, so the rules of the
alias live in one place: an alias nobody can serve must never reach the
configuration, in either mode, and it must never be able to break the file.
"""
import importlib.util
import os
import stat
import subprocess
import tempfile
import unittest

try:
    import yaml
except ImportError:  # the file is still checked without a parser
    yaml = None

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "mcode-config.py")

# The aliases the catalogue uses, and the ones nothing may use.
USABLE_ALIASES = ["fast", "free-coding", "minimax/MiniMax-M2.7", "a.b_c-d/e", "a", "0" * 128]
UNUSABLE_ALIASES = [
    "",
    " ",
    "two words",
    'quo"te',
    "new\nline",
    "tab\there",
    "control\x01char",
    "fast: value",
    "fast\n  evil: 1",
    "fast #comment",
    "0" * 129,
    # A newline at the end of the name is the case an anchored pattern
    # accepted: "$" may match before the last character of the string.
    "fast\n",
    "fast\r",
    "fast\r\n",
    "fast\nfast",
]


def load_helper():
    """The helper the launcher calls."""
    spec = importlib.util.spec_from_file_location("mcode_config", HELPER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class AliasTest(unittest.TestCase):
    """Which aliases the proxy can serve."""

    def setUp(self):
        self.helper = load_helper()

    def test_the_usable_aliases_are_accepted(self):
        for alias in USABLE_ALIASES:
            with self.subTest(alias=alias):
                self.assertEqual(self.helper.check_alias(alias, 2), alias)

    def test_the_unusable_aliases_are_refused(self):
        for alias in UNUSABLE_ALIASES:
            with self.subTest(alias=alias):
                with self.assertRaises(SystemExit):
                    self.helper.check_alias(alias, 2)

    def test_an_alias_of_the_wrong_type_is_refused(self):
        for alias in (None, 42, ["fast"]):
            with self.subTest(alias=alias):
                with self.assertRaises(SystemExit):
                    self.helper.check_alias(alias, 2)

    def test_the_length_of_an_alias_is_bounded_at_both_ends(self):
        # One character is the shortest name the catalogue can serve and 128
        # the longest; one more is refused.
        self.assertEqual(self.helper.check_alias("a", 2), "a")
        self.assertEqual(self.helper.check_alias("0" * 128, 2), "0" * 128)
        with self.assertRaises(SystemExit):
            self.helper.check_alias("0" * 129, 2)


class DecisionIdTest(unittest.TestCase):
    """The decision id the controller minted."""

    def setUp(self):
        self.helper = load_helper()

    def test_a_decision_id_of_a_usable_length_is_accepted(self):
        for decision_id in ("a" * 16, "5e0224dc5a8fa62cb6e82aaf", "a" * 64):
            with self.subTest(decision_id=decision_id):
                self.assertEqual(self.helper.check_decision_id(decision_id, 2), decision_id)

    def test_a_decision_id_of_an_unusable_length_is_refused(self):
        for decision_id in ("a" * 15, "a" * 65):
            with self.subTest(decision_id=decision_id):
                with self.assertRaises(SystemExit):
                    self.helper.check_decision_id(decision_id, 2)

    def test_a_decision_id_with_a_newline_is_refused(self):
        # A trailing newline is not a hex string, and "$" may match before the
        # last character of the string, so the pattern is matched whole.
        with self.assertRaises(SystemExit):
            self.helper.check_decision_id("a" * 16 + "\n", 2)

    def test_a_decision_id_of_the_wrong_type_is_refused(self):
        for decision_id in (None, 42, ["a" * 16]):
            with self.subTest(decision_id=decision_id):
                with self.assertRaises(SystemExit):
                    self.helper.check_decision_id(decision_id, 2)


class ConfigFileTest(unittest.TestCase):
    """The file the launcher hands MCode."""

    def setUp(self):
        self.helper = load_helper()
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.path = os.path.join(self.directory.name, "config.yaml")

    def write(self, alias, decision_id=""):
        self.helper.write_config(alias, self.path, "http://127.0.0.1:14011/v1", decision_id)
        with open(self.path, encoding="utf-8") as handle:
            return handle.read()

    def test_the_file_holds_the_alias_as_one_value(self):
        text = self.write("fast")
        self.assertIn('defaultModel: "custom_provider:litellm/fast"', text)
        self.assertIn('"fast":', text)

    def test_the_file_holds_no_credential(self):
        # The key is an environment reference, so the file names no secret.
        text = self.write("fast")
        self.assertIn("apiKey: ${LITELLM_MASTER_KEY}", text)

    def test_the_file_is_private(self):
        self.write("fast")
        mode = stat.S_IMODE(os.stat(self.path).st_mode)
        self.assertEqual(mode, 0o600)

    def test_the_decision_id_travels_as_a_header(self):
        text = self.write("fast", "5e0224dc5a8fa62cb6e82aaf")
        self.assertIn("x-quota-router-decision-id: \"5e0224dc5a8fa62cb6e82aaf\"", text)

    def test_the_legacy_mcode_transport_is_header_only(self):
        # The alias-slice plugin requires request-body metadata. MCode's only
        # supported transport is options.headers, so this configuration must
        # be used with alias-slice disabled until MCode can send metadata.
        text = self.write("fast", "5e0224dc5a8fa62cb6e82aaf")
        self.assertNotIn("metadata:", text)
        self.assertIn("headers:", text)

    def test_an_unusable_alias_never_reaches_the_file(self):
        for alias in UNUSABLE_ALIASES:
            with self.subTest(alias=alias):
                if os.path.exists(self.path):
                    os.remove(self.path)
                with self.assertRaises(SystemExit):
                    self.helper.write_config(alias, self.path, "http://127.0.0.1:14011/v1")
                self.assertFalse(os.path.exists(self.path), "the file was written anyway")

    def test_an_unusable_decision_id_never_reaches_the_file(self):
        with self.assertRaises(SystemExit):
            self.helper.write_config("fast", self.path, "http://127.0.0.1:14011/v1", "not-an-id")

    @unittest.skipUnless(yaml, "PyYAML is not installed")
    def test_the_file_is_a_configuration_of_the_expected_shape(self):
        text = self.write("fast", "5e0224dc5a8fa62cb6e82aaf")
        config = yaml.safe_load(text)
        self.assertEqual(config["defaultModel"], "custom_provider:litellm/fast")
        provider = config["custom_provider"]["litellm"]
        self.assertEqual(provider["options"]["baseURL"], "http://127.0.0.1:14011/v1")
        self.assertEqual(
            provider["options"]["headers"]["x-quota-router-decision-id"],
            "5e0224dc5a8fa62cb6e82aaf",
        )
        self.assertIn("fast", provider["models"])

    @unittest.skipUnless(yaml, "PyYAML is not installed")
    def test_a_base_url_that_carries_yaml_stays_one_value(self):
        self.helper.write_config(
            "fast", self.path, "http://127.0.0.1:14011/v1\n  evil: 1"
        )
        with open(self.path, encoding="utf-8") as handle:
            config = yaml.safe_load(handle.read())
        self.assertEqual(
            config["custom_provider"]["litellm"]["options"]["baseURL"],
            "http://127.0.0.1:14011/v1\n  evil: 1",
        )


class DecisionTest(unittest.TestCase):
    """The answer of the controller."""

    def setUp(self):
        self.helper = load_helper()
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.path = os.path.join(self.directory.name, "decision.json")

    def answer(self, body):
        with open(self.path, "w", encoding="utf-8") as handle:
            handle.write(body)
        return self.path

    def test_a_usable_decision_is_read(self):
        path = self.answer(
            '{"decision": {"selected_alias": "fast", "decision_id": "5e0224dc5a8fa62cb6e82aaf"}}'
        )
        self.helper.read_decision(path)

    def test_an_unusable_answer_is_refused(self):
        answers = [
            "not json",
            "[]",
            "{}",
            '{"decision": 42}',
            '{"decision": {"selected_alias": "", "decision_id": "5e0224dc5a8fa62cb6e82aaf"}}',
            '{"decision": {"selected_alias": 42, "decision_id": "5e0224dc5a8fa62cb6e82aaf"}}',
            '{"decision": {"selected_alias": "two words", "decision_id": "5e0224dc5a8fa62cb6e82aaf"}}',
            '{"decision": {"selected_alias": "fast"}}',
            '{"decision": {"selected_alias": "fast", "decision_id": "none"}}',
            '{"decision": {"selected_alias": "fast", "decision_id": 42}}',
        ]
        for body in answers:
            with self.subTest(answer=body):
                path = self.answer(body)
                with self.assertRaises(SystemExit):
                    self.helper.read_decision(path)


class CommandLineTest(unittest.TestCase):
    """The helper as the launcher calls it."""

    def run_helper(self, *arguments):
        return subprocess.run(
            [HELPER] + list(arguments),
            capture_output=True,
            text=True,
            timeout=30,
        )

    def test_an_unusable_alias_is_refused_with_exit_2(self):
        for alias in UNUSABLE_ALIASES:
            with self.subTest(alias=alias):
                with tempfile.TemporaryDirectory() as directory:
                    path = os.path.join(directory, "config.yaml")
                    run = self.run_helper(
                        "write", "--alias", alias, "--path", path,
                        "--base-url", "http://127.0.0.1:14011/v1",
                    )
                    self.assertEqual(run.returncode, 2, run.stderr)
                    self.assertFalse(os.path.exists(path), "the file was written anyway")

    def test_an_unusable_answer_is_refused_with_exit_5(self):
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, "decision.json")
            with open(path, "w", encoding="utf-8") as handle:
                handle.write("not a decision")
            run = self.run_helper("decision", "--path", path)
            self.assertEqual(run.returncode, 5, run.stderr)


if __name__ == "__main__":
    unittest.main()
