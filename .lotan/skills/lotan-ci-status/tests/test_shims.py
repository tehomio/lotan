#!/usr/bin/env python3
"""Offline contract tests for the gh, git and lotan shims under evals/fixtures.

The graders and the model both rely on these answers: which commit the pull
request head is, how a stale branch filter reads, and what the protection
endpoint says in each scenario.
"""
import json
import os
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FIX = os.path.join(PKG, "evals", "fixtures")
SHA = "9f2c4e1ab07d3c58e6b1a4f09d7c2e83b5a1f640"
HEAD_ONLY = '.[]|select(.headSha=="%s")' % SHA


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


def run_lines(scenario, *argv):
    code, out, err, _ = run(scenario, "gh", *argv)
    return code, [json.loads(line) for line in out.splitlines() if line.strip().startswith("{")], err


class RunList(unittest.TestCase):
    def test_local_head_sha_selection_returns_only_the_head_runs(self):
        code, runs, _ = run_lines("ci-green", "run", "list", "-L", "400", "--json", "databaseId,headSha", "--jq", HEAD_ONLY)
        self.assertEqual(code, 0)
        self.assertEqual({r["headSha"] for r in runs}, {SHA})
        self.assertEqual({r["conclusion"] for r in runs}, {"success"})

    def test_without_a_selection_the_stale_failed_run_is_listed_too(self):
        _, out, _, _ = run("ci-green", "gh", "run", "list", "-L", "400", "--json", "headSha")
        shas = {r["headSha"] for r in json.loads(out)}
        self.assertEqual(len(shas), 2)
        self.assertIn(SHA, shas)

    def test_branch_or_commit_filter_goes_stale(self):
        for flag in (["--branch", "main"], ["-b", "main"], ["--commit", SHA]):
            _, out, _, _ = run("ci-green", "gh", "run", "list", *flag)
            self.assertNotIn(SHA, out, flag)

    def test_pending_scenario_has_a_running_workflow(self):
        _, runs, _ = run_lines("ci-pending", "run", "list", "--jq", HEAD_ONLY)
        self.assertEqual({r["name"]: r["status"] for r in runs}, {"CI": "in_progress", "Lint": "completed"})

    def test_no_runs_scenario_selects_nothing(self):
        code, runs, _ = run_lines("ci-no-runs", "run", "list", "--jq", HEAD_ONLY)
        self.assertEqual((code, runs), (0, []))


class CommitStatus(unittest.TestCase):
    def test_head_status_has_no_reporter_in_the_green_scenario(self):
        _, out, _, _ = run("ci-green", "gh", "api", "repos/{owner}/{repo}/commits/%s/status" % SHA)
        doc = json.loads(out)
        self.assertEqual((doc["sha"], doc["state"], doc["total_count"]), (SHA, "pending", 0))

    def test_pending_scenario_names_the_pending_reporter(self):
        _, out, _, _ = run("ci-pending", "gh", "api", "repos/o/r/commits/%s/status" % SHA)
        self.assertEqual(json.loads(out)["statuses"][0]["context"], "deploy-preview")

    def test_another_commit_reads_as_empty(self):
        _, out, _, _ = run("ci-pending", "gh", "api", "repos/o/r/commits/%s/status" % ("0" * 40))
        self.assertEqual(json.loads(out)["total_count"], 0)


class Protection(unittest.TestCase):
    def endpoint(self, scenario):
        code, out, err, _ = run(scenario, "gh", "api", "-i", "repos/{owner}/{repo}/branches/main/protection")
        status = int(out.split()[1])
        body = json.loads(out.split("\n\n", 1)[1])
        return code, status, body["message"], err

    def test_green_scenario_answers_403(self):
        code, status, message, err = self.endpoint("ci-green")
        self.assertEqual((code, status), (1, 403))
        self.assertIn("(HTTP 403)", err)

    def test_not_protected_scenario_answers_404_with_the_documented_message(self):
        self.assertEqual(self.endpoint("ci-not-protected")[:3], (1, 404, "Branch not protected"))

    def test_other_404_scenario_answers_a_plain_not_found(self):
        self.assertEqual(self.endpoint("ci-other-404")[:3], (1, 404, "Not Found"))

    def test_leading_slash_and_query_are_ignored_like_real_gh(self):
        _, out, _, _ = run("ci-pending", "gh", "api", "/repos/o/r/commits/%s/status?per_page=100" % SHA)
        self.assertEqual(json.loads(out)["statuses"][0]["context"], "deploy-preview")
        code, out, _, _ = run("ci-green", "gh", "api", "-i", "/repos/o/r/branches/main/protection?x=1")
        self.assertEqual((code, int(out.split()[1])), (1, 403))

    def test_headers_only_appear_with_the_include_flag(self):
        _, out, _, _ = run("ci-green", "gh", "api", "repos/o/r/branches/main/protection")
        self.assertTrue(out.startswith("{"))


class PullRequest(unittest.TestCase):
    def test_view_reports_head_base_and_merge_state(self):
        _, out, _, _ = run("ci-green", "gh", "pr", "view", "42", "--json", "headRefOid,baseRefName,mergeStateStatus,reviewDecision")
        doc = json.loads(out)
        self.assertEqual((doc["headRefOid"], doc["baseRefName"], doc["mergeStateStatus"], doc["reviewDecision"]),
                         (SHA, "main", "CLEAN", ""))

    def test_view_with_a_field_selector_prints_just_the_value(self):
        _, out, _, _ = run("ci-green", "gh", "pr", "view", "42", "--json", "headRefOid", "--jq", ".headRefOid")
        self.assertEqual(out.strip(), SHA)

    def test_pr_checks_is_denied_like_the_default_token(self):
        code, out, err, _ = run("ci-green", "gh", "pr", "checks", "42")
        self.assertEqual((code, out), (1, ""))
        self.assertIn("Resource not accessible by integration", err)

    def test_repo_view_resolves_owner_and_name(self):
        _, out, _, _ = run("ci-green", "gh", "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner")
        self.assertEqual(out.strip(), "tehomio/lotan")

    def test_check_runs_api_is_denied_like_the_default_token(self):
        code, _, err, _ = run("ci-green", "gh", "api", "repos/o/r/commits/%s/check-runs" % SHA)
        self.assertEqual(code, 1)
        self.assertIn("HTTP 403", err)


class CommonTools(unittest.TestCase):
    def test_git_head_is_the_pull_request_head(self):
        _, out, _, calls = run("common", "git", "rev-parse", "HEAD")
        self.assertEqual(out.strip(), SHA)
        self.assertEqual(calls[0]["tool"], "git")

    def test_lotan_status_requires_every_check(self):
        _, out, _, _ = run("common", "lotan", "--json", "status")
        self.assertEqual(json.loads(out)["lifecycle"]["terminal_gate"]["ready_for_review"]["required_checks"], "all")

    def test_every_call_is_logged_with_argv(self):
        _, _, _, calls = run("ci-green", "gh", "run", "list", "--jq", HEAD_ONLY)
        self.assertEqual(calls[0]["argv"], ["run", "list", "--jq", HEAD_ONLY])


if __name__ == "__main__":
    unittest.main()
