# Tasks: Epic Closeout on PR Merge & Release Confirmation (`epic-close-on-pr-merge`)

> Tasks are file-disjoint across parallelizable work and sized to the lowest capable engineer tier per `.shachar/adapters/lifecycle.toml`. Every package passes `mise run go:test` (and `mise run repo:lint` / `hubui:test` where touched) standalone with only its `Depends on` packages merged.

## Phase 1: Foundations (Parallel)

- [ ] **T1. Add lifecycle `[release]` schema, resolver, `release:<token>` label narrowing, CLI surfacing, and Lotan `.agents/lifecycle.toml`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `.shachar/adapters/lifecycle.toml`, `.shachar/schemas/lifecycle.schema.yaml`, `.agents/lifecycle.toml`, `internal/lifecycleconfig/resolve.go`, `internal/lifecycleconfig/validate.go`, `internal/lifecycleconfig/resolve_test.go`, `cmd/shachar/lifecycle_report.go`, `cmd/shachar/status_lifecycle_test.go`, `cmd/shachar/testdata/status-lifecycle.golden`
  - **Acceptance:** `[release]` (`mode`, `allowed`, `release_pr_merge`, `workflow_name`, `workflows`, `command`, `timeout_minutes`) is validated against schema rules, resolves core + repo + `release:<token>` labels (supporting both mode narrowing and `release:auto`/`release:human` merge-policy override with conflict refusals), provides `ResolveRelease` with safe fallback when core file is absent, surfaces in `shachar status` / `shachar verify` (with `cmd/shachar/testdata/status-lifecycle.golden` updated to include `release [core]: ...`), and `.agents/lifecycle.toml` configures `mode = "release-please"` on `lotan`; `mise run go:test` and `mise run repo:lint` pass.

