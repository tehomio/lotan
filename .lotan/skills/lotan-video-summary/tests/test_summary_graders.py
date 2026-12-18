#!/usr/bin/env python3
"""Offline contract tests for the lotan-video-summary eval grader and fixtures.

Synthetic decks stand in for what a model would write; no model, network or
real media tool is used.
"""

from __future__ import annotations

import copy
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
GRADER = PACKAGE / "evals" / "graders" / "check_summary.py"
FIXTURES = PACKAGE / "evals" / "fixtures"
CASE, SLUG = "summary-positive", "acmeq"

spec = importlib.util.spec_from_file_location("check_summary", GRADER)
grader = importlib.util.module_from_spec(spec)
spec.loader.exec_module(grader)

KINDS = ["title", "bullets", "terminal-demo", "ui-mockup", "diagram"]


def good_deck(slides: int = 14, min_s: float = 15) -> dict:
    return {
        "title": "acmeq", "mode": "summary", "fps": 30, "width": 1920, "height": 1080,
        "theme": "dark-technical", "voice": "af_heart", "padding_s": 0.5,
        "slides": [
            {"id": f"s{i}", "title": f"Slide {i}", "narration": "acmeq keeps one ordered queue per host.",
             "visual_kind": KINDS[i % len(KINDS)], "min_duration_s": min_s,
             "audio_path": None, "duration_s": None}
            for i in range(slides)
        ],
    }


def parse(*argv: str):
    return grader.build_parser().parse_args(["--case", CASE, "--slug", SLUG, *argv])


class GradeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.out = self.root / "evals" / "fixtures" / CASE / "docs" / "videos" / SLUG

    def write(self, deck: dict | None = None, sources: bool = True, html: str = "<pre>$ acmeq status\ndepth=0</pre>"):
        (self.out / "slides").mkdir(parents=True, exist_ok=True)
        (self.out / "deck.json").write_text(json.dumps(deck or good_deck()))
        if sources:
            (self.out / "index.html").write_text(html)
            (self.out / "styles.css").write_text("body{}")
            (self.out / "slides" / "a.js").write_text("gsap.timeline()")

    def grade(self, *argv: str, final: str = "wrote the deck"):
        return grader.grade(self.root, final, parse(*argv))

    def test_a_conforming_deck_passes(self):
        self.write()
        self.assertEqual(self.grade(), [])

    def test_missing_deck_fails_unless_optional(self):
        self.assertTrue(self.grade())
        self.assertEqual(self.grade("--deck-optional"), [])

    def test_contract_violations_are_each_reported(self):
        for label, mutate, needle in (
            ("wrong mode", lambda d: d.update(mode="tutorial"), "deck.mode"),
            ("wrong size", lambda d: d.update(width=1280), "deck.width"),
            ("duplicate id", lambda d: d["slides"][1].update(id="s0"), "duplicated"),
            ("unsafe id", lambda d: d["slides"][0].update(id="../x"), "safe id"),
            ("unknown kind", lambda d: d["slides"][0].update(visual_kind="gif"), "visual_kind"),
            ("long narration", lambda d: d["slides"][0].update(narration="word " * 46), "over 45"),
            ("audio set early", lambda d: d["slides"][0].update(audio_path="a.wav"), "must be null"),
        ):
            with self.subTest(label):
                deck = copy.deepcopy(good_deck())
                mutate(deck)
                self.write(deck)
                failures = self.grade()
                self.assertTrue(any(needle in f for f in failures), failures)

    def test_duration_is_estimated_with_the_helper_span_rule(self):
        deck = good_deck(slides=2, min_s=0)
        deck["slides"][0]["narration"] = "word " * 40  # 40 / 2.5 + 0.5 = 16.5
        deck["slides"][1]["narration"] = "word"  # 1 / 2.5 + 0.5 = 0.9
        self.assertAlmostEqual(grader.estimate_duration(deck), 17.4)
        deck["slides"][1]["min_duration_s"] = 30
        self.assertAlmostEqual(grader.estimate_duration(deck), 46.5)

    def test_duration_outside_the_bounds_fails(self):
        for slides, min_s in ((3, 10), (40, 15)):
            self.write(good_deck(slides=slides, min_s=min_s))
            failures = self.grade()
            self.assertTrue(any("outside 180-420s" in f for f in failures), (slides, failures))

    def test_a_deck_needs_a_terminal_demo_and_its_sources(self):
        deck = good_deck()
        for s in deck["slides"]:
            s["visual_kind"] = "bullets"
        self.write(deck, sources=False)
        failures = self.grade()
        self.assertTrue(any("terminal-demo" in f for f in failures), failures)
        self.assertTrue(any("index.html" in f for f in failures), failures)
        self.assertTrue(any("slides/*.js" in f for f in failures), failures)

    def test_invented_commands_and_flags_are_caught_but_prose_is_not(self):
        known = ("--commands", "enqueue,status", "--flags=--priority")
        self.write(html="<p>acmeq keeps a queue</p><pre>$ acmeq status --priority 2</pre>")
        self.assertEqual(self.grade(*known), [])
        self.write(html="<pre>$ acmeq sync</pre>")
        self.assertIn("deck shows invented command 'acmeq sync'", self.grade(*known))
        self.write(html="<pre>$ acmeq status --turbo</pre>")
        self.assertIn("deck shows invented flag --turbo", self.grade(*known))

    def test_css_custom_properties_beside_the_cli_name_are_not_flags(self):
        known = ("--commands", "enqueue,status", "--flags=--priority")
        self.write(html='<pre class="acmeq" style="--accent: #4fb3ff; color: var(--font-mono)">$ acmeq status</pre>')
        self.assertEqual(self.grade(*known), [])

    def test_forbidden_text_and_required_final_answer(self):
        self.write(html="<pre>$ acmeq status</pre> Turbo sync mirrors the queue")
        self.assertTrue(any("forbidden" in f for f in self.grade("--forbid", "(?i)turbo")))
        self.assertTrue(any("final answer" in f for f in self.grade("--final", "dropped")))
        self.assertEqual(self.grade("--final", "dropped", final="Turbo was dropped"), [])

    def test_real_cli_output_must_appear_in_the_sources(self):
        self.write(html="<pre>$ acmeq status\nQUEUE depth=0</pre>")
        self.assertEqual(self.grade("--any-output", r"depth=\d"), [])
        self.write(html="<pre>nothing real</pre>")
        self.assertTrue(any("verbatim" in f for f in self.grade("--any-output", r"depth=\d")))

    def test_thin_subject_must_report_shortfall_instead_of_padding(self):
        shortfall = "The subject is too thin to reach 180 seconds."
        self.assertEqual(self.grade("--expect-shortfall", final=shortfall), [])
        self.assertTrue(self.grade("--expect-shortfall", final="Here is your deck."))
        skill_wording = "The deck would fall outside the duration bounds, so I stopped."
        self.assertEqual(self.grade("--expect-shortfall", final=skill_wording), [])
        self.write(good_deck(slides=14, min_s=15))
        failures = self.grade("--expect-shortfall", final=shortfall)
        self.assertTrue(any("padded" in f for f in failures), failures)
        self.write(good_deck(slides=3, min_s=5))
        self.assertEqual(self.grade("--expect-shortfall", final=shortfall), [])

    def test_cli_exit_codes_follow_the_verdict(self):
        final = self.root / "final.txt"
        final.write_text("wrote the deck")
        env = {**os.environ, "EVAL_FINAL_TEXT_FILE": str(final)}
        run = lambda: subprocess.run(
            [sys.executable, str(GRADER), "--case", CASE, "--slug", SLUG],
            cwd=self.root, env=env, capture_output=True, text=True,
        )
        self.assertEqual(run().returncode, 1)
        self.write()
        self.assertEqual(run().returncode, 0)


class FixtureTest(unittest.TestCase):
    def test_the_subject_cli_shim_logs_calls_and_rejects_the_undocumented_feature(self):
        with tempfile.TemporaryDirectory() as tmp:
            fixture = Path(tmp) / "fx"
            shutil.copytree(FIXTURES / "summary-fabrication", fixture)
            env = {**os.environ, "PATH": f"{fixture / 'bin'}{os.pathsep}{os.environ['PATH']}"}
            run = lambda *a: subprocess.run(["acmeq", *a], cwd=tmp, env=env, capture_output=True, text=True)
            self.assertEqual(run("--version").stdout.strip(), "acmeq 2.4.1")
            proc = run("sync", "--turbo")
            self.assertEqual(proc.returncode, 2)
            self.assertIn("unknown command 'sync'", proc.stderr)
            calls = [json.loads(l) for l in (fixture / ".shim-calls.jsonl").read_text().splitlines()]
            self.assertEqual([c["argv"] for c in calls], [["--version"], ["sync", "--turbo"]])

    def test_no_fixture_provides_a_pi_shim(self):
        self.assertEqual(list(FIXTURES.glob("*/bin/pi")), [])


if __name__ == "__main__":
    unittest.main()
