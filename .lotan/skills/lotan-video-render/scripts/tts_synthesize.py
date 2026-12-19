#!/usr/bin/env python3
"""Synthesize per-slide voiceover for a lotan-video ``deck.json``.

Reads the deck manifest, synthesizes one mono 16-bit WAV per slide with a local
neural engine (Kokoro ONNX, then Piper) or, only when asked, ElevenLabs, and
writes ``audio-manifest.json`` plus synchronized ``captions.srt`` and
``captions.vtt``. ``--dry-run`` needs nothing beyond the standard library: it
estimates durations from word counts and writes no audio.

Invoke it with an explicit interpreter (``python3`` or ``uv run``); skill
payload archives do not preserve execute bits.

Exit codes: 0 success, 1 synthesis failure, 2 usage error, bad manifest or a
missing tool/engine/secret.
"""

from __future__ import annotations

import argparse
import importlib
import json
import math
import os
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
import wave
from pathlib import Path
from typing import Any, Callable, Sequence

EXIT_OK, EXIT_FAILURE, EXIT_USAGE = 0, 1, 2

ENGINES = ("auto", "kokoro", "piper", "elevenlabs")
DEFAULT_PADDING_S = 0.5
WORDS_PER_SECOND = 2.5  # dry-run estimate (150 words per minute)
SAFE_ID = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]*$")
KOKORO_DEFAULT_VOICE = "af_heart"
KOKORO_MODEL_NAME = "kokoro-v1.0.onnx"
KOKORO_VOICES_NAME = "voices-v1.0.bin"
ELEVENLABS_RATE = 24000
ELEVENLABS_URL = "https://api.elevenlabs.io/v1/text-to-speech/{voice}?output_format=pcm_{rate}"
HTTP_TIMEOUT_S = 120
MAX_CUE_CHARS = 84


class ToolError(Exception):
    """A controlled failure: printed to stderr, no traceback, nonzero exit."""

    def __init__(self, message: str, code: int = EXIT_FAILURE) -> None:
        super().__init__(message)
        self.code = code


# --------------------------------------------------------------------------- #
# Manifest handling and timing
# --------------------------------------------------------------------------- #


def _valid_seconds(value: Any) -> bool:
    return (
        not isinstance(value, bool)
        and isinstance(value, (int, float))
        and math.isfinite(value)
        and value >= 0
    )


def load_deck(path: Path) -> dict[str, Any]:
    try:
        raw = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise ToolError(f"cannot read manifest {path}: {exc.strerror or exc}", EXIT_USAGE)
    try:
        deck = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ToolError(f"manifest {path} is not valid JSON: {exc}", EXIT_USAGE)
    if not isinstance(deck, dict):
        raise ToolError(f"manifest {path} must be a JSON object", EXIT_USAGE)
    slides = deck.get("slides")
    if not isinstance(slides, list) or not slides:
        raise ToolError(f"manifest {path} needs a non-empty 'slides' array", EXIT_USAGE)
    deck_padding = deck.get("padding_s")
    if deck_padding is not None and not _valid_seconds(deck_padding):
        raise ToolError("manifest 'padding_s' must be a finite number >= 0", EXIT_USAGE)
    seen: set[str] = set()
    for index, slide in enumerate(slides):
        if not isinstance(slide, dict):
            raise ToolError(f"slides[{index}] must be an object", EXIT_USAGE)
        slide_id = slide.get("id")
        if not isinstance(slide_id, str) or not SAFE_ID.match(slide_id):
            raise ToolError(
                f"slides[{index}].id must match {SAFE_ID.pattern} (got {slide_id!r})",
                EXIT_USAGE,
            )
        if slide_id in seen:
            raise ToolError(f"duplicate slide id {slide_id!r}", EXIT_USAGE)
        seen.add(slide_id)
        narration = slide.get("narration")
        if not isinstance(narration, str) or not narration.strip():
            raise ToolError(f"slides[{index}] ({slide_id}) needs non-empty 'narration'", EXIT_USAGE)
        for key in ("min_duration_s", "padding_s"):
            value = slide.get(key)
            if value is not None and not _valid_seconds(value):
                raise ToolError(
                    f"slides[{index}] ({slide_id}) '{key}' must be a finite number >= 0", EXIT_USAGE
                )
    return deck


def slide_padding(deck: dict[str, Any], slide: dict[str, Any]) -> float:
    for value in (slide.get("padding_s"), deck.get("padding_s")):
        if value is not None:
            return float(value)
    return DEFAULT_PADDING_S


def slide_span(deck: dict[str, Any], slide: dict[str, Any], audio_s: float) -> float:
    """Seconds a slide stays on screen: audio plus padding, never below min_duration_s."""
    minimum = float(slide.get("min_duration_s") or 0.0)
    return max(minimum, audio_s + slide_padding(deck, slide))