- [ ] **T2. Add durable epic closeout journal events, `model.EpicCloseout` fold, `store.LoadBoard` projection, and `beads.Record.Notes`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/events/vocabulary.go`, `internal/model/types.go`, `internal/model/runstate.go`, `internal/model/board.go`, `internal/model/fold.go`, `internal/model/replay.go`, `internal/model/epiccloseout_test.go`, `internal/model/board_test.go`, `internal/model/corpus_golden_test.go`, `internal/model/coverage_test.go`, `internal/store/store.go`, `internal/store/store_test.go`, `internal/beads/beads.go`, `internal/beads/beads_test.go`
  - **Acceptance:** `epic.closeout_updated`, `epic.closeout_cleared`, and `epic.closeout_alerted` are known events partitioned by `model.foldHandlers`, fold `EpicCloseout` state via `replay.go`'s `foldState` preserving `StartedAt` across same-stage updates and tracking `AlertedAt` per episode, project onto `Board.EpicCloseouts` unnarrowed through `ForDomain`, update `board_test.go` (`populated`), `corpus_golden_test.go` (strip zero `epic_closeouts`), and `coverage_test.go` (`widePayload`), and decode `beads.Record.Notes`; `mise run go:test` passes.

- [ ] **T3. Add PAT-safe GitHub workflow/PR read queries and fix `BranchMerged` / `worktreesweep` for `epic/*` child PRs**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/github/github.go`, `internal/github/fake.go`, `internal/github/github_test.go`, `internal/github/merged.go`, `internal/github/merged_test.go`, `internal/worktreesweep/classify.go`, `internal/worktreesweep/classify_test.go`
  - **Acceptance:** `github.Client` preserves zero merge methods (passing `TestTheClientCannotMergeAtAll` reflection check—no exported method containing `"merge"` on `*CLI` or `*Fake`) and exposes `CIState`, `WorkflowRunsForSHA` (using `--limit 400` matching `actionsStatus` or `--commit <sha>`, fail-closed `ok=false` on errors), and `PullRequestsForBase` (PAT-safe `gh pr list`, fail-closed `ok=false` on errors) on `*CLI` and `*Fake`; `github.BranchMerged` recognizes merged PRs targeting `epic/*` as well as `main` when `headRefOid == tip`; `worktreesweep` removes clean closed child worktrees merged to `epic/*`; `mise run go:test` passes.

## Phase 2: Core Scheduler Closeout Engine & Alerts

- [ ] **T4. Implement scheduler epic closeout state machine, CC title derivation, `closeBacklogEpics` guard, stale-closeout sweep, and `openSpecHold` ordering fix**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1, T2, T3
  - **Files:** `internal/scheduler/tick.go`, `internal/scheduler/epicclose.go`, `internal/scheduler/epiccloseout.go`, `internal/scheduler/focus.go`, `internal/scheduler/openspecguard.go`, `internal/scheduler/types.go`, `internal/scheduler/report.go`, `internal/scheduler/epic_branch_test.go`, `internal/scheduler/epicclose_test.go`, `internal/scheduler/epiccloseout_test.go`, `internal/scheduler/openspecguard_test.go`
  - **Acceptance:** `holdForCloseout` guards both drain and backlog epics, uses `remoteBranchTip` so squash-merged branches (`ahead == 0 || pr.HeadSHA == "" || remoteTip == pr.HeadSHA`) advance without looping `CreatePullRequest` while branches that advance past an older merged PR open a fresh PR, idempotently writes `epic.closeout_updated` only on state changes, derives Conventional Commit PR titles from `epic/<id>` commits, avoids duplicating closed-unmerged PRs, closes branchless/0-ahead epics cleanly, sweeps stale `Board.EpicCloseouts` keys confirmed closed/unfocusable/`ErrNotFound` via `bd show` (leaving transient `ErrScheduler` errors intact), fixes the `openSpecHold` deadlock (plus `notes` fallback) with a fresh uncached `s.openSpecHold(report)` post-fetch re-check that clears closeout (`reason: "openspec-active"`) into `out.held`/`out.holds` without deferring if still unarchived, executes release confirmation for `none`, `release-please` (non-releasing auto-skip, batched multi-epic ancestry check, `auto`/`human` merge policy, workflow failure & auto-recovery on re-run, timeout), `workflow`, and `command` (`0`/`75`/fail), re-reads `s.boards(fleet)` in `tick.go` after closeout writes so `focuses[].closeout` and `CloseoutAlerts`/`CloseoutNotice` (separate from `HumanGateNotice`) are fresh on the same tick even when paused or `free <= 0`, and clears closeout on close; `mise run go:test` passes.

- [ ] **T5. Wire home-pane alerts and conductor notices for failed and human-gated epic closeouts**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T4
  - **Files:** `internal/compact/humanalert.go`, `internal/compact/humanalert_test.go`, `internal/conductor/serve.go`, `internal/conductor/humanalert_test.go`
  - **Acceptance:** `compact.AlertHumanGated` types one scrubbed fixed-wording line into the home pane for pending `release-failed` or human-gated `awaiting-release-pr` closeouts (never interpolating tracker or workflow free text), journals `epic.closeout_alerted` once per episode, and `conductor/serve.go` emits `report.CloseoutNotice` independently of `report.HumanGateNotice`; `mise run go:test` passes.

## Phase 3: CLI, Hub Proto/UI & Supervisor Protocol (Parallel where disjoint)

- [ ] **T6. Surface epic closeout state in `drains`, `drainstatus`, `hub.proto` (`DrainCloseout`), `shachar drain status`, and `shachar status`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T2, T4
  - **Files:** `internal/drains/drains.go`, `internal/drains/drains_test.go`, `internal/drainstatus/drainstatus.go`, `internal/drainstatus/render.go`, `internal/drainstatus/drainstatus_test.go`, `internal/drainstatus/render_test.go`, `proto/shachar/hub/v1/hub.proto`, `cmd/shachar/board_cmd.go`, `cmd/shachar/board_cmd_test.go`, `cmd/shachar/drain_status_cmd_test.go`
  - **Acceptance:** `drains.Entries(board)` attaches `Closeout`; `drainstatus.Entry` carries `closeout` (`omitempty`) and sets `Done = false` whenever `Closeout != nil`; `proto/shachar/hub/v1/hub.proto` adds `DrainCloseout` (strictly `int32`/strings, zero 64-bit ints, with `//` doc comments on every message/field for `buf.yaml` `COMMENTS` lint) and `DrainCloseout closeout = 20;` on `DrainView` so `TestBoardViewMapsEveryViewField` passes standalone after `mise run go:generate`; `shachar drain status` and `shachar status` (updating `boardDrainLines` call sites including `TestBoardDrainLinesPerEntry`) render closeout stage + PR/release URLs in text and JSON (byte-identical when `Closeout == nil`); `mise run go:generate && mise run go:test && mise run repo:lint` pass.

- [ ] **T7. Propagate closeout through `webview` (including tracker-down fallback), `hubclient` tests, and Hub UI (`ClosedDrains.tsx`, `Overview.tsx`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T6
  - **Files:** `internal/webview/view.go`, `internal/webview/view_test.go`, `internal/hubclient/state.go`, `internal/hubclient/hubclient_test.go`, `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/screens/ClosedDrains.tsx`, `internal/hubui/web/src/screens/Overview.tsx`, `internal/hubui/web/src/styles.css`, `internal/hubui/web/test/fixtures.ts`, `internal/hubui/web/test/screens.test.tsx`
  - **Acceptance:** `webview.Compose` preserves `e.Closeout` on `DrainView` even in the `!c.trackerOK` fallback branch; `hubclient.BoardView` round-trips closeout fields through `protojson`; `ClosedDrains.tsx` renders active closeout stage/links/failure styling without dimming the drain as `done`; `Overview.tsx` counts closeout drains as active; `mise run go:generate`, `go test ./internal/webview ./internal/hubclient`, `mise run hubui:build`, and `mise run hubui:test` pass.

- [ ] **T8. Update `shachar-supervisor.md`, `release-mechanic.md`, `shachar-research.formula.toml`, and rendered harness adapters**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T4
  - **Files:** `.shachar/skills/shachar-supervisor.md`, `.shachar/personas/release-mechanic.md`, `.beads/formulas/shachar-research.formula.toml`, `.agents/skills/**`, `.agents/agents/**`, `.shachar/agy-agents/**`
  - **Acceptance:** `shachar-supervisor.md` defines single-flight background `release-mechanic` epic closeout (OpenSpec archive escalating `delta-spec-unsynced` to `technical-writer`/engineer and never passing `--skip-spec-sync` without verified sync, rebase/conflict escalation with `--force-with-lease` on `epic/<id>`, CC PR title, bounded CI repair, `terminal_gate` merge, `release-please` `auto` follow-through including `GITHUB_TOKEN` CI re-trigger vs `human` one-prompt approval, `release-failed` diagnosis/escalation without blind retries) while staying under 250 lines; `release-mechanic.md` clarifies line 15 to allow `--force-with-lease` on `epic/<id>` after closeout rebase while keeping `--force` over `main`/shared branches forbidden, and adds epic closeout under 110 lines; `shachar-research.formula.toml` stamps `metadata.openspec_change` and `terminal_gate`; `mise run go:adapters:render && mise run go:adapters:check && mise run go:skills:lint && mise run go:personas:lint && mise run go:context:lint` pass.

## Phase 4: Documentation & OpenSpec Archive

- [ ] **T9. Update scheduler docs, register spec deltas, and archive `epic-close-on-pr-merge`**
  - **Owner:** `technical-writer`
  - **Depends on:** T5, T6, T7, T8
  - **Files:** `docs/scheduler-drains.md`, `docs/scheduler-lifecycle-selection.md`, `openspec/specs/shachar/README.md`, `openspec/specs/shachar/admission/spec.md`, `openspec/specs/shachar/configuration/spec.md`, `openspec/specs/shachar/journal/spec.md`, `openspec/specs/shachar/cli/spec.md`, `openspec/specs/shachar/web/spec.md`, `openspec/changes/epic-close-on-pr-merge/**`
  - **Description note (`## OpenSpec archive`):** Sync `openspec/changes/epic-close-on-pr-merge/specs/` deltas into `openspec/specs/shachar/{admission,configuration,journal,cli,web}/spec.md`, register the deltas in `openspec/specs/shachar/README.md`, update `docs/scheduler-drains.md` and `docs/scheduler-lifecycle-selection.md` to document the closeout state machine, `[release]` lifecycle config, and supervisor closeout handoff, and archive `openspec/changes/epic-close-on-pr-merge/` via `.shachar/scripts/openspec_archive.py`.
  - **Acceptance:** All docs accurately reflect the implemented closeout/release lifecycle, `openspec/changes/epic-close-on-pr-merge/` is archived cleanly with synced specs, and `mise run go:lint`, `mise run go:test`, `mise run go:context:lint`, and `mise run repo:lint` pass.
