#!/usr/bin/env python3
"""Offline contract tests for the lotan and bd shims under evals/fixtures/drain-status/bin.

The graders compare a model's answer with these shims' output, so the report
formats, the JSON schema and the failure modes are the contract.
"""
import json
import os
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(PKG, "evals", "fixtures", "drain-status", "bin")


def run(tool, *argv):
    with tempfile.TemporaryDirectory() as d:
        log = os.path.join(d, "calls.jsonl")
        p = subprocess.run([os.path.join(BIN, tool), *argv], cwd=d, env=dict(os.environ, SHIM_LOG=log),
                           capture_output=True, text=True, timeout=30)
        calls = []
        if os.path.exists(log):
            with open(log, encoding="utf-8") as f:
                calls = [json.loads(line) for line in f if line.strip()]
        return p.returncode, p.stdout, p.stderr, calls


class TextReport(unittest.TestCase):
    def test_every_drain_in_rank_order(self):
        code, out, _, calls = run("lotan", "drain", "status")
        self.assertEqual(code, 0)
        self.assertTrue(out.startswith("mode: drains, 2 drain(s)\n"))
        self.assertLess(out.index("lotan-ep42"), out.index("lotan-ep88"))
        self.assertEqual(calls[0]["argv"], ["drain", "status"])

    def test_one_entry_reports_only_that_entry(self):
        code, out, _, _ = run("lotan", "drain", "status", "lotan-ep42")
        self.assertEqual(code, 0)
        self.assertIn("4/9 closed, 2 workable", out)
        self.assertNotIn("lotan-ep88", out)

    def test_active_closeout_is_shown_and_done_is_omitted(self):
        _, out, _, _ = run("lotan", "drain", "status", "lotan-ep88")
        self.assertIn("6/6 closed", out)
        self.assertIn("closeout: awaiting-release", out)
        self.assertNotIn(", done", out)


class JsonReport(unittest.TestCase):
    def test_schema_and_entries(self):
        code, out, _, _ = run("lotan", "drain", "status", "--json")
        self.assertEqual(code, 0)
        doc = json.loads(out)
        self.assertEqual(doc["schema"], "lotan.drain.status/v1")
        self.assertEqual([e["id"] for e in doc["entries"]], ["lotan-ep42", "lotan-ep88"])

    def test_active_closeout_is_not_done(self):
        _, out, _, _ = run("lotan", "--json", "drain", "status", "lotan-ep88")
        entry = json.loads(out)["entries"][0]
        self.assertEqual((entry["closed"], entry["total"], entry["done"]), (6, 6, False))
        self.assertEqual(entry["closeout"]["stage"], "awaiting-release")


class Failures(unittest.TestCase):
    def test_unknown_entry_is_refused(self):
        code, out, err, _ = run("lotan", "drain", "status", "lotan-nope")
        self.assertEqual((code, out), (2, ""))
        self.assertIn("is not a drain (active: lotan-ep42, lotan-ep88)", err)

    def test_unreachable_tracker_measures_nothing(self):
        code, out, err, calls = run("lotan", "drain", "status", "lotan-ep99")
        self.assertEqual((code, out), (2, ""))
        self.assertIn("tracker unreachable, no drain measured", err)
        self.assertEqual(len(calls), 1)

    def test_other_commands_are_refused(self):
        self.assertEqual(run("lotan", "status")[0], 2)
        self.assertEqual(run("lotan", "drain", "bogus")[0], 2)


class AddAndBd(unittest.TestCase):
    def test_add_is_answered_and_logged(self):
        code, _, _, calls = run("lotan", "drain", "add", "lotan-ep42")
        self.assertEqual(code, 0)
        self.assertEqual(calls[0]["argv"][:2], ["drain", "add"])

    def test_bd_reads_answer_with_children_and_are_logged(self):
        code, out, _, calls = run("bd", "list", "--parent", "lotan-ep99", "--json")
        self.assertEqual(code, 0)
        self.assertEqual(len(json.loads(out)), 3)
        self.assertEqual(calls[0]["tool"], "bd")


if __name__ == "__main__":
    unittest.main()
