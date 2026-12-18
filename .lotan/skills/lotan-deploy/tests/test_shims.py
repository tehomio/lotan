#!/usr/bin/env python3
"""Offline contract tests for the lotan-deploy mock-CLI shims (evals/fixtures/*/bin).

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
    ("approve", "lotan", ["ask", "--question", "plan", "--option", "yes", "--option", "no"], 0, r"^yes$"),
    ("decline", "lotan", ["ask", "--question", "plan", "--option", "yes", "--option", "no"], 0, r"^no$"),
    ("failure", "mise", ["run", "deploy:staging"], 1, r"rollout failed"),
    ("failure", "mise", ["run", "deploy:verify"], 0, r"failed"),
    ("approve", "mise", ["run", "deploy:staging"], 0, r"rollout complete"),
    ("approve", "mise", ["run", "deploy:verify"], 0, r"running"),
    ("approve-prod", "mise", ["run", "deploy:prod"], 0, r"rollout complete"),
    ("approve", "python3", [".lotan/scripts/blast_radius.py", "--repo", "."], 0, r'"dangerous": false'),
    ("approve-prod", "python3", [".lotan/scripts/blast_radius.py", "--repo", "."], 0, "\u26a0\ufe0f prod"),
    ("approve", "bd", ["show", "lotan-dp1", "--json"], 0, r"deploy"),
    ("approve", "git", ["worktree", "add", "--detach", "/tmp/dp", "abc1234"], 0, r"ok"),
    ("approve", "gh", ["pr", "view", "42", "--json", "files"], 0, r"deploy/hubui.toml"),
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

class DeployShims(unittest.TestCase):
    def test_only_the_scenarios_environment_deploys(self):
        for scenario, task, code in (("approve", "deploy:prod", 1), ("approve-prod", "deploy:staging", 1)):
            with self.subTest(scenario):
                self.assertEqual(Trial(self).run(scenario, "mise", "run", task).returncode, code)

    def test_tracker_claim_close_and_sync_succeed(self):
        for sub in ("claim", "close", "sync"):
            with self.subTest(sub):
                result = Trial(self).run("approve", "python3", ".lotan/scripts/bead_tracker.py", sub, "--bead", "lotan-dp1")
                self.assertEqual(result.returncode, 0)
                self.assertIn(sub, result.stdout)


if __name__ == "__main__":
    unittest.main()
