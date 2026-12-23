#!/usr/bin/env python3
"""Run a QA probe command in an isolated, scrubbed scratch environment.

Usage:
    python3 .lotan/scripts/qa_probe.py [--cwd DIR] [--scratch-dir DIR] [--keep] [--] <command> [args...]

Isolation enforced for every probe:
- Strips every inherited LOTAN_*, BEADS_*, DOLT_*, SHACHAR_*, TEVEL_SCHEDULER_*,
  HERDR_*, HC_*, ZELLIJ*, and TMUX* environment variable so the probe cannot
  reach the parent run, its hub lease, its journal, the live beads/dolt
  tracker, or the host multiplexer.
- Allocates a fresh scratch root under ${TMPDIR:-/tmp}/lotan-qa-XXXXXX (removed
  on exit unless --keep or --scratch-dir is given) with dedicated HOME,
  XDG_*_HOME, XDG_RUNTIME_DIR, TMPDIR, GOCACHE, GOBIN, and LOTAN_STATE_DIR
  subdirectories, plus GOTELEMETRY=off, so a probe cannot touch the host's
  ~/.lotan state, shadow host binaries, or wipe the shared Go build cache.
- Exports LOTAN_QA_PROBE=1 so mutating `lotan` subcommands refuse fail-closed
  even if the probe passes explicit --state-dir or --run flags.
- Exports QA_SCRATCH=<scratch-root> for ephemeral probe fixtures.
"""

from __future__ import annotations

import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile

STRIP_PREFIXES = (
    "LOTAN_",
    "BEADS_",
    "DOLT_",
    "SHACHAR_",
    "TEVEL_SCHEDULER_",
    "HERDR_",
    "HC_",
    "ZELLIJ",
    "TMUX",
)


def usage(stream) -> None:
    print(
        "usage: python3 .lotan/scripts/qa_probe.py [--cwd DIR] [--scratch-dir DIR] [--keep] [--] <command> [args...]",
        file=stream,
    )


def parse_args(argv: list[str]) -> tuple[str | None, str | None, bool, list[str], int | None]:
    cwd: str | None = None
    scratch_dir: str | None = None
    keep = False
    i = 0
    while i < len(argv):
        arg = argv[i]
        if arg == "--":
            i += 1
            break
        if arg in ("-h", "--help"):
            usage(sys.stdout)
            return None, None, False, [], 0
        if arg == "--keep":
            keep = True
            i += 1
            continue
        if arg == "--cwd":
            if i + 1 >= len(argv):
                print("qa_probe: --cwd requires a directory argument", file=sys.stderr)
                return None, None, False, [], 2
            cwd = argv[i + 1]
            i += 2
            continue
        if arg.startswith("--cwd="):
            cwd = arg.split("=", 1)[1]
            i += 1
            continue
        if arg == "--scratch-dir":
            if i + 1 >= len(argv):
                print("qa_probe: --scratch-dir requires a directory argument", file=sys.stderr)
                return None, None, False, [], 2
            scratch_dir = argv[i + 1]
            i += 2
            continue
        if arg.startswith("--scratch-dir="):
            scratch_dir = arg.split("=", 1)[1]
            i += 1
            continue
        if arg.startswith("-"):
            print(f"qa_probe: unknown option: {arg}", file=sys.stderr)
            usage(sys.stderr)
            return None, None, False, [], 2
        break

    cmd = argv[i:]
    if not cmd:
        print("qa_probe: a probe command is required", file=sys.stderr)
        usage(sys.stderr)
        return None, None, False, [], 2
    return cwd, scratch_dir, keep, cmd, None


