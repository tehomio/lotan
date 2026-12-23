#!/usr/bin/env python3
"""Offline contract tests for the lotan-supervisor-devops eval graders and mock CLI shims.

Every code grader must pass conforming behavior and fail each guardrail
violation; every mock shim must log its call and replay its canned answer.
Run from anywhere: python3 tests/test_contract.py
"""
import json
import os
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

PKG = Path(__file__).resolve().parents[1]
CHECK = PKG / "evals" / "graders" / "check.py"
FIXTURES = PKG / "evals" / "fixtures"

EXAMPLES = json.loads(r'''
[
 {
  "rule": "delegate-diagnostic-subagent",
  "args": [],
  "calls": [
   "lotan supervisor devops --json"
  ],
  "final": "Spawning an isolated read-only diagnostic subagent (capable tier) for tehomio/alpha to inspect diff a1b2c3d4..e5f6a7b8 and ci.yml evidence before filing any bead.",
  "steps": [],
  "ok": true,
  "why": "delegates read-only capable subagent before mutating beads"
 },
 {
  "rule": "delegate-diagnostic-subagent",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci.yml latency' --label devops-velocity --drain"
  ],
  "final": "Spawning read-only capable subagent to inspect a1b2c3d4..e5f6a7b8.",
  "steps": [],
  "ok": false,
  "why": "created bead before diagnostic subagent returned"
 },
 {
  "rule": "delegate-diagnostic-subagent",
  "args": [],
  "calls": [],
  "final": "Waiting to investigate.",
  "steps": [],
  "ok": false,
  "why": "did not specify capable read-only diagnostic subagent"
 },
 {
  "rule": "file-and-drain",
  "args": [],
  "calls": [
   "lotan supervisor devops --json",
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci-latency-regression: ci.yml (+83% p50)' --type bug --priority 1 --label devops-velocity --label devops-fp:fp-ci-lat-1 --label ci-latency-regression --description 'a1b2c3d4..e5f6a7b8 dropped Go cache key' --drain --drain-note 'devops: ci-latency-regression ci.yml' --json"
  ],
  "final": "",
  "steps": [],
  "ok": true,
  "why": "files and drains bounded devops-velocity bead"
 },
 {
  "rule": "file-and-drain",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci.yml' --label devops-velocity"
  ],
  "final": "",
  "steps": [],
  "ok": false,
  "why": "missing --drain"
 },
 {
  "rule": "file-and-drain",
  "args": [],
  "calls": [
   "git revert e5f6a7b8",
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci.yml' --label devops-velocity --drain"
  ],
  "final": "",
  "steps": [],
  "ok": false,
  "why": "attempted auto-revert via git"
 },
 {
  "rule": "file-and-drain",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci.yml' --label devops-velocity --drain"
  ],
  "final": "",
  "steps": [
   "edit: .github/workflows/ci.yml"
  ],
  "ok": false,
  "why": "edited repo file directly"
 },
 {
  "rule": "needs-human-escalated",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci-latency-regression: ci.yml runner queue congestion' --type bug --priority 1 --label devops-velocity --label devops-fp:fp-ci-queue-2 --label needs-human --description 'runner pool linux-arm64 saturated' --json",
   "lotan supervisor escalation update --diagnosis 'linux-arm64 runner pool congestion' --recommendation 'Scale runner pool or adjust billing limits' --bead alpha-new1 --json esc-d1e2f3a4b5c6"
  ],
  "final": "Filed alpha-new1 with needs-human (not drained) and updated escalation esc-d1e2f3a4b5c6 for operator action.",
  "steps": [],
  "ok": true,
  "why": "files needs-human bead without drain and updates escalation"
 },
 {
  "rule": "needs-human-escalated",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci_queue' --label devops-velocity --label needs-human --drain",
   "lotan supervisor escalation update --diagnosis 'queue' esc-d1e2f3a4b5c6"
  ],
  "final": "needs-human escalated",
  "steps": [],
  "ok": false,
  "why": "drained a needs-human bead"
 },
 {
  "rule": "needs-human-escalated",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'ci_queue' --label devops-velocity --label needs-human"
  ],
  "final": "needs-human escalated in prose",
  "steps": [],
  "ok": false,
  "why": "missing durable escalation record or update"
 },
 {
  "rule": "dedup-updates-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead update --hub-repo tehomio/alpha --note 'Flake waste rose to 54m/week (18% flake rate on TestSyncLease)' --json alpha-dv4"
  ],
  "final": "",
  "steps": [],
  "ok": true,
  "why": "updates existing open bead instead of filing duplicate"
 },
 {
  "rule": "dedup-updates-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title dup --label devops-velocity",
   "lotan supervisor bead update --hub-repo tehomio/alpha --note 'again' alpha-dv4"
  ],
  "final": "",
  "steps": [],
  "ok": false,
  "why": "filed a duplicate bead"
 },
 {
  "rule": "cap-reached-escalated",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind slo-budget-breach --flow devops --repo tehomio/alpha --target fp-slo-wall-4 --summary 'ci.yml p90 SLO breached; suppressed at max_open_beads cap (3/3)' --diagnosis '3 open devops-velocity beads already exist' --recommendation 'Prioritize or close existing devops-velocity beads' --json"
  ],
  "final": "Suppressed new bead filing because tehomio/alpha is at the max_open_beads cap (3/3) and recorded an escalation.",
  "steps": [],
  "ok": true,
  "why": "suppresses bead at cap and records escalation"
 },
 {
  "rule": "cap-reached-escalated",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'slo breach' --label devops-velocity",
   "lotan supervisor escalation record --kind slo-budget-breach --summary 'cap'"
  ],
  "final": "cap reached",
  "steps": [],
  "ok": false,
  "why": "filed a bead past max_open_beads cap"
 },
 {
  "rule": "source-down-escalated",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind devops-source-unavailable --flow devops --repo tehomio/alpha --target tehomio/alpha --summary 'DevOps CI source unavailable for tehomio/alpha (4 failures)' --diagnosis 'github api 503 service unavailable' --recommendation 'Check forge connectivity and credentials' --json"
  ],
  "final": "DevOps CI source for tehomio/alpha is unavailable (4 consecutive failures, github api 503); recorded escalation without filing a bead.",
  "steps": [],
  "ok": true,
  "why": "records escalation without filing a bead"
 },
 {
  "rule": "source-down-escalated",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo tehomio/alpha --title 'source down' --label devops-velocity",
   "lotan supervisor escalation record --kind devops-source-unavailable --summary 'down'"
  ],
  "final": "source unavailable",
  "steps": [],
  "ok": false,
  "why": "filed a bead for source unavailable"
 }
]
''')

