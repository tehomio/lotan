#!/usr/bin/env python3
"""Retention pruning for shachar nightly and release-candidate prereleases.

Standard library only, no side effects at import. Run it from the repository root as
``python3 .config/mise/scripts/release_prune.py`` (the file is not executable).

CLI (exactly these options)::

    release_prune.py --line shachar --kind nightly|rc [--keep N] [--dry-run]

``--keep`` defaults to 7 for ``--kind nightly`` and 5 for ``--kind rc``, and must be >= 1.
``--dry-run`` prints the plan JSON and removes nothing.

Inventory:

* ``--kind nightly``: GitHub releases of ``$CI_REPO`` (``gh api --paginate``) with
  ``prerelease == true`` whose tag is ``v<X.Y.Z>-nightly.<14 digits>.<sha7>``, ordered by the
  14-digit stamp, ties by tag.
* ``--kind rc``: the same listing, filtered to ``prerelease == true`` releases whose tag is
  ``v<X.Y.Z>-rc.<N>.<sha7>``, ordered by (X, Y, Z, N), ties by tag.

Keep set = the newest ``--keep`` builds of the chosen kind, plus every pinned version (exact
quoted tokens in ``mise.toml``, matched against the version or the release tag). The kinds never
see each other's releases.

Never touched: stable ``X.Y.Z`` versions, non-prerelease GitHub releases, and git tags
(an RC's git tag outlives its pruned prerelease).
The script never passes ``--cleanup-tag``, never runs ``git push --delete`` and never
calls the refs API DELETE.

Removal, per pruned version, oldest first:

* ``gh release delete <tag> --repo $CI_REPO --yes`` (no ``--cleanup-tag``); "release not found" =
  already gone (a bare ``HTTP 404`` is a failure: the token cannot see the repository).

Every step is idempotent. A failure on one version still attempts the rest. A read failure
(inventory or pins) removes nothing.

Environment (credentials are never echoed): ``GH_TOKEN`` (read only by ``gh``) and ``CI_REPO``
(``owner/name``).

Exit codes: 0 clean, 1 partial failure or read failure, 2 usage error.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from collections.abc import Callable, Collection, Iterable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path

Runner = Callable[[list[str]], subprocess.CompletedProcess[str]]


def _run(args: list[str]) -> subprocess.CompletedProcess[str]:
    """Run *args* (no shell) capturing text output."""
    return subprocess.run(
        args, capture_output=True, text=True, encoding="utf-8", errors="replace", check=False
    )


_NUM = r"(?:0|[1-9][0-9]*)"
STABLE_RE = re.compile(rf"^{_NUM}\.{_NUM}\.{_NUM}$")
NIGHTLY_VERSION_RE = re.compile(
    rf"^({_NUM})\.({_NUM})\.({_NUM})-nightly\.([0-9]{{14}})\.([0-9a-f]{{7}})$"
)
# Tag prefix of nightly releases (the v line).
NIGHTLY_TAG_PREFIX = "v"
REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
RC_VERSION_RE = re.compile(
    rf"^({_NUM})\.({_NUM})\.({_NUM})-rc\.({_NUM})\.([0-9a-f]{{7}})$"
)
KINDS = ("nightly", "rc")
DEFAULT_KEEP = {"nightly": 7, "rc": 5}

_QUOTED_TOKEN_RE = re.compile(r'"([^"\n]*)"|\'([^\'\n]*)\'')
_PREFIX = "release_prune"
_SPAWN_FAILED_RC = -1  # sentinel return code when a subprocess cannot even be started
_DETAIL_MAX_CHARS = 300  # truncation of captured stderr echoed into messages


class UsageError(ValueError):
    """Bad invocation (exit 2)."""


class PruneError(RuntimeError):
    """Read failure for the line: the line removes nothing (exit 1)."""


def _warn(msg: str) -> None:
    print(f"{_PREFIX}: {msg}", file=sys.stderr)


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def _positive_int(text: str) -> int:
    try:
        value = int(text)
    except ValueError:
        raise argparse.ArgumentTypeError(f"not an integer: {text!r}") from None
    if value < 1:
        raise argparse.ArgumentTypeError(f"must be >= 1, got {value}")
    return value


def _build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="release_prune.py", description=(__doc__ or "").splitlines()[0]
    )
    p.add_argument("--line", required=True, help="shachar")
    p.add_argument("--kind", required=True, choices=KINDS)
    p.add_argument(
        "--keep",
        type=_positive_int,
        default=None,
        help=f"newest builds to keep (default {DEFAULT_KEEP['nightly']} nightly / "
        f"{DEFAULT_KEEP['rc']} rc, >= 1)",
    )
    p.add_argument("--dry-run", action="store_true", help="print the plan, remove nothing")
    return p


def _validate_request(text: str, env: Mapping[str, str]) -> str:
    """Validate ``--line`` and ``CI_REPO``; raise :class:`UsageError` when malformed."""
    if text != "shachar":
        raise UsageError(f"refusing line {text!r}: only 'shachar' is supported")
    ci_repo = env.get("CI_REPO") or ""
    if not REPO_RE.fullmatch(ci_repo):
        raise UsageError(f"CI_REPO must be owner/name, got {ci_repo!r}")
    return ci_repo


# ---------------------------------------------------------------------------
# Pure policy
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class Candidate:
    """A shachar nightly or release-candidate prerelease build."""

    version: str
    order: tuple[int, ...]
    release_tag: str


@dataclass(frozen=True)
class Kept:
    version: str
    release_tag: str
    reasons: tuple[str, ...]


@dataclass(frozen=True)
class Plan:
    keep: tuple[Kept, ...]
    remove: tuple[Candidate, ...]

    def to_json(self) -> dict:
        return {
            "keep": [
                {"version": k.version, "release_tag": k.release_tag, "reasons": list(k.reasons)}
                for k in self.keep
            ],
            "remove": [{"version": c.version, "release_tag": c.release_tag} for c in self.remove],
        }


def _dedupe(inventory: Iterable[Candidate]) -> list[Candidate]:
    """One candidate per release tag."""
    merged: dict[str, Candidate] = {}
    for cand in inventory:
        prev = merged.get(cand.release_tag)
        if prev is None:
            merged[cand.release_tag] = cand
            continue
        merged[cand.release_tag] = Candidate(
            prev.version,
            max(prev.order, cand.order),
            prev.release_tag,
        )
    return list(merged.values())


def _rank(cands: Iterable[Candidate]) -> list[Candidate]:
    """*cands* newest first."""
    return sorted(cands, key=lambda c: (c.order, c.release_tag), reverse=True)


def _is_pinned(c: Candidate, pinned: Collection[str]) -> bool:
    return c.version in pinned or c.release_tag in pinned


def plan_retention(
    inventory: Sequence[Candidate],
    pinned: Collection[str],
    keep: int,
) -> Plan:
    """Split *inventory* into kept and removed builds (pure)."""
    if keep < 1:
        raise ValueError(f"keep must be >= 1, got {keep}")
    cands = _dedupe(inventory)
    prerelease = (c for c in cands if not STABLE_RE.fullmatch(c.version))
    newest = {c.release_tag for c in _rank(prerelease)[:keep]}
    reasons: dict[str, list[str]] = {}
    for c in cands:
        why: list[str] = []
        if STABLE_RE.fullmatch(c.version):
            why.append("stable")
        if c.release_tag in newest:
            why.append("newest")
        if _is_pinned(c, pinned):
            why.append("pinned")
        reasons[c.release_tag] = why
    kept = _rank(c for c in cands if reasons[c.release_tag])
    removed = sorted((c for c in cands if not reasons[c.release_tag]), key=lambda c: (c.order, c.release_tag))
    return Plan(
        keep=tuple(Kept(c.version, c.release_tag, tuple(reasons[c.release_tag])) for c in kept),
        remove=tuple(removed),
    )


def nightly_candidates(releases: Iterable[tuple[str, bool]]) -> list[Candidate]:
    """Nightly prerelease candidates from ``(tag, prerelease)`` pairs."""
    out: list[Candidate] = []
    for tag, prerelease in releases:
        if prerelease is not True:
            continue
        if not tag.startswith(NIGHTLY_TAG_PREFIX):
            continue
        version = tag[len(NIGHTLY_TAG_PREFIX) :]
        m = NIGHTLY_VERSION_RE.fullmatch(version)
        if m is None:
            continue
        out.append(Candidate(version, (int(m.group(4)),), tag))
    return out


def rc_candidates(releases: Iterable[tuple[str, bool]]) -> list[Candidate]:
    """Release-candidate prerelease candidates from ``(tag, prerelease)`` pairs.

    Only GitHub *releases* marked ``prerelease`` whose tag is ``v<X.Y.Z>-rc.<N>.<sha7>`` qualify;
    stable and nightly releases never match. Git tags are never inventoried.
    """
    out: list[Candidate] = []
    for tag, prerelease in releases:
        if prerelease is not True:
            continue
        if not tag.startswith(NIGHTLY_TAG_PREFIX):
            continue
        version = tag[len(NIGHTLY_TAG_PREFIX) :]
        m = RC_VERSION_RE.fullmatch(version)
        if m is None:
            continue
        out.append(Candidate(version, tuple(int(m.group(i)) for i in range(1, 5)), tag))
    return out


# ---------------------------------------------------------------------------
# Readers and removal (I/O through the injected runner)
# ---------------------------------------------------------------------------


def _last_line(text: str | None) -> str:
    lines = (text or "").strip().splitlines()
    return lines[-1][:_DETAIL_MAX_CHARS] if lines else ""


def _invoke(run: Runner, args: list[str], what: str) -> subprocess.CompletedProcess[str]:
    try:
        return run(args)
    except OSError as exc:
        raise PruneError(f"{what}: cannot run {args[0]}: {exc.strerror or exc}") from exc


def read_releases(repo: str, run: Runner) -> list[tuple[str, bool]]:
    """``(tag, prerelease)`` for every GitHub release of *repo*."""
    proc = _invoke(
        run,
        [
            "gh",
            "api",
            "--paginate",
            f"repos/{repo}/releases",
            "--jq",
            '.[] | .tag_name + " " + (.prerelease | tostring)',
        ],
        "listing releases",
    )
    if proc.returncode != 0:
        raise PruneError(
            f"listing releases failed (rc {proc.returncode}): {_last_line(proc.stderr)}"
        )
    out: list[tuple[str, bool]] = []
    for raw in proc.stdout.splitlines():
        if not raw.strip():
            continue
        fields = raw.split(" ")
        if len(fields) != 2 or not fields[0] or fields[1] not in ("true", "false"):
            raise PruneError(f"unexpected release line {raw!r}")
        out.append((fields[0], fields[1] == "true"))
    return out


def read_pins(root: Path) -> set[str]:
    """Pinned version strings (quoted mise.toml tokens)."""
    mise_toml = root / "mise.toml"
    pins: set[str] = set()
    try:
        text = mise_toml.read_text(encoding="utf-8")
    except (OSError, ValueError) as exc:
        raise PruneError(f"pins: cannot read {mise_toml}: {exc}") from exc
    for m in _QUOTED_TOKEN_RE.finditer(text):
        pins.add(m.group(1) if m.group(1) is not None else m.group(2))
    return pins


def _remove_release(ci_repo: str, cand: Candidate, run: Runner) -> int:
    argv = ["gh", "release", "delete", cand.release_tag, "--repo", ci_repo, "--yes"]
    try:
        proc = run(argv)
        rc, err = proc.returncode, proc.stderr or ""
    except OSError as exc:
        rc, err = _SPAWN_FAILED_RC, str(exc.strerror or "")
    # Only gh's release-specific message means "already gone": a bare
    # "HTTP 404: Not Found" means the token cannot see the repository.
    if rc != 0 and "release not found" not in err.lower():
        _warn(f"{cand.release_tag}: gh release delete failed (rc {rc})")
        return 1
    return 0


def main(
    argv: Sequence[str] | None = None,
    *,
    run: Runner = _run,
    repo_root: Path | None = None,
    env: Mapping[str, str] | None = None,
) -> int:
    """CLI entry point."""
    env = os.environ if env is None else env
    root = Path.cwd() if repo_root is None else repo_root
    try:
        args = _build_parser().parse_args(argv)
    except SystemExit as exc:
        return exc.code if isinstance(exc.code, int) else 2
    text: str = args.line
    kind: str = args.kind
    keep: int = args.keep if args.keep is not None else DEFAULT_KEEP[kind]

    try:
        ci_repo = _validate_request(text, env)
        pinned = read_pins(root)
        select = rc_candidates if kind == "rc" else nightly_candidates
        candidates = select(read_releases(ci_repo, run))
    except UsageError as exc:
        _warn(str(exc))
        return 2
    except PruneError as exc:
        _warn(f"{text}: {exc}; nothing removed")
        return 1

    plan = plan_retention(candidates, pinned, keep)
    print(
        json.dumps(
            {
                "line": text,
                "kind": kind,
                "keep_count": keep,
                **plan.to_json(),
                "warnings": [],
            }
        )
    )
    if args.dry_run:
        return 0

    failures = sum(_remove_release(ci_repo, cand, run) for cand in plan.remove)
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
