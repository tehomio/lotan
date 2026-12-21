# Proposal: Two-Phase Post-Merge Epic Closeout, Blocked-Pane Release & Wedged-Epic Surfacing

## Problem

An epic drained by Lotan can enter an unbreakable circular deadlock when a child bead requires the epic's integration branch (`epic/<id>`) to merge to `main` before it can execute.

### Live Evidence (`tevel-notkkf.15`, 2026-12-21)

Observed directly on `tehomio/tevel` (`runs/tevel-notkkf.15/journal.jsonl`, `bd show tevel-notkkf.15`, `lotan drain status`):

1. Epic `tevel-notkkf` (`openspec/changes/macos-homelab-node/`) merged code PRs T1–T9 (`tevel-notkkf.1`–`.10`) onto `epic/tevel-notkkf`, including `.github/workflows/jellyfin_rffmpeg_image.yml` (T6 / PR #3539).
2. T10 (`tevel-notkkf.11`, `deploy`) could not dispatch `jellyfin_rffmpeg_image.yml` because GitHub Actions `workflow_dispatch` returns `404` until the workflow file exists on the default branch (`main`), and both the workflow (`github.ref == 'refs/heads/main'`) and Vault's `gha-image-publish` JWT role enforce `refs/heads/main`.
3. `tevel-notkkf.11` deferred step 6 by filing `tevel-notkkf.15` as a child of `tevel-notkkf` (`parent: tevel-notkkf`), blocking `tevel-notkkf.13` (T12 digest pin) and `tevel-notkkf.14` (T13 Flux cutover, which also watches `main`).
4. `selection.FinishedEpics` (`internal/selection/epicclose.go`), `Scheduler.stillFinished` (`internal/scheduler/epicclose.go`), and `hubcloseout.Runner.closeOne` (`internal/hubcloseout/runner.go`) all require **zero unfinished children** before `closeout.Gate` (`internal/closeout/gate.go`) opens `epic/tevel-notkkf -> main`.
5. **Deadlock:** `tevel-notkkf.15` waits on `epic/tevel-notkkf -> main`, while `epic/tevel-notkkf -> main` waits on `tevel-notkkf.15`, `.13`, and `.14` closing. The drain sat indefinitely at `11/15 closed, 0 workable, 1 blocked, 2 need a person` with no closeout PR and no deadlock wake.
6. Separately, a worker that sets `bd update <id> --status blocked` (such as `lotan-deploy`'s stop condition) without a matching `run.blocked` event leaves its lingering pane holding a worker slot because `refreshBlockers` ignores `bd` status `blocked` (the companion P0 bug `lotan-s8qw` fixes `refreshBlockers` retracting an existing `run.Blocked` and guards `lotan blocked --by <ancestor>`).

## Scope

### In scope

- **In-epic `post-merge` phase (two-phase epic closeout):** Recognize the `post-merge` label token (bare `post-merge` or `phase:post-merge`, case-insensitive) on epic children and sub-epics, propagating transitively to descendants of `post-merge` sub-epics and any unfinished child in the epic that depends (`blocks`) on a `post-merge` bead.
- **Two-phase closeout & dispatch routing:** Once all pre-merge children close, run `closeout.Gate` (opening/watching `epic/<id> -> main`, confirming `[release]`, and archiving OpenSpec on `epic/<id> -> main` as today). When integration passes while `post-merge` children remain, record durable closeout stage `post-merge` (`model.CloseoutPostMerge`), unlock `post-merge` children, and dispatch them (both standalone scheduler and `lotan-server` hub dispatch) targeting `[worktree] base_ref` (`main`), never `epic/<id>`. Close the epic and retire its drain once all remaining children close.
- **Blocked-pane slot release:** When `Scheduler.refreshBlockers` observes `record.Status == "blocked"` in `bd` on an active run that is not yet `run.Blocked`, journal `run.blocked` (`reason: "bd status is blocked"`, empty `blocked_by`) so Phase 3.5 `parkRuns` culls the lingering pane and frees the concurrency slot without overturning `bd`'s `blocked` status; retract that status-derived block if `bd` returns to a workable status with no open `blocks` dependencies.
- **Wedged-epic deadlock surfacing:** Detect wedged epic drains in `internal/drainstatus` (`wedged`, `wedged_reason`, `post_merge` fields in `lotan.drain.status/v1` and text output) and emit an `epic-wedged` escalation wake from `supervisorflows.UnblockFlow` when an epic drain has `0 workable`, no actively progressing work, and unfinished children stuck behind blocks/parks.
- **Planning & workflow guards:** Teach `architect`, `plan-architect`, `lotan-research`, `lotan-deploy`, and `lotan-build` about the `epic/<id>` merge boundary and `post-merge` labelling (with `plan-architect` blocking on unlabelled `main`-only workflows/GitOps/OIDC dependencies inside an epic), plus `docs/scheduler-drains.md` and skill-eval coverage.
- **Patch-release classification:** All implementation beads are filed as `type: bug`, `fix(...)` PR titles, and `--label patch-only` (no `capability`/`feature`/breaking markers) so the fix can land during `patch-only` release-train windows.

### Out of scope

- Replacing `epic/<id>` integration branches with direct-to-`main` epic execution.
- Multi-epic auto-drain orchestration (unnecessary with in-epic `post-merge` phase).
- New `proto/lotan/hub/v1/hub.proto` messages or SQL migrations (reuses existing `closeout_json` in `hub_drains`, `DrainCloseout.stage`, and `DispatchLease.target_branch`).
- `lotan-s8qw` (`refreshBlockers` non-retraction on `status=blocked` and `lotan blocked --by <ancestor>` refusal), already filed and drained as a P0 standalone bug.

## Settled decisions

1. **In-epic `post-merge` phase (two-phase epic closeout):** Model work that requires `epic/<id>` to land on `main` first as epic children carrying a `post-merge` label (bare `post-merge` or `phase:post-merge`, case-insensitive), plus transitive `blocks` dependents and descendants of `post-merge` sub-epics. Once all pre-merge children close, the closeout gate integrates `epic/<id> -> main` and confirms `[release]` while keeping the epic open; post-merge children (and any work remaining after integration lands) are then dispatched targeting `[worktree] base_ref` (`main`), never `epic/<id>`, and the epic closes once all children finish.
2. **OpenSpec archive timing:** Archive the epic OpenSpec change on the `epic/<id> -> main` integration PR (existing closeout behavior), not held until post-merge children finish; final epic closure needs no second archive PR.
3. **Wedged-epic detection & blocked-pane slot release:** Include wedged-epic deadlock surfacing in `drain status` and `supervisorflows` (`unblock`) when an epic drain has `0 workable`, no progressing active runs, and remaining unfinished children are all blocked/parked (including `epic/<id>` ahead of `main` with only blocked/parked pre-merge children), plus clean parking/pane-slot release when a run bead transitions to `bd` `status=blocked`.
4. **Patch-release classification:** Resulting implementation beads are patch-release bug fixes (`type: bug`, `fix(...)` PR titles, `--label patch-only`, no `capability`/`feature`/breaking markers) so they can land during `patch-only` release-train windows.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`:
- `lotan/admission` — `post-merge` label semantics, transitive propagation, two-phase epic closeout, and target-branch routing (`base_ref` after integration).
- `lotan/cli` — `lotan.drain.status/v1` additive `post_merge`, `wedged`, and `wedged_reason` fields and text rendering; `closeout: post-merge` stage display.
- `lotan/journal` — `epic.closeout_updated` stage value `post-merge` and `run.blocked` derived from `bd` `status == "blocked"`.
