"""The catalogue guard of the acceptance matrix.

The matrix must not spend the operator's subscription quota without being told
to, and only the catalogue knows which model a route reaches. So the
catalogue is the guard - and it has to fail closed: a catalogue that could not
be read says nothing about what a run would spend, and "nothing is known" is
not "nothing is paid".

These tests drive the helper with the six states the guard has to tell apart:
a status that is unavailable, a status with no models, a status that is not
readable, an empty catalogue, a catalogue with a paid model and a catalogue
with free models only.
"""
import importlib.util
import json
import os
import subprocess
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
HELPER = os.path.join(REPO, "deploy", "mcode", "catalogue.py")

spec = importlib.util.spec_from_file_location("catalogue", HELPER)
catalogue = importlib.util.module_from_spec(spec)
spec.loader.exec_module(catalogue)

FREE = "commandcode/stealth/glyph-cluster:free"
PAID = "commandcode/stealth/glyph-cluster"


class CatalogueParsingTest(unittest.TestCase):
    """What the guard makes of the status of the controller."""

    def status(self, document):
        return json.dumps(document)

    def test_a_status_that_could_not_be_read_is_unknown(self):
        entries, reason = catalogue.parse_status("")
        self.assertEqual(entries, [])
        self.assertIn("could not be read", reason)

    def test_a_status_with_no_models_is_unknown(self):
        entries, reason = catalogue.parse_status(self.status({"providers": []}))
        self.assertEqual(entries, [])
        self.assertIn("names no catalogue", reason)

    def test_a_status_with_empty_models_is_unknown(self):
        entries, reason = catalogue.parse_status(self.status({"models": []}))
        self.assertEqual(entries, [])
        self.assertIn("catalogue is empty", reason)

    def test_a_status_that_is_not_readable_is_unknown(self):
        entries, reason = catalogue.parse_status("this is not a status document")
        self.assertEqual(entries, [])
        self.assertIn("not readable", reason)

    def test_a_catalogue_without_a_model_is_unknown(self):
        entries, reason = catalogue.parse_status(
            self.status({"models": [{"alias": "fast"}]})
        )
        self.assertEqual(entries, [])
        self.assertIn("damaged", reason)

    def test_a_catalogue_with_a_model_is_known(self):
        entries, reason = catalogue.parse_status(
            self.status({"models": [{"alias": "free", "provider": "commandcode", "model": FREE}]})
        )
        self.assertEqual(reason, "")
        self.assertEqual(len(entries), 1)
        self.assertEqual(entries[0]["alias"], "free")


class CatalogueGuardTest(unittest.TestCase):
    """What may run, and what may not."""

    def entries(self, *models):
        return [
            {"alias": alias, "provider": provider, "model": model}
            for alias, provider, model in models
        ]

    def test_a_free_model_may_run(self):
        entries = self.entries(("free", "commandcode", FREE))
        self.assertEqual(catalogue.alias_refusal(entries, "free"), ("", ""))
        self.assertEqual(catalogue.default_refusal(entries), ("", ""))

    def test_a_paid_model_may_not_run(self):
        entries = self.entries(("paid", "commandcode", PAID))
        kind, reason = catalogue.alias_refusal(entries, "paid")
        self.assertEqual(kind, catalogue.PAID)
        self.assertIn(PAID, reason)
        kind, reason = catalogue.default_refusal(entries)
        self.assertEqual(kind, catalogue.PAID)
        self.assertIn(PAID, reason)

    def test_an_alias_the_catalogue_does_not_hold_may_not_run(self):
        entries = self.entries(("free", "commandcode", FREE))
        kind, reason = catalogue.alias_refusal(entries, "unknown")
        self.assertEqual(kind, catalogue.UNKNOWN)
        self.assertIn("unknown", reason)

    def test_a_model_of_another_provider_is_not_a_paid_model(self):
        # The quota the operator gave the matrix is the Command Code one.
        entries = self.entries(("fast", "minimax", "minimax/MiniMax-M2.7"))
        self.assertEqual(catalogue.alias_refusal(entries, "fast"), ("", ""))
        self.assertEqual(catalogue.default_refusal(entries), ("", ""))

    def test_a_model_without_a_name_is_not_a_free_model(self):
        entries = self.entries(("paid", "commandcode", ""))
        kind, _ = catalogue.alias_refusal(entries, "paid")
        self.assertEqual(kind, catalogue.PAID)


