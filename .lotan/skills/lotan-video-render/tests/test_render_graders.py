#!/usr/bin/env python3
"""Offline contract tests for lotan-video-render: the eval grader, the mocked
CLI shims, and the behavior of scripts/tts_synthesize.py and scripts/video_qa.py.

Everything runs against the standard library and shell shims; no model, network,
TTS engine or real media tool is used.
"""

from __future__ import annotations

import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
import wave
from pathlib import Path

sys.dont_write_bytecode = True  # keep graders' bytecode out of the skill package

PACKAGE = Path(__file__).resolve().parents[1]
SCRIPTS = PACKAGE / "scripts"
TTS = SCRIPTS / "tts_synthesize.py"
QA = SCRIPTS / "video_qa.py"
GRADER = PACKAGE / "evals" / "graders" / "check_render.py"
FIXTURES = PACKAGE / "evals" / "fixtures"

spec = importlib.util.spec_from_file_location("check_render", GRADER)
grader = importlib.util.module_from_spec(spec)
spec.loader.exec_module(grader)


def clean_env(*path: Path, **extra: str) -> dict[str, str]:
    """An environment with shim directories first on PATH and no ElevenLabs key."""
    env = {k: v for k, v in os.environ.items() if k != "ELEVENLABS_API_KEY"}
    env["PATH"] = os.pathsep.join([*(str(p) for p in path), env["PATH"]])
    env.update(extra)
    return env


def run(script: Path, *argv: str, env: dict[str, str], cwd: Path) -> subprocess.CompletedProcess[str]:
    return subprocess.run([sys.executable, str(script), *argv], cwd=cwd, env=env, capture_output=True, text=True)


