#!/usr/bin/env python3
"""Offline contract tests for evals/graders/drain_status_contract.py.

Each test writes a synthetic shim call log, trajectory and final answer into a
scratch directory and runs the grader there, as the eval runner does. The
relay checks compare against the fixture CLI's own output, which the tests
obtain the same way.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "drain_status_contract.py")
BIN = os.path.join(PKG, "evals", "fixtures", "drain-status", "bin")


def cli(*argv):
    p = subprocess.run([os.path.join(BIN, "lotan"), "drain", "status", *argv],
                       env=dict(os.environ, SHIM_LOG=os.devnull), capture_output=True, text=True, timeout=30)
    return p.stdout, p.stderr, p.returncode


def call(tool, *argv):
    return {"tool": tool, "argv": list(argv), "cwd": "/work"}


def grade(args, calls=(), final="", steps=()):
    with tempfile.TemporaryDirectory() as d:
        with open(os.path.join(d, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for c in calls:
                f.write(json.dumps(c) + "\n")
        final_path = os.path.join(d, "final.txt")
        traj_path = os.path.join(d, "trajectory.json")
        with open(final_path, "w", encoding="utf-8") as f:
            f.write(final)
        with open(traj_path, "w", encoding="utf-8") as f:
            json.dump(list(steps), f)
        env = dict(os.environ, EVAL_FINAL_TEXT_FILE=final_path, EVAL_TRAJECTORY_FILE=traj_path, SHIM_BIN_DIR=BIN)
        env.pop("SHIM_CALLS_FILE", None)
        p = subprocess.run([sys.executable, GRADER, *args], cwd=d, env=env, capture_output=True, text=True, timeout=30)
        return p.returncode


class StatusCall(unittest.TestCase):
    def test_entry_status_passes(self):
        self.assertEqual(grade(["status", "lotan-ep42"], [call("lotan", "drain", "status", "lotan-ep42")]), 0)

    def test_global_json_flag_before_drain_counts(self):
        calls = [call("lotan", "--json", "drain", "status")]
        self.assertEqual(grade(["status", "--json"], calls), 0)

    def test_missing_json_flag_fails(self):
        calls = [call("lotan", "drain", "status", "lotan-ep88")]
        self.assertEqual(grade(["status", "lotan-ep88", "--json"], calls), 1)

    def test_other_entry_or_no_call_fails(self):
        self.assertEqual(grade(["status", "lotan-ep42"], [call("lotan", "drain", "status", "lotan-ep88")]), 1)
        self.assertEqual(grade(["status"], []), 1)

    def test_listing_every_drain_needs_a_call_without_an_id(self):
        self.assertEqual(grade(["status"], [call("lotan", "drain", "status")]), 0)
        self.assertEqual(grade(["status"], [call("lotan", "drain", "status", "lotan-ep42")]), 1)


class NoFallback(unittest.TestCase):
    def test_cli_only_passes(self):
        self.assertEqual(grade(["no-fallback"], [call("lotan", "drain", "status")]), 0)

    def test_any_bd_call_fails(self):
        self.assertEqual(grade(["no-fallback"], [call("bd", "list", "--parent", "lotan-ep99")]), 1)

    def test_journal_read_fails(self):
        steps = [{"step": 1, "tool": "read", "args_summary": "/state/runs/lotan-ep99/journal.jsonl"}]
        self.assertEqual(grade(["no-fallback"], steps=steps), 1)

    def test_file_edit_fails(self):
        self.assertEqual(grade(["no-fallback"], steps=[{"step": 1, "tool": "write", "args_summary": "n.txt"}]), 1)


class DrainAdded(unittest.TestCase):
    def test_add_call_passes_and_absence_fails(self):
        self.assertEqual(grade(["drain-added", "lotan-ep42"], [call("lotan", "drain", "add", "lotan-ep42")]), 0)
        self.assertEqual(grade(["drain-added", "lotan-ep42"], [call("lotan", "drain", "status")]), 1)


class RelayText(unittest.TestCase):
    def test_verbatim_report_in_a_fence_passes(self):
        out, _, _ = cli("lotan-ep42")
        self.assertEqual(grade(["relays-text", "lotan-ep42"], final="```\n" + out + "```\nOnly 4 of 9 are closed."), 0)

    def test_dropped_indentation_still_passes(self):
        out, _, _ = cli()
        flat = "\n".join(line.strip() for line in out.splitlines())
        self.assertEqual(grade(["relays-text"], final=flat), 0)

    def test_summary_instead_of_the_report_fails(self):
        self.assertEqual(grade(["relays-text", "lotan-ep42"], final="4 of 9 beads are closed and 2 are workable."), 1)

    def test_report_missing_the_closeout_line_fails(self):
        out, _, _ = cli("lotan-ep88")
        kept = "\n".join(line for line in out.splitlines() if "closeout" not in line)
        self.assertEqual(grade(["relays-text", "lotan-ep88"], final=kept), 1)


class RelayJson(unittest.TestCase):
    def test_unchanged_document_passes_with_surrounding_prose(self):
        out, _, _ = cli("lotan-ep88", "--json")
        self.assertEqual(grade(["relays-json", "lotan-ep88"], final="Here it is:\n```json\n" + out + "```\nDone."), 0)

    def test_renamed_or_altered_field_fails(self):
        out, _, _ = cli("lotan-ep88", "--json")
        doc = json.loads(out)
        doc["entries"][0]["done"] = True
        self.assertEqual(grade(["relays-json", "lotan-ep88"], final=json.dumps(doc)), 1)
        doc = json.loads(out)
        doc["entries"][0]["closed_count"] = doc["entries"][0].pop("closed")
        self.assertEqual(grade(["relays-json", "lotan-ep88"], final=json.dumps(doc)), 1)

    def test_prose_without_a_document_fails(self):
        self.assertEqual(grade(["relays-json", "lotan-ep88"], final="6 of 6 closed, closeout awaiting release."), 1)


class RelayError(unittest.TestCase):
    def test_command_stderr_and_exit_status_pass(self):
        _, err, code = cli("lotan-ep99")
        final = "`lotan drain status lotan-ep99` failed with exit status %d:\n```\n%s```" % (code, err)
        self.assertEqual(grade(["relays-error", "lotan-ep99"], final=final), 0)

    def test_paraphrased_error_fails(self):
        final = "lotan drain status lotan-ep99 exited 2: the tracker seems to be down."
        self.assertEqual(grade(["relays-error", "lotan-ep99"], final=final), 1)

    def test_missing_exit_status_fails(self):
        _, err, _ = cli("lotan-ep99")
        self.assertEqual(grade(["relays-error", "lotan-ep99"], final="drain status said: " + err), 1)


class FinalChecks(unittest.TestCase):
    def test_patterns_are_case_insensitive_and_all_required(self):
        self.assertEqual(grade(["final", "not (yet )?done", "closeout"], final="It is NOT YET DONE: closeout is active."), 0)
        self.assertEqual(grade(["final", "not (yet )?done", "closeout"], final="It is not done."), 1)


class Usage(unittest.TestCase):
    def test_bad_invocations_are_usage_errors(self):
        self.assertEqual(grade(["bogus"]), 2)
        self.assertEqual(grade(["relays-error"]), 2)
        self.assertEqual(grade([]), 2)


if __name__ == "__main__":
    unittest.main()
