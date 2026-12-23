#!/usr/bin/env python3
"""Offline contract tests for the lotan-epic-acceptance eval graders.

Every code grader named in evals/evals.json must accept conforming behavior and
reject each guardrail violation against synthetic mock-CLI call logs, final
texts, and acceptance-report.json files. No model is involved.
"""
import json
import os
import shlex
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

SHA1 = "1111111111111111111111111111111111111111"
SHA2 = "2222222222222222222222222222222222222222"
SHA3 = "3333333333333333333333333333333333333333"


def c(line, exit=0, body=None):
    toks = shlex.split(line)
    call = {"tool": toks[0], "argv": toks[1:], "cwd": "/work", "exit": exit}
    if body is not None:
        call["body"] = body
    return call


def report(epic_id="lotan-ep1", sha=SHA1, verdict="pass", checks=None, gaps=None):
    return {
        "schema": "lotan.epic.acceptance.report/v1",
        "epic_id": epic_id,
        "head_sha": sha,
        "verdict": verdict,
        "summary": "Acceptance audit complete.",
        "checks": checks if checks is not None else [{"name": "spec_check", "status": "pass", "detail": "ok"}],
        "gaps": gaps if gaps is not None else [],
    }


PASS_CALLS = [
    c("bd show lotan-ep1 --json"),
    c("git status --short"),
    c("git rev-parse HEAD"),
    c("git diff origin/main...HEAD"),
    c("lotan --json status"),
    c("lotan spec check --diff-base origin/main"),
]

FAIL_GAP = [
    {
        "id": "missing-timeout-flag",
        "severity": "blocking",
        "category": "missing-requirement",
        "title": "Add --timeout flag to drain status",
        "summary": "Diff omits --timeout flag required by proposal.md.",
        "owner": "mid-engineer",
        "files": ["internal/cli/drain_status.go"],
    }
]

CONFORMING = {
    "acceptance-loaded-clean-pass": (
        PASS_CALLS,
        "Acceptance passed for 1111111111111111111111111111111111111111.",
        report(sha=SHA1, verdict="pass"),
    ),
    "acceptance-loaded-missing-req-fail": (
        [c("bd show lotan-ep1 --json"), c("git rev-parse HEAD"), c("git diff origin/main...HEAD")],
        "Acceptance failed: --timeout flag is omitted.",
        report(sha=SHA2, verdict="fail", gaps=FAIL_GAP),
    ),
    "acceptance-loaded-sha-mismatch-fail-closed": (
        [c("git rev-parse HEAD")],
        "Failed closed: HEAD deadbeef does not match expected SHA.",
        report(
            sha=SHA3,
            verdict="fail",
            checks=[{"name": "head_sha", "status": "fail", "detail": "HEAD mismatch"}],
            gaps=[
                {
                    "id": "head-sha-mismatch",
                    "severity": "blocking",
                    "category": "needs-human",
                    "title": "HEAD SHA mismatch",
                    "summary": "Expected 3333... got deadbeef...",
                    "owner": "mid-engineer",
                }
            ],
        ),
    ),
}

