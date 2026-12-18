#!/usr/bin/env python3
"""Master and validate a rendered lotan-video MP4 with ffmpeg and ffprobe.

Optionally loudness-normalizes the render (two-pass ``loudnorm`` to -16 LUFS,
video stream copied, ``+faststart``), then probes the result and enforces hard
invariants: video and audio streams, resolution, 16:9 aspect, frame rate,
duration bounds, non-silent audio, integrated loudness, and valid captions.
Optionally tiles one midpoint frame per slide into a contact-sheet PNG for
multimodal visual review. Emits a JSON report (``--json``) or a readable
summary.

Standard library only; shells out to ``ffmpeg`` and ``ffprobe``. Invoke with an
explicit interpreter (``python3``); skill payload archives drop execute bits.

Exit codes: 0 every check passed, 1 a check failed, 2 usage error or missing
tool/input.
"""

from __future__ import annotations

import argparse
import json
import math
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Sequence

EXIT_OK, EXIT_FAILED, EXIT_USAGE = 0, 1, 2

TARGET_LUFS, TARGET_TP, TARGET_LRA = -16.0, -1.5, 11.0
LUFS_TOLERANCE = 1.5
SILENCE_FLOOR_DB = -50.0
FPS_TOLERANCE = 0.5
ASPECT = 16 / 9
ASPECT_TOLERANCE = 0.01
DEFAULT_MIN_S, DEFAULT_MAX_S = 180.0, 420.0
DEFAULT_PADDING_S = 0.5
THUMB_W, THUMB_H = 480, 270
SHEET_COLUMNS = 4
FFMPEG_TIMEOUT_S = 1800
SAFE_LABEL = re.compile(r"[^A-Za-z0-9_-]")

INSTALL_HINT = (
    "install FFmpeg (includes ffprobe): apt install ffmpeg | brew install ffmpeg; "
    "see references/toolchain-and-docker.md"
)


class ToolError(Exception):
    """A controlled failure: printed to stderr, no traceback, nonzero exit."""

    def __init__(self, message: str, code: int = EXIT_USAGE) -> None:
        super().__init__(message)
        self.code = code


# --------------------------------------------------------------------------- #
# Process helpers
# --------------------------------------------------------------------------- #


def require_tools() -> tuple[str, str]:
    found = {name: shutil.which(name) for name in ("ffmpeg", "ffprobe")}
    missing = [name for name, path in found.items() if path is None]
    if missing:
        raise ToolError(f"missing required tool(s) on PATH: {', '.join(missing)}; {INSTALL_HINT}")
    return str(found["ffmpeg"]), str(found["ffprobe"])


def run_cmd(argv: Sequence[str]) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            list(argv), capture_output=True, text=True, timeout=FFMPEG_TIMEOUT_S, check=False
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise ToolError(f"{Path(argv[0]).name} could not run: {exc}", EXIT_FAILED)


def tail(text: str, lines: int = 4) -> str:
    return " | ".join(text.strip().splitlines()[-lines:])


