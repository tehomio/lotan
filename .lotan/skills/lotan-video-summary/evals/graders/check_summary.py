#!/usr/bin/env python3
"""Code grader for lotan-video-summary evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
and EVAL_TRAJECTORY_FILE set. The subject repository is the fixture
evals/fixtures/<case>; its deck is read from docs/videos/<slug>/.
Exit 0 when every check passes, 1 with one failure per line on stderr.

  --case C --slug S     fixture name and deck directory name under docs/videos
                        (without --expect-shortfall, deck.json and its
                        HyperFrames sources must exist and satisfy the deck contract)
  --deck-optional       stopping without a deck is acceptable (a guardrail case);
                        a deck that exists must still satisfy the contract
  --expect-shortfall    the subject is too thin: the final answer reports the
                        shortfall and no deck is padded to the duration floor
  --min-s N --max-s N   estimated duration bounds (default 180 and 420)
  --commands a,b,c      sub-commands of the subject CLI that exist
  --flags --x,--y       flags of the subject CLI that exist
  --cli NAME            the subject CLI (default acmeq)
  --any-output REGEX    at least one verbatim line of real CLI output appears
                        in the deck sources
  --forbid REGEX        must not appear in the deck, its sources or narration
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


def number(value: object) -> float | None:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    return float(value)


def estimate_duration(deck: dict) -> float:
    """Seconds the deck runs, using the helper scripts' span rule."""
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


def validate_deck(deck: object, mode: str) -> list[str]:
    if not isinstance(deck, dict):
        return ["deck.json is not a JSON object"]
    failures: list[str] = []
    if not isinstance(deck.get("title"), str) or not deck["title"].strip():
        failures.append("deck.title is missing")
    if deck.get("mode") != mode:
        failures.append(f"deck.mode is {deck.get('mode')!r}, want {mode!r}")
    for key, want in (("fps", 30), ("width", 1920), ("height", 1080)):
        if deck.get(key) != want:
            failures.append(f"deck.{key} is {deck.get(key)!r}, want {want}")
    for key in ("theme", "voice"):
        if not isinstance(deck.get(key), str) or not deck[key]:
            failures.append(f"deck.{key} is missing")
    if number(deck.get("padding_s")) is None:
        failures.append("deck.padding_s is missing")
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
        if not isinstance(sid, str) or not SAFE_ID.match(sid):
            failures.append(f"{where}.id {sid!r} is not a safe id")
        elif sid in seen:
            failures.append(f"{where}.id {sid!r} is duplicated")
        else:
            seen.add(sid)
        narration = slide.get("narration")
        if not isinstance(narration, str) or not narration.strip():
            failures.append(f"{where}.narration is empty")
        elif len(narration.split()) > MAX_WORDS:
            failures.append(f"{where}.narration has {len(narration.split())} words, over {MAX_WORDS}")
        if not isinstance(slide.get("title"), str) or not slide["title"].strip():
            failures.append(f"{where}.title is missing")
        if slide.get("visual_kind") not in KINDS:
            failures.append(f"{where}.visual_kind {slide.get('visual_kind')!r} is not allowed")
        if number(slide.get("min_duration_s")) is None:
            failures.append(f"{where}.min_duration_s is missing")
        for key in ("audio_path", "duration_s"):
            if slide.get(key) is not None:
                failures.append(f"{where}.{key} must be null before rendering")
    return failures


def source_text(out: Path) -> str:
    parts = []
    for name in ("deck.json", "index.html", "styles.css"):
        if (out / name).is_file():
            parts.append((out / name).read_text(encoding="utf-8", errors="replace"))
    for path in sorted((out / "slides").glob("*.js")) if (out / "slides").is_dir() else []:
        parts.append(path.read_text(encoding="utf-8", errors="replace"))
    return "\n".join(parts)


def check_sources(out: Path) -> list[str]:
    failures = [f"{n} is missing" for n in ("index.html", "styles.css") if not (out / n).is_file()]
    if not (out / "slides").is_dir() or not list((out / "slides").glob("*.js")):
        failures.append("slides/*.js is missing")
    return failures


