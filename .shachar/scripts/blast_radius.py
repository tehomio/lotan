#!/usr/bin/env python3
"""Informational blast-radius callout for prod/homelab deploy paths.

Repo-specific path regexes come from `patterns` in `<repo>/.agents/blast-radius.toml`.
Prints JSON `{"dangerous": bool, "matches": [...], "callout": "..."}` and always exits 0.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
import tomllib
from collections.abc import Iterable
from pathlib import Path

_PATTERNS = (
    re.compile(r"^infra/terraform/(?:.+/)?prod/.+$"),
    re.compile(r"firewall"),
    re.compile(r"dns.*prod"),
)


def repo_patterns(repo: Path) -> tuple[re.Pattern[str], ...]:
    """Repo-layer regexes; a missing or unreadable file adds none (never blocks)."""
    try:
        data = tomllib.loads((repo / ".agents/blast-radius.toml").read_text())
        patterns = data.get("patterns", [])
        if not isinstance(patterns, list):
            return ()
        return tuple(re.compile(p) for p in patterns)
    except (OSError, ValueError, re.error, TypeError):
        return ()


def is_dangerous(path: str, extra: Iterable[re.Pattern[str]] = ()) -> bool:
    norm = path.replace("\\", "/").lstrip("./").lower()
    return any(pattern.search(norm) for pattern in (*_PATTERNS, *extra))


def evaluate(paths: Iterable[str], extra: Iterable[re.Pattern[str]] = ()) -> dict[str, object]:
    extra = tuple(extra)
    matches = sorted({p for p in paths if p and is_dangerous(p, extra)})
    if not matches:
        return {"dangerous": False, "matches": [], "callout": ""}
    sample = ", ".join(matches[:5])
    suffix = f" (+{len(matches) - 5} more)" if len(matches) > 5 else ""
    callout = f"High-blast-radius prod/homelab paths modified ({len(matches)}): {sample}{suffix}"
    return {"dangerous": True, "matches": matches, "callout": callout}


def _git_changed_files(repo: Path, base: str | None, head: str) -> list[str]:
    if base is None:
        chk = subprocess.run(
            ["git", "-C", str(repo), "rev-parse", "--verify", "--quiet", "origin/main^{commit}"],
            check=False,
            capture_output=True,
            text=True,
            timeout=10,
        )
        head_rev = subprocess.run(
            ["git", "-C", str(repo), "rev-parse", "--verify", "--quiet", f"{head}^{{commit}}"],
            check=False,
            capture_output=True,
            text=True,
            timeout=10,
        )
        if chk.returncode == 0 and chk.stdout.strip() != head_rev.stdout.strip():
            diff_spec = f"origin/main...{head}"
        else:
            diff_spec = f"{head}~1..{head}"
    else:
        diff_spec = f"{base}...{head}"
    proc = subprocess.run(
        ["git", "-C", str(repo), "diff", "--name-only", "--no-renames", diff_spec],
        check=True,
        capture_output=True,
        text=True,
        timeout=30,
    )
    return [line for line in proc.stdout.splitlines() if line]


class _NeverFailParser(argparse.ArgumentParser):
    def error(self, message: str) -> None:  # type: ignore[override]
        print(json.dumps({"dangerous": False, "matches": [], "callout": f"usage: {message}"}))
        raise SystemExit(0)


def main(argv: list[str] | None = None) -> int:
    parser = _NeverFailParser(description=__doc__)
    parser.add_argument("--repo", type=Path, default=Path.cwd())
    parser.add_argument("--base", default=None)
    parser.add_argument("--head", default="HEAD")
    parser.add_argument("--files", nargs="+", action="extend", default=[])
    args = parser.parse_args(argv)
    paths = list(args.files)
    if args.base or not args.files:
        try:
            paths.extend(_git_changed_files(args.repo, args.base, args.head))
        except (OSError, subprocess.SubprocessError) as exc:
            print(json.dumps({"dangerous": False, "matches": [], "callout": f"git diff: {exc}"}))
            return 0
    print(json.dumps(evaluate(paths, repo_patterns(args.repo))))
    return 0


if __name__ == "__main__":
    sys.exit(main())
