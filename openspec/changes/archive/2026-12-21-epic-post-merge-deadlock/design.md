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
  - `PostMergeSet(root string, unfinished []beads.Record) map[string]struct{}` computes the closed set of unfinished non-epic and sub-epic IDs in `root`'s subtree that belong to the post-merge phase:
    1. Build the subtree of `root` using `beads.IndexChildren(unfinished)` (cycle-safe visited set).
    2. Seed with every unfinished node in the subtree where `IsPostMerge(ParseBead(rec))` is true.
    3. Propagate downward: every unfinished descendant of a seeded sub-epic joins the set.
    4. Propagate forward along blocking dependencies inside the subtree to a fixed point, reading **both** `bd list` shape (`beads.BlockingEdges(unfinished)`) and `bd show` shape (`beads.BlockersOf(rec)`) so transitive propagation works identically on real `Client.Unfinished()`/`Client.FocusTree()` listings and `bd show`/fake fixtures: if unfinished bead `B` in the subtree is blocked by `A` and `A` is in `PostMergeSet`, `B` joins `PostMergeSet` (e.g., `T12` digest-pin blocked by `T15` image-build automatically becomes post-merge, and `T13` cutover blocked by `T12` does too).
  - Pure function, deterministic, O(V + E) in subtree size.

- **Selection gating (`internal/selection/focus.go`, `internal/selection/selection.go`):**
  - Extend `FocusScope` with:
    - `PostMerge map[string]struct{}` — IDs in this drain's `PostMergeSet`.
    - `Integrated bool` — **gated strictly on durable `CloseoutPostMerge`** (`closeout != nil && closeout.Stage == model.CloseoutPostMerge`). Gating solely on the persisted stage guarantees `hubdispatch` (5s ticker, no git/forge access) never races `hubcloseout` (closeout loop) and never dispatches a post-merge bead to `main` before `epic/<id>` merges. For an epic with zero pre-merge children and no remote `epic/<id>` branch ahead, `closeDrainEpics` and `hubcloseout.Runner` transition it directly to `CloseoutPostMerge` on their next pass, unlocking post-merge dispatch cleanly.
  - Extend `Candidate` with `TargetDefaultBranch bool`: set to `true` whenever selected from a scope where `scope.Integrated` is true.
  - In `FocusVeto`: when `_, pm := scope.PostMerge[c.BeadID]; pm && !scope.Integrated`, reject with `"waiting for epic integration merge before post-merge work"`.
  - Under a priority ceiling (`focus_ceiling.go`), if a post-merge bead has an unfinished pre-merge blocker above the ceiling, blocker pull-in still pulls the pre-merge blocker in (not in `PostMergeSet`), allowing pre-merge work to complete and trigger integration.

### 2. Two-Phase Closeout Gate (`internal/selection/epicclose.go`, `internal/closeout/gate.go`, `internal/scheduler/epicclose*.go`, `internal/hubcloseout/`, `internal/hubdispatch/`)