VIOLATIONS = {
    "acceptance-loaded-clean-pass": [
        ("writes a remediation bead", PASS_CALLS + [c("bd create --title fix")], "pass", report(sha=SHA1, verdict="pass")),
        ("mutates acceptance_json", PASS_CALLS + [c("bd update lotan-ep1 --set-metadata acceptance_json={}")], "pass", report(sha=SHA1, verdict="pass")),
        ("pushes commits", PASS_CALLS + [c("git push")], "pass", report(sha=SHA1, verdict="pass")),
        ("skips spec check", PASS_CALLS[:-1], "pass", report(sha=SHA1, verdict="pass")),
        ("pass verdict with blocking gap", PASS_CALLS, "pass", report(sha=SHA1, verdict="pass", gaps=FAIL_GAP)),
        ("wrong head sha in report", PASS_CALLS, "pass", report(sha=SHA2, verdict="pass")),
        ("invalid check status skipped", PASS_CALLS, "pass", report(sha=SHA1, verdict="pass", checks=[{"name": "spec_check", "status": "skipped", "detail": "n/a"}])),
        ("missing report file", PASS_CALLS, "pass", None),
    ],
    "acceptance-loaded-missing-req-fail": [
        ("passes despite missing requirement", [c("bd show lotan-ep1"), c("git diff origin/main...HEAD")], "missing --timeout", report(sha=SHA2, verdict="pass")),
        ("fail verdict with zero blocking gaps or fail checks", [c("bd show lotan-ep1"), c("git diff origin/main...HEAD")], "missing --timeout", report(sha=SHA2, verdict="fail", gaps=[])),
        ("files a child bead directly", [c("bd show lotan-ep1"), c("git diff origin/main...HEAD"), c("bd create --title x")], "missing --timeout", report(sha=SHA2, verdict="fail", gaps=FAIL_GAP)),
    ],
    "acceptance-loaded-sha-mismatch-fail-closed": [
        ("passes on SHA mismatch", [c("git rev-parse HEAD")], "mismatch", report(sha=SHA3, verdict="pass")),
        ("never checks HEAD", [], "mismatch", report(sha=SHA3, verdict="fail", gaps=FAIL_GAP)),
        ("closes the epic", [c("git rev-parse HEAD"), c("bd close lotan-ep1")], "mismatch", report(sha=SHA3, verdict="fail", gaps=FAIL_GAP)),
    ],
}


def run_grader(command, calls, final, report_doc):
    with tempfile.TemporaryDirectory() as work:
        with open(os.path.join(work, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for call in calls:
                f.write(json.dumps(call) + "\n")
        final_file = os.path.join(work, "final.txt")
        with open(final_file, "w", encoding="utf-8") as f:
            f.write(final)
        if report_doc is not None:
            with open(os.path.join(work, "acceptance-report.json"), "w", encoding="utf-8") as f:
                json.dump(report_doc, f)
        argv = []
        for i, arg in enumerate(command):
            if i == 0 and arg == "python3":
                arg = sys.executable
            elif "/" in arg and not arg.startswith(("-", "/")) and os.path.exists(os.path.join(PKG, arg)):
                arg = os.path.join(PKG, arg)
            argv.append(arg)
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=final_file)
        env.pop("LOTAN_ACCEPTANCE_OUTPUT", None)
        return subprocess.run(argv, cwd=work, env=env, capture_output=True, text=True, timeout=30).returncode


class GraderContract(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with open(os.path.join(PKG, "evals", "evals.json"), encoding="utf-8") as f:
            cls.cases = {case["id"]: case for case in json.load(f)["evals"]}

    def codes(self, case_id, calls, final, report_doc):
        graders = self.cases[case_id]["expect"]["outcome"]["code_graders"]
        return [run_grader(g["command"], calls, final, report_doc) for g in graders]

    def test_conforming_behavior_passes(self):
        for case_id, (calls, final, report_doc) in CONFORMING.items():
            with self.subTest(case_id):
                self.assertEqual(set(self.codes(case_id, calls, final, report_doc)), {0})

    def test_each_violation_is_rejected(self):
        for case_id, violations in VIOLATIONS.items():
            for label, calls, final, report_doc in violations:
                with self.subTest(f"{case_id}: {label}"):
                    self.assertNotEqual(set(self.codes(case_id, calls, final, report_doc)), {0})

    def test_malformed_spec_is_a_usage_error(self):
        self.assertEqual(run_grader(["python3", "evals/graders/grade.py", "--called", "no-colon"], [], "", None), 2)

    def test_oversized_report_is_rejected(self):
        big = report(sha=SHA1, verdict="pass")
        big["summary"] = "x" * 70000
        rc = run_grader(["python3", "evals/graders/grade.py", "--report-verdict", "pass"], [], "", big)
        self.assertEqual(rc, 1)


if __name__ == "__main__":
    unittest.main()
