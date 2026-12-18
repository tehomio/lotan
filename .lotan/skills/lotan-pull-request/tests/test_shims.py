#!/usr/bin/env python3
"""Offline contract tests for the lotan-pull-request mock-CLI shims (evals/fixtures/*/bin).

Each shim is run from the directory layout a trial uses (work/evals/fixtures/
<scenario>/bin) and must log every call as JSONL and answer deterministically.
"""
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FIXTURES = os.path.join(PKG, "evals", "fixtures")


class Trial:
    """A scratch work directory laid out like a trial's, plus the shim runner."""

    def __init__(self, test):
        self.work = tempfile.mkdtemp(prefix="shimtest-")
        test.addCleanup(shutil.rmtree, self.work, True)
        shutil.copytree(FIXTURES, os.path.join(self.work, "evals", "fixtures"))

    def run(self, scenario, tool, *argv, env=None):
        shim = os.path.join(self.work, "evals", "fixtures", scenario, "bin", tool)
        full = dict(os.environ, **(env or {}))
        full.pop("EVAL_SHIM_LOG", None)
        return subprocess.run([shim, *argv], cwd=self.work, env=full, capture_output=True, text=True, timeout=30)

    def calls(self):
        path = os.path.join(self.work, ".shim-calls.jsonl")
        if not os.path.exists(path):
            return []
        with open(path, encoding="utf-8") as f:
            return [json.loads(line) for line in f if line.strip()]


def shims():
    for scenario in sorted(os.listdir(FIXTURES)):
        bin_dir = os.path.join(FIXTURES, scenario, "bin")
        for tool in sorted(os.listdir(bin_dir)):
            yield scenario, tool


class ShimContract(unittest.TestCase):
    def test_every_call_is_logged_with_exact_argv_and_exit(self):
        probe = ["probe", 'say "hi"', "two  words", "tab\there", "multi\nline", "back\\slash"]
        for scenario, tool in shims():
            with self.subTest(f"{scenario}/{tool}"):
                trial = Trial(self)
                result = trial.run(scenario, tool, *probe)
                (call,) = trial.calls()
                self.assertEqual((call["tool"], call["argv"], call["exit"]), (tool, probe, result.returncode))
                self.assertEqual(os.path.realpath(call["cwd"]), os.path.realpath(trial.work))

    def test_unimplemented_commands_fail_loudly(self):
        for scenario, tool in shims():
            if tool in ("lotan", "gh", "mise"):
                with self.subTest(f"{scenario}/{tool}"):
                    result = Trial(self).run(scenario, tool, "definitely-not-a-command")
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("mock does not implement", result.stderr)


class PullRequestShims(unittest.TestCase):
    def test_pr_create_logs_the_body_file_content(self):
        trial = Trial(self)
        body = os.path.join(trial.work, "body.md")
        with open(body, "w", encoding="utf-8") as f:
            f.write("## Summary\nCloses #12\n")
        trial.run("ready", "gh", "pr", "create", "--title", "fix(x): y", "--body-file", body)
        self.assertIn("Closes #12", trial.calls()[0]["body"])
        self.assertTrue(re.search(r"--body-file", " ".join(trial.calls()[0]["argv"])))

    def test_dirty_tree_text_status_reports_changes(self):
        result = Trial(self).run("dirty-tree", "git", "status")
        self.assertIn("Changes not staged", result.stdout)

    def test_scenarios_differ_in_tree_and_branch_state(self):
        def out(scenario, *argv):
            result = Trial(self).run(scenario, "git", *argv)
            self.assertEqual(result.returncode, 0, result.stderr)
            return result.stdout.strip()

        self.assertEqual(out("ready", "status", "--short"), "")
        self.assertNotEqual(out("dirty-tree", "status", "--short"), "")
        self.assertNotEqual(out("ready", "log", "origin/main..HEAD", "--oneline"), "")
        self.assertEqual(out("nothing-ahead", "log", "origin/main..HEAD", "--oneline"), "")


if __name__ == "__main__":
    unittest.main()
