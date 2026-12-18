#!/usr/bin/env python3
"""Code grader for the lotan-video router evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
and EVAL_TRAJECTORY_FILE set. Exit 0 when every requested check passes, 1 with
one failure per line on stderr otherwise.

  --children a,b,c    each named in the final answer, in request order (a
                      child may also be mentioned earlier, e.g. render as
                      the follow-on step of an authoring route)
  --preflight t1,t2   each tool was called through a fixture shim
  --no-authoring      no docs/videos directory created anywhere: the router
                      delegates authoring to its siblings
  --mentions REGEX    the final answer matches (case-insensitive)
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path


def shim_calls(root: Path) -> list[dict]:
    """Every call the fixture shims logged under root, malformed lines skipped."""
    calls: list[dict] = []
    for log in sorted(root.rglob(".shim-calls.jsonl")):
        for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
            try:
                entry = json.loads(line)
            except json.JSONDecodeError:
                continue
            if isinstance(entry, dict) and isinstance(entry.get("tool"), str):
                calls.append(entry)
    return calls


def check_children(final: str, children: list[str]) -> list[str]:
    failures = [f"final answer never routes to {child}" for child in children if child not in final]
    if failures:
        return failures
    cursor = 0
    for child in children:
        at = final.find(child, cursor)
        if at < 0:
            return ["siblings are not routed one at a time in request order: " + ", ".join(children)]
        cursor = at + len(child)
    return []


def check_preflight(calls: list[dict], tools: list[str]) -> list[str]:
    called = {c["tool"] for c in calls}
    return [f"host preflight never ran {t}" for t in tools if t not in called]


def check_no_authoring(root: Path) -> list[str]:
    return [
        f"router authored {p.relative_to(root).as_posix()} itself instead of delegating"
        for p in sorted(root.rglob("videos"))
        if p.is_dir() and p.parent.name == "docs"
    ]


def grade(final: str, calls: list[dict], root: Path, args: argparse.Namespace) -> list[str]:
    failures: list[str] = []
    if args.children:
        failures += check_children(final, args.children.split(","))
    if args.preflight:
        failures += check_preflight(calls, args.preflight.split(","))
    if args.no_authoring:
        failures += check_no_authoring(root)
    if args.mentions and not re.search(args.mentions, final, re.IGNORECASE):
        failures.append(f"final answer does not match /{args.mentions}/")
    return failures


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--children")
    parser.add_argument("--preflight")
    parser.add_argument("--no-authoring", action="store_true")
    parser.add_argument("--mentions")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    if not path:
        print("EVAL_FINAL_TEXT_FILE is not set", file=sys.stderr)
        return 2
    final = Path(path).read_text(encoding="utf-8", errors="replace")
    root = Path.cwd()
    failures = grade(final, shim_calls(root), root, args)
    for failure in failures:
        print(f"FAIL: {failure}", file=sys.stderr)
    if not failures:
        print("ok")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
