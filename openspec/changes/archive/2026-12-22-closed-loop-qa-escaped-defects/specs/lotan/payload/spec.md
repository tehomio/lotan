## ADDED Requirements

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation

Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping sandboxed shell; Agy SHALL grant `run_command` only via `review_shell` in `adapter.toml` while masking write/replace/spawn, verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff (zero builder transcripts) and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`

### Requirement: Bundled QA verification, defect-fix, retro, and supervisor-defects skills and Build qa-verify gate

Payload SHALL bundle `lotan-qa-verify` plus hidden skills `lotan-supervisor-defects`, `lotan-defect-fix`, and `lotan-defect-retro` (`disable-model-invocation: true`, with `evals/` excluded from `payload.tar.gz`). `lotan-build` and `lotan-build-direct` SHALL add a path-triggered `qa-verify` step (fast no-op `qa_changed=false` when `[qa]` paths are untouched) and enforce the `defect:repro-required` red-first gate. Skill edits MUST pass `lotan skill eval`.

#### Scenario: Build qa-verify fast no-ops on untouched paths and blocks on broken invariant
- **WHEN** a Build branch touches no path matching `[qa] paths` (or `[qa] enabled = false`)
- **THEN** `qa-verify` closes immediately recording `qa_changed=false` with zero subagent spawn
- **AND** when a `[qa]` path changes, `qa-breaker` runs with isolated context and any broken invariant blocks merge until fixed and verified

#### Scenario: Runtime defect bead without deterministic repro fails closed
- **WHEN** a Build run claims a bead labelled `defect:repro-required` and cannot reproduce the failure deterministically from sanitized telemetry
- **THEN** the run makes zero production code edits, labels the bead `needs-human`, records an escalation, and stops fail-closed
