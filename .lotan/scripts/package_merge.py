#!/usr/bin/env python3
"""Merge one package branch into its run branch in the linked run worktree only.

Subcommands (`ahead`, `merge`, `cleanup`) print one JSON line.
Exit codes: 0 ok, 1 package refused, 2 usage, 3 merge conflict, 8 run target refused.
"""

from __future__ import annotations

import argparse
import json
import subprocess
from pathlib import Path

EXIT_OK, EXIT_PACKAGE, EXIT_USAGE, EXIT_CONFLICT, EXIT_TARGET = 0, 1, 2, 3, 8
_MARKERS = ("MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD")


class _Stop(Exception):
    def __init__(self, status: str, code: int) -> None:
        super().__init__(status)
        self.status, self.code = status, code


def _run(repo: Path, *args: str, timeout: int = 60) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["git", "-C", str(repo), *args],
        check=False,
        capture_output=True,
        text=True,
        errors="replace",
        timeout=timeout,
    )


def _out(repo: Path, *args: str) -> str:
    proc = _run(repo, *args)
    if proc.returncode != 0:
        raise _Stop("unverified", EXIT_TARGET)
    return proc.stdout.strip()


def _same(a: str | Path, b: str | Path) -> bool:
    return Path(a).resolve() == Path(b).resolve()


def _worktrees(repo: Path) -> list[dict[str, str]]:
    entries: list[dict[str, str]] = []
    for line in _out(repo, "worktree", "list", "--porcelain").splitlines():
        if line.startswith("worktree "):
            entries.append({"path": line[len("worktree ") :]})
        elif entries and line:
            key, _, value = line.partition(" ")
            entries[-1][key] = value
    return entries