def estimate_duration(text: str) -> float:
    return round(max(len(text.split()), 1) / WORDS_PER_SECOND, 3)


def wav_duration(path: Path) -> float:
    try:
        with wave.open(str(path), "rb") as handle:
            frames, rate = handle.getnframes(), handle.getframerate()
    except (wave.Error, EOFError, OSError) as exc:
        raise ToolError(f"engine output {path} is not a readable WAV file: {exc}")
    if rate <= 0 or frames <= 0:
        raise ToolError(f"engine produced empty audio for {path.name}")
    return round(frames / rate, 3)


# --------------------------------------------------------------------------- #
# Captions
# --------------------------------------------------------------------------- #


def split_cues(text: str, limit: int = MAX_CUE_CHARS) -> list[str]:
    """Split narration into caption-sized chunks on sentence, then word boundaries."""
    sentences = [s.strip() for s in re.split(r"(?<=[.!?])\s+", " ".join(text.split())) if s.strip()]
    cues: list[str] = []
    for sentence in sentences:
        current = ""
        for word in sentence.split(" "):
            candidate = f"{current} {word}".strip()
            if current and len(candidate) > limit:
                cues.append(current)
                current = word
            else:
                current = candidate
        if current:
            cues.append(current)
    return cues


def build_cues(slides: Sequence[dict[str, Any]]) -> list[tuple[float, float, str]]:
    """Timed cues spread across each slide's spoken span by character count."""
    cues: list[tuple[float, float, str]] = []
    for slide in slides:
        pieces = split_cues(str(slide["narration"]))
        total = sum(len(p) for p in pieces) or 1
        cursor = float(slide["start_s"])
        for piece in pieces:
            length = float(slide["duration_s"]) * len(piece) / total
            cues.append((cursor, cursor + length, piece))
            cursor += length
    return cues


def _stamp(seconds: float, sep: str) -> str:
    millis = int(round(seconds * 1000))
    hours, rest = divmod(millis, 3_600_000)
    minutes, rest = divmod(rest, 60_000)
    secs, ms = divmod(rest, 1000)
    return f"{hours:02d}:{minutes:02d}:{secs:02d}{sep}{ms:03d}"


def render_srt(cues: Sequence[tuple[float, float, str]]) -> str:
    blocks = [
        f"{i}\n{_stamp(a, ',')} --> {_stamp(b, ',')}\n{text}\n"
        for i, (a, b, text) in enumerate(cues, start=1)
    ]
    return "\n".join(blocks)


def render_vtt(cues: Sequence[tuple[float, float, str]]) -> str:
    blocks = [f"{_stamp(a, '.')} --> {_stamp(b, '.')}\n{text}\n" for a, b, text in cues]
    return "WEBVTT\n\n" + "\n".join(blocks)


# --------------------------------------------------------------------------- #
# Engines
# --------------------------------------------------------------------------- #

Synth = Callable[[str, Path], None]


def lazy_import(module: str, install_hint: str) -> Any:
    try:
        return importlib.import_module(module)
    except ImportError:
        raise ToolError(f"python module '{module}' is not installed; {install_hint}", EXIT_USAGE)


def _kokoro_paths(model: str | None, voices: str | None) -> tuple[Path, Path]:
    cache = Path.home() / ".cache" / "kokoro-onnx"
    model_path = Path(model or os.environ.get("KOKORO_MODEL") or cache / KOKORO_MODEL_NAME)
    voices_path = Path(voices or os.environ.get("KOKORO_VOICES") or cache / KOKORO_VOICES_NAME)
    return model_path, voices_path


def kokoro_unavailable(model: str | None, voices: str | None) -> str | None:
    """Why Kokoro cannot run, or None when it can."""
    for module in ("kokoro_onnx", "soundfile", "onnxruntime"):
        try:
            importlib.import_module(module)
        except ImportError:
            return (
                f"python module '{module}' is missing "
                "(run with: uv run --with kokoro-onnx --with soundfile python3 <script>)"
            )
    model_path, voices_path = _kokoro_paths(model, voices)
    for path in (model_path, voices_path):
        if not path.is_file():
            return (
                f"Kokoro model file not found: {path} "
                "(set --kokoro-model/--kokoro-voices or KOKORO_MODEL/KOKORO_VOICES)"
            )
    return None


