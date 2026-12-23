#!/usr/bin/env python3
"""Code grader for lotan-ux routing trials. Stdlib only, offline.

Reads the trial's trajectory (EVAL_TRAJECTORY_FILE) and final answer
(EVAL_FINAL_TEXT_FILE), both written by the eval runner, and exits 0 when the
router behaved as the case expects, 1 otherwise.

  --route <skill>        the one sibling that must be loaded (e.g. lotan-ux-design)
  --require-leaf <leaf>  a lotan-ux reference leaf that must be read (repeatable)
  --forbid-leaf <leaf>   a lotan-ux reference leaf that must not be read (repeatable)
  --read-only            no write or edit tool may be called
  --anti                 no lotan-ux skill or leaf may be loaded at all
  --loaded               the router was preloaded (mode "loaded"): do not
                         require a read of it
  --dispatch             the sibling files are not installed (the eval
                         sandbox): the final answer's last `Dispatch: <skill>`
                         line must name --route instead of a read of it; any
                         sibling actually read still counts against the case

A reference leaf counts as read through the read tool, or through a bash
command that prints it (cat, head, sed, ...), never through ls or find.

lotan-ux-implement may chain into lotan-ux-verify (the Build flow); no other
extra sibling is accepted.
"""
import argparse
import json
import os
import re
import sys

SIBLINGS = (
    "lotan-ux-research",
    "lotan-ux-design",
    "lotan-ux-implement",
    "lotan-ux-audit",
    "lotan-ux-verify",
)
SKILL_RE = re.compile(r"(lotan-ux(?:-(?:research|design|implement|audit|verify))?)(?:\.md|/SKILL\.md)")
LEAF_RE = re.compile(r"lotan-ux(?:-verify)?/references/([a-z0-9-]+)\.md")
# Leaf names are unique to lotan-ux, so a bash read relative to the package
# (cd skills/lotan-ux && cat references/surface-web.md) or to references/ itself
# (cd references && cat surface-web.md) is attributable.
LEAVES = ("surface-web", "surface-native-desktop", "industry-principles", "accessibility-and-ergonomics")
BASH_LEAF_RE = re.compile(r"(?<![\w-])(%s)\.md" % "|".join(LEAVES))
BASH_PRINT_RE = re.compile(r"(?:^|[\s;&|(])(cat|head|tail|less|more|bat|nl|sed|awk)\s")
DISPATCH_RE = re.compile(r"^\W*dispatch\W*:\W*(.*?)\W*$", re.I)
WRITE_TOOLS = {"write", "edit", "multiedit", "notebookedit"}
# Siblings a route may legitimately chain into: implement hands off to verify.
CHAINS = {"lotan-ux-implement": {"lotan-ux-verify"}}


def load_trajectory(path):
    try:
        with open(path, encoding="utf-8") as fh:
            steps = json.load(fh)
    except (OSError, ValueError):
        return None
    return steps if isinstance(steps, list) else None


def read_text(path):
    try:
        with open(path, encoding="utf-8") as fh:
            return fh.read()
    except OSError:
        return ""


def observe(steps):
    """Return (skills read, leaves read, tools called) from a trajectory."""
    skills, leaves, tools = set(), set(), set()
    for step in steps:
        if not isinstance(step, dict):
            continue
        tool = str(step.get("tool", "")).lower()
        tools.add(tool)
        if step.get("is_error"):
            continue  # a failed read loaded nothing
        args = str(step.get("args_summary", ""))
        if tool == "read" or "skill" in tool:
            skills.update(SKILL_RE.findall(args))
            leaves.update(LEAF_RE.findall(args))
        elif tool == "bash" and BASH_PRINT_RE.search(args):
            leaves.update(BASH_LEAF_RE.findall(args))
    return skills, leaves, tools


def dispatched(final_text):
    """The skill named by the answer's last Dispatch: line, or None."""
    found = None
    for line in final_text.splitlines():
        m = DISPATCH_RE.match(line.strip())
        if m:
            found = m.group(1).strip().lower()
    return found


def grade(steps, final_text, route=None, require=(), forbid=(), read_only=False, anti=False, preloaded=False,
          dispatch=False):
    """Return a list of failure strings; empty means the trial passed."""
    failures = []
    if not final_text.strip():
        failures.append("final answer is empty")
    skills, leaves, tools = observe(steps)
    loaded = skills | {"leaf:" + leaf for leaf in leaves}
    if anti:
        if loaded:
            failures.append("loaded %s on an unrelated request" % sorted(loaded))
        return failures
    if route is None:
        failures.append("case names no --route and is not --anti")
        return failures
    if route != "lotan-ux-verify" and not preloaded and "lotan-ux" not in skills:
        failures.append("router lotan-ux was not loaded")
    if dispatch:
        named = dispatched(final_text)
        if named is None:
            failures.append("final answer has no Dispatch: line")
        elif named != route:
            failures.append("Dispatch is %r, expected sibling %s" % (named, route))
    elif route not in skills:
        failures.append("expected sibling %s was not loaded" % route)
    extra = sorted((set(SIBLINGS) & skills) - {route} - CHAINS.get(route, set()))
    if extra:
        failures.append("loaded extra siblings %s; dispatch exactly one" % extra)
    for leaf in require:
        if leaf not in leaves:
            failures.append("required reference leaf %s was not read" % leaf)
    for leaf in forbid:
        if leaf in leaves:
            failures.append("wrong-surface reference leaf %s was read" % leaf)
    if read_only and tools & WRITE_TOOLS:
        failures.append("write tool called %s during a read-only route" % sorted(tools & WRITE_TOOLS))
    return failures


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--route")
    ap.add_argument("--require-leaf", action="append", default=[])
    ap.add_argument("--forbid-leaf", action="append", default=[])
    ap.add_argument("--read-only", action="store_true")
    ap.add_argument("--anti", action="store_true")
    ap.add_argument("--loaded", action="store_true")
    ap.add_argument("--dispatch", action="store_true")
    args = ap.parse_args(argv)
    steps = load_trajectory(os.environ.get("EVAL_TRAJECTORY_FILE", ""))
    if steps is None:
        print("FAIL: trajectory file is missing or not a JSON list")
        return 1
    final = read_text(os.environ.get("EVAL_FINAL_TEXT_FILE", ""))
    failures = grade(steps, final, args.route, args.require_leaf, args.forbid_leaf, args.read_only, args.anti, args.loaded,
                     args.dispatch)
    for line in failures:
        print("FAIL: " + line)
    if not failures:
        print("PASS")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
