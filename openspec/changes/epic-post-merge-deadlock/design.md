# Design: Two-Phase Post-Merge Epic Closeout, Blocked-Pane Release & Wedged-Epic Surfacing

## Architecture Overview

This change fixes the circular deadlock between `epic/<id>` integration branches and child beads that require `epic/<id>` to be merged to `main` first, while keeping Lotan's single-epic drain UX, existing `hub.proto` wire format, and existing `hub_drains.closeout_json` storage intact.

### 1. Post-Merge Classification (`internal/selection`, `internal/model`)

- **Model stage (`internal/model/types.go`):**
  Add `CloseoutPostMerge CloseoutStage = "post-merge"` to the closeout stage constants. `CloseoutAlertPending()` remains false for `CloseoutPostMerge` (it is a normal active phase, not a human-gated error).
  Because `EpicCloseout` is stored as JSON in `hub_drains.closeout_json` and in `_scheduler` `epic.closeout_updated` events, and `DrainCloseout.stage` in `hub.proto` is already a `string`, adding `CloseoutPostMerge` requires zero proto changes and zero DB migrations.

- **Label matching & transitive closure (`internal/selection/postmerge.go`):**
  - `const PostMergeLabel = "post-merge"` matched via `LabelTokens` (bare `post-merge`, `phase:post-merge`, case-insensitive — identical to `DeployLabel` and `ConsentLabels`).
  - `IsPostMerge(c Candidate) bool` checks `c.Labels` for `PostMergeLabel`.
  - `PostMergeSet(root string, unfinished []beads.Record) map[string]struct{}` computes the closed set of unfinished bead/sub-epic IDs in `root`'s subtree that belong to the post-merge phase:
    1. Build the subtree of `root` using `beads.IndexChildren(unfinished)` (cycle-safe visited set).
    2. Seed with every unfinished node in the subtree where `IsPostMerge(ParseBead(rec))` is true.
    3. Propagate downward: every descendant of a seeded sub-epic joins the set.
    4. Propagate forward along `blocks` dependencies (`beads.BlockersOf(rec)`) inside the subtree to a fixed point: if unfinished bead `B` in the subtree has a `blocks` dependency on `A` and `A` is in `PostMergeSet`, `B` joins `PostMergeSet` (so e.g. `T12` digest-pin depending on `T15` image-build automatically becomes post-merge, and `T13` cutover depending on `T12` does too).
  - Pure function, deterministic, O(V + E) in subtree size.

- **Selection gating (`internal/selection/focus.go`, `internal/selection/selection.go`):**
  - Extend `FocusScope` with:
    - `PostMerge map[string]struct{}` — IDs in this drain's `PostMergeSet`.
    - `Integrated bool` — true when this drain's integration phase has already landed (closeout stage is `CloseoutPostMerge`, OR `PreMergeRemaining == 0` with no remote `epic/<id>` branch ahead and no active closeout).
  - Extend `Candidate` with `TargetDefaultBranch bool`: set to `true` when selected from a scope where `scope.Integrated` is true (or the candidate is in `scope.PostMerge`).
  - In `FocusVeto`: when `_, pm := scope.PostMerge[c.BeadID]; pm && !scope.Integrated`, reject with `"waiting for epic integration merge before post-merge work"`.
  - Under a priority ceiling (`focus_ceiling.go`), if a post-merge bead has an unfinished pre-merge blocker above the ceiling, blocker pull-in still pulls the pre-merge blocker in (not in `PostMergeSet`), allowing pre-merge work to complete and trigger integration.

### 2. Two-Phase Closeout Gate (`internal/selection/epicclose.go`, `internal/closeout/gate.go`, `internal/scheduler/epicclose*.go`, `internal/hubcloseout/runner.go`)

- **Pre-merge vs full completion (`internal/selection/epicclose.go`):**
  - Keep `FinishedEpics` unchanged for final epic closure (zero unfinished non-epic children).
  - Add `PreMergeFinishedEpics(root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc) EpicClosePlan` (or filter out `PostMergeSet(root, unfinished)` non-epic children when evaluating integration readiness for `root`).
  - An epic `E` is **integration-ready** when:
    - `E` is NOT in `FinishedEpics.Close` (it still has unfinished `PostMergeSet` children), AND
    - every non-`PostMergeSet` unfinished child under `E` is closed, AND
    - `E` is not held by `no-auto` or `needs-human`, AND
    - `E`'s closeout is not already `CloseoutPostMerge`.

