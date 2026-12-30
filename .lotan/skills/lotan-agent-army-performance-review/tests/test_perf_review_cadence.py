#!/usr/bin/env python3
"""Offline behavioral tests for .lotan/scripts/perf_review_cadence.py."""

from __future__ import annotations

import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parents[4]
SCRIPT = REPO_ROOT / ".lotan" / "scripts" / "perf_review_cadence.py"


def run_cadence(*args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(SCRIPT), *args],
        capture_output=True,
        text=True,
        timeout=15,
    )


class PerfReviewCadenceTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.state = self.tmp / "perf-review-last.json"

    def test_missing_state_is_due_and_stays_readonly(self) -> None:
        res = run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T12:00:00Z",
            "--version-override", "0.29.1",
        )
        self.assertEqual(res.returncode, 1)
        self.assertIn("lotan-agent-army-performance-review", res.stdout)
        self.assertIn("weekly", res.stdout)
        self.assertIn(str(SCRIPT.resolve()), res.stdout)
        self.assertFalse(self.state.exists(), "check mode must not create state file")

    def test_record_then_within_window_same_minor_is_quiet_pass(self) -> None:
        rec = run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T12:00:00Z",
            "--version-override", "0.29.1-rc.10",
            "--record",
        )
        self.assertEqual(rec.returncode, 0, rec.stderr)
        self.assertTrue(self.state.is_file())
        self.assertEqual(self.state.stat().st_mode & 0o777, 0o600)

        # Patch bump within 7d should stay quiet.
        chk = run_cadence(
            "--state-file", str(self.state),
            "--now", "2027-01-05T11:59:59Z",
            "--version-override", "0.29.2",
        )
        self.assertEqual(chk.returncode, 0, chk.stdout + chk.stderr)
        self.assertEqual(chk.stdout.strip(), "")

    def test_weekly_elapsed_triggers_reminder(self) -> None:
        run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-23T12:00:00Z",
            "--version-override", "0.29.0",
            "--record",
        )
        chk = run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T12:00:00Z",
            "--version-override", "0.29.1",
            "--json",
        )
        self.assertEqual(chk.returncode, 1)
        doc = json.loads(chk.stdout)
        self.assertTrue(doc["due"])
        self.assertEqual(doc["skill"], "lotan-agent-army-performance-review")
        self.assertTrue(any(r.startswith("weekly:") for r in doc["reasons"]))
        self.assertFalse(any(r.startswith("minor-release:") for r in doc["reasons"]))

    def test_minor_release_bump_triggers_immediately(self) -> None:
        run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T12:00:00Z",
            "--version-override", "0.29.1",
            "--record",
        )
        chk = run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T13:00:00Z",
            "--version-override", "v0.30.0",
            "--json",
        )
        self.assertEqual(chk.returncode, 1)
        doc = json.loads(chk.stdout)
        self.assertTrue(doc["due"])
        self.assertEqual(doc["last_minor"], "0.29")
        self.assertEqual(doc["current_minor"], "0.30")
        self.assertTrue(any(r.startswith("minor-release:") for r in doc["reasons"]))

    def test_record_warns_when_version_unreadable(self) -> None:
        rec = run_cadence(
            "--state-file", str(self.state),
            "--now", "2026-12-30T12:00:00Z",
            "--version-override", "",
            "--record",
        )
        self.assertEqual(rec.returncode, 0)
        self.assertIn("warning", rec.stderr.lower())
        saved = json.loads(self.state.read_text(encoding="utf-8"))
        self.assertEqual(saved["minor_version"], "")


if __name__ == "__main__":
    unittest.main()
