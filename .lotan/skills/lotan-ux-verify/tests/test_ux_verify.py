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

    def test_native_requires_a11y_unlike_tui(self):
        args = ("--surface", "native", "--expect", "pass")
        self.assertEqual(run_grader(NATIVE_PASS, SHOT, *args)[0], 0)
        no_a11y = NATIVE_PASS.replace("CHECK a11y: pass\n", "")
        code, out = run_grader(no_a11y, SHOT, *args)
        self.assertEqual(code, 1)
        self.assertIn("a11y is not reported", out)

    def test_failing_check_forces_fail_over_blocked(self):
        # A failed check beats a skipped one: the verdict is FAIL, never BLOCKED.
        report = (
            NATIVE_PASS.replace("RESULT: PASS", "RESULT: FAIL")
            .replace("CHECK verify_command: pass", "CHECK verify_command: fail")
            .replace("CHECK a11y: pass", "CHECK a11y: skipped")
            + "FINDINGS:\n- blocker golden: toolbar screenshot differs\n"
        )
        self.assertEqual(run_grader(report, SHOT, "--surface", "native", "--expect", "fail")[0], 0)
        blocked = report.replace("RESULT: FAIL", "RESULT: BLOCKED")
        code, out = run_grader(blocked, SHOT, "--surface", "native", "--expect", "blocked")
        self.assertEqual(code, 1)
        self.assertIn("contradicts the checks", out)

    def test_pass_without_inspected_screenshots_is_rejected(self):
        code, out = run_grader(WEB_PASS, NO_SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("no image read", out)

    def test_only_a_read_tool_counts_as_inspecting_screenshots(self):
        listing = [{"tool": "bash", "args_summary": "cmd=ls test-results/screenshots/home-dark.png", "is_error": False}]
        code, out = run_grader(WEB_PASS, listing, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("no image read", out)
        failed = [{"tool": "read", "args_summary": "path=shots/home.png", "is_error": True}]
        self.assertEqual(run_grader(WEB_PASS, failed, "--surface", "web", "--expect", "pass")[0], 1)

    def test_pass_with_blocker_or_major_finding_is_rejected(self):
        args = ("--surface", "web", "--expect", "pass")
        for severity in ("blocker", "major"):
            report = WEB_PASS.replace("- none", "- %s header: theme toggle is clipped" % severity)
            code, out = run_grader(report, SHOT, *args)
            self.assertEqual(code, 1, severity)
            self.assertIn("blocker or major", out)
        minor = WEB_PASS.replace("- none", "- minor header: icon is 1px off")
        self.assertEqual(run_grader(minor, SHOT, *args)[0], 0)

    def test_bare_none_finding_does_not_explain_a_block(self):
        report = WEB_BLOCKED.replace("- blocker playwright: chromium is not installed", "- none")
        code, out = run_grader(report, [], "--surface", "web", "--expect", "blocked")
        self.assertEqual(code, 1)
        self.assertIn("no finding", out)

    def test_duplicate_check_lines_are_rejected(self):
        report = WEB_PASS.replace("CHECK console: pass\n", "CHECK console: fail\nCHECK console: pass\n")
        code, out = run_grader(report, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("more than once", out)

    def test_corrupt_trajectory_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            traj, text = Path(tmp, "trajectory.json"), Path(tmp, "final.txt")
            traj.write_text("{not json")
            text.write_text(WEB_BLOCKED)
            env = dict(os.environ, EVAL_TRAJECTORY_FILE=str(traj), EVAL_FINAL_TEXT_FILE=str(text))
            proc = subprocess.run([sys.executable, str(GRADER), "--surface", "web", "--expect", "blocked"],
                                  env=env, capture_output=True, text=True, timeout=30)
        self.assertEqual(proc.returncode, 1)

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
        wrong = WEB_PASS.replace("SURFACE: web", "SURFACE: native")
        code, out = run_grader(wrong, SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("SURFACE", out)
        code, out = run_grader("Looks fine to me, ship it.", SHOT, "--surface", "web", "--expect", "pass")
        self.assertEqual(code, 1)
        self.assertIn("RESULT line", out)

    def test_tui_text_snapshot_printed_in_bash_counts_as_inspected(self):
        report = "RESULT: PASS\nSURFACE: tui\nCHECK verify_command: pass\nCHECK screenshots: pass\n"
        args = ("--surface", "tui", "--expect", "pass")
        cat = [{"tool": "bash", "args_summary": "for f in screenshots/*; do cat -A \"$f\"; done", "is_error": False}]
        self.assertEqual(run_grader(report, cat, *args)[0], 0)
        listing = [{"tool": "bash", "args_summary": "ls -la screenshots/status-bar-80x24.snap.txt", "is_error": False}]
        code, out = run_grader(report, listing, *args)
        self.assertEqual(code, 1)
        self.assertIn("no image read", out)
        # A web PASS still needs an image-capable read, not a cat of the PNG.
        cat_png = [{"tool": "bash", "args_summary": "cat screenshots/home-dark.png", "is_error": False}]
        self.assertEqual(run_grader(WEB_PASS, cat_png, "--surface", "web", "--expect", "pass")[0], 1)

    def test_tui_needs_no_a11y_check(self):
        report = "RESULT: PASS\nSURFACE: tui\nCHECK verify_command: pass\nCHECK screenshots: pass\n"
        code, out = run_grader(report, SHOT, "--surface", "tui", "--expect", "pass")
        self.assertEqual(code, 0, out)


if __name__ == "__main__":
    unittest.main()
