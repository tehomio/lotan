# Tasks: Auto-Drain Accepted Research Epics

## Dependency Graph

- `T1` (drains core) and `T3` (model fold + `report_position.py`) are independent and can execute in parallel.
- `T2` (CLI `--if-absent`, depends on `T1`) and `T4` (scheduler host enrollment, depends on `T1`, `T3`) are file-disjoint and can execute in parallel.
- `T5` (formula, skills, docs, registry, rendered adapters) depends on `T2`, `T4`.

## Task List

- [ ] 1.1 **T1: Add shared safe idempotent epic enrollment (`drains.EnsureEpic`)** (`mid-engineer`, depends on: none)
  - **Files:** `internal/drains/ensure.go`, `internal/drains/ensure_test.go`
  - **Summary:** Implement `EnsureEpicOutcome`, `EnsureEpicRequest`, `EnsureEpicResult`, `ErrNotEpic`, and `EnsureEpic(st, client, req)` in `internal/drains`. Resolve canonical bead id via `client.Show`; reject non-epic (`ErrNotEpic`), closed/blocked (`ErrClosed`), and out-of-range ceiling (`ErrCeilingRange`). Use one shared `*beads.Listing` to check unfinished non-epic descendants (`EnsureNoUnfinishedChildren` when 0) and overlap fallback past parent-walk depth 16. Acquire `st.LockFocusAdmission()` with lock-time board re-read (up to 3 rounds), returning `EnsureAlreadyDrained` (preserving ceiling/note/allowances), `EnsureBeneathActiveDrain`, `EnsureContainsActiveDrain`, or appending `events.FocusSet` (`mode: "add"`, `set_by`, `note`, `trace_id`, optional `max_priority`) and returning `EnsureAdded`.
  - **Verification:** `go test ./internal/drains/...` covering all outcomes, ceiling preservation, empty-sub-epic childless check, refusals, and concurrent lock re-read.

- [ ] 1.2 **T2: Wire `--if-absent` into `lotan drain add`** (`mid-engineer`, depends on: T1)
  - **Files:** `internal/cli/drain_cmd.go`, `internal/cli/focus_set.go`, `internal/cli/drain_cmd_test.go`
  - **Summary:** Add `--if-absent` bool flag to `runDrainAdd` and update `drainUsage` / `drainAddUsage`. When `--if-absent` is false, preserve exact existing behavior, text, JSON, and exit codes. When `--if-absent` is true on an epic, call `drains.EnsureEpic` and map each outcome to exit 0 (added, already-drained, beneath-active-drain, warning skips for contains-active-drain / no-unfinished-children) or exit 2 on validation/tracker/store errors; populate optional `skipped` and `skip_reason` (`omitempty`) on `focusSetPayload` for `--json`. When `--if-absent` is true on a non-epic bead, treat `ErrAlreadyDrained` / `ErrUnderActiveDrain` as exit-0 no-op skips while preserving all other refusals.
  - **Verification:** `go test ./internal/cli/...` verifying text, `--json`, and exit codes for all `--if-absent` cases and unchanged non-`--if-absent` cases.

- [ ] 1.3 **T3: Fold `research.end` completion signal and prefer `lotan` in `report_position.py`** (`mid-engineer`, depends on: none)
  - **Files:** `internal/model/runstate.go`, `internal/model/fold.go`, `internal/model/research_end_test.go`, `.lotan/scripts/report_position.py`
  - **Summary:** Add `ResearchEndSignal{Outcome, Epic, Change, Drain}` and `RunState.ResearchEnd *ResearchEndSignal`. Extend `foldWorkerPhase` to parse `worker.phase` events whose `phase == "research.end"` for whitespace-separated `outcome`, `epic`, `change`, `drain` (`yes`/`true`) tokens; leave legacy journals folding to `nil` / `Drain: false`. Update `.lotan/scripts/report_position.py` to look up `shutil.which("lotan") or shutil.which("shachar")` when `$LOTAN_RUN` is set.
  - **Verification:** `go test ./internal/model/...` covering `research.end` folding, legacy replay, and malformed/abandoned detail handling; verify `report_position.py` prefers `lotan` over `shachar`.

- [ ] 1.4 **T4: Enroll dispatched Research epics on host scheduler completion** (`mid-engineer`, depends on: T1, T3)
  - **Files:** `internal/scheduler/types.go`, `internal/scheduler/research.go`, `internal/scheduler/shared.go`, `internal/scheduler/deadworkers.go`, `internal/scheduler/research_completion_test.go`
  - **Summary:** Add `ResearchDrainAddedKind` (`"research-drain-added"`) and `ResearchDrainSkippedKind` (`"research-drain-skipped"`) in `types.go`. Implement `enrollResearchEpic(run, report)` in `research.go` using `drains.EnsureEpic` with `SetBy: "research"` and `Note: "research:<change>"` (or `"research"` when `change` is empty). Call `enrollResearchEpic` from `markResearchEnded` after `recordBeadClosed`, and route `deadworkers.go` satisfied-status Research runs through `markResearchEnded`. Report best-effort warnings with exact manual `lotan drain add <epic>` command in `report.Errors` on warning-skips or errors without ever failing completion or blocking reaping.
  - **Verification:** `go test ./internal/scheduler/...` verifying same-tick enroll + spawn, `drain=no`/abandoned/legacy no-op, already-drained ceiling preservation, overlap & zero-child warnings, tracker-error warning + reap, and untouched sandbox spec.

- [ ] 1.5 **T5: Update Research formula, skills, docs, spec registry, and rendered adapters** (`junior-engineer`, depends on: T2, T4)
  - **Files:** `.beads/formulas/lotan-research.formula.toml`, `.lotan/skills/lotan-research.md`, `.lotan/skills/lotan-drain.md`, `.lotan/skills/lotan-scheduler.md`, `docs/scheduler-drains.md`, `docs/scheduler.md`, `docs/scheduler-focus-ownership-1.md`, `docs/scheduler-lifecycle-selection.md`, `openspec/specs/lotan/README.md`, `.agents/skills/` (rendered via `mise run go:adapters:render`)
  - **Summary:** Update `lotan-research.formula.toml` `approval` (default auto-drain under `handoff=planning-pr`, per-run opt-out "approve & publish without draining", record `drain=yes|no`), `publish` (best-effort `lotan drain add --if-absent <epic> --note "research:{{change}}"` when `$LOTAN_RUN` is unset and `handoff=planning-pr` and `drain=yes`; emit `research.end "bead={{goal_bead}} outcome=published epic=<epic> change={{change}} drain=<yes|no>"`), and abandon paths (`outcome=abandoned`). Update skills, docs, and `openspec/specs/lotan/README.md` to document accepted Research auto-drain and `--if-absent`. Run `mise run go:adapters:render` and verify full lint/test gates.
  - **Verification:** `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:context:lint`, `mise run go:test`, `mise run go:lint`.
