# Design: Sync PR Branches Only on Merge Conflicts (`pr-sync-conflicts-only`)

## Architecture & Behavioral Contract

Across every Lotan surface — server merge readiness, held-PR monitoring, Release Please lifecycle, server PR closeout, supervisor `CloseoutFlow` and `RenovateFlow`, Build `merged-pr` formulas, and Hub Web UI — one consistent invariant governs branch freshness:

- **Merge-ready branch state:** `Mergeable == "MERGEABLE"` and `MergeStateStatus` not in `{"DIRTY", "BLOCKED"}` (for flows that enumerate allowed states explicitly: `MergeStateStatus` in `{"CLEAN", "BEHIND"}`). A `BEHIND` branch with green CI and no conflicts is safe to squash-merge directly without pulling `main` in first.
- **Conflicting branch state:** `Mergeable == "CONFLICTING"` or `MergeStateStatus == "DIRTY"` (compared case-insensitively). Only conflicting PRs trigger conflict resolution or escalation:
  - `RenovateFlow`: ticks the rebase checkbox (`- [ ]` → `- [x]`) once per `headSHA`, or wakes `renovate-conflict` when no checkbox exists.
  - `BranchSyncer`: persists `status = "conflict"` in `hub_pr_sync_state` and emits one `branch-sync-conflict` wake per `(headSha, baseSha)` pair.
  - `ReleasePRManager`: transitions `hub_release_prs` to `failed` and emits one `release-pr-conflict` wake per `(head, base)` pair.
  - `CloseoutFlow`: runs `git merge --no-edit <base>` in a worktree (capped at `max_rebase_rounds`); clean merge (if GitHub's `DIRTY` was stale) fast-forward pushes normally; conflict aborts cleanly and emits `merge-conflict` with conflicting files.
  - `PRCloseoutWorker`: runs `wt.Merge(ctx, base)` only when `CONFLICTING`/`DIRTY` and `!isAncestor`; aborts cleanly and emits `merge-conflict` with conflicting files on conflict, or pushes if GitHub's status was stale and the merge succeeded cleanly.
  - Build `merged-pr`: runs `lotan worktrees sync --strategy merge`, resolves conflicts, runs `review_carry_forward.py`, pushes normally, and waits for green CI.
- **Strict GitHub branch protection escape hatch:** GitHub only returns `mergeStateStatus == "BEHIND"` when a repository enables *"Require branches to be up to date before merging"*, under which GitHub rejects `PUT /pulls/{n}/merge` with HTTP `405`. Lotan does not proactively update `BEHIND` branches or add reactive `405` retry loops; the `405` surfaces through existing merge error paths (`502 forge-error` on `POST .../merge`, `failed` + `release-pr-failed` in `ReleasePRManager`), and operators retain the manual `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` endpoint, `lotan supervisor pr update-branch` CLI subcommand, and Hub UI `"Update branch"` button.

---

## Component-by-Component Changes

### 1. Merge Readiness Gate (`internal/releasetrain/gate.go`)

- **Anchor:** `internal/releasetrain/gate.go:283-322` (`CheckMergeReadiness`, `CheckMergeReadinessWithOptions`).
- **Change:** Remove the `case status == "BEHIND": return false, "pr-behind", "branch is behind its base"` branch and update the doc comments to remove `BEHIND` and `"pr-behind"`.
- **Resulting order of checks (fail-closed):**
  1. `draft` → `"pr-draft"`
  2. `checks == "FAILURE"` → `"ci-failing"`
  3. `checks == "PENDING"` → `"ci-pending"`
  4. `checks != "SUCCESS" && (!allowNoChecks || (checks != "" && checks != "UNKNOWN"))` → `"ci-unknown"`
  5. `merge == "CONFLICTING" || status == "DIRTY"` → `"pr-conflicting"`
  6. `merge != "MERGEABLE"` → `"pr-mergeability-unknown"`
  7. `status == "BLOCKED"` → `"pr-blocked"`
  8. Otherwise (including `status == "BEHIND"` with `merge == "MERGEABLE"`) → `true, "", ""`.
- **Automatic effect on all 5 call sites** (no signature change):
  - `internal/hubserver/supervisor_actions.go:616` (`newPRView`): `readyToMerge` becomes `true` for green `MERGEABLE`/`BEHIND` PRs.
  - `internal/hubserver/supervisor_actions.go:1711` (`handlePRMerge`, `override: true`): permits admin override merge of green `MERGEABLE`/`BEHIND` PRs.
  - `internal/hubserver/supervisor_actions.go:2443` (`decideRenovateMergeApproval`): permits approving a `renovate-merge` card for a green `MERGEABLE`/`BEHIND` PR.
  - `internal/hubserver/supervisor_actions.go:2715` (`decideReleasePRMergeApproval`): permits approving a `release-pr-merge` card for a green `MERGEABLE`/`BEHIND` PR.
  - `internal/hubsupervisor/release_prs.go:794` (`ReleasePRManager.handle`): treats green `MERGEABLE`/`BEHIND` Release Please PRs as ready.

### 2. Conflict-Only Held-PR Watcher (`internal/hubsupervisor/branch_sync.go`)

- **Anchor:** `internal/hubsupervisor/branch_sync.go:57-445`.
- **Backwards compatibility:** Keep `[release_train] sync_held_prs` (default `true`) and `sync_interval` (`internal/hubcmd/supervisor_config.go:182-211, 495, 601-602`), `BranchSyncFlowName`, `WakeBranchSyncConflict`, `hub_pr_sync_state`, and existing `BranchSyncer` struct fields (`MaxUpdatesPerRepo`, `Cooldown`, `Actor`) so no config or wiring breaks.
- **Behavior change in `repo()` (`branch_sync.go:228-252`):**
  ```go
  var needAction []supervisorforge.PRSummary
  for _, pr := range prs {
      if !b.eligible(rt, pr) {
          continue
      }
      if conflicting(pr) {
          needAction = append(needAction, pr)
          continue
      }
      if strings.EqualFold(strings.TrimSpace(pr.Mergeable), "MERGEABLE") {
          run.clearResolved(ctx, pr)
      }
  }
  ```
- **Case-insensitive `conflicting(pr)` (`branch_sync.go:255-257`):**
  ```go
  func conflicting(pr supervisorforge.PRSummary) bool {
      return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
          strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
  }
  ```
- **Edge case — clearing resolved conflicts on `BEHIND`:** Previously `clearResolved` only ran when `pr.Mergeable == "MERGEABLE" && pr.MergeStateStatus == "CLEAN"`. Now any eligible non-conflicting PR with `Mergeable == "MERGEABLE"` (including `CLEAN` and `BEHIND`) calls `clearResolved`, so a PR whose conflict was resolved onto a non-HEAD base does not stay stuck displaying `syncStatus: "conflict"` in the Hub UI.
- **Behavior change in `act()` (`branch_sync.go:336-383`):** Since `needAction` contains only conflicting PRs, `act()` resolves `baseSHA` (skipping `BranchHeadSHA` completely when no eligible PR is conflicting) and calls `r.conflict(ctx, pr, prev, baseSHA, pair, "")`. It **never** calls `b.Forge.UpdateBranch(...)`.
  - `BranchSyncForge` retains `ListOpenPRs` and `BranchHeadSHA` (removing `UpdateBranch` from `BranchSyncForge` makes it structurally impossible for `BranchSyncer` to call `UpdateBranch`; `*hubforge.PullRequestsAdapter` continues to satisfy it automatically).
  - **Lint hygiene (`golangci-lint` `unused`):** Remove now-unused unexported helpers/fields/imports in `branch_sync.go`: `maxUpdates()`, `cooldown()`, `actor()`, `syncRun.updates`, `syncRun.audit()`, `import "encoding/json"`, and the redundant `fromCall` parameter in `conflict()`, while keeping exported struct fields and constants (`MaxUpdatesPerRepo`, `Cooldown`, `Actor`, `DefaultBranchSyncMaxUpdatesPerRepo`, `DefaultBranchSyncCooldown`, `AuditActionPRSync`) backwards-compatible.
  - **Test fixture (`branch_sync_test.go:283-305`):** Update `TestHostRunFiresShortSyncIntervalPromptly` to use a `CONFLICTING`/`DIRTY` PR fixture instead of `behindPR(...)` so `OnChange` still fires and the test does not hang.
  - Manual `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` (`internal/hubserver/supervisor_actions.go:1795-1864`) still calls `PullRequests.UpdateBranch` directly and writes `hub_pr_sync_state`.

### 3. Conflict-Only Release Please Manager (`internal/hubsupervisor/release_prs.go`)

- **Anchor:** `internal/hubsupervisor/release_prs.go:774-876`.
- **Behavior change in `handle()` (`release_prs.go:774-783`):**
  - Keep `if mergeable == "CONFLICTING" || status == "DIRTY" { return r.conflict(ctx, pr, &next, "") }`.
  - **Remove** `if status == "BEHIND" { return r.behind(ctx, pr, &next) }`, along with the now-unused unexported `behind()`, `syncCooldown()`, `r.syncs`, and `maxReleasePRSyncsPerRepo` (so `golangci-lint`'s `unused` check passes).
  - Remove `UpdateBranch` from `ReleasePRForge` (`*hubforge.PullRequestsAdapter` still satisfies it).
- **Backwards compatibility:** Keep exported `ReleasePRManager.SyncCooldown`, `DefaultReleasePRSyncCooldown`, `AuditActionReleasePRSync`, `[release_prs] sync_cooldown` (`internal/hubcmd/supervisor_config.go:448, 1639`), and `hubstore.ReleasePRSyncing` (`internal/hubstore/supervisor_state.go:68, 689`, `internal/hubserver/supervisor_actions.go:2520`) so existing supervisor configs do not fail startup with exit `2` and pre-upgrade `syncing` DB rows remain readable/filterable and naturally transition on the next tick to `awaiting_ci` / `awaiting_approval` / `merging` / `held`.
- **Flow for a `BEHIND` Release Please PR:**
  1. `CONFLICTING`/`DIRTY` check does not match.
  2. If `CIState == "unknown"` (and `!AllowNoChecks` or `ChecksHeld`) past `NudgeAfter`: performs the durable once-per-`head_sha` close/reopen nudge.
  3. Once CI passes (or `AllowNoChecks`), `CheckMergeReadinessWithOptions` returns `ready == true` for `MERGEABLE` + `BEHIND`.
  4. Opens a `release-pr-merge` approval card (for `major` or `human` policy) or auto-merges sequentially (for `patch`/`minor` under `auto` policy).

### 4. Conflict-Only Server PR Closeout Worker (`internal/hubcloseout/pr_closeout.go`)

- **Anchor:** `internal/hubcloseout/pr_closeout.go:228-241` and `329-341`.
- **Change:** Guard the base-branch merge behind `isConflictingPR(pr)`:
  ```go
  if isConflictingPR(pr) {
      if ancestor, err := isAncestor(wt, base); err != nil {
          return err
      } else if !ancestor {
          m, err := wt.Merge(ctx, base)
          if err != nil {
              return err
          }
          if m.Conflict {
              return &closeoutFailure{
                  kind: supervisorflows.WakeMergeConflict, severity: supervisorflows.WakeActionable,
                  summary: fmt.Sprintf("merging %s into PR #%d conflicts", base, pr.Number),
                  facts:   map[string]any{"files": m.Files},
              }
          }
          res.MergedBase = true
      }
  }
  ```
  where:
  ```go
  func isConflictingPR(pr supervisorforge.PRSummary) bool {
      return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
          strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
  }
  ```
- **Edge cases:**
  - `handlePRCloseout` (`internal/hubserver/supervisor_actions.go:1770`) loads `pr` via `s.openPR` (which hydrates `Mergeable` and `MergeStateStatus`), so `isConflictingPR(pr)` always sees live GitHub status.
  - Clean behind PR with an active OpenSpec change: archives the change (`ArchivedChange != ""`), skips `wt.Merge` (`MergedBase == false`), pushes only the archive commit (`Pushed == true`).
  - Clean behind PR with no active OpenSpec change: archives nothing, skips `wt.Merge`, leaves head unchanged (`Pushed == false`, `ok` audit row).
  - Conflicting PR (`CONFLICTING` or `DIRTY`) where `!isAncestor`: runs `wt.Merge(ctx, base)`; on conflict aborts cleanly and emits `merge-conflict` wake with exact `files` (no push); if GitHub's `DIRTY` was stale and the merge succeeds cleanly, sets `MergedBase = true` and fast-forward pushes.
  - Conflicting PR where `base` is already an ancestor (`isAncestor == true`): no-op merge skipped.

### 5. Conflict-Only `CloseoutFlow` and `RenovateFlow` (`internal/supervisorflows/`)

- **`CloseoutFlow` (`internal/supervisorflows/closeout.go`):**
  - Introduce small helpers:
    ```go
    func prConflicting(pr *supervisorforge.PRSummary) bool {
        return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
            strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
    }

    func prReadyBranchState(pr *supervisorforge.PRSummary) bool {
        if pr.Draft || !strings.EqualFold(strings.TrimSpace(pr.Mergeable), "MERGEABLE") {
            return false
        }
        s := strings.ToUpper(strings.TrimSpace(pr.MergeStateStatus))
        return s == "CLEAN" || s == "BEHIND"
    }
    ```
  - Line `572` (`drivePR`): replace `pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "BEHIND" || pr.MergeStateStatus == "DIRTY"` with `prConflicting(pr)`.
  - Line `594` (`drivePR`): replace `if pr.Draft || pr.MergeStateStatus != "CLEAN"` with `if !prReadyBranchState(pr)`.
  - Line `742` (`mergeReleasePR`): replace `if rp.Draft || rp.MergeStateStatus != "CLEAN"` with `if !prReadyBranchState(rp)`.
  - **Fixture compatibility:** Every PR fixture in `internal/supervisorflows/closeout_test.go` already sets `Mergeable: "MERGEABLE"`. Existing tests in `closeout_test.go:234-275, 532` that previously asserted `BEHIND` triggers `syncBranch` must be updated to assert `BEHIND` squash-merges directly (when acceptance is satisfied) or waits cleanly for acceptance without syncing, while `DIRTY` / `CONFLICTING` still runs `syncBranch` (and caps / wakes on conflict).
- **`RenovateFlow` (`internal/supervisorflows/renovate.go`):**
  - Line `409` (`handlePR`): replace `if pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "BEHIND"` with `if pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY"` (case-insensitive).
  - Line `417` (`handlePR`): replace `pr.MergeStateStatus == "CLEAN"` in `green` with `(pr.MergeStateStatus == "CLEAN" || pr.MergeStateStatus == "BEHIND")`.
  - Line `506` (`handleConflict`): replace `case pr.Mergeable == "CONFLICTING":` with `case pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY":` so a `DIRTY` PR without a rebase checkbox also emits `renovate-conflict`.
  - Update `internal/supervisorflows/renovate_test.go:170` (`"behind ticks box"`) to assert a green `MERGEABLE` + `BEHIND` PR merges directly without ticking the rebase checkbox, and add a `"dirty ticks box"` / `"dirty without checkbox wakes"` case.

### 6. Build Formulas & Agent Assets (`.beads/formulas/`, `.lotan/`)

- **`.beads/formulas/lotan-build.formula.toml:252`** & **`.beads/formulas/lotan-build-direct.formula.toml:195, 210`** (bump formula `version` in both):
  - Update the `merge` step title in `lotan-build-direct.formula.toml:195` from `"(merge-only sync when conflicting or behind)"` to `"(merge-only sync on conflicts)"`.
  - In `merged-pr`: when `mergeable` is `MERGEABLE` and `mergeStateStatus` is not `DIRTY` (including `CLEAN` and `BEHIND`), skip syncing and squash-merge directly. Only when `mergeable` is `CONFLICTING` or `mergeStateStatus` is `DIRTY` run `lotan worktrees sync --worktree {{run_worktree}} --base "origin/${LOTAN_PR_BASE_BRANCH:-main}" --strategy merge`, resolve conflicts, run `review_carry_forward.py`, push normally, and wait for green CI.
- **`.lotan/workflows/lotan-build.md:127`**: update the `Merge-only sync` bullet so `merged-pr` merges directly whenever GitHub reports the PR `MERGEABLE` (including `BEHIND`) and only merge-syncs on `CONFLICTING`/`DIRTY`.
- **`.lotan/personas/release-mechanic.md:51, 55`**: update `CONFLICTING`, `DIRTY` or `BEHIND` → `CONFLICTING` or `DIRTY` (line `51`), and `"is clean (no sync)"` → `"is mergeable (clean or behind, no sync)"` (line `55`).
- **Mandatory Build gates per `AGENTS.md`:** Editing `.lotan/workflows/lotan-build.md` requires running `mise run go:adapters:render`, `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run go:skills:lint`, AND the full `lotan skill eval` suite (`prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, `score --plan <dir> --json`), attaching the score report to the PR/bead.

### 7. Hub Web UI (`internal/hubui/web/` — `ux-designer`)

- **`internal/hubui/web/src/screens/Dependencies.tsx:66` (`branchBadge`):** Change `{ tone: "warn", text: ... }` for `status === "BEHIND"` to `{ tone: "neutral", text: \`Behind ${pr.baseRef || "base"}\` }`. `Merge conflict` (`danger`), `Sync failed` (`danger`), and `Blocked by branch protection` (`warn`) stay unchanged.
- **`internal/hubui/web/src/screens/RepoPage.tsx:307` (`releaseMergeBadge`):** Change `{ tone: "warn", text: ... }` for `status === "BEHIND"` to `{ tone: "neutral", text: \`Behind ${pr.baseRef || "base"}\` }`.
- **Merge button enablement (`Dependencies.tsx:103-107`):** Already driven by server `pr.readyToMerge` (`CheckMergeReadiness`); once `CheckMergeReadiness` allows `BEHIND`, `Merge` is automatically enabled on green `MERGEABLE`/`BEHIND` PRs. Keep the manual `"Update branch"` button unchanged.
- **UI tests & fixtures (`test/releaseTrain.test.tsx`, `test/releasePRs.test.tsx`, `e2e/overview-repos.spec.ts`):** Update `BEHIND` fixtures so green `MERGEABLE`/`BEHIND` PRs reflect `readyToMerge: true` (merge button enabled, neutral `Behind` badge) while `CONFLICTING`/`DIRTY` PRs keep `readyToMerge: false` (`Merge conflict` danger badge, merge button disabled). Verify with `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` (WCAG 2.2 AA, dark/light, desktop/mobile).

---

## Testing Strategy (`docs/testing.md`)

Unit tests cover all package-level readiness, flow, and UI decision permutations; Tier-1 integration journeys verify the live seams across compiled `lotan-server`, real Git mirrors, SQLite `hubstore`, and loopback fake GitHub. Zero `time.Sleep`, zero prose/config-inventory tests.

### Unit & UI Tests
- `internal/releasetrain/gate_test.go`: `CheckMergeReadiness` & `CheckMergeReadinessWithOptions` accept `BEHIND` + `MERGEABLE` + green checks (and `allowNoChecks`), while still refusing `CONFLICTING`, `DIRTY`, `BLOCKED`, `UNKNOWN`, drafts, and failing/pending checks.
- `internal/hubserver/supervisor_actions_test.go`: admin `override` merge succeeds on green `MERGEABLE`/`BEHIND` PR, still refuses `CONFLICTING`/`DIRTY` (`pr-conflicting`), `BLOCKED` (`pr-blocked`), pending CI (`ci-pending`), and release hold; manual `POST .../update-branch` unchanged.
- `internal/hubsupervisor/branch_sync_test.go`: `BEHIND` held PRs receive zero `UpdateBranch` calls and skip `BranchHeadSHA`; `CONFLICTING`/`DIRTY` held PRs persist `conflict`, wake `branch-sync-conflict` once per `(headSha, baseSha)`, skip Release Please/Deps/drafts, and clear resolved conflicts when transitioning to `MERGEABLE` (`CLEAN` or `BEHIND`).
- `internal/hubsupervisor/release_prs_test.go`: `BEHIND` Release Please PRs receive zero `UpdateBranch` calls, proceed to CI nudge / approval card / sequential auto-merge; `CONFLICTING`/`DIRTY` PRs transition to `failed` and emit one `release-pr-conflict` wake per `(head, base)` pair.
- `internal/hubcloseout/pr_closeout_test.go`: clean behind PR with active change archives and pushes without merging base (`MergedBase == false`); clean behind PR without active change pushes nothing (`Pushed == false`); conflicting (`CONFLICTING`/`DIRTY`) PR runs `wt.Merge`, aborts cleanly with `WakeMergeConflict` + `files` (or merges + pushes if GitHub's `DIRTY` was stale).
- `internal/supervisorflows/closeout_test.go` & `renovate_test.go`: `BEHIND` + `MERGEABLE` merges directly without syncing / ticking rebase checkbox; `CONFLICTING` and `DIRTY` trigger merge-sync / rebase checkbox / conflict wake.
- `internal/hubui/web/test/releaseTrain.test.tsx`, `releasePRs.test.tsx`, `e2e/overview-repos.spec.ts`: `mise run hubui:test` + `mise run hubui:verify`.

---

## IT Impact

**`update`** (4 existing Tier-1 scenarios in `internal/itest/seam_hub_test.go`, updated incrementally in the owning packages that change each behavior so every PR targeting `epic/*` passes `go-integration` standalone; zero new IT slots added, keeping Tier-1 count unchanged):

1. **`IT-HUB-11` (`TestITHubReleaseTrainCapabilityGateBranchSyncAndDependencies`, `internal/itest/seam_hub_test.go:2022`):**
   - **Wave 1 (`releasetrain-merge-readiness`):** Update step 3 (`seam_hub_test.go:2166-2177`) so admin `override` refuses a `DIRTY` state with `409 pr-conflicting` and **succeeds** on PR `#1` while `State: "behind"` and `CI: "success"` (leaving the repo in `patch-only`), without disturbing PRs `#2`–`#8` or step 4.
   - **Wave 3 (`hubsupervisor-watchers-and-spec-sync`):** Bind `"openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests"` in `SpecRefs`; update step 4 (`seam_hub_test.go:2201-2258`) so `BranchSyncer` makes **zero** `PUT .../update-branch` calls for `BEHIND` PRs, persists `status = "conflict"` in `hub_pr_sync_state` (visible in `GET /prs` and `GET /release-train`) and wakes once for a listed `DIRTY` held PR `#3`, and clears the conflict once `#3` becomes `MERGEABLE`/`BEHIND`; keep manual `POST /prs/{n}/update-branch` checks (`202`, `409 merge-conflict`, `409 head-moved`).
2. **`IT-HUB-07` (`TestITHubServerForgeIsPureGoHTTP`, `internal/itest/seam_hub_test.go:1540`) — Wave 2 (`hubcloseout-conflict-only-merge`):**
   - Bind `"openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side async PR closeout worker over detached mirror worktrees"` in `SpecRefs` (alongside existing `Release-train capability gate and PR classification`).
   - Verify clean behind PR `#1` (`feature/widget`) archives its OpenSpec change Go-natively and pushes **without** merging `main-moved.txt` into `feature/widget` (and `mainSHA` is NOT an ancestor of `feature/widget`).
   - Verify a conflicting PR (`State: "dirty"` with a real conflicting edit on `main`) aborts cleanly, records a failed `pr.closeout.run` audit row (`reason: "merge-conflict"`), and does not push.
3. **`IT-HUB-09` (`TestITHubServerFlowsFailClosedAndCoexist`, `internal/itest/seam_hub_test.go:2816`) — Wave 2 (`hubcloseout-conflict-only-merge`):**
   - Update the PR `#1` closeout assertion (`seam_hub_test.go:3168-3173`) so clean behind `feature/widget` archives the OpenSpec change **without** merging `main-moved.txt`.
4. **`IT-HUB-12` (`TestITHubReleasePleasePRLifecycle`, `internal/itest/seam_hub_test.go:3217`) — Wave 3 (`hubsupervisor-watchers-and-spec-sync`):**
   - Verify `BEHIND` Release Please PR `#11` receives **zero** `UpdateBranch` calls, transitions cleanly without `syncing`, and auto-merges directly once CI turns green (preserving sequential merge with `#12`, durable nudge across restart, and `#13` major approval card).

---

## `[spec_tests]` & Canonical Spec Sync Plan

`hubsupervisor-watchers-and-spec-sync` (Wave 3) syncs all three `MODIFIED` delta specs verbatim into canonical `openspec/specs/lotan/{supervisor-server-actions,worker,web}/spec.md` in the same PR that updates `IT-HUB-11` & `IT-HUB-12` in `internal/itest/seam_hub_test.go` and adds the three waivers in `.agents/spec-waivers.toml`. Because both the canonical spec updates and `internal/itest/seam_hub_test.go` land in the same PR, `internal/openspecarchive/archive.go` passes delta-sync verification before archive AND `lotan spec check --diff-base origin/epic/<id>` / `lotan spec check --diff-base origin/main` / `mise run go:it:audit` all pass `RuleSpecDrift` and coverage checks cleanly.

*Note on OpenSpec scenario titles:* `openspec validate` enforces that every canonical `#### Scenario:` heading inside a `## MODIFIED Requirements` block remains present verbatim (renaming a scenario title causes a hard validation error). The delta specs therefore preserve existing canonical scenario titles while updating their `- **WHEN**`/`- **THEN**` clauses to the conflict-only contract.

All 7 modified canonical requirements are covered or explicitly waived for `lotan spec check --diff-base origin/main` and `mise run go:it:audit`:

| Canonical Requirement | Coverage / Waiver |
| --- | --- |
| `supervisor-server-actions/spec.md#Release-train capability gate and PR classification` | Bound by `IT-HUB-07` & `IT-HUB-11` (both modified in `internal/itest/seam_hub_test.go`) |
| `supervisor-server-actions/spec.md#Server-side async PR closeout worker over detached mirror worktrees` | Bound by `IT-HUB-07` (added to `SpecRefs`, modified in `internal/itest/seam_hub_test.go`) |
| `supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests` | Bound by `IT-HUB-11` (added to `SpecRefs`, modified in `internal/itest/seam_hub_test.go`) |
| `supervisor-server-actions/spec.md#Server-side Release Please PR lifecycle manager` | Bound by `IT-HUB-12` (modified in `internal/itest/seam_hub_test.go`) |
| `worker/spec.md#Build \`merged-pr\` and epic closeout squash-merge directly when mergeable and use merge-only sync when required` | Waived in `.agents/spec-waivers.toml` (`workflow-and-unit-verified`: Build formulas/workflows are verified by `lotan skill eval` & `mise run go:skills:lint`, and `CloseoutFlow` is verified by `internal/supervisorflows/closeout_test.go`; a Go IT over formula prose is prohibited by `docs/testing.md`) |
| `web/spec.md#Inverted per-repository release-train controls and actionable held PR list` | Waived in `.agents/spec-waivers.toml` (`ui-verified`: verified by Playwright + axe-core WCAG 2.2 AA in `mise run hubui:verify` and Vitest in `mise run hubui:test`; `[spec_tests] test_globs` indexes only Go `internal/itest/`) |
| `web/spec.md#Per-repository Dependencies tab for pending dependency updates` | Waived in `.agents/spec-waivers.toml` (`ui-verified`: verified by Playwright + axe-core WCAG 2.2 AA in `mise run hubui:verify` and Vitest in `mise run hubui:test`) |
