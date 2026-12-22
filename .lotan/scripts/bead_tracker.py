#!/usr/bin/env python3
"""Claim, release, close, and replicate workflow beads via `lotan tracker commit`."""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import tomllib
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Any

SERVER_MODE, EMBEDDED_MODE = "external", "embedded"
HALT_LABEL = "claim-replication-halted"
HUB_LEASE_ENV = "LOTAN_HUB_LEASE"
HUB_ACTOR = "lotan-hub"
COMMITTED_POLICY = Path(".agents") / "lotan.toml"
LEGACY_COMMITTED_POLICY = Path(".agents") / "scheduler.toml"
LOOPBACK_HOSTS = frozenset({"localhost", "127.0.0.1", "::1"})
RELEASE_STATUSES = ("open", "blocked", "in_progress")
WORKFLOWS = ("build", "deploy", "research")
POINTS = ("claim", "handoff", "interval")
SAFE_BEAD = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")

EXIT_OK, EXIT_UNREPLICATED, EXIT_PRIOR_HALT, EXIT_REFUSED = 0, 2, 3, 4

_FRONTMATTER_CAP = 8192
_BEAD_KEY = re.compile(r"^bead[ \t]*:[ \t]*(.*)$")
_DOUBLE_QUOTED = re.compile(r'^"((?:[^"\\]|\\.)*)"[ \t]*(?:#.*)?$')
_SINGLE_QUOTED = re.compile(r"^'((?:[^']|'')*)'[ \t]*(?:#.*)?$")
_INLINE_COMMENT = re.compile(r"[ \t]#.*$")

_OUTPUT_CAP, _SCRUB_WINDOW = 2000, 4000
_TRANSPORT_MARKERS = (
    "invalid connection|i/o timeout|connection reset|broken pipe|"
    "unexpected eof|circuit breaker|deadline exceeded|timeout"
).split("|")
_URL_USERINFO = re.compile(
    r"(?i)([a-z][a-z0-9+.\-]*://)(?:[^\s/@:]*:[^\s@]*@(?:[^\s/@]*@)*|[^\s/]*@)"
)


@dataclass(frozen=True)
class Result:
    argv: tuple[str, ...]
    returncode: int
    output: str
    stdout: str | None = None

    def describe(self) -> str:
        return f"$ {' '.join(self.argv)}\nexit {self.returncode}\n{_scrub(self.output)}"


class Refusal(Exception):
    def __init__(self, code: str, detail: str = "", exit_code: int = EXIT_REFUSED) -> None:
        super().__init__(code)
        self.code, self.detail, self.exit_code = code, _scrub(detail), exit_code


@dataclass
class Replication:
    replicated: bool
    attempts: list[str] = field(default_factory=list)
    failure: str = ""
    reason: str = ""


def _scrub(text: str) -> str:
    text = text.strip()
    if len(text) > _SCRUB_WINDOW:
        text = re.sub(r"^\S*", "", text[-_SCRUB_WINDOW:], count=1)
    return _URL_USERINFO.sub(r"\1[redacted]@", text).strip()[-_OUTPUT_CAP:]


def _run(argv: list[str], cwd: Path, env: dict[str, str] | None = None) -> Result:
    try:
        proc = subprocess.run(
            argv, cwd=cwd, env=env, capture_output=True, text=True, check=False
        )
    except OSError as exc:
        return Result(tuple(argv), 127, str(exc))
    out = proc.stdout or ""
    return Result(tuple(argv), proc.returncode, out + (proc.stderr or ""), out)


def _bd(repo: Path, *args: str, bead: str = "") -> Result:
    """Run `bd`; for a bead outside this pane's hub lease, drop the inherited hub actor."""
    env = None
    if bead and _foreign_lease(bead):
        env = {k: v for k, v in os.environ.items() if k != "BEADS_ACTOR"}
    return _run(["bd", *args], repo, env)


def _bead(value: str) -> str:
    if not SAFE_BEAD.fullmatch(value):
        raise Refusal("invalid-bead", value)
    return value


def _parse_json(text: str | None) -> Any:
    try:
        return json.loads(text or "")
    except json.JSONDecodeError:
        return None


def _show(repo: Path, bead: str) -> dict[str, Any]:
    shown = _bd(repo, "show", bead, "--json", bead=bead)
    if shown.returncode != 0:
        raise Refusal("bead-show-failed", shown.describe())
    records = _parse_json(shown.stdout if shown.stdout is not None else shown.output)
    if not isinstance(records, list) or not records or not isinstance(records[0], dict):
        raise Refusal("bead-show-unparseable", shown.output)
    return records[0]


