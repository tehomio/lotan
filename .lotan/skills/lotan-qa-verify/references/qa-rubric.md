# QA verification rubric

Used by [`lotan-qa-verify`](../../lotan-qa-verify.md). Fail-closed: an
unverified seam or a dirty worktree is never a pass.

## Context isolation contract

The brief passed to `qa-breaker` contains **only**:

1. Worktree path, base ref, and head SHA.
2. `git diff origin/<base>...HEAD`.
3. Relevant OpenSpec requirements, invariants, and public interface contracts.
4. Resolved `[qa]` policy (`lotan --json status | jq .lifecycle.qa`).

**Strictly excluded:** builder transcripts, implementation plans, design notes
from the author's session, or rationalizations for shortcuts.

## Clean-tree and ephemeral probe rules

1. Snapshot `git status --porcelain` before and after `qa-breaker` runs.
2. Launch every probe command through `python3 .lotan/scripts/qa_probe.py -- <command> [args...]`.
   It strips all inherited `LOTAN_*` and `BEADS_*` variables, allocates an
   ephemeral `$TMPDIR/lotan-qa-XXXXXX` scratch directory for `HOME`,
   `LOTAN_STATE_DIR`, `TMPDIR`, and `GOCACHE` (removed on exit), and sets
   `LOTAN_QA_PROBE=1` so mutating `lotan` verbs (`release`, `blocked`, `ask`,
   `drain`, `update`, etc.) refuse fail-closed.
3. Never run probes with the parent run's `LOTAN_*` / `BEADS_*` environment,
   never touch the live scheduler state or shared Go build cache, and never
   invoke `go clean -cache` outside the probe launcher.
4. If `git status --porcelain` differs after probing, set `CLEAN_TREE: fail`
   and `RESULT: FAIL`.

## Probe categories

Target real built behavior across the changed seams (up to `max_probes`):

- Boundary inputs (empty, zero, max length, Unicode, path traversal, control chars).
- Malformed or untrusted inputs (invalid JSON/TOML, oversize payloads, prompt/HTML/shell injection).
- Error and refusal paths (missing config, unauthorized tokens, fail-closed exits).
- State transitions, idempotency, retries, and concurrent access.

Never stub or mock the seam under test when a hermetic real boundary exists.

## Severity and graduated regression cap

- `must-fix`: broken spec requirement or public contract, crash/panic, data
  corruption, security/isolation flaw, or dirty repository tree.
- `advisory`: minor non-blocking edge concern noted for the PR body.
- **Graduated regression cap:** zero confirmed `must-fix` defects means zero
  committed tests. For confirmed `must-fix` defects, the owning engineer fixes
  the defect and commits **1–3 minimal behavioral regression tests per broken
  invariant (hard ceiling 5 per change)**, gated by `test-verifier` and the
  anti-over-mocking rule in `docs/testing.md`.

## Report format

```
RESULT: PASS|FAIL|BLOCKED
QA_CHANGED: true|false
CLEAN_TREE: pass|fail|na
PROBES_RUN: <N>/<max>
FINDINGS:
- <severity> <location>: <invariant violated> | repro: <command> | observed: <actual> | expected: <contract>
```

Rules for `RESULT`:

- `PASS`: either `QA_CHANGED: false` (fast no-op), or `CLEAN_TREE: pass` with
  `PROBES_RUN >= 1` and zero `must-fix` findings.
- `FAIL`: `CLEAN_TREE: fail` or at least one `must-fix` finding.
- `BLOCKED`: setup or environment failure prevented running probes.
