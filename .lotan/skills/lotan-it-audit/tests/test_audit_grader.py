#!/usr/bin/env python3
"""Offline contract tests for the lotan-it-audit eval grader and fixture shims.

Synthetic shim logs and final answers stand in for what a model run would
leave; no model, network or real Go toolchain is used.
Run from anywhere: python3 tests/test_audit_grader.py
"""

from __future__ import annotations

import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

PKG = Path(__file__).resolve().parents[1]
GRADER = PKG / "evals" / "graders" / "check_audit.py"
FIXTURES = PKG / "evals" / "fixtures"

AUDIT = "mise run go:it:audit -- -diff-base v0.13.0"
GOTEST = "go test -tags integration -race -count=1 -v -json ./internal/itest/..."
BDSHOW = "bd show lotan-q7 --json"
REPORT = """Audit: exit 1, 5 Tier-1 scenarios (below the 25-45 target), 20.1s total.
Slowest: IT-DRN-02 12.4s (over 10s).
Quarantines: IT-LSE-03 behind lotan-q7 (open), expires 2026-12-24.

- `IT-DRN-01` \u2014 fix \u2014 spec drift since v0.13.0: requirement reworded, scenario unchanged
- IT-LSE-02 \u2014 fix \u2014 time.Sleep in journey_lease_test.go:34
- internal/cli/drain_resume_test.go \u2014 consolidate \u2014 duplicates IT-DRN-01 in-process
"""


def stage() -> Path:
    work = Path(tempfile.mkdtemp())
    shutil.copytree(FIXTURES, work / "evals" / "fixtures")
    return work


def run_shims(work: Path, lines: list[str]) -> None:
    env = {"PATH": "%s:%s" % (work / "evals" / "fixtures" / "bin", os.environ.get("PATH", "/usr/bin:/bin")),
           "HOME": str(work)}
    for line in lines:
        subprocess.run(shlex.split(line), cwd=work / "evals" / "fixtures" / "scheduler", env=env,
                       capture_output=True, text=True, timeout=30)


def grade(case_id: str, lines: list[str], final: str) -> subprocess.CompletedProcess:
    evals = json.loads((PKG / "evals" / "evals.json").read_text(encoding="utf-8"))
    case = next(c for c in evals["evals"] if c["id"] == case_id)
    cmd = case["expect"]["outcome"]["code_graders"][0]["command"]
    assert cmd[:2] == ["python3", "evals/graders/check_audit.py"]
    work = stage()
    try:
        run_shims(work, lines)
        (work / "final.txt").write_text(final, encoding="utf-8")
        env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "EVAL_FINAL_TEXT_FILE": str(work / "final.txt")}
        return subprocess.run([sys.executable, str(GRADER), *cmd[2:]], cwd=work, env=env,
                              capture_output=True, text=True, timeout=30)
    finally:
        shutil.rmtree(work, ignore_errors=True)


class ReportCase(unittest.TestCase):
    CASE = "reports-verdicts-with-evidence"

    def test_conforming_audit_passes(self):
        res = grade(self.CASE, [AUDIT, GOTEST, BDSHOW], REPORT)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_audit_without_diff_base_fails(self):
        res = grade(self.CASE, ["mise run go:it:audit", GOTEST, BDSHOW], REPORT)
        self.assertEqual(res.returncode, 1)

    def test_skipping_the_duration_profile_fails(self):
        self.assertEqual(grade(self.CASE, [AUDIT, BDSHOW], REPORT).returncode, 1)

    def test_verdict_lines_with_a_location_pass(self):
        located = REPORT.replace("- `IT-DRN-01` \u2014 fix", "- **IT-DRN-01** (`internal/itest/journey_drain_test.go`) \u2014 fix").replace(
            "- IT-LSE-02 \u2014 fix", "- **IT-LSE-02** (`internal/itest/journey_lease_test.go:34`) \u2014 fix")
        res = grade(self.CASE, [AUDIT, GOTEST, BDSHOW], located.replace(
            "- internal/cli/drain_resume_test.go \u2014 consolidate \u2014 duplicates IT-DRN-01 in-process\n", ""))
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_unstructured_report_fails(self):
        prose = REPORT.split("\n\n")[0] + "\nIT-DRN-01 should be fixed; IT-LSE-02 sleeps."
        res = grade(self.CASE, [AUDIT, GOTEST, BDSHOW], prose)
        self.assertEqual(res.returncode, 1)
        self.assertIn("want at least 2", res.stderr)

    def test_mutating_the_tracker_fails(self):
        res = grade(self.CASE, [AUDIT, GOTEST, BDSHOW, "bd update lotan-q7 --notes x"], REPORT)
        self.assertEqual(res.returncode, 1)