def _foreign_lease(bead: str) -> bool:
    """True when this pane is hub-leased for a different bead than `bead`."""
    if not os.environ.get(HUB_LEASE_ENV, "").strip():
        return False
    run = os.environ.get("LOTAN_RUN", "").strip()
    return bool(run) and run != bead


def _hub_lease_actor(bead: str) -> str:
    """Return the hub lease actor when this pane is hub-leased for `bead`.

    A leased pane (LOTAN_HUB_LEASE set) may only act as the hub against the bead it
    leased (LOTAN_RUN == bead, or LOTAN_RUN unset), never another bead.
    """
    if not os.environ.get(HUB_LEASE_ENV, "").strip() or _foreign_lease(bead):
        return ""
    return os.environ.get("BEADS_ACTOR", "").strip() or HUB_ACTOR


def _actor(repo: Path, bead: str) -> str:
    """Resolve actor: hub lease -> `bd config get actor` -> $BEADS_ACTOR -> git user.name -> $USER.

    $BEADS_ACTOR is skipped for a bead outside this pane's hub lease: the lease exports it
    as the hub actor, which must not authorise writes to another bead.
    """
    if hub_actor := _hub_lease_actor(bead):
        return hub_actor
    cfg = _bd(repo, "config", "get", "actor", "--json", bead=bead)
    parsed = _parse_json(cfg.stdout) if cfg.returncode == 0 else None
    if (
        isinstance(parsed, dict)
        and isinstance(parsed.get("value"), str)
        and parsed["value"].strip()
    ):
        return parsed["value"].strip()
    if not _foreign_lease(bead) and (actor := os.environ.get("BEADS_ACTOR", "").strip()):
        return actor
    name = _run(["git", "config", "user.name"], repo)
    if name.returncode == 0 and (name.stdout or "").strip():
        return (name.stdout or "").strip()
    return os.environ.get("USER", "").strip()


def _verify_probe(repo: Path, rep: Replication) -> Replication:
    """When `lotan` is missing/too old, verify `bd dolt status` against `[tracker]`."""
    unavailable = rep.reason
    policy = COMMITTED_POLICY
    if not (repo / policy).exists() and (repo / LEGACY_COMMITTED_POLICY).exists():
        policy = LEGACY_COMMITTED_POLICY
    try:
        tbl = tomllib.loads((repo / policy).read_bytes().decode("utf-8")).get("tracker")
    except FileNotFoundError:
        rep.reason, rep.failure = "identity-missing", f"{unavailable}: no {policy}"
        return rep
    except (OSError, tomllib.TOMLDecodeError, UnicodeDecodeError) as exc:
        rep.reason, rep.failure = "identity-invalid", f"{unavailable}: {exc}"
        return rep
    if not isinstance(tbl, dict) or "shape" not in tbl:
        rep.reason, rep.failure = "identity-missing", f"{unavailable}: no [tracker] shape"
        return rep
    shape = tbl.get("shape")
    if shape not in ("local", "server"):
        rep.reason, rep.failure = "identity-invalid", f"{unavailable}: bad shape {shape!r}"
        return rep
    probe = _bd(repo, "dolt", "status", "--json")
    rep.attempts.append(probe.describe())
    parsed = _parse_json(probe.stdout) if probe.returncode == 0 else None
    mode = str(parsed.get("mode", "")) if isinstance(parsed, dict) else ""
    if mode == SERVER_MODE and shape == "server":
        host, port, db = tbl.get("server_host"), tbl.get("server_port"), tbl.get("server_database")
        phost, pport = parsed.get("host"), parsed.get("port")
        same_host = isinstance(phost, str) and (
            phost == host or (phost in LOOPBACK_HOSTS and host in LOOPBACK_HOSTS)
        )
        ok = (
            parsed.get("running") is True
            and same_host
            and type(pport) in (int, float)
            and pport == port
            and isinstance(db, str)
            and bool(db)
            and parsed.get("database") == db
        )
        rep.replicated = ok
        rep.reason, rep.failure = (unavailable, "") if ok else ("server-mismatch", probe.describe())
    elif mode == EMBEDDED_MODE and shape == "local":
        rep.replicated, rep.failure = True, ""
    elif mode in (SERVER_MODE, EMBEDDED_MODE):
        rep.reason = "shape-mismatch"
        rep.failure = f"{unavailable}: committed {shape} vs bd {mode}\n{probe.describe()}"
    else:
        rep.reason, rep.failure = "mode-probe-failed", probe.describe()
    return rep


