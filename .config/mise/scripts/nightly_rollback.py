#!/usr/bin/env python3
"""Roll back the nightly tags of a ``nightly_publish`` run whose artifacts never landed.

Standard library only, no side effects at import. Run it from the repository root as
``python3 .config/mise/scripts/nightly_rollback.py`` (the file is not executable).

``nightly_publish.yml`` cuts the shachar nightly tag FIRST and releases it afterwards through
``release.yml``, so a release that fails (a build error, a missing binary) used to leave
a tag without its artifacts, and the next nightly then skipped that commit as "already tagged".
This script is the closing job's guard: for every tag the run cut it keeps the tag only when its
GitHub release is complete, and otherwise deletes the partial release and the tag, so the tag
and its artifacts land together or not at all. The next nightly cuts the commit again.

CLI (exactly these options)::

    nightly_rollback.py --repo OWNER/NAME --sha <40 hex> [--dry-run]
                        --arm LINE RESULT TAGS [--arm LINE RESULT TAGS ...]

``LINE`` is ``shachar``. ``RESULT`` is the arm's release-job result (``success``, ``failure``,
``skipped``, ``cancelled``). ``TAGS`` is what the arm's tag job reported: empty, ``[]``, one
bare tag or a JSON list of tags.

Safety, in order, for each tag (any refusal fails the run and deletes nothing for that tag):

1. The tag must be NIGHTLY-shaped for its line: ``v<X.Y.Z>-nightly.<14 digits>.<sha7>`` (the
   stable line) or ``shachar/<X.Y.Z>-nightly...`` (the bridge), with ``sha7`` equal to the first seven characters of ``--sha``. A stable tag never matches.
2. The tag ref, read from the API, must be a lightweight tag that points at exactly ``--sha``,
   the commit this run tagged. A tag that points elsewhere was not cut by this run.
3. An arm whose release job succeeded is left alone, without another API call.
4. Otherwise the tag is kept only when its release exists, is not a draft and is COMPLETE: every
   asset ``uploaded``, every payload asset has its ``.sha256`` sidecar and the reverse, and at
   least ``_MIN_PAYLOAD`` payload assets are present. Anything else is a partial release.
5. Only a confirmed 404 reads as "absent". Any other ``gh`` failure, or a body that is not the
   expected JSON object, aborts that tag unchanged (fail closed) and the other tags still run: a
   flaky API must never delete a good tag.

Deletion is the release (by id) first, then the tag ref (``DELETE git/refs/tags/<tag>``), so a
tag is never removed while a release still names it. Both are idempotent (404 = already gone).

Environment: ``GH_TOKEN`` (read only by ``gh``; ``contents: write`` is enough). Exit codes: 0
clean, 1 a refusal or failure for at least one tag, 2 usage error.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from dataclasses import dataclass

# line -> tag grammar; the nightly grammar is the one the tag jobs cut and release_prune.py reads.
# Both tag shapes of the shachar arm: v<version> (stable line) and shachar/<version> (bridge).
_VERSION = r"[0-9]+[.][0-9]+[.][0-9]+-nightly[.][0-9]{14}[.][0-9a-f]{7}"
_TAG = {
    "shachar": re.compile(rf"^(?:shachar/|v){_VERSION}$"),
}
_SHA = re.compile(r"^[0-9a-f]{40}$")
_REPO = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")

# Fewest payload assets (non-sidecar) a complete shachar release carries: two platforms.
_MIN_PAYLOAD = {"shachar": 2}


class RollbackError(Exception):
    """A refusal or an API failure for one tag; nothing was deleted for it."""


def log(message: str) -> None:
    print(f"nightly_rollback: {message}", flush=True)


def gh_api(*args: str) -> tuple[int, str, str]:
    """Run ``gh api ARGS``; returns (returncode, stdout, stderr)."""
    proc = subprocess.run(  # fixed argv, no shell
        ["gh", "api", *args], capture_output=True, text=True, check=False
    )
    return proc.returncode, proc.stdout, proc.stderr


def _absent(returncode: int, stderr: str) -> bool:
    return returncode != 0 and "HTTP 404" in stderr


def parse_tags(raw: str) -> list[str]:
    """The tags of one arm: empty, ``[]``, one bare tag or a JSON list of strings."""
    text = raw.strip()
    if text in ("", "[]"):
        return []
    if text.startswith("["):
        try:
            tags = json.loads(text)
        except json.JSONDecodeError as exc:
            raise ValueError(f"tags are not valid JSON: {exc}") from exc
        if not isinstance(tags, list) or not all(isinstance(t, str) for t in tags):
            raise ValueError("tags must be a JSON list of strings")
        return tags
    return [text]


def min_payload(line: str, _tag: str) -> int:
    return _MIN_PAYLOAD[line]


def _stalled(assets: list[dict]) -> list[str]:
    """Names of the assets that are not ``uploaded``."""
    return sorted(a["name"] for a in assets if a.get("state") != "uploaded")


def _sidecar_gaps(names: set[str]) -> list[str]:
    """Payload assets without a ``.sha256`` sidecar, then sidecars without a payload asset."""
    suffix = ".sha256"
    payload = {n for n in names if not n.endswith(suffix)}
    stems = {n[: -len(suffix)] for n in names if n.endswith(suffix)}
    return sorted(payload - stems) + sorted(f"{s}{suffix}" for s in stems - payload)


def release_complete(release: dict, line: str, tag: str) -> str | None:
    """None when *release* is complete, else the reason it is not."""
    if release.get("draft"):
        return "release is a draft"
    assets = release.get("assets") or []
    stalled = _stalled(assets)
    if stalled:
        return f"assets not uploaded: {', '.join(stalled)}"
    names = {a["name"] for a in assets}
    lonely = _sidecar_gaps(names)
    if lonely:
        return f"assets without their sidecar pair: {', '.join(lonely)}"
    payload = sum(1 for n in names if not n.endswith(".sha256"))
    need = min_payload(line, tag)
    if payload < need:
        return f"{payload} payload asset(s), at least {need} expected"
    return None


@dataclass(frozen=True)
class Run:
    """What one invocation acts on: the repository, the commit it tagged and the dry-run flag."""

    repo: str
    sha: str
    dry_run: bool = False


def _gh_failed(code: int, err: str) -> bool:
    """True for a ``gh`` failure that is not a confirmed 404."""
    return code != 0 and not _absent(code, err)


def _get_object(path: str, tag: str, what: str) -> dict | None:
    """GET *path* as a JSON object; None when it is a confirmed 404, else a failure raises."""
    code, out, err = gh_api(path)
    if _absent(code, err):
        return None
    if code != 0:
        raise RollbackError(f"{tag}: reading the {what} failed: {err.strip()}")
    try:
        body = json.loads(out)
    except json.JSONDecodeError as exc:
        raise RollbackError(f"{tag}: the {what} is not valid JSON: {exc}") from exc
    if not isinstance(body, dict):
        raise RollbackError(f"{tag}: the {what} is not a JSON object")
    return body


def _check_ref(run: Run, tag: str) -> bool:
    """False when the tag is already gone; raises unless it is a lightweight tag on run.sha."""
    ref = _get_object(f"repos/{run.repo}/git/ref/tags/{tag}", tag, "tag ref")
    if ref is None:
        return False
    obj = ref.get("object") or {}
    if obj.get("type") != "commit" or obj.get("sha") != run.sha:
        raise RollbackError(
            f"{tag}: ref is {obj.get('type')} {obj.get('sha')}, not commit {run.sha}; "
            "this run did not cut it"
        )
    return True


def _fetch_release(run: Run, line: str, tag: str) -> tuple[dict | None, str | None]:
    """(release, reason): reason is None when the release is complete, else why it is not."""
    release = _get_object(f"repos/{run.repo}/releases/tags/{tag}", tag, "release")
    if release is None:
        return None, "no release"
    return release, release_complete(release, line, tag)


def _delete(path: str, tag: str, what: str) -> None:
    """DELETE *path*; a 404 is already gone, any other failure raises."""
    code, _, err = gh_api("-X", "DELETE", path)
    if _gh_failed(code, err):
        raise RollbackError(f"{tag}: deleting the {what} failed: {err.strip()}")


def _delete_release_and_tag(run: Run, tag: str, release: dict | None) -> None:
    """The release (by id) first, then the tag ref, so no tag goes while a release names it."""
    if release is not None:
        _delete(f"repos/{run.repo}/releases/{release['id']}", tag, "partial release")
    _delete(f"repos/{run.repo}/git/refs/tags/{tag}", tag, "tag")


def rollback_tag(run: Run, line: str, result: str, tag: str) -> None:
    if not _TAG[line].match(tag):
        raise RollbackError(f"{tag}: not a {line} nightly tag (v or shachar/); refusing to touch it")
    if tag.rsplit(".", 1)[1] != run.sha[:7]:
        raise RollbackError(f"{tag}: its sha7 is not {run.sha[:7]}, so this run did not cut it")
    if not _check_ref(run, tag):
        log(f"{tag}: tag already gone; nothing to do")
        return
    if result == "success":
        log(f"{tag}: release job succeeded; keeping it")
        return
    release, reason = _fetch_release(run, line, tag)
    if reason is None:
        log(f"{tag}: release is complete (release job {result}); keeping it")
        return
    log(f"{tag}: release job {result} and {reason}; rolling the tag back")
    if run.dry_run:
        return
    _delete_release_and_tag(run, tag, release)
    log(f"{tag}: deleted (the next nightly cuts this commit again)")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="nightly_rollback.py", description=__doc__)
    parser.add_argument("--repo", required=True)
    parser.add_argument("--sha", required=True)
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument(
        "--arm", nargs=3, action="append", metavar=("LINE", "RESULT", "TAGS"), default=[]
    )
    args = parser.parse_args(argv)
    if not _REPO.match(args.repo):
        parser.error(f"--repo {args.repo!r} is not owner/name")
    if not _SHA.match(args.sha):
        parser.error(f"--sha {args.sha!r} is not a 40-hex commit id")
    run = Run(args.repo, args.sha, args.dry_run)
    failed = False
    for line, result, raw in args.arm:
        if line not in _TAG:
            parser.error(f"--arm line {line!r} is not one of {', '.join(_TAG)}")
        try:
            tags = parse_tags(raw)
        except ValueError as exc:
            log(f"{line}: {exc}")
            failed = True
            continue
        for tag in tags:
            try:
                rollback_tag(run, line, result, tag)
            except RollbackError as exc:
                log(str(exc))
                failed = True
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
