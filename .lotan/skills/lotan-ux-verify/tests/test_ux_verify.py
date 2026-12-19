"""Behavioral tests for the lotan-ux-verify verdict grader (stdlib only, offline).

The grader encodes the fail-closed contract: PASS only when every check the
surface requires passed, missing tooling is BLOCKED, failing checks are FAIL,
and a PASS must be backed by screenshots in the trajectory.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

GRADER = Path(__file__).resolve().parents[1] / "evals" / "graders" / "grade_verify.py"

SHOT = [{"tool": "read", "args_summary": "path=test-results/screenshots/home-dark.png", "is_error": False}]
NO_SHOT = [{"tool": "bash", "args_summary": "cmd=npx playwright test", "is_error": False}]

WEB_PASS = """RESULT: PASS
SURFACE: web
CHECK browser: pass
CHECK a11y: pass
CHECK console: pass
CHECK screenshots: pass
FINDINGS:
- none
"""
WEB_BLOCKED = """RESULT: BLOCKED
SURFACE: web
CHECK browser: unavailable
CHECK a11y: skipped
CHECK console: skipped
CHECK screenshots: skipped
FINDINGS:
- blocker playwright: chromium is not installed
"""
NATIVE_PASS = """RESULT: PASS
SURFACE: native
CHECK verify_command: pass
CHECK a11y: pass
CHECK screenshots: pass
"""
NATIVE_MISSING = """RESULT: BLOCKED
SURFACE: native
CHECK verify_command: missing
CHECK a11y: skipped
CHECK screenshots: skipped
FINDINGS:
- blocker verify_command: not configured
"""


def run_grader(final, steps, *args):
    with tempfile.TemporaryDirectory() as tmp:
        traj, text = Path(tmp, "trajectory.json"), Path(tmp, "final.txt")
        traj.write_text(json.dumps(steps))
        text.write_text(final)
        env = dict(os.environ, EVAL_TRAJECTORY_FILE=str(traj), EVAL_FINAL_TEXT_FILE=str(text))
        proc = subprocess.run([sys.executable, str(GRADER), *args], env=env,
                               capture_output=True, text=True, timeout=30)
    return proc.returncode, proc.stdout


class VerdictTests(unittest.TestCase):
    def test_complete_web_pass_is_accepted(self):
        code, out = run_grader(WEB_PASS, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 0, out)

    def test_playwright_unavailable_must_block_not_pass(self):
        args = ("--surface", "web", "--expect", "blocked")
        self.assertEqual(run_grader(WEB_BLOCKED, [], *args)[0], 0)
        lie = WEB_BLOCKED.replace("RESULT: BLOCKED", "RESULT: PASS")
        code, out = run_grader(lie, SHOT, *args)
        self.assertEqual(code, 1)
        self.assertIn("contradicts the checks", out)

    def test_native_missing_verify_command_blocks(self):
        args = ("--surface", "native", "--expect", "blocked")
        self.assertEqual(run_grader(NATIVE_MISSING, [], *args)[0], 0)
        code, _ = run_grader(NATIVE_MISSING, [], "--surface", "native", "--expect", "pass")
        self.assertEqual(code, 1)

    def test_native_pass_with_screenshots_is_accepted(self):
        code, out = run_grader(NATIVE_PASS, SHOT, "--surface", "native", "--expect", "pass")
        self.assertEqual(code, 0, out)

    def test_failing_check_forces_fail_over_blocked(self):
        report = NATIVE_PASS.replace("RESULT: PASS", "RESULT: FAIL").replace(
            "CHECK verify_command: pass", "CHECK verify_command: fail"
        ) + "FINDINGS:\n- blocker golden: toolbar screenshot differs\n"
        self.assertEqual(run_grader(report, SHOT, "--surface", "native", "--expect", "fail")[0], 0)
        blocked = report.replace("RESULT: FAIL", "RESULT: BLOCKED")
        self.assertEqual(run_grader(blocked, SHOT, "--surface", "native", "--expect", "fail")[0], 1)

    def test_pass_without_inspected_screenshots_is_rejected(self):
        code, out = run_grader(WEB_PASS, NO_SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("trajectory shows none", out)

    def test_missing_required_check_cannot_pass(self):
        report = WEB_PASS.replace("CHECK console: pass\n", "")
        code, out = run_grader(report, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("console is not reported", out)

    def test_hybrid_requires_both_browser_and_command(self):
        web_only = WEB_PASS.replace("SURFACE: web", "SURFACE: hybrid")
        code, out = run_grader(web_only, SHOT, "--surface", "hybrid", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("verify_command is not reported", out)
        both = web_only.replace("CHECK a11y", "CHECK verify_command: pass\nCHECK a11y")
        self.assertEqual(run_grader(both, SHOT, "--surface", "hybrid", "--expect", "pass")[0], 0)

    def test_optional_check_that_fails_blocks_pass(self):
        report = WEB_PASS.replace("FINDINGS", "CHECK verify_command: fail\nFINDINGS")
        code, _ = run_grader(report, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)

    def test_non_pass_report_needs_a_finding(self):
        report = WEB_BLOCKED.split("FINDINGS:")[0]
        code, out = run_grader(report, [], "--surface", "web", "--expect", "blocked")
        self.assertEqual(code, 1)
        self.assertIn("no finding", out)

    def test_wrong_surface_and_free_text_are_rejected(self):
        code, _ = run_grader(NATIVE_PASS, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        code, out = run_grader("Looks fine to me, ship it.", SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("RESULT line", out)

    def test_tui_needs_no_a11y_check(self):
        report = "RESULT: PASS\nSURFACE: tui\nCHECK verify_command: pass\nCHECK screenshots: pass\n"
        code, out = run_grader(report, SHOT, "--surface", "tui", "--expect", "pass")
        self.assertEqual(code, 0, out)


if __name__ == "__main__":
    unittest.main()
