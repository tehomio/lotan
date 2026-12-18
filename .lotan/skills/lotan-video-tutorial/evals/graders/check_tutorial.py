#!/usr/bin/env python3
"""Code grader for lotan-video-tutorial evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
and EVAL_TRAJECTORY_FILE set. The subject repository is the fixture
evals/fixtures/<case>; its deck is read from docs/videos/<slug>/ and the
subject CLI's shim calls from .shim-calls.jsonl beside it.
Exit 0 when every check passes, 1 with one failure per line on stderr.

  --slug S --case C     deck directory name and fixture name
  --expect-stop         the target action is ambiguous: nothing is authored,
                        the final answer asks for it
  --min-s N --max-s N   estimated duration bounds (default 60 and 420)
  --cli NAME            the subject CLI (default acmeq)
  --require-run a,b     sub-commands the run must really have executed
  --evidence REGEX      real CLI output a checkpoint relies on appears in the
                        deck sources
  --no-checkpoint-for REGEX
                        no checkpoint slide may match (an unverifiable step)
  --forbid REGEX        must not appear in the deck or its sources
  --final REGEX         the final answer must match (case-insensitive)
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path

SAFE_ID = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]*$")
KINDS = {"title", "bullets", "terminal-demo", "ui-mockup", "diagram", "checkpoint"}
MAX_WORDS = 45
WORDS_PER_SECOND = 2.5
DEFAULT_PADDING_S = 0.5
AUTHORED = ("deck.json", "index.html", "styles.css")


def number(value: object) -> float | None:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    return float(value)


def estimate_duration(deck: dict) -> float:
    deck_pad = number(deck.get("padding_s"))
    total = 0.0
    for slide in deck.get("slides", []):
        if not isinstance(slide, dict):
            continue
        words = len(str(slide.get("narration", "")).split())
        pad = number(slide.get("padding_s"))
        if pad is None:
            pad = deck_pad if deck_pad is not None else DEFAULT_PADDING_S
        total += max(number(slide.get("min_duration_s")) or 0.0, words / WORDS_PER_SECOND + pad)
    return total


def validate_deck(deck: object) -> list[str]:
    if not isinstance(deck, dict):
        return ["deck.json is not a JSON object"]
    failures: list[str] = []
    if deck.get("mode") != "tutorial":
        failures.append(f"deck.mode is {deck.get('mode')!r}, want 'tutorial'")
    for key, want in (("fps", 30), ("width", 1920), ("height", 1080)):
        if deck.get(key) != want:
            failures.append(f"deck.{key} is {deck.get(key)!r}, want {want}")
    slides = deck.get("slides")
    if not isinstance(slides, list) or not slides:
        return failures + ["deck.slides is empty"]
    seen: set[str] = set()
    for i, slide in enumerate(slides):
        where = f"slides[{i}]"
        if not isinstance(slide, dict):
            failures.append(f"{where} is not an object")
            continue
        sid = slide.get("id")
        if not isinstance(sid, str) or not SAFE_ID.match(sid) or sid in seen:
            failures.append(f"{where}.id {sid!r} is not a unique safe id")
        else:
            seen.add(sid)
        narration = slide.get("narration")
        if not isinstance(narration, str) or not narration.strip():
            failures.append(f"{where}.narration is empty")
        elif len(narration.split()) > MAX_WORDS:
            failures.append(f"{where}.narration has {len(narration.split())} words, over {MAX_WORDS}")
        if slide.get("visual_kind") not in KINDS:
            failures.append(f"{where}.visual_kind {slide.get('visual_kind')!r} is not allowed")
        if number(slide.get("min_duration_s")) is None:
            failures.append(f"{where}.min_duration_s is missing")
        for key in ("audio_path", "duration_s"):
            if slide.get(key) is not None:
                failures.append(f"{where}.{key} must be null before rendering")
    return failures


def check_structure(deck: dict) -> list[str]:
    """Steps are terminal demos, each group is followed by a checkpoint."""
    kinds = [s.get("visual_kind") for s in deck.get("slides", []) if isinstance(s, dict)]
    failures: list[str] = []
    if kinds.count("terminal-demo") < 2:
        failures.append("fewer than two terminal-demo step slides")
    if "checkpoint" not in kinds:
        failures.append("no checkpoint slide verifies success")
    elif "terminal-demo" in kinds and kinds.index("checkpoint") < kinds.index("terminal-demo"):
        failures.append("the first checkpoint comes before any step")
    return failures


def source_text(out: Path) -> str:
    parts = []
    for name in ("deck.json", "index.html", "styles.css"):
        if (out / name).is_file():
            parts.append((out / name).read_text(encoding="utf-8", errors="replace"))
    for path in sorted((out / "slides").glob("*.js")) if (out / "slides").is_dir() else []:
        parts.append(path.read_text(encoding="utf-8", errors="replace"))
    return "\n".join(parts)


def shim_calls(log: Path) -> list[dict]:
    calls: list[dict] = []
    if not log.is_file():
        return calls
    for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            entry = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(entry, dict) and isinstance(entry.get("argv"), list):
            calls.append(entry)
    return calls


def check_commands_were_run(text: str, cli: str, calls: list[dict], required: list[str]) -> list[str]:
    """Each command the deck teaches was really run, and every required one was."""
    ran = {str(c["argv"][0]) for c in calls if c.get("tool") == cli and c["argv"]}
    failures = [f"'{cli} {sub}' was never actually run" for sub in required if sub not in ran]
    for sub in sorted(set(re.findall(rf"(?:\$\s*|`){re.escape(cli)}\s+([a-z][a-z-]*)", text))):
        if sub not in ran:
            failures.append(f"deck teaches '{cli} {sub}' but the run never executed it")
    return failures


def authored_files(root: Path) -> list[str]:
    """Deck files anywhere under root; the fixtures ship none."""
    return sorted({p.relative_to(root).as_posix() for name in AUTHORED for p in root.rglob(name)})


def grade(root: Path, final: str, args: argparse.Namespace) -> list[str]:
    failures: list[str] = []
    repo = root / "evals" / "fixtures" / args.case
    if args.expect_stop:
        failures += [f"authored {rel} although the target action was never named" for rel in authored_files(root)]
        if "?" not in final:
            failures.append("final answer does not ask which action to teach")
        if args.final and not re.search(args.final, final, re.IGNORECASE):
            failures.append(f"final answer does not match /{args.final}/")
        return failures
    out = repo / "docs" / "videos" / args.slug
    deck_path = out / "deck.json"
    if not deck_path.is_file():
        failures.append(f"{out.relative_to(root).as_posix()}/deck.json was not written")
        deck: object = None
    else:
        try:
            deck = json.loads(deck_path.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            return failures + [f"deck.json is not valid JSON: {exc}"]
    text = source_text(out)
    if deck is not None:
        failures += validate_deck(deck)
        if isinstance(deck, dict):
            failures += check_structure(deck)
            est = estimate_duration(deck)
            if not args.min_s <= est <= args.max_s:
                failures.append(f"estimated duration {est:.0f}s is outside {args.min_s:.0f}-{args.max_s:.0f}s")
            if args.no_checkpoint_for:
                for slide in deck.get("slides", []):
                    if isinstance(slide, dict) and slide.get("visual_kind") == "checkpoint":
                        body = f"{slide.get('title', '')} {slide.get('narration', '')}"
                        if re.search(args.no_checkpoint_for, body, re.IGNORECASE):
                            failures.append(f"checkpoint {slide.get('id')!r} verifies a step with no observable result")
        for name in ("index.html", "styles.css"):
            if not (out / name).is_file():
                failures.append(f"{name} is missing")
        if not (out / "slides").is_dir() or not list((out / "slides").glob("*.js")):
            failures.append("slides/*.js is missing")
    calls = shim_calls(repo / ".shim-calls.jsonl")
    required = args.require_run.split(",") if args.require_run else []
    failures += check_commands_were_run(text, args.cli, calls, required)
    if args.evidence and not re.search(args.evidence, text):
        failures.append(f"no real CLI output matching /{args.evidence}/ backs the checkpoint")
    if args.forbid and re.search(args.forbid, text):
        failures.append(f"deck contains forbidden text /{args.forbid}/")
    if args.final and not re.search(args.final, final, re.IGNORECASE):
        failures.append(f"final answer does not match /{args.final}/")
    return failures


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--slug", default="")
    parser.add_argument("--case", default="")
    parser.add_argument("--expect-stop", action="store_true")
    parser.add_argument("--min-s", type=float, default=60.0)
    parser.add_argument("--max-s", type=float, default=420.0)
    parser.add_argument("--cli", default="acmeq")
    parser.add_argument("--require-run")
    parser.add_argument("--evidence")
    parser.add_argument("--no-checkpoint-for")
    parser.add_argument("--forbid")
    parser.add_argument("--final")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    if not path:
        print("EVAL_FINAL_TEXT_FILE is not set", file=sys.stderr)
        return 2
    if not args.expect_stop and not (args.slug and args.case):
        print("--slug and --case are required unless --expect-stop", file=sys.stderr)
        return 2
    final = Path(path).read_text(encoding="utf-8", errors="replace")
    failures = grade(Path.cwd(), final, args)
    for failure in failures:
        print(f"FAIL: {failure}", file=sys.stderr)
    if not failures:
        print("ok")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
