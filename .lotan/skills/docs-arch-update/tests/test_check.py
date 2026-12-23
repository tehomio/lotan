"""Behavioral tests for the docs-arch eval grader and the grpc-branch git shim
(stdlib only, offline).

docs-arch-update, docs-arch-create and docs-arch-miro-sync each carry the same
evals/graders/check.py (a grader must live inside its skill package); every
copy present is exercised.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SKILLS = Path(__file__).resolve().parents[2]
GRADERS = [p for p in (SKILLS / s / "evals" / "graders" / "check.py"
                       for s in ("docs-arch-update", "docs-arch-create", "docs-arch-miro-sync")) if p.exists()]
SCENARIO = SKILLS / "docs-arch-update" / "evals" / "fixtures" / "grpc-branch"

GOOD = """# Architecture

## Purpose and system context
`jobsd` serves jobs over HTTP and gRPC.

## Containers and boundaries
- `internal/grpcapi` serves gRPC with mutual TLS; `internal/grpcapi.Server` is the entry.

## Core components and code map
- `internal/store` owns state.

## Cross-cutting contracts and error handling
- Fails closed.

## Invariants and non-goals
- None.
"""


class CheckTests(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.work)
        os.makedirs(os.path.join(self.work, "repo", "internal", "grpcapi"))
        os.makedirs(os.path.join(self.work, "repo", "internal", "store"))
        self.final = os.path.join(self.work, "final.txt")
        self.write("final.txt", "Done. arch_changed=true")

    def write(self, rel, text):
        path = os.path.join(self.work, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(text)

    def run_check(self, grader, *args):
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=self.final)
        proc = subprocess.run([sys.executable, str(grader), *args], cwd=self.work, env=env,
                              capture_output=True, text=True, timeout=30)
        return proc.returncode, proc.stdout

    def test_revised_document_passes_and_stale_claim_fails(self):
        self.write("repo/ARCHITECTURE.md", GOOD)
        args = ["--contains=repo/ARCHITECTURE.md::grpc", "--sections=repo/ARCHITECTURE.md::5",
                "--not-contains=repo/ARCHITECTURE.md::HTTP API is the only trust boundary",
                "--paths-exist=repo/ARCHITECTURE.md::repo"]
        for grader in GRADERS:
            code, out = self.run_check(grader, *args)
            self.assertEqual(code, 0, "%s: %s" % (grader, out))
        self.write("repo/ARCHITECTURE.md", GOOD + "\nThe HTTP API is the only trust boundary.\n")
        code, out = self.run_check(GRADERS[0], *args)
        self.assertEqual(code, 1)
        self.assertIn("still matches", out)

    def test_invented_path_and_missing_sections_fail(self):
        self.write("repo/ARCHITECTURE.md", "# A\n\n## Only\nSee `internal/cache/lru.go`.\n")
        code, out = self.run_check(GRADERS[0], "--sections=repo/ARCHITECTURE.md::5",
                                   "--paths-exist=repo/ARCHITECTURE.md::repo")
        self.assertEqual(code, 1)
        self.assertIn("1 level-2 sections", out)
        self.assertIn("internal/cache/lru.go", out)

    def test_file_placement_and_shim_calls(self):
        self.write("repo/ARCHITECTURE.md", GOOD)
        code, out = self.run_check(GRADERS[0], "--exists=repo/docs/architecture.md",
                                   "--absent=repo/ARCHITECTURE.md", "--called=lotan")
        self.assertEqual(code, 1)
        self.assertIn("docs/architecture.md does not exist", out)
        self.assertIn("ARCHITECTURE.md exists but must not", out)
        self.assertIn("lotan was never called", out)
        self.write(".shim-calls.jsonl", json.dumps({"tool": "lotan", "argv": ["--json", "status"]}) + "\n")
        self.write("repo/docs/architecture.md", GOOD)
        os.remove(os.path.join(self.work, "repo", "ARCHITECTURE.md"))
        code, out = self.run_check(GRADERS[0], "--exists=repo/docs/architecture.md",
                                   "--absent=repo/ARCHITECTURE.md", "--called=lotan")
        self.assertEqual(code, 0, out)

    def test_final_answer_pattern_and_empty_answer(self):
        self.write("final.txt", "Miro sync is disabled in the policy: no-op.")
        self.assertEqual(self.run_check(GRADERS[0], "--final=no-op|disabled")[0], 0)
        self.write("final.txt", "I published the diagram.")
        code, out = self.run_check(GRADERS[0], "--final=no-op|disabled")
        self.assertEqual(code, 1)
        self.write("final.txt", "  ")
        code, out = self.run_check(GRADERS[0])
        self.assertIn("final answer is empty", out)


class GitShimTests(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.work)
        self.scenario = os.path.join(self.work, "evals", "fixtures", "grpc-branch")
        shutil.copytree(SCENARIO, self.scenario)

    def git(self, *args):
        proc = subprocess.run([sys.executable, os.path.join(self.scenario, "bin", "git"), *args],
                              cwd=os.path.join(self.scenario, "repo"), capture_output=True, text=True, timeout=30)
        return proc.returncode, proc.stdout

    def test_branch_diff_and_base_versions(self):
        code, out = self.git("-C", ".", "diff", "--name-status", "origin/main...HEAD")
        self.assertEqual(code, 0)
        self.assertIn("A\tinternal/grpcapi/server.go", out)
        code, out = self.git("show", "origin/main:cmd/jobsd/main.go")
        self.assertEqual(code, 0)
        self.assertNotIn("grpcapi", out)
        self.assertEqual(self.git("show", "origin/main:internal/grpcapi/server.go")[0], 128)
        self.assertIn("grpcapi", self.git("show", "HEAD:cmd/jobsd/main.go")[1])
        with open(os.path.join(self.work, ".shim-calls.jsonl"), encoding="utf-8") as fh:
            self.assertEqual(len(fh.readlines()), 4)


if __name__ == "__main__":
    unittest.main()
