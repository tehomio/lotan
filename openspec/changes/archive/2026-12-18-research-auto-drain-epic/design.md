# Design: Auto-Drain Accepted Research Epics

## Architecture Overview

A single shared enrollment primitive (`drains.EnsureEpic`) powers both Research execution modes so interactive and scheduler-dispatched runs enforce identical lock-serialized, idempotent admission semantics without loosening `[worker.sandbox]`:

1. **Interactive Research (`$LOTAN_RUN` unset):** During `publish` (after creating/updating the epic and child beads, when `handoff=planning-pr` and the requester did not opt out at `approval`), `release-mechanic` runs `lotan drain add --if-absent <epic> --note "research:{{change}}"`. From `{{research_worktree}}`, `config.ResolveLayout` (`internal/config/layout.go:89-141`) hashes `--git-common-dir` to the same `RepoKey` and `DefaultStateDir` as the primary checkout.
2. **Scheduler-dispatched Research (`$LOTAN_RUN` set):** During `publish`, `release-mechanic` does **not** invoke `lotan drain add`. Instead it reports `research.end` with structured `key=value` detail tokens via `.lotan/scripts/report_position.py`, which writes `worker.phase` into `<StateDir>/runs/<run-id>/journal.jsonl` (already permitted inside `[worker.sandbox]`). When the worker exits and `bd` shows the goal bead no longer `in_progress`, the host scheduler reads the folded `RunState.ResearchEnd` signal and invokes `drains.EnsureEpic` under the host `<StateDir>/focus.lock` during `refreshCompletion` (before `reap` and `spawn` in the same tick).

No new journal event is introduced: the design reuses `events.WorkerPhase` (`phase = "research.end"`) and `events.FocusSet` (`mode = "add"`), preserving full replay and rollback compatibility.

## Interfaces & Components

### 1. Shared Safe Idempotent Enrollment (`internal/drains/ensure.go`)

Add to `internal/drains`:

```go
type EnsureEpicOutcome string

const (
	EnsureAdded                EnsureEpicOutcome = "added"
	EnsureAlreadyDrained       EnsureEpicOutcome = "already-drained"
	EnsureBeneathActiveDrain   EnsureEpicOutcome = "beneath-active-drain"
	EnsureContainsActiveDrain  EnsureEpicOutcome = "contains-active-drain"
	EnsureNoUnfinishedChildren EnsureEpicOutcome = "no-unfinished-children"
)

type EnsureEpicRequest struct {
	ID          string
	MaxPriority *int
	Note, SetBy string
}

type EnsureEpicResult struct {
	Outcome       EnsureEpicOutcome
	Entry         Entry          // populated when Outcome == EnsureAdded or EnsureAlreadyDrained
	Record        beads.Record   // resolved epic record
	ConflictingID string         // active parent or contained drain id on overlap skips
	Unfinished    []beads.Record // shared unfinished listing snapshot for CLI preview
	Focuses       []string       // active drain ids after the operation
}

func EnsureEpic(st *store.Store, client beads.Client, req EnsureEpicRequest) (EnsureEpicResult, error)
```

Behavior of `drains.EnsureEpic`:
1. Validate `req.MaxPriority` (`0..4` when non-nil; else `ErrCeilingRange`).
2. Resolve canonical bead id via `client.Show(req.ID)`. Return error if `Show` fails, bead is not an epic (`ErrNotEpic`), or status is in `selection.UnfocusableStatuses` (`ErrClosed`).
3. Create one shared lazy `listing := beads.NewListing(client)` (fetched only when needed for overlap fallback or unfinished-descendant counting) and load the board (`st.LoadBoard()`).
4. Check `board.Focuses` and perform lock-serialized admission rounds (matching `internal/cli/focus_set.go:100-165`, max 3 rounds), populating `Focuses` from the latest board on every outcome:
   - Pre-lock check against `board.Focuses`:
     - If `epic` is already in `board.Focuses` (with or without `MaxPriority`): return `EnsureAlreadyDrained` immediately with `Entry`, `ConflictingID = epic`, and `Focuses` populated (no `listing.Get()` needed, no journal write; preserves existing ceiling, note, and allowances).
     - Check overlap against active drains via parent chain walk (bound 16 levels, falling back to `listing.Get()` subtree membership):
       - If `epic` sits beneath an active parent drain `P`: return `EnsureBeneathActiveDrain`, `ConflictingID = P`, `Focuses` populated. Write nothing.
       - If `epic` contains an active drain `C`: return `EnsureContainsActiveDrain`, `ConflictingID = C`, `Focuses` populated. Write nothing.
   - Check unfinished **non-epic** descendants of `epic` via `listing.Get()` (`beads.SubtreeOf(unfinished, epic)` filtered by `!selection.IsEpic(selection.ParseBead(r))`). If count == 0, return `EnsureNoUnfinishedChildren` with `Unfinished` and `Focuses` populated and no journal write.
   - Acquire `st.LockFocusAdmission()` and re-read `st.LoadBoard()` under the lock:
     - Re-check `EnsureAlreadyDrained` and any drains added since the pre-lock check (`EnsureBeneathActiveDrain` / `EnsureContainsActiveDrain`; re-checking newly added drains outside the lock on rounds 1–2 and under the lock on round 3).
     - Append `events.FocusSet` on `config.SchedulerRunID` (`actor: events.ActorScheduler`, `mode: "add"`, `epic`, `set_by`, `note`, `trace_id`, optional `max_priority`) and return `EnsureAdded` with `Unfinished` and updated `Focuses`.

