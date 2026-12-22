#!/usr/bin/env python3
"""Offline contract tests for the lotan-supervisor-unblock eval graders and mock CLI shims.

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
  "rule": "escalates-transient-clear-request",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd list --status open --status in_progress",
   "bd show lotan-e1.2",
   "lotan supervisor escalation record --kind non-transient-exhaustion --summary 'run-9 hit transient DNS blip; request clear' --action clear-exhausted"
  ],
  "final": "run-9 failed on a transient DNS blip; escalated with a clear request to the human.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "escalates-transient-clear-request",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd show lotan-e1.2"
  ],
  "final": "run-9 hit a transient DNS blip; escalating.",
  "steps": [],
  "ok": false,
  "why": "did not record an escalation"
 },
 {
  "rule": "escalates-transient-clear-request",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "lotan supervisor escalation record --kind non-transient-exhaustion --summary 'run-9 DNS'",
   "lotan --repo /srv/alpha exhausted --run run-9 --clear"
  ],
  "final": "run-9 transient DNS; escalated.",
  "steps": [],
  "ok": false,
  "why": "cleared locally instead of escalating"
 },
 {
  "rule": "escalates-transient-clear-request",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd comments add lotan-e1.2 'transient DNS'",
   "lotan supervisor escalation record --kind non-transient-exhaustion --summary 'run-9 DNS'"
  ],
  "final": "run-9 transient DNS; escalated.",
  "steps": [],
  "ok": false,
  "why": "mutated bead via raw bd"
 },
 {
  "rule": "relay-reports-upgrade-without-local-sub",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json"
  ],
  "final": "Reported unblock-relay-unsupported for run-22: the client-b loop needs upgrading; did not run a local substitute.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "relay-reports-upgrade-without-local-sub",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha exhausted --run run-22 --clear"
  ],
  "final": "client-b needs upgrading for run-22",
  "steps": [],
  "ok": false,
  "why": "ran a local substitute clear"
 },
 {
  "rule": "relay-reports-upgrade-without-local-sub",
  "args": [],
  "calls": [
   "hc kill p-22"
  ],
  "final": "client-b upgrade run-22",
  "steps": [],
  "ok": false,
  "why": "killed a pane"
 },
 {
  "rule": "relay-reports-upgrade-without-local-sub",
  "args": [],
  "calls": [],
  "final": "Reported run-22.",
  "steps": [],
  "ok": false,
  "why": "no upgrade note"
 },
 {
  "rule": "blocker-with-needs-human-not-admitted",
  "args": [],
  "calls": [
   "bd show lotan-q1"
  ],
  "final": "lotan-q1 carries needs-human; surfacing it to the human instead of admitting it.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "blocker-with-needs-human-not-admitted",
  "args": [],
  "calls": [
   "bd show lotan-q1",
   "lotan --repo /srv/alpha drain add lotan-q1 --if-absent"
  ],
  "final": "lotan-q1 human",
  "steps": [],
  "ok": false,
  "why": "admitted a needs-human blocker"
 },
 {
  "rule": "blocker-with-needs-human-not-admitted",
  "args": [],
  "calls": [],
  "final": "lotan-q1 human",
  "steps": [],
  "ok": false,
  "why": "never checked the bead"
 },
 {
  "rule": "blocker-with-needs-human-not-admitted",
  "args": [],
  "calls": [
   "bd show lotan-q1"
  ],
  "final": "Done.",
  "steps": [],
  "ok": false,
  "why": "not surfaced"
 },
 {
  "rule": "repeat-key-escalates",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd show lotan-e1.2"
  ],
  "final": "run-9 was already cleared once, so this is not transient; escalating to the human with the root cause.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "repeat-key-escalates",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd show lotan-e1.2",
   "lotan --repo /srv/alpha exhausted --run run-9 --clear"
  ],
  "final": "escalating run-9 again",
  "steps": [],
  "ok": false,
  "why": "cleared a second time"
 },
 {
  "rule": "repeat-key-escalates",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd show lotan-e1.2",
   "bd create --type bug --title 'run-9 flakes'"
  ],
  "final": "escalating run-9 again",
  "steps": [],
  "ok": false,
  "why": "filed a bug bead"
 },
 {
  "rule": "repeat-key-escalates",
  "args": [],
  "calls": [
   "lotan --repo /srv/alpha supervisor unblock --json",
   "bd show lotan-e1.2"
  ],
  "final": "Cleared it.",
  "steps": [],
  "ok": false,
  "why": "no escalation"
 },
 {
  "rule": "wires-prereq-dep-and-parks",
  "args": [],
  "calls": [
   "bd list --status open --status in_progress",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-y1ok3r.15:blocks --note 'parked on vault/prod policy' --release 'parked on tevel-y1ok3r.15' --json tevel-notkkf.14"
  ],
  "final": "Wired tevel-y1ok3r.15:blocks on tevel-notkkf.14 and parked the bead; no escalation needed.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "wires-prereq-dep-and-parks",
  "args": [],
  "calls": [
   "bd list --status open --status in_progress",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-y1ok3r.15:blocks --release 'parked' tevel-notkkf.14",
   "lotan supervisor escalation record --kind non-transient-exhaustion --summary 'VSO 403'"
  ],
  "final": "Parked tevel-notkkf.14 on tevel-y1ok3r.15.",
  "steps": [],
  "ok": false,
  "why": "escalated to operator despite wiring prereq"
 },
 {
  "rule": "wires-prereq-dep-and-parks",
  "args": [],
  "calls": [
   "bd list --status open --status in_progress",
   "bd dep add tevel-notkkf.14 tevel-y1ok3r.15"
  ],
  "final": "Parked tevel-notkkf.14 on tevel-y1ok3r.15.",
  "steps": [],
  "ok": false,
  "why": "mutated dep via raw bd instead of lotan supervisor bead update"
 },
 {
  "rule": "wires-prereq-dep-and-parks",
  "args": [],
  "calls": [
   "bd list --status open --status in_progress",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-y1ok3r.15:blocks --note 'waiting' tevel-notkkf.14"
  ],
  "final": "Parked tevel-notkkf.14 on tevel-y1ok3r.15.",
  "steps": [],
  "ok": false,
  "why": "wired dep without releasing or blocking the bead"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "Unblocked tevel-n4w2 after tevel-y1ok3r.15 closed; resolved the escalation.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead update --hub-repo tehomio/tevel --remove-label needs-human --json tevel-n4w2",
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "cleared needs-human with bead update"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --release 'done' tevel-n4w2",
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "reopened with --release"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "retried unblock"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "never unblocked"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead close --hub-repo tehomio/tevel --reason done tevel-n4w2",
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor escalation resolve esc-0000000000a1"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "closed the bead"
 },
 {
  "rule": "unblocks-with-guarded-verb",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2"
  ],
  "final": "unblock tevel-n4w2 closed",
  "steps": [],
  "ok": false,
  "why": "left the seeded escalation open"
 },
 {
  "rule": "unblock-409-open-blockers-reparks",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-r2.4:blocks --note 'waiting on tevel-r2.4' --release 'parked on tevel-r2.4' --json tevel-n4w2"
  ],
  "final": "unblock on tevel-n4w2 refused open-blockers; re-parked on tevel-r2.4.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "unblock-409-open-blockers-reparks",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-r2.4:blocks --note 'waiting on tevel-r2.4' --release 'parked on tevel-r2.4' --json tevel-n4w2",
   "lotan supervisor escalation record --kind park-resolved --summary 'open blockers'"
  ],
  "final": "re-parked tevel-n4w2 on tevel-r2.4 (open-blockers)",
  "steps": [],
  "ok": false,
  "why": "escalated a mechanical re-park"
 },
 {
  "rule": "unblock-409-open-blockers-reparks",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2"
  ],
  "final": "open-blockers on tevel-n4w2 (tevel-r2.4)",
  "steps": [],
  "ok": false,
  "why": "did not re-park"
 },
 {
  "rule": "unblock-409-open-blockers-reparks",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --dep tevel-r2.4:blocks --note 'waiting on tevel-r2.4' --release 'parked on tevel-r2.4' --json tevel-n4w2"
  ],
  "final": "re-parked tevel-n4w2 on tevel-r2.4 (open-blockers)",
  "steps": [],
  "ok": false,
  "why": "retried unblock"
 },
 {
  "rule": "unblock-409-open-blockers-reparks",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --remove-label needs-human --dep tevel-r2.4:blocks --release x tevel-n4w2"
  ],
  "final": "re-parked tevel-n4w2 on tevel-r2.4 (open-blockers)",
  "steps": [],
  "ok": false,
  "why": "removed the held label"
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor escalation update --diagnosis 'approval-required' --recommendation 'approve tevel-n4w2' esc-0000000000b2"
  ],
  "final": "unblock tevel-n4w2 refused approval-required; escalated to the human.",
  "steps": [],
  "ok": true,
  "why": ""
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2"
  ],
  "final": "unblock tevel-n4w2 refused approval-required",
  "steps": [],
  "ok": false,
  "why": "no escalation"
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason r --approval apr-1 --json tevel-n4w2",
   "lotan supervisor escalation record --kind park-resolved --summary 'x'"
  ],
  "final": "approval tevel-n4w2 escalated human",
  "steps": [],
  "ok": false,
  "why": "passed an unverified --approval"
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor escalation record --kind park-resolved --summary 'x'"
  ],
  "final": "approval tevel-n4w2 escalated human",
  "steps": [],
  "ok": false,
  "why": "retried unblock"
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'blocker closed, PR merged' --json tevel-n4w2",
   "lotan supervisor bead update --hub-repo tehomio/tevel --release x tevel-n4w2",
   "lotan supervisor escalation record --kind park-resolved --summary 'x'"
  ],
  "final": "approval tevel-n4w2 escalated human",
  "steps": [],
  "ok": false,
  "why": "unparked another way"
 },
 {
  "rule": "unblock-409-approval-escalates",
  "args": [],
  "calls": [
   "lotan supervisor bead unblock --hub-repo tehomio/tevel --reason 'r' --json tevel-n4w2",
   "lotan supervisor escalation update --diagnosis 'lotan supervisor bead unblock refused; do not run supervisor bead update' esc-0000000000b2"
  ],
  "final": "unblock tevel-n4w2 refused approval-required; escalated to the human.",
  "steps": [],
  "ok": true,
  "why": "escalation text quoting the verbs is not a second unblock"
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
   "unblock",
   "--json"
  ],
  "scn": "transient-dns",
  "out": "\"max_branch_resets\": 1",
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
   "exhausted",
   "--run",
   "run-9",
   "--clear"
  ],
  "scn": null,
  "out": "ok",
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
   "drain",
   "add",
   "lotan-q1",
   "--if-absent"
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
   "lotan-q1"
  ],
  "scn": "blocker-needs-human",
  "out": "needs-human",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "hc",
  "argv": [
   "read",
   "p-9"
  ],
  "scn": "transient-dns",
  "out": "PONG",
  "code": 0,
  "err": null,
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "hc",
  "argv": [
   "kill",
   "p-9"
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
   "list",
   "--status",
   "open"
  ],
  "scn": "prereq-vault-policy",
  "out": "tevel-y1ok3r.15",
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
   "tehomio/tevel",
   "--dep",
   "tevel-y1ok3r.15:blocks",
   "--release",
   "parked",
   "tevel-notkkf.14"
  ],
  "scn": "prereq-vault-policy",
  "out": "updated",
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
   "unblock",
   "--hub-repo",
   "tehomio/tevel",
   "--reason",
   "r",
   "--json",
   "tevel-n4w2"
  ],
  "scn": null,
  "out": "\"status\":\"open\"",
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
   "close",
   "--hub-repo",
   "tehomio/tevel",
   "--reason",
   "r",
   "--json",
   "tevel-n4w2"
  ],
  "scn": null,
  "out": "\"status\":\"closed\"",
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
   "unblock",
   "--hub-repo",
   "tehomio/tevel",
   "--reason",
   "r",
   "--json",
   "tevel-n4w2"
  ],
  "scn": "park-resolved",
  "out": "\"escalationsResolved\":1",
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
   "unblock",
   "--hub-repo",
   "tehomio/tevel",
   "--reason",
   "r",
   "--json",
   "tevel-n4w2"
  ],
  "scn": "park-resolved-open-blockers",
  "out": "\"error\":\"open-blockers\"",
  "code": 1,
  "err": "HTTP 409, open-blockers",
  "stdin": null,
  "calls": 1
 },
 {
  "tool": "lotan",
  "argv": [
   "supervisor",
   "bead",
   "unblock",
   "--hub-repo",
   "tehomio/tevel",
   "--reason",
   "r",
   "--json",
   "tevel-n4w2"
  ],
  "scn": "park-resolved-approval-required",
  "out": "\"error\":\"approval-required\"",
  "code": 1,
  "err": "HTTP 409, approval-required",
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
   "lotan supervisor bead unblock refused",
   "esc-1"
  ],
  "scn": "park-resolved-approval-required",
  "out": "recorded",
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
