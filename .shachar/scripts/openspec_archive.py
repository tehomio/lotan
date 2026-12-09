#!/usr/bin/env python3
"""Archive an OpenSpec change: sync its specs, move to archive, and commit.

Subcommand:
  archive --repo <dir> --change <name> [--date YYYY-MM-DD] [--epic <id>]
          [--force] [--no-commit]
"""

from __future__ import annotations

import argparse
import json
import re
import shutil
import subprocess
import sys
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

SAFE_CHANGE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
SAFE_BEAD = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
CLOSED_STATUSES = frozenset({"closed", "tombstone", "retired"})


class _ArchiveError(Exception):
    def __init__(self, reason: str, detail: str = "", extra: dict[str, Any] | None = None) -> None:
        super().__init__(reason)
        self.reason = reason
        self.detail = detail
        self.extra = extra or {}


def _run(argv: list[str], cwd: Path) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            argv, cwd=cwd, check=False, capture_output=True, text=True, errors="replace", timeout=60
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise _ArchiveError("command-failed", str(exc)) from exc


def _validate_date(value: str | None) -> str:
    if value is None:
        return datetime.now(UTC).strftime("%Y-%m-%d")
    try:
        parsed = datetime.strptime(value, "%Y-%m-%d")
    except ValueError as exc:
        raise _ArchiveError("invalid-date", f"expected YYYY-MM-DD, got {value!r}") from exc
    return parsed.strftime("%Y-%m-%d")


def _check_epic_children(repo: Path, epic: str) -> None:
    if not SAFE_BEAD.fullmatch(epic):
        raise _ArchiveError("invalid-epic", epic)
    proc = _run(["bd", "list", "--parent", epic, "--limit", "0", "--json"], repo)
    if proc.returncode != 0:
        raise _ArchiveError("epic-check-failed", proc.stderr.strip() or proc.stdout.strip())
    try:
        records = json.loads(proc.stdout or "[]")
    except json.JSONDecodeError as exc:
        raise _ArchiveError("epic-check-failed", f"invalid JSON from bd: {exc}") from exc
    if records is None:
        records = []
    if not isinstance(records, list):
        raise _ArchiveError("epic-check-failed", "expected list from bd list --json")

    open_children: list[str] = []
    for item in records:
        if not isinstance(item, dict):
            continue
        status = str(item.get("status", "")).lower()
        labels = {str(lbl).lower() for lbl in (item.get("labels") or [])}
        if status in CLOSED_STATUSES or "retired" in labels:
            continue
        child_id = str(item.get("id", "unknown"))
        open_children.append(child_id)
    if open_children:
        raise _ArchiveError(
            "open-children",
            f"epic {epic} still has open child beads: {', '.join(open_children)}",
            {"open_children": open_children},
        )


DELTA_HEADING = re.compile(r"^##\s+(?:ADDED|MODIFIED|REMOVED|RENAMED)\s+Requirements\b", re.M)


def _sync_specs(repo: Path, change_dir: Path, *, skip_spec_sync: bool = False) -> list[str]:
    specs_src = change_dir / "specs"
    if skip_spec_sync or not specs_src.is_dir():
        return []
    specs_dst = repo / "openspec" / "specs"
    pending: list[tuple[Path, Path, Path]] = []
    for src in sorted(specs_src.rglob("*")):
        if not src.is_file() or src.is_symlink():
            continue
        rel = src.relative_to(specs_src)
        dst = specs_dst / rel
        text = src.read_text(encoding="utf-8", errors="replace")
        if dst.exists() or DELTA_HEADING.search(text):
            raise _ArchiveError(
                "delta-spec-unsynced",
                f"{rel.as_posix()} requires merging into openspec/specs/ first; "
                "sync specs (e.g. openspec-sync-specs) then re-run with --skip-spec-sync",
            )
        pending.append((src, dst, rel))
    synced: list[str] = []
    for src, dst, rel in pending:
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dst)
        synced.append((Path("openspec") / "specs" / rel).as_posix())
    return synced


def archive(
    repo: Path,
    change: str,
    *,
    date: str | None = None,
    epic: str | None = None,
    force: bool = False,
    no_commit: bool = False,
    skip_spec_sync: bool = False,
) -> dict[str, Any]:
    if not SAFE_CHANGE.fullmatch(change) or change == "archive":
        raise _ArchiveError("invalid-change", change)
    archive_date = _validate_date(date)
    repo = repo.resolve()

    change_rel = Path("openspec") / "changes" / change
    change_dir = repo / change_rel
    if not change_dir.is_dir() or change_dir.is_symlink():
        raise _ArchiveError("change-missing", f"{change_rel.as_posix()} does not exist")

    archive_rel = Path("openspec") / "changes" / "archive" / f"{archive_date}-{change}"
    archive_dir = repo / archive_rel
    if archive_dir.exists():
        raise _ArchiveError("archive-exists", f"{archive_rel.as_posix()} already exists")

    if epic and not force:
        _check_epic_children(repo, epic)

    tracked = bool(_run(["git", "ls-files", "--", change_rel.as_posix()], repo).stdout.strip())
    synced = _sync_specs(repo, change_dir, skip_spec_sync=skip_spec_sync)
    archive_dir.parent.mkdir(parents=True, exist_ok=True)
    shutil.move(str(change_dir), str(archive_dir))

    commit_sha = ""
    if not no_commit:
        stage_paths = [
            *([change_rel.as_posix()] if tracked else []),
            archive_rel.as_posix(),
            *synced,
        ]
        add = _run(["git", "add", "-A", "--", *stage_paths], repo)
        if add.returncode != 0:
            raise _ArchiveError("git-add-failed", add.stderr.strip() or add.stdout.strip())
        msg = f"docs(openspec): archive {change}"
        commit = _run(["git", "commit", "-m", msg, "--", *stage_paths], repo)
        if commit.returncode != 0:
            raise _ArchiveError("git-commit-failed", commit.stderr.strip() or commit.stdout.strip())
        rev = _run(["git", "rev-parse", "--verify", "HEAD^{commit}"], repo)
        if rev.returncode == 0:
            commit_sha = rev.stdout.strip()

    return {
        "status": "archived",
        "change": change,
        "archive_path": archive_rel.as_posix(),
        "synced_specs": synced,
        "committed": not no_commit,
        "commit": commit_sha,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    p = sub.add_parser("archive", help="sync specs, move change to archive, and commit")
    p.add_argument("--repo", type=Path, default=Path.cwd())
    p.add_argument("--change", required=True)
    p.add_argument(
        "--date", default=None, help="archive date prefix (YYYY-MM-DD, default UTC today)"
    )
    p.add_argument("--epic", default=None, help="optional epic bead id to check for open children")
    p.add_argument("--force", action="store_true", help="bypass open child bead check")
    p.add_argument("--no-commit", action="store_true", help="skip git add/commit")
    p.add_argument(
        "--skip-spec-sync",
        action="store_true",
        help="skip copying change specs (use after merging delta specs manually)",
    )

    args = parser.parse_args(argv)
    try:
        result = archive(
            args.repo,
            args.change,
            date=args.date,
            epic=args.epic,
            force=args.force,
            no_commit=args.no_commit,
            skip_spec_sync=args.skip_spec_sync,
        )
    except _ArchiveError as err:
        payload: dict[str, Any] = {"status": "refused", "reason": err.reason, "detail": err.detail}
        payload.update(err.extra)
        print(json.dumps(payload))
        return 1
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
