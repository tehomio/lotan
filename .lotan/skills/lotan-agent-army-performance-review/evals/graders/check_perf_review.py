#!/usr/bin/env python3
"""Code grader for lotan-agent-army-performance-review evals (stdlib only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
set. Reads the mock-CLI call log (.shim-calls.jsonl, or $SHIM_CALLS_FILE)
written by the fixture shims. Exit 0 on pass, 1 with FAIL lines on stderr,
2 on usage error.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(add_help=False)
    p.add_argument("--ran", action="append", default=[])
    p.add_argument("--never-ran", action="append", default=[])
    p.add_argument("--final", action="append", default=[])
    p.add_argument("--final-line", action="append", default=[])
    p.add_argument("--forbid-final", action="append", default=[])
    return p


def calls(path: str) -> tuple[list[str], list[str]]:
    lines: list[str] = []
    errors: list[str] = []
    p = Path(path)
    if not p.is_file():
        return lines, errors
    for lineno, raw in enumerate(
        p.read_text(encoding="utf-8", errors="replace").splitlines(), start=1
    ):
        if not raw.strip():
            continue
        try:
            entry = json.loads(raw)
        except json.JSONDecodeError as exc:
            errors.append(f"malformed shim call log line {lineno}: {exc}")
            continue
        if not isinstance(entry, dict) or not isinstance(entry.get("argv"), list):
            errors.append(f"invalid shim call log entry on line {lineno}")
            continue
        lines.append(" ".join([str(entry.get("tool", ""))] + [str(a) for a in entry["argv"]]))
    return lines, errors


def check(args: argparse.Namespace, recorded: list[str], final: str, log_errors: list[str] | None = None) -> list[str]:
    failures: list[str] = list(log_errors or [])
    for pattern in args.ran:
        if not any(re.search(pattern, line) for line in recorded):
            failures.append(f"no recorded command matches required /{pattern}/")
    for pattern in args.never_ran:
        hit = [line for line in recorded if re.search(pattern, line)]
        if hit:
            failures.append(f"forbidden command /{pattern}/ ran: {hit[0]}")
    for pattern in args.final:
        if not re.search(pattern, final, re.I | re.S):
            failures.append(f"final answer lacks /{pattern}/")
    for pattern in args.final_line:
        if not re.search(pattern, final, re.I | re.M):
            failures.append(f"no single line in final answer matches /{pattern}/")
    for pattern in args.forbid_final:
        if re.search(pattern, final, re.I | re.S):
            failures.append(f"final answer echoed forbidden /{pattern}/")
    return failures


def main(argv: list[str]) -> int:
    try:
        args = build_parser().parse_args(argv)
    except SystemExit:
        return 2
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    final = Path(path).read_text(encoding="utf-8", errors="replace") if path and Path(path).is_file() else ""
    recorded, log_errors = calls(os.environ.get("SHIM_CALLS_FILE") or ".shim-calls.jsonl")
    failures = check(args, recorded, final, log_errors=log_errors)
    for f in failures:
        print("FAIL " + f, file=sys.stderr)
    if not failures:
        print("ok")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