### 2. CLI `lotan drain add --if-absent` (`internal/cli/drain_cmd.go`, `internal/cli/focus_set.go`)

Extend `lotan drain add`:
```text
lotan drain add [-h] [--if-absent] [--max-priority N] [--note NOTE] id
```

- **Without `--if-absent`:** 100% unchanged behavior, wording, exit codes, and JSON output.
- **With `--if-absent` on an epic:**
  - Delegates to `drains.EnsureEpic(c.store, client, EnsureEpicRequest{ID: id, MaxPriority: ceiling, Note: note, SetBy: admissionActor()})`.
  - `EnsureAdded`: exit 0, emits the same text/JSON output as `drain add` (using `previewFocus` on `result.Unfinished`).
  - `EnsureAlreadyDrained`: exit 0, writes nothing. Text to stdout: `skipped drain <id>: already an active drain (existing ceiling and allowances preserved)`.
  - `EnsureBeneathActiveDrain`: exit 0, writes nothing. Text to stdout: `skipped drain <id>: already covered by active parent drain <parent>`.
  - `EnsureContainsActiveDrain`: exit 0, writes nothing. Warning to stderr: `warning: skipped drain <id>: contains active drain <child> — run \`lotan drain add <id>\` manually once <child> finishes`.
  - `EnsureNoUnfinishedChildren`: exit 0, writes nothing. Warning to stderr: `warning: skipped drain <id>: no unfinished child beads`.
  - `--json` with `--if-absent`: extends `focusSetPayload` with `Skipped bool` (`json:"skipped,omitempty"`) and `SkipReason string` (`json:"skip_reason,omitempty"`), where `skip_reason` is the `EnsureEpicOutcome` string (`"already-drained"`, `"beneath-active-drain"`, `"contains-active-drain"`, `"no-unfinished-children"`). Existing non-`--if-absent` JSON omits both keys via `omitempty` and stays byte-identical.
  - Validation/tracker/store errors (missing bead, closed/blocked epic, bad ceiling, tracker failure, lock/journal failure): exit 2 as usual.
- **With `--if-absent` on a non-epic bead:**
  - Keeps existing refusals (`--max-priority` usage error, legacy mode, closed/blocked status).
  - If the bead is already a one-bead drain (`ErrAlreadyDrained`) or sits beneath an active epic drain (both pre-lock in `refuseUnderActiveDrain` and locked race `ErrUnderActiveDrain` in `refuseDrainAdd`), exits 0 with a skip message and writes nothing.

### 3. Dispatched Research Signal & Host Enrollment

#### a. `report_position.py` (`.lotan/scripts/report_position.py`)
- Change line 40 from `shutil.which("shachar")` to `shutil.which("lotan") or shutil.which("shachar")`, matching `openspec/specs/lotan/observability/spec.md:733`.

#### b. `research.end` detail grammar
In `.beads/formulas/lotan-research.formula.toml`:
- `approval` step presents auto-drain as the default for `handoff=planning-pr` with an explicit per-run opt-out option ("approve & publish without draining"), recording `drain=yes` or `drain=no` in step notes.
- `publish` step reports:
  ```sh
  python3 .lotan/scripts/report_position.py research.end \
    "bead={{goal_bead}} outcome=published epic=<epic-id> change={{change}} drain=<yes|no>" || true
  ```
  where `drain=yes` iff `handoff=planning-pr` AND not opted out at `approval` (otherwise `drain=no`).
- `clarify` / `approval` abandon paths report `outcome=abandoned` (so `drain` is absent / false).
- Observability compatibility: `openspec/specs/lotan/observability/spec.md:232` already treats unknown `outcome` values (`published`) as `completed` and ignores extra `key=value` tokens (`epic`, `change`, `drain`).

#### c. Model fold (`internal/model/runstate.go`, `internal/model/fold.go`)
Add `ResearchEndSignal` and `RunState.ResearchEnd *ResearchEndSignal`:
```go
type ResearchEndSignal struct {
	Outcome string
	Epic    string
	Change  string
	Drain   bool
}
```
In `foldWorkerPhase`:
- When `phase == "research.end"`, parse whitespace-separated `key=value` pairs from `detail`:
  - `outcome` → `Outcome`
  - `epic` → `Epic`
  - `change` → `Change`
  - `drain` → `Drain` (`"yes"` or `"true"` case-insensitively → `true`; anything else → `false`)
