#!/usr/bin/env python3
"""Decide whether a review of one head still covers a head that synced with its base.

A review approves the change a branch carries, not the commit id it sat on. When
the branch is later rebased onto, or merged with, a newer base, the reviewed
change is carried forward unchanged as long as the new head is exactly what git
produces mechanically by integrating the reviewed head with that base. Only what
differs from that mechanical integration was never reviewed: a hand conflict
resolution, or a commit added after the review.

The check recomputes the integration with ``git merge-tree --write-tree`` of the
new head's base (``merge-base(<head>, <base ref>)``) and the reviewed head, then
compares that tree with the new head's tree.

- ``clean`` (exit 0): the integration had no conflict AND the trees are
  identical. The review carries forward; the caller continues as if the sync
  never happened.
- ``review`` (exit 1): anything else. The review SURFACE is
  ``git diff <integration_tree> <head>`` -- the conflict resolutions and
  anything added after the review -- plus every file in ``conflicted_files``,
  even when its diff is empty (a binary conflict keeps one side's blob in the
  synthetic tree, so taking that side shows no diff but was still a choice).
  ``surface_files`` is that union. Never the whole change again.
- exit 2: refused (an unreadable revision, a git failure). The review does NOT
  carry forward and nothing is narrowed: the caller treats it as unreviewed.

The CLI prints exactly one JSON object line on every exit.
"""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
from dataclasses import asdict, dataclass, field
from pathlib import Path

EXIT_CLEAN = 0
EXIT_REVIEW = 1
EXIT_REFUSED = 2


class Refused(Exception):
    """The carry-forward decision cannot be made; nothing carries forward."""


@dataclass(frozen=True)
class Decision:
    verdict: str  # "clean" | "review"
    reviewed: str
    head: str
    base: str
    integration_tree: str
    head_tree: str
    conflicted_files: list[str] = field(default_factory=list)
    surface_files: list[str] = field(default_factory=list)

    @property
    def clean(self) -> bool:
        return self.verdict == "clean"


def _git(repo: Path, *args: str, ok: tuple[int, ...] = (0,)) -> subprocess.CompletedProcess[str]:
    proc = subprocess.run(  # noqa: S603
        ["git", "-C", str(repo), *args],  # noqa: S607
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode not in ok:
        raise Refused(f"git {args[0]} exited {proc.returncode}")
    return proc


def _commit(repo: Path, rev: str) -> str:
    if not rev or rev.startswith("-"):
        raise Refused(f"invalid revision {rev!r}")
    return _git(repo, "rev-parse", "--verify", "--quiet", f"{rev}^{{commit}}").stdout.strip()


def decide(
    repo: Path, reviewed: str, head: str = "HEAD", base_ref: str = "origin/main"
) -> Decision:
    """Compare ``head`` with the mechanical integration of ``reviewed`` onto head's base."""
    reviewed_sha = _commit(repo, reviewed)
    head_sha = _commit(repo, head)
    base_sha = _commit(repo, base_ref)
    base = _git(repo, "merge-base", head_sha, base_sha).stdout.strip()
    if not base:
        raise Refused("head shares no history with the base ref")
    # Exit 1 means the integration conflicted; the tree is still written, with
    # conflict markers in the conflicted files, and the resolution is its diff.
    merged = _git(
        repo,
        "merge-tree",
        "--write-tree",
        "--name-only",
        "--no-messages",
        "-z",
        base,
        reviewed_sha,
        ok=(0, 1),
    )
    fields = [f for f in merged.stdout.split("\0") if f]
    if not fields:
        raise Refused("merge-tree produced no tree")
    integration_tree = fields[0].strip()
    conflicted = sorted(set(fields[1:])) if merged.returncode == 1 else []
    head_tree = _git(repo, "rev-parse", f"{head_sha}^{{tree}}").stdout.strip()
    changed = _git(
        repo, "diff", "--name-only", "--no-renames", "-z", integration_tree, head_tree
    ).stdout.split("\0")
    surface = {p for p in changed if p} | set(conflicted)
    return Decision(
        verdict="clean" if merged.returncode == 0 and integration_tree == head_tree else "review",
        reviewed=reviewed_sha,
        head=head_sha,
        base=base,
        integration_tree=integration_tree,
        head_tree=head_tree,
        conflicted_files=conflicted,
        surface_files=sorted(surface),
    )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--repo", required=True)
    parser.add_argument("--reviewed", required=True, help="the head the review approved")
    parser.add_argument("--head", default="HEAD")
    parser.add_argument("--base-ref", default="origin/main")
    args = parser.parse_args(argv)
    try:
        decision = decide(Path(args.repo), args.reviewed, args.head, args.base_ref)
    except Refused as exc:
        print(json.dumps({"verdict": "refused", "reason": str(exc)}))
        return EXIT_REFUSED
    print(json.dumps(asdict(decision)))
    return EXIT_CLEAN if decision.clean else EXIT_REVIEW


if __name__ == "__main__":
    sys.exit(main())
