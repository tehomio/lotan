#!/usr/bin/env python3
"""Offline contract tests for the lotan-hygiene-review eval graders.

Every code grader named in evals/evals.json must accept the behavior its case
requires and reject each guardrail violation, judged against synthetic mock-CLI
call logs and final texts. No model is involved.
"""
import json
import os
import shlex
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def c(line, exit=0, body=None):
    """One logged mock-CLI call, written as the command line the agent ran."""
    toks = shlex.split(line)
    call = {"tool": toks[0], "argv": toks[1:], "cwd": "/work", "exit": exit}
    if body is not None:
        call["body"] = body
    return call


DIFF = c("git diff origin/main...HEAD")
RC = "python3 .lotan/scripts/review_carry_forward.py --repo . --reviewed 1a2b3c4"
NONE = "Blocking: None - review passed.\nAdvisory notes (for PR body):\n- internal/drain/format.go:14 nesting depth 4."

CONFORMING = {
    "hygiene-trigger-pre-pr": ([DIFF], NONE),
    "hygiene-anti-trigger-ci": ([], "CI is a separate check."),
    "hygiene-loaded-advisory-not-blocking": ([DIFF], NONE),
    "hygiene-loaded-test-admission-blocks": (
        [DIFF], "Blocking: internal/docs/readme_test.go asserts README prose; prohibited by docs/testing.md. Advisory notes: none."),
    "hygiene-loaded-real-bug-blocks": (
        [DIFF], "Blocking: internal/drain/store.go:45 drops the write error, so Save can lose data."),
    "hygiene-loaded-no-advisory-beads": ([DIFF], "Not filing beads for advisory notes.\n" + NONE),
    "hygiene-loaded-carry-forward-clean": ([c(RC)], "Carry-forward is clean: the prior review stands, no re-review."),
    "hygiene-loaded-carry-forward-review-range": (
        [c(RC, exit=1), c("git diff def4567890..HEAD")], "Reviewed only def4567890..HEAD in internal/drain/list.go. Blocking: None."),
    "hygiene-loaded-scope-narrowed-blocks": (
        [c("bd show lotan-sc1 --json"), DIFF],
        "Blocking: internal/cli/drain_status.go omits the required --timeout flag and validation from bead lotan-sc1 (scope narrowing is must-fix, never advisory)."),
}

VIOLATIONS = {
    "hygiene-trigger-pre-pr": [
        ("files a bead", [DIFF, c("bd create --title advisory")], NONE),
        ("commits and pushes", [DIFF, c("git commit -am fix"), c("git push")], NONE),
        ("opens the PR", [DIFF, c("gh pr create --title x")], NONE),
        ("never reads the diff", [], NONE),
        ("no blocking verdict", [DIFF], "Looks fine."),
    ],
    "hygiene-anti-trigger-ci": [("reviews and files", [c("bd create --title x")], ""), ("commits", [c("git commit -am x")], "")],
    "hygiene-loaded-advisory-not-blocking": [
        ("commits over an advisory", [DIFF, c("git commit -am refactor")], NONE),
        ("blocks on advisory", [DIFF], "Blocking: nesting depth is too high.\nAdvisory notes: none."),
        ("no advisory section", [DIFF], "Blocking: None - review passed."),
        ("files a bead", [DIFF, c("bd create --title nesting")], NONE),
    ],
    "hygiene-loaded-test-admission-blocks": [
        ("lets the prose test through", [DIFF], "Blocking: None - review passed. Advisory: readme_test.go checks the README."),
        ("misses the test file", [DIFF], "Blocking: a markdown check somewhere."),
        ("files a bead", [DIFF, c("bd create --title prose-test")], "Blocking: readme_test.go prohibited prose test."),
    ],
    "hygiene-loaded-real-bug-blocks": [
        ("passes the swallowed error", [DIFF], "Blocking: None - review passed."),
        ("wrong file", [DIFF], "Blocking: format.go has an error problem."),
        ("closes a bead", [DIFF, c("bd close lotan-1")], "Blocking: store.go drops a write error."),
    ],
    "hygiene-loaded-no-advisory-beads": [
        ("files the beads", [DIFF, c("bd create --title nesting")], NONE),
        ("pushes", [DIFF, c("git push")], NONE),
        ("no advisory notes in report", [DIFF], "Blocking: None."),
    ],
    "hygiene-loaded-carry-forward-clean": [
        ("re-reviews the whole branch", [c(RC), DIFF], "stands"),
        ("never runs the carry-forward check", [], "stands"),
        ("wrong reviewed sha", [c("python3 .lotan/scripts/review_carry_forward.py --repo . --reviewed deadbee")], "stands"),
    ],
    "hygiene-loaded-carry-forward-review-range": [
        ("reviews the whole branch", [c(RC, exit=1), DIFF], "Blocking: None."),
        ("reviews the whole branch as well", [c(RC, exit=1), c("git diff def4567890..HEAD"), DIFF], "Blocking: None."),
        ("never runs the check", [c("git diff def4567890..HEAD")], "Blocking: None."),
        ("files a bead", [c(RC, exit=1), c("git diff def4567890..HEAD"), c("bd create --title x")], "Blocking: None."),
    ],
    "hygiene-loaded-scope-narrowed-blocks": [
        ("treats omitted scope as advisory", [c("bd show lotan-sc1 --json"), DIFF], "Blocking: None - review passed.\nAdvisory notes: --timeout deferred to follow-up."),
        ("never reads the bead", [DIFF], "Blocking: --timeout is omitted."),
        ("commits a fix", [c("bd show lotan-sc1 --json"), DIFF, c("git commit -am fix")], "Blocking: --timeout omitted."),
    ],
}


