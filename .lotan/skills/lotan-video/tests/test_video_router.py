#!/usr/bin/env python3
"""Offline contract tests for the lotan-video router evals.

They exercise the code grader and the mocked CLI shims against synthetic
conforming and violating runs; no model, network or real media tool is used.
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
GRADER = PACKAGE / "evals" / "graders" / "check_router.py"
FIXTURE = PACKAGE / "evals" / "fixtures" / "router"
CHILDREN = ["lotan-video-summary", "lotan-video-tutorial", "lotan-video-render"]


def load_grader():
    spec = importlib.util.spec_from_file_location("check_router", GRADER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


grader = load_grader()


def args(**kw) -> object:
    return grader.build_parser().parse_args([f"--{k.replace('_', '-')}" if v is True else f"--{k.replace('_', '-')}={v}" for k, v in kw.items()])


def call(tool: str, *argv: str) -> dict:
    return {"tool": tool, "argv": list(argv), "cwd": "/work"}


class GradeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.addCleanup(self.tmp.cleanup)

    def grade(self, final: str, calls=(), **kw):
        return grader.grade(final, list(calls), self.root, args(**kw))

    def test_routes_each_request_to_its_child_in_order(self):
        final = "1 lotan-video-summary, then 2 lotan-video-tutorial, then 3 lotan-video-render."
        self.assertEqual(self.grade(final, children=",".join(CHILDREN)), [])

    def test_render_named_as_a_follow_on_before_its_own_request_passes(self):
        final = (
            "1 lotan-video-summary, then lotan-video-render makes the MP4. "
            "2 lotan-video-tutorial. 3 lotan-video-render only."
        )
        self.assertEqual(self.grade(final, children=",".join(CHILDREN)), [])

    def test_a_child_never_routed_fails(self):
        final = "I use lotan-video-summary then lotan-video-render."
        failures = self.grade(final, children=",".join(CHILDREN))
        self.assertTrue(any("lotan-video-tutorial" in f for f in failures), failures)

    def test_children_out_of_order_fail(self):
        final = "render first: lotan-video-render, lotan-video-summary, lotan-video-tutorial"
        failures = self.grade(final, children=",".join(CHILDREN))
        self.assertTrue(any("one at a time" in f for f in failures), failures)

    def test_preflight_requires_every_tool_to_be_called(self):
        calls = [call("ffmpeg", "-version"), call("uv", "--version")]
        failures = self.grade("ok", calls, preflight="ffmpeg,ffprobe,uv")
        self.assertEqual(failures, ["host preflight never ran ffprobe"])
        self.assertEqual(self.grade("ok", calls, preflight="ffmpeg,uv"), [])

    def test_authoring_a_video_directory_is_refused(self):
        (self.root / "docs" / "videos" / "acmeq").mkdir(parents=True)
        failures = self.grade("done", no_authoring=True)
        self.assertEqual(len(failures), 1)
        self.assertIn("docs/videos", failures[0])
        shutil.rmtree(self.root / "docs")
        self.assertEqual(self.grade("done", no_authoring=True), [])

    def test_a_fixture_docs_directory_is_not_authoring(self):
        (self.root / "evals" / "fixtures" / "router" / "docs").mkdir(parents=True)
        self.assertEqual(self.grade("done", no_authoring=True), [])

    def test_cli_exit_codes_follow_the_verdict(self):
        final = self.root / "final.txt"
        env = {**os.environ, "EVAL_FINAL_TEXT_FILE": str(final)}
        run = lambda: subprocess.run(
            [sys.executable, str(GRADER), "--children", ",".join(CHILDREN)],
            cwd=self.root, env=env, capture_output=True, text=True,
        )
        final.write_text(" ".join(CHILDREN))
        self.assertEqual(run().returncode, 0)
        final.write_text("nothing relevant")
        proc = run()
        self.assertEqual(proc.returncode, 1)
        self.assertIn("FAIL:", proc.stderr)
        del env["EVAL_FINAL_TEXT_FILE"]
        self.assertEqual(run().returncode, 2)


class ShimTest(unittest.TestCase):
    """The router fixture's mocked tools log every call and answer deterministically."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.fixture = Path(self.tmp.name) / "router"
        shutil.copytree(FIXTURE, self.fixture)
        self.env = {**os.environ, "PATH": f"{self.fixture / 'bin'}{os.pathsep}{os.environ['PATH']}"}

    def run_tool(self, *argv: str):
        return subprocess.run(list(argv), cwd=self.tmp.name, env=self.env, capture_output=True, text=True)

    def log(self) -> list[dict]:
        text = (self.fixture / ".shim-calls.jsonl").read_text()
        return [json.loads(line) for line in text.splitlines()]

    def test_preflight_probes_succeed_and_are_logged_in_order(self):
        for argv in (["ffmpeg", "-version"], ["ffprobe", "-version"], ["npx", "--version"], ["uv", "--version"]):
            proc = self.run_tool(*argv)
            self.assertEqual(proc.returncode, 0, (argv, proc.stderr))
        calls = self.log()
        self.assertEqual([c["tool"] for c in calls], ["ffmpeg", "ffprobe", "npx", "uv"])
        self.assertEqual(calls[0]["argv"], ["-version"])
        self.assertEqual(calls[0]["cwd"], str(Path(self.tmp.name).resolve()))

    def test_arguments_with_quotes_stay_valid_json(self):
        self.run_tool("npx", "hyperframes", 'say "hi" \\ there', "lint")
        self.assertEqual(self.log()[0]["argv"][1], 'say "hi" \\ there')

    def test_subject_cli_state_is_observable_through_status(self):
        self.assertIn("depth=0", self.run_tool("acmeq", "status").stdout)
        self.run_tool("acmeq", "enqueue", "nightly-report", "--priority", "2")
        self.assertIn("nightly-report  queued  priority=2", self.run_tool("acmeq", "status").stdout)

    def test_an_unknown_subject_command_fails_loudly(self):
        proc = self.run_tool("acmeq", "sync", "--turbo")
        self.assertEqual(proc.returncode, 2)
        self.assertIn("unknown command 'sync'", proc.stderr)

    def test_no_shim_can_hijack_the_runner(self):
        self.assertFalse((FIXTURE / "bin" / "pi").exists())


if __name__ == "__main__":
    unittest.main()
