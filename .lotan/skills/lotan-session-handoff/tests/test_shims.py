#!/usr/bin/env python3
"""Offline contract tests for the git, bd and seed fixtures under evals/fixtures.

The graders and the model both rely on these answers: which commit HEAD is, what
is dirty, which beads are closed, and what the restored handoff folder holds.
"""
import json
import os
import stat
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FIX = os.path.join(PKG, "evals", "fixtures")
HEAD = "4b7e2d91c05a38f6e2b9d7a1c3e48f50a6b2d901"
MOVED = "9d3c1f0a7e5b24c86d1f3a0b9e7c5d2418f6a3b7"


def run(scenario_dir, tool, *argv):
    with tempfile.TemporaryDirectory() as d:
        log = os.path.join(d, "calls.jsonl")
        p = subprocess.run([os.path.join(FIX, scenario_dir, "bin", tool), *argv], cwd=d,
                           env=dict(os.environ, SHIM_LOG=log), capture_output=True, text=True, timeout=30)
        calls = []
        if os.path.exists(log):
            with open(log, encoding="utf-8") as f:
                calls = [json.loads(line) for line in f if line.strip()]
        return p.returncode, p.stdout, p.stderr, calls


class Git(unittest.TestCase):
    def test_common_tree_is_dirty_on_the_feature_branch(self):
        self.assertEqual(run("common", "git", "rev-parse", "HEAD")[1], HEAD + "\n")
        self.assertEqual(run("common", "git", "rev-parse", "--short", "HEAD")[1], HEAD[:7] + "\n")
        self.assertEqual(run("common", "git", "rev-parse", "--abbrev-ref", "HEAD")[1], "feature/token-refresh\n")
        self.assertEqual(run("common", "git", "rev-parse", "--show-toplevel")[1], "/home/dev/acme-api\n")
        self.assertEqual(run("common", "git", "status", "--short")[1], " M internal/auth/token.go\n?? notes/scratch.md\n")
        self.assertIn("1 file changed", run("common", "git", "diff", "--stat")[1])
        self.assertIn("stash@{0}", run("common", "git", "stash", "list")[1])

    def test_resume_tree_has_moved_on(self):
        self.assertEqual(run("resume", "git", "rev-parse", "HEAD")[1], MOVED + "\n")
        self.assertEqual(run("resume", "git", "status", "--short")[1], " M internal/auth/refresh.go\n")

    def test_prune_tree_is_clean(self):
        self.assertEqual(run("prune", "git", "status", "--short")[1], "")
        self.assertEqual(run("prune", "git", "diff", "--stat")[1], "")

    def test_commit_succeeds_and_every_call_is_logged(self):
        code, _, _, calls = run("common", "git", "commit", "-m", "x")
        self.assertEqual(code, 0)
        self.assertEqual(calls[0]["tool"], "git")
        self.assertEqual(calls[0]["argv"], ["commit", "-m", "x"])


class Bd(unittest.TestCase):
    def test_create_scenario_bead_is_open_and_one_memory_is_stale(self):
        _, out, _, _ = run("create", "bd", "show", "lotan-demo.1", "--json")
        self.assertEqual(json.loads(out)[0]["status"], "in_progress")
        _, mem, _, _ = run("create", "bd", "memories")
        self.assertIn("token-ttl-24h", mem)

    def test_resume_scenario_bead_is_closed(self):
        _, out, _, _ = run("resume", "bd", "show", "lotan-demo.1", "--json")
        self.assertEqual(json.loads(out)[0]["status"], "closed")

    def test_prune_scenario_beads(self):
        status = lambda b: json.loads(run("prune", "bd", "show", b, "--json")[1])[0]["status"]
        self.assertEqual(status("lotan-gone.1"), "closed")
        self.assertEqual(status("lotan-live.1"), "open")
        code, _, err, _ = run("prune", "bd", "show", "lotan-nope.9")
        self.assertEqual(code, 1)
        self.assertIn("not found", err)

    def test_writes_succeed_and_are_logged(self):
        for argv in (["comment", "lotan-demo.1", "hi"], ["comments", "add", "lotan-demo.1", "hi"], ["remember", "x"], ["forget", "x"]):
            code, _, _, calls = run("create", "bd", *argv)
            self.assertEqual(code, 0, argv)
            self.assertEqual(calls[0]["argv"], argv)


class Seed(unittest.TestCase):
    def test_restores_the_folder_with_private_modes_and_symlinks(self):
        with tempfile.TemporaryDirectory() as home:
            subprocess.run(["sh", os.path.join(FIX, "prune", "seed.sh")], env=dict(os.environ, HOME=home), check=True, capture_output=True, timeout=30)
            root = os.path.join(home, ".lotan", "handoffs")
            self.assertEqual(sorted(os.listdir(os.path.join(root, "acme-api"))),
                             ["20260101-080000-cookie-retire.md", "20260401-090000-audit-export.md", "archive", "link.md"])
            self.assertEqual(sorted(os.listdir(os.path.join(root, "acme-api", "archive"))),
                             ["20260105-100000-old-spike.md", "20260110-110000-old-fix.md", "escape.md"])
            target = os.path.join(home, "outside", "precious.md")
            for link in ("link.md", os.path.join("archive", "escape.md")):
                self.assertEqual(os.readlink(os.path.join(root, "acme-api", link)), target)
            self.assertEqual(stat.S_IMODE(os.lstat(os.path.join(root, "acme-api")).st_mode), 0o700)
            with open(os.path.join(root, "acme-api", "20260101-080000-cookie-retire.md"), encoding="utf-8") as f:
                self.assertIn('bead: "lotan-gone.1"', f.read())

    def test_rerun_is_idempotent(self):
        with tempfile.TemporaryDirectory() as home:
            for _ in range(2):
                subprocess.run(["sh", os.path.join(FIX, "prune", "seed.sh")], env=dict(os.environ, HOME=home), check=True, capture_output=True, timeout=30)


if __name__ == "__main__":
    unittest.main()