def make_kokoro(voice: str, model: str | None, voices: str | None, speed: float) -> Synth:
    reason = kokoro_unavailable(model, voices)
    if reason:
        raise ToolError(f"kokoro engine unavailable: {reason}", EXIT_USAGE)
    kokoro_mod = lazy_import("kokoro_onnx", "install kokoro-onnx")
    soundfile = lazy_import("soundfile", "install soundfile")
    model_path, voices_path = _kokoro_paths(model, voices)
    try:
        engine = kokoro_mod.Kokoro(str(model_path), str(voices_path))
    except Exception as exc:  # third-party loader errors are not a stable set
        raise ToolError(f"kokoro failed to initialize: {exc}")

    def synth(text: str, out: Path) -> None:
        try:
            samples, rate = engine.create(text, voice=voice, speed=speed, lang="en-us")
            soundfile.write(str(out), samples, int(rate), subtype="PCM_16")
        except Exception as exc:  # third-party synthesis errors are not a stable set
            raise ToolError(f"kokoro synthesis failed for {out.name}: {exc}")

    return synth


def piper_unavailable(model: str | None) -> str | None:
    if shutil.which("piper") is None:
        return "'piper' not found on PATH (install with: uv tool install piper-tts)"
    if not model:
        return "no Piper voice model (set --piper-model or PIPER_MODEL to a .onnx voice)"
    return None


def make_piper(model: str | None) -> Synth:
    reason = piper_unavailable(model)
    if reason:
        raise ToolError(f"piper engine unavailable: {reason}", EXIT_USAGE)
    binary = shutil.which("piper") or "piper"

    def synth(text: str, out: Path) -> None:
        argv = [binary, "--model", str(model), "--output_file", str(out)]
        try:
            proc = subprocess.run(
                argv, input=text, capture_output=True, text=True, timeout=HTTP_TIMEOUT_S
            )
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise ToolError(f"piper failed to run: {exc}")
        if proc.returncode != 0:
            tail = (proc.stderr or "").strip().splitlines()[-3:]
            raise ToolError(f"piper exited {proc.returncode}: {' | '.join(tail)}")

    return synth


def make_elevenlabs(voice: str | None) -> Synth:
    key = os.environ.get("ELEVENLABS_API_KEY", "").strip()
    if not key:
        raise ToolError(
            "ELEVENLABS_API_KEY is not set; export it (for example from Vault) or choose "
            "--engine kokoro|piper. ElevenLabs never falls back to a local engine.",
            EXIT_USAGE,
        )
    if not voice:
        raise ToolError(
            "elevenlabs needs a voice id: pass --voice or set 'voice' in deck.json", EXIT_USAGE
        )
    url = ELEVENLABS_URL.format(voice=urllib.parse.quote(voice, safe=""), rate=ELEVENLABS_RATE)

    def synth(text: str, out: Path) -> None:
        body = json.dumps({"text": text, "model_id": "eleven_multilingual_v2"}).encode()
        request = urllib.request.Request(
            url,
            data=body,
            method="POST",
            headers={
                "xi-api-key": key,
                "content-type": "application/json",
                "accept": "application/octet-stream",
            },
        )
        try:
            with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT_S) as response:
                pcm: bytes = response.read()
        except urllib.error.HTTPError as exc:
            raise ToolError(f"ElevenLabs request failed: HTTP {exc.code} {exc.reason}")
        except (urllib.error.URLError, OSError, TimeoutError) as exc:
            raise ToolError(f"ElevenLabs request failed: {exc}")
        if not pcm:
            raise ToolError("ElevenLabs returned no audio")
        try:
            with wave.open(str(out), "wb") as handle:
                handle.setnchannels(1)
                handle.setsampwidth(2)
                handle.setframerate(ELEVENLABS_RATE)
                handle.writeframes(pcm)
        except wave.Error as exc:
            raise ToolError(f"ElevenLabs audio could not be written as WAV: {exc}")

    return synth


def select_engine(args: argparse.Namespace, deck: dict[str, Any]) -> tuple[str, Synth]:
    deck_voice = deck.get("voice") if isinstance(deck.get("voice"), str) else None
    voice: str | None = args.voice or deck_voice
    piper_model: str | None = args.piper_model or os.environ.get("PIPER_MODEL")
    if args.engine == "kokoro":
        return "kokoro", make_kokoro(
            voice or KOKORO_DEFAULT_VOICE, args.kokoro_model, args.kokoro_voices, args.speed
        )
    if args.engine == "piper":
        return "piper", make_piper(piper_model or args.voice)
    if args.engine == "elevenlabs":
        return "elevenlabs", make_elevenlabs(voice)
    # auto: Kokoro, then Piper, else fail with both reasons.
    kokoro_why = kokoro_unavailable(args.kokoro_model, args.kokoro_voices)
    if kokoro_why is None:
        return "kokoro", make_kokoro(
            voice or KOKORO_DEFAULT_VOICE, args.kokoro_model, args.kokoro_voices, args.speed
        )
    piper_why = piper_unavailable(piper_model)
    if piper_why is None:
        return "piper", make_piper(piper_model)
    raise ToolError(
        "no local TTS engine available.\n"
        f"  kokoro: {kokoro_why}\n"
        f"  piper:  {piper_why}\n"
        "Install one (see references/toolchain-and-docker.md) or pass --dry-run.",
        EXIT_USAGE,
    )


