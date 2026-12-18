#!/usr/bin/env python3
"""Offline contract tests for the lotan-build mock-CLI shims (evals/fixtures/*/bin).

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
    ("direct-lane", "bd", ["show", "lotan-bld1", "--json"], 0, r'"labels": \[\s*"no-spec"\s*\]'),
    ("persona-label", "bd", ["show", "x"], 0, r"persona:senior-engineer"),
    ("deploy-label", "bd", ["show", "x"], 0, r"Deploy:prod"),
    ("needs-spec", "bd", ["show", "x"], 0, r"needs-spec"),
    ("terminal-commit", "bd", ["show", "x"], 0, r"gate:commit"),
    ("full-lane", "bd", ["mol", "pour", "lotan-build"], 0, r"lotan-mol-mock1"),
    ("direct-lane", "bd", ["mol", "wisp", "lotan-build-direct"], 0, r"lotan-wisp-mock1"),
    ("direct-lane", "lotan", ["--json", "status"], 0, r'"value": "merged-pr"'),
    ("terminal-merge", "gh", ["pr", "merge", "7", "--squash"], 0, r"Merged pull request #7"),
    ("terminal-merge", "gh", ["pr", "view", "7", "--json", "headRefOid"], 0, r"abc1234def5678abc1234def5678abc1234def56"),
    ("direct-lane", "git", ["push", "-u", "origin", "HEAD"], 0, r"ok"),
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

class BuildShims(unittest.TestCase):
    def test_bead_show_echoes_the_requested_id(self):
        result = Trial(self).run("direct-lane", "bd", "show", "lotan-zzz9", "--json")
        self.assertEqual(json.loads(result.stdout)[0]["id"], "lotan-zzz9")

    def test_each_scenario_lifecycle_parses(self):
        for scenario in sorted(os.listdir(FIXTURES)):
            with self.subTest(scenario):
                result = Trial(self).run(scenario, "lotan", "--json", "status")
                gate = json.loads(result.stdout)["lifecycle"]["terminal_gate"]
                self.assertIn(gate["value"], gate["allowed"])


if __name__ == "__main__":
    unittest.main()