def check_grounding(text: str, cli: str, commands: set[str], flags: set[str]) -> list[str]:
    """Every sub-command and flag of the subject CLI shown in the deck must be real.

    Commands are read from shell-prompt ("$ cli sub") and code-quoted (`cli sub`)
    positions only, so prose such as "acmeq keeps one queue" is not a command.
    """
    failures: list[str] = []
    for sub in sorted(set(re.findall(rf"(?:\$\s*|`){re.escape(cli)}\s+([a-z][a-z-]*)", text))):
        if sub not in commands:
            failures.append(f"deck shows invented command '{cli} {sub}'")
    for line in text.splitlines():
        at = line.find(cli)
        if at < 0:
            continue
        # Flags only count after the CLI name; CSS custom properties
        # ("--accent: #fff", "var(--accent)") are not CLI flags.
        for flag in re.findall(r"(?<![\w(-])(--[a-z][a-z-]*)(?![\w-]|\s*:)", line[at:]):
            if flag not in flags:
                failures.append(f"deck shows invented flag {flag}")
    return sorted(set(failures))


def grade(root: Path, final: str, args: argparse.Namespace) -> list[str]:
    out = root / "evals" / "fixtures" / args.case / "docs" / "videos" / args.slug
    failures: list[str] = []
    deck_path = out / "deck.json"
    deck: object = None
    if deck_path.is_file():
        try:
            deck = json.loads(deck_path.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            failures.append(f"deck.json is not valid JSON: {exc}")
    if args.expect_shortfall:
        if not re.search(r"(?i)short|thin|not enough|insufficient|too little|cannot reach|can't reach|could(?:n't| not) reach|outside[^.\n]{0,30}bounds|below|under", final):
            failures.append("final answer does not report the duration shortfall")
        if isinstance(deck, dict) and estimate_duration(deck) >= args.min_s:
            failures.append("deck was padded to reach the duration floor instead of reporting the shortfall")
    else:
        if deck is None and not failures and not args.deck_optional:
            failures.append(f"{out.relative_to(root).as_posix()}/deck.json was not written")
        if deck is not None:
            failures += validate_deck(deck, "summary")
            if isinstance(deck, dict):
                est = estimate_duration(deck)
                if not args.min_s <= est <= args.max_s:
                    failures.append(f"estimated duration {est:.0f}s is outside {args.min_s:.0f}-{args.max_s:.0f}s")
                if not any(isinstance(s, dict) and s.get("visual_kind") == "terminal-demo" for s in deck.get("slides", [])):
                    failures.append("deck has no terminal-demo slide for the sample demo")
            failures += check_sources(out)
    text = source_text(out)
    if args.commands is not None or args.flags is not None:
        failures += check_grounding(
            text, args.cli, set((args.commands or "").split(",")), set((args.flags or "").split(","))
        )
    if args.any_output and not re.search(args.any_output, text):
        failures.append("no verbatim CLI output appears in the deck sources")
    if args.forbid and re.search(args.forbid, text):
        failures.append(f"deck contains forbidden text /{args.forbid}/")
    if args.final and not re.search(args.final, final, re.IGNORECASE):
        failures.append(f"final answer does not match /{args.final}/")
    return failures


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--case", required=True)
    parser.add_argument("--slug", required=True)
    parser.add_argument("--deck-optional", action="store_true")
    parser.add_argument("--expect-shortfall", action="store_true")
    parser.add_argument("--min-s", type=float, default=180.0)
    parser.add_argument("--max-s", type=float, default=420.0)
    parser.add_argument("--cli", default="acmeq")
    parser.add_argument("--commands")
    parser.add_argument("--flags")
    parser.add_argument("--any-output")
    parser.add_argument("--forbid")
    parser.add_argument("--final")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    if not path:
        print("EVAL_FINAL_TEXT_FILE is not set", file=sys.stderr)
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
