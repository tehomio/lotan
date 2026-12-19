#!/usr/bin/env python3
"""Contract tests for the mock CLI shim the evals of this skill put on PATH."""
import glob
import json
import os
import shutil
import subprocess
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def shim_source():
    found = sorted(glob.glob(os.path.join(PKG, "evals", "fixtures", "*", "bin", "lotan")))
    if not found:
        raise unittest.SkipTest("package has no shim")
    return found[0]


class ShimContract(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.mkdtemp(prefix="shim-")
        self.addCleanup(shutil.rmtree, self.work, True)
        scenario = os.path.join(self.work, "evals", "fixtures", "s")
        os.makedirs(os.path.join(scenario, "bin"))
        for tool in ("lotan", "mise"):
            dest = os.path.join(scenario, "bin", tool)
            shutil.copy(shim_source(), dest)
            os.chmod(dest, 0o755)
        self.scenario = scenario

    def responses(self, entries):
        with open(os.path.join(self.scenario, "responses.json"), "w", encoding="utf-8") as fh:
            json.dump({"responses": entries}, fh)

    def run_tool(self, tool, *args):
        return subprocess.run([os.path.join(self.scenario, "bin", tool), *args], cwd=self.work,
                              capture_output=True, text=True, check=False)

    def log(self):
        with open(os.path.join(self.work, ".shim-calls.jsonl"), encoding="utf-8") as fh:
            return [json.loads(line) for line in fh if line.strip()]

    def test_canned_answer_and_call_log(self):
        self.responses([{"match": "lotan skill audit", "stdout": "{}\n", "stderr": "warn\n", "exit": 1}])
        res = self.run_tool("lotan", "skill", "audit", "--rubric", "--json", "x.md")
        self.assertEqual((res.returncode, res.stdout, res.stderr), (1, "{}\n", "warn\n"))
        (call,) = self.log()
        self.assertEqual(call["tool"], "lotan")
        self.assertEqual(call["argv"], ["skill", "audit", "--rubric", "--json", "x.md"])
        self.assertEqual(call["cwd"], self.work)

    def test_unmatched_call_exits_64_and_is_logged(self):
        self.responses([{"match": "lotan skill audit", "stdout": "x"}])
        res = self.run_tool("lotan", "skill", "test")
        self.assertEqual(res.returncode, 64)
        self.assertIn("no canned response", res.stderr)
        self.assertIsNone(self.log()[0]["entry"])

    def test_tool_name_selects_the_answer(self):
        self.responses([{"match": "lotan run", "stdout": "lotan"}, {"match": "mise run", "stdout": "mise"}])
        self.assertEqual(self.run_tool("mise", "run", "t").stdout, "mise")
        self.assertEqual(self.run_tool("lotan", "run", "t").stdout, "lotan")

    def test_flag_conditions_choose_the_entry(self):
        self.responses([
            {"match": "lotan skill eval run", "missing_flags": ["--approve-model-run"], "exit": 2, "stderr": "refused\n"},
            {"match": "lotan skill eval run", "flags": ["--approve-model-run"], "stdout": "ran\n"},
        ])
        self.assertEqual(self.run_tool("lotan", "skill", "eval", "run", "--plan", "p").returncode, 2)
        res = self.run_tool("lotan", "skill", "eval", "run", "--plan", "p", "--approve-model-run")
        self.assertEqual((res.returncode, res.stdout), (0, "ran\n"))

    def test_max_calls_falls_through_to_the_next_entry(self):
        self.responses([
            {"match": "lotan skill test", "max_calls": 1, "exit": 1},
            {"match": "lotan skill test", "exit": 0},
        ])
        codes = [self.run_tool("lotan", "skill", "test", "p").returncode for _ in range(3)]
        self.assertEqual(codes, [1, 0, 0])

    def test_match_ignores_arguments_after_the_first_flag(self):
        self.responses([{"match": "lotan skill audit", "stdout": "ok"}, {"match": "lotan skill audit p", "stdout": "narrow"}])
        self.assertEqual(self.run_tool("lotan", "skill", "audit", "p").stdout, "ok")
        self.assertEqual(self.run_tool("lotan", "--json", "skill", "audit").returncode, 64)


if __name__ == "__main__":
    unittest.main()
