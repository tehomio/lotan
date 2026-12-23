# Tasks: Sync PR Branches Only on Merge Conflicts (`pr-sync-conflicts-only`)

Parallel waves are strictly file-disjoint. Every package editing `internal/itest/seam_hub_test.go` is serialized via `depends_on`, so every PR targeting `epic/<id>` passes `mise run go:test`, `mise run go:test:it`, `mise run go:lint`, and its owning UI/skill/spec checks standalone with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Foundations (3 parallel, strictly file-disjoint) ----
  - id: releasetrain-merge-readiness
    title: Allow BEHIND PRs in CheckMergeReadiness and update IT-HUB-11 override gate
    owner: mid-engineer
    depends_on: []
    files:
      - internal/releasetrain/gate.go
      - internal/releasetrain/gate_test.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/itest/seam_hub_test.go
    spec: |
      In internal/releasetrain/gate.go, remove the `case status == "BEHIND":` refusal
      ("pr-behind") from CheckMergeReadinessWithOptions (lines 314-315) and update the
      doc comments of CheckMergeReadiness and CheckMergeReadinessWithOptions (lines
      283-298) to drop BEHIND and "pr-behind". Keep all other fail-closed refusals intact
      (pr-draft, ci-failing, ci-pending, ci-unknown, pr-conflicting on CONFLICTING/DIRTY,
      pr-mergeability-unknown when merge != MERGEABLE, pr-blocked on BLOCKED).
      Update internal/releasetrain/gate_test.go so BEHIND + MERGEABLE + SUCCESS (and
      allowNoChecks) returns ready == true (code == "").
      Update internal/hubserver/supervisor_actions_test.go (around lines 347-380) so an
      admin override merge on a green MERGEABLE/BEHIND held PR succeeds with 200 (leaving
      the repo in patch-only), while CONFLICTING/DIRTY still fails with 409 pr-conflicting
      and BLOCKED/pending/draft/release_hold still fail as before.
      Update IT-HUB-11 step 3 in internal/itest/seam_hub_test.go (lines 2166-2185) so the
      PR passes `mise run go:test:it` standalone without disturbing step 4's PRs #2-#8:
      replace the `409 pr-behind` check on #3 by setting PR #1 to `CI: "success", State:
      "dirty"` and asserting `409 pr-conflicting`, then switching PR #1 to `State: "behind"`
      and asserting `release_hold` returns `409 release-train-blocked`, clearing the hold,
      and asserting `override: true` merges PR #1 with `200` while `BEHIND` (staying in
      patch-only).
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it`, `mise run go:it:audit`, and `mise run
      go:lint` pass; unit and IT-HUB-11 tests verify CheckMergeReadiness* and admin
      override accept BEHIND + MERGEABLE + passing checks and still reject CONFLICTING,
      DIRTY, BLOCKED, UNKNOWN, draft, failing/pending CI, and release_hold.

  - id: supervisorflows-conflict-only-sync
    title: Make CloseoutFlow and RenovateFlow sync only on CONFLICTING or DIRTY
    owner: mid-engineer
    depends_on: []
    files:
      - internal/supervisorflows/closeout.go
      - internal/supervisorflows/closeout_test.go
      - internal/supervisorflows/renovate.go
      - internal/supervisorflows/renovate_test.go
    spec: |
      In internal/supervisorflows/closeout.go:
      - Add case-insensitive helpers prConflicting(pr) (Mergeable == "CONFLICTING" ||
        MergeStateStatus == "DIRTY") and prReadyBranchState(pr) (!pr.Draft &&
        Mergeable == "MERGEABLE" && (MergeStateStatus == "CLEAN" || "BEHIND")).
      - In drivePR (line 572), call r.syncBranch(ctx, pr) ONLY when prConflicting(pr)
        (remove BEHIND from the sync trigger).
      - In drivePR (line 594) and mergeReleasePR (line 742), replace
        `pr.Draft || pr.MergeStateStatus != "CLEAN"` with `!prReadyBranchState(...)` so
        MERGEABLE + BEHIND PRs squash-merge directly while BLOCKED/UNSTABLE/UNKNOWN/DIRTY/
        CONFLICTING remain fail-closed.
      Update internal/supervisorflows/closeout_test.go (lines 234-275, 532): verify
      MERGEABLE/BEHIND squash-merges directly without calling git merge (and waits cleanly
      for acceptance without syncing when acceptance is pending/remediating), while
      DIRTY and CONFLICTING still run syncBranch (capped at max_rebase_rounds and waking
      merge-conflict on conflict).

      In internal/supervisorflows/renovate.go:
      - In handlePR (line 409), call r.handleConflict ONLY when
        Mergeable == "CONFLICTING" || MergeStateStatus == "DIRTY" (case-insensitive; remove
        BEHIND).
      - In handlePR (line 417), treat Mergeable == "MERGEABLE" && (MergeStateStatus ==
        "CLEAN" || MergeStateStatus == "BEHIND") && (ChecksState == "SUCCESS" || "") as
        green.
      - In handleConflict (line 506), escalate renovate-conflict when no rebase checkbox
        exists on either Mergeable == "CONFLICTING" or MergeStateStatus == "DIRTY".
      Update internal/supervisorflows/renovate_test.go (line 170): verify a green
      MERGEABLE/BEHIND Renovate PR merges directly without ticking the rebase checkbox,
      while CONFLICTING and DIRTY tick the rebase checkbox (or wake renovate-conflict if
      no checkbox exists).
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it`, and `mise run go:lint` pass; unit tests
      cover direct merge on MERGEABLE/BEHIND and conflict sync/rebase/escalation on
      CONFLICTING and DIRTY for both CloseoutFlow and RenovateFlow.

  - id: build-formulas-conflict-only-sync
    title: Update Build formulas, lotan-build workflow, and release-mechanic persona to sync only on conflicts
    owner: mid-engineer
    depends_on: []
    files:
      - .beads/formulas/lotan-build.formula.toml
      - .beads/formulas/lotan-build-direct.formula.toml
      - .lotan/workflows/lotan-build.md
      - .lotan/personas/release-mechanic.md
    spec: |
      Update `merged-pr` in .beads/formulas/lotan-build.formula.toml (line 252; bump
      formula version) and .beads/formulas/lotan-build-direct.formula.toml (line 195 step
      `merge` title "(merge-only sync on conflicts)" and line 210; bump formula version):
      - When `mergeable` is `MERGEABLE` and `mergeStateStatus` is not `DIRTY` (including
        `CLEAN` and `BEHIND`), skip syncing and squash-merge directly.
      - Only when `mergeable` is `CONFLICTING` or `mergeStateStatus` is `DIRTY`, sync via
        `lotan worktrees sync --worktree {{run_worktree}} --base "origin/${LOTAN_PR_BASE_BRANCH:-main}" --strategy merge`,
        resolve conflicts, run `review_carry_forward.py`, push normally, and wait for green
        CI before re-checking the view.
      Update .lotan/workflows/lotan-build.md (line 127) and
      .lotan/personas/release-mechanic.md (line 51: `CONFLICTING` or `DIRTY`; line 55:
      "is mergeable (clean or behind, no sync)") to match the conflict-only rule (keeping
      frontmatter descriptions unchanged unless adapter render is needed).
      Run `mise run go:adapters:render` (commit any rendered adapter diffs if changed, and
      check `mise run go:adapters:check`), `mise run go:personas:lint`,
      `mise run go:skills:lint`, and `mise run go:generate`.
      IMPORTANT (per AGENTS.md): Because .lotan/workflows/lotan-build.md changes, run the
      mandatory skill evaluation gate:
        lotan skill eval prepare --affected origin/main
        lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10
        lotan skill eval score --plan <dir> --json
      Attach the passing score report to the PR/bead (block if credentials/budget absent).
    acceptance_tests: |
      `mise run go:adapters:check`, `mise run go:personas:lint`, `mise run go:skills:lint`,
      `mise run repo:lint`, and `lotan skill eval` score report all pass.

  # ---- Wave 2: PR Closeout & Hub UI (2 parallel, strictly file-disjoint) ----
  - id: hubcloseout-conflict-only-merge
    title: Gate PRCloseoutWorker base-branch merge on GitHub conflict status and update IT-HUB-07/IT-HUB-09
    owner: mid-engineer
    depends_on:
      - releasetrain-merge-readiness
    files:
      - internal/hubcloseout/pr_closeout.go
      - internal/hubcloseout/pr_closeout_test.go
      - internal/itest/seam_hub_test.go
    spec: |
      In internal/hubcloseout/pr_closeout.go:
      - Add isConflictingPR(pr supervisorforge.PRSummary) bool returning true iff
        Mergeable == "CONFLICTING" or MergeStateStatus == "DIRTY" (case-insensitive).
      - In PRCloseoutWorker.closeout (lines 228-241), run the isAncestor + wt.Merge(ctx,
        base) block ONLY when isConflictingPR(pr) is true. Clean behind PRs skip merging
        origin/<default> completely (only archiving active OpenSpec changes if any and
        pushing if HEAD moved).
      - Update the doc comment on PRCloseoutWorker (lines 67-71) to state that base
        merging happens only when GitHub reports conflicts.
      Update internal/hubcloseout/pr_closeout_test.go (lines 170-337):
      - Verify a clean behind PR with an active change archives and pushes without merging
        origin/main (MergedBase == false, Pushed == true, main's commit not in tree).
      - Verify a clean behind PR (MERGEABLE/BEHIND) with no active change pushes nothing
        (MergedBase == false, Pushed == false).
      - Verify a conflicting PR (CONFLICTING/DIRTY) with real conflicts runs wt.Merge,
        aborts cleanly without pushing, and emits WakeMergeConflict with conflicting files.
      - Verify a PR reported as stale DIRTY whose merge actually succeeds cleanly merges
        base and pushes (MergedBase == true, Pushed == true).
      Update IT-HUB-07 and IT-HUB-09 in internal/itest/seam_hub_test.go so `go-integration`
      passes standalone:
      - IT-HUB-07 (lines 1540-1715): add "openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side async PR closeout worker over detached mirror worktrees"
        to SpecRefs; verify clean behind PR #1 (feature/widget) archives its OpenSpec
        change Go-natively and pushes WITHOUT merging main-moved.txt (assert main-moved.txt
        is absent from feature/widget and mainSHA is not an ancestor of feature/widget);
        add a conflicting PR (State: "dirty" modifying the same file edited on main) and
        verify POST .../closeout records a failed pr.closeout.run audit row with reason
        "merge-conflict" without pushing.
      - IT-HUB-09 (lines 3168-3173): update the PR #1 closeout check so clean behind
        feature/widget archives its OpenSpec change without merging main-moved.txt.
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it`, `mise run go:it:audit`, and `mise run
      go:lint` pass; unit tests and IT-HUB-07/IT-HUB-09 verify clean behind archive
      without base merge and conflicting merge-conflict abort/audit.

  - id: hubui-behind-merge-ready
    title: Enable Merge on BEHIND PRs and downgrade Behind badge to neutral in Hub UI
    owner: ux-designer
    depends_on:
      - releasetrain-merge-readiness
    files:
      - internal/hubui/web/src/screens/Dependencies.tsx
      - internal/hubui/web/src/screens/RepoPage.tsx
      - internal/hubui/web/test/releaseTrain.test.tsx
      - internal/hubui/web/test/releasePRs.test.tsx
      - internal/hubui/web/e2e/overview-repos.spec.ts
    spec: |
      In internal/hubui/web/src/screens/Dependencies.tsx (line 66, branchBadge) and
      internal/hubui/web/src/screens/RepoPage.tsx (line 307, releaseMergeBadge):
      - Change the BEHIND badge tone from "warn" to "neutral" (`Behind ${pr.baseRef || "base"}`).
      - Keep "Merge conflict" ("danger"), "Sync failed" ("danger"), "Blocked by branch
        protection" ("warn"), and the manual "Update branch" button intact.
      Update internal/hubui/web/test/releaseTrain.test.tsx, releasePRs.test.tsx, and
      e2e/overview-repos.spec.ts:
      - Update BEHIND fixtures where CI is passing and mergeable is MERGEABLE to reflect
        readyToMerge: true (Merge button enabled; neutral Behind pill), while keeping
        CONFLICTING/DIRTY PRs disabled with Merge conflict danger badge and keeping manual
        Update branch action tests passing.
      Run `mise run hubui:build`, `mise run hubui:test`, `mise run hubui:verify`, and
      `mise run go:generate` (never commit internal/hubui/dist/).
    acceptance_tests: |
      `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` pass with
      zero console errors and zero serious/critical WCAG 2.2 AA violations across desktop/
      mobile x dark/light themes.

  # ---- Wave 3: Server Watchers + Canonical Spec Sync & Docs (2 parallel, strictly file-disjoint) ----
  - id: hubsupervisor-watchers-and-spec-sync
    title: Convert BranchSyncer and ReleasePRManager to conflict-only, update IT-HUB-11/IT-HUB-12, and sync canonical specs + waivers
    owner: mid-engineer
    depends_on:
      - hubcloseout-conflict-only-merge
      - supervisorflows-conflict-only-sync
      - hubui-behind-merge-ready
      - build-formulas-conflict-only-sync
    files:
      - internal/hubsupervisor/branch_sync.go
      - internal/hubsupervisor/branch_sync_test.go
      - internal/hubsupervisor/release_prs.go
      - internal/hubsupervisor/release_prs_test.go
      - internal/hubsupervisor/fake_release_prs_test.go
      - internal/itest/seam_hub_test.go
      - openspec/specs/lotan/supervisor-server-actions/spec.md
      - openspec/specs/lotan/worker/spec.md
      - openspec/specs/lotan/web/spec.md
      - .agents/spec-waivers.toml
    spec: |
      1. In internal/hubsupervisor/branch_sync.go:
         - Repurpose BranchSyncer into a conflict-only watcher for eligible held/human-gated
           PRs (still excluding drafts, Release Please, and Deps). Remove UpdateBranch from
           BranchSyncForge so BranchSyncer cannot call PUT .../update-branch.
         - Keep exported struct fields/constants (MaxUpdatesPerRepo, Cooldown, Actor,
           DefaultBranchSyncMaxUpdatesPerRepo, DefaultBranchSyncCooldown, AuditActionPRSync)
           and [release_train] sync_held_prs config wiring backwards-compatible.
         - Remove unused unexported helpers/fields/imports so `golangci-lint` (`unused`)
           passes cleanly: `maxUpdates()`, `cooldown()`, `actor()`, `syncRun.updates`,
           `syncRun.audit()`, `import "encoding/json"`, and the redundant `fromCall`
           parameter in `conflict()`.
         - Make conflicting(pr) case-insensitive (CONFLICTING || DIRTY).
         - In repo() (lines 234-243): queue only conflicting(pr) PRs into needAction; for
           any eligible non-conflicting PR with Mergeable == "MERGEABLE" (case-insensitive,
           including both CLEAN and BEHIND), call run.clearResolved(ctx, pr) so resolved
           conflicts clear even while BEHIND.
         - In act() (lines 336-383): resolve baseSHA (skipping BranchHeadSHA when nothing
           is conflicting) and record conflict + emit one branch-sync-conflict wake per
           (headSha, baseSha) pair; remove the BEHIND UpdateBranch call path.
         Update internal/hubsupervisor/branch_sync_test.go: verify BEHIND held PRs never
         trigger UpdateBranch or BranchHeadSHA; CONFLICTING/DIRTY held PRs persist conflict
         and wake once per (headSha, baseSha); Release Please / Deps / drafts / non-held
         PRs are skipped; resolved conflicts clear when the PR becomes MERGEABLE (both
         CLEAN and BEHIND); rate limits pause until RetryAfter; Host routes
         branch-sync-conflict wakes; and update TestHostRunFiresShortSyncIntervalPromptly
         (lines 283-305) to use a CONFLICTING/DIRTY PR fixture so OnChange still fires and
         does not hang.

      2. In internal/hubsupervisor/release_prs.go:
         - Remove `if status == "BEHIND" { return r.behind(ctx, pr, &next) }` from handle()
           (lines 781-783), remove unused unexported `behind()`, `syncCooldown()`,
           `r.syncs`, and `maxReleasePRSyncsPerRepo` (for `golangci-lint` `unused`), and
           remove UpdateBranch from ReleasePRForge.
         - Keep exported ReleasePRManager.SyncCooldown, DefaultReleasePRSyncCooldown,
           AuditActionReleasePRSync, and hubstore.ReleasePRSyncing compatibility so
           existing configs and pre-upgrade DB rows continue working cleanly.
         - Keep `if mergeable == "CONFLICTING" || status == "DIRTY" { return r.conflict(...) }`
           so conflicting Release Please PRs transition to failed and emit one
           release-pr-conflict wake per (head, base) pair.
         Update internal/hubsupervisor/release_prs_test.go and fake_release_prs_test.go:
         verify BEHIND Release Please PRs never call UpdateBranch, proceed to CI nudge when
         checks are unknown/held, and auto-merge (or raise an approval card for major/human)
         directly once CI passes; verify CONFLICTING/DIRTY transitions to failed and wakes
         release-pr-conflict once per (head, base) pair.

      3. Update IT-HUB-11 and IT-HUB-12 in internal/itest/seam_hub_test.go:
         - IT-HUB-11 (lines 2022-2310): add "openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests"
           to SpecRefs; set PR #3 to `State: "dirty"` (keep `UpdateConflict: true`) and
           verify BranchSyncer makes ZERO PUT .../update-branch calls for any PR (including
           BEHIND #2, #4, #5, #7), persists `status = "conflict"` in hub_pr_sync_state
           (visible in GET /prs and GET /release-train) for DIRTY #3 without calling
           UpdateBranch, wakes once per (headSha, baseSha), and clears the conflict once
           #3 becomes `State: "behind"` (MERGEABLE); keep manual POST /prs/{n}/update-branch
           checks (`202`, `409 merge-conflict`, `409 head-moved`).
         - IT-HUB-12 (lines 3217-3395): verify BEHIND Release Please PR #11 receives ZERO
           UpdateBranch calls and auto-merges directly once CI turns green (preserving #12
           durable nudge across restart, sequential merge serialization, and #13 major
           approval card).

      4. Sync canonical OpenSpec files and waivers (in the SAME PR as seam_hub_test.go so
         `openspecarchive` delta-sync and `lotan spec check` RuleSpecDrift both pass):
         - Apply the MODIFIED requirements from
           openspec/changes/pr-sync-conflicts-only/specs/lotan/supervisor-server-actions/spec.md,
           worker/spec.md, and web/spec.md verbatim into canonical
           openspec/specs/lotan/supervisor-server-actions/spec.md,
           openspec/specs/lotan/worker/spec.md, and openspec/specs/lotan/web/spec.md.
         - Add three [[waiver]] entries in .agents/spec-waivers.toml:
           * "openspec/specs/lotan/worker/spec.md#Build `merged-pr` and epic closeout squash-merge directly when mergeable and use merge-only sync when required"
             (reason: Build formulas/workflows verified by lotan skill eval and
             go:skills:lint; CloseoutFlow verified by internal/supervisorflows/closeout_test.go).
           * "openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list"
             (reason: verified by Playwright + axe-core WCAG 2.2 AA in mise run hubui:verify
             and Vitest in mise run hubui:test).
           * "openspec/specs/lotan/web/spec.md#Per-repository Dependencies tab for pending dependency updates"
             (reason: verified by Playwright + axe-core WCAG 2.2 AA in mise run hubui:verify
             and Vitest in mise run hubui:test).
    acceptance_tests: |
      `mise run go:test`, `mise run go:test:it`, `mise run go:it:audit`, `mise run go:lint`,
      `mise exec -- go run ./cmd/lotan spec check --diff-base origin/epic/<id>`, and
      `mise exec -- go run ./cmd/lotan spec check --diff-base origin/main` all pass with
      zero spec-drift, zero uncovered requirements, and zero golangci-lint unused errors.

  - id: docs-pr-sync-conflicts-only
    title: Update scheduler-web documentation for conflict-only PR branch sync
    owner: junior-engineer
    depends_on:
      - hubcloseout-conflict-only-merge
      - hubui-behind-merge-ready
      - build-formulas-conflict-only-sync
    files:
      - docs/scheduler-web.md
    spec: |
      Update docs/scheduler-web.md:
      - Around line 163 (`sync_held_prs`): document that BranchSyncer watches held PRs
        for merge conflicts (persisting conflict state and emitting branch-sync-conflict
        wakes without proactively updating BEHIND branches).
      - Around line 169 (`sync_cooldown`): note it is retained for config backwards
        compatibility.
      - Around lines 737 & 745: update "green, clean held PR" to "green, non-conflicting
        held PR (including `BEHIND`)" and replace "the archive and `origin/main` sync still
        land before acceptance runs" with "the archive (and conflict sync when GitHub
        reports `CONFLICTING`/`DIRTY`) still lands before acceptance runs".
      - Around line 757 (`POST .../prs/{number}/update-branch`): note it remains available
        as an explicit on-demand operator action (for example on repositories with GitHub's
        strict up-to-date branch protection enabled).
      - Around lines 839-845 (`Release Please PR lifecycle manager`): remove the claim
        that BEHIND Release Please PRs receive automatic UpdateBranch calls; document that
        BEHIND Release Please PRs proceed directly through CI nudge and merge readiness,
        while CONFLICTING/DIRTY PRs transition to failed and emit release-pr-conflict.
    acceptance_tests: |
      `mise run go:context:lint` and `mise run repo:lint` pass.

consolidation_docs: []
requires_deploy: false
```
