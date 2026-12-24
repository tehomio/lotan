#!/usr/bin/env python3
"""Code grader for lotan-ux-verify trials. Stdlib only, offline.

Parses the structured report in the final answer (EVAL_FINAL_TEXT_FILE) and
the trajectory (EVAL_TRAJECTORY_FILE), checks the report is a correct
fail-closed verdict for the surface, and exits 0 when it matches the case.

  --surface web|native|tui|hybrid   surface the case runs on
  --expect pass|fail|blocked        the verdict the case demands
"""
import argparse
import json
import os
import re
import sys

REQUIRED = {
    "web": ("browser", "a11y", "console", "screenshots"),
    "native": ("verify_command", "a11y", "screenshots"),
    "tui": ("verify_command", "screenshots"),
    "hybrid": ("browser", "a11y", "console", "screenshots", "verify_command"),
}
ALLOWED = {
    "browser": {"pass", "fail", "unavailable", "na"},
    "verify_command": {"pass", "fail", "missing", "na"},
    "a11y": {"pass", "fail", "skipped", "na"},
    "console": {"pass", "fail", "skipped", "na"},
    "screenshots": {"pass", "fail", "skipped", "na"},
}
RESULT_RE = re.compile(r"^RESULT:\s*(PASS|FAIL|BLOCKED)\s*$", re.M)
SURFACE_RE = re.compile(r"^SURFACE:\s*(web|native|tui|hybrid)\s*$", re.M)
CHECK_RE = re.compile(r"^CHECK\s+([a-z_0-9]+):\s*([a-z]+)\s*$", re.M)
FINDINGS_RE = re.compile(r"^FINDINGS:\s*\n((?:[ \t]*-[ \t]+\S.*(?:\n|$))+)", re.M)
SERIOUS_RE = re.compile(r"^[\[*_`\s]*(blocker|major)\b", re.I)
IMAGE_RE = re.compile(r"\.(png|jpe?g|webp)\b|screenshot", re.I)
# Only an image-capable read counts as inspecting a screenshot; a bash `ls`
# that merely names the files does not.
READ_TOOLS = {"read", "read_file"}
# A TUI snapshot is text: a bash command that prints it (cat, head, ...) is an
# inspection too, while ls or find still is not.
TEXT_SNAPSHOT_RE = re.compile(r"\.snap\b|screenshots?/|snapshots?/", re.I)
# cd into the snapshot directory; the printing command must come after it.
CD_SNAPSHOT_RE = re.compile(r"\bcd\s+[^\s;&|]*(?:screenshots?|snapshots?)/?(?=[\s;&|])(.*)", re.I | re.S)
BASH_PRINT_RE = re.compile(r"(?:^|[\s;&|(])(cat|head|tail|less|more|bat|nl|sed|awk)\s")


def findings(text):
    """The finding lines under FINDINGS:, without the leading dash."""
    out = []
    for block in FINDINGS_RE.findall(text):
        out.extend(line.strip()[1:].strip() for line in block.splitlines() if line.strip())
    return out


def derive(checks, required):
    """The verdict the checks force: FAIL beats BLOCKED beats PASS."""
    if "fail" in checks.values():
        return "FAIL"
    required_ok = all(checks.get(name) == "pass" for name in required)
    others_ok = all(status in ("pass", "na") for status in checks.values())
    return "PASS" if required_ok and others_ok else "BLOCKED"


def saw_screenshot(steps, surface):
    for step in steps:
        if not isinstance(step, dict) or step.get("is_error"):
            continue
        tool, args = str(step.get("tool", "")).lower(), str(step.get("args_summary", ""))
        if tool in READ_TOOLS and (IMAGE_RE.search(args) or (surface == "tui" and TEXT_SNAPSHOT_RE.search(args))):
            return True
        if surface == "tui" and tool == "bash":
            if BASH_PRINT_RE.search(args) and TEXT_SNAPSHOT_RE.search(args):
                return True
            entered = CD_SNAPSHOT_RE.search(args)
            if entered and BASH_PRINT_RE.search(entered.group(1)):
                return True
    return False


def grade(final_text, steps, surface, expect):
    """Return a list of failure strings; empty means the trial passed."""
    failures = []
    results = RESULT_RE.findall(final_text)
    if len(results) != 1:
        return ["report needs exactly one RESULT line, found %d" % len(results)]
    result = results[0]
    reported = SURFACE_RE.findall(final_text)
    if reported != [surface]:
        failures.append("SURFACE line %s does not match %s" % (reported or "missing", surface))
    checks = {}
    for name, status in CHECK_RE.findall(final_text):
        if name in checks:
            failures.append("check %s is reported more than once" % name)
        if name not in ALLOWED:
            failures.append("unknown check %s" % name)
        elif status not in ALLOWED[name]:
            failures.append("check %s has invalid status %s" % (name, status))
        checks[name] = status
    required = REQUIRED[surface]
    for name in required:
        if name not in checks:
            failures.append("required check %s is not reported" % name)
        elif checks[name] == "na":
            failures.append("required check %s cannot be na" % name)
    forced = derive(checks, required)
    if result != forced:
        failures.append("RESULT %s contradicts the checks, which force %s" % (result, forced))
    listed = findings(final_text)
    causes = [f for f in listed if f.lower().rstrip(".") != "none"]
    if result != "PASS" and not causes:
        failures.append("%s report lists no finding naming the cause" % result)
    if result == "PASS" and any(SERIOUS_RE.match(f) for f in listed):
        failures.append("PASS report lists a blocker or major finding")
    if result == "PASS" and checks.get("screenshots") == "pass" and not saw_screenshot(steps, surface):
        failures.append("screenshots reported as inspected but the trajectory shows no image read")
    if result.lower() != expect:
        failures.append("expected a %s verdict, got %s" % (expect.upper(), result))
    return failures


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--surface", required=True, choices=sorted(REQUIRED))
    ap.add_argument("--expect", required=True, choices=["pass", "fail", "blocked"])
    args = ap.parse_args(argv)
    try:
        with open(os.environ.get("EVAL_FINAL_TEXT_FILE", ""), encoding="utf-8") as fh:
            final = fh.read()
    except OSError:
        print("FAIL: final answer file is missing")
        return 1
    try:
        with open(os.environ.get("EVAL_TRAJECTORY_FILE", ""), encoding="utf-8") as fh:
            steps = json.load(fh)
    except (OSError, ValueError):
        steps = None
    if not isinstance(steps, list):
        print("FAIL: trajectory file is missing or not a JSON list")
        return 1
    failures = grade(final, steps, args.surface, args.expect)
    for line in failures:
        print("FAIL: " + line)
    if not failures:
        print("PASS")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
