#!/usr/bin/env python3
"""Informational callout for high-blast-radius paths (live rollout, security-sensitive).

Rules merge from three layers, each optional and never fatal:
- `lifecycle.security_trigger` via `lotan --repo <repo> --json status` (keys `tokens`,
  `prefixes`, `suffixes`, `basenames`, `live_apply_roots`; absent on older lotan);
- `blast-radius.toml` in the user layer (`user_layer_dir`) and the repo layer
  (`repo_layer_dir`), both from `lotan --repo <repo> config --paths` (a single call).
  Each file holds `patterns = ["<regex>", ...]`. Older lotan without these keys falls back
  to the `blast-radius.toml` beside the repo's `local_config`.
The CLI is `lotan` (the legacy `shachar` binary is only a lookup fallback).
Prints JSON `{"dangerous": bool, "matches": [...], "callout": "..."}` and always exits 0.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import tomllib
from collections.abc import Iterable
from dataclasses import dataclass, field
from pathlib import Path


@dataclass
class Rules:
    regexes: list[re.Pattern[str]] = field(default_factory=list)
    tokens: list[str] = field(default_factory=list)
    prefixes: list[str] = field(default_factory=list)
    suffixes: list[str] = field(default_factory=list)
    basenames: list[str] = field(default_factory=list)
    roots: list[str] = field(default_factory=list)


def _lotan_json(repo: Path, *args: str) -> dict[str, object]:
    """Parsed `lotan --repo <repo> --json ...` output, or {} on any failure."""
    override = os.environ.get("LOTAN_BIN", "")
    cli = (override if os.path.isabs(override) else "") or shutil.which("lotan") or shutil.which("shachar")
    if not cli:
        return {}
    try:
        proc = subprocess.run(
            [cli, "--repo", str(repo), *args],
            check=False,
            capture_output=True,
            text=True,
            timeout=20,
        )
        data = json.loads(proc.stdout) if proc.returncode == 0 else {}
    except (OSError, ValueError, subprocess.SubprocessError):
        return {}
    return data if isinstance(data, dict) else {}


def _strs(value: object) -> list[str]:
    if not isinstance(value, list):
        return []
    return [v.strip().lower() for v in value if isinstance(v, str) and v.strip()]


def _add_regexes(rules: Rules, patterns: object) -> None:
    if not isinstance(patterns, list):
        return
    for pattern in patterns:
        try:
            rules.regexes.append(re.compile(str(pattern)))
        except re.error:
            continue


def _add_toml(rules: Rules, path: Path) -> None:
    """A missing or unreadable TOML file adds no patterns."""
    try:
        data = tomllib.loads(path.read_text())
    except (OSError, ValueError):
        return
    _add_regexes(rules, data.get("patterns", []))


def load_rules(repo: Path) -> Rules:
    rules = Rules()
    paths = _lotan_json(repo, "config", "--paths")
    status = _lotan_json(repo, "--json", "status")
    lifecycle = status.get("lifecycle")
    trigger = lifecycle.get("security_trigger", {}) if isinstance(lifecycle, dict) else {}
    value = trigger.get("value", {}) if isinstance(trigger, dict) else {}
    if isinstance(value, dict):
        rules.tokens = _strs(value.get("tokens"))
        rules.prefixes = _strs(value.get("prefixes"))
        rules.suffixes = _strs(value.get("suffixes"))
        rules.basenames = _strs(value.get("basenames"))
        rules.roots = [r.rstrip("/") for r in _strs(value.get("live_apply_roots"))]
    user_dir = paths.get("user_layer_dir")
    repo_dir = paths.get("repo_layer_dir")
    if isinstance(user_dir, str) and user_dir:
        _add_toml(rules, Path(user_dir) / "blast-radius.toml")
    if isinstance(repo_dir, str) and repo_dir:
        _add_toml(rules, Path(repo_dir) / "blast-radius.toml")
    if not (isinstance(user_dir, str) and user_dir) and not (isinstance(repo_dir, str) and repo_dir):
        local = paths.get("local_config")
        if isinstance(local, str) and local:
            _add_toml(rules, Path(local).parent / "blast-radius.toml")
    return rules


def is_dangerous(path: str, rules: Rules) -> bool:
    norm = path.replace("\\", "/")
    while norm.startswith("./"):
        norm = norm[2:]
    norm = norm.lower()
    base = norm.rsplit("/", 1)[-1]
    return (
        any(token in norm for token in rules.tokens)
        or any(norm.startswith(p) for p in rules.prefixes)
        or any(norm.endswith(s) for s in rules.suffixes)
        or base in rules.basenames
        or any(norm == r or norm.startswith(r + "/") for r in rules.roots)
        or any(pattern.search(norm) for pattern in rules.regexes)
    )


def evaluate(paths: Iterable[str], rules: Rules) -> dict[str, object]:
    matches = sorted({p for p in paths if p and is_dangerous(p, rules)})
    if not matches:
        return {"dangerous": False, "matches": [], "callout": ""}
    sample = ", ".join(matches[:5])
    suffix = f" (+{len(matches) - 5} more)" if len(matches) > 5 else ""
    callout = f"High-blast-radius paths modified ({len(matches)}): {sample}{suffix}"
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
    print(json.dumps(evaluate(paths, load_rules(args.repo))))
    return 0


if __name__ == "__main__":
    sys.exit(main())
