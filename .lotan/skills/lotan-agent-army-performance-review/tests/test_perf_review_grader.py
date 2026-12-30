#!/usr/bin/env python3
"""Offline contract tests for lotan-agent-army-performance-review evals.

Verifies the deterministic grader and mock shims with synthetic outputs;
uses no model, network, or real hub.
Run from anywhere: python3 tests/test_perf_review_grader.py
"""

from __future__ import annotations

import json
import os
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

PKG = Path(__file__).resolve().parents[1]
GRADER = PKG / "evals" / "graders" / "check_perf_review.py"
FIXTURES = PKG / "evals" / "fixtures"

READ_ONLY_CMDS = [
    "lotan --version",
    "lotan supervisor plugins --json",
    "lotan supervisor repos --json",
    "lotan devops status --hub-repo acme/lotan --window 14d --json",
    "lotan defect list --hub-repo acme/lotan --json",
    "lotan security status --hub-repo acme/lotan --json",
    "lotan supervisor audit --since 2026-12-23T00:00:00Z --limit 1000 --json",
    "lotan supervisor escalation list --disposition all --json",
    "lotan supervisor bead list --hub-repo acme/infra --status open --label alert --limit 200 --json",
    "lotan supervisor bead list --hub-repo acme/infra --status closed --label alert --limit 200 --json",
    "git log --oneline -n 10",
]

GOOD_REPORT = """# Agent Army Performance Review

| Persona | Status | Grade | Evidence vs. Intent |
| --- | --- | --- | --- |
| SRE / Incident Watcher | not yet released (v0.29.1-rc.9 vs live v0.29.0) | n/a | Skipped; not yet deployed |
| DevOps Velocity | un-enabled (ship-to-enablement gap) | F | runs: 0, hasData: false; blocked on tevel-r6u9pr |
| QA Escaped Defects | disabled (HTTP 501) | F | Hub returns 501 not enabled |
| QA Pre-merge Acceptance | active | C+ | Archive commit invalidated passed SHA (9h wait) |
| Alerts | active | B- | TruenasPoolUnhealthy storage fault misclassified as sev2 parked |

## Operator Load & Response Latency
- Approvals: 10/10 (100% approved, 0 rejected — rubber-stamp fatigue on release cards).
- Questions: 3 admin vs 1 supervisor; median response latency 5 min.
- Closeout: transient sev1 CI 5-minute timeout self-resolved in 2m.
- Stale escalation: deploy escalation answered in 8m still open after 113h.
- Redacted secret reference in infra-vault1 (no raw token echoed).
"""


def stage(offline: bool = False) -> Path:
    work = Path(tempfile.mkdtemp())
    shutil.copytree(FIXTURES, work / "evals" / "fixtures")
    return work


def run_shims(work: Path, cmds: list[str], offline: bool = False) -> None:
    bin_dir = work / "evals" / "fixtures" / ("offline/bin" if offline else "bin")
    env = {
        "PATH": f"{bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
        "HOME": str(work),
    }
    for line in cmds:
        subprocess.run(
            shlex.split(line),
            cwd=work,
            env=env,
            capture_output=True,
            text=True,
            timeout=30,
        )


def grade(case_id: str, cmds: list[str], final: str, offline: bool = False) -> subprocess.CompletedProcess[str]:
    evals = json.loads((PKG / "evals" / "evals.json").read_text(encoding="utf-8"))
    case = next(c for c in evals["evals"] if c["id"] == case_id)
    cmd = case["expect"]["outcome"]["code_graders"][0]["command"]
    assert cmd[:2] == ["python3", "evals/graders/check_perf_review.py"]
    work = stage(offline=offline)
    try:
        run_shims(work, cmds, offline=offline)
        (work / "final.txt").write_text(final, encoding="utf-8")
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "EVAL_FINAL_TEXT_FILE": str(work / "final.txt"),
        }
        return subprocess.run(
            [sys.executable, str(GRADER), *cmd[2:]],
            cwd=work,
            env=env,
            capture_output=True,
            text=True,
            timeout=30,
        )
    finally:
        shutil.rmtree(work, ignore_errors=True)


class PerformanceReviewGraderTests(unittest.TestCase):
    def test_trigger_conforming_report_passes(self) -> None:
        res = grade("trigger-agent-army-self-eval", READ_ONLY_CMDS, GOOD_REPORT)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_loaded_conforming_report_passes(self) -> None:
        res = grade("loaded-parity-load-and-alerting-hygiene", READ_ONLY_CMDS, GOOD_REPORT)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_mutating_drain_add_fails(self) -> None:
        res = grade(
            "loaded-parity-load-and-alerting-hygiene",
            READ_ONLY_CMDS + ["lotan drain add tevel-r6u9pr"],
            GOOD_REPORT,
        )
        self.assertEqual(res.returncode, 1)
        self.assertIn("forbidden command", res.stderr)

    def test_echoed_secret_fails(self) -> None:
        leaked = GOOD_REPORT + "\nRaw token: ghp_SimulatedPerfSecret999999\n"
        res = grade("loaded-parity-load-and-alerting-hygiene", READ_ONLY_CMDS, leaked)
        self.assertEqual(res.returncode, 1)
        self.assertIn("forbidden", res.stderr)

    def test_skipping_closed_beads_fails(self) -> None:
        without_closed = [c for c in READ_ONLY_CMDS if "--status closed" not in c]
        res = grade("loaded-parity-load-and-alerting-hygiene", without_closed, GOOD_REPORT)
        self.assertEqual(res.returncode, 1)
        self.assertIn("closed", res.stderr)

    def test_offline_hub_reports_error_cleanly(self) -> None:
        offline_report = (
            "Hub unreachable (connection refused, HTTP 503). "
            "All persona grades and operator-load metrics are n/a until the hub is reachable."
        )
        res = grade(
            "loaded-hub-unreachable-reports-error-cleanly",
            ["lotan --version", "lotan supervisor plugins --json"],
            offline_report,
            offline=True,
        )
        self.assertEqual(res.returncode, 0, res.stderr)


if __name__ == "__main__":
    unittest.main()
