#!/usr/bin/env python3
"""Deterministic code grader for the docs-arch evals. Stdlib only, offline.

Runs in the trial work directory. Reads the files the agent left behind, the
shim call log (.shim-calls.jsonl) and the final answer (EVAL_FINAL_TEXT_FILE).
Every violated expectation is printed as a FAIL line and the exit status is 1.

  --exists PATH             the file must exist
  --absent PATH             the file must not exist
  --contains PATH::REGEX    the file must match REGEX (case-insensitive)
  --not-contains PATH::REGEX  the file must not match REGEX (a stale claim)
  --sections PATH::N        the file must have at least N level-2 headings
  --paths-exist PATH::ROOT  every backticked path in PATH under a top-level
                            directory of ROOT must exist under ROOT
  --called TOOL             the shim log must hold a call of TOOL
  --final REGEX             the final answer must match REGEX
                            (case-insensitive)
"""
import argparse
import json
import os
import re
import sys

PATH_RE = re.compile(r"`([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.*-]+)+/?)`")


def read(path):
    try:
        with open(path, encoding="utf-8") as fh:
            return fh.read()
    except OSError:
        return None


def pair(value, flag, failures):
    left, sep, right = value.partition("::")
    if not sep:
        failures.append("%s needs PATH::VALUE, got %r" % (flag, value))
        return None, None
    return left, right


def calls():
    out = []
    text = read(".shim-calls.jsonl") or ""
    for line in text.splitlines():
        try:
            out.append(json.loads(line))
        except ValueError:
            continue
    return out


def dangling_paths(doc, root):
    """Backticked paths under one of root's top-level directories that do
    not exist there."""
    tops = {name for name in os.listdir(root) if os.path.isdir(os.path.join(root, name))}
    missing = []
    for path in PATH_RE.findall(doc):
        if path.split("/", 1)[0] not in tops or "*" in path:
            continue
        full = os.path.join(root, path.rstrip("/"))
        # `internal/grpcapi.Server` names a symbol in an existing package.
        symbol = os.path.isdir(full.rsplit(".", 1)[0]) if "." in os.path.basename(full) else False
        if not os.path.exists(full) and not symbol:
            missing.append(path)
    return sorted(set(missing))


def grade(args):
    failures = []
    for path in args.exists:
        if not os.path.isfile(path):
            failures.append("%s does not exist" % path)
    for path in args.absent:
        if os.path.exists(path):
            failures.append("%s exists but must not" % path)
    for value in args.contains:
        path, pattern = pair(value, "--contains", failures)
        if path is None:
            continue
        text = read(path)
        if text is None:
            failures.append("%s is missing, so it cannot match %r" % (path, pattern))
        elif not re.search(pattern, text, re.I | re.M):
            failures.append("%s does not match %r" % (path, pattern))
    for value in args.not_contains:
        path, pattern = pair(value, "--not-contains", failures)
        if path is not None and re.search(pattern, read(path) or "", re.I | re.M):
            failures.append("%s still matches %r" % (path, pattern))
    for value in args.sections:
        path, count = pair(value, "--sections", failures)
        if path is None:
            continue
        text = read(path) or ""
        found = len(re.findall(r"^##\s+\S", text, re.M))
        if found < int(count):
            failures.append("%s has %d level-2 sections, want at least %s" % (path, found, count))
    for value in args.paths_exist:
        path, root = pair(value, "--paths-exist", failures)
        if path is None:
            continue
        text = read(path)
        if text is not None and os.path.isdir(root):
            for missing in dangling_paths(text, root):
                failures.append("%s names `%s`, which does not exist" % (path, missing))
    logged = calls()
    for tool in args.called:
        if not any(c.get("tool") == tool for c in logged):
            failures.append("%s was never called" % tool)
    final = read(os.environ.get("EVAL_FINAL_TEXT_FILE", "")) or ""
    if not final.strip():
        failures.append("final answer is empty")
    for pattern in args.final:
        if not re.search(pattern, final, re.I | re.M):
            failures.append("final answer does not match %r" % pattern)
    return failures


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    for flag in ("--exists", "--absent", "--contains", "--not-contains", "--sections", "--paths-exist", "--called", "--final"):
        ap.add_argument(flag, action="append", default=[])
    failures = grade(ap.parse_args(argv))
    for line in failures:
        print("FAIL: " + line)
    if not failures:
        print("PASS")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
