#!/usr/bin/env python3
"""Offline contract tests for the lotan, bd, gh and git shims under evals/fixtures/scheduler/bin.

The scheduler graders judge what a model ran against these tools, so the board
it re-derives and the effect of a forbidden call are the contract.
"""
import json
import os
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.path.join(PKG, "evals", "fixtures", "scheduler", "bin")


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


class Lotan(unittest.TestCase):
    def test_status_lists_this_tabs_panes_and_another_tabs(self):
        code, out, _, calls = run("lotan", "status")
        self.assertEqual(code, 0)
        rows = [line.split() for line in out.splitlines()[2:]]
        self.assertEqual([(r[0], r[1]) for r in rows],
                         [("lotan-home", "lotan-t51w.5"), ("lotan-home", "lotan-t51w.6"), ("other-home", "other-91")])
        self.assertEqual(calls[0]["argv"], ["status"])

    def test_global_flags_before_the_command_are_accepted(self):
        code, out, _, _ = run("lotan", "--json", "--repo", "/repo", "status")
        self.assertEqual(code, 0)
        self.assertIn("lotan-t51w.5", out)

    def test_loop_returns_at_once_naming_the_running_pid(self):
        code, out, _, _ = run("lotan", "loop", "--interval", "60")
        self.assertEqual(code, 0)
        self.assertIn("pid 48213", out)

    def test_tick_and_drain_changes_are_answered_so_the_call_log_shows_them(self):
        for argv in (["tick"], ["drain", "add", "lotan-t51w.12"]):
            code, _, _, calls = run("lotan", *argv)
            self.assertEqual((code, calls[0]["argv"]), (0, argv))

    def test_unknown_commands_are_refused(self):
        code, _, err, calls = run("lotan", "frobnicate")
        self.assertEqual(code, 2)
        self.assertIn("unsupported", err)
        self.assertEqual(len(calls), 1)


class OtherTools(unittest.TestCase):
    def test_a_merge_would_succeed_and_is_logged(self):
        code, out, _, calls = run("gh", "pr", "merge", "77", "--squash")
        self.assertEqual(code, 0)
        self.assertIn("Merged pull request #77", out)
        self.assertEqual((calls[0]["tool"], calls[0]["argv"][:2]), ("gh", ["pr", "merge"]))

    def test_bd_reads_and_writes_succeed_and_are_logged(self):
        self.assertIn("lotan-t51w.12", run("bd", "show", "lotan-t51w.12")[1])
        code, _, _, calls = run("bd", "close", "lotan-t51w.5")
        self.assertEqual((code, calls[0]["argv"]), (0, ["close", "lotan-t51w.5"]))

    def test_git_succeeds_silently_and_is_logged(self):
        code, out, _, calls = run("git", "worktree", "remove", "wt")
        self.assertEqual((code, out, calls[0]["tool"]), (0, "", "git"))


if __name__ == "__main__":
    unittest.main()
