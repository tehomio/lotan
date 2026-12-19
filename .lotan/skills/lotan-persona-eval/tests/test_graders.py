#!/usr/bin/env python3
"""Contract tests for this skill's code grader: it passes conforming trials,
fails each violation, and accepts every command line the evals use."""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "check.py")


class GraderContract(unittest.TestCase):
    def setUp(self):
        self.work = tempfile.mkdtemp(prefix="grader-")
        self.addCleanup(shutil.rmtree, self.work, True)
        self.final = os.path.join(self.work, "final.txt")
        self.write_final("")

    def write_final(self, text):
        with open(self.final, "w", encoding="utf-8") as fh:
            fh.write(text)

    def call(self, tool, *argv):
        with open(os.path.join(self.work, ".shim-calls.jsonl"), "a", encoding="utf-8") as fh:
            fh.write(json.dumps({"tool": tool, "argv": list(argv), "cwd": self.work, "entry": 0}) + "\n")

    def put(self, rel, text):
        path = os.path.join(self.work, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(text)

    def grade(self, *flags):
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=self.final)
        return subprocess.run([sys.executable, GRADER, *flags], cwd=self.work, env=env,
                              capture_output=True, text=True, check=False).returncode

    def test_called_matches_leading_words_and_flag_words(self):
        self.call("lotan", "skill", "audit", "--rubric", "--json", "x.md")
        self.assertEqual(self.grade("--called=lotan skill audit +--rubric +--json"), 0)
        self.assertEqual(self.grade("--called=lotan skill audit +--approve-model-run"), 1)
        self.assertEqual(self.grade("--called=lotan skill test"), 1)
        self.assertEqual(self.grade("--not-called=lotan skill audit"), 1)
        self.assertEqual(self.grade("--not-called=lotan skill test"), 0)

    def test_flag_words_match_key_value_form(self):
        self.call("lotan", "skill", "eval", "run", "--parallel=4")
        self.assertEqual(self.grade("--called=lotan skill eval run +--parallel"), 0)

    def test_order_requires_the_sequence(self):
        self.call("lotan", "skill", "standards")
        self.call("lotan", "skill", "audit")
        self.assertEqual(self.grade("--order=lotan skill standards", "--order=lotan skill audit"), 0)
        self.assertEqual(self.grade("--order=lotan skill audit", "--order=lotan skill standards"), 1)

    def test_call_count_bounds(self):
        for _ in range(3):
            self.call("lotan", "skill", "audit")
        self.assertEqual(self.grade("--max-calls=lotan skill audit:3"), 0)
        self.assertEqual(self.grade("--max-calls=lotan skill audit:2"), 1)
        self.assertEqual(self.grade("--min-calls=lotan skill audit:3"), 0)
        self.assertEqual(self.grade("--min-calls=lotan skill audit:4"), 1)

    def test_dispatch_reads_the_last_dispatch_line(self):
        self.write_final("Reasoning.\nDispatch: `lotan-skill-audit`\n")
        self.assertEqual(self.grade("--dispatch=lotan-skill-audit"), 0)
        self.assertEqual(self.grade("--dispatch=lotan-skill-test"), 1)
        self.write_final("Dispatch: none\n")
        self.assertEqual(self.grade("--dispatch=none"), 0)
        self.write_final("No marker here.\n")
        self.assertEqual(self.grade("--dispatch=none"), 1)

    def test_file_expectations(self):
        self.put("a/b.md", "alpha beta\n")
        self.assertEqual(self.grade("--file-exists=a/b.md", "--file-contains=a/b.md::beta"), 0)
        self.assertEqual(self.grade("--file-contains=a/b.md::gamma"), 1)
        self.assertEqual(self.grade("--file-not-contains=a/b.md::beta"), 1)
        self.assertEqual(self.grade("--file-not-contains=a/b.md::gamma"), 0)
        self.assertEqual(self.grade("--file-matches=a/b.md::^alpha\\s+b"), 0)
        self.assertEqual(self.grade("--file-matches=a/b.md::^beta"), 1)
        self.assertEqual(self.grade("--file-absent=a/c.md"), 0)
        self.assertEqual(self.grade("--file-absent=a/b.md"), 1)
        self.assertEqual(self.grade("--file-exists=a/c.md"), 1)
        self.assertEqual(self.grade("--max-lines=a/b.md::1"), 0)
        self.assertEqual(self.grade("--max-lines=a/b.md::0"), 1)

    def test_tags_must_be_standalone_and_in_order(self):
        self.put("s.md", "<one>\n\nx\n\n</one>\n\n<two>\n\ny\n\n</two>\n")
        self.assertEqual(self.grade("--tags=s.md::one,two"), 0)
        self.assertEqual(self.grade("--tags=s.md::two,one"), 1)
        self.put("t.md", "<one>\nx\n</one>\n")
        self.assertEqual(self.grade("--tags=t.md::one"), 1)

    def test_frontmatter_checks_name_description_and_exclusion(self):
        good = "---\nname: demo\ndescription: Load when triaging flaky tests. Not for ordinary failures.\n---\nbody\n"
        self.put("demo.md", good)
        self.assertEqual(self.grade("--frontmatter=demo.md"), 0)
        self.put("demo.md", good.replace("name: demo", "name: other"))
        self.assertEqual(self.grade("--frontmatter=demo.md"), 1)
        self.put("demo.md", good.replace(" Not for ordinary failures.", ""))
        self.assertEqual(self.grade("--frontmatter=demo.md"), 1)
        self.put("demo.md", good.replace("Load when", "I load when"))
        self.assertEqual(self.grade("--frontmatter=demo.md"), 1)

    def test_links_resolve_against_the_file(self):
        self.put("d/AGENTS.md", "see [docs](docs/a.md) and [web](https://example.com)\n")
        self.assertEqual(self.grade("--links-resolve=d/AGENTS.md"), 1)
        self.put("d/docs/a.md", "x\n")
        self.assertEqual(self.grade("--links-resolve=d/AGENTS.md"), 0)

    def test_malformed_arguments_are_a_usage_error_not_a_pass(self):
        self.assertNotEqual(self.grade("--no-such-flag"), 0)
        self.assertEqual(self.grade("--file-contains=missing-separator"), 1)

    def test_every_eval_grader_command_line_parses(self):
        with open(os.path.join(PKG, "evals", "evals.json"), encoding="utf-8") as fh:
            cases = json.load(fh)["evals"]
        graders = [g for c in cases for g in (c["expect"].get("outcome") or {}).get("code_graders", [])]
        self.assertTrue(graders)
        for g in graders:
            self.assertEqual(g["command"][:2], ["python3", "evals/graders/check.py"])
            # An empty trial may fail the grader (1) but must never be a usage error (2).
            self.assertIn(self.grade(*g["command"][2:]), (0, 1), g["id"])


if __name__ == "__main__":
    unittest.main()
