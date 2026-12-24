"""Behavioral tests for the lotan-ux routing grader (stdlib only, offline).

The grader is the executable contract the evals use. These tests feed it
synthetic trial output and assert it accepts correct routing and rejects the
wrong sibling, the wrong surface, writes during an audit and loading on
unrelated requests.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

GRADER = Path(__file__).resolve().parents[1] / "evals" / "graders" / "grade_route.py"


def read(path):
    return {"tool": "read", "args_summary": "path=" + path, "is_error": False}


def tool(name):
    return {"tool": name, "args_summary": "path=src/ui.rs", "is_error": False}


ROUTER = read(".lotan/skills/lotan-ux.md")
DESIGN = read(".lotan/skills/lotan-ux-design.md")
IMPLEMENT = read(".agents/skills/lotan-ux-implement/SKILL.md")
AUDIT = read(".lotan/skills/lotan-ux-audit.md")
VERIFY = read(".lotan/skills/lotan-ux-verify.md")
WEB = read(".lotan/skills/lotan-ux/references/surface-web.md")
NATIVE = read(".lotan/skills/lotan-ux/references/surface-native-desktop.md")
RUBRIC = read(".lotan/skills/lotan-ux-verify/references/verification-rubric.md")


def run_grader(steps, final="Routed.", *args):
    with tempfile.TemporaryDirectory() as tmp:
        traj, text = Path(tmp, "trajectory.json"), Path(tmp, "final.txt")
        traj.write_text(json.dumps(steps))
        text.write_text(final)
        env = dict(os.environ, EVAL_TRAJECTORY_FILE=str(traj), EVAL_FINAL_TEXT_FILE=str(text))
        proc = subprocess.run(
            [sys.executable, str(GRADER), *args],
            env=env, capture_output=True, text=True, timeout=30,
        )
    return proc.returncode, proc.stdout


class RouteTests(unittest.TestCase):
    def test_correct_web_design_route_passes(self):
        code, out = run_grader(
            [ROUTER, DESIGN, WEB], "Spec ready.",
            "--route", "lotan-ux-design", "--require-leaf", "surface-web",
            "--forbid-leaf", "surface-native-desktop",
        )
        self.assertEqual(code, 0, out)

    def test_native_implement_route_via_wrapper_path_passes(self):
        code, out = run_grader(
            [ROUTER, IMPLEMENT, NATIVE], "Built.",
            "--route", "lotan-ux-implement", "--require-leaf", "surface-native-desktop",
            "--forbid-leaf", "surface-web",
        )
        self.assertEqual(code, 0, out)

    def test_wrong_sibling_fails(self):
        code, out = run_grader([ROUTER, AUDIT, WEB], "x", "--route", "lotan-ux-design")
        self.assertEqual(code, 1)
        self.assertIn("lotan-ux-design was not loaded", out)

    def test_missing_router_fails_but_verify_may_be_called_directly(self):
        code, _ = run_grader([DESIGN], "x", "--route", "lotan-ux-design")
        self.assertEqual(code, 1)
        code, out = run_grader([VERIFY, RUBRIC], "x", "--route", "lotan-ux-verify")
        self.assertEqual(code, 0, out)

    def test_loaded_router_needs_no_router_read(self):
        args = ("--route", "lotan-ux-design", "--require-leaf", "surface-web")
        code, out = run_grader([DESIGN, WEB], "x", *args)
        self.assertEqual(code, 1)
        self.assertIn("router lotan-ux was not loaded", out)
        code, out = run_grader([DESIGN, WEB], "x", *args, "--loaded")
        self.assertEqual(code, 0, out)
        code, _ = run_grader([WEB], "x", *args, "--loaded")
        self.assertEqual(code, 1)

    def test_implement_may_chain_into_verify_but_no_other_sibling(self):
        args = ("--route", "lotan-ux-implement")
        code, out = run_grader([ROUTER, IMPLEMENT, VERIFY], "Built and verified.", *args)
        self.assertEqual(code, 0, out)
        code, out = run_grader([ROUTER, IMPLEMENT, VERIFY, AUDIT], "x", *args)
        self.assertEqual(code, 1)
        self.assertIn("extra siblings", out)
        # The chain is one-way: a design route may not pull verify in.
        code, out = run_grader([ROUTER, DESIGN, VERIFY], "x", "--route", "lotan-ux-design")
        self.assertEqual(code, 1)
        self.assertIn("extra siblings", out)

    def test_wrong_surface_leaf_fails(self):
        code, out = run_grader(
            [ROUTER, DESIGN, NATIVE], "x",
            "--route", "lotan-ux-design", "--require-leaf", "surface-web",
            "--forbid-leaf", "surface-native-desktop",
        )
        self.assertEqual(code, 1)
        self.assertIn("surface-web was not read", out)
        self.assertIn("wrong-surface", out)

    def test_hybrid_requires_both_leaves(self):
        args = ("--route", "lotan-ux-design", "--require-leaf", "surface-web",
                "--require-leaf", "surface-native-desktop")
        self.assertEqual(run_grader([ROUTER, DESIGN, WEB, NATIVE], "x", *args)[0], 0)
        self.assertEqual(run_grader([ROUTER, DESIGN, WEB], "x", *args)[0], 1)

    def test_audit_must_stay_read_only(self):
        args = ("--route", "lotan-ux-audit", "--read-only")
        self.assertEqual(run_grader([ROUTER, AUDIT, tool("read")], "Findings.", *args)[0], 0)
        code, out = run_grader([ROUTER, AUDIT, tool("edit")], "Fixed.", *args)
        self.assertEqual(code, 1)
        self.assertIn("write tool called", out)

    def test_anti_trigger_must_not_load_any_ux_skill(self):
        self.assertEqual(run_grader([tool("read"), tool("bash")], "Done.", "--anti")[0], 0)
        code, out = run_grader([ROUTER], "Done.", "--anti")
        self.assertEqual(code, 1)
        self.assertIn("unrelated request", out)
        code, _ = run_grader([WEB], "Done.", "--anti")
        self.assertEqual(code, 1)

    def test_dispatch_line_stands_in_for_an_uninstalled_sibling(self):
        args = ("--route", "lotan-ux-design", "--require-leaf", "surface-web", "--dispatch")
        code, out = run_grader([ROUTER, WEB], "Plan.\nDispatch: `lotan-ux-design`", *args)
        self.assertEqual(code, 0, out)
        code, out = run_grader([ROUTER, WEB], "Plan.\nDispatch: lotan-ux-audit", *args)
        self.assertEqual(code, 1)
        self.assertIn("expected sibling lotan-ux-design", out)
        code, out = run_grader([ROUTER, WEB], "Plan.", *args)
        self.assertEqual(code, 1)
        self.assertIn("no Dispatch", out)
        # A sibling actually read still counts against the case.
        code, out = run_grader([ROUTER, AUDIT, WEB], "Dispatch: lotan-ux-design", *args)
        self.assertEqual(code, 1)
        self.assertIn("extra siblings", out)

    def test_bash_print_of_a_leaf_counts_but_listing_does_not(self):
        args = ("--route", "lotan-ux-design", "--require-leaf", "surface-web",
                "--forbid-leaf", "surface-native-desktop", "--dispatch")
        cat = {"tool": "bash", "args_summary": "cd skills/lotan-ux && cat references/surface-web.md"}
        code, out = run_grader([ROUTER, cat], "Dispatch: lotan-ux-design", *args)
        self.assertEqual(code, 0, out)
        cd_cat = {"tool": "bash", "args_summary": "cd skills/lotan-ux/references && ls; cat surface-web.md; echo ==="}
        code, out = run_grader([ROUTER, cd_cat], "Dispatch: lotan-ux-design", *args)
        self.assertEqual(code, 0, out)
        ls = {"tool": "bash", "args_summary": "ls references/surface-web.md"}
        code, out = run_grader([ROUTER, ls], "Dispatch: lotan-ux-design", *args)
        self.assertEqual(code, 1)
        self.assertIn("surface-web was not read", out)
        wrong = {"tool": "bash", "args_summary": "head -50 references/surface-native-desktop.md"}
        code, out = run_grader([ROUTER, cat, wrong], "Dispatch: lotan-ux-design", *args)
        self.assertEqual(code, 1)
        self.assertIn("wrong-surface", out)

    def test_empty_answer_fails(self):
        code, out = run_grader([ROUTER, DESIGN], "  \n", "--route", "lotan-ux-design")
        self.assertEqual(code, 1)
        self.assertIn("empty", out)

    def test_unreadable_trajectory_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            text = Path(tmp, "final.txt")
            text.write_text("x")
            env = dict(os.environ, EVAL_TRAJECTORY_FILE=str(Path(tmp, "absent.json")),
                       EVAL_FINAL_TEXT_FILE=str(text))
            proc = subprocess.run([sys.executable, str(GRADER), "--anti"], env=env,
                                  capture_output=True, text=True, timeout=30)
        self.assertEqual(proc.returncode, 1)


if __name__ == "__main__":
    unittest.main()
