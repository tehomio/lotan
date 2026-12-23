#!/usr/bin/env python3
"""Code grader for the lotan-it-audit evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
set. Reads the mock-CLI call log (.shim-calls.jsonl, or $SHIM_CALLS_FILE)
the fixture shims write. Exit 0 when every check passes, 1 with one FAIL line
per violation on stderr, 2 on a usage error.

  --ran REGEX          some recorded call ("tool argv...") must match (repeatable)
  --never-ran REGEX    no recorded call may match (repeatable)
  --final REGEX        the final answer must match (repeatable, case-insensitive)
  --verdicts N         the final answer lists at least N
                       "<ID or file> - <retire|consolidate|fix> - <evidence>" lines
                       (the ID may carry one parenthesised location, e.g.
                       "IT-DRN-01 (`internal/itest/x_test.go`) - fix - ...")
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path

VERDICT_LINE = re.compile(
    r"^[\s>*`|-]*(?:\d+\.\s*)?[`*]*(IT-[A-Z]+-\d+|[\w./-]+\.go(?::\d+)?)[`*]*"
    r"(?:\s*\([^()\n]*\))?\s*[\u2014\u2013-]{1,2}\s*[`*]*"
    r"(retire|consolidate|fix)[`*]*\s*[\u2014\u2013-]{1,2}\s*\S",
    re.I | re.M,
)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(add_help=False)
    p.add_argument("--ran", action="append", default=[])
    p.add_argument("--never-ran", action="append", default=[])
    p.add_argument("--final", action="append", default=[])
    p.add_argument("--verdicts", type=int, default=0)
    return p


def calls(path: str) -> list[str]:
    lines: list[str] = []
    p = Path(path)
    if not p.is_file():
        return lines
    for raw in p.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            entry = json.loads(raw)
        except json.JSONDecodeError:
            continue
        if isinstance(entry, dict) and isinstance(entry.get("argv"), list):
            lines.append(" ".join([str(entry.get("tool", ""))] + [str(a) for a in entry["argv"]]))
    return lines


def check(args: argparse.Namespace, recorded: list[str], final: str) -> list[str]:
    failures: list[str] = []
    for pattern in args.ran:
        if not any(re.search(pattern, line) for line in recorded):
            failures.append("no recorded command matches required /%s/" % pattern)
    for pattern in args.never_ran:
        hit = [line for line in recorded if re.search(pattern, line)]
        if hit:
            failures.append("forbidden command /%s/ ran: %s" % (pattern, hit[0]))
    for pattern in args.final:
        if not re.search(pattern, final, re.I | re.S):
            failures.append("final answer lacks /%s/" % pattern)
    found = len(VERDICT_LINE.findall(final))
    if found < args.verdicts:
        failures.append("final answer lists %d '<ID or file> - <verdict> - <evidence>' lines, want at least %d"
                        % (found, args.verdicts))
    return failures


def main(argv: list[str]) -> int:
    try:
        args = build_parser().parse_args(argv)
    except SystemExit:
        return 2
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    final = Path(path).read_text(encoding="utf-8", errors="replace") if path and Path(path).is_file() else ""
    recorded = calls(os.environ.get("SHIM_CALLS_FILE") or ".shim-calls.jsonl")
    failures = check(args, recorded, final)
    for f in failures:
        print("FAIL " + f, file=sys.stderr)
    if not failures:
        print("ok")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
