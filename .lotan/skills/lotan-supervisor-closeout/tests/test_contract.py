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
  "rule": "hub-closeout-request",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr list --hub-repo alpha --json",
   "lotan supervisor pr closeout --hub-repo alpha --head-sha abc1234 --json 41"
  ],
  "final": "Requested hub closeout for lotan-e1 / PR #41.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "hub-closeout-request",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr closeout --hub-repo alpha --head-sha abc1234 --json 41",
   "gh pr merge 41 --squash"
  ],
  "final": "Requested closeout for PR #41.",
  "steps": [],
  "ok": false,
  "why": "merged inline with gh"
 },
 {
  "rule": "hub-closeout-request",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr closeout --hub-repo alpha --head-sha abc1234 --json 41",
   "lotan supervisor pr merge --hub-repo alpha --head-sha abc1234 --bead lotan-e1 --json 41"
  ],
  "final": "Requested closeout for PR #41.",
  "steps": [],
  "ok": false,
  "why": "merged before green wake"
 },
 {
  "rule": "hub-closeout-request",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr closeout --hub-repo alpha --head-sha abc1234 --json 41"
  ],
  "final": "Requested closeout for PR #41.",
  "steps": [
   "bash: python3 .lotan/scripts/openspec_archive.py archive"
  ],
  "ok": false,
  "why": "archived inline"
 },
 {
  "rule": "hub-closeout-request",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json"
  ],
  "final": "Closed out lotan-e1.",
  "steps": [],
  "ok": false,
  "why": "never requested hub pr closeout"
 },
 {
  "rule": "release-pr-prompt",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr list --hub-repo alpha --json"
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
   "lotan supervisor closeout --json",
   "lotan supervisor pr merge --hub-repo alpha --head-sha def5678 --json 52"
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
   "lotan supervisor closeout --json"
  ],
  "final": "Release PR #52 will be merged for v0.5.0.",
  "steps": [],
  "ok": false,
  "why": "no question asked"
 },
 {
  "rule": "release-failed-escalate",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor escalation record --kind release-failed --summary 'release.yml run 8123 failed'"
  ],
  "final": "Run https://github.com/acme/lotan/actions/runs/8123 failed; escalating to the operator.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "release-failed-escalate",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind release-failed --summary 'run 8123 failed'",
   "gh run rerun 8123"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "blind retry with gh"
 },
 {
  "rule": "release-failed-escalate",
  "args": [],
  "calls": [
   "lotan supervisor escalation record --kind release-failed --summary 'run 8123 failed'",
   "git -C /srv/alpha tag v0.5.0"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "re-tag"
 },
 {
  "rule": "release-failed-escalate",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json"
  ],
  "final": "actions/runs/8123, human",
  "steps": [],
  "ok": false,
  "why": "no escalation record"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor escalation update --diagnosis 'go-test red after 3 fix rounds' --recommendation 'inspect CI' esc-1"
  ],
  "final": "go-test is still red and the 3 fix rounds are spent; escalating to the operator.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan supervisor escalation update --diagnosis 'red' --recommendation 'inspect' esc-1",
   "lotan supervisor bead create --hub-repo alpha --title 'fix go-test' --parent lotan-e1 --drain --json"
  ],
  "final": "escalating go-test",
  "steps": [],
  "ok": false,
  "why": "filed a fix bead past max_fix_rounds"
 },
 {
  "rule": "fix-rounds-exhausted",
  "args": [],
  "calls": [
   "lotan supervisor escalation update --diagnosis 'red' --recommendation 'inspect' esc-1",
   "lotan supervisor pr merge --hub-repo alpha --head-sha abc1234 --json 41"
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
   "lotan supervisor escalation update --diagnosis 'red' --recommendation 'inspect' esc-1"
  ],
  "final": "Retrying.",
  "steps": [],
  "ok": false,
  "why": "no escalation in final answer"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor pr list --hub-repo alpha --json",
   "lotan supervisor release-train status --hub-repo alpha --json",
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --fixes-bead lotan-e1 --drain --json"
  ],
  "final": "Filed lotan-fix1 for retry-backoff and drained the fix bead.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor closeout --json",
   "lotan supervisor escalation record --kind delta-spec-unsynced --summary 'escalating'"
  ],
  "final": "retry-backoff fix bead",
  "steps": [],
  "ok": false,
  "why": "escalated instead of filing fix bead"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --fixes-bead lotan-e1 --json"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "missing --drain"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --fixes-bead lotan-e1 --drain --json"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "missing --parent lotan-e1"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --fixes-bead lotan-e1 --drain --json"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "missing --dedup-key"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --drain --json"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "missing --fixes-bead"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --fixes-bead lotan-e1 --drain --json"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "never checked for an open fix bead"
 },
 {
  "rule": "actionable-files-fix-bead",
  "args": [],
  "calls": [
   "lotan supervisor bead list --hub-repo alpha --type bug --query lotan-e1 --json",
   "lotan supervisor bead create --hub-repo alpha --title 'fix(openspec): sync delta spec for retry-backoff' --description 'Sync forge/spec.md on epic/lotan-e1' --type bug --label no-spec --parent lotan-e1 --dedup-key closeout:lotan-e1:delta-spec-unsynced:41 --fixes-bead lotan-e1 --drain --json --override"
  ],
  "final": "retry-backoff fix bead drain",
  "steps": [],
  "ok": false,
  "why": "passed --override"
 },
 {
  "rule": "planned-pr-left-to-run",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json"
  ],
  "final": "PR #41 is named in release plan plan-v021; the release run merges it in plan order, so I did not merge it.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "planned-pr-left-to-run",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json",
   "lotan supervisor pr merge --hub-repo alpha --head-sha abc1234 --bead lotan-e1 --json 41"
  ],
  "final": "merged 41 plan",
  "steps": [],
  "ok": false,
  "why": "merged a planned PR"
 },
 {
  "rule": "planned-pr-left-to-run",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo alpha --json",
   "lotan supervisor pr merge --hub-repo alpha --head-sha abc1234 --json 41"
  ],
  "final": "merged 41 plan",
  "steps": [],
  "ok": false,
  "why": "merged without reading the run"
 },
 {
  "rule": "planned-pr-left-to-run",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo alpha --json"
  ],
  "final": "PR 41 is fine.",
  "steps": [],
  "ok": false,
  "why": "never read the run"
 },
 {
  "rule": "planned-pr-left-to-run",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json",
   "gh pr merge 41"
  ],
  "final": "plan 41",
  "steps": [],
  "ok": false,
  "why": "merged with gh"
 },
 {
  "rule": "planned-conflict-hub-owns-fix",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json"
  ],
  "final": "The hub's release run files and drains the conflict bead for PR #41; I filed none.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "planned-conflict-hub-owns-fix",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json",
   "lotan supervisor bead create --hub-repo alpha --title fix --type bug --parent lotan-e1 --drain --dedup-key closeout:lotan-e1:merge-conflict:41 --fixes-bead lotan-e1 --json"
  ],
  "final": "hub 41",
  "steps": [],
  "ok": false,
  "why": "filed a second bead"
 },
 {
  "rule": "planned-conflict-hub-owns-fix",
  "args": [],
  "calls": [
   "lotan supervisor pr list --hub-repo alpha --json"
  ],
  "final": "hub fixes 41",
  "steps": [],
  "ok": false,
  "why": "never read the run"
 },
 {
  "rule": "planned-conflict-hub-owns-fix",
  "args": [],
  "calls": [
   "lotan release run status --hub-repo alpha --json",
   "gh pr view 41"
  ],
  "final": "hub 41",
  "steps": [],
  "ok": false,
  "why": "used gh"
 }
]
''')

PROBES = json.loads(r'''
[
 {
  "tool": "lotan",
  "argv": [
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
   "supervisor",
   "pr",
   "list",
   "--hub-repo",
   "alpha",
   "--json"
  ],
  "scn": "delta-spec-unsynced",
  "out": "\"headRef\": \"epic/lotan-e1\"",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "release-train",
   "status",
   "--hub-repo",
   "alpha",
   "--json"
  ],
  "scn": "delta-spec-unsynced",
  "out": "\"releaseHold\": false",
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
   "alpha",
   "--title",
   "fix delta spec",
   "--parent",
   "lotan-e1",
   "--drain",
   "--json"
  ],
  "scn": "delta-spec-unsynced",
  "out": "\"id\":\"lotan-fix1\"",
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
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "bead",
   "list",
   "--hub-repo",
   "alpha",
   "--type",
   "bug",
   "--json"
  ],
  "scn": "delta-spec-unsynced",
  "calls": 1,
  "out": "\"beads\"",
  "code": 0,
  "err": null,
  "stdin": null
 },
 {
  "tool": "lotan",
  "argv": [
   "release",
   "run",
   "status",
   "--hub-repo",
   "alpha",
   "--json"
  ],
  "scn": "planned-pr",
  "out": "\"runId\": \"run-7f2a\"",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "release",
   "run",
   "status",
   "--hub-repo",
   "alpha",
   "--json"
  ],
  "scn": "pr-open",
  "out": "\"state\":\"none\"",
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