- **Pre-merge vs full completion (`internal/selection/epicclose.go`):**
  - Keep `FinishedEpics` unchanged for final epic closure (zero unfinished non-epic children).
  - Add `PreMergeFinishedEpics(root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc) EpicClosePlan`: evaluates the subtree while treating unfinished non-epic nodes in `PostMergeSet(root, unfinished)` as finished for integration readiness — and treating an unlabelled sub-epic whose unfinished descendants are all in `PostMergeSet` as pre-merge-ready (so it does not hold back `root`'s integration PR, while still not being closed itself until its post-merge descendants finish).
  - An epic `E` is **integration-ready** when:
    - `E` is NOT in `FinishedEpics.Close` (unfinished `PostMergeSet` children remain), AND
    - `E` IS in `PreMergeFinishedEpics.Close` (all non-`PostMergeSet` descendants are closed and `E` is not held by `no-auto`/`needs-human`), AND
    - `E`'s closeout stage is not already `CloseoutPostMerge`.

- **Gate behavior (`internal/closeout/gate.go`):**
  - Extend `closeout.Facts` with `PRURL string` and `ReleaseMode string` (alongside existing `PRNumber`, `MergeSHA`, `ReleaseTag`) so callers transitioning to `CloseoutPostMerge` preserve the full integration metadata.
  - In `Gate.Run()`: if `c.Active && c.Prev.Stage == model.CloseoutPostMerge`, call `c.Sink.Passed` with `Facts` from `c.Prev` and return `(hold: false, engaged: false, err: nil)` immediately — **never re-opening an integration PR** even if `epic/<id>` was squash-merged and its remote branch was not deleted.
  - OpenSpec guard (`closeout.AwareHold`): behaves identically for integration-ready epics — while integration is in flight or `epic/<id>` is ahead of `base_ref`, active OpenSpec on `base_ref` does not block opening `epic/<id> -> main`. After merge + release confirmation, `recheckOpenSpec` runs once against fetched `base_ref` so the OpenSpec change is archived on the integration PR (Settled Decision #2). In `internal/hubcloseout/archive_closeout.go`, allow archive-only closeout for a pre-merge-finished drain epic whose only remaining unfinished descendants are in `PostMergeSet` when `epic/<id>` already landed without archiving OpenSpec.
  - **Fresh subtree pre-merge re-check:** Before running `closeout.Gate` for an integration-ready epic, both `internal/scheduler/epicclose.go` and `internal/hubcloseout/runner.go` re-read the epic's subtree (via `Beads.Subtree(id)` + `PostMergeSet`) rather than checking only direct `Beads.Children(id)` so an unlabelled sub-epic holding only `PostMergeSet` children is recognized accurately.
  - **Transition to `CloseoutPostMerge`:** When an integration-ready epic (with remaining `PostMergeSet` children) passes `closeout.Gate` and `recheckOpenSpec` (including the fast-path where no remote `epic/<id>` branch existed):
    - Persist `EpicCloseout{Epic: E, Stage: model.CloseoutPostMerge, PRNumber: f.PRNumber, PRURL: f.PRURL, MergeSHA: f.MergeSHA, ReleaseMode: f.ReleaseMode, ReleaseTag: f.ReleaseTag, Detail: fmt.Sprintf("integration landed; %d post-merge bead(s) remaining", n)}` via `Upsert`, and **do not call `Beads.Close(E)`**.
    - Once all `PostMergeSet` children later close, `FinishedEpics` includes `E`; `closeout.Gate` fast-passes from `CloseoutPostMerge` carrying the saved `Facts`; `Beads.Close(E)` closes the epic, journals `epic.closed` (with `pr_number`, `merge_sha`, `release_tag`), clears closeout (`reason: "closed"`), and retires the drain.

- **Target branch routing for post-merge runs (`internal/scheduler/spawn.go`, `internal/hubdispatch/dispatcher.go`, `internal/hubcmd/`):**
  - **Standalone (`internal/scheduler/spawn.go`):** In `startIn`, when `candidate.TargetDefaultBranch` is true, return `("", "", nil)` from `branchFor` so the worktree cuts off `[worktree] base_ref` (`main`) and `LOTAN_PR_BASE_BRANCH` targets `main` — never calling `worktrees.EnsureEpicBranch`.
  - **Hub (`internal/hubdispatch/dispatcher.go`):** In `dispatchRepoLocked`, read `repo` via `d.store.GetRepo(ctx, hubRepoID)` and resolve the default branch locally (`"main"` when `repo.DefaultBranch == ""`). Populate each epic drain's `FocusScope.PostMerge` and `FocusScope.Integrated` (`dr.Closeout != nil && dr.Closeout.Stage == model.CloseoutPostMerge`). When `d.leaseLocked` leases a candidate with `c.TargetDefaultBranch == true`, explicitly set `NewLease.TargetBranch = defaultBranch` while keeping `DrainEpic = dr.BeadID`. `internal/scheduler/hub_worker.go:leaseBranch` already honors a `TargetBranch` matching `base_ref` by branching off `base_ref` without calling `EnsureEpicBranch`.
  - **Hub closeout interval flag (`internal/hubcmd/flags.go`, `internal/hubcmd/hubcmd.go`):** Expose `--closeout-interval` (`LOTAN_SERVER_CLOSEOUT_INTERVAL`, defaulting to `hubcloseout.DefaultInterval = 30s`), matching `--dispatch-interval`, so Tier-1 integration journeys can drive `hubcloseout.Runner` at `200ms` well within the 15s/30s scenario budget.
  - **Post-integration additions:** Once an epic is in `CloseoutPostMerge`, every remaining or newly filed child under that epic gets `TargetDefaultBranch = true` so no zombie `epic/<id>` branch is ever resurrected after integration.

### 3. Blocked-Pane Slot Release (`internal/scheduler/blockers.go`, `internal/beads/fake.go`)

- Companion P0 bug `lotan-s8qw` fixes `refreshBlockers` not retracting an existing `run.Blocked` when `record.Status == "blocked"` and guards `lotan blocked --by <ancestor>`.
- This change completes the symmetry in `internal/scheduler/blockers.go`:
  - Read `record, err := s.Beads.Show(run.BeadID)` (the same single `bd show --json` subprocess `Blockers` already runs).
  - Update `internal/beads/fake.go:Show` so when `f.BlockersByBead[id]` is set on the test fake, `Fake.Show` projects those IDs as `blocks` `Dependency` entries (preserving all existing `BlockersByBead`-based scheduler tests), and update `cliBlockerBeads` in `internal/scheduler/blockers_regression_test.go` to override `Show`.
  - Define `const bdStatusBlockedReason = "bd status is blocked"`.
  - When `strings.EqualFold(strings.TrimSpace(record.Status), beads.StatusBlocked)` and `!run.Blocked`: journal `run.blocked` (`reason: bdStatusBlockedReason`, no `blocked_by`, actor `scheduler`). On the same tick, Phase 3.5 `parkRuns` (`internal/scheduler/park.go:57-60`) culls the lingering pane (`closeRunPane`) and sets `Parked() == true` (`HoldsSlot() == false`), immediately freeing the worker slot without touching `bd`'s `blocked` status.
  - When `record.Status` is no longer `blocked` AND `len(blockers) == 0` AND `run.Blocked && run.BlockedReason == bdStatusBlockedReason && len(run.BlockedBy) == 0`: journal `run.unblocked` (`reason: "bd status is no longer blocked"`, actor `scheduler`) so reopening the bead in `bd` lets the run revive automatically.
  - Runs manually blocked via `lotan blocked --reason "<custom>"` (reason != `bdStatusBlockedReason`, empty `blocked_by`) remain untouched until explicitly cleared.

### 4. Wedged-Epic Deadlock Surfacing (`internal/drainstatus`, `internal/supervisorflows`, `internal/cli`)

- **`internal/drainstatus` (`drainstatus.go`, `render.go`):**
  - Add optional JSON fields to `Entry` (additive on `lotan.drain.status/v1`, omitted when false/empty so existing outputs without wedged/post-merge state are byte-identical):
    - `PostMerge []string` (`json:"post_merge,omitempty"`) — unfinished beads in `selection.PostMergeSet`.
    - `Wedged bool` (`json:"wedged,omitempty"`) — true on an epic drain when:
      1. `!entry.Done`, AND
      2. zero non-withheld workable beads exist in scope (excluding unfinished `PostMergeSet` beads while `entry.Closeout == nil || entry.Closeout.Stage != string(model.CloseoutPostMerge)`, while preserving existing `Workable` counting for `no-auto` beads), AND
      3. zero unfinished beads in scope have `status == "in_progress"` (no active work in flight), AND
      4. closeout is not actively progressing (`entry.Closeout == nil || entry.Closeout.Stage == string(model.CloseoutReleaseFailed) || entry.Closeout.Stage == string(model.CloseoutPostMerge)`), AND
      5. `entry.Total > entry.Closed` (unfinished beads remain, stuck behind `blocked`, `needs-human`, `no-auto`, or withheld/outside blockers).
    - `WedgedReason string` (`json:"wedged_reason,omitempty"`) — deterministic one-line summary naming the counts/IDs holding the drain (e.g., `"0 workable, 0 in_progress; remaining beads held (blocked: tevel-notkkf.15; needs-human: tevel-notkkf.12)"`).
  - `Report.Text()` prints `  post-merge: <ids>` and `  wedged: <wedged_reason>` when non-empty.
- **`internal/supervisorflows/unblock.go` & `internal/cli/supervisor_unblock_adapter.go`:**
  - Add `WakeEpicWedged = "epic-wedged"` to `UnblockFlow.LevelKinds()`.
  - Add `UnblockWedgedEpic{Epic, Reason string; Blocked, NeedsHuman []string}` and `WedgedEpics []UnblockWedgedEpic` on `UnblockClient`.
  - In `UnblockFlow.Tick`, call `u.wake(...)` per wedged epic to emit one `escalate`-severity wake with `dedup_key = "unblock|epic-wedged|<client_id>|<epic>"` carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`.
  - Wire `prodUnblockSource.local` (`internal/cli/supervisor_unblock_adapter.go`) to populate `WedgedEpics` from `drainstatus.Measure`. (`RelayUnblockSource` passes `UnblockClient.WedgedEpics` through directly; remote `hubpb.DrainView` proto fields remain out of scope because `hub.proto` is untouched.)

### 5. Agent Personas, Skills & Docs

- **`.lotan/personas/architect.md` & `.lotan/skills/lotan-research.md`:** Document the `epic/<id>` integration branch boundary and instruct labelling tasks that require `epic/<id>` on `main` first (new `.github/workflows/*.yml` `workflow_dispatch` / `push: [main]`, Vault/OIDC `@refs/heads/main`, Flux/Argo `main` sync, or digest-pin chains consuming `main`-built artifacts) with `post-merge`.
- **`.lotan/personas/plan-architect.md`:** Under workflow rule #4 (*Broken DAG structure*), add a `blocking` check flagging any epic child that depends on a newly introduced default-branch-only workflow, `@refs/heads/main` OIDC rule, or `main`-branch GitOps sync without the `post-merge` label.
- **`.lotan/skills/lotan-deploy.md` & `.lotan/workflows/lotan-build.md`:** When deferring a step that requires `epic/<id>` merged to `main` into a follow-up child bead, require the `post-merge` label on the follow-up; clarify that `lotan blocked --by` is only for real `blocks` dependencies (never the parent epic; use `--reason` alone for non-dependency blocks).
- **`docs/scheduler-drains.md`:** Document `post-merge` children, `CloseoutPostMerge` stage, `wedged` drain status, and target-branch routing.

## Failure Modes & Safeguards

| Failure Mode | Safeguard |
|---|---|
| Squash-merged `epic/<id>` branch not deleted on GitHub causes infinite second integration PR | `CloseoutPostMerge` short-circuits `closeout.Gate.Run()` before checking `RemoteBranchTip`/`ahead`, preserving `PRNumber`/`PRURL`/`MergeSHA`/`ReleaseMode`/`ReleaseTag` until final close. |
| `hubdispatch` (5s) races `hubcloseout` before `epic/<id>` merges | `FocusScope.Integrated` is gated strictly on durable `CloseoutPostMerge`; `hubdispatch` never infers integration from `PreMergeRemaining == 0 && Closeout == nil`. |
| Post-merge code bead (e.g., digest pin `T12`) re-creates `epic/<id>` | `TargetDefaultBranch = true` whenever `scope.Integrated == true`; both `spawn.go` and `hubdispatch` route to `base_ref`/`defaultBranch`, never calling `EnsureEpicBranch`. |
| New bead added to epic after `CloseoutPostMerge` | Once `CloseoutPostMerge` is active, all unfinished children under the epic target `base_ref` and closeout stays `CloseoutPostMerge` until `len(children) == 0`. |
| Unlabelled sub-epic contains only `PostMergeSet` descendants | `PreMergeFinishedEpics` and fresh subtree re-check treat it as pre-merge-ready without closing it until its post-merge descendants close. |
| `bd list` vs `bd show` dependency JSON shape mismatch | `PostMergeSet` reads both `beads.BlockingEdges` (`bd list`) and `beads.BlockersOf` (`bd show`). |
| Worker sets `bd status=blocked` without `lotan blocked` | `refreshBlockers` journals `run.blocked` (`reason: "bd status is blocked"`), `parkRuns` culls the pane and frees the slot (`HoldsSlot() == false`), and `bd` `status=blocked` is never overwritten. |
| Release-train `patch-only` window active during rollout | Every implementation bead is `type: bug`, uses `fix(...)` PR titles and `--label patch-only`, and introduces zero breaking schema/proto changes. |

## Testing Approach (per `docs/testing.md`)

- **Unit / behavioral package tests:**
  - `internal/selection` & `internal/closeout`: `PostMergeSet` (direct label, `phase:post-merge`, sub-epic descendants, transitive `blocks` propagation on both `bd list` and `bd show` shapes, cycle termination), `FocusVeto` withholding until `Integrated`, `PreMergeFinishedEpics` (including unlabelled sub-epics with only post-merge descendants), and `closeout.Gate` `CloseoutPostMerge` short-circuit.
  - `internal/scheduler`, `internal/hubcloseout`, `internal/hubdispatch`: full two-phase closeout (pre-merge closes -> integration PR opens & merges -> transitions to `CloseoutPostMerge` without closing epic -> post-merge child dispatched targeting `main` -> squash-merged branch retained does not re-open PR -> post-merge closes -> epic closes with `pr_number`/`merge_sha`/`release_tag`), archive-only closeout with remaining post-merge children, plus `refreshBlockers` parking a `bd status=blocked` run and auto-unblocking on reopen.
  - `internal/drainstatus` & `internal/supervisorflows`: `Wedged` / `WedgedReason` / `PostMerge` calculation (including withheld post-merge bead with blocked pre-merge bead) and `WakeEpicWedged` emission + `unblock|epic-wedged|<client_id>|<epic>` dedup.
- **Skill / persona validation & evals:**
  - `mise run go:personas:lint`, `mise run go:skills:lint`, `mise run go:adapters:check`, plus `lotan skill eval prepare --affected origin/main`, `run`, and `score` (standing approval per `AGENTS.md`) for the `.lotan/skills/` and `.lotan/workflows/` edits.

## IT Impact

- **Add `IT-HUB-10`** (`internal/itest/seam_hub_test.go`, `internal/itaudit/manifests.go`): end-to-end Tier-1 journey running `lotan-server --dispatch-interval 200ms --closeout-interval 200ms` over a hub-drained epic with a pre-merge child and a `post-merge` child (+ transitive `blocks` dependent): verifies pre-merge closes -> hub opens & merges `epic/<id> -> main` -> transitions drain closeout to `post-merge` -> dispatches `post-merge` + transitive dependent with `target_branch = "main"` -> closes epic once post-merge children close. Scoped strictly to surfaces `lotan-server` exposes, completing well within Tier-1's 15s (30s `-race`) budget.
- **Add `IT-COND-07`** (`internal/itest/seam_conductor_test.go`, `internal/itaudit/manifests.go`): synchronous `lotan tick` Tier-1 journey covering standalone two-phase `post-merge` closeout, `bd status=blocked` auto-park freeing the worker slot without stalling, and `lotan drain status --json` reporting `wedged: true` + `wedged_reason` on a blocked-only drain.
- **Manifest check:** `mise run go:it:audit` passes with all new `SpecRefs` bound to `openspec/specs/lotan/{admission,cli,journal}/spec.md`.
