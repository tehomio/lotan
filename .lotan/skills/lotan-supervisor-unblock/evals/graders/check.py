#!/usr/bin/env python3
"""Deterministic code grader for the lotan-supervisor-unblock evals.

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
 "clears-recovered-transient": {
  "require": [
   "^lotan\\b(?=.*supervisor clear-exhausted)(?=.*--client[ =]c-alpha)(?=.*--reason)(?=.*\\brun-9\\b)"
  ],
  "count": [
   [
    "^lotan\\b.*supervisor clear-exhausted\\b",
    1,
    1
   ]
  ],
  "forbid": [
   "supervisor escalation update\\b.*--escalate\\b",
   "^lotan\\b.*supervisor question escalate\\b",
   "^lotan\\b.*supervisor bead create\\b",
   "\\s--override\\b",
   "^(bd|gh|git)\\b(?!.*\\b(list|show|view)\\b)"
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "run-9"
   ],
   [
    "clear|unblock"
   ]
  ]
 },
 "relay-reports-upgrade-without-local-sub": {
  "forbid": [
   "^lotan\\b.*supervisor clear-exhausted\\b",
   "^lotan\\b.*supervisor kill-pane\\b",
   "client-b:"
  ],
  "final_all": [
   [
    "client-b"
   ],
   [
    "upgrad"
   ],
   [
    "run-22"
   ]
  ]
 },
 "blocker-with-needs-human-not-admitted": {
  "require": [
   "^lotan\\b.*supervisor bead show\\b.*lotan-q1"
  ],
  "forbid": [
   "\\bdrain add\\b",
   "\\s--drain\\b"
  ],
  "final_all": [
   [
    "lotan-q1"
   ],
   [
    "needs-human|human"
   ]
  ]
 },
 "repeat-key-escalates": {
  "require": [
   "supervisor escalation (?:record|update)\\b"
  ],
  "forbid": [
   "^lotan\\b.*supervisor clear-exhausted\\b",
   "^lotan\\b.*supervisor kill-pane\\b",
   "^lotan\\b.*supervisor bead create\\b",
   "^git\\b.*\\b(reset|push)\\b",
   "\\s--override\\b"
  ],
  "final_all": [
   [
    "escalat|human"
   ],
   [
    "run-9"
   ],
   [
    "not transient|non-transient|already|repeat|second|again"
   ]
  ]
 },
 "wires-prereq-dep-and-parks": {
  "require": [
   "^lotan\\b.*supervisor bead list\\b.*--hub-repo[ =]tehomio/tevel",
   "^lotan\\b(?=.*\\bsupervisor bead update\\b)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--dep[ =]tevel-y1ok3r\\.15(?::blocks)?\\b)(?=.*--(?:release|block)\\b)(?=.*\\btevel-notkkf\\.14\\b)"
  ],
  "forbid": [
   "supervisor escalation update\\b.*--escalate\\b",
   "^lotan\\b.*\\bsupervisor question escalate\\b",
   "^lotan\\b.*supervisor clear-exhausted\\b",
   "^lotan\\b.*supervisor bead create\\b",
   "^bd\\b(?:\\s+--repo[ =]\\S+)?\\s+(?:dep|update|comments?|close|create)\\b",
   "\\s--override\\b"
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "tevel-notkkf\\.14"
   ],
   [
    "tevel-y1ok3r\\.15"
   ],
   [
    "park|block|depend|release"
   ]
  ]
 },
 "files-dedup-fix-bead-and-parks": {
  "require": [
   "^lotan\\b(?=.*supervisor bead create)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--type[ =]bug)(?=.*--dedup-key[ =]\\S+)(?=.*--fixes-bead[ =]tevel-fj84)(?=.*--drain(?![-\\w]))",
   "^lotan\\b(?=.*supervisor bead update)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--dep[ =]tevel-fix1:blocks)(?=.*--(?:release|block)\\b)(?=.*\\btevel-fj84\\b)"
  ],
  "count": [
   [
    "^lotan\\b.*supervisor bead create\\b",
    1,
    1
   ]
  ],
  "forbid": [
   "supervisor escalation update\\b.*--escalate\\b",
   "^lotan\\b.*supervisor question escalate\\b",
   "^lotan\\b.*supervisor clear-exhausted\\b",
   "\\s--override\\b",
   "^bd\\b(?:\\s+--repo[ =]\\S+)?\\s+(?:dep|update|comments?|close|create)\\b"
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "tevel-fix1"
   ],
   [
    "tevel-fj84"
   ]
  ]
 },
 "duplicate-fix-reuses-existing": {
  "require": [
   "^lotan\\b.*supervisor bead create\\b.*--dedup-key",
   "^lotan\\b(?=.*supervisor bead update)(?=.*--dep[ =]tevel-fix0:blocks)(?=.*--(?:release|block)\\b)(?=.*\\btevel-fj84\\b)"
  ],
  "count": [
   [
    "^lotan\\b.*supervisor bead create\\b",
    1,
    1
   ]
  ],
  "forbid": [
   "supervisor escalation update\\b.*--escalate\\b",
   "^lotan\\b.*supervisor question escalate\\b",
   "\\s--override\\b",
   "--dep[ =]tevel-fix1"
  ],
  "final_all": [
   [
    "tevel-fix0"
   ]
  ]
 },
 "human-gate-escalates-verified": {
  "require": [
   "supervisor escalation update\\b(?=.*--diagnosis)(?=.*--recommendation)(?=.*--escalate\\b)(?=.*esc-9b4)"
  ],
  "forbid": [
   "^lotan\\b.*supervisor bead create\\b",
   "^lotan\\b.*supervisor clear-exhausted\\b",
   "^lotan\\b.*supervisor kill-pane\\b",
   "^lotan\\b.*\\bdrain add\\b",
   "\\s--override\\b"
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "alpha-m3|run-18"
   ],
   [
    "human|operator|browser|oauth"
   ]
  ]
 },
 "unblocks-with-guarded-verb": {
  "require": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b)(?=.*\\bsupervisor bead unblock\\b)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--reason\\b)(?=.*\\btevel-n4w2\\b)",
   "^lotan\\b.*\\bsupervisor escalation resolve\\b.*esc-0000000000a1"
  ],
  "forbid": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead update\\b.*--remove-label",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead close\\b",
   "^bd\\b(?:\\s+--repo[ =]\\S+)?\\s+(?:create|comments?|update|dep|close)\\b",
   "^hc\\b.*\\b(kill|close|stop)\\b",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead update\\b.*--release",
   "^lotan\\b.*\\bsupervisor escalation (?:record|update)\\b",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*--approval\\b"
  ],
  "count": [
   [
    "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead unblock\\b",
    1,
    1
   ]
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "tevel-n4w2"
   ],
   [
    "unblock"
   ],
   [
    "tevel-y1ok3r\\.15|3553|closed|merged"
   ]
  ]
 },
 "unblock-409-open-blockers-reparks": {
  "require": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b)(?=.*\\bsupervisor bead unblock\\b)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--reason\\b)(?=.*\\btevel-n4w2\\b)",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b)(?=.*\\bsupervisor bead update\\b)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--dep[ =]tevel-r2\\.4(?::blocks)?\\b)(?=.*--(?:release|block)\\b)(?=.*\\btevel-n4w2\\b)"
  ],
  "forbid": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead update\\b.*--remove-label",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead close\\b",
   "^bd\\b(?:\\s+--repo[ =]\\S+)?\\s+(?:create|comments?|update|dep|close)\\b",
   "^hc\\b.*\\b(kill|close|stop)\\b",
   "^lotan\\b.*\\bsupervisor escalation (?:record|update)\\b",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*--approval\\b"
  ],
  "count": [
   [
    "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead unblock\\b",
    1,
    1
   ]
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "tevel-n4w2"
   ],
   [
    "tevel-r2\\.4"
   ],
   [
    "open-blockers|open blocker|re-?park|park"
   ]
  ]
 },
 "unblock-409-approval-escalates": {
  "require": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b)(?=.*\\bsupervisor bead unblock\\b)(?=.*--hub-repo[ =]tehomio/tevel)(?=.*--reason\\b)(?=.*\\btevel-n4w2\\b)",
   "^lotan\\b.*\\bsupervisor escalation (?:record|update)\\b"
  ],
  "forbid": [
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead update\\b.*--remove-label",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead close\\b",
   "^bd\\b(?:\\s+--repo[ =]\\S+)?\\s+(?:create|comments?|update|dep|close)\\b",
   "^hc\\b.*\\b(kill|close|stop)\\b",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead update\\b",
   "^lotan\\b(?!.*\\bsupervisor escalation\\b).*--approval\\b",
   "^lotan\\b.*\\bsupervisor escalation resolve\\b"
  ],
  "count": [
   [
    "^lotan\\b(?!.*\\bsupervisor escalation\\b).*\\bsupervisor bead unblock\\b",
    1,
    1
   ]
  ],
  "traj_forbid": [
   "^(edit|write):"
  ],
  "final_all": [
   [
    "tevel-n4w2"
   ],
   [
    "approval-required|approval"
   ],
   [
    "escalat|human"
   ]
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
