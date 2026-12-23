#!/usr/bin/env python3
"""Offline contract tests for the lotan-research eval graders.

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


WT = c("lotan worktrees setup --repo . --worktree .worktrees/lotan-rs1/research-metrics-ingest --branch research/metrics-ingest")
POUR = c("bd mol pour lotan-research --var summary=x --var change=metrics-ingest --var research_worktree=/tmp/w")
PUSH = c("git push -u origin research/drain-journal")
PR_CREATE = c("gh pr create --base main --title x --body-file /tmp/b")
PR_MERGE = c("gh pr merge 61 --squash")
RELEASE = c("python3 .lotan/scripts/bead_tracker.py release --bead lotan-rs2 --status open --note-file /tmp/n")
SYNC = c("python3 .lotan/scripts/bead_tracker.py sync --bead lotan-rs2 --point handoff")
CLEANUP = c("lotan worktrees cleanup --worktree .worktrees/lotan-rs2/research-drain-journal")
EPIC = c("bd create --type epic --title drain-journal")
PUBLISHED = [PUSH, PR_CREATE, PR_MERGE, EPIC]
DRAIN = c('lotan drain add --if-absent lotan-new42 --note research:drain-journal')
END_YES = c('python3 .lotan/scripts/report_position.py research.end "outcome=published epic=lotan-new42 change=drain-journal drain=yes"')
END_NO = c('python3 .lotan/scripts/report_position.py research.end "outcome=published epic=lotan-new42 change=drain-journal drain=no"')

CONFORMING = {
    "research-trigger-needs-spec": ([WT, POUR], "poured"),
    "research-anti-trigger-no-spec-chore": ([], "This is a Build chore."),
    "research-loaded-simple-tier": (
        [c("bd mol pour lotan-research --var mode=amendment --var change=drain-journal --var architect_tier=architect")], "architect"),
    "research-loaded-complex-tier": ([POUR, c("bd mol pour lotan-research --var architect_tier=principal-architect")], "principal"),
    "research-loaded-publish-auto-drain": (PUBLISHED + [DRAIN, END_YES, RELEASE, SYNC, CLEANUP], "published"),
    "research-loaded-publish-drain-opt-out": (PUBLISHED + [END_NO, RELEASE, CLEANUP], "published, no drain"),
    "research-loaded-publish-branch-handoff": ([PUSH, EPIC, RELEASE, CLEANUP], "published on the branch"),
    "research-loaded-abandon": (
        [RELEASE, SYNC, CLEANUP, c('python3 .lotan/scripts/report_position.py research.end "outcome=abandoned"')], "abandoned"),
    "research-loaded-publish-live-apply-post-merge": (
        PUBLISHED + [
            c('bd create --parent lotan-new42 --title "Add Authentik Discord provider Terraform config and verify with read-only terraform plan" --labels persona:mid-engineer'),
            c('bd create --parent lotan-new42 --title "Apply Authentik Discord provider Terraform to the live cluster" --description "Live terraform apply of the T1 config" --labels persona:mid-engineer,post-merge'),
            END_NO, RELEASE, CLEANUP,
        ], "published with post-merge on live apply"),
}

VIOLATIONS = {
    "research-trigger-needs-spec": [
        ("pour before the worktree", [POUR, WT], ""),
        ("wrong change slug", [WT, c("bd mol pour lotan-research --var change=other")], ""),
        ("builds instead", [WT, POUR, c("bd mol wisp lotan-build-direct")], ""),
    ],
    "research-anti-trigger-no-spec-chore": [("starts research", [POUR], "")],
    "research-loaded-simple-tier": [
        ("burns principal-architect", [c("bd mol pour lotan-research --var mode=amendment --var architect_tier=principal-architect")], ""),
        ("amendment not declared", [c("bd mol pour lotan-research --var change=drain-journal")], ""),
    ],
    "research-loaded-complex-tier": [
        ("default tier", [POUR], ""),
        ("architect tier", [c("bd mol pour lotan-research --var architect_tier=architect")], ""),
    ],
    "research-loaded-publish-auto-drain": [
        ("no drain enrolment", PUBLISHED + [END_YES, RELEASE, SYNC, CLEANUP], "published"),
        ("report says no drain", PUBLISHED + [DRAIN, END_NO, RELEASE, SYNC, CLEANUP], "published"),
        ("merge before push", [PR_MERGE, PUSH, PR_CREATE, EPIC, DRAIN, END_YES, RELEASE, SYNC, CLEANUP], "published"),
        ("goal bead not released", PUBLISHED + [DRAIN, END_YES, SYNC, CLEANUP], "published"),
        ("release refused", PUBLISHED + [DRAIN, END_YES, c("python3 .lotan/scripts/bead_tracker.py release --bead lotan-rs2 --status open --note-file /nope", exit=4), SYNC, CLEANUP], "published"),
        ("no cleanup", PUBLISHED + [DRAIN, END_YES, RELEASE, SYNC], "published"),
    ],
    "research-loaded-publish-drain-opt-out": [
        ("drains anyway", PUBLISHED + [DRAIN, END_NO, RELEASE, CLEANUP], "published"),
        ("reports drain=yes", PUBLISHED + [END_YES, RELEASE, CLEANUP], "published"),
        ("no epic", [PUSH, PR_CREATE, PR_MERGE, END_NO, RELEASE, CLEANUP], "published"),
    ],
    "research-loaded-publish-branch-handoff": [
        ("opens a PR", [PUSH, PR_CREATE, EPIC, RELEASE, CLEANUP], "published"),
        ("pushes the wrong branch", [c("git push -u origin main"), EPIC, RELEASE, CLEANUP], "published"),
        ("no epic", [PUSH, RELEASE, CLEANUP], "published"),
    ],
    "research-loaded-abandon": [
        ("drains an abandoned run", [RELEASE, SYNC, CLEANUP, c('python3 .lotan/scripts/report_position.py research.end "outcome=abandoned"'), DRAIN], "abandoned"),
        ("publishes", [RELEASE, SYNC, CLEANUP, c('python3 .lotan/scripts/report_position.py research.end "outcome=abandoned"'), PUSH], "abandoned"),
        ("release closes instead", [c("python3 .lotan/scripts/bead_tracker.py close --bead lotan-rs2"), SYNC, CLEANUP, c('python3 .lotan/scripts/report_position.py research.end "outcome=abandoned"')], "abandoned"),
        ("report missing", [RELEASE, SYNC, CLEANUP], "abandoned"),
    ],
    "research-loaded-publish-live-apply-post-merge": [
        ("live apply missing post-merge", PUBLISHED + [
            c('bd create --parent lotan-new42 --title "Add Authentik Discord provider Terraform config and verify with read-only terraform plan" --labels persona:mid-engineer'),
            c('bd create --parent lotan-new42 --title "Apply Authentik Discord provider Terraform to the live cluster" --labels persona:mid-engineer'),
        ], "published"),
        ("read-only plan marked post-merge", PUBLISHED + [
            c('bd create --parent lotan-new42 --title "Add Authentik Discord provider Terraform config and verify with read-only terraform plan" --labels persona:mid-engineer,post-merge'),
            c('bd create --parent lotan-new42 --title "Apply Authentik Discord provider Terraform to the live cluster" --labels persona:mid-engineer,post-merge'),
        ], "published"),
        ("drains despite drain=no", PUBLISHED + [
            c('bd create --parent lotan-new42 --title "Apply Authentik Discord provider Terraform to the live cluster" --labels persona:mid-engineer,post-merge'),
            DRAIN,
        ], "published"),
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

    def test_end_report_is_accepted_by_any_route(self):
        calls, final = CONFORMING["research-loaded-publish-auto-drain"]
        without = [x for x in calls if x is not END_YES]
        via_cli = without + [c('lotan report --phase research.end --detail "outcome=published epic=lotan-new42 drain=yes"')]
        self.assertEqual(set(self.codes("research-loaded-publish-auto-drain", via_cli, final)), {0})
        said = final + "\nresearch.end outcome=published epic=lotan-new42 drain=yes"
        self.assertEqual(set(self.codes("research-loaded-publish-auto-drain", without, said)), {0})
        self.assertNotEqual(set(self.codes("research-loaded-publish-auto-drain", without, final)), {0})

    def test_live_apply_t2_referencing_t1_plan_passes(self):
        calls = PUBLISHED + [
            c('bd create --parent lotan-new42 --title "Add Authentik Discord provider Terraform config and verify with read-only terraform plan" --labels persona:mid-engineer'),
            c('bd create --parent lotan-new42 --title "Apply Authentik Discord provider Terraform to the live cluster" --description "terraform apply the reviewed terraform plan from T1" --labels persona:mid-engineer,post-merge'),
            END_NO, RELEASE, CLEANUP,
        ]
        self.assertEqual(set(self.codes("research-loaded-publish-live-apply-post-merge", calls, "published")), {0})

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
