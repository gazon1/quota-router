"""The result file of the acceptance matrix.

The detail of a leg carries the output of other processes, so the file has to
be written by a JSON encoder: one unparsable line would cost the whole run
its diagnostic value.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
RECORDER = os.path.join(REPO, "deploy", "mcode", "record-result.py")


class RecordResultTest(unittest.TestCase):
    """One leg, one line, and the line is always JSON."""

    def record(self, detail):
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, "matrix.jsonl")
            subprocess.run(
                [sys.executable, RECORDER, path, "leg", "PASS", detail],
                check=True,
            )
            with open(path, encoding="utf-8") as handle:
                return handle.read()

    def test_a_detail_with_quotes_and_newlines_stays_one_line(self):
        detail = 'the provider said "no"\nand the path was C:\\temp\\run'
        written = self.record(detail)
        self.assertEqual(len(written.splitlines()), 1)
        record = json.loads(written)
        self.assertEqual(record["leg"], "leg")
        self.assertEqual(record["status"], "PASS")
        self.assertEqual(record["detail"], detail)

    def test_a_detail_with_a_quote_does_not_shift_the_fields(self):
        record = json.loads(self.record('a "quoted" word'))
        self.assertEqual(record["status"], "PASS")
        self.assertEqual(record["detail"], 'a "quoted" word')


if __name__ == "__main__":
    unittest.main()
