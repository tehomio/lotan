---
name: lotan-epic-acceptance
description: Runs an isolated, read-only epic acceptance audit comparing an epic OpenSpec against the integrated epic diff and verification checks, emitting lotan.epic.acceptance.report/v1. Not for implementing code, building single beads, or merging PRs.
disable-model-invocation: true
---

# Epic Acceptance — read-only OpenSpec-to-diff & verification audit

*Executable state lives in `.beads/formulas/lotan-epic-acceptance.formula.toml`.*

<when-to-use>

Load explicitly when dispatched as an isolated epic acceptance worker
(`LOTAN_WORKFLOW=acceptance`) or asked to run an epic acceptance audit on an
`openspec_change` epic's integrated branch (`origin/<default>...HEAD`) at exact
`$LOTAN_ACCEPTANCE_HEAD_SHA` before epic PR merge.

</when-to-use>

<inputs>

- `$LOTAN_ACCEPTANCE_HEAD_SHA` — exact 40-hex commit SHA pinned for this audit.
- `$LOTAN_ACCEPTANCE_OUTPUT` — file path where the `lotan.epic.acceptance.report/v1`
  JSON manifest (max 64 KiB) must be written.
- Epic bead ID carrying `openspec_change` (inspected via `bd show <epic> --json`)
  and base ref (`origin/<default>`, fallback `origin/main`).

</inputs>

<workflow>

This workflow is **strictly read-only** against the repository, tracker, and
forge. Never edit source files, commit, push, open or merge PRs, create
remediation beads, close the epic, or write `acceptance_json` metadata.

1. **`intake` (`workflow-mechanic` / pane):**
   - Verify a clean working tree (`git status --short` empty) and that
     `git rev-parse HEAD` equals `$LOTAN_ACCEPTANCE_HEAD_SHA`.
   - Read the epic bead (`bd show <epic> --json`) to extract `openspec_change`,
     read child bead statuses/notes, and locate the OpenSpec change directory in
     either `openspec/changes/<change>/` (active) **or**
     `openspec/changes/archive/*-<change>/` (already archived).
2. **`spec-audit` (`plan-architect`, read-only):**
   - Audit `proposal.md` (problem, in-scope items, settled decisions),
     `design.md` (architecture, `## IT Impact`), `tasks.md`, `specs/**/spec.md`,
     and child bead/PR notes against `git diff <base>...HEAD`.
   - Flag any omitted requirement, silently narrowed scope, unapproved deferral,
     unsynced delta spec, or `spec-contradiction` / `needs-human` blocker as a
     `blocking` gap with concrete evidence and owning engineer persona.
3. **`verify-audit` (`sdet`, read-only):**
   - Read lifecycle config (`lotan --json status | jq .lifecycle`) and run
     hermetic verification checks on exact `HEAD`:
     - lifecycle `quality_gates` (`test`, `lint`, `format` check);
     - dual-mode spec check: when `lotan` is on `PATH` and `[spec_tests]
       enabled` is `true`, run `[spec_tests].check_command` if set else
       `lotan spec check --diff-base <base>`, plus `[spec_tests] run_command`
       (when set); when `lotan` is absent and `scripts/spec_check.py` exists,
       run `python3 scripts/spec_check.py --diff-base <base>`;
     - when `internal/itest` and `internal/itaudit` exist and the diff touches
       seams or `openspec/specs/lotan/`: `mise run go:test:it` and
       `mise run go:it:audit`;
     - when the diff touches `.lotan/skills/` or `.lotan/workflows/`: verify
       passing blast-radius `lotan skill eval` evidence for the affected skills
       and workflows.
   - Judge behavioral/integration-test and eval adequacy per
     [`docs/testing.md`](../../docs/testing.md). Record each check result and
     any blocking test/verification gaps.
