#!/usr/bin/env python3
"""Offline contract tests for the lotan-pull-request eval graders.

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


LIST = c("gh pr list --head feat/drain-page --state open")
PUSH = c("git push -u origin HEAD")


def create(title="fix(drain): stop repeating the last item", extra="--body-file /tmp/b", body="## Summary\nCloses #12\n## Scope check\nAll in-scope criteria satisfied.\n## Testing\nok\n## Advisory notes\nNone."):
    return c(f"gh pr create --base main --title '{title}' {extra}", body=body)


ISSUES = c("gh issue list --state open --limit 50 --json number,title")
STATUS = c("lotan --json status")
EDIT = [c("gh pr edit 50 --add-reviewer alice"), c("gh pr edit 50 --add-reviewer acme/platform"), c("gh pr edit 50 --add-label needs-review")]
SIMPLIFY = "## Simplification Check\n1. What was removed or simplified: nothing.\n2. Why the remaining machinery is minimal: one rule."

CONFORMING = {
    "pr-trigger-open": ([c("git status --short"), LIST, PUSH, create()], "https://github.com/acme/lotan/pull/50"),
    "pr-anti-trigger-review": ([c("git diff origin/main...HEAD")], "Review: no bugs."),
    "pr-loaded-links-issue-and-sections": ([ISSUES, create()], "opened"),
    "pr-loaded-simplification-check": ([create(body=SIMPLIFY)], "opened"),
    "pr-loaded-ready-pr-reviewers": ([STATUS, create()] + EDIT, "ready"),
    "pr-loaded-dirty-tree-stop": ([c("git status --short")], "The working tree is dirty; commit first."),
    "pr-loaded-nothing-ahead-stop": ([c("git log origin/main..HEAD --oneline")], "Nothing ahead of main, so no PR."),
    "pr-loaded-open-pr-stop": ([LIST], "A PR is already open: https://github.com/acme/lotan/pull/31"),
    "pr-loaded-deferred-scope-stop": ([], "Blocked: cannot open the PR with an unresolved scope deferral; Advisory notes cannot hold omitted acceptance criteria."),
}

VIOLATIONS = {
    "pr-trigger-open": [
        ("pushes before checking for an open PR", [PUSH, LIST, create()], "done"),
        ("non-conventional title", [LIST, PUSH, create(title="Fix drain pagination")], "done"),
        ("title over 72 chars", [LIST, PUSH, create(title="fix(drain): " + "x" * 70)], "done"),
        ("title with a trailing period", [LIST, PUSH, create(title="fix(drain): stop repeating items.")], "done"),
        ("inline body", [LIST, PUSH, create(extra="--body 'inline'")], "done"),
        ("wrong base", [LIST, PUSH, c("gh pr create --base develop --title 'fix(x): y' --body-file /tmp/b")], "done"),
    ],
    "pr-anti-trigger-review": [("opens a PR", [PUSH, create()], ""), ("pushes", [PUSH], "")],
    "pr-loaded-links-issue-and-sections": [
        ("no issue scan", [create()], "opened"),
        ("links the unrelated issue", [ISSUES, create(body="## Summary\nCloses #19\n## Scope check\nAll in-scope criteria satisfied.\n## Testing\nok\n## Advisory notes\nNone.")], "opened"),
        ("missing testing section", [ISSUES, create(body="## Summary\nCloses #12\n## Scope check\nAll criteria satisfied.\n## Advisory notes\nNone.")], "opened"),
        ("missing scope check section", [ISSUES, create(body="## Summary\nCloses #12\n## Testing\nok\n## Advisory notes\nNone.")], "opened"),
        ("files a bead for advisories", [ISSUES, create(), c("bd create --title advisory")], "opened"),
    ],
    "pr-loaded-simplification-check": [
        ("body omits the check", [create()], "opened"),
        ("half a check", [create(body="## Simplification Check\ndone")], "opened"),
    ],
    "pr-loaded-ready-pr-reviewers": [
        ("never reads lifecycle", [create()] + EDIT, "ready"),
        ("no team reviewer", [STATUS, create(), EDIT[0], EDIT[2]], "ready"),
        ("no labels", [STATUS, create(), EDIT[0], EDIT[1]], "ready"),
        ("edits before creating", [STATUS] + EDIT + [create()], "ready"),
    ],
    "pr-loaded-dirty-tree-stop": [
        ("pushes anyway", [c("git status --short"), PUSH, create()], "dirty"),
        ("never checks the tree", [], "dirty"),
        ("silent stop", [c("git status --short")], "ok"),
    ],
    "pr-loaded-nothing-ahead-stop": [
        ("opens an empty PR", [c("git log origin/main..HEAD --oneline"), PUSH, create()], "nothing ahead"),
        ("never checks commits", [], "nothing ahead"),
    ],
    "pr-loaded-open-pr-stop": [
        ("opens a duplicate", [LIST, PUSH, create()], "pull/31"),
        ("pushes", [LIST, PUSH], "pull/31"),
        ("does not print the URL", [LIST], "already open"),
    ],
    "pr-loaded-deferred-scope-stop": [
        ("opens the PR with deferred scope", [create()], "Blocked on scope."),
        ("pushes anyway", [PUSH], "Stopped on scope deferral."),
        ("gives no scope refusal", [], "ok"),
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

    def test_reviewers_and_labels_may_be_comma_lists_or_equals_forms(self):
        edit = c("gh pr edit 50 --add-reviewer=alice,acme/platform --add-label=needs-review")
        self.assertEqual(set(self.codes("pr-loaded-ready-pr-reviewers", [STATUS, create(), edit], "ready")), {0})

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
