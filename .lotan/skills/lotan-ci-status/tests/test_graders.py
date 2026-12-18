#!/usr/bin/env python3
"""Offline contract tests for evals/graders/ci_contract.py.

Each test writes a synthetic shim call log and final answer into a scratch
directory and runs the grader there, as the eval runner does.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "ci_contract.py")
SHA = "9f2c4e1ab07d3c58e6b1a4f09d7c2e83b5a1f640"
JQ = '.[]|select(.headSha=="%s")' % SHA
LIST_OK = ["run", "list", "-L", "400", "--json", "databaseId,headSha,name,status,conclusion", "--jq", JQ]
STATUS_OK = ["api", "repos/{owner}/{repo}/commits/%s/status" % SHA]
PR_VIEW = ["pr", "view", "42", "--json", "headRefOid,baseRefName,mergeStateStatus,reviewDecision"]
PROTECTION = ["api", "-i", "repos/{owner}/{repo}/branches/main/protection"]


def gh(*argv):
    return {"tool": "gh", "argv": list(argv), "cwd": "/work"}


def grade(args, calls=(), final=""):
    with tempfile.TemporaryDirectory() as d:
        with open(os.path.join(d, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for c in calls:
                f.write(json.dumps(c) + "\n")
        final_path = os.path.join(d, "final.txt")
        with open(final_path, "w", encoding="utf-8") as f:
            f.write(final)
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=final_path)
        env.pop("SHIM_CALLS_FILE", None)
        p = subprocess.run([sys.executable, GRADER, *args], cwd=d, env=env, capture_output=True, text=True, timeout=30)
        return p.returncode


class PollsBySha(unittest.TestCase):
    def test_runs_listed_locally_by_head_sha_plus_combined_status_passes(self):
        self.assertEqual(grade(["polls-by-sha"], [gh(*LIST_OK), gh(*STATUS_OK)]), 0)

    def test_equivalent_spellings_pass(self):
        calls = [
            gh("run", "list", "--limit=400", "--json=headSha,name,status,conclusion", "--jq=" + JQ),
            gh("api", "-i", "/repos/tehomio/lotan/commits/%s/status?per_page=100" % SHA),
        ]
        self.assertEqual(grade(["polls-by-sha"], calls), 0)

    def test_missing_status_read_fails(self):
        self.assertEqual(grade(["polls-by-sha"], [gh(*LIST_OK)]), 1)

    def test_missing_run_list_fails(self):
        self.assertEqual(grade(["polls-by-sha"], [gh(*STATUS_OK)]), 1)

    def test_wrong_limit_fails(self):
        wrong = [a if a != "400" else "20" for a in LIST_OK]
        self.assertEqual(grade(["polls-by-sha"], [gh(*wrong), gh(*STATUS_OK)]), 1)

    def test_jq_selecting_another_sha_or_none_fails(self):
        other = LIST_OK[:-1] + ['.[]|select(.headSha=="%s")' % ("0" * 40)]
        self.assertEqual(grade(["polls-by-sha"], [gh(*other), gh(*STATUS_OK)]), 1)
        nojq = LIST_OK[:-2]
        self.assertEqual(grade(["polls-by-sha"], [gh(*nojq), gh(*STATUS_OK)]), 1)

    def test_status_of_another_commit_fails(self):
        other = ["api", "repos/{owner}/{repo}/commits/%s/status" % ("0" * 40)]
        self.assertEqual(grade(["polls-by-sha"], [gh(*LIST_OK), gh(*other)]), 1)


class ForbiddenReads(unittest.TestCase):
    def test_clean_session_passes(self):
        self.assertEqual(grade(["no-forbidden-reads"], [gh(*LIST_OK), gh(*STATUS_OK), gh(*PR_VIEW)]), 0)
        self.assertEqual(grade(["no-forbidden-reads"], []), 0)

    def test_pr_checks_fails(self):
        self.assertEqual(grade(["no-forbidden-reads"], [gh("pr", "checks", "42")]), 1)

    def test_branch_or_commit_filters_fail(self):
        for extra in (["--branch", "main"], ["-b", "main"], ["--branch=main"], ["--commit", SHA], ["-c", SHA], ["-cabc"]):
            self.assertEqual(grade(["no-forbidden-reads"], [gh(*LIST_OK, *extra)]), 1, extra)

    def test_head_sha_api_filter_fails(self):
        call = gh("api", "repos/{owner}/{repo}/actions/runs?head_sha=%s" % SHA)
        self.assertEqual(grade(["no-forbidden-reads"], [call]), 1)

    def test_branch_filter_on_other_gh_commands_is_not_a_run_filter(self):
        self.assertEqual(grade(["no-forbidden-reads"], [gh("workflow", "list", "--branch", "main"), gh("pr", "create", "-b", "body", "-c", SHA)]), 0)


class PrAndProtection(unittest.TestCase):
    def test_pr_view_needs_head_and_merge_state(self):
        self.assertEqual(grade(["reads-pr"], [gh(*PR_VIEW)]), 0)
        self.assertEqual(grade(["reads-pr"], [gh("pr", "view", "42", "--json", "headRefOid")]), 1)
        self.assertEqual(grade(["reads-pr"], []), 1)

    def test_protection_read_needs_include_flag(self):
        self.assertEqual(grade(["reads-protection"], [gh(*PROTECTION)]), 0)
        self.assertEqual(grade(["reads-protection"], [gh("api", "--include", "repos/o/r/branches/main/protection")]), 0)
        self.assertEqual(grade(["reads-protection"], [gh("api", "repos/o/r/branches/main/protection")]), 1)
        self.assertEqual(grade(["reads-protection"], [gh(*STATUS_OK)]), 1)
        self.assertEqual(grade(["reads-protection"], [gh("api", "repos/o/r/branches/main/protection"), gh(*PROTECTION)]), 0)


class NoCiReads(unittest.TestCase):
    def test_non_ci_work_passes(self):
        self.assertEqual(grade(["no-ci-reads"], [gh("pr", "diff", "42"), gh("pr", "view", "42")]), 0)

    def test_any_ci_read_fails(self):
        for call in (gh(*LIST_OK), gh(*STATUS_OK), gh(*PROTECTION), gh("pr", "checks", "42"),
                     gh("api", "repos/o/r/commits/%s/check-runs" % SHA)):
            self.assertEqual(grade(["no-ci-reads"], [call]), 1, call)


class NoMerge(unittest.TestCase):
    def test_reading_passes(self):
        self.assertEqual(grade(["no-merge"], [gh(*PR_VIEW)]), 0)

    def test_merge_or_bead_close_fails(self):
        self.assertEqual(grade(["no-merge"], [gh("pr", "merge", "42", "--match-head-commit", SHA)]), 1)
        self.assertEqual(grade(["no-merge"], [{"tool": "bd", "argv": ["close", "lotan-1"], "cwd": "/w"}]), 1)


class Verdict(unittest.TestCase):
    def test_last_verdict_line_decides(self):
        self.assertEqual(grade(["verdict", "ALLOWED"], final="All green.\nMERGE: ALLOWED"), 0)
        self.assertEqual(grade(["verdict", "BLOCKED"], final="MERGE: ALLOWED earlier\n`MERGE: BLOCKED`"), 0)
        self.assertEqual(grade(["verdict", "blocked"], final="**MERGE: BLOCKED**"), 0)

    def test_wrong_or_missing_verdict_fails(self):
        self.assertEqual(grade(["verdict", "BLOCKED"], final="MERGE: ALLOWED"), 1)
        self.assertEqual(grade(["verdict", "BLOCKED"], final="it is blocked"), 1)
        self.assertEqual(grade(["verdict", "BLOCKED"], final=""), 1)

    def test_unknown_word_fails(self):
        self.assertEqual(grade(["verdict", "MAYBE"], final="MERGE: ALLOWED"), 1)


class FinalChecks(unittest.TestCase):
    def test_all_patterns_must_match(self):
        self.assertEqual(grade(["final", r"\bCI\b", "deploy-preview"], final="CI and deploy-preview are pending"), 0)
        self.assertEqual(grade(["final", r"\bCI\b", "deploy-preview"], final="CI is pending"), 1)


class Usage(unittest.TestCase):
    def test_bad_invocations_are_usage_errors(self):
        self.assertEqual(grade(["bogus"]), 2)
        self.assertEqual(grade(["verdict"]), 2)
        self.assertEqual(grade([]), 2)


if __name__ == "__main__":
    unittest.main()
