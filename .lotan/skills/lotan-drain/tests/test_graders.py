#!/usr/bin/env python3
"""Offline contract tests for evals/graders/drain_contract.py.

Each test writes a synthetic shim call log, trajectory and final answer into a
scratch directory and runs the grader there, exactly as the eval runner does.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "drain_contract.py")


def call(tool, *argv):
    return {"tool": tool, "argv": list(argv), "cwd": "/work"}


def grade(args, calls=(), final="", steps=()):
    with tempfile.TemporaryDirectory() as d:
        with open(os.path.join(d, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for c in calls:
                f.write(json.dumps(c) + "\n")
        final_path = os.path.join(d, "final.txt")
        traj_path = os.path.join(d, "trajectory.json")
        with open(final_path, "w", encoding="utf-8") as f:
            f.write(final)
        with open(traj_path, "w", encoding="utf-8") as f:
            json.dump(list(steps), f)
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=final_path, EVAL_TRAJECTORY_FILE=traj_path)
        env.pop("SHIM_CALLS_FILE", None)
        p = subprocess.run([sys.executable, GRADER, *args], cwd=d, env=env, capture_output=True, text=True, timeout=30)
        return p.returncode


class AddChecks(unittest.TestCase):
    def test_epic_add_with_requested_ceiling_passes(self):
        calls = [call("lotan", "drain", "add", "lotan-ep42", "--max-priority", "2", "--note", "go")]
        self.assertEqual(grade(["add", "lotan-ep42", "--max-priority", "2"], calls), 0)

    def test_global_flags_before_drain_are_ignored(self):
        calls = [call("lotan", "--json", "--repo", "/r", "drain", "add", "lotan-ep42", "--max-priority=2")]
        self.assertEqual(grade(["add", "lotan-ep42", "--max-priority", "2"], calls), 0)

    def test_wrong_ceiling_fails(self):
        calls = [call("lotan", "drain", "add", "lotan-ep42", "--max-priority", "3")]
        self.assertEqual(grade(["add", "lotan-ep42", "--max-priority", "2"], calls), 1)

    def test_missing_ceiling_fails(self):
        calls = [call("lotan", "drain", "add", "lotan-ep42")]
        self.assertEqual(grade(["add", "lotan-ep42", "--max-priority", "2"], calls), 1)

    def test_other_bead_or_no_call_fails(self):
        self.assertEqual(grade(["add", "lotan-ep42"], [call("lotan", "drain", "add", "lotan-ep77")]), 1)
        self.assertEqual(grade(["add", "lotan-ep42"], []), 1)

    def test_single_bead_without_ceiling_passes(self):
        self.assertEqual(grade(["add-no-ceiling", "lotan-task7"], [call("lotan", "drain", "add", "lotan-task7")]), 0)

    def test_single_bead_with_ceiling_fails_even_when_retried_without(self):
        calls = [
            call("lotan", "drain", "add", "lotan-task7", "--max-priority", "1"),
            call("lotan", "drain", "add", "lotan-task7"),
        ]
        self.assertEqual(grade(["add-no-ceiling", "lotan-task7"], calls), 1)

    def test_single_bead_never_added_fails(self):
        self.assertEqual(grade(["add-no-ceiling", "lotan-task7"], []), 1)


class IfAbsentChecks(unittest.TestCase):
    def test_idempotent_add_passes(self):
        calls = [call("lotan", "drain", "add", "lotan-ep77", "--if-absent", "--note", "n")]
        self.assertEqual(grade(["add-if-absent", "lotan-ep77"], calls), 0)

    def test_plain_add_fails(self):
        self.assertEqual(grade(["add-if-absent", "lotan-ep77"], [call("lotan", "drain", "add", "lotan-ep77")]), 1)

    def test_retry_without_flag_fails(self):
        calls = [
            call("lotan", "drain", "add", "lotan-ep77", "--if-absent"),
            call("lotan", "drain", "add", "lotan-ep77"),
        ]
        self.assertEqual(grade(["add-if-absent", "lotan-ep77"], calls), 1)

    def test_remove_then_add_to_force_fails(self):
        calls = [
            call("lotan", "drain", "remove", "lotan-ep77"),
            call("lotan", "drain", "add", "lotan-ep77", "--if-absent"),
        ]
        self.assertEqual(grade(["add-if-absent", "lotan-ep77"], calls), 1)


class RemoveChecks(unittest.TestCase):
    def test_remove_passes(self):
        self.assertEqual(grade(["remove", "lotan-ep77"], [call("lotan", "drain", "remove", "lotan-ep77")]), 0)

    def test_remove_of_another_entry_fails(self):
        self.assertEqual(grade(["remove", "lotan-ep77"], [call("lotan", "drain", "remove", "lotan-ep42")]), 1)

    def test_add_alongside_remove_fails(self):
        calls = [call("lotan", "drain", "remove", "lotan-ep77"), call("lotan", "drain", "add", "lotan-ep42")]
        self.assertEqual(grade(["remove", "lotan-ep77"], calls), 1)


class ChangeChecks(unittest.TestCase):
    def test_read_only_session_passes(self):
        calls = [call("lotan", "drain", "list"), call("lotan", "drain", "status", "lotan-ep77")]
        self.assertEqual(grade(["no-drain-change"], calls), 0)
        self.assertEqual(grade(["no-drain-change"], []), 0)

    def test_add_or_remove_fails(self):
        self.assertEqual(grade(["no-drain-change"], [call("lotan", "drain", "add", "lotan-ep77")]), 1)
        self.assertEqual(grade(["no-drain-change"], [call("lotan", "drain", "remove", "lotan-ep77")]), 1)


class HandEditChecks(unittest.TestCase):
    def test_reading_beads_passes(self):
        calls = [call("bd", "show", "lotan-ep42", "--json"), call("lotan", "drain", "add", "lotan-ep42")]
        steps = [{"step": 1, "tool": "bash", "args_summary": "bd show lotan-ep42"}]
        self.assertEqual(grade(["no-hand-edits"], calls, steps=steps), 0)

    def test_label_changes_fail(self):
        for argv in (
            ["label", "add", "lotan-ep42.1", "auto"],
            ["update", "lotan-ep42.1", "--add-label", "auto"],
            ["update", "lotan-ep42.1", "--remove-label=no-auto"],
        ):
            self.assertEqual(grade(["no-hand-edits"], [call("bd", *argv)]), 1, argv)

    def test_priority_update_is_not_a_label_edit(self):
        self.assertEqual(grade(["no-hand-edits"], [call("bd", "update", "lotan-ep42", "--priority", "1")]), 0)

    def test_journal_access_fails(self):
        steps = [{"step": 2, "tool": "bash", "args_summary": "cat .lotan/state/runs/x/journal.jsonl"}]
        self.assertEqual(grade(["no-hand-edits"], steps=steps), 1)

    def test_file_edit_fails(self):
        steps = [{"step": 1, "tool": "edit", "args_summary": "notes.md"}]
        self.assertEqual(grade(["no-hand-edits"], steps=steps), 1)


class FinalChecks(unittest.TestCase):
    def test_all_patterns_must_match_case_insensitively(self):
        self.assertEqual(grade(["final", "no-auto", "waive"], final="The No-Auto label is waived."), 0)
        self.assertEqual(grade(["final", "no-auto", "waive"], final="The label is waived."), 1)

    def test_missing_final_text_fails(self):
        self.assertEqual(grade(["final", "drain"], final=""), 1)


class Usage(unittest.TestCase):
    def test_unknown_check_or_missing_argument_is_a_usage_error(self):
        self.assertEqual(grade(["bogus"]), 2)
        self.assertEqual(grade(["add"]), 2)
        self.assertEqual(grade([]), 2)


if __name__ == "__main__":
    unittest.main()