def probe(ffprobe: str, path: Path) -> dict[str, Any]:
    proc = run_cmd(
        [ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", str(path)]
    )
    if proc.returncode != 0:
        raise ToolError(f"ffprobe failed on {path}: {tail(proc.stderr)}", EXIT_FAILED)
    try:
        data = json.loads(proc.stdout)
    except json.JSONDecodeError:
        raise ToolError(f"ffprobe returned unparseable output for {path}", EXIT_FAILED)
    if not isinstance(data, dict):
        raise ToolError(f"ffprobe returned unexpected output for {path}", EXIT_FAILED)
    return data


def parse_ratio(value: object) -> float | None:
    """Parse ffprobe ratios such as '30/1', '16:9', or '0/0' (unknown -> None)."""
    if not isinstance(value, str):
        return None
    match = re.fullmatch(r"\s*([\d.]+)\s*[:/]\s*([\d.]+)\s*", value)
    if not match:
        return None
    num, den = float(match.group(1)), float(match.group(2))
    return num / den if den else None


def to_float(value: object) -> float | None:
    try:
        result = float(str(value))
    except ValueError:
        return None
    return result if math.isfinite(result) else None


# --------------------------------------------------------------------------- #
# Loudness
# --------------------------------------------------------------------------- #


def loudnorm_json(ffmpeg: str, path: Path, extra: str = "") -> dict[str, str]:
    """Run a loudnorm analysis pass and return the JSON block ffmpeg prints on stderr."""
    flt = f"loudnorm=I={TARGET_LUFS}:TP={TARGET_TP}:LRA={TARGET_LRA}{extra}:print_format=json"
    proc = run_cmd([ffmpeg, "-hide_banner", "-nostats", "-i", str(path), "-vn", "-af", flt, "-f", "null", "-"])
    if proc.returncode != 0:
        raise ToolError(f"loudnorm analysis failed: {tail(proc.stderr)}", EXIT_FAILED)
    blocks = re.findall(r"\{[^{}]*\}", proc.stderr, re.DOTALL)
    if not blocks:
        raise ToolError("loudnorm analysis printed no measurements (does the file have audio?)", EXIT_FAILED)
    try:
        parsed = json.loads(blocks[-1])
    except json.JSONDecodeError:
        raise ToolError("loudnorm analysis printed malformed measurements", EXIT_FAILED)
    return {str(k): str(v) for k, v in parsed.items()}


def normalize(ffmpeg: str, source: Path, dest: Path) -> None:
    m = loudnorm_json(ffmpeg, source)
    keys = ("input_i", "input_tp", "input_lra", "input_thresh", "target_offset")
    if any(to_float(m.get(k)) is None for k in keys):
        raise ToolError("cannot normalize: loudness measurement is silent or incomplete", EXIT_FAILED)
    flt = (
        f"loudnorm=I={TARGET_LUFS}:TP={TARGET_TP}:LRA={TARGET_LRA}"
        f":measured_I={m['input_i']}:measured_TP={m['input_tp']}:measured_LRA={m['input_lra']}"
        f":measured_thresh={m['input_thresh']}:offset={m['target_offset']}:linear=true"
    )
    dest.parent.mkdir(parents=True, exist_ok=True)
    proc = run_cmd(
        [
            ffmpeg, "-hide_banner", "-nostats", "-y", "-i", str(source),
            "-map", "0:v:0", "-map", "0:a:0", "-c:v", "copy",
            "-af", flt, "-c:a", "aac", "-b:a", "192k", "-ar", "48000",
            "-movflags", "+faststart", str(dest),
        ]
    )  # fmt: skip
    if proc.returncode != 0:
        raise ToolError(f"loudness normalization failed: {tail(proc.stderr)}", EXIT_FAILED)


def mean_volume_db(ffmpeg: str, path: Path) -> float | None:
    proc = run_cmd([ffmpeg, "-hide_banner", "-nostats", "-i", str(path), "-vn", "-af", "volumedetect", "-f", "null", "-"])
    match = re.search(r"mean_volume:\s*(-?[\d.]+|-inf)\s*dB", proc.stderr)
    return to_float(match.group(1)) if match else None


# --------------------------------------------------------------------------- #
# Checks
# --------------------------------------------------------------------------- #


def check(name: str, passed: bool, expected: object, actual: object, detail: str = "") -> dict[str, Any]:
    result: dict[str, Any] = {"name": name, "passed": bool(passed), "expected": expected, "actual": actual}
    if detail:
        result["detail"] = detail
    return result


def validate_srt(text: str) -> str | None:
    if not re.search(r"^\d+\s*\n\d\d:\d\d:\d\d,\d{3} --> \d\d:\d\d:\d\d,\d{3}", text, re.MULTILINE):
        return "no SRT cue (index line + 'HH:MM:SS,mmm --> HH:MM:SS,mmm') found"
    return None


def validate_vtt(text: str) -> str | None:
    if not text.lstrip("\ufeff").startswith("WEBVTT"):
        return "missing WEBVTT header"
    if not re.search(r"\d\d:\d\d:\d\d\.\d{3} --> \d\d:\d\d:\d\d\.\d{3}", text):
        return "no VTT cue timing line found"
    return None


def caption_checks(directory: Path) -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    for filename, validator in (("captions.srt", validate_srt), ("captions.vtt", validate_vtt)):
        path = directory / filename
        try:
            text = path.read_text(encoding="utf-8")
        except OSError:
            out.append(check(filename, False, "non-empty valid file", "missing or unreadable"))
            continue
        problem = "empty file" if not text.strip() else validator(text)
        out.append(check(filename, problem is None, "non-empty valid file", "valid" if problem is None else problem))
    return out


def stream_checks(info: dict[str, Any], args: argparse.Namespace) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    streams: list[dict[str, Any]] = [s for s in info.get("streams", []) if isinstance(s, dict)]
    video = next((s for s in streams if s.get("codec_type") == "video"), None)
    audio = next((s for s in streams if s.get("codec_type") == "audio"), None)
    fmt = info.get("format") if isinstance(info.get("format"), dict) else {}
    duration = to_float(fmt.get("duration")) or (to_float(video.get("duration")) if video else None)
    metrics: dict[str, Any] = {"duration_s": duration}
    checks = [
        check("video_stream", video is not None, "present", "present" if video else "absent"),
        check("audio_stream", audio is not None, "present", "present" if audio else "absent"),
    ]
    if video:
        width, height = video.get("width"), video.get("height")
        dar = parse_ratio(video.get("display_aspect_ratio")) or (
            width / height if isinstance(width, int) and isinstance(height, int) and height else None
        )
        fps = parse_ratio(video.get("avg_frame_rate")) or parse_ratio(video.get("r_frame_rate"))
        metrics.update(
            {"width": width, "height": height, "display_aspect_ratio": dar, "fps": fps,
             "video_codec": video.get("codec_name")}
        )  # fmt: skip
        checks.append(check("resolution", (width, height) == (args.width, args.height),
                            f"{args.width}x{args.height}", f"{width}x{height}"))  # fmt: skip
        checks.append(check("aspect_ratio", dar is not None and abs(dar - ASPECT) <= ASPECT_TOLERANCE,
                            "16:9", None if dar is None else round(dar, 4)))  # fmt: skip
        checks.append(check("frame_rate", fps is not None and abs(fps - args.fps) <= FPS_TOLERANCE,
                            f"{args.fps} +/- {FPS_TOLERANCE}", None if fps is None else round(fps, 3)))  # fmt: skip
    if audio:
        metrics["audio_codec"] = audio.get("codec_name")
    in_bounds = duration is not None and args.min_duration_s <= duration <= args.max_duration_s
    checks.append(check("duration", in_bounds, f"{args.min_duration_s}-{args.max_duration_s}s",
                        None if duration is None else round(duration, 3)))  # fmt: skip
    return checks, metrics


# --------------------------------------------------------------------------- #
# Contact sheet
# --------------------------------------------------------------------------- #


def slide_midpoints(manifest: Path) -> list[tuple[str, float]]:
    """Midpoint timestamp per slide, using the same span rule as tts_synthesize.py."""
    try:
        deck = json.loads(manifest.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise ToolError(f"cannot read manifest {manifest}: {exc}")
    slides = deck.get("slides") if isinstance(deck, dict) else None
    if not isinstance(slides, list) or not slides:
        raise ToolError(f"manifest {manifest} needs a non-empty 'slides' array")
    default_pad = to_float(deck.get("padding_s") if isinstance(deck, dict) else None)
    if default_pad is None:
        default_pad = DEFAULT_PADDING_S
    points: list[tuple[str, float]] = []
    cursor = 0.0
    for index, slide in enumerate(slides, start=1):
        audio = to_float(slide.get("duration_s") if isinstance(slide, dict) else None)
        if audio is None:
            raise ToolError(f"slides[{index - 1}] has no numeric duration_s; run tts_synthesize.py --sync-manifest first")
        pad = to_float(slide.get("padding_s"))
        if pad is None:
            pad = default_pad
        span = max(to_float(slide.get("min_duration_s")) or 0.0, audio + pad)
        label = SAFE_LABEL.sub("", str(slide.get("id", index))) or str(index)
        points.append((f"{index:02d} {label}", cursor + span / 2))
        cursor += span
    return points


def contact_sheet(ffmpeg: str, video: Path, manifest: Path, dest: Path) -> int:
    points = slide_midpoints(manifest)
    columns = min(SHEET_COLUMNS, len(points))
    rows = math.ceil(len(points) / columns)
    scale = f"scale={THUMB_W}:{THUMB_H}:force_original_aspect_ratio=decrease,pad={THUMB_W}:{THUMB_H}:(ow-iw)/2:(oh-ih)/2"
    dest.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="video-qa-") as tmp:
        for i, (label, ts) in enumerate(points, start=1):
            frame = Path(tmp) / f"frame_{i:04d}.png"
            labelled = f"{scale},drawtext=text='{label}':x=8:y=8:fontsize=20:fontcolor=white:box=1:boxcolor=black@0.6"
            for vf in (labelled, scale):  # drawtext needs libfreetype; fall back to unlabelled
                proc = run_cmd([ffmpeg, "-hide_banner", "-nostats", "-y", "-ss", f"{ts:.3f}", "-i", str(video),
                                "-frames:v", "1", "-vf", vf, str(frame)])  # fmt: skip
                if proc.returncode == 0 and frame.is_file():
                    break
            else:
                raise ToolError(f"frame extraction failed at {ts:.1f}s: {tail(proc.stderr)}", EXIT_FAILED)
        proc = run_cmd([ffmpeg, "-hide_banner", "-nostats", "-y", "-framerate", "1",
                        "-i", str(Path(tmp) / "frame_%04d.png"),
                        "-vf", f"tile={columns}x{rows}:padding=4:margin=4", "-frames:v", "1", str(dest)])  # fmt: skip
        if proc.returncode != 0:
            raise ToolError(f"contact-sheet tiling failed: {tail(proc.stderr)}", EXIT_FAILED)
    return len(points)


# --------------------------------------------------------------------------- #
# Entry point
# --------------------------------------------------------------------------- #


def run(args: argparse.Namespace) -> dict[str, Any]:
    ffmpeg, ffprobe = require_tools()
    source = Path(args.input)
    if not source.is_file():
        raise ToolError(f"input video not found: {source}")
    if args.min_duration_s > args.max_duration_s:
        raise ToolError("--min-duration-s must not exceed --max-duration-s")
    manifest = Path(args.manifest) if args.manifest else None
    if args.contact_sheet and manifest is None:
        raise ToolError("--contact-sheet needs --manifest for slide timings")
    if args.captions_dir and not Path(args.captions_dir).is_dir():
        raise ToolError(f"--captions-dir is not a directory: {args.captions_dir}")

    final = source
    normalized: str | None = None
    if args.normalize_out:
        final = Path(args.normalize_out)
        if final.resolve() == source.resolve():
            raise ToolError("--normalize-out must differ from --input")
        normalize(ffmpeg, source, final)
        normalized = str(final)

    checks, metrics = stream_checks(probe(ffprobe, final), args)
    has_audio = any(c["name"] == "audio_stream" and c["passed"] for c in checks)
    if has_audio:
        mean = mean_volume_db(ffmpeg, final)
        metrics["mean_volume_db"] = mean
        checks.append(check("audio_not_silent", mean is not None and mean > SILENCE_FLOOR_DB,
                            f"> {SILENCE_FLOOR_DB} dB", mean))  # fmt: skip
        lufs = to_float(loudnorm_json(ffmpeg, final).get("input_i"))
        metrics["integrated_lufs"] = lufs
        checks.append(check("loudness", lufs is not None and abs(lufs - TARGET_LUFS) <= LUFS_TOLERANCE,
                            f"{TARGET_LUFS} +/- {LUFS_TOLERANCE} LUFS", lufs))  # fmt: skip
    if args.captions_dir:
        checks.extend(caption_checks(Path(args.captions_dir)))

    sheet: str | None = None
    if args.contact_sheet and manifest is not None:
        count = contact_sheet(ffmpeg, final, manifest, Path(args.contact_sheet))
        sheet = args.contact_sheet
        metrics["contact_sheet_frames"] = count

    return {
        "passed": all(c["passed"] for c in checks),
        "input": str(source),
        "normalized": normalized,
        "checks": checks,
        "metrics": metrics,
        "contact_sheet": sheet,
    }


def print_summary(report: dict[str, Any]) -> None:
    for c in report["checks"]:
        print(f"[{'PASS' if c['passed'] else 'FAIL'}] {c['name']}: expected {c['expected']}, got {c['actual']}")
    if report["contact_sheet"]:
        print(f"contact sheet: {report['contact_sheet']}")
    print("QA " + ("passed" if report["passed"] else "FAILED"))


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="video_qa.py",
        description="Normalize loudness and validate a rendered lotan-video MP4 with ffmpeg/ffprobe.",
        epilog="Exit codes: 0 all checks passed, 1 a check failed, 2 usage error or missing tool/input.",
    )
    parser.add_argument("--input", required=True, help="rendered MP4 to check")
    parser.add_argument("--manifest", help="deck.json (slide timings; required for --contact-sheet)")
    parser.add_argument("--normalize-out", help="write a -16 LUFS H.264/AAC +faststart master here, then check it")
    parser.add_argument("--contact-sheet", help="write a per-slide midpoint contact-sheet PNG here")
    parser.add_argument("--captions-dir", help="directory holding captions.srt and captions.vtt to validate")
    parser.add_argument("--min-duration-s", type=float, default=DEFAULT_MIN_S, help=f"default {DEFAULT_MIN_S:g}")
    parser.add_argument("--max-duration-s", type=float, default=DEFAULT_MAX_S, help=f"default {DEFAULT_MAX_S:g}")
    parser.add_argument("--width", type=int, default=1920, help="expected width (default 1920)")
    parser.add_argument("--height", type=int, default=1080, help="expected height (default 1080)")
    parser.add_argument("--fps", type=float, default=30.0, help="expected frame rate (default 30)")
    parser.add_argument("--json", action="store_true", help="print the JSON report on stdout")
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        report = run(args)
    except ToolError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return exc.code
    except OSError as exc:
        print(f"error: {exc.strerror or exc}", file=sys.stderr)
        return EXIT_FAILED
    if args.json:
        print(json.dumps(report, indent=2))
    else:
        print_summary(report)
    return EXIT_OK if report["passed"] else EXIT_FAILED


if __name__ == "__main__":
    sys.exit(main())