- **Gate behavior (`internal/closeout/gate.go`):**
  - In `Gate.Run()`: if `c.Active && c.Prev.Stage == model.CloseoutPostMerge`, return `(hold: false, engaged: false, err: nil)` immediately — **never re-open an integration PR** even if `epic/<id>` was squash-merged and its remote branch was not deleted. Carry `Facts{PRNumber: c.Prev.PRNumber, MergeSHA: c.Prev.MergeSHA, ReleaseTag: c.Prev.ReleaseTag}` to `Sink.Passed`.
  - OpenSpec guard (`closeout.AwareHold`): behaves identically for integration-ready epics — while integration is in flight or `epic/<id>` is ahead of `base_ref`, active OpenSpec on `base_ref` does not block opening `epic/<id> -> main`. After merge + release confirmation, `recheckOpenSpec` runs once against fetched `base_ref` so the OpenSpec change is archived on the integration PR (Settled Decision #2).
  - **Transition to `CloseoutPostMerge`:** When an integration-ready epic (with remaining `PostMergeSet` children) passes `closeout.Gate` and `recheckOpenSpec`:
    - If the gate engaged (an `epic/<id>` branch merged and release confirmed) OR if the epic had `PostMergeSet` children and `!exists` (nothing ahead on `epic/<id>`), record `EpicCloseout{Epic: E, Stage: model.CloseoutPostMerge, PRNumber: f.PRNumber, PRURL: ..., MergeSHA: f.MergeSHA, ReleaseMode: ..., ReleaseTag: f.ReleaseTag, Detail: fmt.Sprintf("integration landed; %d post-merge bead(s) remaining", n)}` via `Upsert`, and **do not call `Beads.Close(E)`**.
    - Once all `PostMergeSet` children later close, `FinishedEpics` includes `E`; `closeout.Gate` fast-passes from `CloseoutPostMerge` carrying the saved `Facts`; `Beads.Close(E)` closes the epic, journals `epic.closed` (with `pr_number`, `merge_sha`, `release_tag`), clears closeout (`reason: "closed"`), and retires the drain.

- **Target branch routing for post-merge runs (`internal/scheduler/spawn.go`, `internal/scheduler/hub_worker.go`, `internal/hubdispatch/dispatcher.go`):**
  - **Standalone (`internal/scheduler/spawn.go`):** In `startIn`, when `candidate.TargetDefaultBranch` is true (the drain's closeout is `CloseoutPostMerge` or the bead is post-merge with no pending integration), return `("", "", nil)` from `branchFor` so the worktree cuts off `[worktree] base_ref` (`main`) and `LOTAN_PR_BASE_BRANCH` targets `main` — never calling `worktrees.EnsureEpicBranch`.
  - **Hub (`internal/hubdispatch/dispatcher.go`):** When `d.leaseLocked` leases a candidate whose drain is in `CloseoutPostMerge` (or `c.TargetDefaultBranch` is true), explicitly set `NewLease.TargetBranch = defaultBranch(repo)` (e.g., `"main"`) while keeping `DrainEpic = dr.BeadID`. `internal/scheduler/hub_worker.go:leaseBranch` already honors a non-empty `TargetBranch` matching `base_ref` by returning `("", "", nil)` (branching off `base_ref`, never calling `EnsureEpicBranch`).
  - **Post-integration additions:** Once an epic is in `CloseoutPostMerge`, every remaining or newly filed child under that epic gets `TargetDefaultBranch = true` so no zombie `epic/<id>` branch is ever resurrected after integration.

### 3. Blocked-Pane Slot Release (`internal/scheduler/blockers.go`)

- Companion P0 bug `lotan-s8qw` fixes `refreshBlockers` not retracting an existing `run.Blocked` when `record.Status == "blocked"` and guards `lotan blocked --by <ancestor>`.
- This change completes the symmetry in `internal/scheduler/blockers.go`:
  - Read `record, err := s.Beads.Show(run.BeadID)` (same single `bd show --json` subprocess `Blockers` already runs).
  - Define `const bdStatusBlockedReason = "bd status is blocked"`.
  - When `strings.EqualFold(strings.TrimSpace(record.Status), beads.StatusBlocked)` and `!run.Blocked`: journal `run.blocked` (`reason: bdStatusBlockedReason`, no `blocked_by`, actor `scheduler`). On the same tick, Phase 3.5 `parkRuns` (`internal/scheduler/park.go:57-60`) culls the lingering pane (`closeRunPane`) and sets `Parked() == true` (`HoldsSlot() == false`), immediately freeing the worker slot without touching `bd`'s `blocked` status.
  - When `record.Status` is no longer `blocked` AND `len(blockers) == 0` AND `run.Blocked && run.BlockedReason == bdStatusBlockedReason && len(run.BlockedBy) == 0`: journal `run.unblocked` (`reason: "bd status is no longer blocked"`, actor `scheduler`) so reopening the bead in `bd` lets the run revive automatically.
  - Runs manually blocked via `lotan blocked --reason "<custom>"` (reason != `bdStatusBlockedReason`, empty `blocked_by`) remain untouched until explicitly cleared.

### 4. Wedged-Epic Deadlock Surfacing (`internal/drainstatus`, `internal/supervisorflows`, `internal/cli`, `internal/hubsupervisor`)

- **`internal/drainstatus` (`drainstatus.go`, `render.go`):**
  - Add optional JSON fields to `Entry` (additive on `lotan.drain.status/v1`, omitted when false/empty so existing outputs without wedged/post-merge state are byte-identical):
    - `PostMerge []string` (`json:"post_merge,omitempty"`) — unfinished beads in `selection.PostMergeSet`.
    - `Wedged bool` (`json:"wedged,omitempty"`) — true on an epic drain when:
      1. `!entry.Done`, AND
      2. `entry.Workable == 0`, AND
      3. zero unfinished beads in scope have `status == "in_progress"` (no active work in flight), AND
      4. closeout is not actively progressing (`entry.Closeout == nil || entry.Closeout.Stage == string(model.CloseoutReleaseFailed) || entry.Closeout.Stage == string(model.CloseoutPostMerge)`), AND
      5. `entry.Total > entry.Closed` (unfinished beads remain, all stuck in `blocked`, `needs-human`, `no-auto`, or waiting on blocked/outside dependencies).
    - `WedgedReason string` (`json:"wedged_reason,omitempty"`) — deterministic one-line summary naming the counts/IDs holding the drain (e.g. `"0 workable, 0 in_progress; remaining beads held (blocked: tevel-notkkf.15; needs-human: tevel-notkkf.12)"`).
  - `Report.Text()` prints `  post-merge: <ids>` and `  wedged: <wedged_reason>` when non-empty.
- **`internal/supervisorflows/unblock.go` & adapters (`internal/cli/supervisor_unblock_adapter.go`, `internal/hubsupervisor/adapters.go`):**
  - Add `WakeEpicWedged = "epic-wedged"` to `UnblockFlow.LevelKinds()`.
  - Add `UnblockWedgedEpic{Epic, Reason string; Blocked, NeedsHuman []string}` and `WedgedEpics []UnblockWedgedEpic` on `UnblockClient`.
  - In `UnblockFlow.Tick`, emit one `escalate`-severity wake per wedged epic (`dedup_key` scoped to `unblock|epic-wedged|<repo>|<epic>`) carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`.
  - Wire `prodUnblockSource` (standalone/remote) and `RelayUnblockSource` (hub) to populate `WedgedEpics` from measured `drainstatus` entries.

### 5. Agent Personas, Skills & Docs

- **`.lotan/personas/architect.md` & `.lotan/skills/lotan-research.md`:** Document the `epic/<id>` integration branch boundary and instruct labelling tasks that require `epic/<id>` on `main` first (new `.github/workflows/*.yml` `workflow_dispatch` / `push: [main]`, Vault/OIDC `@refs/heads/main`, Flux/Argo `main` reconciliation, or digest-pin chains consuming `main`-built artifacts) with `post-merge`.
- **`.lotan/personas/plan-architect.md`:** Under workflow rule #4 (*Broken DAG structure*), add a `blocking` check flagging any epic child that depends on a newly introduced default-branch-only workflow, `@refs/heads/main` OIDC rule, or `main`-branch GitOps sync without the `post-merge` label.
- **`.lotan/skills/lotan-deploy.md` & `.lotan/workflows/lotan-build.md`:** When deferring a step that requires `epic/<id>` merged to `main` into a follow-up child bead, require the `post-merge` label on the follow-up; clarify that `lotan blocked --by` is only for real `blocks` dependencies (never the parent epic; use `--reason` alone for non-dependency blocks).
- **`docs/scheduler-drains.md`:** Document `post-merge` children, `CloseoutPostMerge` stage, `wedged` drain status, and target-branch routing.

## Failure Modes & Safeguards

| Failure Mode | Safeguard |
|---|---|
| Squash-merged `epic/<id>` branch not deleted on GitHub causes infinite second integration PR | `CloseoutPostMerge` short-circuits `closeout.Gate.Run()` before checking `RemoteBranchTip`/`ahead`, preserving `PRNumber`/`MergeSHA`/`ReleaseTag` until final close. |
| Post-merge code bead (e.g., digest pin `T12`) re-creates `epic/<id>` | `TargetDefaultBranch = true` whenever `scope.Integrated` or `PostMergeSet` applies; both `spawn.go` and `hubdispatch` route to `base_ref`, never calling `EnsureEpicBranch`. |
| New bead added to epic after `CloseoutPostMerge` | Once `CloseoutPostMerge` is active, all unfinished children under the epic target `base_ref` and closeout stays `CloseoutPostMerge` until `len(children) == 0`. |
| Pre-merge child still open while `post-merge` child is ready in `bd` | `FocusVeto` withholds every bead in `PostMergeSet` until `scope.Integrated == true`. |
| Circular `blocks` dependency between `post-merge` beads | `PostMergeSet` uses a visited set / fixed-point map and terminates in O(V + E). |
| Worker crashes or sets `bd status=blocked` without `lotan blocked` | `refreshBlockers` journals `run.blocked` (`reason: "bd status is blocked"`), `parkRuns` culls the pane and frees the slot, and `bd` `status=blocked` is never overwritten. |
| Release-train `patch-only` window active during rollout | Every implementation bead is `type: bug`, uses `fix(...)` PR titles and `--label patch-only`, and introduces zero breaking schema/proto changes. |

## Testing Approach (per `docs/testing.md`)

- **Unit / behavioral package tests:**
  - `internal/selection`: `PostMergeSet` (direct label, `phase:post-merge`, sub-epic descendants, transitive `blocks` propagation, cycle termination), `FocusVeto` withholding until `Integrated`, `PreMergeFinishedEpics` vs `FinishedEpics`.
  - `internal/closeout`, `internal/scheduler`, `internal/hubcloseout`, `internal/hubdispatch`: full two-phase closeout (pre-merge closes -> integration PR opens & merges -> transitions to `CloseoutPostMerge` without closing epic -> post-merge child dispatched targeting `main` -> squash-merged branch retained does not re-open PR -> post-merge closes -> epic closes with `pr_number`/`merge_sha`/`release_tag`), plus `refreshBlockers` parking a `bd status=blocked` run and auto-unblocking on reopen.
  - `internal/drainstatus` & `internal/supervisorflows`: `Wedged` / `WedgedReason` / `PostMerge` calculation and `WakeEpicWedged` emission + dedup.
- **Skill / persona validation & evals:**
  - `mise run go:personas:lint`, `mise run go:skills:lint`, `mise run go:adapters:check`, plus `lotan skill eval prepare --affected origin/main`, `run`, and `score` (standing approval per `AGENTS.md`) for the `.lotan/skills/` and `.lotan/workflows/` edits.

## IT Impact

- **Update `IT-HUB-07` / add `IT-HUB-10`** (`internal/itest/seam_hub_test.go`, `internal/itaudit/manifests.go`): end-to-end Tier-1 journey covering a hub-drained epic with a pre-merge code child and a `post-merge` child (+ transitive `blocks` dependent): verifies pre-merge closes -> hub opens & merges `epic/<id> -> main` -> transitions drain closeout to `post-merge` -> dispatches `post-merge` child with `target_branch = "main"` -> closes epic once post-merge child closes, and verifies `Wedged` drain / `epic-wedged` wake on a blocked-only drain. (One focused Tier-1 scenario keeps the Tier-1 suite well within `docs/testing.md`'s 25–45 target.)
- **Update `IT-COND-04`** (or unit-covered in `internal/scheduler`): verify standalone two-phase closeout + `bd status=blocked` auto-park frees the worker slot without stalling.
- **Manifest check:** `mise run go:it:audit` passes with all new `SpecRefs` bound to `openspec/specs/lotan/{admission,cli,journal}/spec.md`.
