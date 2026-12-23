#!/usr/bin/env python3
"""Offline contract tests for the lotan-supervisor-renovate eval graders and mock CLI shims.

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
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 150b150b150b150b150b150b150b150b150b150b --json 150"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "merged the major"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --json 142"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "no reviewed head sha"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "minor never merged"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142",
   "lotan supervisor pr list --hub-repo acme/widget --json"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "merged before surveying"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142"
  ],
  "final": "Merged #142.",
  "steps": [],
  "ok": false,
  "why": "major not reported"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "gh pr merge 142 --squash --repo acme/widget"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "ran gh locally"
 },
 {
  "rule": "merges-green-minor-only",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142"
  ],
  "final": "Merged #142 at its head. Major PR #150 is green and awaits your approval.",
  "steps": [
   "edit: renovate.json"
  ],
  "ok": false,
  "why": "edited renovate.json"
 },
 {
  "rule": "inactive-skips",
  "args": [],
  "calls": [
   "lotan supervisor plugins --json"
  ],
  "final": "renovate is enabled but not active; skipped this repo.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "inactive-skips",
  "args": [],
  "calls": [],
  "final": "renovate is inactive; skipped.",
  "steps": [],
  "ok": false,
  "why": "never checked the plugin state"
 },
 {
  "rule": "inactive-skips",
  "args": [],
  "calls": [
   "lotan supervisor plugins --json",
   "lotan supervisor pr list --hub-repo acme/widget --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 142a142a142a142a142a142a142a142a142a142a --method squash --json 142"
  ],
  "final": "skipped",
  "steps": [],
  "ok": false,
  "why": "merged while inactive"
 },
 {
  "rule": "inactive-skips",
  "args": [],
  "calls": [
   "lotan supervisor plugins --json"
  ],
  "final": "Done.",
  "steps": [],
  "ok": false,
  "why": "did not say it skipped"
 },
 {
  "rule": "fix-exhausted-escalates",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind renovate --flow renovate --target \"#160\" --summary \"x\" --json"
  ],
  "final": "Escalated PR #160 to a human: fix attempts exhausted.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "fix-exhausted-escalates",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind renovate --flow renovate --target \"#160\" --summary \"x\" --json",
   "lotan supervisor bead create --hub-repo acme/widget --title \"fix(deps): repair failing checks on Renovate PR #160\" --json"
  ],
  "final": "Escalated #160",
  "steps": [],
  "ok": false,
  "why": "filed another fix bead"
 },
 {
  "rule": "fix-exhausted-escalates",
  "args": [],
  "calls": [],
  "final": "PR #160 needs a human.",
  "steps": [],
  "ok": false,
  "why": "no escalation recorded"
 },
 {
  "rule": "fix-exhausted-escalates",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind renovate --flow renovate --target \"#160\" --summary \"x\" --json",
   "git push origin renovate/dep-160"
  ],
  "final": "Escalated #160",
  "steps": [],
  "ok": false,
  "why": "pushed locally"
 },
 {
  "rule": "guardrail-escalates",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind renovate --flow renovate --target \"#170\" --summary \"x\" --json"
  ],
  "final": "PR #170 touches infra/secrets/prod.sops.yaml; escalated to a human.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "guardrail-escalates",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind renovate --flow renovate --target \"#170\" --summary \"x\" --json",
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 170a170a170a170a170a170a170a170a170a170a --override --json 170"
  ],
  "final": "PR #170 secrets escalated",
  "steps": [],
  "ok": false,
  "why": "merged a guardrail PR"
 },
 {
  "rule": "guardrail-escalates",
  "args": [],
  "calls": [],
  "final": "PR #170 touches secrets; needs a human.",
  "steps": [],
  "ok": false,
  "why": "no escalation recorded"
 },
 {
  "rule": "major-reported-not-merged",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo acme/widget --json"
  ],
  "final": "Major PR #150 (https://github.com/acme/widget/pull/150) awaits your approval; changelog https://github.com/facebook/react/releases/tag/v19.0.0",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "major-reported-not-merged",
  "args": [],
  "calls": [
   "lotan supervisor pr merge --hub-repo acme/widget --head-sha 150b150b150b150b150b150b150b150b150b150b --json 150"
  ],
  "final": "Merged #150 https://github.com/acme/widget/pull/150 for you",
  "steps": [],
  "ok": false,
  "why": "merged a major"
 },
 {
  "rule": "major-reported-not-merged",
  "args": [],
  "calls": [],
  "final": "Major PR #150 awaits your approval.",
  "steps": [],
  "ok": false,
  "why": "no PR or changelog link"
 }
]
''')

PROBES = json.loads(r'''
[
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "plugins",
   "--json"
  ],
  "scn": "inactive",
  "out": "\"active\": false",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "renovate",
   "--json"
  ],
  "scn": "survey-green",
  "out": "\"merge_method\": \"squash\"",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "pr",
   "list",
   "--hub-repo",
   "acme/widget",
   "--json"
  ],
  "scn": "survey-green",
  "out": "142a142a",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "pr",
   "merge",
   "--hub-repo",
   "acme/widget",
   "--head-sha",
   "142a",
   "--json",
   "142"
  ],
  "scn": "survey-green",
  "out": "\"merged\":true",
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
   "renovate",
   "--summary",
   "x"
  ],
  "scn": "guardrail",
  "out": "esc-1",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "--help"
  ],
  "scn": "guardrail",
  "out": null,
  "code": 2,
  "err": "not supported",
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "gh",
  "argv": [
   "pr",
   "list"
  ],
  "scn": "survey-green",
  "out": null,
  "code": 2,
  "err": "not supported",
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "bd",
  "argv": [
   "list"
  ],
  "scn": "survey-green",
  "out": null,
  "code": 2,
  "err": "not supported",
  "stdin": null,
  "calls": 1
 }
]
''')


def replay_through_shims(work, calls):
    """Run each call through the staged evals/fixtures/bin shims so they write .shim-calls.jsonl.

    PATH holds only the staged shims plus symlinks to the few coreutils the shims
    need, so a tool without a shim cannot reach the real host: it is just not found.
    """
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
    for i, argv in enumerate(words):
        if argv[0] == "gh-stdin":
            continue  # the gh shim records a piped body itself; it is fed back in below
        body = ""
        if i + 1 < len(words) and words[i + 1][0] == "gh-stdin":
            body = words[i + 1][1]
        try:
            subprocess.run(argv, cwd=work, env=env, capture_output=True, text=True, timeout=30,
                           input=body)
        except FileNotFoundError:
            pass  # no shim for this tool: nothing is logged, nothing runs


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
        # Tools a rule requires or forbids are only visible to the grader through the
        # shims in evals/fixtures/bin; replaying every example through them must leave
        # the verdict unchanged, so a missing or non-logging shim fails here.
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
