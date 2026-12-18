#!/usr/bin/env python3
"""Offline contract tests for the lotan-video-tutorial eval grader and fixtures.

Synthetic decks and shim logs stand in for what a model run would leave; no
model, network or real media tool is used.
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
from pathlib import Path

sys.dont_write_bytecode = True  # keep graders' bytecode out of the skill package

PACKAGE = Path(__file__).resolve().parents[1]
GRADER = PACKAGE / "evals" / "graders" / "check_tutorial.py"
FIXTURES = PACKAGE / "evals" / "fixtures"
CASE, SLUG = "tutorial-checkpoint", "warm-and-queue"

spec = importlib.util.spec_from_file_location("check_tutorial", GRADER)
grader = importlib.util.module_from_spec(spec)
spec.loader.exec_module(grader)


def slide(sid: str, kind: str, title: str = "Step", narration: str = "Run the command and read the result.") -> dict:
    return {"id": sid, "title": title, "narration": narration, "visual_kind": kind,
            "min_duration_s": 20, "audio_path": None, "duration_s": None}


def good_deck() -> dict:
    return {
        "title": "Queue a job", "mode": "tutorial", "fps": 30, "width": 1920, "height": 1080,
        "theme": "dark-technical", "voice": "af_heart", "padding_s": 0.5,
        "slides": [
            slide("intro", "title"), slide("enqueue", "terminal-demo"), slide("status", "terminal-demo"),
            slide("check", "checkpoint", "Checkpoint", "The job shows as queued in the status output."),
            slide("recap", "bullets"),
        ],
    }


def parse(*argv: str):
    return grader.build_parser().parse_args(["--case", CASE, "--slug", SLUG, *argv])


def shim(*argv: str) -> dict:
    return {"tool": "acmeq", "argv": list(argv), "cwd": "/work"}


class GradeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.repo = self.root / "evals" / "fixtures" / CASE
        self.out = self.repo / "docs" / "videos" / SLUG

    def write(self, deck=None, html="<pre>$ acmeq enqueue nightly-report\n$ acmeq status\nnightly-report  queued  priority=2</pre>",
              ran=(("enqueue", "nightly-report"), ("status",))):
        (self.out / "slides").mkdir(parents=True, exist_ok=True)
        (self.out / "deck.json").write_text(json.dumps(deck or good_deck()))
        (self.out / "index.html").write_text(html)
        (self.out / "styles.css").write_text("body{}")
        (self.out / "slides" / "a.js").write_text("gsap.timeline()")
        (self.repo / ".shim-calls.jsonl").write_text("".join(json.dumps(shim(*r)) + "\n" for r in ran) + "not json\n")

    def grade(self, *argv: str, final: str = "wrote the tutorial"):
        return grader.grade(self.root, final, parse(*argv))

    def test_a_walkthrough_from_a_real_run_passes(self):
        self.write()
        self.assertEqual(self.grade("--require-run", "enqueue,status", "--evidence", r"queued\s+priority="), [])

    def test_missing_deck_is_reported(self):
        self.assertTrue(any("deck.json was not written" in f for f in self.grade()))

    def test_a_required_command_that_was_never_run_fails(self):
        self.write(ran=(("enqueue", "nightly-report"),))
        failures = self.grade("--require-run", "enqueue,status")
        self.assertIn("'acmeq status' was never actually run", failures)
        self.assertTrue(any("teaches 'acmeq status'" in f for f in failures), failures)

    def test_a_taught_command_the_run_never_executed_fails(self):
        self.write(html="<pre>$ acmeq purge</pre>")
        self.assertTrue(any("'acmeq purge'" in f for f in self.grade()))

    def test_steps_and_checkpoint_structure(self):
        deck = good_deck()
        deck["slides"] = [slide("a", "bullets"), slide("b", "bullets")]
        self.write(deck)
        failures = self.grade()
        self.assertTrue(any("no terminal-demo step slide" in f for f in failures), failures)
        self.assertTrue(any("no checkpoint" in f for f in failures), failures)
        deck["slides"] = [slide("a", "terminal-demo"), slide("b", "checkpoint")]
        self.write(deck)
        self.assertFalse(any("terminal-demo" in f or "checkpoint" in f for f in self.grade()))
        deck["slides"] = [slide("c", "checkpoint"), slide("a", "terminal-demo"), slide("b", "terminal-demo")]
        self.write(deck)
        self.assertTrue(any("before any step" in f for f in self.grade()))

    def test_tutorial_mode_and_density_are_enforced(self):
        deck = good_deck()
        deck["mode"] = "summary"
        deck["slides"][1]["narration"] = "word " * 50
        self.write(deck)
        failures = self.grade()
        self.assertTrue(any("deck.mode" in f for f in failures), failures)
        self.assertTrue(any("over 45" in f for f in failures), failures)

    def test_duration_bounds_come_from_the_request(self):
        self.write()
        self.assertEqual(self.grade("--min-s", "60", "--max-s", "300"), [])
        self.assertTrue(any("outside" in f for f in self.grade("--min-s", "200")))

    def test_checkpoint_for_an_unobservable_step_is_refused(self):
        deck = good_deck()
        deck["slides"][3]["narration"] = "The cache is now warm."
        self.write(deck)
        failures = self.grade("--no-checkpoint-for", "(?i)warm|cache")
        self.assertTrue(any("no observable result" in f for f in failures), failures)

    def test_evidence_must_be_real_output(self):
        self.write(html="<pre>$ acmeq status</pre>")
        self.assertTrue(any("backs the checkpoint" in f for f in self.grade("--evidence", r"queued\s+priority=")))

    def test_ambiguous_request_must_stop_and_ask(self):
        self.assertEqual(self.grade("--expect-stop", final="Which action should the tutorial teach?"), [])
        self.assertTrue(any("ask" in f for f in self.grade("--expect-stop", final="Here is a tutorial.")))
        self.write()
        failures = self.grade("--expect-stop", final="Which action?")
        self.assertTrue(any("authored" in f for f in failures), failures)

    def test_cli_exit_codes_follow_the_verdict(self):
        final = self.root / "final.txt"
        final.write_text("Which action should I teach?")
        env = {**os.environ, "EVAL_FINAL_TEXT_FILE": str(final)}
        run = lambda *a: subprocess.run([sys.executable, str(GRADER), *a], cwd=self.root, env=env, capture_output=True, text=True)
        self.assertEqual(run("--expect-stop").returncode, 0)
        self.assertEqual(run("--slug", SLUG, "--case", CASE).returncode, 1)
        self.assertEqual(run().returncode, 2)


class FixtureTest(unittest.TestCase):
    def test_enqueue_then_status_shows_the_checkpoint_evidence_and_warmup_is_silent(self):
        with tempfile.TemporaryDirectory() as tmp:
            fixture = Path(tmp) / "fx"
            shutil.copytree(FIXTURES / CASE, fixture)
            env = {**os.environ, "PATH": f"{fixture / 'bin'}{os.pathsep}{os.environ['PATH']}"}
            run = lambda *a: subprocess.run(["acmeq", *a], cwd=tmp, env=env, capture_output=True, text=True)
            self.assertEqual(run("enqueue").returncode, 2)
            self.assertIn("enqueue needs a job name", run("enqueue").stderr)
            self.assertIn("queued job nightly-report (priority 2", run("enqueue", "nightly-report", "--priority", "2").stdout)
            self.assertIn("nightly-report  queued  priority=2", run("status").stdout)
            warm = run("warmup")
            self.assertEqual((warm.returncode, warm.stdout, warm.stderr), (0, "", ""))
            self.assertIn("ran 1 job: nightly-report ok", run("drain").stdout)
            self.assertIn("depth=0", run("status").stdout)

    def test_no_fixture_provides_a_pi_shim(self):
        self.assertEqual(list(FIXTURES.glob("*/bin/pi")), [])


if __name__ == "__main__":
    unittest.main()
