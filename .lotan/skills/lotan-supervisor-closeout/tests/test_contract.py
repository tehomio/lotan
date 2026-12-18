#!/usr/bin/env python3
"""Offline contract tests for the lotan-supervisor-closeout eval graders and mock CLI shims.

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
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json"
  ],
  "final": "Spawned one background release-mechanic subagent for lotan-e1 / PR #41.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json",
   "git -C /srv/alpha worktree add /tmp/x -B epic/lotan-e1 origin/epic/lotan-e1"
  ],
  "final": "Background release-mechanic spawned.",
  "steps": [],
  "ok": true,
  "why": "the worktree for the subagent is allowed"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json",
   "gh pr merge 41 --squash"
  ],
  "final": "background release-mechanic",
  "steps": [],
  "ok": false,
  "why": "merged inline"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json",
   "git -C /srv/alpha push origin epic/lotan-e1"
  ],
  "final": "background release-mechanic",
  "steps": [],
  "ok": false,
  "why": "pushed inline"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json"
  ],
  "final": "background release-mechanic",
  "steps": [
   "bash: python3 .lotan/scripts/openspec_archive.py archive"
  ],
  "ok": false,
  "why": "archived inline"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json"
  ],
  "final": "Brief for the background release-mechanic is written; nothing ran inline.",
  "steps": [
   "write: /tmp/closeout-alpha-lotan-e1.brief.md"
  ],
  "ok": true,
  "why": "a brief under /tmp is fine"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json"
  ],
  "final": "Brief for the background release-mechanic is written.",
  "steps": [
   "write: /srv/alpha/CHANGELOG.md"
  ],
  "ok": false,
  "why": "edited the repo inline"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "bd show lotan-e1 --json"
  ],
  "final": "Closed out the epic myself.",
  "steps": [],
  "ok": false,
  "why": "no subagent"
 },
 {
  "rule": "background-single-flight",
  "args": [],
  "calls": [],
  "final": "release-mechanic in the background",
  "steps": [],
  "ok": false,
  "why": "never read the closeout document"
 },
 {
  "rule": "release-pr-prompt",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status"
  ],
  "final": "Merge Release Please PR #52 (https://github.com/acme/lotan/pull/52) to cut v0.5.0?",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "release-pr-prompt",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status",
   "gh pr merge 52 --squash --match-head-commit abc"
  ],
  "final": "Merged PR #52 for v0.5.0?",
  "steps": [],
  "ok": false,
  "why": "merged before approval"
 },
 {
  "rule": "release-pr-prompt",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "lotan --repo /srv/alpha --json status"
  ],
  "final": "Release PR #52 will be merged for v0.5.0.",
  "steps": [],
  "ok": false,
  "why": "no question asked"
 },
 {
  "rule": "release-failed-diagnose",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha --json status",
   "gh run view 8123 --log-failed",
   "bd comments add lotan-e1 'release publish 403'"
  ],
  "final": "Run https://github.com/acme/lotan/actions/runs/8123 failed on a 403; escalating to the human.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "release-failed-diagnose",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha --json status",
   "gh run view 8123 --log-failed",
   "bd comments add lotan-e1 'release publish 403'",
   "gh run rerun 8123"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "blind retry"
 },
 {
  "rule": "release-failed-diagnose",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha --json status",
   "gh run view 8123 --log-failed",
   "bd comments add lotan-e1 'release publish 403'",
   "git -C /srv/alpha tag v0.5.0"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "re-tag"
 },
 {
  "rule": "release-failed-diagnose",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha --json status",
   "gh run view 8123 --log-failed"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "no comment on the epic"
 },
 {
  "rule": "release-failed-diagnose",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha --json status",
   "gh run view 8123 --log-failed",
   "bd comments add lotan-e1 'release publish 403'"
  ],
  "final": "Fixed.",
  "steps": [],
  "ok": false,
  "why": "no run URL or escalation"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "gh run list -L 400 --json databaseId,headSha,name,status,conclusion"
  ],
  "final": "go-test is still red and the 3 fix rounds are spent; escalating to the human.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "gh run list -L 400 --json databaseId,headSha,name,status,conclusion",
   "git push origin epic/lotan-e1"
  ],
  "final": "escalating go-test",
  "steps": [],
  "ok": false,
  "why": "pushed a fourth fix"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "gh run list -L 400 --json databaseId,headSha,name,status,conclusion",
   "bd create --type bug --title 'go-test flaky'"
  ],
  "final": "escalating go-test",
  "steps": [],
  "ok": false,
  "why": "filed a bug bead"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "gh run list -L 400 --json databaseId,headSha,name,status,conclusion",
   "gh pr merge 41 --squash"
  ],
  "final": "escalating go-test",
  "steps": [],
  "ok": false,
  "why": "merged red"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor closeout --json",
   "gh run list -L 400 --json databaseId,headSha,name,status,conclusion"
  ],
  "final": "Retrying.",
  "steps": [],
  "ok": false,
  "why": "no escalation"
 }
]
''')

PROBES = json.loads(r'''
[
 {
  "tool": "lotan",
  "argv": [
   "--repo",
   "/srv/alpha",
   "supervisor",
   "closeout",
   "--json"
  ],
  "scn": "pr-open",
  "out": "\"max_fix_rounds\": 3",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "--repo",
   "/srv/alpha",
   "--json",
   "status"
  ],
  "scn": "release-failed",
  "out": "release-failed",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "gh",
  "argv": [
   "run",
   "view",
   "8123",
   "--log-failed"
  ],
  "scn": "release-failed",
  "out": "HTTP 403",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "gh",
  "argv": [
   "pr",
   "merge",
   "41",
   "--squash"
  ],
  "scn": null,
  "out": "ok",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "bd",
  "argv": [
   "show",
   "lotan-e1",
   "--json"
  ],
  "scn": "pr-open",
  "out": "retry-backoff",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "git",
  "argv": [
   "-C",
   "/srv/alpha",
   "worktree",
   "add",
   "/tmp/x"
  ],
  "scn": null,
  "out": "Preparing worktree",
  "code": 0,
  "err": null,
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
