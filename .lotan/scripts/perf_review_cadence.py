#!/usr/bin/env python3
"""Opt-in weekly and post-minor-release reminder check for lotan-agent-army-performance-review.

Default mode is strictly read-only: it reads an optional local state file and
`lotan --version`, exits 0 when no review is due, and prints a concise reminder
pointing to the read-only `lotan-agent-army-performance-review` skill and exits 1
when either:
  - >= --days (default 7) have elapsed since the last recorded review (or none
    is recorded), or
  - the running `lotan` major.minor version changed since the last recorded
    review (post-minor-release trigger).

Designed for use as an opt-in `[supervisor.plugins.performance_review]` command
hook (e.g. `interval_seconds = 86400`), cron job, or systemd user timer.

Operators acknowledge a completed review separately via `--record` (never run by
the read-only skill itself).
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

DEFAULT_STATE_FILE = "~/.lotan/supervisor/perf-review-last.json"
DEFAULT_DAYS = 7
SEMVER_RE = re.compile(r"\bv?(\d+)\.(\d+)(?:\.\d+)?")


def parse_minor(version_text: str) -> str | None:
    """Extract 'major.minor' from a version string, or None if unparseable."""
    m = SEMVER_RE.search(version_text or "")
    if not m:
        return None
    return f"{int(m.group(1))}.{int(m.group(2))}"


def detect_lotan_version() -> tuple[str | None, str | None]:
    """Run `lotan --version` read-only and return (raw_version, major.minor)."""
    try:
        proc = subprocess.run(
            ["lotan", "--version"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return None, None
    raw = (proc.stdout or proc.stderr or "").strip().splitlines()
    text = raw[0].strip() if raw else ""
    if proc.returncode != 0 or not text:
        return None, None
    return text, parse_minor(text)


def parse_rfc3339(value: str) -> dt.datetime | None:
    if not value:
        return None
    s = value.strip()
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    try:
        parsed = dt.datetime.fromisoformat(s)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=dt.timezone.utc)
    return parsed.astimezone(dt.timezone.utc)


def load_state(path: Path) -> dict[str, str]:
    if not path.is_file():
        return {}
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return {}
    if not isinstance(data, dict):
        return {}
    return {k: str(v) for k, v in data.items() if isinstance(v, str)}


def write_state(path: Path, now: dt.datetime, raw_version: str | None, minor: str | None) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = {
        "schema": "lotan.perf-review.cadence/v1",
        "last_reviewed_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "minor_version": minor or "",
        "version": raw_version or "",
    }
    encoded = json.dumps(payload, indent=2, sort_keys=True) + "\n"
    fd, tmp_name = tempfile.mkstemp(prefix=".perf-review-last.", dir=str(path.parent))
    try:
        os.chmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(encoded)
        os.replace(tmp_name, path)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="Read-only weekly and post-minor-release reminder check for lotan-agent-army-performance-review."
    )
    p.add_argument(
        "--state-file",
        default=DEFAULT_STATE_FILE,
        help=f"Path to local cadence state file (default: {DEFAULT_STATE_FILE})",
    )
    p.add_argument(
        "--days",
        type=int,
        default=DEFAULT_DAYS,
        help=f"Weekly cadence interval in days (default: {DEFAULT_DAYS}, minimum: 1)",
    )
    p.add_argument(
        "--now",
        default="",
        help="Override current UTC time (RFC3339, for testing)",
    )
    p.add_argument(
        "--version-override",
        default=None,
        help="Override `lotan --version` output (for testing)",
    )
    p.add_argument(
        "--record",
        action="store_true",
        help="Record a completed review in --state-file (operator acknowledgement only; mutates state file)",
    )
    p.add_argument(
        "--json",
        action="store_true",
        dest="as_json",
        help="Emit machine-readable JSON status",
    )
    return p


def main(argv: list[str]) -> int:
    args = build_parser().parse_args(argv)
    if args.days < 1:
        print("perf_review_cadence: --days must be >= 1", file=sys.stderr)
        return 2

    if args.now:
        now = parse_rfc3339(args.now)
        if now is None:
            print(f"perf_review_cadence: invalid --now timestamp: {args.now}", file=sys.stderr)
            return 2
    else:
        now = dt.datetime.now(dt.timezone.utc)

    state_path = Path(os.path.expanduser(args.state_file))

    if args.version_override is not None:
        raw_version = args.version_override.strip() or None
        current_minor = parse_minor(raw_version or "")
    else:
        raw_version, current_minor = detect_lotan_version()

    if args.record:
        if current_minor is None:
            print(
                "perf_review_cadence: warning: could not read lotan --version minor; "
                "saved minor_version is empty",
                file=sys.stderr,
            )
        write_state(state_path, now, raw_version, current_minor)
        result = {
            "recorded": True,
            "state_file": str(state_path),
            "last_reviewed_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
            "minor_version": current_minor or "",
            "version": raw_version or "",
        }
        if args.as_json:
            print(json.dumps(result, sort_keys=True))
        else:
            print(
                f"Recorded lotan-agent-army-performance-review at {result['last_reviewed_at']}"
                + (f" (minor {current_minor})" if current_minor else "")
            )
        return 0

    state = load_state(state_path)
    last_at_raw = state.get("last_reviewed_at", "")
    last_at = parse_rfc3339(last_at_raw)
    last_minor = state.get("minor_version", "").strip() or None

    reasons: list[str] = []
    days_elapsed: float | None = None
    if last_at is None:
        reasons.append("weekly: no prior review recorded")
    else:
        delta = now - last_at
        days_elapsed = round(delta.total_seconds() / 86400.0, 2)
        if delta >= dt.timedelta(days=args.days):
            reasons.append(f"weekly: {days_elapsed:g}d elapsed since {last_at_raw} (threshold {args.days}d)")

    if last_minor and current_minor and current_minor != last_minor:
        reasons.append(f"minor-release: running {current_minor} differs from last reviewed {last_minor}")

    due = bool(reasons)
    status = {
        "due": due,
        "reasons": reasons,
        "skill": "lotan-agent-army-performance-review",
        "cadence_days": args.days,
        "days_elapsed": days_elapsed,
        "last_reviewed_at": last_at_raw or None,
        "last_minor": last_minor,
        "current_minor": current_minor,
        "current_version": raw_version,
    }

    if args.as_json:
        print(json.dumps(status, sort_keys=True))
    elif due:
        print(
            "Performance review due ("
            + "; ".join(reasons)
            + "). Run the read-only skill `/skill:lotan-agent-army-performance-review` "
            "(recommendations only — never auto-apply). After reviewing, acknowledge with "
            f"`python3 {Path(__file__).resolve()} --record`."
        )

    return 1 if due else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