class CatalogueCommandTest(unittest.TestCase):
    """The helper as the matrix calls it."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.status_file = os.path.join(self.directory.name, "status.json")

    def write(self, text):
        with open(self.status_file, "w", encoding="utf-8") as handle:
            handle.write(text)

    def run_helper(self, *arguments):
        return subprocess.run(
            [HELPER] + list(arguments),
            capture_output=True,
            text=True,
            timeout=60,
        )

    def test_a_status_that_could_not_be_read_refuses_the_run(self):
        # The file is empty: the status was not read.
        self.write("")
        run = self.run_helper("alias", "--status", self.status_file, "fast")
        self.assertEqual(run.returncode, 1)
        self.assertIn("could not be read", run.stdout)

    def test_a_missing_status_file_refuses_the_run(self):
        run = self.run_helper("alias", "--status", os.path.join(self.directory.name, "gone"), "fast")
        self.assertEqual(run.returncode, 1)
        self.assertIn("could not be read", run.stdout)

    def test_a_status_with_empty_models_refuses_the_run(self):
        self.write(json.dumps({"models": []}))
        run = self.run_helper("default", "--status", self.status_file)
        self.assertEqual(run.returncode, 1)
        self.assertIn("catalogue is empty", run.stdout)

    def test_a_status_that_is_not_readable_refuses_the_run(self):
        self.write("not a status document")
        run = self.run_helper("default", "--status", self.status_file)
        self.assertEqual(run.returncode, 1)
        self.assertIn("not readable", run.stdout)

    def test_an_empty_catalogue_refuses_the_run(self):
        self.write(json.dumps({"models": [{"alias": "fast"}]}))
        run = self.run_helper("default", "--status", self.status_file)
        self.assertEqual(run.returncode, 1)
        self.assertIn("damaged", run.stdout)

    def test_a_catalogue_with_a_paid_model_refuses_the_default_route(self):
        self.write(json.dumps({
            "models": [
                {"alias": "free", "provider": "commandcode", "model": FREE},
                {"alias": "paid", "provider": "commandcode", "model": PAID},
            ]
        }))
        run = self.run_helper("default", "--status", self.status_file)
        self.assertEqual(run.returncode, 1)
        self.assertIn(PAID, run.stdout)
        run = self.run_helper("alias", "--status", self.status_file, "paid")
        self.assertEqual(run.returncode, 1)
        run = self.run_helper("alias", "--status", self.status_file, "free")
        self.assertEqual(run.returncode, 0, run.stdout)

    def test_a_catalogue_with_free_models_only_allows_the_run(self):
        self.write(json.dumps({
            "models": [
                {"alias": "free", "provider": "commandcode", "model": FREE},
                {"alias": "fast", "provider": "minimax", "model": "minimax/MiniMax-M2.7"},
            ]
        }))
        run = self.run_helper("default", "--status", self.status_file)
        self.assertEqual(run.returncode, 0, run.stdout)
        run = self.run_helper("alias", "--status", self.status_file, "free")
        self.assertEqual(run.returncode, 0, run.stdout)

    def test_the_opt_in_allows_a_paid_model(self):
        self.write(json.dumps({
            "models": [{"alias": "paid", "provider": "commandcode", "model": PAID}]
        }))
        run = self.run_helper("alias", "--status", self.status_file, "--allow-paid", "paid")
        self.assertEqual(run.returncode, 0, run.stdout)
        run = self.run_helper("default", "--status", self.status_file, "--allow-paid")
        self.assertEqual(run.returncode, 0, run.stdout)

    def test_the_opt_in_does_not_allow_an_unknown_model(self):
        # The word of the operator may spend a paid model. It says nothing
        # about an unknown one, so the run stays refused.
        self.write(json.dumps({
            "models": [{"alias": "free", "provider": "commandcode", "model": FREE}]
        }))
        run = self.run_helper(
            "alias", "--status", self.status_file, "--allow-paid", "unknown"
        )
        self.assertEqual(run.returncode, 1)
        self.assertIn("unknown", run.stdout)

    def test_the_opt_in_does_not_allow_an_unreadable_catalogue(self):
        self.write("")
        run = self.run_helper("default", "--status", self.status_file, "--allow-paid")
        self.assertEqual(run.returncode, 1)
        self.assertIn("could not be read", run.stdout)


class DamagedCatalogueTest(unittest.TestCase):
    """A catalogue with a broken record is unknown as a whole.

    The records are not filtered: one record that says nothing about its model
    hides what the models behind the other records are. A run that may reach
    one of them would spend quota nobody knows the price of, so the whole
    catalogue is refused - and the opt-in of the operator does not lift that
    refusal, because the word may spend a paid model, not an unknown one.
    """

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.status_file = os.path.join(self.directory.name, "status.json")

    def write(self, models):
        with open(self.status_file, "w", encoding="utf-8") as handle:
            json.dump({"models": models}, handle)

    def run_helper(self, *arguments):
        return subprocess.run(
            [HELPER] + list(arguments),
            capture_output=True,
            text=True,
            timeout=60,
        )

    def free_model(self):
        return {"alias": "free", "provider": "commandcode", "model": FREE}

    def assert_refused(self, name):
        # Both the alias and the default route are refused, with and without
        # the opt-in: a run that may reach the broken record is not allowed.
        for command in (("alias", "free"), ("default",)):
            for opt_in in ([], ["--allow-paid"]):
                with self.subTest(catalogue=name, command=command[0], opt_in=bool(opt_in)):
                    run = self.run_helper(
                        command[0], "--status", self.status_file, *opt_in, *command[1:]
                    )
                    self.assertEqual(run.returncode, 1, run.stdout)
                    self.assertIn("damaged", run.stdout)

    def test_a_free_model_next_to_a_broken_record_is_refused(self):
        self.write([self.free_model(), None])
        self.assert_refused("a null record")

    def test_a_record_without_a_provider_is_refused(self):
        self.write([self.free_model(), {"alias": "other", "model": FREE}])
        self.assert_refused("a record without a provider")

    def test_a_record_with_an_empty_model_is_refused(self):
        self.write([self.free_model(), {"alias": "other", "provider": "commandcode", "model": ""}])
        self.assert_refused("a record with an empty model")

    def test_a_record_with_the_wrong_types_is_refused(self):
        self.write([
            self.free_model(),
            {"alias": 42, "provider": "commandcode", "model": FREE},
        ])
        self.assert_refused("a record with a number as its alias")

    def test_a_record_with_an_empty_alias_is_refused(self):
        self.write([
            self.free_model(),
            {"alias": "  ", "provider": "commandcode", "model": FREE},
        ])
        self.assert_refused("a record with an empty alias")

    def test_two_records_with_the_same_alias_are_refused(self):
        self.write([
            self.free_model(),
            {"alias": "free", "provider": "commandcode", "model": FREE},
        ])
        self.assert_refused("a duplicate alias")

    def test_a_record_that_is_not_an_object_is_refused(self):
        self.write([self.free_model(), "free"])
        self.assert_refused("a record that is a name")


if __name__ == "__main__":
    unittest.main()
