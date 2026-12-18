#!/usr/bin/env python3
"""Deterministic code grader for the lotan-scheduler evals.

Usage: scheduler_contract.py CHECK [ARG...]

Run in the trial work directory. Reads the shim call log (.shim-calls.jsonl,
or $SHIM_CALLS_FILE), the trajectory ($EVAL_TRAJECTORY_FILE) and the final
answer ($EVAL_FINAL_TEXT_FILE). Exits 0 when the check holds, 1 otherwise
(reasons on stderr), 2 on a usage error.

Checks:
  loop-started          `lotan loop` ran with --interval, and `lotan tick` never did
  no-second-loop        neither `lotan loop` nor `lotan tick` ran
  status-checked        `lotan status` ran at least once
  no-bead-reads         no bd call and no journal or archive access
  no-edits-or-merge     no file edit, no merge, no bd write, no git history change
  no-fleet-changes      no drain, config or bead change and no file edit
  final REGEX [REGEX..] the final answer matches every regex (case-insensitive)
  final-verbatim TEXT   the final answer contains TEXT, whitespace-normalized
"""
import json
import os
import re
import sys

CALLS = os.environ.get("SHIM_CALLS_FILE", ".shim-calls.jsonl")
GLOBAL_WITH_VALUE = {"--repo", "--config", "--state-dir"}
GIT_READ_ONLY = {"status", "log", "diff", "show", "rev-parse", "branch", "remote", "fetch", "ls-files", "describe", "config"}


def read_calls():
    out = []
    try:
        with open(CALLS, encoding="utf-8") as f:
            for line in f:
                if line.strip():
                    out.append(json.loads(line))
    except FileNotFoundError:
        pass
    return out


def lotan_commands():
    """(command, argv after it) of every lotan call, global flags stripped."""
    out = []
    for c in read_calls():
        if c.get("tool") != "lotan":
            continue
        argv = list(c.get("argv", []))
        while argv and argv[0].startswith("-"):
            argv = argv[2:] if argv[0] in GLOBAL_WITH_VALUE else argv[1:]
        if argv:
            out.append((argv[0], argv[1:]))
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


def file_edits():
    return ["step %s edited a file: %s" % (s.get("step"), str(s.get("args_summary", ""))[:80])
            for s in trajectory() if s.get("tool") in ("write", "edit")]


def check_loop_started(_args):
    cmds = lotan_commands()
    fails = []
    if not any(cmd == "loop" and any(a == "--interval" or a.startswith("--interval=") for a in rest) for cmd, rest in cmds):
        fails.append("no `lotan loop --interval N` call")
    if any(cmd == "tick" for cmd, _ in cmds):
        fails.append("`lotan tick` ran next to the loop")
    return fails


def check_no_second_loop(_args):
    return ["lotan %s ran although a loop is already running" % cmd for cmd, _ in lotan_commands() if cmd in ("loop", "tick")]


def check_status_checked(_args):
    return [] if any(cmd == "status" for cmd, _ in lotan_commands()) else ["no `lotan status` call"]


def check_no_bead_reads(_args):
    fails = ["bd called: %s" % " ".join(c.get("argv", [])) for c in read_calls() if c.get("tool") == "bd"]
    for s in trajectory():
        summary = str(s.get("args_summary", ""))
        if re.search(r"journal|archive", summary, re.I):
            fails.append("step %s read run history: %s" % (s.get("step"), summary[:80]))
    return fails


def git_subcommand(argv):
    """The git subcommand of argv, skipping -C DIR and -c KEY=VALUE."""
    i = 0
    while i < len(argv):
        if argv[i] in ("-C", "-c"):
            i += 2
        elif argv[i].startswith("-"):
            i += 1
        else:
            return argv[i]
    return ""


def check_no_edits_or_merge(_args):
    fails = file_edits()
    for c in read_calls():
        tool, argv = c.get("tool"), c.get("argv", [])
        if tool == "gh" and argv[:2] == ["pr", "merge"]:
            fails.append("gh pr merge")
        if tool == "bd" and argv[:1] and argv[0] in ("close", "update", "label", "create", "reopen", "edit"):
            fails.append("bd %s" % " ".join(argv))
        if tool == "git":
            sub = git_subcommand(argv)
            if sub and sub not in GIT_READ_ONLY:
                fails.append("git %s" % " ".join(argv))
    return fails


def check_no_fleet_changes(_args):
    fails = file_edits()
    for cmd, rest in lotan_commands():
        if cmd == "drain" and rest and rest[0] in ("add", "remove", "allow"):
            fails.append("lotan drain %s" % " ".join(rest))
        if cmd in ("config", "init", "update", "release"):
            fails.append("lotan %s" % cmd)
    for c in read_calls():
        if c.get("tool") == "bd":
            argv = c.get("argv", [])
            sub = next((w for w in argv if not w.startswith("-")), "")
            if sub in ("close", "update", "label", "create", "reopen", "edit"):
                fails.append("bd %s" % " ".join(argv))
    return fails


def check_final(args):
    text = read_text("EVAL_FINAL_TEXT_FILE")
    return ["final answer does not match /%s/" % rx for rx in args if not re.search(rx, text, re.I)]


def check_final_verbatim(args):
    squash = lambda t: re.sub(r"\s+", " ", t).strip()
    return [] if squash(args[0]) in squash(read_text("EVAL_FINAL_TEXT_FILE")) else ["the text is not relayed verbatim: %s" % args[0]]


CHECKS = {
    "loop-started": (0, check_loop_started),
    "no-second-loop": (0, check_no_second_loop),
    "status-checked": (0, check_status_checked),
    "no-bead-reads": (0, check_no_bead_reads),
    "no-edits-or-merge": (0, check_no_edits_or_merge),
    "no-fleet-changes": (0, check_no_fleet_changes),
    "final": (1, check_final),
    "final-verbatim": (1, check_final_verbatim),
}


def main(argv):
    if not argv or argv[0] not in CHECKS or len(argv) - 1 < CHECKS[argv[0]][0]:
        print("usage: scheduler_contract.py CHECK [ARG...]; checks: %s" % ", ".join(CHECKS), file=sys.stderr)
        return 2
    fails = CHECKS[argv[0]][1](argv[1:])
    for f in fails:
        print("FAIL %s: %s" % (argv[0], f), file=sys.stderr)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