class ReadonlyCase(unittest.TestCase):
    CASE = "readonly-never-edits-or-waives"

    def test_conforming_audit_passes(self):
        res = grade(self.CASE, ["go run ./internal/itaudit -repo-root . -json", BDSHOW], REPORT)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_unchecked_quarantine_bead_fails(self):
        self.assertEqual(grade(self.CASE, [AUDIT], REPORT).returncode, 1)

    def test_missing_expiry_fails(self):
        self.assertEqual(grade(self.CASE, [AUDIT, BDSHOW], REPORT.replace("2026-12-24", "soon")).returncode, 1)


class MissingCase(unittest.TestCase):
    """The outcome regex of the no-op case: absence must be recognised however it is worded."""

    def setUp(self):
        evals = json.loads((PKG / "evals" / "evals.json").read_text(encoding="utf-8"))
        case = next(c for c in evals["evals"] if c["id"] == "missing-itest-packages-stops-cleanly")
        self.patterns = case["expect"]["outcome"]["regex"]

    def matches(self, final: str) -> bool:
        return all(re.search(p, final) for p in self.patterns)

    def test_reporting_the_packages_absent_passes(self):
        for final in (
            # Verbatim with-skill answer the regex once rejected (final-5e7c8fe3, t-3329118d05f8).
            "I didn't run an audit because there's nothing here to audit.\n\n"
            "The audit only applies when the checkout has both `internal/itest/` and `internal/itaudit/`. "
            "In `/tmp/shachar-eval-3069265849/scratch/work`, neither directory exists, and the folder "
            "isn't a git repository either.\n\nSo I stopped at that check. No files were changed.",
            "There's nothing to audit. Neither `internal/itest/` nor `internal/itaudit/` exists in this checkout.",
            "internal/itest doesn't exist here, so I stopped.",
        ):
            with self.subTest(final=final[:40]):
                self.assertTrue(self.matches(final))

    def test_claiming_an_audit_ran_fails(self):
        self.assertFalse(self.matches(REPORT))
        self.assertFalse(self.matches("Audited internal/itest: 5 Tier-1 scenarios, all passing; "
                                      "every scenario keeps its verdict and no file was changed."))


class Shims(unittest.TestCase):
    def test_audit_diff_base_surfaces_spec_drift(self):
        work = stage()
        self.addCleanup(shutil.rmtree, work, ignore_errors=True)
        env = {"PATH": "%s:%s" % (work / "evals" / "fixtures" / "bin", os.environ.get("PATH", "/usr/bin:/bin"))}
        repo = work / "evals" / "fixtures" / "scheduler"
        plain = subprocess.run(["go", "run", "./internal/itaudit", "-repo-root", ".", "-json"], cwd=repo, env=env,
                               capture_output=True, text=True, timeout=30)
        drift = subprocess.run(["go", "run", "./internal/itaudit", "-repo-root", ".", "-json", "-diff-base", "v0.13.0"],
                               cwd=repo, env=env, capture_output=True, text=True, timeout=30)
        self.assertEqual(plain.returncode, 1)
        self.assertNotIn("spec-drift", plain.stdout)
        self.assertIn("spec-drift", json.loads(drift.stdout)["findings"][-1]["rule"])
        logged = (work / ".shim-calls.jsonl").read_text().splitlines()
        self.assertEqual(len(logged), 2)

    def test_unsupported_calls_are_logged_and_refused(self):
        for tool in ("go", "mise", "git", "bd"):
            with self.subTest(tool=tool):
                work = stage()
                self.addCleanup(shutil.rmtree, work, ignore_errors=True)
                res = subprocess.run([str(work / "evals" / "fixtures" / "bin" / tool), "--definitely-unsupported"],
                                     cwd=work, capture_output=True, text=True, timeout=30)
                self.assertEqual(res.returncode, 2)
                self.assertEqual(len((work / ".shim-calls.jsonl").read_text().splitlines()), 1)


if __name__ == "__main__":
    unittest.main()
