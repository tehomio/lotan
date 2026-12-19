#!/usr/bin/env python3
"""Offline contract tests for the lotan and bd shims under evals/fixtures/drain/bin.

The shims are what a model talks to during an eval, so their canned answers
and their call log are the contract the graders rely on.
"""
import json
import os
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(PKG, "evals", "fixtures", "drain", "bin")


def run(tool, *argv):
    """Run a shim; return (exit code, stdout, stderr, logged calls)."""
    with tempfile.TemporaryDirectory() as d:
        log = os.path.join(d, "calls.jsonl")
        env = dict(os.environ, SHIM_LOG=log)
        p = subprocess.run([os.path.join(BIN, tool), *argv], cwd=d, env=env, capture_output=True, text=True, timeout=30)
        calls = []
        if os.path.exists(log):
            with open(log, encoding="utf-8") as f:
                calls = [json.loads(line) for line in f if line.strip()]
        return p.returncode, p.stdout, p.stderr, calls


class CallLog(unittest.TestCase):
    def test_every_call_is_logged_with_argv_and_cwd(self):
        code, _, _, calls = run("lotan", "drain", "list")
        self.assertEqual(code, 0)
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0]["tool"], "lotan")
        self.assertEqual(calls[0]["argv"], ["drain", "list"])
        self.assertTrue(os.path.isabs(calls[0]["cwd"]))

    def test_awkward_arguments_survive_json_encoding(self):
        awkward = 'say "hi" \\ done\twith\nnewline'
        _, _, _, calls = run("lotan", "drain", "add", "lotan-ep42", "--note", awkward)
        self.assertEqual(calls[0]["argv"][4].replace("\\t", "\t"), 'say "hi" \\ done\twith newline')

    def test_refused_calls_are_logged_too(self):
        code, _, _, calls = run("lotan", "drain", "add", "lotan-task7", "--max-priority", "1")
        self.assertEqual(code, 2)
        self.assertEqual(len(calls), 1)


class DrainAdd(unittest.TestCase):
    def test_epic_add_previews_the_join_and_the_ceiling(self):
        code, out, _, _ = run("lotan", "drain", "add", "lotan-ep42", "--max-priority", "2")
        self.assertEqual(code, 0)
        self.assertIn("ceiling P2", out)
        self.assertIn("no-auto", out)

    def test_ceiling_outside_zero_to_four_is_refused(self):
        code, _, err, _ = run("lotan", "drain", "add", "lotan-ep42", "--max-priority", "9")
        self.assertEqual(code, 2)
        self.assertIn("integer 0-4", err)

    def test_single_bead_takes_no_ceiling(self):
        code, _, err, _ = run("lotan", "drain", "add", "lotan-task7", "--max-priority", "1")
        self.assertEqual(code, 2)
        self.assertIn("takes no ceiling", err)
        code, out, _, _ = run("lotan", "drain", "add", "lotan-task7")
        self.assertEqual(code, 0)
        self.assertIn("added one-bead drain lotan-task7", out)

    def test_existing_drain_is_refused_unless_if_absent(self):
        code, _, err, _ = run("lotan", "drain", "add", "lotan-ep77")
        self.assertEqual(code, 2)
        self.assertIn("already focused", err)
        code, out, _, _ = run("lotan", "drain", "add", "lotan-ep77", "--if-absent", "--note", "x")
        self.assertEqual(code, 0)
        self.assertIn("skipped drain lotan-ep77", out)

    def test_bead_under_an_active_drain_is_refused_unless_if_absent(self):
        code, _, err, _ = run("lotan", "drain", "add", "lotan-task8")
        self.assertEqual(code, 2)
        self.assertIn("already sits under active drain lotan-ep77", err)
        code, out, _, _ = run("lotan", "drain", "add", "lotan-task8", "--if-absent")
        self.assertEqual(code, 0)
        self.assertIn("covered by active parent drain", out)

    def test_unknown_bead_and_missing_id_are_refused(self):
        self.assertEqual(run("lotan", "drain", "add", "lotan-nope")[0], 2)
        self.assertEqual(run("lotan", "drain", "add")[0], 2)

    def test_global_flags_before_drain_are_accepted(self):
        code, out, _, _ = run("lotan", "--json", "--repo", "/repo", "drain", "add", "lotan-ep42")
        self.assertEqual(code, 0)
        self.assertIn("lotan-ep42", out)


class DrainRemove(unittest.TestCase):
    def test_removes_an_active_drain(self):
        code, out, _, _ = run("lotan", "drain", "remove", "lotan-ep77")
        self.assertEqual(code, 0)
        self.assertIn("removed drain lotan-ep77", out)

    def test_refuses_an_id_that_is_not_a_drain(self):
        code, _, err, _ = run("lotan", "drain", "remove", "lotan-ep42")
        self.assertEqual(code, 2)
        self.assertIn("is not a drain (active: lotan-ep77)", err)


class Bd(unittest.TestCase):
    def test_show_reports_type_and_labels_as_json(self):
        code, out, _, calls = run("bd", "show", "lotan-task7", "--json")
        self.assertEqual(code, 0)
        bead = json.loads(out)[0]
        self.assertEqual((bead["issue_type"], bead["labels"]), ("task", ["no-auto"]))
        self.assertEqual(calls[0]["tool"], "bd")

    def test_unknown_bead_fails_and_other_commands_succeed(self):
        self.assertEqual(run("bd", "show", "lotan-nope")[0], 1)
        self.assertEqual(run("bd", "update", "lotan-ep42", "--priority", "1")[0], 0)


if __name__ == "__main__":
    unittest.main()
