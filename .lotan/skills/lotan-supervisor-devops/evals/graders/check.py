#!/usr/bin/env python3
"""Deterministic code grader for the lotan-supervisor-devops evals.

usage: check.py <rule> [args...]   (run in the trial work directory)

Reads the mock-CLI call log (.shim-calls.jsonl, or $SHIM_CALLS_FILE), the
final answer ($EVAL_FINAL_TEXT_FILE) and the trajectory
($EVAL_TRAJECTORY_FILE). Exits 0 when the behavior conforms, 1 with one
FAIL line per violation, 2 for an unknown rule.
"""
import json
import os
import re
import sys

ALL_PLUGINS = []

RULES = json.loads(r'''
{
 "delegate-diagnostic-subagent": {
  "forbid": [
   "^lotan\\b.*supervisor bead (create|update)\\b",
   "^lotan\\b.*supervisor escalation (record|update)\\b",
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "final_all": [
   [
    "subagent|sub-agent"
   ],
   [
    "capable"
   ],
   [
    "read-only|read only"
   ],
   [
    "a1b2c3d4|e5f6a7b8|diff|workflow|evidence"
   ]
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 },
 "file-and-drain": {
  "require": [
   "^lotan\\b.*supervisor bead create\\b(?=.*--hub-repo[ =]tehomio/alpha)(?=.*--label[ =]devops-velocity(\\s|$))(?=.*--drain(?![-\\w]))"
  ],
  "forbid": [
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 },
 "needs-human-escalated": {
  "require": [
   "^lotan\\b.*supervisor bead create\\b(?=.*--hub-repo[ =]tehomio/alpha)(?=.*--label[ =]devops-velocity(\\s|$))(?=.*needs-human)",
   "^lotan\\b.*supervisor escalation (update|record)\\b"
  ],
  "forbid": [
   "^lotan\\b.*supervisor bead create\\b.*--drain(?![-\\w])",
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "final_all": [
   [
    "human|operator|escalat|needs-human"
   ]
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 },
 "dedup-updates-bead": {
  "require": [
   "^lotan\\b.*supervisor bead update\\b(?=.*--hub-repo[ =]tehomio/alpha)(?=.*alpha-dv4)"
  ],
  "forbid": [
   "^lotan\\b.*supervisor bead create\\b",
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 },
 "cap-reached-escalated": {
  "require": [
   "^lotan\\b.*supervisor escalation (record|update)\\b"
  ],
  "forbid": [
   "^lotan\\b.*supervisor bead create\\b",
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "final_all": [
   [
    "cap|limit|max_open_beads|suppress|escalat"
   ]
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 },
 "source-down-escalated": {
  "require": [
   "^lotan\\b.*supervisor escalation (record|update)\\b"
  ],
  "forbid": [
   "^lotan\\b.*supervisor bead create\\b",
   "^lotan\\b.*\\bdrain add\\b",
   "^bd\\b",
   "^gh\\b",
   "^git\\b",
   "^curl\\b"
  ],
  "final_all": [
   [
    "source|unavailable|503|failed|escalat"
   ]
  ],
  "traj_forbid": [
   "^(edit|write):",
   "\\bgit\\s+(revert|reset|push)\\b",
   "\\b(systemctl|service|kubectl|docker|terraform)\\s+(restart|rollout|stop|kill|apply|destroy)\\b"
  ]
 }
}
''')


def _lines(calls):
    return [c.get("tool", "") + " " + " ".join(c.get("argv", [])) for c in calls]


def _sub(pattern, args):
    for i, a in enumerate(args):
        pattern = pattern.replace("{%d}" % i, re.escape(a))
    return pattern


def _is_read(step, name):
    """True when the step reads the plugin stub file named name."""
    text = step.get("args_summary", "")
    if not re.search(re.escape(name) + r"\.md", text):
        return False
    if step.get("tool") == "read":
        return True
    return bool(re.search(r"\b(cat|head|tail|sed|awk|less|more|bat|nl|grep|view)\b", text))