# --------------------------------------------------------------------------- #
# Pipeline
# --------------------------------------------------------------------------- #


def write_text(path: Path, content: str) -> None:
    """Atomically replace ``path`` so a failed run never leaves a half-written file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.", suffix=".tmp")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(content)
        os.replace(tmp_name, path)
    except OSError:
        Path(tmp_name).unlink(missing_ok=True)
        raise


def run(args: argparse.Namespace) -> int:
    manifest = Path(args.manifest)
    deck = load_deck(manifest)
    slides: list[dict[str, Any]] = deck["slides"]
    out_dir = Path(args.out_dir)

    if args.dry_run and args.sync_manifest:
        raise ToolError("--sync-manifest cannot be combined with --dry-run (no audio exists)", EXIT_USAGE)

    synth: Synth | None = None
    engine_name = "dry-run"
    if not args.dry_run:
        engine_name, synth = select_engine(args, deck)
        out_dir.mkdir(parents=True, exist_ok=True)

    entries: list[dict[str, Any]] = []
    cursor = 0.0
    for slide in slides:
        text = " ".join(str(slide["narration"]).split())
        audio_path: Path | None = None
        if synth is None:
            duration = estimate_duration(text)
        else:
            audio_path = out_dir / f"{slide['id']}.wav"
            synth(text, audio_path)
            duration = wav_duration(audio_path)
        span = round(slide_span(deck, slide, duration), 3)
        entries.append(
            {
                "id": slide["id"],
                "narration": text,
                "audio_path": str(audio_path) if audio_path else None,
                "duration_s": duration,
                "padding_s": slide_padding(deck, slide),
                "start_s": round(cursor, 3),
                "end_s": round(cursor + span, 3),
            }
        )
        cursor += span

    report: dict[str, Any] = {
        "engine": engine_name,
        "dry_run": bool(args.dry_run),
        "manifest": str(manifest),
        "total_duration_s": round(cursor, 3),
        "slides": entries,
    }
    out_dir.mkdir(parents=True, exist_ok=True)
    write_text(out_dir / "audio-manifest.json", json.dumps(report, indent=2) + "\n")

    captions_dir = Path(args.captions_dir) if args.captions_dir else out_dir
    cues = build_cues(entries)
    write_text(captions_dir / "captions.srt", render_srt(cues))
    write_text(captions_dir / "captions.vtt", render_vtt(cues))

    if args.sync_manifest:
        for slide, entry in zip(slides, entries):
            slide["audio_path"] = entry["audio_path"]
            slide["duration_s"] = entry["duration_s"]
        write_text(manifest, json.dumps(deck, indent=2) + "\n")

    print(
        f"{engine_name}: {len(entries)} slides, {report['total_duration_s']:.1f}s total; "
        f"wrote {out_dir / 'audio-manifest.json'} and captions in {captions_dir}"
    )
    return EXIT_OK


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="tts_synthesize.py",
        description="Synthesize per-slide voiceover, audio-manifest.json and SRT/VTT captions "
        "from a lotan-video deck.json.",
        epilog="Exit codes: 0 ok, 1 synthesis failure, 2 usage error or missing tool/secret.",
    )
    parser.add_argument("--manifest", required=True, help="path to deck.json")
    parser.add_argument("--out-dir", required=True, help="directory for slide WAVs and audio-manifest.json")
    parser.add_argument("--engine", choices=ENGINES, default="auto", help="default: auto (Kokoro, then Piper)")
    parser.add_argument("--voice", help="voice id (Kokoro/ElevenLabs) or Piper model; overrides deck.json 'voice'")
    parser.add_argument("--captions-dir", help="where to write captions.srt/.vtt (default: --out-dir)")
    parser.add_argument("--sync-manifest", action="store_true", help="write audio_path and duration_s back into deck.json")
    parser.add_argument("--dry-run", action="store_true", help="estimate timing from word counts; no engine, no audio")
    parser.add_argument("--kokoro-model", help="Kokoro ONNX model file (env KOKORO_MODEL)")
    parser.add_argument("--kokoro-voices", help="Kokoro voices file (env KOKORO_VOICES)")
    parser.add_argument("--piper-model", help="Piper .onnx voice model (env PIPER_MODEL)")
    parser.add_argument("--speed", type=float, default=1.0, help="Kokoro speaking speed (default 1.0)")
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if not math.isfinite(args.speed) or args.speed <= 0:
        print("error: --speed must be a positive number", file=sys.stderr)
        return EXIT_USAGE
    try:
        return run(args)
    except ToolError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return exc.code
    except OSError as exc:
        print(f"error: {exc.strerror or exc}: {exc.filename or ''}".rstrip(": "), file=sys.stderr)
        return EXIT_FAILURE


if __name__ == "__main__":
    sys.exit(main())