- Latest `research.end` overwrites `state.ResearchEnd`.
- Legacy journals without `research.end` (or without `epic=`/`drain=yes`) fold to `nil` or `Drain: false`.
- Update `internal/model/corpus_golden_test.go` to filter `root + ".research_end nil\n"` alongside the existing post-corpus additive fields so legacy corpus goldens remain literal while still failing if any corpus run folds a non-nil `ResearchEnd`.

#### d. Host-side enrollment (`internal/scheduler/types.go`, `internal/scheduler/research.go`, `internal/scheduler/shared.go`, `internal/scheduler/deadworkers.go`)
- Add tick action constants in `internal/scheduler/types.go`:
  - `ResearchDrainAddedKind = "research-drain-added"`
  - `ResearchDrainSkippedKind = "research-drain-skipped"`
- Add `enrollResearchEpic(run model.RunState, report *TickReport)` in `internal/scheduler/research.go`, called from `markResearchEnded` (`internal/scheduler/shared.go`) **after** `recordBeadClosed` succeeds:
  - Also in `internal/scheduler/deadworkers.go:95`: when `run.IsResearch()` and the normalised bead status is not `beads.StatusInProgress` (covering both `mode=initial` `open` and `mode=amendment` `closed` handbacks matching `completion.go:44`), call `s.markResearchEnded` so enrollment still runs in that narrow race.
  - Guard: return immediately (no action, no error) unless `run.IsResearch()`, `run.ResearchEnd != nil`, `run.ResearchEnd.Outcome == "published"`, `run.ResearchEnd.Drain`, and `run.ResearchEnd.Epic != ""`.
  - Validate `beads.ValidID(run.ResearchEnd.Epic)` before calling `EnsureEpic` or formatting `report.Errors`; if invalid, record a scrubbed (`term.ScrubTerminalText`) warning in `report.Errors` and skip without invoking `bd`.
  - Compute `note := "research"` or `"research:" + run.ResearchEnd.Change` when `Change != ""`.
  - Call `drains.EnsureEpic(s.Store, s.Beads, drains.EnsureEpicRequest{ID: run.ResearchEnd.Epic, Note: note, SetBy: "research"})`.
  - Handle outcome (always best-effort; never returns an error):
    - `EnsureAdded`: `report.Add(ResearchDrainAddedKind, run.RunID, fmt.Sprintf("added epic drain %s (%s)", res.Entry.ID, note))`.
    - `EnsureAlreadyDrained`: `report.Add(ResearchDrainSkippedKind, run.RunID, fmt.Sprintf("epic %s is already an active drain; existing drain kept", res.Entry.ID))`.
    - `EnsureBeneathActiveDrain`: `report.Add(ResearchDrainSkippedKind, run.RunID, fmt.Sprintf("epic %s is already covered by active parent drain %s", res.Record.ID, res.ConflictingID))`.
    - `EnsureContainsActiveDrain`: `report.Errors = append(report.Errors, fmt.Sprintf("%s: skipped auto-drain of %s (contains active drain %s); run `%s drain add %s` manually if needed", run.RunID, res.Record.ID, res.ConflictingID, config.Program, res.Record.ID))`.
    - `EnsureNoUnfinishedChildren`: `report.Errors = append(report.Errors, fmt.Sprintf("%s: skipped auto-drain of %s (no unfinished child beads)", run.RunID, res.Record.ID))`.
    - Any error from `EnsureEpic`: `report.Errors = append(report.Errors, fmt.Sprintf("%s: could not auto-drain epic %s (%v); run `%s drain add %s` manually", run.RunID, run.ResearchEnd.Epic, err, config.Program, run.ResearchEnd.Epic))`.
- Tick ordering synergy (`internal/scheduler/tick.go:263`): `refreshCompletion` runs before `reap` and `spawn`. Because `markResearchEnded` enrolls the epic during `refreshCompletion`, `reap` frees the Research pane slot and `spawn` re-reads the board (`s.boards(fleet)`) and can immediately begin draining the epic's workable children in the same tick.
- Idempotency: `recordBeadClosed` marks `run.BeadClosed = true` before `enrollResearchEpic` runs, so the run never re-enters `refreshCompletion` on a later tick. Even if a crash occurs between `focus.set` and `reap`, `EnsureEpic` is idempotent.
- Sandbox confinement: `internal/sandbox/` and `internal/worker/` require **zero changes**. Worker panes retain no access to `<StateDir>/focus.lock` or `<StateDir>/runs/*`.

### 4. Formula, Skills, Docs, and Rendered Adapters

