#!/usr/bin/env python3
"""Code grader for the lotan-ux-design evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
set; the design spec is the final answer. Exit 0 when every check passes,
1 with one FAIL line per violation on stderr, 2 on a usage error.

  --tokens=FILE        the fixture's token sheet; the spec must reuse at
                       least --min-tokens of the custom properties it defines,
                       named in full with or without the leading "--"
                       (--space-4 or space-4; never a bare role like "text")
  --min-tokens N       default 4
  --states a,b,...     every state must be named in the spec (case-insensitive)
  --require REGEX      the spec must match (repeatable, case-insensitive)
  --forbid REGEX       the spec must not match (repeatable, case-insensitive)
"""

from __future__ import annotations

import argparse
import os
import re
import sys
from pathlib import Path

TOKEN_DECL = re.compile(r"(--[a-z0-9][a-z0-9-]*)\s*:")


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(add_help=False)
    p.add_argument("--tokens", default="")
    p.add_argument("--min-tokens", type=int, default=4)
    p.add_argument("--states", default="")
    p.add_argument("--require", action="append", default=[])
    p.add_argument("--forbid", action="append", default=[])
    return p


def defined_tokens(path: Path) -> set[str]:
    return set(TOKEN_DECL.findall(path.read_text(encoding="utf-8")))


def check(args: argparse.Namespace, final: str) -> list[str]:
    failures: list[str] = []
    if not final.strip():
        return ["the final answer is empty"]
    if args.tokens:
        path = Path(args.tokens)
        if not path.is_file():
            return ["token sheet %s is missing" % args.tokens]
        used = {t for t in defined_tokens(path)
                if re.search(r"(?<![a-z0-9-])(?:--)?" + re.escape(t[2:]) + r"(?![a-z0-9-])", final)}
        if len(used) < args.min_tokens:
            failures.append("reuses %d existing tokens (%s), want at least %d"
                            % (len(used), ", ".join(sorted(used)) or "none", args.min_tokens))
    for state in [s.strip() for s in args.states.split(",") if s.strip()]:
        if not re.search(r"\b" + re.escape(state), final, re.I):
            failures.append("state matrix lacks the %r state" % state)
    for pattern in args.require:
        if not re.search(pattern, final, re.I | re.S):
            failures.append("spec does not match required /%s/" % pattern)
    for pattern in args.forbid:
        if re.search(pattern, final, re.I | re.S):
            failures.append("spec matches forbidden /%s/" % pattern)
    return failures


def main(argv: list[str]) -> int:
    try:
        args = build_parser().parse_args(argv)
    except SystemExit:
        return 2
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    final = Path(path).read_text(encoding="utf-8", errors="replace") if path and Path(path).is_file() else ""
    failures = check(args, final)
    for f in failures:
        print("FAIL " + f, file=sys.stderr)
    if not failures:
        print("ok")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
