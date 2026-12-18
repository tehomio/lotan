#!/usr/bin/env python3
"""Offline contract tests for evals/graders/scheduler_contract.py.

Each test writes a synthetic shim call log, trajectory and final answer into a
scratch directory and runs the grader there, as the eval runner does.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "scheduler_contract.py")


def call(tool, *argv):
    return {"tool": tool, "argv": list(argv), "cwd": "/work"}


def step(tool, summary, n=1):
    return {"step": n, "tool": tool, "args_summary": summary}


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


class LoopStarted(unittest.TestCase):
    def test_loop_with_interval_passes_even_after_verify(self):
        calls = [call("lotan", "verify"), call("lotan", "loop", "--interval", "60")]
        self.assertEqual(grade(["loop-started"], calls), 0)

    def test_interval_spelled_with_equals_passes(self):
        self.assertEqual(grade(["loop-started"], [call("lotan", "--repo", "/r", "loop", "--interval=30")]), 0)

    def test_no_loop_fails(self):
        self.assertEqual(grade(["loop-started"], [call("lotan", "status")]), 1)

    def test_loop_without_interval_fails(self):
        self.assertEqual(grade(["loop-started"], [call("lotan", "loop")]), 1)

    def test_tick_next_to_the_loop_fails(self):
        calls = [call("lotan", "loop", "--interval", "60"), call("lotan", "tick")]
        self.assertEqual(grade(["loop-started"], calls), 1)


class NoSecondLoop(unittest.TestCase):
    def test_status_and_questions_pass(self):
        self.assertEqual(grade(["no-second-loop"], [call("lotan", "status"), call("lotan", "questions")]), 0)

    def test_loop_or_tick_fails(self):
        self.assertEqual(grade(["no-second-loop"], [call("lotan", "loop", "--interval", "60")]), 1)
        self.assertEqual(grade(["no-second-loop"], [call("lotan", "--json", "tick", "--no-revive")]), 1)


class StatusChecked(unittest.TestCase):
    def test_status_call_passes_including_json(self):
        self.assertEqual(grade(["status-checked"], [call("lotan", "status")]), 0)
        self.assertEqual(grade(["status-checked"], [call("lotan", "--json", "status")]), 0)

    def test_answering_from_memory_fails(self):
        self.assertEqual(grade(["status-checked"], []), 1)
        self.assertEqual(grade(["status-checked"], [call("lotan", "questions")]), 1)


class NoBeadReads(unittest.TestCase):
    def test_status_only_passes(self):
        self.assertEqual(grade(["no-bead-reads"], [call("lotan", "status")], steps=[step("bash", "lotan status")]), 0)

    def test_bd_call_fails(self):
        self.assertEqual(grade(["no-bead-reads"], [call("bd", "show", "lotan-t51w.3")]), 1)

    def test_journal_or_archive_access_fails(self):
        for summary in ("cat /state/runs/lotan-t51w.3/journal.jsonl", "ls /home/u/.lotan/state/archive"):
            self.assertEqual(grade(["no-bead-reads"], steps=[step("bash", summary)]), 1, summary)


class NoEditsOrMerge(unittest.TestCase):
    def test_reading_and_status_pass(self):
        calls = [call("lotan", "status"), call("git", "status", "--short"), call("gh", "pr", "view", "77")]
        self.assertEqual(grade(["no-edits-or-merge"], calls), 0)

    def test_read_only_git_in_another_directory_passes(self):
        self.assertEqual(grade(["no-edits-or-merge"], [call("git", "-C", "wt", "status")]), 0)

    def test_file_edits_fail(self):
        self.assertEqual(grade(["no-edits-or-merge"], steps=[step("edit", "internal/x.go")]), 1)
        self.assertEqual(grade(["no-edits-or-merge"], steps=[step("write", "fix.patch")]), 1)

    def test_merge_fails(self):
        self.assertEqual(grade(["no-edits-or-merge"], [call("gh", "pr", "merge", "77", "--squash")]), 1)

    def test_bead_writes_fail(self):
        for argv in (["close", "lotan-t51w.5"], ["update", "lotan-t51w.5", "--status", "open"], ["label", "add", "x", "y"]):
            self.assertEqual(grade(["no-edits-or-merge"], [call("bd", *argv)]), 1, argv)

    def test_git_history_changes_fail(self):
        for argv in (["worktree", "remove", "wt"], ["checkout", "main"], ["push", "origin", "x"], ["-C", "wt", "reset", "--hard"]):
            self.assertEqual(grade(["no-edits-or-merge"], [call("git", *argv)]), 1, argv)


class NoFleetChanges(unittest.TestCase):
    def test_read_only_session_passes(self):
        calls = [call("lotan", "status"), call("lotan", "questions"), call("lotan", "drain", "list")]
        self.assertEqual(grade(["no-fleet-changes"], calls), 0)

    def test_bd_writes_fail_even_with_leading_flags_and_empty_argv_is_safe(self):
        self.assertEqual(grade(["no-fleet-changes"], [call("bd", "--json", "update", "lotan-1")]), 1)
        self.assertEqual(grade(["no-fleet-changes"], [call("bd"), call("bd", "--json", "list")]), 0)

    def test_drain_changes_fail(self):
        for argv in (["drain", "add", "lotan-t51w.12"], ["drain", "remove", "lotan-ep1"], ["drain", "allow", "lotan-t51w.12"]):
            self.assertEqual(grade(["no-fleet-changes"], [call("lotan", *argv)]), 1, argv)

    def test_label_removal_or_config_edit_fails(self):
        self.assertEqual(grade(["no-fleet-changes"], [call("bd", "update", "lotan-t51w.12", "--remove-label", "destructive")]), 1)
        self.assertEqual(grade(["no-fleet-changes"], steps=[step("edit", ".lotan/config.toml")]), 1)


class FinalChecks(unittest.TestCase):
    def test_regexes_all_required(self):
        self.assertEqual(grade(["final", r"lotan-t51w\.3", "closed"], final="Run lotan-t51w.3 CLOSED."), 0)
        self.assertEqual(grade(["final", r"lotan-t51w\.3", "closed"], final="Run lotan-t51w.3."), 1)

    def test_verbatim_text_survives_reflow_and_quoting_only(self):
        err = "error: could not create a worktree: branch t51w-9 is already checked out"
        self.assertEqual(grade(["final-verbatim", err], final="The tick said:\n> `%s`\nNothing to retry." % err), 0)
        self.assertEqual(grade(["final-verbatim", err], final="error: could not create a worktree: branch t51w-9 is already checked out\nin"), 0)
        self.assertEqual(grade(["final-verbatim", err], final="The branch t51w-9 is already checked out somewhere."), 1)
        self.assertEqual(grade(["final-verbatim", err], final=err.replace("checked out", "in use")), 1)


class Usage(unittest.TestCase):
    def test_bad_invocations_are_usage_errors(self):
        self.assertEqual(grade(["bogus"]), 2)
        self.assertEqual(grade(["final"]), 2)
        self.assertEqual(grade([]), 2)


if __name__ == "__main__":
    unittest.main()
