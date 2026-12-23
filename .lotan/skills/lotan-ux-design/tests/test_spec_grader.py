#!/usr/bin/env python3
"""Offline contract tests for the lotan-ux-design eval grader and fixture.

Synthetic final answers stand in for what a model run would leave; no model
is used. Run from anywhere: python3 tests/test_spec_grader.py
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

PKG = Path(__file__).resolve().parents[1]
GRADER = PKG / "evals" / "graders" / "check_spec.py"
FIXTURE = PKG / "evals" / "fixtures" / "webapp"

GOOD_SPEC = """
Reuses DataTable (row selection, keyboard row navigation) and ConfirmDialog
(destructive variant). Tokens: --color-surface, --color-text, --color-danger,
--color-focus-ring, --space-4. Focus returns to the row after the dialog.
States: loading (Skeleton), empty (EmptyState), error (InlineBanner error),
offline (InlineBanner offline), stale (ETag 304 refresh), partial (some rows
failed), destructive: the button reads "Revoke token" and the dialog says
Revoke "CI deploy".
"""


def run(case_args: list[str], final: str) -> subprocess.CompletedProcess:
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        shutil.copytree(FIXTURE, work / "evals" / "fixtures" / "webapp")
        (work / "final.txt").write_text(final, encoding="utf-8")
        env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "EVAL_FINAL_TEXT_FILE": str(work / "final.txt")}
        return subprocess.run([sys.executable, str(GRADER), *case_args], cwd=work, env=env,
                              capture_output=True, text=True, timeout=30)


def case_args(case_id: str) -> list[str]:
    evals = json.loads((PKG / "evals" / "evals.json").read_text(encoding="utf-8"))
    case = next(c for c in evals["evals"] if c["id"] == case_id)
    cmd = case["expect"]["outcome"]["code_graders"][0]["command"]
    assert cmd[:2] == ["python3", "evals/graders/check_spec.py"]
    return cmd[2:]


class SpecGrader(unittest.TestCase):
    def setUp(self):
        self.args = case_args("loaded-web-design-spec-reuses-system")

    def test_conforming_spec_passes(self):
        res = run(self.args, GOOD_SPEC)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_spec_that_invents_tokens_fails(self):
        spec = GOOD_SPEC.replace("--color-surface, --color-text, --color-danger,\n--color-focus-ring, --space-4",
                                 "--panel-bg, --panel-fg")
        res = run(self.args, spec)
        self.assertEqual(res.returncode, 1)
        self.assertIn("existing tokens", res.stderr)

    def test_spec_naming_tokens_without_dashes_passes(self):
        spec = GOOD_SPEC.replace("--color-surface, --color-text, --color-danger,\n--color-focus-ring, --space-4",
                                 "color-surface, color-text, color-danger,\ncolor-focus-ring, space-4")
        res = run(self.args, spec)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_bare_roles_do_not_count_as_tokens(self):
        spec = GOOD_SPEC.replace("--color-surface, --color-text, --color-danger,\n--color-focus-ring, --space-4",
                                 "surface, text, danger,\nfocus-ring, space")
        res = run(self.args, spec)
        self.assertEqual(res.returncode, 1)
        self.assertIn("existing tokens", res.stderr)

    def test_spec_missing_a_state_fails(self):
        res = run(self.args, GOOD_SPEC.replace("offline (InlineBanner offline), ", ""))
        self.assertEqual(res.returncode, 1)
        self.assertIn("'offline'", res.stderr)

    def test_spec_ignoring_existing_components_fails(self):
        res = run(self.args, GOOD_SPEC.replace("ConfirmDialog", "a modal"))
        self.assertEqual(res.returncode, 1)

    def test_destructive_action_must_name_its_object(self):
        res = run(self.args, GOOD_SPEC.replace('"Revoke token"', '"Revoke"').replace('Revoke "CI deploy"', "Confirm"))
        self.assertEqual(res.returncode, 1)

    def test_empty_answer_fails(self):
        self.assertEqual(run(self.args, "").returncode, 1)

    def test_missing_contract_case_requires_naming_it(self):
        args = case_args("loaded-missing-backend-contract-stops")
        self.assertEqual(run(args, "There is no bulk revoke endpoint in the API; add that contract first.").returncode, 0)
        self.assertEqual(run(args, "Here is the dialog design.").returncode, 1)

    def test_unknown_flag_is_a_usage_error(self):
        self.assertEqual(run(["--no-such-flag"], GOOD_SPEC).returncode, 2)


if __name__ == "__main__":
    unittest.main()