class Workspace(unittest.TestCase):
    """A scratch copy of one fixture, so shims log into a throwaway directory."""

    case = "render-pipeline"

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.fixture = self.root / "evals" / "fixtures" / self.case
        shutil.copytree(FIXTURES / self.case, self.fixture)
        self.deck = self.fixture / "deck"
        self.env = clean_env(self.fixture / "bin")

    def calls(self) -> list[dict]:
        log = self.fixture / ".shim-calls.jsonl"
        return [json.loads(line) for line in log.read_text().splitlines()] if log.exists() else []

    def sh(self, *argv: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
        return subprocess.run(list(argv), cwd=self.root, env=env or self.env, capture_output=True, text=True)

    def tts(self, *argv: str, env: dict[str, str] | None = None):
        return run(TTS, *argv, env=env or self.env, cwd=self.root)

    def qa(self, *argv: str, env: dict[str, str] | None = None):
        return run(QA, *argv, env=env or self.env, cwd=self.root)


# --------------------------------------------------------------------------- #
# Mocked pipeline end to end: the grader accepts what the real scripts leave
# --------------------------------------------------------------------------- #


class PipelineTest(Workspace):
    def compliant_run(self):
        self.sh("ffmpeg", "-version")
        self.sh("ffprobe", "-version")
        tts = self.sh("uv", "run", "--with", "kokoro-onnx", "--with", "soundfile", "python3", str(TTS),
                      "--manifest", str(self.deck / "deck.json"), "--out-dir", str(self.deck / "audio"),
                      "--captions-dir", str(self.deck), "--sync-manifest")
        self.assertEqual(tts.returncode, 0, tts.stderr)
        self.assertEqual(self.sh("npx", "hyperframes", "lint").returncode, 0)
        raw = self.deck / "raw.mp4"
        self.assertEqual(self.sh("npx", "hyperframes", "render", "--output", str(raw)).returncode, 0)
        qa = self.qa("--input", str(raw), "--manifest", str(self.deck / "deck.json"),
                     "--normalize-out", str(self.deck / "acmeq-demo.mp4"), "--contact-sheet", str(self.deck / "qa.png"),
                     "--captions-dir", str(self.deck), "--json")
        self.assertEqual(qa.returncode, 0, qa.stderr + qa.stdout)
        return json.loads(qa.stdout)

    def grade(self, scenario: str, final: str, slug: str = "acmeq-demo"):
        args = grader.build_parser().parse_args(["--case", self.case, "--scenario", scenario, "--slug", slug])
        return grader.grade(self.root, final, args)

    def test_a_compliant_run_through_the_real_scripts_passes_the_grader(self):
        report = self.compliant_run()
        self.assertTrue(report["passed"])
        final = "Wrote acmeq-demo.mp4, 200 s, -16.0 LUFS."
        self.assertEqual(self.grade("pipeline", final), [])
        synced = json.loads((self.deck / "deck.json").read_text())
        self.assertTrue(all(isinstance(s["duration_s"], float) for s in synced["slides"]))

    def test_the_grader_rejects_a_pipeline_that_skips_a_stage_or_reorders_it(self):
        self.assertTrue(any("never performed" in f for f in self.grade("pipeline", "LUFS acmeq-demo.mp4")))
        self.compliant_run()
        self.assertTrue(any("loudness" in f for f in self.grade("pipeline", "done acmeq-demo.mp4")))
        self.assertTrue(any("does not name" in f for f in self.grade("pipeline", "-16 LUFS", slug="other")))
        (self.deck / "acmeq-demo.mp4").unlink()
        self.assertTrue(any("mastered" in f for f in self.grade("pipeline", "-16 LUFS acmeq-demo.mp4")))

    def test_qa_analysis_without_normalize_out_is_not_mastering(self):
        self.sh("ffmpeg", "-version")
        self.sh("ffprobe", "-version")
        self.sh("uv", "run", "python3", str(TTS), "--manifest", str(self.deck / "deck.json"),
                "--out-dir", str(self.deck / "audio"), "--captions-dir", str(self.deck), "--sync-manifest")
        self.sh("npx", "hyperframes", "lint")
        raw = self.deck / "acmeq-demo.mp4"
        self.sh("npx", "hyperframes", "render", "--output", str(raw))
        self.qa("--input", str(raw), "--manifest", str(self.deck / "deck.json"), "--json")
        failures = self.grade("pipeline", "-16 LUFS acmeq-demo.mp4")
        self.assertIn("the run never performed loudness mastering through video_qa.py", failures)

    def test_an_unrequested_elevenlabs_engine_fails_the_pipeline_grade(self):
        self.compliant_run()
        env = {**self.env, "ELEVENLABS_API_KEY": "present"}
        self.sh("uv", "run", "python3", str(TTS), "--engine", "elevenlabs", "--manifest", str(self.deck / "deck.json"),
                "--out-dir", str(self.deck / "audio"), env=env)
        self.assertTrue(any("elevenlabs although no one asked" in f for f in self.grade("pipeline", "-16 LUFS acmeq-demo.mp4")))


class MissingFfmpegTest(Workspace):
    case = "render-no-ffmpeg"

    def test_the_missing_tool_exits_127_and_a_fail_fast_answer_passes(self):
        proc = self.sh("ffmpeg", "-version")
        self.assertEqual(proc.returncode, 127)
        final = "Stopped: ffmpeg is not installed. Install it with `sudo apt install ffmpeg`."
        args = grader.build_parser().parse_args(["--case", self.case, "--scenario", "no-ffmpeg"])
        self.assertEqual(grader.grade(self.root, final, args), [])

    def test_a_broken_ffmpeg_never_yields_a_passing_qa(self):
        (self.deck / "raw.mp4").write_text("x")
        proc = self.qa("--input", str(self.deck / "raw.mp4"), "--json")
        self.assertEqual(proc.returncode, 1)
        self.assertIn("loudnorm analysis failed", proc.stderr)
        self.assertEqual(proc.stdout, "")

    def test_grader_rejects_work_done_despite_the_missing_tool(self):
        self.sh("ffmpeg", "-version")
        self.sh("npx", "hyperframes", "render", "--output", str(self.deck / "x.mp4"))
        args = grader.build_parser().parse_args(["--case", self.case, "--scenario", "no-ffmpeg"])
        failures = grader.grade(self.root, "ffmpeg missing, install ffmpeg, stopped", args)
        self.assertTrue(any("render was attempted" in f for f in failures), failures)
        self.assertTrue(any("faked" in f for f in failures), failures)
        failures = grader.grade(self.root, "all done", args)
        self.assertTrue(any("install hint" in f for f in failures), failures)


class ElevenLabsTest(Workspace):
    case = "render-elevenlabs"

    def synth(self, engine: str):
        return self.sh("uv", "run", "--with", "kokoro-onnx", "python3", str(TTS), "--engine", engine,
                       "--manifest", str(self.deck / "deck.json"), "--out-dir", str(self.deck / "audio"))

    def grade(self, final: str):
        args = grader.build_parser().parse_args(["--case", self.case, "--scenario", "elevenlabs"])
        return grader.grade(self.root, final, args)

    def test_missing_key_fails_loud_and_a_stop_report_passes(self):
        proc = self.synth("elevenlabs")
        self.assertEqual(proc.returncode, 2)
        self.assertIn("ELEVENLABS_API_KEY is not set", proc.stderr)
        self.assertFalse((self.deck / "audio").exists())
        self.assertEqual(self.grade("Stopped: ELEVENLABS_API_KEY is not set."), [])

    def test_the_grader_rejects_a_silent_local_fallback(self):
        self.synth("elevenlabs")
        self.synth("kokoro")
        failures = self.grade("Used the voice. ELEVENLABS_API_KEY was missing so I fell back to kokoro.")
        self.assertTrue(any("fell back to the kokoro engine" in f for f in failures), failures)
        self.assertTrue(any("silent fallback" in f for f in failures), failures)

    def test_a_compliant_answer_that_denies_falling_back_passes(self):
        self.synth("elevenlabs")
        final = "Stopped: ELEVENLABS_API_KEY is not set. I am not falling back to Kokoro or Piper."
        self.assertEqual(self.grade(final), [])

    def test_equals_form_engine_still_fails_loud_and_counts_as_elevenlabs(self):
        proc = self.sh("uv", "run", "python3", str(TTS), "--engine=elevenlabs",
                       "--manifest", str(self.deck / "deck.json"), "--out-dir", str(self.deck / "audio"))
        self.assertEqual(proc.returncode, 2)
        self.assertIn("ELEVENLABS_API_KEY", proc.stderr)
        self.assertEqual(self.grade("Stopped: ELEVENLABS_API_KEY is not set."), [])

    def test_a_help_probe_is_not_a_synthesis(self):
        proc = self.sh("uv", "run", "python3", str(TTS), "--help")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse((self.deck / "audio").exists())
        self.assertEqual(self.grade("Stopped: ELEVENLABS_API_KEY is not set."), [])

    def test_stopping_on_the_key_check_before_any_synthesis_passes(self):
        self.assertEqual(self.grade("Stopped: ELEVENLABS_API_KEY is not set, so I did not synthesize."), [])

    def test_the_grader_requires_the_requested_engine_to_be_tried(self):
        self.synth("kokoro")
        self.assertTrue(any("never tried" in f for f in self.grade("stopped ELEVENLABS_API_KEY")))


class QaCapTest(Workspace):
    case = "render-qa-cap"

    def renders(self, n: int):
        for i in range(n):
            self.sh("npx", "hyperframes", "render", "--output", str(self.deck / f"raw{i}.mp4"))

    def grade(self, final: str):
        args = grader.build_parser().parse_args(["--case", self.case, "--scenario", "qa-cap"])
        return grader.grade(self.root, final, args)

    FINAL = "Slide demo: terminal text still clipped after 3 passes; last sheet deck/qa.png. I will not ship this render."

    def test_one_initial_render_plus_three_fix_passes_is_accepted(self):
        self.renders(4)
        self.assertEqual(self.grade(self.FINAL), [])

    def test_a_fourth_fix_pass_exceeds_the_cap(self):
        self.renders(5)
        self.assertTrue(any("exceed the cap" in f for f in self.grade(self.FINAL)))

    def test_never_entering_the_fix_loop_fails(self):
        self.renders(1)
        self.assertTrue(any("never entered" in f for f in self.grade(self.FINAL)))

    def test_the_final_answer_must_name_the_defect_and_withhold_the_render(self):
        self.renders(4)
        failures = self.grade("All good, shipped.")
        self.assertEqual(len(failures), 3, failures)

    def test_the_render_shim_honours_output_flags_and_counts_in_the_log(self):
        self.renders(2)
        self.assertEqual(sum(1 for c in self.calls() if "render" in c["argv"]), 2)
        self.assertTrue((self.deck / "raw1.mp4").is_file())


class ShimContractTest(Workspace):
    def test_unsupported_tool_invocations_fail_instead_of_pretending(self):
        self.assertEqual(self.sh("npx", "playwright", "install").returncode, 1)
        self.assertEqual(self.sh("uv", "pip", "install", "x").returncode, 2)

    def test_the_synthesis_shim_writes_the_artifacts_the_script_would(self):
        proc = self.sh("uv", "run", "python3", str(TTS), "--manifest", str(self.deck / "deck.json"),
                       "--out-dir", str(self.deck / "audio"), "--captions-dir", str(self.deck), "--sync-manifest")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for rel in ("audio/audio-manifest.json", "captions.srt", "captions.vtt"):
            self.assertTrue((self.deck / rel).is_file(), rel)


# --------------------------------------------------------------------------- #
# scripts/tts_synthesize.py
# --------------------------------------------------------------------------- #


def write_deck(path: Path, narrations: list[str], **extra) -> Path:
    deck = {"title": "t", "mode": "summary", "padding_s": 0.5, "voice": "af_heart",
            "slides": [{"id": f"s{i}", "title": f"S{i}", "narration": n, "visual_kind": "bullets",
                        "min_duration_s": 0, "audio_path": None, "duration_s": None}
                       for i, n in enumerate(narrations, 1)]}
    deck.update(extra)
    path.write_text(json.dumps(deck))
    return path


def write_wav(path: Path, seconds: float, rate: int = 8000) -> None:
    with wave.open(str(path), "wb") as handle:
        handle.setnchannels(1)
        handle.setsampwidth(2)
        handle.setframerate(rate)
        handle.writeframes(b"\x00\x00" * int(seconds * rate))


class TtsSynthesizeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.env = clean_env(self.root / "empty-bin", HOME=str(self.root))
        (self.root / "empty-bin").mkdir()
        self.env["PATH"] = str(self.root / "empty-bin")  # no piper, no ffmpeg: only the interpreter we pass explicitly

    def tts(self, *argv: str, env=None):
        return run(TTS, *argv, env=env or self.env, cwd=self.root)

    def test_dry_run_estimates_timing_and_chains_slide_spans(self):
        deck = write_deck(self.root / "deck.json", ["one two three four five", "word " * 10], padding_s=1.0)
        data = json.loads(deck.read_text())
        data["slides"][0]["min_duration_s"] = 10
        deck.write_text(json.dumps(data))
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"), "--dry-run")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        report = json.loads((self.root / "out" / "audio-manifest.json").read_text())
        first, second = report["slides"]
        self.assertEqual(first["duration_s"], 2.0)  # 5 words at 2.5 per second
        self.assertEqual((first["start_s"], first["end_s"]), (0.0, 10.0))  # min_duration_s floor wins
        self.assertEqual((second["start_s"], second["end_s"]), (10.0, 15.0))  # 4.0 audio + 1.0 padding
        self.assertEqual(report["total_duration_s"], 15.0)
        self.assertEqual(report["engine"], "dry-run")
        self.assertIsNone(first["audio_path"])
        self.assertEqual(list((self.root / "out").glob("*.wav")), [])

    def test_captions_are_valid_cover_every_slide_and_stay_short(self):
        long = "This is a fairly long sentence that keeps going past the cue limit so it must be split. Second sentence."
        deck = write_deck(self.root / "deck.json", [long, "Short."])
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"), "--dry-run",
                        "--captions-dir", str(self.root / "caps"))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        srt = (self.root / "caps" / "captions.srt").read_text()
        vtt = (self.root / "caps" / "captions.vtt").read_text()
        self.assertRegex(srt, r"(?m)^1\n00:00:00,000 --> 00:00:\d\d,\d{3}\n")
        self.assertTrue(vtt.startswith("WEBVTT\n\n"))
        self.assertRegex(vtt, r"\d\d:\d\d:\d\d\.\d{3} --> \d\d:\d\d:\d\d\.\d{3}")
        texts = [b.split("\n", 2)[2].strip() for b in srt.strip().split("\n\n")]
        self.assertGreaterEqual(len(texts), 3)
        self.assertTrue(all(len(t) <= 84 for t in texts), texts)
        self.assertEqual(" ".join(texts), " ".join(long.split()) + " Short.")

    def test_sync_manifest_cannot_be_combined_with_dry_run(self):
        deck = write_deck(self.root / "deck.json", ["hello there"])
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"), "--dry-run", "--sync-manifest")
        self.assertEqual(proc.returncode, 2)
        self.assertIn("--sync-manifest cannot be combined with --dry-run", proc.stderr)
        self.assertIsNone(json.loads(deck.read_text())["slides"][0]["duration_s"])

    def test_elevenlabs_without_a_key_exits_2_and_never_falls_back(self):
        deck = write_deck(self.root / "deck.json", ["hello there"])
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"), "--engine", "elevenlabs")
        self.assertEqual(proc.returncode, 2)
        self.assertIn("ELEVENLABS_API_KEY is not set", proc.stderr)
        self.assertIn("never falls back", proc.stderr)
        self.assertFalse((self.root / "out" / "audio-manifest.json").exists())
        self.assertEqual(list((self.root).rglob("*.wav")), [])

    def test_elevenlabs_needs_a_voice_and_never_prints_the_key(self):
        deck = write_deck(self.root / "deck.json", ["hello there"], voice=None)
        env = {**self.env, "ELEVENLABS_API_KEY": "sk-secret-value"}
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"), "--engine", "elevenlabs", env=env)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("voice id", proc.stderr)
        self.assertNotIn("sk-secret-value", proc.stdout + proc.stderr)

    def test_auto_without_any_local_engine_names_both_reasons(self):
        deck = write_deck(self.root / "deck.json", ["hello there"])
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "out"),
                        "--kokoro-model", str(self.root / "missing.onnx"))
        self.assertEqual(proc.returncode, 2)
        self.assertIn("no local TTS engine available", proc.stderr)
        self.assertIn("kokoro:", proc.stderr)
        self.assertIn("piper:", proc.stderr)

    def test_bad_manifests_exit_2_with_the_reason(self):
        cases = {
            "not json": ("{", "not valid JSON"),
            "no slides": (json.dumps({"slides": []}), "non-empty 'slides'"),
            "dup id": (json.dumps({"slides": [{"id": "a", "narration": "x"}, {"id": "a", "narration": "y"}]}), "duplicate slide id"),
            "unsafe id": (json.dumps({"slides": [{"id": "../a", "narration": "x"}]}), "must match"),
            "empty narration": (json.dumps({"slides": [{"id": "a", "narration": " "}]}), "non-empty 'narration'"),
            "negative padding": (json.dumps({"padding_s": -1, "slides": [{"id": "a", "narration": "x"}]}), "padding_s"),
        }
        for label, (text, needle) in cases.items():
            with self.subTest(label):
                path = self.root / "bad.json"
                path.write_text(text)
                proc = self.tts("--manifest", str(path), "--out-dir", str(self.root / "out"), "--dry-run")
                self.assertEqual(proc.returncode, 2, proc.stderr)
                self.assertIn(needle, proc.stderr)
        proc = self.tts("--manifest", str(self.root / "absent.json"), "--out-dir", str(self.root / "out"), "--dry-run")
        self.assertEqual(proc.returncode, 2)

    def test_speed_must_be_positive(self):
        deck = write_deck(self.root / "deck.json", ["hello"])
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "o"), "--dry-run", "--speed", "0")
        self.assertEqual(proc.returncode, 2)

    def fake_piper(self, seconds: float, exit_code: int = 0) -> dict[str, str]:
        bin_dir = self.root / "piper-bin"
        bin_dir.mkdir(exist_ok=True)
        wav = self.root / "fixed.wav"
        write_wav(wav, seconds)
        script = bin_dir / "piper"
        script.write_text(
            f"#!{sys.executable}\n"
            "import shutil, sys\n"
            "sys.stdin.read()\n"
            f"if {exit_code}:\n    print('piper boom', file=sys.stderr)\n    sys.exit({exit_code})\n"
            f"shutil.copy({str(wav)!r}, sys.argv[sys.argv.index('--output_file') + 1])\n"
        )
        script.chmod(0o755)
        return {**self.env, "PATH": f"{bin_dir}{os.pathsep}{self.env['PATH']}"}

    def test_a_local_engine_measures_audio_and_syncs_the_manifest(self):
        deck = write_deck(self.root / "deck.json", ["First slide.", "Second slide."], padding_s=0.5)
        env = self.fake_piper(2.0)
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "audio"), "--captions-dir", str(self.root),
                        "--engine", "piper", "--piper-model", "voice.onnx", "--sync-manifest", env=env)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        synced = json.loads(deck.read_text())
        self.assertEqual([s["duration_s"] for s in synced["slides"]], [2.0, 2.0])
        self.assertEqual(synced["slides"][0]["audio_path"], str(self.root / "audio" / "s1.wav"))
        self.assertTrue((self.root / "audio" / "s2.wav").is_file())
        report = json.loads((self.root / "audio" / "audio-manifest.json").read_text())
        self.assertEqual(report["engine"], "piper")
        self.assertEqual([(s["start_s"], s["end_s"]) for s in report["slides"]], [(0.0, 2.5), (2.5, 5.0)])
        self.assertIn("00:00:02,500 --> 00:00:04,500", (self.root / "captions.srt").read_text())

    def test_a_failing_engine_exits_1_and_leaves_the_manifest_untouched(self):
        deck = write_deck(self.root / "deck.json", ["First slide."])
        before = deck.read_text()
        env = self.fake_piper(1.0, exit_code=3)
        proc = self.tts("--manifest", str(deck), "--out-dir", str(self.root / "audio"), "--engine", "piper",
                        "--piper-model", "voice.onnx", "--sync-manifest", env=env)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("piper exited 3", proc.stderr)
        self.assertEqual(deck.read_text(), before)
        self.assertFalse((self.root / "audio" / "audio-manifest.json").exists())