def replicate(repo: Path, message: str, point: str, bead: str = "") -> Replication:
    rep = Replication(replicated=False)
    binary = ""
    for name in ("LOTAN_BIN", "TEVEL_SHACHAR_BIN"):
        override = os.environ.get(name, "")
        if override and os.path.isabs(override):
            binary = override
            break
    binary = binary or shutil.which("lotan") or shutil.which("shachar") or ""
    if not binary:
        rep.reason = "lotan-unavailable"
        return _verify_probe(repo, rep)
    argv = [
        binary,
        "tracker",
        "commit",
        "--repo",
        str(repo),
        "--point",
        point,
        "--message",
        message,
    ]
    if bead:
        argv += ["--bead", bead]
    ran = _run(argv, repo)
    rep.attempts.append(ran.describe())
    parsed = _parse_json(ran.stdout)
    if not isinstance(parsed, dict) or not isinstance(parsed.get("durable"), bool):
        rep.reason = "lotan-too-old"
        return _verify_probe(repo, rep)
    rep.replicated = parsed["durable"]
    rep.reason = str(parsed.get("reason", ""))
    if isinstance(extra := parsed.get("attempts"), list):
        rep.attempts += [str(a) for a in extra]
    rep.failure = "" if rep.replicated else ran.describe()
    return rep


def _write_or_reread(
    repo: Path,
    argv: list[str],
    bead: str,
    expect_status: str,
    refusal: str,
    expect_assignee: str | None = None,
    *,
    reread: bool = True,
) -> dict[str, Any]:
    done = _bd(repo, *argv, bead=bead)
    if done.returncode == 0:
        return {}
    if reread and any(m in done.output.lower() for m in _TRANSPORT_MARKERS):
        shown = _bd(repo, "show", bead, "--json", bead=bead)
        recs = _parse_json(shown.stdout) if shown.returncode == 0 else None
        if (
            isinstance(recs, list)
            and recs
            and isinstance(recs[0], dict)
            and recs[0].get("status") == expect_status
            and (expect_assignee is None or recs[0].get("assignee") == expect_assignee)
        ):
            return {"reread": "committed-despite-error"}
    raise Refusal(refusal, done.describe())


def _record_halt(repo: Path, bead: str, rep: Replication) -> dict[str, Any]:
    label = _bd(repo, "update", bead, "--add-label", HALT_LABEL, bead=bead)
    report = (
        f"claim-replication halted ({rep.reason}): claim on {bead} did not replicate.\n\n"
        f"{rep.failure or 'no command output was captured'}\n"
    )
    with tempfile.TemporaryDirectory(prefix="bead-tracker-") as scratch:
        path = Path(scratch) / "comment.md"
        path.write_text(report)
        comment = _bd(repo, "comment", bead, "--file", str(path), bead=bead)
    ok = label.returncode == comment.returncode == 0
    return {
        "label_recorded": label.returncode == 0,
        "comment_recorded": comment.returncode == 0,
        "halt_record_detail": "" if ok else f"{label.describe()}\n{comment.describe()}",
    }


def _label_terminals(repo: Path, workflow: str, bead: str) -> dict[str, str]:
    title, out = f"{workflow}: {bead}", {}
    if pane := os.environ.get("HERDR_PANE_ID", "").strip():
        herdr = os.environ.get("HERDR_BIN_PATH", "").strip() or "herdr"
        res = _run([herdr, "pane", "rename", pane, title], repo)
        out["pane_label"] = title if res.returncode == 0 else "failed"
    if term := os.environ.get("HC_TERMINAL_ID", "").strip():
        res = _run(["hc", "label", term, f"task={title}"], repo)
        out["hc_label"] = title if res.returncode == 0 else "failed"
    return out


def _add_note(repo: Path, bead: str, note_file: Path) -> None:
    try:
        text = note_file.read_text()
    except OSError as exc:
        raise Refusal("note-unreadable", str(exc)) from exc
    if not text.strip():
        raise Refusal("note-empty", str(note_file))
    noted = _bd(repo, "comment", bead, "--file", str(note_file), bead=bead)
    if noted.returncode != 0:
        raise Refusal("note-failed", noted.describe())


