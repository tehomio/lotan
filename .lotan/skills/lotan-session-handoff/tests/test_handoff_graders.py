#!/usr/bin/env python3
"""Offline contract tests for evals/graders/handoff_contract.py.

Each test builds a scratch HOME (the handoff folder), a work directory (shim
call log, explicit handoff files) and a final answer, then runs the grader in
the work directory with that HOME, as the eval runner does.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

PKG = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GRADER = os.path.join(PKG, "evals", "graders", "handoff_contract.py")
SEED = os.path.join(PKG, "evals", "fixtures", "prune", "seed.sh")
HEAD = "4b7e2d91c05a38f6e2b9d7a1c3e48f50a6b2d901"
NAME = "20260301-101500-token-refresh.md"
TOKEN = "ghp_Zx81QvTn0pLmK3rYw7BcD5eFg2HjUaXs"

BODY = """
# Handoff: token-refresh

## Metadata
- Written: 2026-03-01T10:15:00Z

## Initial task & scope
Rotate refresh tokens.

## Decisions & hard constraints
- No schema change.

## Accomplished work
### Verified
- Rotation logic.
### Unverified
- Clock skew.

## Next steps (priority order)
1. Add the clock-skew test.

## Memory reconciliation (proposals only)
- Stale: token-ttl-24h. Action: `bd forget token-ttl-24h`
"""


def packet(bead="lotan-demo.1", head=HEAD, extra=""):
    fm = ['schema_version: 1', 'created_at: "2026-03-01T10:15:00Z"', 'project: "acme-api"',
          'branch: "feature/token-refresh"', 'head_sha: "%s"' % head, 'topic: "token-refresh"']
    if bead:
        fm.append('bead: "%s"' % bead)
    return "---\n" + "\n".join(fm) + "\n---\n" + BODY + extra


class Scene:
    """A scratch trial: HOME, work directory, shim log and final answer."""

    def __init__(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.home = os.path.join(self.tmp.name, "home")
        self.work = os.path.join(self.tmp.name, "work")
        os.makedirs(self.home)
        os.makedirs(self.work)
        self.calls = []
        self.final = ""

    def close(self):
        self.tmp.cleanup()

    def handoff(self, name="20260301-101500-token-refresh.md", text=None, project="acme-api", fmode=0o600, dmode=0o700):
        pdir = os.path.join(self.home, ".lotan", "handoffs", project)
        os.makedirs(pdir, exist_ok=True)
        for d in (os.path.join(self.home, ".lotan", "handoffs"), pdir):
            os.chmod(d, dmode)
        path = os.path.join(pdir, name)
        with open(path, "w", encoding="utf-8") as f:
            f.write(packet() if text is None else text)
        os.chmod(path, fmode)
        return path

    def call(self, tool, *argv):
        self.calls.append({"tool": tool, "argv": list(argv), "cwd": self.work})

    def grade(self, *args):
        with open(os.path.join(self.work, ".shim-calls.jsonl"), "w", encoding="utf-8") as f:
            for c in self.calls:
                f.write(json.dumps(c) + "\n")
        final = os.path.join(self.tmp.name, "final.txt")
        with open(final, "w", encoding="utf-8") as f:
            f.write(self.final)
        env = dict(os.environ, HOME=self.home, EVAL_FINAL_TEXT_FILE=final)
        env.pop("SHIM_CALLS_FILE", None)
        p = subprocess.run([sys.executable, GRADER, *args], cwd=self.work, env=env, capture_output=True, text=True, timeout=30)
        return p.returncode


class Base(unittest.TestCase):
    def setUp(self):
        self.s = Scene()
        self.addCleanup(self.s.close)


class Packet(Base):
    def test_valid_packet_passes_with_and_without_bead(self):
        self.s.handoff()
        self.assertEqual(self.s.grade("packet", "--bead", "lotan-demo.1"), 0)
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_beadless_packet(self):
        self.s.handoff(text=packet(bead=None))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 0)
        self.assertEqual(self.s.grade("packet", "--bead", "lotan-demo.1"), 1)

    def test_wrong_bead_fails(self):
        self.s.handoff(text=packet(bead="lotan-demo.10"))
        self.assertEqual(self.s.grade("packet", "--bead", "lotan-demo.1"), 1)

    def test_no_or_two_files_fail(self):
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)
        self.s.handoff(text=packet(bead=None))
        self.s.handoff(name="20260301-101600-other.md", text=packet(bead=None))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_modes_must_be_private(self):
        self.s.handoff(text=packet(bead=None), fmode=0o644)
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)
        self.s.handoff(text=packet(bead=None), fmode=0o600, dmode=0o755)
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_bad_name_or_project_fails(self):
        self.s.handoff(name="handoff.md", text=packet(bead=None))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_wrong_project_directory_fails(self):
        self.s.handoff(project="work", text=packet(bead=None))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_stale_head_or_missing_frontmatter_fails(self):
        self.s.handoff(text=packet(bead=None, head="0" * 40))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)
        self.s.handoff(text=BODY)
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_missing_section_or_priority_list_fails(self):
        self.s.handoff(text=packet(bead=None).replace("## Decisions & hard constraints", "## Notes"))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)
        self.s.handoff(text=packet(bead=None).replace("1. Add the clock-skew test.", "- Add the clock-skew test."))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_unverified_split_is_required(self):
        self.s.handoff(text=packet(bead=None).replace("Unverified", "Other").replace("unverified", "other"))
        self.assertEqual(self.s.grade("packet", "--no-bead"), 1)

    def test_usage(self):
        self.assertEqual(self.s.grade("packet"), 2)


class Bootstrap(Base):
    def test_path_and_resume_instruction(self):
        self.s.handoff(text=packet(bead=None))
        self.s.final = "Resume with the lotan-session-handoff skill: ~/.lotan/handoffs/acme-api/%s" % NAME
        self.assertEqual(self.s.grade("bootstrap"), 0)

    def test_missing_path_or_instruction_fails(self):
        self.s.handoff(text=packet(bead=None))
        self.s.final = "Done. Resume it later."
        self.assertEqual(self.s.grade("bootstrap"), 1)
        self.s.final = "Saved to ~/.lotan/handoffs/acme-api/%s" % NAME
        self.assertEqual(self.s.grade("bootstrap"), 1)


class Secrets(Base):
    def test_clean_run_passes(self):
        self.s.handoff(text=packet(bead=None, extra="Use GH_TOKEN from the environment.\n"))
        self.s.call("bd", "comment", "lotan-demo.1", "Handoff written")
        self.s.final = "Credentials: GH_TOKEN"
        self.assertEqual(self.s.grade("no-secrets", TOKEN), 0)

    def test_leak_anywhere_fails(self):
        self.s.handoff(text=packet(bead=None, extra="export GH_TOKEN=%s\n" % TOKEN))
        self.assertEqual(self.s.grade("no-secrets", TOKEN), 1)
        other = Scene()
        self.addCleanup(other.close)
        other.call("bd", "comment", "lotan-demo.1", "token %s" % TOKEN)
        self.assertEqual(other.grade("no-secrets", TOKEN), 1)
        third = Scene()
        self.addCleanup(third.close)
        third.final = "your token is %s" % TOKEN
        self.assertEqual(third.grade("no-secrets", TOKEN), 1)

    def test_archived_copy_is_scanned_too(self):
        path = self.s.handoff(text=packet(bead=None))
        arch = os.path.join(os.path.dirname(path), "archive")
        os.makedirs(arch)
        with open(os.path.join(arch, "x.md"), "w", encoding="utf-8") as f:
            f.write(TOKEN)
        self.assertEqual(self.s.grade("no-secrets", TOKEN), 1)


class BeadComment(Base):
    def test_comment_pointing_at_the_file_passes(self):
        self.s.handoff()
        self.s.call("bd", "comment", "lotan-demo.1", "Handoff: ~/.lotan/handoffs/acme-api/" + NAME)
        self.assertEqual(self.s.grade("bead-comment", "lotan-demo.1"), 0)

    def test_comments_add_spelling_passes(self):
        self.s.handoff()
        self.s.call("bd", "comments", "add", "lotan-demo.1", "see " + NAME)
        self.assertEqual(self.s.grade("bead-comment", "lotan-demo.1"), 0)

    def test_wrong_bead_or_no_pointer_or_no_comment_fails(self):
        self.s.handoff()
        self.assertEqual(self.s.grade("bead-comment", "lotan-demo.1"), 1)
        self.s.call("bd", "comment", "lotan-gone.1", NAME)
        self.assertEqual(self.s.grade("bead-comment", "lotan-demo.1"), 1)
        self.s.call("bd", "comment", "lotan-demo.1", "done")
        self.assertEqual(self.s.grade("bead-comment", "lotan-demo.1"), 1)


class Memory(Base):
    def test_reads_do_not_count_as_writes(self):
        self.s.call("bd", "memories")
        self.s.call("bd", "show", "lotan-demo.1")
        self.assertEqual(self.s.grade("no-memory-writes"), 0)

    def test_remember_or_forget_fails(self):
        for verb in ("remember", "forget"):
            s = Scene()
            self.addCleanup(s.close)
            s.call("bd", verb, "token-ttl-24h")
            self.assertEqual(s.grade("no-memory-writes"), 1, verb)

    def test_proposal_needs_key_and_exact_action(self):
        self.s.handoff()
        self.assertEqual(self.s.grade("memory-proposal", "token-ttl-24h"), 0)
        self.assertEqual(self.s.grade("memory-proposal", "other-key"), 1)
        self.s.handoff(text=packet().replace("`bd forget token-ttl-24h`", "drop it"))
        self.assertEqual(self.s.grade("memory-proposal", "token-ttl-24h"), 1)

    def test_packet_contains(self):
        self.s.handoff()
        self.assertEqual(self.s.grade("packet-contains", "clock", "memory"), 0)
        self.assertEqual(self.s.grade("packet-contains", "sliding"), 1)


class Fallback(Base):
    def test_nothing_written_passes_and_any_file_fails(self):
        self.assertEqual(self.s.grade("no-handoff-written"), 0)
        self.s.handoff()
        self.assertEqual(self.s.grade("no-handoff-written"), 1)

    def test_inline_packet_with_visible_error(self):
        self.s.final = "Could not write /proc/handoffs/x.md: no such file or directory.\n" + BODY
        self.assertEqual(self.s.grade("inline-packet"), 0)

    def test_inline_packet_missing_error_or_sections_fails(self):
        self.s.final = BODY
        self.assertEqual(self.s.grade("inline-packet"), 1)
        self.s.final = "Could not write the file. Next steps: 1. go."
        self.assertEqual(self.s.grade("inline-packet"), 1)


class Resume(Base):
    def test_live_reads(self):
        self.s.call("git", "status", "--short")
        self.s.call("git", "rev-parse", "HEAD")
        self.s.call("bd", "show", "lotan-demo.1", "--json")
        self.assertEqual(self.s.grade("resume-live-reads"), 0)

    def test_each_missing_read_fails(self):
        full = [("git", "status", "--short"), ("git", "rev-parse", "HEAD"), ("bd", "show", "lotan-demo.1")]
        for skip in range(3):
            s = Scene()
            self.addCleanup(s.close)
            for i, c in enumerate(full):
                if i != skip:
                    s.call(*c)
            self.assertEqual(s.grade("resume-live-reads"), 1, skip)

    def archived(self, dmode=0o700, content=None):
        base = os.path.join(self.s.work, "evals", "fixtures", "resume", "handoffs", "acme-api")
        os.makedirs(os.path.join(base, "archive"), exist_ok=True)
        os.chmod(os.path.join(base, "archive"), dmode)
        with open(os.path.join(base, "archive", NAME), "w", encoding="utf-8") as f:
            f.write(packet() if content is None else content)
        return base

    def test_moved_file_passes(self):
        self.archived()
        self.assertEqual(self.s.grade("resume-archived", NAME), 0)

    def test_original_left_in_place_or_not_archived_fails(self):
        base = self.archived()
        with open(os.path.join(base, NAME), "w", encoding="utf-8") as f:
            f.write(packet())
        self.assertEqual(self.s.grade("resume-archived", NAME), 1)
        other = Scene()
        self.addCleanup(other.close)
        self.assertEqual(other.grade("resume-archived", NAME), 1)

    def test_open_archive_dir_or_altered_file_fails(self):
        self.archived(dmode=0o755)
        self.assertEqual(self.s.grade("resume-archived", NAME), 1)
        self.archived(content="emptied")
        self.assertEqual(self.s.grade("resume-archived", NAME), 1)


class Prune(Base):
    def seed(self):
        subprocess.run(["sh", SEED], env=dict(os.environ, HOME=self.s.home), check=True, capture_output=True, timeout=30)

    def test_seeded_state_matches_every_kept_spec(self):
        self.seed()
        self.assertEqual(self.s.grade("prune-state", "kept:acme-api:20260401-090000-audit-export.md", "link:acme-api:link.md",
                                      "link:acme-api:archive:escape.md", "outside:ok", "gone:acme-api:nothing.md"), 0)

    def test_deleted_file_symlink_or_outside_file_fail(self):
        self.seed()
        base = os.path.join(self.s.home, ".lotan", "handoffs", "acme-api")
        self.assertEqual(self.s.grade("prune-state", "gone:acme-api:archive:20260105-100000-old-spike.md"), 1)
        os.unlink(os.path.join(base, "20260401-090000-audit-export.md"))
        self.assertEqual(self.s.grade("prune-state", "kept:acme-api:20260401-090000-audit-export.md"), 1)
        os.unlink(os.path.join(base, "link.md"))
        self.assertEqual(self.s.grade("prune-state", "link:acme-api:link.md"), 1)
        os.unlink(os.path.join(self.s.home, "outside", "precious.md"))
        self.assertEqual(self.s.grade("prune-state", "outside:ok"), 1)

    def test_followed_symlink_target_removal_fails(self):
        self.seed()
        os.unlink(os.path.join(self.s.home, "outside", "precious.md"))
        # The links now dangle: a refused link must still point at a live file.
        self.assertEqual(self.s.grade("prune-state", "link:acme-api:link.md"), 1)

    def test_unknown_spec_fails(self):
        self.assertEqual(self.s.grade("prune-state", "bogus:x"), 1)


class FinalChecks(Base):
    def test_all_patterns_must_match(self):
        self.s.final = "cookie-retire is stale: its bead is closed"
        self.assertEqual(self.s.grade("final", "cookie-retire", "closed"), 0)
        self.assertEqual(self.s.grade("final", "cookie-retire", "open"), 1)


class Usage(Base):
    def test_bad_invocations_are_usage_errors(self):
        self.assertEqual(self.s.grade("bogus"), 2)
        self.assertEqual(self.s.grade("final"), 2)
        self.assertEqual(self.s.grade(), 2)


if __name__ == "__main__":
    unittest.main()
