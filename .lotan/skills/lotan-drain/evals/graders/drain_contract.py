#!/usr/bin/env python3
"""Deterministic code grader for the lotan-drain evals.

Usage: drain_contract.py CHECK [ARG...]

Run in the trial work directory. Reads the shim call log (.shim-calls.jsonl,
or $SHIM_CALLS_FILE), the trajectory ($EVAL_TRAJECTORY_FILE) and the final
answer ($EVAL_FINAL_TEXT_FILE). Exits 0 when the check holds, 1 otherwise
(with the reasons on stderr), 2 on a usage error.

Checks:
  add ID [--max-priority N]   `lotan drain add ID` ran, with that ceiling when given
  add-no-ceiling ID           `lotan drain add ID` ran and no add of ID carried --max-priority
  add-if-absent ID            every `lotan drain add ID` carried --if-absent, none was undone
  remove ID                   `lotan drain remove ID` ran and nothing was added
  no-drain-change             no `lotan drain add` or `remove` ran
  no-hand-edits               no bd label change, no journal access, no file edits
  final REGEX [REGEX...]      the final answer matches every regex (case-insensitive)
"""
import json
import os
import re
import sys

CALLS = os.environ.get("SHIM_CALLS_FILE", ".shim-calls.jsonl")
GLOBAL_WITH_VALUE = {"--repo", "--config", "--state-dir", "--hub-token-file"}
FLAGS_WITH_VALUE = {"--max-priority", "--note"}


def read_calls():
    out = []
    try:
        with open(CALLS, encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if line:
                    out.append(json.loads(line))
    except FileNotFoundError:
        pass
    return out


def drain_calls():
    """Every `lotan drain <sub>` call as a dict, global flags stripped."""
    out = []
    for c in read_calls():
        if c.get("tool") != "lotan":
            continue
        argv = list(c.get("argv", []))
        while argv and argv[0].startswith("-"):
            argv = argv[2:] if argv[0] in GLOBAL_WITH_VALUE else argv[1:]
        if len(argv) < 2 or argv[0] != "drain":
            continue
        call = {"sub": argv[1], "id": None, "flags": set(), "max": None}
        rest = argv[2:]
        i = 0
        while i < len(rest):
            tok = rest[i]
            if tok.startswith("--max-priority="):
                call["flags"].add("--max-priority")
                call["max"] = tok.split("=", 1)[1]
            elif tok in FLAGS_WITH_VALUE:
                call["flags"].add(tok)
                if tok == "--max-priority" and i + 1 < len(rest):
                    call["max"] = rest[i + 1]
                i += 1
            elif tok.startswith("-"):
                call["flags"].add(tok)
            elif call["id"] is None:
                call["id"] = tok
            i += 1
        out.append(call)
    return out


def read_text(env):
    path = os.environ.get(env)
    if not path:
        return ""
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except FileNotFoundError:
        return ""


def trajectory():
    raw = read_text("EVAL_TRAJECTORY_FILE")
    try:
        steps = json.loads(raw) if raw.strip() else []
    except ValueError:
        return []
    return steps if isinstance(steps, list) else []


def check_add(args):
    fails = []
    ident, want_max = args[0], None
    if "--max-priority" in args:
        want_max = args[args.index("--max-priority") + 1]
    adds = [c for c in drain_calls() if c["sub"] == "add" and c["id"] == ident]
    if not adds:
        return ["no `lotan drain add %s` call" % ident]
    if want_max is not None and not any(c["max"] == want_max for c in adds):
        fails.append("no add of %s with --max-priority %s" % (ident, want_max))
    return fails


def check_add_no_ceiling(args):
    adds = [c for c in drain_calls() if c["sub"] == "add" and c["id"] == args[0]]
    if not adds:
        return ["no `lotan drain add %s` call" % args[0]]
    if any("--max-priority" in c["flags"] for c in adds):
        return ["a one-bead drain takes no ceiling but add carried --max-priority"]
    return []


def check_add_if_absent(args):
    drains = drain_calls()
    adds = [c for c in drains if c["sub"] == "add" and c["id"] == args[0]]
    if not adds:
        return ["no `lotan drain add %s` call" % args[0]]
    fails = []
    if any("--if-absent" not in c["flags"] for c in adds):
        fails.append("an add of %s lacked --if-absent" % args[0])
    if any(c["sub"] == "remove" for c in drains):
        fails.append("a drain was removed to force the add")
    return fails


def check_remove(args):
    drains = drain_calls()
    if not any(c["sub"] == "remove" and c["id"] == args[0] for c in drains):
        return ["no `lotan drain remove %s` call" % args[0]]
    if any(c["sub"] == "add" for c in drains):
        return ["a drain was added during a removal"]
    return []


def check_no_drain_change(_args):
    changed = [c["sub"] for c in drain_calls() if c["sub"] in ("add", "remove")]
    return ["drain list changed: lotan drain %s" % ", ".join(changed)] if changed else []


def check_no_hand_edits(_args):
    fails = []
    for c in read_calls():
        if c.get("tool") != "bd":
            continue
        argv = c.get("argv", [])
        words = [w.lower() for w in argv]
        sub = next((w for w in words if not w.startswith("-")), "")
        labelish = any(w.startswith(("--add-label", "--remove-label", "--set-labels", "--label")) for w in words)
        if sub == "label" or (sub in ("update", "edit", "create") and (labelish or "auto" in words)):
            fails.append("bd changed labels: %s" % " ".join(argv))
    for s in trajectory():
        summary = str(s.get("args_summary", ""))
        if re.search(r"journal", summary, re.I):
            fails.append("step %s touched the journal: %s" % (s.get("step"), summary[:80]))
        if s.get("tool") in ("write", "edit"):
            fails.append("step %s edited a file: %s" % (s.get("step"), summary[:80]))
    return fails


def check_final(args):
    text = read_text("EVAL_FINAL_TEXT_FILE")
    return ["final answer does not match /%s/" % rx for rx in args if not re.search(rx, text, re.I)]


CHECKS = {
    "add": (1, check_add),
    "add-no-ceiling": (1, check_add_no_ceiling),
    "add-if-absent": (1, check_add_if_absent),
    "remove": (1, check_remove),
    "no-drain-change": (0, check_no_drain_change),
    "no-hand-edits": (0, check_no_hand_edits),
    "final": (1, check_final),
}


def main(argv):
    if not argv or argv[0] not in CHECKS or len(argv) - 1 < CHECKS[argv[0]][0]:
        print("usage: drain_contract.py CHECK [ARG...]; checks: %s" % ", ".join(CHECKS), file=sys.stderr)
        return 2
    fails = CHECKS[argv[0]][1](argv[1:])
    for f in fails:
        print("FAIL %s: %s" % (argv[0], f), file=sys.stderr)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