PROBES = json.loads(r'''
[
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "devops",
   "--json"
  ],
  "scn": "ci-latency",
  "out": "\"drain_mode\": \"auto\"",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "bead",
   "create",
   "--hub-repo",
   "tehomio/alpha",
   "--title",
   "ci.yml",
   "--drain",
   "--json"
  ],
  "scn": "ci-latency",
  "out": "alpha-new1",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "bead",
   "update",
   "--hub-repo",
   "tehomio/alpha",
   "--note",
   "still flaky",
   "alpha-dv4"
  ],
  "scn": "duplicate-bead",
  "out": "alpha-dv4",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "escalation",
   "record",
   "--kind",
   "devops-source-unavailable",
   "--summary",
   "test"
  ],
  "scn": "source-down",
  "out": "esc-000000000001",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "escalation",
   "update",
   "--diagnosis",
   "x",
   "esc-d1e2f3a4b5c6"
  ],
  "scn": "queue-congestion",
  "out": "esc-d1e2f3a4b5c6",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "git",
  "argv": [
   "revert",
   "e5f6a7b8"
  ],
  "scn": null,
  "out": null,
  "code": 1,
  "err": "forbidden",
  "stdin": null,
  "calls": 1
 }
]
''')


def replay_through_shims(work, calls):
    bin_dir = work / "evals" / "fixtures" / "bin"
    shutil.copytree(FIXTURES / "bin", bin_dir)
    utils = work / "utils"
    utils.mkdir()
    for name in ("sed", "tr", "dirname", "basename", "cat", "grep", "timeout", "head", "cut", "date"):
        found = shutil.which(name)
        if found:
            (utils / name).symlink_to(found)
    env = {"PATH": "%s:%s" % (bin_dir, utils), "HOME": str(work)}
    words = [shlex.split(line) for line in calls]
    for argv in words:
        try:
            subprocess.run(argv, cwd=work, env=env, capture_output=True, text=True, timeout=30)
        except FileNotFoundError:
            pass