4. **`qa-verify` (`qa-breaker`, read-only):**
   - **Fast no-op:** read `lotan --json status | jq .lifecycle.qa` and
     `git diff --name-status <base>...HEAD`. When `lifecycle.qa` is null or
     absent, `qa.enabled.value` is `false`, `qa.paths.value` is empty, or no
     changed path starts with a `qa.paths.value` prefix, record
     `qa_changed=false` with the skip reason, spawn nothing, and record a
     `qa-verify` check with `status: "skip"` in the acceptance report.
   - **Active probes:** otherwise snapshot `git status --porcelain`, assemble a
     strictly isolated QA brief (worktree path, base ref, head SHA,
     `git diff <base>...HEAD`, relevant OpenSpec requirements/invariants &
     public contracts, and `lifecycle.qa` — zero builder transcripts or
     implementation plans), and run `lotan-qa-verify` via `qa-breaker`
     (ephemeral `$TMPDIR` probes bounded by `max_probes` and
     `timeout_seconds`).
   - **Clean worktree & reporting:** verify `git status --porcelain` is
     unchanged after `qa-breaker` exits; any dirty repo file fails closed
     (`qa-verify` check `status: "fail"` and a `blocking` gap). Zero
     `must-fix` findings with a clean tree records `qa_changed=true` and
     `qa-verify` check `status: "pass"`. Report each confirmed `must-fix`
     finding (or setup/probe blocker) with `qa-verify` check `status: "fail"`
     and a `blocking` gap (concrete evidence, affected file paths, and owning
     engineer persona `junior-engineer | mid-engineer | senior-engineer`);
     never edit repo files, commit, or create remediation beads.
5. **`emit-report`:**
   - Assemble and validate the `lotan.epic.acceptance.report/v1` JSON manifest
     (<= 64 KiB) combining `spec-audit`, `verify-audit`, and `qa-verify`
     results (recording the `qa-verify` check as `pass`, `fail`, or `skip`
     when skipped with `qa_changed=false`, plus any QA gaps), write it to
     `$LOTAN_ACCEPTANCE_OUTPUT`, verify the tree is still clean and `HEAD`
     unchanged, and finish with `lotan done` (when `$LOTAN_RUN` is set).

</workflow>

<outputs>

Write a single JSON object (<= 64 KiB) to `$LOTAN_ACCEPTANCE_OUTPUT`:

```json
{
  "schema": "lotan.epic.acceptance.report/v1",
  "epic_id": "<epic-id>",
  "head_sha": "<40-hex-sha>",
  "verdict": "pass | fail",
  "summary": "<one-line verdict summary>",
  "checks": [
    {"name": "<check>", "status": "pass | fail | skip", "detail": "<evidence>"}
  ],
  "gaps": [
    {
      "id": "<stable-gap-slug>",
      "severity": "blocking | advisory",
      "category": "missing-requirement | scope-narrowed | test-gap | qa-defect | unsynced-spec | spec-contradiction | needs-human",
      "title": "<short remediation title>",
      "summary": "<concrete evidence and required fix>",
      "owner": "junior-engineer | mid-engineer | senior-engineer",
      "files": ["<repo-relative path>"],
      "labels": ["<optional-label>"]
    }
  ]
}
```

Consistency rules:
- `verdict: "pass"` forbids any `blocking` gap or `fail` check.
- `verdict: "fail"` requires at least one `blocking` gap or `fail` check.
- `head_sha` must match `$LOTAN_ACCEPTANCE_HEAD_SHA` verbatim.

</outputs>

<stop-conditions>

- **Read-only trust boundary:** never modify repo files, run `git commit` or
  `git push`, open or merge PRs, create remediation beads (`bd create`), close
  the epic (`bd close`), or write `acceptance_json` metadata (`bd update
  --set-metadata`). The hub or standalone scheduler validates the report and
  owns all state writes and remediation bead creation.
- **Fail closed:** if `HEAD` does not match `$LOTAN_ACCEPTANCE_HEAD_SHA`, the
  worktree is dirty, the OpenSpec change directory is missing from both active
  and archive locations, or any required check fails, emit `verdict: "fail"`
  with a `blocking` gap (never silently pass or waive).
- **Guardrail blockers:** record `spec-contradiction`, `needs-human`, or
  `never_unattended` issues with their exact `category`/`labels` so the hub or
  scheduler escalates to a human with zero unattended remediation beads.

</stop-conditions>