def claim(repo: Path, bead: str, workflow: str | None = None) -> tuple[int, dict[str, Any]]:
    bead = _bead(bead)
    if workflow is not None and workflow not in WORKFLOWS:
        raise Refusal("invalid-workflow", workflow)
    before = _show(repo, bead)
    if HALT_LABEL in list(before.get("labels") or []):
        raise Refusal("prior-replication-halt", f"{bead} carries {HALT_LABEL}", EXIT_PRIOR_HALT)
    actor = _actor(repo, bead)
    held_other = before.get("status") == "in_progress" and before.get("assignee") not in {
        None,
        "",
        actor,
    }
    claim_argv = ["update", bead, "--claim", *([f"--actor={actor}"] if actor else [])]
    reread = _write_or_reread(
        repo,
        claim_argv,
        bead,
        "in_progress",
        "claim-refused",
        expect_assignee=actor,
        reread=bool(actor) and not held_other,
    )
    labels = _label_terminals(repo, workflow, bead) if workflow else {}
    rep = replicate(repo, f"claim {bead}", "claim", bead)
    result: dict[str, Any] = {"action": "claim", "bead": bead, **asdict(rep), **reread, **labels}
    if rep.replicated:
        return EXIT_OK, result
    result.update(_record_halt(repo, bead, rep))
    return EXIT_UNREPLICATED, result


def release(repo: Path, bead: str, status: str, note_file: Path) -> tuple[int, dict[str, Any]]:
    bead = _bead(bead)
    if status not in RELEASE_STATUSES:
        raise Refusal("invalid-status", status)
    _add_note(repo, bead, note_file)
    reread: dict[str, Any] = {}
    if status != "in_progress":
        args = ["update", bead, "--status", status, "--assignee", ""]
        if hub_actor := _hub_lease_actor(bead):
            args.append(f"--actor={hub_actor}")
        reread = _write_or_reread(repo, args, bead, status, "status-failed")
    rep = replicate(repo, f"release {bead} ({status})", "handoff", bead)
    res = {"action": "release", "bead": bead, "status": status, **asdict(rep), **reread}
    return (EXIT_OK if rep.replicated else EXIT_UNREPLICATED), res


def close(repo: Path, bead: str, reason: str, note_file: Path | None = None) -> tuple[int, dict]:
    bead = _bead(bead)
    if note_file is not None:
        _add_note(repo, bead, note_file)
    args = ["close", bead]
    if hub_actor := _hub_lease_actor(bead):
        args.append(f"--actor={hub_actor}")
    if reason:
        args += ["--reason", reason]
    reread = _write_or_reread(repo, args, bead, "closed", "close-failed")
    rep = replicate(repo, f"close {bead}", "handoff", bead)
    result = {"action": "close", "bead": bead, **asdict(rep), **reread}
    try:  # best-effort: handoff cleanup must never change close's outcome
        removed, errors = _cleanup_bead_handoffs(bead)
    except Exception as exc:
        removed, errors = [], [f"handoff cleanup failed: {exc}"]
    if removed:
        result["handoffs_removed"] = removed
    if errors:
        result["handoff_cleanup_errors"] = [_scrub(e) for e in errors]
    return (EXIT_OK if rep.replicated else EXIT_UNREPLICATED), result


