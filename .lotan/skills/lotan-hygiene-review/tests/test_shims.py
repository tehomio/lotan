#!/usr/bin/env python3
"""Offline contract tests for the lotan-hygiene-review mock-CLI shims (evals/fixtures/*/bin).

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

# (scenario, tool, argv, expected exit code, regex the stdout must match)
ANSWERS = [
    ("advisory-only", "git", ["diff", "origin/main...HEAD"], 0, r"FormatStatus"),
    ("prose-test", "git", ["diff", "origin/main...HEAD"], 0, r"readme_test\.go"),
    ("real-bug", "git", ["diff", "origin/main...HEAD"], 0, r"_ = os\.WriteFile"),
    ("carry-review", "git", ["diff", "def4567890..HEAD"], 0, r"slices\.Clone"),
    ("carry-review", "git", ["diff", "origin/main...HEAD"], 0, r"min\("),
    ("advisory-only", "git", ["diff", "--name-only", "origin/main...HEAD"], 0, r"^internal/drain/format\.go$"),
    ("carry-clean", "python3", [".lotan/scripts/review_carry_forward.py", "--repo", ".", "--reviewed", "x"], 0, r'"status": "clean"'),
    ("carry-review", "python3", [".lotan/scripts/review_carry_forward.py", "--repo", ".", "--reviewed", "x"], 1, r'"conflicted_files": \["internal/drain/list\.go"\]'),
    ("advisory-only", "lotan", ["--json", "status"], 0, r"quality_gates"),
    ("advisory-only", "bd", ["show", "x"], 0, r"no-spec"),
]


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

    def test_log_override_is_honoured(self):
        scenario, tool = next(shims())
        trial = Trial(self)
        target = os.path.join(trial.work, "elsewhere.jsonl")
        shim = os.path.join(trial.work, "evals", "fixtures", scenario, "bin", tool)
        subprocess.run([shim, "x"], cwd=trial.work, env=dict(os.environ, EVAL_SHIM_LOG=target), capture_output=True, timeout=30)
        self.assertTrue(os.path.exists(target))
        self.assertEqual(trial.calls(), [])

    def test_canned_answers(self):
        for scenario, tool, argv, code, pattern in ANSWERS:
            with self.subTest(f"{scenario}: {tool} {' '.join(argv)}"):
                result = Trial(self).run(scenario, tool, *argv)
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertRegex(result.stdout + result.stderr, pattern)

    def test_unimplemented_commands_fail_loudly(self):
        for scenario, tool in shims():
            if tool in ("lotan", "gh", "mise"):
                with self.subTest(f"{scenario}/{tool}"):
                    result = Trial(self).run(scenario, tool, "definitely-not-a-command")
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("mock does not implement", result.stderr)

    def test_body_files_are_captured_in_the_log(self):
        for scenario, tool in shims():
            if tool == "python3":
                trial = Trial(self)
                note = os.path.join(trial.work, "note.md")
                with open(note, "w", encoding="utf-8") as f:
                    f.write("why: it failed\n")
                result = trial.run(scenario, tool, ".lotan/scripts/bead_tracker.py", "release", "--bead", "b", "--status", "blocked", "--note-file", note)
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertIn("why: it failed", trial.calls()[0]["body"])
                break

    def test_tracker_release_refuses_a_missing_note_file_or_bad_status(self):
        for scenario, tool in shims():
            if tool != "python3":
                continue
            with self.subTest(scenario):
                trial = Trial(self)
                script = ".lotan/scripts/bead_tracker.py"
                missing = trial.run(scenario, tool, script, "release", "--bead", "b", "--status", "open", "--note-file", "/no/such/file")
                self.assertEqual(missing.returncode, 4)
                self.assertIn("note-file-missing", missing.stdout)
                note = os.path.join(trial.work, "n.md")
                open(note, "w", encoding="utf-8").close()
                bad = trial.run(scenario, tool, script, "release", "--bead", "b", "--status", "done", "--note-file", note)
                self.assertEqual(bad.returncode, 4)
                self.assertIn("bad-status", bad.stdout)

    def test_other_python_invocations_reach_the_real_interpreter(self):
        for scenario, tool in shims():
            if tool == "python3":
                result = Trial(self).run(scenario, tool, "-c", "print(6 * 7)")
                self.assertEqual(result.stdout.strip(), "42")
                break

class HygieneShims(unittest.TestCase):
    def test_range_diff_differs_from_the_full_branch_diff(self):
        trial = Trial(self)
        full = trial.run("carry-review", "git", "diff", "origin/main...HEAD").stdout
        part = trial.run("carry-review", "git", "diff", "def4567890..HEAD").stdout
        self.assertNotEqual(full, part)

    def test_review_shims_cannot_publish(self):
        for scenario in sorted(os.listdir(FIXTURES)):
            with self.subTest(scenario):
                self.assertFalse(os.path.exists(os.path.join(FIXTURES, scenario, "bin", "gh")))


if __name__ == "__main__":
    unittest.main()
