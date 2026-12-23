---
name: lotan-qa-verify
description: Verifies a branch diff fail-closed with context-isolated adversarial QA probes via qa-breaker against specs, invariants, and [qa] config before merge. Not for writing unit tests, UI/accessibility checks, or editing production code.
---

# QA verify — context-isolated adversarial QA gate

Runs standalone and as the Build `qa-verify` step. It exercises changed code
against real seams through an isolated `qa-breaker` session and reports `PASS`
only when the tree stays clean and no `must-fix` invariant is broken.

<when-to-use>

A branch changes paths configured under `[qa] paths` (with `[qa] enabled = true`)
in `.agents/lifecycle.toml`, or someone requests adversarial QA probing of a
branch diff before merge. Do not load it to write unit tests, to verify web/native
UI visuals and WCAG 2.2 AA (`lotan-ux-verify`), or to implement fixes.

</when-to-use>

<inputs>

- The `[qa]` policy: `lotan --json status | jq .lifecycle.qa` (`enabled`,
  `paths`, `setup_command`, `probe_command`, `preview_url`, `max_probes`,
  `timeout_seconds`, `guidance`).
- The branch diff (`git diff --name-status origin/<base>...HEAD` and full diff),
  relevant OpenSpec requirements/invariants, and public interface contracts.

</inputs>

<workflow>

1. **Fast no-op check.** Read `lifecycle.qa` and the changed paths. When
   `lifecycle.qa` is absent, `enabled.value` is `false`, `paths.value` is empty,
   or no changed path starts with a `paths.value` prefix, report `RESULT: PASS`
   with `QA_CHANGED: false` and spawn nothing.
2. **Snapshot repository cleanliness.** Record `git status --porcelain` before
   running probes.
3. **Build the isolated QA brief.** Assemble a fresh brief for `qa-breaker`
   containing ONLY: (a) worktree path, base ref, and head SHA; (b) `git diff
   origin/<base>...HEAD`; (c) relevant OpenSpec requirements/invariants and
   public contracts; (d) `lifecycle.qa`. Never include builder transcripts,
   implementation plans, or author reasoning.
4. **Run `qa-breaker` against real seams.** Launch every ephemeral probe
   command through `python3 .lotan/scripts/qa_probe.py -- <command> [args...]`
   within `max_probes` and `timeout_seconds`, following the
   [QA rubric](./lotan-qa-verify/references/qa-rubric.md). The launcher strips
   all parent `LOTAN_*` and `BEADS_*` variables, allocates an ephemeral `$TMPDIR`
   scratch `HOME`, `LOTAN_STATE_DIR`, and `GOCACHE` (cleaned up on exit), and
   sets `LOTAN_QA_PROBE=1` so mutating `lotan` verbs refuse fail-closed. Never
   run a probe directly in the parent scheduler environment, never invoke
   mutating `lotan` verbs or `go clean -cache` against the host cache, and never
   mock the seam under test.
5. **Enforce clean tree fail-closed.** Re-run `git status --porcelain` after
   `qa-breaker` exits. Any added, modified, or untracked repository file fails
   the gate (`RESULT: FAIL`, `CLEAN_TREE: fail`).
6. **Grade and route findings** per the rubric:
   - Zero `must-fix` findings and clean tree: `RESULT: PASS` (zero committed
     regression tests).
   - One or more `must-fix` findings: `RESULT: FAIL`. Route confirmed defects
     to the owning engineer to fix and add **1–3 minimal behavioral regression
     tests per broken invariant (hard ceiling 5 per change)**, gated by
     `test-verifier` and the anti-over-mocking rule, then re-verify.
   - Setup or environment failure preventing probes: `RESULT: BLOCKED`.

</workflow>

<outputs>

The structured report from the rubric: `RESULT: PASS|FAIL|BLOCKED`,
`QA_CHANGED: true|false`, `CLEAN_TREE: pass|fail|na`, `PROBES_RUN: <N>/<max>`,
and `FINDINGS`.

</outputs>

<stop-conditions>

- `git status --porcelain` changed during probing: report `RESULT: FAIL` with
  `CLEAN_TREE: fail`; never silently clean or commit dirty files.
- Setup command or build fails so probes cannot run: report `RESULT: BLOCKED`
  with the failing command and output; never mark `PASS` without running probes.
- Any `must-fix` finding: report `RESULT: FAIL` and hand back to the owning
  engineer; never edit production code or tests inside `lotan-qa-verify`.

</stop-conditions>

<references>

- [QA rubric](./lotan-qa-verify/references/qa-rubric.md): context isolation
  contract, clean-tree enforcement, probe categories, graduated regression cap,
  and structured report format.

</references>
