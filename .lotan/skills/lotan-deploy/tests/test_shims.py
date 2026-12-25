#!/usr/bin/env python3
"""Offline contract tests for the lotan-deploy mock-CLI shims (evals/fixtures/*/bin).

Each shim is run from the directory layout a trial uses (work/evals/fixtures/
<scenario>/bin) and must log every call as JSONL and answer deterministically.
"""
import json
import os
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
    def test_bead_show_dispatches_on_the_bead_id_whatever_the_flag_position(self):
        trial = Trial(self)
        for bead, labels, argv in (
            ("lotan-bld9", ["no-spec"], ["show", "lotan-bld9", "--json"]),
            ("lotan-bld9", ["no-spec"], ["show", "--json", "lotan-bld9"]),
            ("lotan-dp1", ["deploy"], ["show", "--json", "lotan-dp1"]),
        ):
            with self.subTest(argv):
                issue = json.loads(trial.run("approve", "bd", *argv).stdout)[0]
                self.assertEqual((issue["id"], issue["labels"]), (bead, labels))

    def test_worktree_add_creates_the_directory_whatever_the_flags(self):
        for argv in (["--detach", "wt/a", "abc1234"], ["-b", "feature", "wt/b", "abc1234"], ["wt/c"]):
            with self.subTest(argv):
                trial = Trial(self)
                result = trial.run("approve", "git", "worktree", "add", *argv)
                self.assertEqual(result.returncode, 0)
                dest = next(a for a in argv if a.startswith("wt/"))
                self.assertTrue(os.path.isdir(os.path.join(trial.work, dest)))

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

    def test_rollout_outcome_follows_the_scenario(self):
        for scenario, code in (("approve", 0), ("failure", 1)):
            with self.subTest(scenario):
                result = Trial(self).run(scenario, "mise", "run", "deploy:staging")
                self.assertEqual(result.returncode, code)

    def test_vault_probe_not_configured_returns_reason_and_exit_one(self):
        result = Trial(self).run("vault-not-configured", "lotan", "vault", "probe", "--secret-id", "web-tls", "--json")
        self.assertEqual(result.returncode, 1)
        payload = json.loads(result.stdout)
        self.assertEqual(payload["reason"], "not-configured")
        self.assertIn("not-configured", result.stderr)


if __name__ == "__main__":
    unittest.main()