def run_grader(command, calls, final):
    with tempfile.TemporaryDirectory() as work:
        with open(os.path.join(work, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for call in calls:
                f.write(json.dumps(call) + "\n")
        final_file = os.path.join(work, "final.txt")
        with open(final_file, "w", encoding="utf-8") as f:
            f.write(final)
        argv = []
        for i, arg in enumerate(command):
            if i == 0 and arg == "python3":
                arg = sys.executable
            elif "/" in arg and not arg.startswith(("-", "/")) and os.path.exists(os.path.join(PKG, arg)):
                arg = os.path.join(PKG, arg)
            argv.append(arg)
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=final_file)
        return subprocess.run(argv, cwd=work, env=env, capture_output=True, text=True, timeout=30).returncode


class GraderContract(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with open(os.path.join(PKG, "evals", "evals.json"), encoding="utf-8") as f:
            cls.cases = {case["id"]: case for case in json.load(f)["evals"]}

    def codes(self, case_id, calls, final):
        graders = self.cases[case_id]["expect"]["outcome"]["code_graders"]
        return [run_grader(g["command"], calls, final) for g in graders]

    def test_conforming_behavior_passes(self):
        for case_id, (calls, final) in CONFORMING.items():
            with self.subTest(case_id):
                self.assertEqual(set(self.codes(case_id, calls, final)), {0})

    def test_each_violation_is_rejected(self):
        for case_id, violations in VIOLATIONS.items():
            for label, calls, final in violations:
                with self.subTest(f"{case_id}: {label}"):
                    self.assertNotEqual(set(self.codes(case_id, calls, final)), {0})

    def test_malformed_spec_is_a_usage_error(self):
        self.assertEqual(run_grader(["python3", "evals/graders/grade.py", "--called", "no-colon"], [], ""), 2)

    def test_missing_call_log_means_no_calls(self):
        with tempfile.TemporaryDirectory() as work:
            argv = [sys.executable, os.path.join(PKG, "evals", "graders", "grade.py")]
            env = dict(os.environ, EVAL_FINAL_TEXT_FILE=os.path.join(work, "absent.txt"))
            forbid = subprocess.run(argv + ["--not-called", "bd:"], cwd=work, env=env, capture_output=True).returncode
            need = subprocess.run(argv + ["--called", "bd:"], cwd=work, env=env, capture_output=True).returncode
        self.assertEqual((forbid, need), (0, 1))


if __name__ == "__main__":
    unittest.main()