def build_probe_env(base_env: dict[str, str], scratch_root: Path) -> dict[str, str]:
    home = scratch_root / "home"
    xdg_config = home / ".config"
    xdg_data = home / ".local" / "share"
    xdg_state = home / ".local" / "state"
    xdg_cache = home / ".cache"
    xdg_runtime = scratch_root / "run"
    state_dir = scratch_root / "state"
    gocache = scratch_root / "gocache"
    gobin = scratch_root / "bin"
    tmp_dir = scratch_root / "tmp"

    for directory in (
        home,
        xdg_config,
        xdg_data,
        xdg_state,
        xdg_cache,
        xdg_runtime,
        state_dir,
        gocache,
        gobin,
        tmp_dir,
    ):
        directory.mkdir(parents=True, exist_ok=True, mode=0o700)

    env = {
        key: value
        for key, value in base_env.items()
        if not key.startswith(STRIP_PREFIXES)
    }

    # Preserve access to the host's shared (writable) Go module cache when
    # GOMODCACHE and GOPATH were unset, so changing HOME does not force offline
    # probes to re-download modules while GOCACHE and GOBIN stay isolated in
    # scratch.
    if "GOMODCACHE" not in env and "GOPATH" not in env:
        orig_home = base_env.get("HOME")
        if orig_home:
            default_modcache = Path(orig_home) / "go" / "pkg" / "mod"
            if default_modcache.is_dir():
                env["GOMODCACHE"] = str(default_modcache)

    env["HOME"] = str(home)
    env["XDG_CONFIG_HOME"] = str(xdg_config)
    env["XDG_DATA_HOME"] = str(xdg_data)
    env["XDG_STATE_HOME"] = str(xdg_state)
    env["XDG_CACHE_HOME"] = str(xdg_cache)
    env["XDG_RUNTIME_DIR"] = str(xdg_runtime)
    env["TMPDIR"] = str(tmp_dir)
    env["GOCACHE"] = str(gocache)
    env["GOBIN"] = str(gobin)
    env["GOTELEMETRY"] = "off"
    env["LOTAN_STATE_DIR"] = str(state_dir)
    env["LOTAN_QA_PROBE"] = "1"
    env["QA_SCRATCH"] = str(scratch_root)
    return env


class _Terminated(BaseException):
    def __init__(self, signum: int) -> None:
        super().__init__(signum)
        self.signum = signum


def _terminate_group(proc: subprocess.Popen[bytes]) -> None:
    if proc.poll() is not None:
        return
    try:
        os.killpg(proc.pid, signal.SIGTERM)
    except ProcessLookupError:
        return
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            return
        proc.wait()


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    cwd, scratch_dir, keep, cmd, early_exit = parse_args(args)
    if early_exit is not None:
        return early_exit

    created_scratch = False
    if scratch_dir is not None:
        scratch_root = Path(scratch_dir).resolve()
        scratch_root.mkdir(parents=True, exist_ok=True, mode=0o700)
    else:
        scratch_root = Path(tempfile.mkdtemp(prefix="lotan-qa-")).resolve()
        created_scratch = True

    def _on_sigterm(signum: int, _frame: object) -> None:
        raise _Terminated(signum)

    prev_sigterm = signal.signal(signal.SIGTERM, _on_sigterm)
    proc: subprocess.Popen[bytes] | None = None
    try:
        env = build_probe_env(dict(os.environ), scratch_root)
        try:
            proc = subprocess.Popen(cmd, env=env, cwd=cwd, start_new_session=True)
        except FileNotFoundError:
            print(f"qa_probe: command not found: {cmd[0]}", file=sys.stderr)
            return 127
        except OSError as exc:
            print(f"qa_probe: failed to execute {cmd[0]}: {exc}", file=sys.stderr)
            return 126
        try:
            returncode = proc.wait()
        except _Terminated as exc:
            return 128 + exc.signum
        except KeyboardInterrupt:
            return 128 + signal.SIGINT
        if returncode < 0:
            return 128 + (-returncode)
        return returncode
    finally:
        if proc is not None:
            _terminate_group(proc)
        signal.signal(signal.SIGTERM, prev_sigterm)
        if created_scratch and not keep:
            shutil.rmtree(scratch_root, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