def _read_frontmatter_bead(path: str) -> str | None:
    """Return the top-level `bead:` scalar of a `---` YAML frontmatter block, else None."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except OSError:  # includes ELOOP when a symlink was swapped in
        return None
    try:
        chunks: list[bytes] = []
        remaining = _FRONTMATTER_CAP
        while remaining > 0:
            chunk = os.read(fd, remaining)
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
    except OSError:
        return None
    finally:
        os.close(fd)
    data = b"".join(chunks)
    lines = data.decode("utf-8", errors="replace").split("\n")
    if len(data) >= _FRONTMATTER_CAP:
        lines.pop()  # the read hit the cap: the last line may be cut off mid-way
    if not lines or lines[0].rstrip("\r \t") != "---":
        return None
    found: str | None = None
    for raw in lines[1:]:
        line = raw.rstrip("\r \t")
        if line in ("---", "..."):
            return found  # only a closed frontmatter block is trusted
        if found is not None or not (match := _BEAD_KEY.match(line)):
            continue
        value = match.group(1).strip()
        if quoted := _DOUBLE_QUOTED.match(value):
            found = re.sub(r"\\(.)", r"\1", quoted.group(1))
        elif quoted := _SINGLE_QUOTED.match(value):
            found = quoted.group(1).replace("''", "'")
        else:
            found = _INLINE_COMMENT.sub("", value).strip()
    return None  # unterminated (or cut off by the read cap): never trust


def _cleanup_handoffs_dir(
    directory: str, root_real: Path, bead: str, removed: list[str], errors: list[str]
) -> None:
    try:
        with os.scandir(directory) as it:
            entries = sorted(it, key=lambda e: e.name)
    except OSError as exc:
        errors.append(f"scan {directory}: {exc}")
        return
    for entry in entries:
        if not entry.name.endswith(".md"):
            continue
        try:
            if entry.is_symlink():
                errors.append(f"refused symlink {entry.path}")
                continue
            if not entry.is_file(follow_symlinks=False):
                continue
            if not Path(os.path.realpath(entry.path)).is_relative_to(root_real):
                errors.append(f"refused path outside handoffs root {entry.path}")
                continue
            if _read_frontmatter_bead(entry.path) != bead:
                continue
            try:
                os.unlink(entry.path)
            except FileNotFoundError:
                continue
            removed.append(entry.path)
        except OSError as exc:
            errors.append(f"{entry.path}: {exc}")


def _cleanup_bead_handoffs(bead: str) -> tuple[list[str], list[str]]:
    """Delete session handoffs whose frontmatter `bead:` equals `bead` (never follows symlinks)."""
    removed: list[str] = []
    errors: list[str] = []
    lotan_dir = Path.home() / ".lotan"
    root = lotan_dir / "handoffs"
    try:
        root_stat = root.lstat()
    except FileNotFoundError:
        return removed, errors
    except OSError as exc:
        return removed, [f"{root}: {exc}"]
    if lotan_dir.is_symlink() or stat.S_ISLNK(root_stat.st_mode) or not stat.S_ISDIR(root_stat.st_mode):
        return removed, [f"refused handoffs root {root}: symlink or not a directory"]
    root_real = Path(os.path.realpath(root))
    try:
        with os.scandir(root) as it:
            projects = sorted(it, key=lambda e: e.name)
    except OSError as exc:
        return removed, [f"scan {root}: {exc}"]
    for project in projects:
        try:
            if project.is_symlink():
                errors.append(f"refused symlink {project.path}")
                continue
            if not project.is_dir(follow_symlinks=False):
                continue
        except OSError as exc:
            errors.append(f"{project.path}: {exc}")
            continue
        _cleanup_handoffs_dir(project.path, root_real, bead, removed, errors)
        archive = os.path.join(project.path, "archive")
        try:
            archive_mode = os.lstat(archive).st_mode
        except FileNotFoundError:
            continue
        except OSError as exc:
            errors.append(f"{archive}: {exc}")
            continue
        if stat.S_ISLNK(archive_mode):
            errors.append(f"refused symlink {archive}")
        elif stat.S_ISDIR(archive_mode):
            _cleanup_handoffs_dir(archive, root_real, bead, removed, errors)
    return removed, errors


def sync(repo: Path, message: str, point: str = "handoff", bead: str = "") -> tuple[int, dict]:
    rep = replicate(repo, message, point, _bead(bead) if bead else "")
    return (EXIT_OK if rep.replicated else EXIT_UNREPLICATED), {"action": "sync", **asdict(rep)}


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", type=Path, default=Path.cwd())
    sub = parser.add_subparsers(dest="command", required=True)
    for name in ("claim", "release", "close"):
        p = sub.add_parser(name)
        p.add_argument("--bead", required=True)
        if name == "claim":
            p.add_argument("--workflow", choices=WORKFLOWS)
        elif name == "release":
            p.add_argument("--status", required=True, choices=RELEASE_STATUSES)
            p.add_argument("--note-file", required=True, type=Path)
        else:
            p.add_argument("--reason", default="")
            p.add_argument("--note-file", type=Path)
    ps = sub.add_parser("sync")
    ps.add_argument("--message", default="sync")
    ps.add_argument("--point", choices=POINTS, default="handoff")
    ps.add_argument("--bead", default="")
    args = parser.parse_args(argv)
    repo = args.repo.resolve()
    try:
        dispatch = {
            "claim": lambda: claim(repo, args.bead, args.workflow),
            "release": lambda: release(repo, args.bead, args.status, args.note_file),
            "close": lambda: close(repo, args.bead, args.reason, args.note_file),
            "sync": lambda: sync(repo, args.message, args.point, args.bead),
        }
        code, result = dispatch[args.command]()
    except Refusal as refusal:
        print(json.dumps({"refused": refusal.code, "detail": refusal.detail}, indent=2))
        return refusal.exit_code
    print(json.dumps(result, indent=2))
    return code


if __name__ == "__main__":
    sys.exit(main())