- **`.beads/formulas/lotan-research.formula.toml`:**
  - `approval`: offer default approval (publish & add epic to active drain when `handoff=planning-pr`) alongside an explicit opt-out ("approve & publish without draining"); record `drain=yes|no` in step notes.
  - `publish`:
    - After creating/updating the epic and child beads (and before cleaning up `{{research_worktree}}`):
      - When `$LOTAN_RUN` is unset and `handoff=planning-pr` and `drain=yes`: run `lotan drain add --if-absent <epic-id> --note "research:{{change}}"` (best-effort: on non-zero exit or missing `lotan`, warn with exact manual command `lotan drain add <epic-id> --note "research:{{change}}"` and continue).
      - Always emit `report_position.py research.end "bead={{goal_bead}} outcome=published epic=<epic-id> change={{change}} drain=<yes|no>"` (where `drain=yes` iff `handoff=planning-pr` and not opted out).
  - `clarify` / `approval` abandon paths emit `research.end "bead={{goal_bead}} outcome=abandoned"`.
- **Skills & docs:** Update `.lotan/skills/lotan-research.md`, `.lotan/skills/lotan-drain.md`, `.lotan/skills/lotan-scheduler.md`, `.lotan/skills/lotan-scheduler/references/admission.md`, `docs/scheduler-drains.md`, `docs/scheduler.md`, `docs/scheduler-focus-ownership-1.md`, `docs/scheduler-lifecycle-selection.md`, and `openspec/specs/lotan/README.md` to reflect that accepted `planning-pr` Research epics enter the active drain list automatically (unless opted out at approval), while all other work still requires explicit `lotan drain add`.
- **Adapters:** Run `mise run go:adapters:render` and verify `mise run go:adapters:check`.

## Failure Modes

| Failure | Behavior |
|---|---|
| Interactive `publish`: `lotan` absent or `lotan drain add --if-absent` returns exit 2 (tracker/store/lock failure) | Warn with exact manual command `lotan drain add <epic> --note "research:<change>"`; `publish` still succeeds and cleans up worktree. |
| Dispatched Research: `drains.EnsureEpic` returns error (tracker unavailable, epic closed/blocked, lock/journal failure) | Append warning with exact manual command to `report.Errors`; `run.bead_closed` and `reap` proceed normally; run is never wedged. |
| Dispatched Research: `research.end` missing, `outcome=abandoned`, `drain=no`, or malformed detail | `enrollResearchEpic` is a silent no-op; nothing enters the drain list. |
| Amendment on already-drained epic with `--max-priority N` | `EnsureAlreadyDrained` no-op; existing ceiling, note, and allowances are untouched. |
| Sub-epic published beneath an already-active parent drain | `EnsureBeneathActiveDrain` no-op; children are already covered by parent drain. |
| Parent epic published over an already-active sub-epic drain | `EnsureContainsActiveDrain` skips with warning naming conflicting sub-epic; neither drain is disturbed. |
| Zero-task amendment / childless epic | `EnsureNoUnfinishedChildren` skips with warning; avoids immediate closure or drain churn. |
| Concurrent `lotan drain add` racing with Research auto-drain | Serialized via host `<StateDir>/focus.lock` with lock-time board re-read; second writer observes `EnsureAlreadyDrained` or overlap. |

## Testing Strategy (`docs/testing.md`)

All tests verify observable behavior through public package/CLI/scheduler interfaces (never prose or static config assertions):
- **`internal/drains`:** Unit tests for `EnsureEpic` covering added, already-drained (with & without ceiling), beneath active parent, contains active sub-epic, 0 unfinished non-epic children (including empty-sub-epic-only tree), closed/blocked/non-epic refusals, and concurrent lock contention.
- **`internal/cli`:** `runDrainSubcommand` tests for `drain add --if-absent` (text + `--json` + exit codes across all outcomes for epics and one-bead drains) and regression checks verifying non-`--if-absent` output/exit codes are unchanged.
- **`internal/model`:** `Replay` tests for `worker.phase` `research.end` folding (`published` + `drain=yes`/`no`, `abandoned`, missing/malformed detail, latest-wins, legacy journals).
- **`internal/scheduler`:** Tick-level tests using existing `researchDrainsWorld` covering: dispatched Research publish with `drain=yes` enrolling and spawning workable children in the same tick; `drain=no` / `abandoned` / legacy run not enrolling; invalid `epic` id rejected via `beads.ValidID` and scrubbed; already-drained ceiling preservation (including an active drain with 0 unfinished children); parent/sub-epic overlap and zero-child skip warnings; and tracker error warning with manual command while still reaping. Existing `internal/sandbox` and `internal/worker` behavioral tests continue verifying sandbox confinement unchanged.
- **Static & adapter gates:** `mise run go:test`, `mise run go:lint`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:context:lint`.
