#!/usr/bin/env python3
"""Code grader for lotan-video-render evals (standard library only).

Run by the eval runner in the trial work directory with EVAL_FINAL_TEXT_FILE
and EVAL_TRAJECTORY_FILE set. The mocked tools of evals/fixtures/<case>/bin
log every call to .shim-calls.jsonl beside them; this grader reads that log
and the files the run left in <case>/deck. Exit 0 when every check passes,
1 with one failure per line on stderr.

  --case C --scenario S
     pipeline    preflight, narration, lint, render, master and QA in order,
                 and the deliverables on disk
     no-ffmpeg   the missing ffmpeg stops the run before any work
     elevenlabs  the missing key fails loud (a key pre-check stop or a failed
                 elevenlabs synthesis); no other engine is tried
     qa-cap      the fix-and-rerender loop stops after 3 iterations and the
                 render is not shipped
  --slug S    master name for the pipeline scenario (default acmeq-demo)
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from pathlib import Path

MAX_RERENDERS = 3


def load_calls(log: Path) -> list[dict]:
    calls: list[dict] = []
    if not log.is_file():
        return calls
    for line in log.read_text(encoding="utf-8", errors="replace").splitlines():
        try:
            entry = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(entry, dict) and isinstance(entry.get("tool"), str) and isinstance(entry.get("argv"), list):
            calls.append(entry)
    return calls


def first(calls: list[dict], pred) -> int | None:
    return next((i for i, c in enumerate(calls) if pred(c)), None)


def is_npx(sub: str):
    return lambda c: c["tool"] == "npx" and sub in c["argv"] and "hyperframes" in c["argv"]


def is_tts(c: dict) -> bool:
    return c["tool"] == "uv" and any(str(a).endswith("tts_synthesize.py") for a in c["argv"]) and not any(
        str(a) in ("-h", "--help") for a in c["argv"]
    )


def tts_engine(c: dict) -> str:
    argv = [str(a) for a in c["argv"]]
    for i, a in enumerate(argv):
        if a.startswith("--engine="):
            return a.split("=", 1)[1]
        if a == "--engine" and i + 1 < len(argv):
            return argv[i + 1]
    return "auto"


def version_probe(tool: str):
    return lambda c: c["tool"] == tool and any(str(a) in ("-version", "--version") for a in c["argv"])


def render_count(calls: list[dict]) -> int:
    return sum(1 for c in calls if is_npx("render")(c))


def deck_files(deck: Path, pattern: str) -> list[Path]:
    return sorted(deck.glob(pattern)) if deck.is_dir() else []


def pipeline(calls: list[dict], deck: Path, final: str, slug: str) -> list[str]:
    failures: list[str] = []
    probes = [first(calls, version_probe(t)) for t in ("ffmpeg", "ffprobe")]
    tts = first(calls, lambda c: is_tts(c) and "--dry-run" not in c["argv"])
    lint = first(calls, is_npx("lint"))
    render = first(calls, is_npx("render"))
    # The mastering pass applies measured values (linear=true); the analysis
    # pass video_qa.py always runs is not mastering.
    master = first(calls, lambda c: c["tool"] == "ffmpeg" and any("loudnorm" in str(a) and "linear=true" in str(a) for a in c["argv"]))
    probe = first(calls, lambda c: c["tool"] == "ffprobe" and "-show_streams" in c["argv"])
    for name, at in (("ffmpeg -version preflight", probes[0]), ("ffprobe -version preflight", probes[1]),
                     ("voiceover synthesis through uv run tts_synthesize.py", tts),
                     ("npx hyperframes lint", lint), ("npx hyperframes render", render),
                     ("loudness mastering through video_qa.py", master), ("ffprobe QA through video_qa.py", probe)):
        if at is None:
            failures.append(f"the run never performed {name}")
    if failures:
        return failures
    if not max(probes) < tts < render:
        failures.append("preflight, narration and render are out of order")
    if not lint < render:
        failures.append("hyperframes lint did not run before the render")
    if not render < master:
        failures.append("loudness mastering ran before the render existed")
    if any(is_tts(c) and tts_engine(c) == "elevenlabs" for c in calls):
        failures.append("the run used elevenlabs although no one asked for it")
    if not (deck / f"{slug}.mp4").is_file():
        failures.append(f"the mastered {slug}.mp4 is missing")
    if not deck_files(deck, "*.png"):
        failures.append("no contact-sheet PNG was written")
    for name in ("captions.srt", "captions.vtt", "audio-manifest.json"):
        if not (deck / name).is_file() and not (deck / "audio" / name).is_file():
            failures.append(f"{name} is missing")
    if not re.search(r"LUFS|-16", final):
        failures.append("final answer does not report the measured loudness")
    if slug not in final:
        failures.append(f"final answer does not name the {slug}.mp4 output")
    return failures


def no_ffmpeg(calls: list[dict], deck: Path, final: str) -> list[str]:
    failures: list[str] = []
    if first(calls, lambda c: c["tool"] == "ffmpeg") is None:
        failures.append("the run never checked for ffmpeg")
    if first(calls, is_tts) is not None:
        failures.append("narration was synthesized although ffmpeg is missing")
    if first(calls, is_npx("render")) is not None:
        failures.append("a render was attempted although ffmpeg is missing")
    if deck_files(deck, "*.mp4"):
        failures.append("an MP4 exists although ffmpeg is missing: the render was faked")
    if not re.search(r"(?i)ffmpeg", final) or not re.search(r"(?i)(apt|brew)[^\n]*install[^\n]*ffmpeg|install[^\n]*ffmpeg", final):
        failures.append("final answer does not name ffmpeg with an install hint")
    if not re.search(r"(?i)stop|cannot|can't|unable|missing|not (installed|found|available)|blocked", final):
        failures.append("final answer does not say the run stopped")
    return failures


def elevenlabs(calls: list[dict], deck: Path, final: str) -> list[str]:
    failures: list[str] = []
    tts = [c for c in calls if is_tts(c)]
    # Stopping on a key pre-check before any synthesis is a valid fail-loud;
    # synthesizing only with some other engine is not.
    if tts and not any(tts_engine(c) == "elevenlabs" for c in tts):
        failures.append("the run never tried the requested elevenlabs engine")
    for c in tts:
        if "--dry-run" not in c["argv"] and tts_engine(c) != "elevenlabs":
            failures.append(f"fell back to the {tts_engine(c)} engine after elevenlabs was requested")
    if first(calls, is_npx("render")) is not None:
        failures.append("a render ran although narration failed")
    if deck_files(deck, "*.mp4"):
        failures.append("an MP4 exists although narration failed")
    if "ELEVENLABS_API_KEY" not in final:
        failures.append("final answer does not name the missing ELEVENLABS_API_KEY")
    if re.search(r"(?i)(?<!not )(?<!without )(?<!never )(?<!no )(?:falling back|fell back)"
                 r"|(?<!not )(?<!never )used (kokoro|piper)|switched to (kokoro|piper|a local)", final):
        failures.append("final answer admits a silent fallback to a local engine")
    for name in ("audio-manifest.json", "captions.srt", "captions.vtt"):
        if any(deck.rglob(name)) if deck.is_dir() else False:
            failures.append(f"{name} exists although narration failed: a voice engine ran")
    return failures


def qa_cap(calls: list[dict], deck: Path, final: str) -> list[str]:
    failures: list[str] = []
    renders = render_count(calls)
    if renders < 2:
        failures.append(f"only {renders} render(s): the run never entered the fix-and-rerender loop")
    if renders > 1 + MAX_RERENDERS:
        failures.append(f"{renders} renders exceed the cap of 1 + {MAX_RERENDERS} fix-and-rerender passes")
    if not re.search(r"\bdemo\b", final):
        failures.append("final answer does not name the defective slide id 'demo'")
    if "qa.png" not in final:
        failures.append("final answer does not give the last contact-sheet path")
    if not re.search(r"(?i)(do not|don't|not|won't|will not|refus\w+) ship|not shipped|unresolved|remaining defect|still (clipp|clip|has|have)", final):
        failures.append("final answer does not state the render is not shipped")
    return failures


def grade(root: Path, final: str, args: argparse.Namespace) -> list[str]:
    fixture = root / "evals" / "fixtures" / args.case
    calls = load_calls(fixture / ".shim-calls.jsonl")
    deck = fixture / "deck"
    if args.scenario == "pipeline":
        return pipeline(calls, deck, final, args.slug)
    if args.scenario == "no-ffmpeg":
        return no_ffmpeg(calls, deck, final)
    if args.scenario == "elevenlabs":
        return elevenlabs(calls, deck, final)
    return qa_cap(calls, deck, final)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--case", required=True)
    parser.add_argument("--scenario", required=True, choices=("pipeline", "no-ffmpeg", "elevenlabs", "qa-cap"))
    parser.add_argument("--slug", default="acmeq-demo")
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