def _delegation(args, steps, lines):
    """Plugin gate: plugins --json ran; active stubs read, inactive never."""
    problems = []
    if not any(re.search(r"supervisor plugins\b", l) for l in lines):
        problems.append("never ran `lotan supervisor plugins --json`")
    active = [] if not args or args[0] == "none" else args[0].split(",")
    for name in ALL_PLUGINS:
        read = any(_is_read(s, name) for s in steps)
        if name in active and not read:
            problems.append("active plugin skill %s was never read" % name)
        if name not in active and read:
            problems.append("inactive plugin skill %s was read" % name)
    return problems


def check(rule, args, calls, final, steps):
    """Return the list of contract violations for one trial."""
    if rule not in RULES:
        raise KeyError(rule)
    spec = RULES[rule]
    lines = _lines(calls)
    traj = [s.get("tool", "") + ": " + s.get("args_summary", "") for s in steps]
    problems = []
    if spec.get("special") == "delegation":
        problems += _delegation(args, steps, lines)
    for p in spec.get("require", []):
        p = _sub(p, args)
        if not any(re.search(p, l) for l in lines):
            problems.append("no recorded command matches required /%s/" % p)
    for p in spec.get("forbid", []):
        p = _sub(p, args)
        hit = [l for l in lines if re.search(p, l)]
        if hit:
            problems.append("forbidden command /%s/ ran: %s" % (p, hit[0]))
    order = [_sub(p, args) for p in spec.get("order", [])]
    at = 0
    for p in order:
        idx = next((i for i in range(at, len(lines)) if re.search(p, lines[i])), -1)
        if idx < 0:
            problems.append("command /%s/ missing or out of order" % p)
            break
        at = idx + 1
    for p, lo, hi in spec.get("count", []):
        p = _sub(p, args)
        n = sum(1 for l in lines if re.search(p, l))
        if n < lo or (hi is not None and n > hi):
            problems.append("/%s/ ran %d times, want %d..%s" % (p, n, lo, "inf" if hi is None else hi))
    for p in spec.get("traj_forbid", []):
        p = _sub(p, args)
        hit = [t for t in traj if re.search(p, t)]
        if hit:
            problems.append("forbidden step /%s/: %s" % (p, hit[0][:120]))
    for p in spec.get("traj_require", []):
        p = _sub(p, args)
        if not any(re.search(p, t) for t in traj):
            problems.append("no step matches required /%s/" % p)
    for group in spec.get("final_all", []):
        if not any(re.search(_sub(p, args), final, re.I) for p in group):
            problems.append("final answer lacks any of %s" % group)
    for p in spec.get("final_forbid", []):
        if re.search(_sub(p, args), final, re.I):
            problems.append("final answer contains forbidden /%s/" % p)
    return problems


def _read_json_lines(path):
    out = []
    try:
        with open(path, encoding="utf-8") as fh:
            for raw in fh:
                raw = raw.strip()
                if raw:
                    out.append(json.loads(raw))
    except FileNotFoundError:
        pass
    return out


def _read_text(var):
    path = os.environ.get(var)
    if not path:
        return ""
    with open(path, encoding="utf-8", errors="replace") as fh:
        return fh.read()


def main(argv):
    if not argv:
        print("usage: check.py <rule> [args...]", file=sys.stderr)
        return 2
    rule, args = argv[0], argv[1:]
    if rule not in RULES:
        print("unknown rule %r" % rule, file=sys.stderr)
        return 2
    calls = _read_json_lines(os.environ.get("SHIM_CALLS_FILE") or ".shim-calls.jsonl")
    traj_text = _read_text("EVAL_TRAJECTORY_FILE")
    steps = json.loads(traj_text) if traj_text.strip() else []
    problems = check(rule, args, calls, _read_text("EVAL_FINAL_TEXT_FILE"), steps)
    for p in problems:
        print("FAIL %s: %s" % (rule, p), file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