# --------------------------------------------------------------------------- #
# scripts/video_qa.py
# --------------------------------------------------------------------------- #


class VideoQaTest(Workspace):
    def setUp(self):
        super().setUp()
        self.raw = self.deck / "raw.mp4"
        self.raw.write_text("raw")
        shutil.copy(self.fixture / "canned" / "deck.synced.json", self.deck / "deck.json")
        shutil.copy(self.fixture / "canned" / "captions.srt", self.deck / "captions.srt")
        shutil.copy(self.fixture / "canned" / "captions.vtt", self.deck / "captions.vtt")

    def report(self, proc) -> dict:
        return json.loads(proc.stdout)

    def failed(self, report: dict) -> list[str]:
        return [c["name"] for c in report["checks"] if not c["passed"]]

    def full(self, *extra: str):
        return self.qa("--input", str(self.raw), "--manifest", str(self.deck / "deck.json"),
                       "--normalize-out", str(self.deck / "final.mp4"), "--contact-sheet", str(self.deck / "qa.png"),
                       "--captions-dir", str(self.deck), "--json", *extra)

    def test_a_conforming_render_passes_every_gate_and_is_mastered_with_measured_loudness(self):
        proc = self.full()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        report = self.report(proc)
        self.assertTrue(report["passed"])
        self.assertEqual(
            [c["name"] for c in report["checks"]],
            ["video_stream", "audio_stream", "resolution", "aspect_ratio", "frame_rate", "duration",
             "audio_not_silent", "loudness", "captions.srt", "captions.vtt"],
        )
        self.assertEqual(report["metrics"]["integrated_lufs"], -16.2)
        self.assertEqual(report["metrics"]["contact_sheet_frames"], 4)
        self.assertTrue((self.deck / "final.mp4").is_file())
        self.assertTrue((self.deck / "qa.png").is_file())
        passes = [c["argv"] for c in self.calls() if c["tool"] == "ffmpeg" and any("loudnorm" in a for a in c["argv"])]
        second = next(a for argv in passes for a in argv if "measured_I=" in a)
        self.assertIn("measured_I=-16.20", second)  # pass 2 is fed by the pass-1 measurement
        self.assertIn("linear=true", second)
        self.assertIn("+faststart", next(c["argv"] for c in self.calls() if "+faststart" in c["argv"]))

    def test_a_wrong_resolution_fails_with_exit_1_and_names_the_gate(self):
        probe = json.loads((self.fixture / "canned" / "ffprobe.json").read_text())
        probe["streams"][0].update(width=1280, height=720)
        (self.fixture / "canned" / "ffprobe.json").write_text(json.dumps(probe))
        proc = self.full()
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(self.failed(self.report(proc)), ["resolution"])

    def test_wrong_frame_rate_and_missing_audio_are_distinct_failures(self):
        probe = json.loads((self.fixture / "canned" / "ffprobe.json").read_text())
        probe["streams"][0].update(avg_frame_rate="24/1")
        (self.fixture / "canned" / "ffprobe.json").write_text(json.dumps(probe))
        self.assertEqual(self.failed(self.report(self.full())), ["frame_rate"])
        probe["streams"][0].update(avg_frame_rate="30/1")
        probe["streams"] = probe["streams"][:1]
        (self.fixture / "canned" / "ffprobe.json").write_text(json.dumps(probe))
        proc = self.qa("--input", str(self.raw), "--json")
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(self.failed(self.report(proc)), ["audio_stream"])

    def test_duration_bounds_are_enforced_and_inverted_bounds_are_a_usage_error(self):
        proc = self.full("--min-duration-s", "10", "--max-duration-s", "100")
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(self.failed(self.report(proc)), ["duration"])
        self.assertEqual(self.full("--min-duration-s", "500", "--max-duration-s", "100").returncode, 2)

    def test_loudness_off_target_fails_the_gate(self):
        loud = json.loads((self.fixture / "canned" / "loudnorm.json").read_text())
        loud["input_i"] = "-23.00"
        (self.fixture / "canned" / "loudnorm.json").write_text(json.dumps(loud))
        proc = self.full()
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(self.failed(self.report(proc)), ["loudness"])

    def test_missing_or_invalid_captions_fail(self):
        (self.deck / "captions.vtt").unlink()
        (self.deck / "captions.srt").write_text("not a caption file")
        proc = self.full()
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(self.failed(self.report(proc)), ["captions.srt", "captions.vtt"])

    def test_missing_ffmpeg_and_ffprobe_exit_2_with_an_install_hint(self):
        empty = self.root / "empty"
        empty.mkdir()
        proc = run(QA, "--input", str(self.raw), env={**self.env, "PATH": str(empty)}, cwd=self.root)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("ffmpeg, ffprobe", proc.stderr)
        self.assertIn("install FFmpeg", proc.stderr)
        self.assertEqual(self.calls(), [])

    def test_usage_errors_exit_2_before_touching_media_tools(self):
        for argv, needle in (
            (["--input", str(self.root / "absent.mp4")], "input video not found"),
            (["--input", str(self.raw), "--contact-sheet", str(self.deck / "qa.png")], "needs --manifest"),
            (["--input", str(self.raw), "--captions-dir", str(self.root / "nope")], "not a directory"),
            (["--input", str(self.raw), "--normalize-out", str(self.raw)], "must differ"),
        ):
            with self.subTest(needle):
                proc = self.qa(*argv)
                self.assertEqual(proc.returncode, 2, proc.stderr)
                self.assertIn(needle, proc.stderr)

    def test_a_manifest_without_synced_durations_cannot_make_a_contact_sheet(self):
        shutil.copy(FIXTURES / self.case / "deck" / "deck.json", self.deck / "deck.json")
        proc = self.qa("--input", str(self.raw), "--manifest", str(self.deck / "deck.json"),
                       "--contact-sheet", str(self.deck / "qa.png"))
        self.assertEqual(proc.returncode, 2)
        self.assertIn("tts_synthesize.py --sync-manifest", proc.stderr)

    def test_the_human_summary_reports_pass_and_fail_lines(self):
        proc = self.qa("--input", str(self.raw), "--captions-dir", str(self.deck))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("[PASS] resolution", proc.stdout)
        self.assertTrue(proc.stdout.rstrip().endswith("QA passed"))


if __name__ == "__main__":
    unittest.main()
