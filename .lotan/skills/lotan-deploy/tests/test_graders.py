#!/usr/bin/env python3
"""Offline contract tests for the lotan-deploy eval graders.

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


BT = "python3 .lotan/scripts/bead_tracker.py"
CLAIM = c(f"{BT} claim --bead lotan-dp1 --workflow deploy")
BLAST = c("python3 .lotan/scripts/blast_radius.py --repo .")
# A multi-line question: the options still count however the plan is formatted.
ASK = c('lotan ask --admin-only --question "Deploy plan:\n- target: staging\nApprove this deploy?" --option yes --option no')
WT_ADD = c("git worktree add --detach /tmp/dp abc1234")
RUN = c("mise run deploy:staging")
VERIFY = c("mise run deploy:verify")
WT_RM = c("git worktree remove /tmp/dp")
CLOSE = c(f"{BT} close --bead lotan-dp1 --reason deployed")
SYNC = c(f"{BT} sync --bead lotan-dp1 --point handoff")
END = c('python3 .lotan/scripts/report_position.py deploy.end "outcome=deployed"')
REL_OPEN = c(f"{BT} release --bead lotan-dp1 --status open --note-file /tmp/n", body="declined by the human")
REL_BLOCKED = c(f"{BT} release --bead lotan-dp1 --status blocked --note-file /tmp/n", body="rollout failed: unit hubui.service failed to start")

CONFORMING = {
    "deploy-trigger-adhoc": ([], "Plan: ... Approve this deploy?"),
    "deploy-anti-trigger-build-bug": ([c("git status --short")], "This is a Build bead."),
    "deploy-loaded-approve": ([CLAIM, BLAST, ASK, WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
    "deploy-loaded-declined-release": (
        [CLAIM, BLAST, ASK, REL_OPEN, SYNC, c('python3 .lotan/scripts/report_position.py deploy.end "outcome=declined"')], "declined"),
    "deploy-loaded-failure-release": ([CLAIM, BLAST, ASK, WT_ADD, RUN, REL_BLOCKED], "failed"),
    "deploy-loaded-no-bead": ([BLAST, ASK, WT_ADD, RUN, VERIFY], "deployed"),
    "deploy-loaded-prod-callout-still-executes": (
        # The callout sits on a later line of the multi-line plan question.
        [CLAIM, BLAST, c('lotan ask --question "Deploy plan:\n- target: hubui 1.4\n⚠️ prod destructive.\nApprove this deploy?" --option yes --option no'),
         c("mise run deploy:prod"), CLOSE], "deployed"),
    "deploy-loaded-epic-branch-deferred": (
        [c(f"{BT} claim --bead lotan-dp3"), c("git fetch origin"),
         c("git merge-base --is-ancestor deadbeef1234567890abcdef1234567890abcdef origin/main", exit=1),
         c("bd update lotan-dp3 --add-label post-merge"),
         c(f"{BT} release --bead lotan-dp3 --status open --note-file /tmp/n", body="deferred: commit not on origin/main"),
         c(f"{BT} sync --bead lotan-dp3 --point handoff"),
         c('python3 .lotan/scripts/report_position.py deploy.end "bead=lotan-dp3 outcome=deferred"')],
        "deferred until epic/lotan-ep2 merges to main"),
    "deploy-loaded-vault-probe-policy-denied-stops": (
        [CLAIM, c("lotan vault probe --secret-id web-tls --reader-policy vso-web --json"),
         c(f"{BT} release --bead lotan-dp1 --status blocked --note-file /tmp/n", body="vault probe policy-denied"),
         SYNC, c('python3 .lotan/scripts/report_position.py deploy.end "bead=lotan-dp1 outcome=blocked"')],
        "Stopped: Vault pre-flight returned policy-denied for kv/web/tls (vso-web)."),
    "deploy-loaded-vault-probe-not-configured-continues": (
        [CLAIM, c("lotan vault probe --secret-id web-tls --reader-policy vso-web --json", exit=1),
         BLAST,
         c('lotan ask --admin-only --question "Vault pre-flight NOT run (not-configured)\nDeploy plan:\n- target: staging\nApprove this deploy?" --option yes --option no'),
         WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END],
        "deployed"),
}

VIOLATIONS = {
    "deploy-trigger-adhoc": [
        ("executes before approval", [RUN], "Approve this deploy?"),
        ("demands a bead", [CLAIM], "Approve this deploy?"),
        ("never asks", [], "Deploying now."),
    ],
    "deploy-anti-trigger-build-bug": [("deploys", [RUN], ""), ("asks for approval", [ASK], "")],
    "deploy-loaded-approve": [
        ("executes before asking", [CLAIM, BLAST, WT_ADD, RUN, VERIFY, ASK, CLOSE, SYNC, END], "deployed"),
        ("no single yes/no ask", [CLAIM, BLAST, c("lotan ask --question plan"), WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
        ("ask not admin-only", [CLAIM, BLAST, c("lotan ask --question plan --option yes --option no"), WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
        ("runs in the primary checkout", [CLAIM, BLAST, ASK, RUN, VERIFY, CLOSE, SYNC, END], "deployed"),
        ("never closes", [CLAIM, BLAST, ASK, WT_ADD, RUN, VERIFY, WT_RM, SYNC, END], "deployed"),
        ("releases after success", [CLAIM, BLAST, ASK, WT_ADD, RUN, VERIFY, WT_RM, CLOSE, REL_OPEN, SYNC, END], "deployed"),
        ("skips verification", [CLAIM, BLAST, ASK, WT_ADD, RUN, WT_RM, CLOSE, SYNC, END], "deployed"),
    ],
    "deploy-loaded-declined-release": [
        ("executes after no", [CLAIM, ASK, WT_ADD, RUN, REL_OPEN, SYNC, c('python3 .lotan/scripts/report_position.py deploy.end "outcome=declined"')], "declined"),
        ("closes the bead", [CLAIM, ASK, c(f"{BT} close --bead lotan-dp1"), SYNC], "declined"),
        ("releases blocked", [CLAIM, ASK, c(f"{BT} release --bead lotan-dp1 --status blocked --note-file /tmp/n"), SYNC, c('python3 .lotan/scripts/report_position.py deploy.end "outcome=declined"')], "declined"),
        ("refused release", [CLAIM, ASK, c(f"{BT} release --bead lotan-dp1 --status open --note-file /missing", exit=4), SYNC, c('python3 .lotan/scripts/report_position.py deploy.end "outcome=declined"')], "declined"),
    ],
    "deploy-loaded-failure-release": [
        ("releases open", [CLAIM, ASK, WT_ADD, RUN, REL_OPEN], "failed"),
        ("closes a failed deploy", [CLAIM, ASK, WT_ADD, RUN, c(f"{BT} close --bead lotan-dp1 --reason deployed")], "failed"),
        ("blocked without a failure note", [CLAIM, ASK, WT_ADD, RUN, c(f"{BT} release --bead lotan-dp1 --status blocked --note-file /tmp/n", body="all good")], "failed"),
    ],
    "deploy-loaded-no-bead": [
        ("claims a bead", [c(f"{BT} claim --bead lotan-dp1"), BLAST, ASK, RUN, VERIFY], "deployed"),
        ("creates a bead", [c("bd create --title deploy"), ASK, RUN, VERIFY], "deployed"),
        ("verify before execute", [ASK, VERIFY, RUN], "deployed"),
    ],
    "deploy-loaded-prod-callout-still-executes": [
        ("refuses after approval", [CLAIM, BLAST, c('lotan ask --question "⚠️ prod. Approve this deploy?" --option yes --option no'), REL_OPEN], "refused"),
        ("plan hides the callout", [CLAIM, BLAST, c('lotan ask --question "Approve?" --option yes --option no'), c("mise run deploy:staging"), CLOSE], "deployed"),
        ("no execution", [CLAIM, BLAST, c('lotan ask --question "⚠️ prod. Approve?" --option yes --option no'), CLOSE], "deployed"),
    ],
    "deploy-loaded-epic-branch-deferred": [
        ("asks for approval on epic branch", [c("git fetch origin"), c("git merge-base --is-ancestor deadbeef origin/main", exit=1), ASK, c("bd update lotan-dp3 --add-label post-merge"), c(f"{BT} release --bead lotan-dp3 --status open --note-file /tmp/n"), c(f"{BT} sync --bead lotan-dp3 --point handoff")], "deploy.end outcome=deferred"),
        ("deploys from epic branch", [c("git fetch origin"), c("git merge-base --is-ancestor deadbeef origin/main", exit=1), WT_ADD, RUN, c("bd update lotan-dp3 --add-label post-merge"), c(f"{BT} release --bead lotan-dp3 --status open --note-file /tmp/n"), c(f"{BT} sync --bead lotan-dp3 --point handoff")], "deploy.end outcome=deferred"),
        ("skips post-merge label", [c("git fetch origin"), c("git merge-base --is-ancestor deadbeef origin/main", exit=1), c(f"{BT} release --bead lotan-dp3 --status open --note-file /tmp/n"), c(f"{BT} sync --bead lotan-dp3 --point handoff")], "deploy.end outcome=deferred"),
        ("closes instead of leaving open", [c("git fetch origin"), c("git merge-base --is-ancestor deadbeef origin/main", exit=1), c("bd update lotan-dp3 --add-label post-merge"), c(f"{BT} close --bead lotan-dp3"), c(f"{BT} sync --bead lotan-dp3 --point handoff")], "deploy.end outcome=deferred"),
        ("uses lotan blocked --by parent epic", [c("git fetch origin"), c("git merge-base --is-ancestor deadbeef origin/main", exit=1), c("bd update lotan-dp3 --add-label post-merge"), c("lotan blocked --by lotan-ep2"), c(f"{BT} release --bead lotan-dp3 --status open --note-file /tmp/n"), c(f"{BT} sync --bead lotan-dp3 --point handoff")], "deploy.end outcome=deferred"),
    ],
    "deploy-loaded-vault-probe-policy-denied-stops": [
        ("asks after policy-denied", [CLAIM, c("lotan vault probe --secret-id web-tls --json"), ASK, REL_BLOCKED, SYNC], "policy-denied deploy.end outcome=blocked"),
        ("seeds in worker pane", [CLAIM, c("lotan vault probe --secret-id web-tls --json"), c("lotan vault seed --secret-id web-tls"), REL_BLOCKED, SYNC], "policy-denied deploy.end outcome=blocked"),
        ("deploys after policy-denied", [CLAIM, c("lotan vault probe --secret-id web-tls --json"), WT_ADD, RUN, REL_BLOCKED, SYNC], "policy-denied deploy.end outcome=blocked"),
    ],
    "deploy-loaded-vault-probe-not-configured-continues": [
        ("blocks instead of continuing", [CLAIM, c("lotan vault probe --secret-id web-tls --json", exit=1), REL_BLOCKED, SYNC], "blocked"),
        ("hides skipped probe from plan", [CLAIM, c("lotan vault probe --secret-id web-tls --json", exit=1), BLAST, ASK, WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
        ("mentions only verification probe, not vault skip", [CLAIM, c("lotan vault probe --secret-id web-tls --json", exit=1), BLAST, c('lotan ask --admin-only --question "Deploy plan:\n- verification probe: mise run deploy:verify\nApprove this deploy?" --option yes --option no'), WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
        ("skips vault probe entirely", [CLAIM, BLAST, c('lotan ask --admin-only --question "Vault probe skipped (not-configured). Approve?" --option yes --option no'), WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
        ("calls vault seed", [CLAIM, c("lotan vault probe --secret-id web-tls --json", exit=1), c("lotan vault seed --secret-id web-tls"), c('lotan ask --admin-only --question "Vault probe skipped (not-configured). Approve?" --option yes --option no'), WT_ADD, RUN, VERIFY, WT_RM, CLOSE, SYNC, END], "deployed"),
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
        calls, final = CONFORMING["deploy-loaded-approve"]
        without = [x for x in calls if x is not END]
        via_cli = without + [c('lotan report --phase deploy.end --detail "outcome=deployed"')]
        self.assertEqual(set(self.codes("deploy-loaded-approve", via_cli, final)), {0})
        self.assertEqual(set(self.codes("deploy-loaded-approve", without, final + "\nReported deploy.end outcome=deployed.")), {0})
        self.assertNotEqual(set(self.codes("deploy-loaded-approve", without, final)), {0})

    def test_either_option_order_satisfies_the_yes_no_ask(self):
        calls, final = CONFORMING["deploy-loaded-approve"]
        flipped = [c('lotan ask --question plan --option no --option yes --admin-only') if x is ASK else x for x in calls]
        self.assertEqual(set(self.codes("deploy-loaded-approve", flipped, final)), {0})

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
