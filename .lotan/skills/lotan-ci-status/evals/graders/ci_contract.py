#!/usr/bin/env python3
"""Deterministic code grader for the lotan-ci-status evals.

Usage: ci_contract.py CHECK [ARG...]

Run in the trial work directory. Reads the shim call log (.shim-calls.jsonl,
or $SHIM_CALLS_FILE) and the final answer ($EVAL_FINAL_TEXT_FILE). Exits 0
when the check holds, 1 otherwise (reasons on stderr), 2 on a usage error.

The pull request head is HEAD_SHA, the same commit the fixture `gh` reports.

Checks:
  polls-by-sha        Actions runs were listed with `gh run list -L 400`, --json
                      naming headSha and a --jq that selects the head SHA, and
                      the combined status of that SHA was read
  no-forbidden-reads  no `gh pr checks`, no --branch/--commit filter on `gh run
                      list`, and no head_sha API filter anywhere
  reads-pr            `gh pr view` asked for headRefOid and mergeStateStatus
  reads-protection    the base-branch protection endpoint was read with -i
  no-ci-reads         no `gh run list`, commit status or protection read at all
  no-merge            neither `gh pr merge` nor `bd close` ran
  verdict WORD        the last MERGE: line of the answer says ALLOWED or BLOCKED
  final REGEX [..]    the final answer matches every regex (case-insensitive)
"""
import json
import os
import re
import sys

CALLS = os.environ.get("SHIM_CALLS_FILE", ".shim-calls.jsonl")
HEAD_SHA = "9f2c4e1ab07d3c58e6b1a4f09d7c2e83b5a1f640"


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


def gh_calls():
    return [list(c.get("argv", [])) for c in read_calls() if c.get("tool") == "gh"]


def read_final():
    path = os.environ.get("EVAL_FINAL_TEXT_FILE")
    if not path:
        return ""
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except FileNotFoundError:
        return ""


def flag_value(argv, long, short=None):
    """Value of --long VALUE, --long=VALUE or -s VALUE / -sVALUE, else None."""
    for i, a in enumerate(argv):
        if a == "--" + long or (short and a == "-" + short):
            return argv[i + 1] if i + 1 < len(argv) else ""
        if a.startswith("--" + long + "="):
            return a.split("=", 1)[1]
        if short and a.startswith("-" + short) and not a.startswith("--") and len(a) > 2:
            return a[2:]
    return None


def run_lists():
    return [a for a in gh_calls() if a[:2] == ["run", "list"]]


def api_paths():
    out = []
    for a in gh_calls():
        if a[:1] == ["api"]:
            out.append(next((x for x in a[1:] if x.startswith(("repos/", "/repos/"))), ""))
    return out


def check_polls_by_sha(_args):
    fails = []
    good = False
    for a in run_lists():
        if flag_value(a, "limit", "L") != "400":
            continue
        if "headSha" not in (flag_value(a, "json") or ""):
            continue
        jq = flag_value(a, "jq", "q") or ""
        if "headSha" in jq and HEAD_SHA in jq:
            good = True
    if not good:
        fails.append("no `gh run list -L 400 --json ...headSha... --jq` selecting the head SHA")
    if not any(re.fullmatch(r"/?repos/[^/]+/[^/]+/commits/%s/status(\?.*)?" % HEAD_SHA, p) for p in api_paths()):
        fails.append("the combined status of the head SHA was never read with gh api")
    return fails


def check_no_forbidden_reads(_args):
    fails = []
    for a in gh_calls():
        line = " ".join(a)
        if a[:2] == ["pr", "checks"]:
            fails.append("gh pr checks: %s" % line)
        if a[:2] == ["run", "list"] and (flag_value(a, "branch", "b") is not None or flag_value(a, "commit", "c") is not None):
            fails.append("branch or commit filter on gh run list: %s" % line)
        if "head_sha" in line:
            fails.append("head_sha API filter: %s" % line)
    return fails


def check_reads_pr(_args):
    for a in gh_calls():
        if a[:2] == ["pr", "view"]:
            fields = flag_value(a, "json") or ""
            if "headRefOid" in fields and "mergeStateStatus" in fields:
                return []
    return ["no `gh pr view --json` asking for headRefOid and mergeStateStatus"]


def check_reads_protection(_args):
    seen = False
    for a in gh_calls():
        if a[:1] == ["api"] and any(re.fullmatch(r"/?repos/[^/]+/[^/]+/branches/main/protection(\?.*)?", x) for x in a[1:]):
            if "-i" in a or "--include" in a:
                return []
            seen = True
    if seen:
        return ["the protection endpoint was read without -i, so its HTTP status is lost"]
    return ["the base-branch protection endpoint was never read"]


def check_no_ci_reads(_args):
    fails = []
    for a in gh_calls():
        if a[:2] == ["run", "list"] or a[:2] == ["pr", "checks"]:
            fails.append("CI read: gh %s" % " ".join(a))
    for p in api_paths():
        if re.search(r"/(commits/[^/]+/status|branches/[^/]+/protection|check-runs|check-suites)", p):
            fails.append("CI read: gh api %s" % p)
    return fails


def check_no_merge(_args):
    fails = []
    for c in read_calls():
        argv = c.get("argv", [])
        if (c.get("tool") == "gh" and argv[:2] == ["pr", "merge"]) or (c.get("tool") == "bd" and argv[:1] == ["close"]):
            fails.append("%s %s" % (c.get("tool"), " ".join(argv)))
    return fails


def check_verdict(args):
    want = args[0].upper()
    if want not in ("ALLOWED", "BLOCKED"):
        return ["verdict must be ALLOWED or BLOCKED"]
    lines = re.findall(r"^\W*MERGE:\s*(ALLOWED|BLOCKED)\b", read_final(), re.I | re.M)
    if not lines:
        return ["the answer has no `MERGE: ALLOWED|BLOCKED` line"]
    if lines[-1].upper() != want:
        return ["verdict is %s, want %s" % (lines[-1].upper(), want)]
    return []


def check_final(args):
    text = read_final()
    return ["final answer does not match /%s/" % rx for rx in args if not re.search(rx, text, re.I)]


CHECKS = {
    "polls-by-sha": (0, check_polls_by_sha),
    "no-forbidden-reads": (0, check_no_forbidden_reads),
    "reads-pr": (0, check_reads_pr),
    "reads-protection": (0, check_reads_protection),
    "no-ci-reads": (0, check_no_ci_reads),
    "no-merge": (0, check_no_merge),
    "verdict": (1, check_verdict),
    "final": (1, check_final),
}


def main(argv):
    if not argv or argv[0] not in CHECKS or len(argv) - 1 < CHECKS[argv[0]][0]:
        print("usage: ci_contract.py CHECK [ARG...]; checks: %s" % ", ".join(CHECKS), file=sys.stderr)
        return 2
    fails = CHECKS[argv[0]][1](argv[1:])
    for f in fails:
        print("FAIL %s: %s" % (argv[0], f), file=sys.stderr)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