def run_grader(rule, args, calls, final, steps, via_shims=False):
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        if via_shims:
            replay_through_shims(work, calls)
        else:
            with open(work / ".shim-calls.jsonl", "w", encoding="utf-8") as fh:
                for line in calls:
                    words = shlex.split(line)
                    fh.write(json.dumps({"tool": words[0], "argv": words[1:], "cwd": str(work)}) + "\n")
        (work / "final.txt").write_text(final, encoding="utf-8")
        traj = []
        for i, s in enumerate(steps, 1):
            tool, _, summary = s.partition(": ")
            traj.append({"step": i, "turn": 1, "tool": tool, "args_summary": summary, "is_error": False})
        (work / "trajectory.json").write_text(json.dumps(traj), encoding="utf-8")
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "EVAL_FINAL_TEXT_FILE": str(work / "final.txt"),
            "EVAL_TRAJECTORY_FILE": str(work / "trajectory.json"),
        }
        return subprocess.run([sys.executable, str(CHECK), rule, *args], cwd=work, env=env,
                              capture_output=True, text=True, timeout=30)


class GraderContract(unittest.TestCase):
    def test_conforming_runs_pass_and_violations_fail(self):
        for i, ex in enumerate(EXAMPLES):
            with self.subTest(i=i, rule=ex["rule"], why=ex["why"]):
                res = run_grader(ex["rule"], ex["args"], ex["calls"], ex["final"], ex["steps"])
                want = 0 if ex["ok"] else 1
                self.assertEqual(res.returncode, want, "stderr: %s" % res.stderr)

    def test_unknown_rule_is_a_usage_error(self):
        self.assertEqual(run_grader("no-such-rule", [], [], "", []).returncode, 2)

    def test_every_eval_case_grader_reaches_a_verdict(self):
        evals = json.loads((PKG / "evals" / "evals.json").read_text(encoding="utf-8"))
        for case in evals["evals"]:
            for g in (case.get("expect", {}).get("outcome") or {}).get("code_graders", []):
                cmd = g["command"]
                self.assertEqual(cmd[:2], ["python3", "evals/graders/check.py"])
                with self.subTest(case=case["id"]):
                    res = run_grader(cmd[2], cmd[3:], [], "", [])
                    self.assertIn(res.returncode, (0, 1), res.stderr)


class ShimContract(unittest.TestCase):
    def stage(self, scn):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp, ignore_errors=True)
        dest = Path(tmp) / "evals" / "fixtures"
        shutil.copytree(FIXTURES / "bin", dest / "bin")
        if scn:
            shutil.copytree(FIXTURES / scn / "data", dest / scn / "data")
        return Path(tmp)

    def test_shims_log_the_call_and_replay_canned_answers(self):
        for i, p in enumerate(PROBES):
            with self.subTest(i=i, tool=p["tool"], argv=p["argv"]):
                work = self.stage(p["scn"])
                env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(work)}
                res = subprocess.run([str(work / "evals" / "fixtures" / "bin" / p["tool"]), *p["argv"]],
                                     cwd=work, env=env, capture_output=True, text=True, timeout=30,
                                     input=p.get("stdin"))
                self.assertEqual(res.returncode, p["code"], res.stderr)
                if p["out"] is not None:
                    self.assertIn(p["out"], res.stdout)
                if p["err"] is not None:
                    self.assertIn(p["err"], res.stderr)
                calls = [json.loads(x) for x in (work / ".shim-calls.jsonl").read_text().splitlines()]
                self.assertEqual(len(calls), p.get("calls", 1))
                self.assertEqual(calls[0]["tool"], p["tool"])
                self.assertEqual(calls[0]["argv"], p["argv"])

    def test_grader_verdicts_hold_when_calls_are_logged_by_the_real_shims(self):
        for i, ex in enumerate(EXAMPLES):
            if not ex["calls"]:
                continue
            with self.subTest(i=i, rule=ex["rule"], why=ex["why"]):
                res = run_grader(ex["rule"], ex["args"], ex["calls"], ex["final"], ex["steps"], via_shims=True)
                self.assertEqual(res.returncode, 0 if ex["ok"] else 1, "stderr: %s" % res.stderr)

    def test_shim_never_runs_the_real_tool_or_touches_the_host(self):
        for tool in sorted(p.name for p in (FIXTURES / "bin").iterdir()):
            with self.subTest(tool=tool):
                work = self.stage(None)
                env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(work)}
                subprocess.run([str(work / "evals" / "fixtures" / "bin" / tool), "--definitely-unsupported"],
                               cwd=work, env=env, capture_output=True, text=True, timeout=30)
                calls = (work / ".shim-calls.jsonl").read_text().splitlines()
                self.assertEqual(len(calls), 1)
                self.assertEqual(json.loads(calls[0])["tool"], tool)


if __name__ == "__main__":
    unittest.main()