def _resolve_run(repo: Path, run_branch: str, result: dict[str, object]) -> Path:
    if run_branch in ("main", "master"):
        raise _Stop("main-branch", EXIT_TARGET)
    entries = _worktrees(repo)
    ref = f"refs/heads/{run_branch}"
    hit = next((e for e in entries if e.get("branch") == ref), None)
    if hit is None:
        raise _Stop("no-run-worktree", EXIT_TARGET)
    path = Path(hit["path"])
    result["run_worktree"] = str(path)
    if entries and _same(entries[0]["path"], path):
        raise _Stop("primary-checkout", EXIT_TARGET)
    if "prunable" in hit or not path.is_dir():
        raise _Stop("no-run-worktree", EXIT_TARGET)
    lines = _out(path, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
    parts = lines.splitlines()
    if len(parts) != 2:
        raise _Stop("unverified", EXIT_TARGET)
    if _same(parts[0], parts[1]):
        raise _Stop("primary-checkout", EXIT_TARGET)
    head = _run(path, "symbolic-ref", "--quiet", "HEAD")
    if head.returncode != 0 or head.stdout.strip() != ref:
        raise _Stop("run-branch-not-checked-out", EXIT_TARGET)
    return path


def _ref_exists(wt: Path, ref: str) -> bool:
    return _run(wt, "rev-parse", "--verify", "--quiet", f"{ref}^{{commit}}").returncode == 0


def _package_worktree(entries: list[dict[str, str]], pkg_wt: Path) -> dict[str, str] | None:
    return next((e for e in entries if _same(e["path"], pkg_wt)), None)


def _check_package(run_wt: Path, pkg_ref: str, pkg_wt: Path) -> None:
    if not _ref_exists(run_wt, pkg_ref):
        raise _Stop("package-branch-missing", EXIT_PACKAGE)
    entry = _package_worktree(_worktrees(run_wt), pkg_wt)
    if entry is None or entry.get("branch") != pkg_ref or not pkg_wt.is_dir():
        raise _Stop("package-worktree-mismatch", EXIT_PACKAGE)
    status = _run(pkg_wt, "status", "--porcelain")
    if status.returncode != 0:
        raise _Stop("unverified", EXIT_TARGET)
    if status.stdout.strip():
        raise _Stop("uncommitted-work", EXIT_PACKAGE)


def _already_merged(run_wt: Path, run_ref: str, pkg_ref: str) -> bool:
    tip = _out(run_wt, "rev-parse", "--verify", f"{pkg_ref}^{{commit}}")
    merges = _out(run_wt, "rev-list", "--first-parent", "--merges", "--parents", run_ref)
    return any(line.split()[2:3] == [tip] for line in merges.splitlines())


def _ahead(run_wt: Path, run_ref: str, pkg_ref: str, result: dict[str, object]) -> int:
    count = _out(run_wt, "rev-list", "--count", f"{run_ref}..{pkg_ref}")
    if not count.isdigit():
        raise _Stop("unverified", EXIT_TARGET)
    result["ahead"] = int(count)
    return int(count)


def _marker_present(wt: Path, marker: str) -> bool:
    return Path(_out(wt, "rev-parse", "--path-format=absolute", "--git-path", marker)).exists()


def _merge(run_wt: Path, run_ref: str, pkg_ref: str, result: dict[str, object]) -> int:
    if _already_merged(run_wt, run_ref, pkg_ref):
        result["status"] = "already-merged"
        return EXIT_OK
    if _ahead(run_wt, run_ref, pkg_ref, result) <= 0:
        raise _Stop("no-op-merge", EXIT_PACKAGE)
    if any(_marker_present(run_wt, m) for m in _MARKERS):
        raise _Stop("operation-in-progress", EXIT_TARGET)
    if _out(run_wt, "status", "--porcelain", "--untracked-files=no"):
        raise _Stop("run-worktree-dirty", EXIT_TARGET)
    before = _out(run_wt, "rev-parse", "--verify", "HEAD^{commit}")
    branch = pkg_ref.removeprefix("refs/heads/")
    merged = _run(
        run_wt,
        "-c",
        "merge.autoStash=false",
        "merge",
        "--no-ff",
        "--no-edit",
        "--no-autostash",
        branch,
        timeout=300,
    )
    if merged.returncode != 0:
        if _marker_present(run_wt, "MERGE_HEAD"):
            raise _Stop("conflict", EXIT_CONFLICT)
        raise _Stop("merge-failed", EXIT_TARGET)
    after = _out(run_wt, "rev-parse", "--verify", "HEAD^{commit}")
    if (
        after == before
        or _run(run_wt, "merge-base", "--is-ancestor", pkg_ref, "HEAD").returncode != 0
    ):
        raise _Stop("unverified", EXIT_TARGET)
    result.update(status="merged", head=after)
    return EXIT_OK


def _cleanup(run_wt: Path, run_ref: str, pkg_ref: str, pkg_wt: Path) -> None:
    if not _ref_exists(run_wt, pkg_ref):
        raise _Stop("package-branch-missing", EXIT_PACKAGE)
    if _run(run_wt, "merge-base", "--is-ancestor", pkg_ref, run_ref).returncode != 0:
        raise _Stop("not-merged", EXIT_PACKAGE)
    entry = _package_worktree(_worktrees(run_wt), pkg_wt)
    if entry is not None:
        if entry.get("branch") != pkg_ref:
            raise _Stop("package-worktree-mismatch", EXIT_PACKAGE)
        if _run(run_wt, "worktree", "remove", str(pkg_wt)).returncode != 0:
            raise _Stop("worktree-remove-failed", EXIT_PACKAGE)
    elif pkg_wt.exists():
        raise _Stop("package-worktree-mismatch", EXIT_PACKAGE)
    if _run(run_wt, "branch", "-D", pkg_ref.removeprefix("refs/heads/")).returncode != 0:
        raise _Stop("branch-delete-failed", EXIT_PACKAGE)


def package_merge(
    action: str, repo: Path, run_branch: str, pkg_id: str, pkg_worktree: Path
) -> tuple[int, dict[str, object]]:
    pkg_branch = f"{run_branch}--{pkg_id}"
    result: dict[str, object] = {
        "action": action,
        "status": "unverified",
        "run_branch": run_branch,
        "package_branch": pkg_branch,
        "run_worktree": "",
    }
    run_ref, pkg_ref = f"refs/heads/{run_branch}", f"refs/heads/{pkg_branch}"
    try:
        run_wt = _resolve_run(repo, run_branch, result)
        if action == "cleanup":
            _cleanup(run_wt, run_ref, pkg_ref, pkg_worktree)
            result["status"] = "removed"
            return EXIT_OK, result
        _check_package(run_wt, pkg_ref, pkg_worktree)
        if action == "merge":
            return _merge(run_wt, run_ref, pkg_ref, result), result
        if _ahead(run_wt, run_ref, pkg_ref, result) > 0:
            result["status"] = "ahead"
        elif _already_merged(run_wt, run_ref, pkg_ref):
            result["status"] = "already-merged"
        else:
            raise _Stop("no-op-merge", EXIT_PACKAGE)
        return EXIT_OK, result
    except _Stop as stop:
        result["status"] = stop.status
        return stop.code, result
    except (OSError, subprocess.SubprocessError):
        result["status"] = "unverified"
        return EXIT_TARGET, result


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("ahead", "merge", "cleanup"))
    parser.add_argument("--run-branch", required=True)
    parser.add_argument("--pkg-id", required=True)
    parser.add_argument("--pkg-worktree", type=Path, required=True)
    parser.add_argument("--repo", type=Path, default=Path.cwd())
    args = parser.parse_args(argv)
    if not args.pkg_worktree.is_absolute():
        parser.error("--pkg-worktree must be an absolute path")
    code, result = package_merge(
        args.action, args.repo, args.run_branch, args.pkg_id, args.pkg_worktree
    )
    print(json.dumps(result))
    return code


if __name__ == "__main__":
    raise SystemExit(main())
