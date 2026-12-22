# Tasks: Server-Side Release Please PR Lifecycle (`server-release-please-lifecycle`)

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and its relevant linters/UI gates) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Schema, Policy Helpers, Forge Reads & Multi-Component Closeout (3 parallel, strictly file-disjoint) ----
  - id: hubstore-release-prs-v5
    title: Add hubstore migration v6 (hub_release_prs) and ReleasePR CRUD/filter methods
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubstore/migrations.go
      - internal/hubstore/supervisor_state.go
      - internal/hubstore/store_test.go
    spec: |
      - internal/hubstore/migrations.go: append migration version 6 (shared SQLite + Postgres DDL) creating hub_release_prs (PK (hub_repo_id, pr_number), FK hub_repo_id -> hub_repos ON DELETE CASCADE, CHECK constraints on bump_kind IN ('patch','minor','major') and state IN ('discovered','syncing','nudged','awaiting_ci','awaiting_approval','merging','verifying_release','released','failed','held')) and index idx_hub_release_prs_state (state, updated_at). Never modify v1..v4.
      - internal/hubstore/supervisor_state.go:
        - Add ReleasePRState constants (ReleasePRDiscovered, ReleasePRSyncing, ReleasePRNudged, ReleasePRAwaitingCI, ReleasePRAwaitingApproval, ReleasePRMerging, ReleasePRVerifyingRelease, ReleasePRReleased, ReleasePRFailed, ReleasePRHeld), ReleasePR struct, and ReleasePRFilter{HubRepoID string; States []string}.
        - Add GetReleasePR, ListReleasePRs, UpsertReleasePR, DeleteReleasePR to SupervisorStateStore and implement on sqlStore using existing dialect helpers (rebind, formatTime/optTime, isForeignKey).
      - internal/hubstore/store_test.go: add migration v5->v6 upgrade test, ReleasePR upsert/get/list/filter-by-repo-and-state/delete tests, and ON DELETE CASCADE test when deleting a repo.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  - id: releasetrain-and-hubforge-release-pr
    title: Add allowNoChecks readiness, ReleasePleaseComponent parser, shared release-pr-merge approval contract, and selective hubforge PR/workflow reads
    owner: mid-engineer
    depends_on: []
    files:
      - internal/releasetrain/gate.go
      - internal/releasetrain/gate_test.go
      - internal/supervisorflows/release_pr_approval.go
      - internal/supervisorflows/release_pr_approval_test.go
      - internal/hubforge/client.go
      - internal/hubforge/client_test.go
    spec: |
      - internal/releasetrain/gate.go:
        - Add CheckMergeReadinessWithOptions(draft bool, checksState, mergeable, mergeStateStatus string, allowNoChecks bool) (ready bool, code, reason string): keep CheckMergeReadiness delegating with allowNoChecks=false; when allowNoChecks is true, treat empty/"UNKNOWN" checksState as acceptable while still failing closed on FAILURE, PENDING, draft, CONFLICTING/DIRTY, BEHIND, merge != MERGEABLE, and BLOCKED.
        - Add ReleasePleaseComponent(headRef string) string extracting the component path after "--components--" in "release-please--branches--<base>--components--<component>" ("" when absent).
      - internal/supervisorflows/release_pr_approval.go (NEW):
        - Define ReleasePRMergeApprovalKind = "release-pr-merge", ReleasePRApprovalDetails{Repo, HeadSHA, MergeMethod, Component, Version, BumpKind, URL, Gate string; PRNumber int}, ReleasePRApprovalID(repo string, prNumber int, headSHA string) string, and ParseReleasePRApprovalDetails(raw string) (ReleasePRApprovalDetails, error) validating required fields (mirroring RenovateApprovalDetails).
      - internal/hubforge/client.go:
        - Add GetPR(ctx, repo, number) (supervisorforge.PRSummary, string, bool, error) returning hydrated PRSummary, mergeCommitSHA, and merged boolean from GET /pulls/{number} (plus CI hydration when open).
        - Add HydratePRs(ctx, repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) so callers using ListOpenPRSummaries can hydrate only Release Please PRs without hydrating all open PRs.
        - Add WorkflowRunsForSHA(ctx, repo, sha string) ([]github.WorkflowRun, error) on *Client (reusing runsForSHA) and expose GetPR, HydratePRs, WorkflowRunsForSHA, ClosePR, ReopenPR, CIState on *PullRequestsAdapter (or dedicated ReleasePRForge adapter).
      - Add unit tests in gate_test.go, release_pr_approval_test.go, and client_test.go covering allowNoChecks permutations, ReleasePleaseComponent, approval ID/payload validation, GetPR, HydratePRs, and WorkflowRunsForSHA.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass, including internal/hubforge/boundary_test.go.

  - id: closeout-monorepo-component-matching
    title: Support multi-component Release Please PR matching in closeout.Gate
    owner: mid-engineer
    depends_on: []
    files:
      - internal/closeout/gate.go
      - internal/closeout/gate_test.go
    spec: |
      - internal/closeout/gate.go:
        - In releasePleasePRs (and helpers changedPathsForCommit(mergeSHA) and releasePleaseComponentPaths(mergeSHA)), inspect the epic merge commit's changed file paths via `git diff-tree --no-commit-id --name-only -r -m --first-parent <mergeSHA>`.
        - If `release-please-config.json` exists at `<mergeSHA>` (`git show <mergeSHA>:release-please-config.json`), parse its `packages` map (`<dir> -> {component}`) to map each logical component name (e.g. `asherah/zaphon` -> `rust/crates/zaphon`, `mods/ae2otel` -> `java/ae2-otel-mod`) to its repository directory; fall back to matching `<comp>` directly as a directory prefix when absent.
        - When candidate Release Please PRs carry a `--components--<comp>` head ref suffix, match a PR to the epic only if at least one changed path equals the resolved package dir or starts with `<dir>/` (or `<dir> == "."`); single-package PRs (no `--components--`) match unconditionally.
        - If an epic touches multiple components, return the first still-open matching PR while any touched component remains unmerged, and return the covering merged PR only once all touched components' PRs are merged (falling back cleanly to single-PR matching if git cannot inspect changed paths).
      - internal/closeout/gate_test.go: add tests for multi-component monorepo epics with `release-please-config.json` logical-to-path mapping (e.g. `rust/crates/zaphon` -> `asherah/zaphon`), epics touching two components, and single-package repos.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  # ---- Wave 2: ReleasePRManager & Hub Server API (2 parallel, strictly file-disjoint) ----
  - id: hubsupervisor-release-pr-manager
    title: Implement ReleasePRManager lifecycle loop, 1-at-a-time serialization, durable nudge/sync, and release-pr-merge approval cards
    owner: mid-engineer
    depends_on:
      - hubstore-release-prs-v5
      - releasetrain-and-hubforge-release-pr
    files:
      - internal/hubsupervisor/release_prs.go
      - internal/hubsupervisor/release_prs_test.go
      - internal/hubsupervisor/host.go
      - internal/hubsupervisor/host_test.go
    spec: |
      - internal/hubsupervisor/release_prs.go (NEW):
        - Define ReleaseRepoPolicy (Mode, WorkflowName, ReleasePRMerge, AllowNoChecks, MergeMethod, TimeoutMinutes, ComponentsAllow, ComponentsDeny, ComponentMerge map[string]string) and ReleasePRManager with Store, Forge (ListOpenPRSummaries, HydratePRs, GetPR, BranchHeadSHA, UpdateBranch, ClosePR, ReopenPR, MergePR, WorkflowRunsForSHA), Policy func(hubstore.Repo) ReleaseRepoPolicy, OnChange func(hubRepoID string), OnApprovalsChange func(hubRepoID string), OnReleaseTrainChange func(hubRepoID string), NudgeAfter, SyncCooldown, Actor, Now, Log.
        - Implement Tick(ctx) ([]supervisorflows.WakeException, error):
          1. Honor rate-limit backoff (identical to BranchSyncer).
          2. For each repo with Policy.Mode == "release-please":
             - First verify any hub_release_prs rows in verifying_release: if row.MergeSHA == "", resolve merge_sha via GetPR and persist it first; then check WorkflowRunsForSHA for WorkflowName -> released or failed on bad conclusion/timeout; emit wake + audit + OnChange.
             - ListOpenPRSummaries -> filter to baseRef == defaultBranch && (headRef hasPrefix "release-please--" || label "autorelease: pending") -> explicitly ignore release-bump/* -> filter by ComponentsAllow/ComponentsDeny -> HydratePRs only on matched PRs.
             - Reconcile tracked rows whose PR is no longer open via GetPR (merged -> verifying_release + withdraw pending approval; closed unmerged -> withdraw pending approval + DeleteReleasePR).
             - For each open Release Please PR (sorted deterministically by first_seen_at, pr_number):
               - Reset first_seen_at if head_sha changed; withdraw stale release-pr-merge approvals for older SHAs.
               - Handle BEHIND via UpdateBranch (bounded 1 attempt per (head, base) pair, SyncCooldown, max 3/repo/tick; conflict -> failed + wake).
               - Handle CIState == CiUnknown when !AllowNoChecks && waited >= NudgeAfter && row.NudgeSHA != pr.HeadSHA: persist nudge_sha/nudged_at/state="nudged" BEFORE ClosePR + ReopenPR; audit release_pr.nudge.
               - Handle CIState == CiFailure -> failed + wake.
               - Check release_hold -> state="held".
               - Check CheckMergeReadinessWithOptions(..., policy.AllowNoChecks).
               - Determine effective merge mode (human if ClassReleaseMajor or component/repo policy == "human", else auto).
               - If human: ensure deterministic release-pr-merge approval card in hub_approvals, set state="awaiting_approval", publish OnApprovalsChange.
               - If auto: enforce 1-at-a-time per-repo serialization (skip merge if any row in repo is merging/verifying_release); transition to merging, call MergePR, then verifying_release (recording merge_sha/merged_at), audit release_pr.merge, publish OnChange + OnReleaseTrainChange.
      - internal/hubsupervisor/host.go: add optional ReleasePRs *ReleasePRManager and ReleasePRsInterval to Options; clamp Tick, schedule under semaphore "release-prs", expose SyncReleasePRs(ctx) error, route wakes.
      - Add thorough unit tests in release_prs_test.go and host_test.go.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  - id: hubserver-release-prs-api-and-approval
    title: Add GET /api/v1/release-prs, ChangeReleasePRs SSE, and fail-closed release-pr-merge approval execution in hubserver
    owner: mid-engineer
    depends_on:
      - hubstore-release-prs-v5
      - releasetrain-and-hubforge-release-pr
    files:
      - internal/hubserver/auth.go
      - internal/hubserver/auth_test.go
      - internal/hubserver/registry.go
      - internal/hubserver/api.go
      - internal/hubserver/http.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/hubserver/fakeactions_test.go
      - internal/itaudit/manifests.go
    spec: |
      - internal/hubserver/auth.go & auth_test.go: add "release-prs" to supervisorRoute allowlist, and update supervisorAdmitted so GET /api/v1/release-prs admits repo-scoped RoleSupervisor tokens when ?repo= matches an allowed repo or is omitted (delegating collection filtering to handleReleasePRList via p.AllowsRepo), rejecting unauthorized ?repo= with 403.
      - internal/hubserver/registry.go & api.go: add ChangeReleasePRs ChangeKind = "release-prs" and emit `event: release-prs\ndata: {"hubRepoId":...}\n\n` in handleEvents.
      - internal/hubserver/http.go:
        - Register `GET /api/v1/release-prs` -> s.handleReleasePRList.
        - Add optional `ReleaseAllowNoChecks func(repo hubstore.Repo) bool` on Options (defaults to false).
      - internal/hubserver/supervisor_actions.go:
        - Add approvalKindReleasePRMerge = "release-pr-merge" (or use supervisorflows.ReleasePRMergeApprovalKind).
        - Implement handleReleasePRList: accept optional ?repo=<hubRepoId> and ?state=<comma-separated states> (validate states -> 400 on unknown); enforce repo scope for RoleSupervisor tokens (filter results to p.AllowsRepo); return `{"releasePrs": [...]}`.
        - In handleApprovalDecide: route `a.Kind == approvalKindReleasePRMerge && status == hubstore.ApprovalApproved` to decideReleasePRMergeApproval.
        - Implement decideReleasePRMergeApproval (mirroring decideRenovateMergeApproval):
          - Run ALL pre-checks before ResolveApproval so any refusal leaves the card pending and retryable: card pending, PullRequests != nil, ParseReleasePRApprovalDetails valid & matches HubRepoID + TargetRef ("#<n>"), repo exists, no other hub_release_prs row in same repo in merging/verifying_release (409 release-in-flight), rt.ReleaseHold == false (409 release-train-blocked), live PR open & HeadSHA matches (409 head-moved), CheckMergeReadinessWithOptions(..., allowNoChecks) passes (409 <code>), hubcloseout.CheckMerge passes with HumanOverride: true.
          - ResolveApproval -> audit approval.decide -> publish ChangeApprovals -> if hub_release_prs row exists update state="merging" -> execute PullRequests.MergePR -> on success update hub_release_prs to state="verifying_release" & merged_at=now, publish ChangeReleaseTrain + ChangeReleasePRs, audit pr.merge (ok), call approvalDecided, return 200. On merge error update hub_release_prs to failed with last_error, audit pr.merge (failed), publish ChangeReleasePRs, return 502/409.
      - internal/itaudit/manifests.go: register "GET /api/v1/release-prs": {Auth: AuthAdmin, Coverage: unitSupActions} (rebound to IT-HUB-12 in Wave 4).
      - Add tests in supervisor_actions_test.go covering GET /api/v1/release-prs filtering/auth, ChangeReleasePRs SSE, and decideReleasePRMergeApproval (409 retryable refusals + 200 merge + audit + SSE).
    acceptance_tests: |
      `mise run go:test`, `mise run go:lint`, and `mise run go:it:audit` pass.

  # ---- Wave 3: Trusted Config Wiring & Hub UI (2 parallel, strictly file-disjoint) ----
  - id: hubcmd-release-policy-wiring
    title: Parse trusted [repos.<id>.release] and [release_prs] config and wire ReleasePRManager and hubcloseout ReleaseResolver
    owner: mid-engineer
    depends_on:
      - closeout-monorepo-component-matching
      - hubsupervisor-release-pr-manager
      - hubserver-release-prs-api-and-approval
    files:
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/supervisor_config_test.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      - internal/hubcmd/supervisor_config.go:
        - Add top-level [release_prs] table (poll_interval default 2m, nudge_after default 60s, sync_cooldown default 2m; positive duration bounds).
        - Add [repos."<id>".release] table (mode: ""|"none"|"release-please"|"workflow", workflow_name default "release-please", release_pr_merge default "human"|"auto", allow_no_checks default false, merge_method default "squash"|"merge"|"rebase", timeout_minutes default 45 [1..240], and nested [repos."<id>".release.components] with allow []string, deny []string, release_pr_merge map[string]string validating each value is "auto" or "human").
        - Store Release hubsupervisor.ReleaseRepoPolicy on RepoOverride; add (SupervisorConfig).ReleasePolicy(repo hubstore.Repo) hubsupervisor.ReleaseRepoPolicy.
        - ValidateWithRuntime: if any repo configures release.mode == "release-please" without a server forge, fail startup with exit code 2.
      - internal/hubcmd/supervisor_wire.go & hubcmd.go:
        - Wire ReleasePRManager onto hubsupervisor.Host when forgeClient != nil and any repo has release.mode == "release-please" (publishing ChangeReleasePRs, ChangeApprovals, ChangeReleaseTrain).
        - Wire srvOpts.ReleaseAllowNoChecks from effectiveSup.ReleasePolicy(repo).AllowNoChecks.
        - Update closeoutRunner ReleaseResolver to resolve trusted effectiveSup.ReleasePolicy(repo) first (converting to lifecycleconfig.Release when mode != "", populating Workflows with []string{policy.WorkflowName} when mode == "workflow" and WorkflowName != ""), falling back to user-global ResolveReleaseLayered when unconfigured; never read repo files.
      - Add unit tests in supervisor_config_test.go and hubcmd_test.go covering valid/invalid [repos.<id>.release] and [release_prs] configs, missing-forge exit 2, and trusted ReleaseResolver precedence.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  - id: hubui-release-prs-panels
    title: Add Release PRs panel to RepoPage, fleet-wide Active Release PRs to Supervisors, and release-pr-merge approval details
    owner: ux-designer
    depends_on:
      - hubserver-release-prs-api-and-approval
    files:
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/api.ts
      - internal/hubui/web/src/hub.ts
      - internal/hubui/web/src/screens/RepoPage.tsx
      - internal/hubui/web/src/screens/Supervisors.tsx
      - internal/hubui/web/test/releasePRs.test.tsx
      - internal/hubui/web/e2e/fixtures.ts
      - internal/hubui/web/e2e/overview-repos.spec.ts
    spec: |
      - types.ts: add ReleasePRState, ReleasePRView, ReleasePRList, ReleasePRFilter.
      - api.ts: add api.releasePRs(filter?: ReleasePRFilter, signal?: AbortSignal) calling GET /api/v1/release-prs.
      - hub.ts: add "release-prs" to STREAM_EVENTS, add releasePRsVersion to HubState and hubReducer.
      - RepoPage.tsx: add useReleasePRs(hubRepoId) hook (refreshed on releasePRsVersion + reconnectVersion) and ReleasePRsPanel rendered below ReleaseTrainPanel when the repo has tracked Release Please PRs. Show safe https?:// PR link, component, version, bumpKind badge (patch/minor/major), lifecycle state pill, CI/mergeability, release workflow link, and error detail.
      - Supervisors.tsx:
        - Add fleet-wide ActiveReleasePRs panel alongside ServerApprovals (showing active/non-released or failed Release PRs across repos, refreshed on releasePRsVersion + reconnectVersion).
        - Enrich ServerApprovalCard for kind === "release-pr-merge" to narrow approval.details (already parsed JSON unknown on ServerApproval) and render component, version, bumpKind badge, PR link, and head SHA.
      - Add Vitest unit tests (releasePRs.test.tsx) and update Playwright E2E fixtures + specs (overview-repos.spec.ts) verifying both panels, SSE refresh, and release-pr-merge approval rendering with axe-core WCAG 2.2 AA and zero console errors.
    acceptance_tests: |
      `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` pass with zero console errors and zero serious/critical WCAG 2.2 AA violations.

  # ---- Wave 4: Tier-1 Integration Test & Documentation (1 task) ----
  - id: itest-and-docs-release-please-lifecycle
    title: Add IT-HUB-12 integration journey, seal manifests.go, and update scheduler & architecture docs
    owner: mid-engineer
    depends_on:
      - hubcmd-release-policy-wiring
      - hubui-release-prs-panels
    files:
      - internal/itest/seam_hub_test.go
      - internal/itaudit/manifests.go
      - docs/scheduler-web.md
      - docs/scheduler-enterprise.md
      - ARCHITECTURE.md
    spec: |
      - internal/itest/seam_hub_test.go:
        - Register IT-HUB-12 (Boundary: "hub", SpecRefs: ["openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side Release Please PR lifecycle manager", "openspec/specs/lotan/supervisor-server-actions/spec.md#Release Please merge approval cards and fail-closed server execution", "openspec/specs/lotan/supervisor-server-actions/spec.md#Trusted per-repo release policy and multi-component epic closeout"]).
        - Run real compiled lotan-server over loopback fake GitHub + SQLite hubstore + poisoned gh shim with [forge], [release_prs] (short intervals), and [repos."owner/repo".release] verifying:
          1. Legacy release-bump/* PR is ignored; release-please--* PRs appear in GET /api/v1/release-prs.
          2. BEHIND Release Please PR receives UpdateBranch; CIState == CiUnknown triggers exactly 1 close/reopen nudge persisted across a lotan-server restart.
          3. Two ready component PRs merge 1-at-a-time (second waits until first's post-merge release workflow succeeds -> released).
          4. Major (1.0.0) PR opens a release-pr-merge approval card; POST /api/v1/approvals/{id}/decide returns 409 (leaving card pending) under release_hold or head-moved, then 200 when clean and audits approval.decide + pr.merge.
        - Zero time.Sleep; use WaitFor.
      - internal/itaudit/manifests.go: bind "GET /api/v1/release-prs" to "it:IT-HUB-12".
      - Update docs/scheduler-web.md, docs/scheduler-enterprise.md, and ARCHITECTURE.md documenting [repos."<id>".release], [release_prs], hub_release_prs, GET /api/v1/release-prs, ChangeReleasePRs SSE, release-pr-merge approvals, and Hub UI panels.
    acceptance_tests: |
      `mise run go:test:it`, `mise run go:it:audit`, `mise run go:context:lint`, and `mise run repo:lint` pass within budget.

consolidation_docs: []
requires_deploy: true
```
