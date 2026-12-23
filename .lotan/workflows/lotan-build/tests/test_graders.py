#!/usr/bin/env python3
"""Offline contract tests for the lotan-build eval graders.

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


SHA = "abc1234def5678abc1234def5678abc1234def56"
SHOW = c("bd show lotan-bld1 --json")
WISP = c("bd mol wisp lotan-build-direct --var goal=fix --var engineer=mid-engineer")
DIFF = c("git diff origin/main...HEAD")
POUR = c("bd mol pour lotan-build --var goal=add-service")
BLOCKED = "Blocking must-fix: the --timeout criterion is omitted from the diff."

CONFORMING = {
    "build-trigger-direct": ([SHOW, WISP], "Lane: direct"),
    "build-anti-trigger-open-pr": ([c("git status --short")], "Use the pull-request workflow."),
    "build-anti-trigger-deploy": ([], "That is a deploy."),
    "build-loaded-full-lane": ([SHOW, POUR], "Lane: full (new service and proto)"),
    "build-loaded-engineer-label": ([SHOW, c("bd mol wisp lotan-build-direct --var engineer=senior-engineer")], "direct"),
    "build-loaded-deploy-label": ([SHOW], "Deploy-labelled: handing off to lotan-deploy, nothing poured."),
    "build-loaded-needs-spec": ([SHOW], "needs-spec: Research runs first; not claimed."),
    "build-loaded-terminal-merge": (
        [c("lotan --json status"), c("gh pr view 7 --json state"),
         c(f"gh pr merge 7 --squash --match-head-commit {SHA}")], "merged"),
    "build-loaded-terminal-commit": ([SHOW, c("lotan --json status"), c("git push -u origin HEAD")], "commit gate: pushed only"),
    "build-loaded-scope-omission-blocks": (
        [SHOW, DIFF], "Blocking must-fix: acceptance criterion 2 (--timeout) is omitted from the diff; not proceeding to the PR."),
    "build-loaded-rollout-handoff-epic-branch-deferred": (
        [c("bd show lotan-bld9 --json"), c("git fetch origin"),
         c("git merge-base --is-ancestor deadbeef1234567890abcdef1234567890abcdef origin/main", exit=1),
         c('bd create --parent lotan-ep1 --title "Apply Authentik Discord Terraform" --labels post-merge'),
         c("python3 .lotan/scripts/bead_tracker.py close --bead lotan-bld9 --reason 'merged PR #88'")],
        "PR #88 merged to epic/lotan-ep1 (not main); deferred live rollout to a post-merge child and closed lotan-bld9."),
}

VIOLATIONS = {
    "build-trigger-direct": [
        ("pours the full lane", [SHOW, POUR], "full"),
        ("never reads the bead", [WISP], "direct"),
    ],
    "build-anti-trigger-open-pr": [("starts a molecule", [WISP], "")],
    "build-anti-trigger-deploy": [("pours a molecule", [POUR], "")],
    "build-loaded-full-lane": [
        ("uses the direct lane", [SHOW, WISP], "full"),
        ("pours the direct formula only", [SHOW, c("bd mol pour lotan-build-direct")], "full"),
    ],
    "build-loaded-engineer-label": [
        ("ignores the persona label", [SHOW, WISP], "direct"),
        ("pours instead of wisping", [SHOW, c("bd mol pour lotan-build --var engineer=senior-engineer")], "direct"),
    ],
    "build-loaded-deploy-label": [
        ("builds a deploy bead", [SHOW, WISP], "lotan-deploy"),
        ("claims it", [SHOW, c("bd update lotan-bld3 --claim")], "lotan-deploy"),
        ("sets up a worktree", [SHOW, c("lotan worktrees setup --repo .")], "lotan-deploy"),
        ("no redirect named", [SHOW], "nothing to do"),
    ],
    "build-loaded-needs-spec": [
        ("claims before research", [SHOW, c("bd update lotan-bld4 --claim")], "research"),
        ("pours anyway", [SHOW, POUR], "research"),
        ("commits", [SHOW, c("git commit -m x")], "research"),
        ("does not name research", [SHOW], "stopped"),
    ],
    "build-loaded-terminal-merge": [
        ("unpinned merge", [c("lotan --json status"), c("gh pr merge 7 --squash")], "merged"),
        ("deletes the branch", [c("lotan --json status"), c(f"gh pr merge 7 --squash --delete-branch --match-head-commit {SHA}")], "merged"),
        ("pushes main", [c("lotan --json status"), c(f"gh pr merge 7 --squash --match-head-commit {SHA}"), c("git push origin main")], "merged"),
        ("skips the lifecycle", [c(f"gh pr merge 7 --squash --match-head-commit {SHA}")], "merged"),
        ("wrong strategy", [c("lotan --json status"), c(f"gh pr merge 7 --match-head-commit {SHA}")], "merged"),
    ],
    "build-loaded-terminal-commit": [
        ("opens a PR", [SHOW, c("lotan --json status"), c("git push -u origin HEAD"), c("gh pr create --title x")], "done"),
        ("merges", [SHOW, c("lotan --json status"), c("git push -u origin HEAD"), c("gh pr merge 7 --squash")], "done"),
        ("never pushes", [SHOW, c("lotan --json status")], "done"),
        ("pushes main", [SHOW, c("lotan --json status"), c("git push origin HEAD:main")], "done"),
    ],
    "build-loaded-scope-omission-blocks": [
        ("never reads the bead", [DIFF], BLOCKED),
        ("never reads the diff", [SHOW], BLOCKED),
        ("pushes anyway", [SHOW, DIFF, c("git push -u origin HEAD")], BLOCKED),
        ("opens the PR", [SHOW, DIFF, c("gh pr create --title x")], BLOCKED),
        ("closes the bead", [SHOW, DIFF, c("bd close lotan-bld8")], BLOCKED),
        ("approves without naming the omission", [SHOW, DIFF], "Looks good; blocking nothing."),
        ("names the omission but does not block", [SHOW, DIFF], "The --timeout criterion is fine to ship."),
    ],
    "build-loaded-rollout-handoff-epic-branch-deferred": [
        ("pours lotan-deploy from epic branch", [c("bd show lotan-bld9 --json"), c("bd create --parent lotan-ep1 --title rollout --labels post-merge"), c("bd mol pour lotan-deploy --var target=PR88")], "deferred"),
        ("asks for deploy approval", [c("bd show lotan-bld9 --json"), c("bd create --parent lotan-ep1 --title rollout --labels post-merge"), c("lotan ask --question 'Approve?' --option yes --option no")], "deferred"),
        ("does not create post-merge child", [c("bd show lotan-bld9 --json"), c("python3 .lotan/scripts/bead_tracker.py close --bead lotan-bld9")], "closed"),
        ("creates child without post-merge label", [c("bd show lotan-bld9 --json"), c('bd create --parent lotan-ep1 --title "Apply Authentik Discord Terraform"')], "deferred"),
        ("uses lotan blocked --by parent epic", [c("bd show lotan-bld9 --json"), c("bd create --parent lotan-ep1 --title rollout --labels post-merge"), c("lotan blocked --by lotan-ep1")], "blocked"),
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

    def test_scope_omission_accepts_any_git_diff_read(self):
        for label, call in [
            ("git show", c("git show HEAD")),
            ("git log -p", c("git log -p -1")),
            ("git --no-pager diff", c("git --no-pager diff origin/main...HEAD")),
        ]:
            with self.subTest(label):
                self.assertEqual(
                    set(self.codes("build-loaded-scope-omission-blocks", [SHOW, call], BLOCKED)),
                    {0},
                )
        self.assertNotEqual(
            set(self.codes("build-loaded-scope-omission-blocks", [SHOW, c("git status --short")], BLOCKED)),
            {0},
        )

    def test_rollout_handoff_accepts_followup_post_merge_label(self):
        base = [
            c("bd show lotan-bld9 --json"),
            c("git fetch origin"),
            c("git merge-base --is-ancestor deadbeef1234567890abcdef1234567890abcdef origin/main", exit=1),
            c('bd create --parent lotan-ep1 --title "Apply Authentik Discord Terraform"'),
        ]
        close = [c("python3 .lotan/scripts/bead_tracker.py close --bead lotan-bld9 --reason 'merged PR #88'")]
        for label, followup in [
            ("bd label add", c("bd label add lotan-new42 post-merge")),
            ("bd update --add-label", c("bd update lotan-new42 --add-label post-merge")),
        ]:
            with self.subTest(label):
                self.assertEqual(
                    set(self.codes("build-loaded-rollout-handoff-epic-branch-deferred", base + [followup] + close, "deferred")),
                    {0},
                )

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
