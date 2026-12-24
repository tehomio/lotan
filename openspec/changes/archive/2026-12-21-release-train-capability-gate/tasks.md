# Tasks: Release-Train Capability Gate (`release-train-capability-gate`)

Parallel waves are strictly file-disjoint. Every package passes `mise run go:test` (and its relevant linters/UI gates) with only its `depends_on` merged.

```yaml
packages:
  # ---- Wave 1: Pure Policy, Schema, Forge REST & Thin CLI (4 parallel, strictly file-disjoint) ----
  - id: releasetrain-classification-and-deps
    title: Add Release Please bump classification, merge readiness, dependency matching, and human override to releasetrain and hubcloseout
    owner: mid-engineer
    depends_on: []
    files:
      - internal/releasetrain/gate.go
      - internal/releasetrain/gate_test.go
      - internal/releasetrain/deps.go
      - internal/releasetrain/deps_test.go
      - internal/hubcloseout/merge.go
      - internal/hubcloseout/merge_test.go
    spec: |
      Extend internal/releasetrain (stdlib-only, zero new deps):
      - gate.go:
        - Add Classification values ClassReleasePatch ("release-patch"), ClassReleaseMinor ("release-minor"), ClassReleaseMajor ("release-major").
        - Add IsReleasePleasePR(headRef string, labels []string) bool: true when headRef starts with "release-please--" or labels contain "autorelease: pending" / "autorelease: tagged" (case-insensitive).
        - Add PRInput{Title, HeadRef string; Labels []string; BeadType string; BeadLabels []string} and ClassifyPR(in PRInput) Classification (keep Classify delegating to ClassifyPR).
        - When IsReleasePleasePR is true: tokenize Title on whitespace/punctuation separators before matching each token against exact semver (so adjacent versions like "release 1.0.0 1.0.1" always yield >1 match); 0 matches, >1 distinct versions, 0.0.0, X >= 1 && Y == 0 && Z == 0 (including prerelease), or any prerelease -> ClassReleaseMajor (fail-closed); Z > 0 -> ClassReleasePatch; Y > 0 && Z == 0 -> ClassReleaseMinor.
        - Update AllowsMerge(mode, releaseHold, c): releaseHold -> (false, "release_hold"); ClassReleasePatch/ClassReleaseMinor/ClassPatchSafe -> (true, "") in both modes; ClassReleaseMajor -> (false, "major_release_requires_human") in BOTH patch-only and accepting-capabilities; ClassCapability -> (false, "capability_not_allowed") in patch-only, (true, "") in accepting-capabilities; ClassUnknown -> (false, "unknown_classification") in patch-only, (true, "") in accepting-capabilities.
        - Add AllowsHumanOverride(releaseHold bool) (bool, string) -> false/"release_hold" when releaseHold, else true/"".
        - Add CheckMergeReadiness(draft bool, checksState, mergeable, mergeStateStatus string) (ready bool, code, reason string) enforcing non-draft, ChecksState == "SUCCESS", Mergeable == "MERGEABLE", and MergeStateStatus not BEHIND/DIRTY/BLOCKED.
      - deps.go:
        - Add DepBumpKind constants (DepBumpMajor="major", DepBumpMinor="minor", DepBumpPatch="patch", DepBumpDigest="digest", DepBumpUnknown="unknown").
        - Add DepMatcher{Authors []string, Labels []string}, DefaultDepMatcher() (authors: ["renovate[bot]", "dependabot[bot]"]), LoginKey(string) string, (DepMatcher).Matches(author string, labels []string) bool (OR across non-empty Authors/Labels), and (DepMatcher).Validate() error.
        - Add ClassifyDependencyBump(title, body string, labels []string) DepBumpKind parsing Renovate/Dependabot titles, labels, markdown tables, version arrows, and digest/lockfile updates (highest bump wins on grouped PRs).
      - internal/hubcloseout/merge.go:
        - Add HeadRef string and HumanOverride bool to MergeRequest.
        - Update CheckMerge to use releasetrain.ClassifyPR (with HeadRef); when HumanOverride is true, check AllowsHumanOverride(req.ReleaseHold) instead of AllowsMerge.
    acceptance_tests: |
      Unit tests in internal/releasetrain/gate_test.go, deps_test.go, and internal/hubcloseout/merge_test.go cover all Release Please bumps (0.14.0, 0.14.1, 1.0.0, 2.0.0, 1.0.1, 1.1.0, unparseable, multi-version, prerelease), patch-only vs accepting-capabilities, releaseHold, HumanOverride, CheckMergeReadiness, DepMatcher, and ClassifyDependencyBump under `mise run go:test` and `mise run go:lint`.

  - id: hubstore-patch-only-default-and-sync-state
    title: Add non-destructive migration v3 (patch-only default + hub_pr_sync_state) in hubstore
    owner: mid-engineer
    depends_on: []
    files:
      - internal/hubstore/migrations.go
      - internal/hubstore/supervisor_state.go
      - internal/hubstore/store_test.go
    spec: |
      - internal/hubstore/migrations.go: append migration v3 (never edit v1 or v2):
        - Shared statements: CREATE TABLE hub_pr_sync_state (hub_repo_id TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE, pr_number INTEGER NOT NULL, head_sha TEXT NOT NULL, base_sha TEXT NOT NULL, status TEXT NOT NULL CHECK (status IN ('synced','conflict','failed')), error_message TEXT NOT NULL DEFAULT '', conflict_notified TEXT NOT NULL DEFAULT '', last_attempt_at TEXT NOT NULL, last_synced_at TEXT, PRIMARY KEY (hub_repo_id, pr_number)).
        - Postgres: ALTER TABLE hub_release_train ALTER COLUMN mode SET DEFAULT 'patch-only'.
        - SQLite: rebuild hub_release_train via hub_release_train_v3 with DEFAULT 'patch-only' copying every existing row verbatim so existing 'accepting-capabilities' rows are preserved non-destructively.
      - internal/hubstore/supervisor_state.go:
        - Update UpsertReleaseTrain default when rt.Mode == "" from ModeAcceptingCapabilities to ModePatchOnly (and update doc comments on ReleaseTrain.Mode and GetReleaseTrain).
        - Add PRSyncSynced="synced", PRSyncConflict="conflict", PRSyncFailed="failed", PRSyncState struct, and SupervisorStateStore methods + sqlStore implementations: GetPRSyncState, ListPRSyncStates, UpsertPRSyncState, DeletePRSyncState, PrunePRSyncStates(ctx, hubRepoID, keepNumbers []int) error.
      - internal/hubstore/store_test.go: update empty-mode release-train test to expect ModePatchOnly; add migration v2->v3 upgrade test proving an existing accepting-capabilities row is preserved while a newly defaulted row gets patch-only; add PRSyncState CRUD and PrunePRSyncStates tests.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; SQLite upgrade test verifies non-destructive preservation of pre-existing accepting-capabilities rows and hub_pr_sync_state cascade/pruning.

  - id: hubforge-update-branch-and-base-sha
    title: Add GitHub REST UpdateBranch, BranchHeadSHA, BaseSHA, and conflict/rate-limit errors to hubforge
    owner: mid-engineer
    depends_on: []
    files:
      - internal/supervisorforge/forge.go
      - internal/hubforge/client.go
      - internal/hubforge/client_test.go
    spec: |
      - internal/supervisorforge/forge.go:
        - Add BaseSHA string to PRSummary.
        - Define sentinel errors ErrUpdateBranchConflict, ErrUpdateBranchHeadMismatch, ErrRateLimited, and RateLimitError{RetryAfter time.Duration, Err error} (Unwrap/Is ErrRateLimited) here so hubforge, hubsupervisor, and hubserver share them without introducing a hubserver -> hubforge import cycle.
      - internal/hubforge/client.go:
        - Add SHA string `json:"sha"` to prWire.Base and populate pr.BaseSHA from detail/list in listOpenPRs.
        - Add BranchHeadSHA(ctx, repo, branch) (string, error) calling GET /repos/{owner}/{repo}/git/ref/heads/{escaped-branch} (validating branch and returned hex SHA).
        - Add UpdateBranch(ctx, repo, number, expectedHeadSHA) error calling PUT /repos/{owner}/{repo}/pulls/{number}/update-branch with {"expected_head_sha": expectedHeadSHA} (merge commit only, never rebase). Map 202/2xx -> nil, 422 expected-head mismatch -> supervisorforge.ErrUpdateBranchHeadMismatch, 422 conflict -> supervisorforge.ErrUpdateBranchConflict, 403 (X-RateLimit-Remaining: 0) or 429 -> *supervisorforge.RateLimitError (parsing Retry-After / X-RateLimit-Reset bounded to 5s..15m).
        - Expose BranchHeadSHA and UpdateBranch on *PullRequestsAdapter.
        - Never reference statusCheckRollup in non-test Go code.
      - internal/hubforge/client_test.go: unit tests for UpdateBranch (202, 422 conflict, 422 head mismatch, 429 Retry-After, 403 X-RateLimit-Reset, invalid inputs), BranchHeadSHA, and BaseSHA population.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass, including internal/supervisorforge/pat_guard_test.go and internal/hubforge/boundary_test.go.

  - id: cli-pr-override-and-update-branch
    title: Add --override, update-branch, and --held/--deps filters to lotan supervisor pr CLI
    owner: junior-engineer
    depends_on: []
    files:
      - internal/cli/supervisor_server_actions.go
      - internal/cli/supervisor_server_actions_test.go
    spec: |
      Update internal/cli/supervisor_server_actions.go:
      - pr list: add --held and --deps booleans (mutually exclusive -> usage exit 2), appending ?kind=held or ?kind=dependencies; display depBumpKind, readyToMerge/notReadyReason, and syncStatus/syncError in text rendering.
      - pr merge: add --override boolean sending "override": true for human admin direct merge override.
      - pr update-branch: add "pr update-branch" subcommand (`pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER`) calling POST /api/v1/repos/{repoId}/prs/{number}/update-branch.
      - Update supervisorServerActionUsage and renderReleaseTrain (showing held PRs with classification/sync state and pending dependency PR count).
      - Add unit tests in internal/cli/supervisor_server_actions_test.go covering all new flags, mutual exclusion, JSON passthrough, and text rendering.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  # ---- Wave 2: Closeout Parity, Server Watcher/BranchSyncer & Hub API (3 parallel, strictly file-disjoint) ----
  - id: closeout-major-release-please-gating
    title: Gate Major Release Please PRs to human merge in closeout.Gate and supervisorflows.CloseoutFlow
    owner: junior-engineer
    depends_on:
      - releasetrain-classification-and-deps
    files:
      - internal/closeout/gate.go
      - internal/closeout/gate_test.go
      - internal/supervisorflows/closeout.go
      - internal/supervisorflows/closeout_test.go
    spec: |
      - internal/closeout/gate.go: in releasePlease when an open Release Please PR is found, classify it via releasetrain.ClassifyPR(PRInput{Title: open.Title, HeadRef: open.HeadRefName, Labels: open.Labels}); if ClassReleaseMajor, set next.ReleasePRMerge = "human" (even if lifecycle release_pr_merge is "auto"). Preserve NO MERGE BY DESIGN.
      - internal/supervisorflows/closeout.go: in mergeReleasePR, if releasetrain.ClassifyPR(PRInput{Title: rp.Title, HeadRef: rp.HeadRef, Labels: rp.Labels}) == releasetrain.ClassReleaseMajor, always emit WakeReleasePRApproval (with facts["major_release"] = true) instead of calling Forge.MergePR, even when r.e.ReleasePRMerge == "auto". Patch/Minor Release Please PRs continue auto-merging when r.e.ReleasePRMerge == "auto".
      - Add unit tests in internal/closeout/gate_test.go and internal/supervisorflows/closeout_test.go covering Major (1.0.0, 2.0.0, unparseable) vs Minor (0.14.0) vs Patch (0.14.1) Release Please PRs.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass; internal/supervisorforge/boundary_test.go passes.

  - id: hubsupervisor-silent-watcher-and-branch-sync
    title: Make ReleaseTrainWatcher silent on .0 tags and implement continuous BranchSyncer with conflict backoff
    owner: mid-engineer
    depends_on:
      - releasetrain-classification-and-deps
      - hubstore-patch-only-default-and-sync-state
      - hubforge-update-branch-and-base-sha
    files:
      - internal/hubsupervisor/adapters.go
      - internal/hubsupervisor/release_train_watch.go
      - internal/hubsupervisor/branch_sync.go
      - internal/hubsupervisor/branch_sync_test.go
      - internal/hubsupervisor/host.go
      - internal/hubsupervisor/host_test.go
    spec: |
      - internal/hubsupervisor/adapters.go:
        - Change releaseTrain(...) missing-row fallback from ModeAcceptingCapabilities to ModePatchOnly.
        - In ServerForge.MergePR, pass HeadRef: pr.HeadRef in hubcloseout.MergeRequest.
      - internal/hubsupervisor/release_train_watch.go:
        - On a newer .0 tag (IsMajorMinorZeroTag && newerRelease): silently set Mode=ModePatchOnly, LastMajorTag=tag, PromptApprovalID="", UpdatedBy=actor, UpdatedAt=now; record hub_action_audit row (action "release_train.auto_close", outcome "ok", detail JSON) via optional Audit field; call OnChange(repo.HubRepoID); create ZERO hub_approvals cards and return ZERO wakes.
      - internal/hubsupervisor/branch_sync.go (NEW):
        - Constants: BranchSyncFlowName="branch-sync", WakeBranchSyncConflict="branch-sync-conflict", DefaultBranchSyncInterval=5m, DefaultBranchSyncMaxUpdatesPerRepo=5, DefaultBranchSyncCooldown=2m.
        - BranchSyncer struct with Store, Forge (2-arg ListOpenPRs(ctx, repo) matching *hubforge.PullRequestsAdapter, BranchHeadSHA, UpdateBranch), Deps releasetrain.DepMatcher, OnChange, MaxUpdatesPerRepo, Cooldown, Actor, Now, Log.
        - Tick(ctx): honors rate-limit backoff; for each repo, lists open PRs & sync states, prunes closed PRs, filters non-draft held/human-gated PRs (!AllowsMerge or label needs-human) EXCLUDING Release Please PRs and Deps.Matches PRs. Clears resolved conflicts on CLEAN PRs. Lazily resolves BranchHeadSHA only when an eligible PR is BEHIND/CONFLICTING/DIRTY. Records conflict on CONFLICTING/DIRTY or supervisorforge.ErrUpdateBranchConflict with persisted backoff on (headSha, baseSha) and once-per-pair WakeBranchSyncConflict (ConflictNotified). Respects Cooldown and MaxUpdatesPerRepo on BEHIND PUT calls; skips conflict recording on supervisorforge.ErrUpdateBranchHeadMismatch; records retryAfter on *supervisorforge.RateLimitError; audits pr.sync and calls OnChange.
      - internal/hubsupervisor/host.go: add optional BranchSync *BranchSyncer and BranchSyncInterval to Options; when o.Tick <= 0, clamp default tick to min(DefaultTick, active WatchInterval, active BranchSyncInterval) with a 50ms floor so short configured intervals fire promptly; initialize syncedAt=o.Now() in New; schedule in startDue under semaphore BranchSyncFlowName; expose SyncBranches(ctx) error; route conflict wakes via h.route.
      - Update host_test.go (including short-interval Tick clamping) and add branch_sync_test.go covering silent .0 return, Major/Minor/Patch Release Please gating in ServerForge, BranchSyncer eligibility, conflict backoff + wake dedup, Renovate/Dependabot/Release Please exclusion, cooldown, and rate-limit backoff.
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  - id: hubserver-gate-override-sync-and-deps-api
    title: Update hubserver release-train default, direct human merge override, closeout in patch-only, update-branch route, and dependency PR views
    owner: mid-engineer
    depends_on:
      - releasetrain-classification-and-deps
      - hubstore-patch-only-default-and-sync-state
      - hubforge-update-branch-and-base-sha
    files:
      - internal/hubserver/http.go
      - internal/hubserver/supervisor_actions.go
      - internal/hubserver/supervisor_actions_test.go
      - internal/hubserver/fakeactions_test.go
      - internal/itaudit/manifests.go
    spec: |
      - internal/hubserver/http.go:
        - Register POST /api/v1/repos/{repoId}/prs/{number}/update-branch -> s.handlePRUpdateBranch.
        - Add Dependencies releasetrain.DepMatcher to Options (if zero-value / both slices nil and not explicitly configured, default via DependenciesSet or DefaultDepMatcher() — use *releasetrain.DepMatcher pointer on Options so nil uses DefaultDepMatcher() while explicit empty matcher is respected).
      - internal/hubserver/supervisor_actions.go:
        - Add UpdateBranch(ctx, repo, number, expectedHeadSHA) error to PullRequests interface (implement on MirrorPullRequests returning explicit unsupported error and on fakePullRequests).
        - Change releaseTrain(...) missing-row default from ModeAcceptingCapabilities to ModePatchOnly.
        - Switch both newPRView and handlePRMerge from releasetrain.Classify to releasetrain.ClassifyPR (passing HeadRef: pr.HeadRef) so Release Please PRs matched by release-please--* classify accurately in API views and audit rows.
        - Enrich prView with baseSha, readyToMerge, notReadyReason, isDependency, depBumpKind, syncStatus, syncError, lastSyncedAt (hydrated from ListPRSyncStates + CheckMergeReadiness + DepMatcher + ClassifyDependencyBump).
        - Enrich releaseTrainView with forgeConfigured, heldPrs (non-dependency PRs with !mergeAllowed), and dependencyPrs (open PRs matching DepMatcher).
        - GET /prs: support optional ?kind=held|dependencies (400 on unknown kind) and hydrate sync state.
        - POST /prs/{n}/merge: add Override bool to prMergeRequest; refuse Override==true for non-admin with 403 + denied audit; pass HeadRef and HumanOverride: body.Override to MergeRequest; when Override==true enforce CheckMergeReadiness (409 with exact readiness code) and ReleaseHold==false (409 release-train-blocked) while keeping repo mode unchanged; publish ChangeReleaseTrain SSE on success.
        - POST /prs/{n}/closeout: remove CheckMerge gate so held PRs can be prepared/archived/synced in patch-only mode.
        - Add handlePRUpdateBranch: verify optional headSha (409 head-moved), call prs.UpdateBranch, persist synced/conflict in hub_pr_sync_state (preserving prev.ConflictNotified when (headSha, baseSha) is unchanged so manual retries never clear wake dedup), map supervisorforge.ErrUpdateBranchConflict -> 409 merge-conflict, supervisorforge.ErrUpdateBranchHeadMismatch -> 409 head-moved, *supervisorforge.RateLimitError -> 429 rate-limited, success -> 202 Accepted + pr.update_branch ok audit + ChangeReleaseTrain SSE. Do NOT import internal/hubforge.
      - internal/itaudit/manifests.go: register "POST /api/v1/repos/{repoId}/prs/{number}/update-branch": {Auth: AuthAdmin, Coverage: unitSupActions} so `mise run go:it:audit` stays green ahead of Wave 4.
      - Update fakeactions_test.go and supervisor_actions_test.go thoroughly.
    acceptance_tests: |
      `mise run go:test`, `mise run go:lint`, and `mise run go:it:audit` pass.

  # ---- Wave 3: Server Wiring & Per-Repo Hub UI (2 parallel, strictly file-disjoint) ----
  - id: hubcmd-sync-and-deps-config-wiring
    title: Wire [dependencies], [release_train] branch sync config, silent watcher audit, and BranchSyncer in lotan-server
    owner: mid-engineer
    depends_on:
      - hubsupervisor-silent-watcher-and-branch-sync
      - hubserver-gate-override-sync-and-deps-api
    files:
      - internal/hubcmd/supervisor_config.go
      - internal/hubcmd/supervisor_config_test.go
      - internal/hubcmd/supervisor_wire.go
      - internal/hubcmd/hubcmd.go
      - internal/hubcmd/hubcmd_test.go
    spec: |
      - internal/hubcmd/supervisor_config.go:
        - Extend releaseTrainTable with SyncHeldPRs *bool `toml:"sync_held_prs"` (default true) and SyncInterval string `toml:"sync_interval"` (default 5m, positive duration).
        - Add optional [dependencies] table (authors []string, labels []string) to supervisorConfigFile; when omitted or authors not defined (check md.IsDefined("dependencies", "authors")), default Authors to DefaultDepMatcher().Authors; validate via DepMatcher.Validate().
        - Expose SyncHeldPRs bool, SyncInterval time.Duration, Dependencies releasetrain.DepMatcher on SupervisorConfig + DefaultSupervisorConfig().
      - internal/hubcmd/supervisor_wire.go & hubcmd.go:
        - Pass &effectiveSup.Dependencies to srvOpts.Dependencies (defaulting to DefaultDepMatcher() when --supervisor-config is absent).
        - Wire ReleaseTrainWatcher.Audit = store and OnChange publishing ChangeReleaseTrain.
        - Construct hubsupervisor.Host whenever supCfg != nil || forgeClient != nil; wire BranchSyncer (Store: store, Forge: forgeClient.PullRequests(), Deps: effectiveSup.Dependencies, OnChange: ChangeReleaseTrain) when forgeClient != nil && effectiveSup.SyncHeldPRs.
      - Update supervisor_config_test.go and hubcmd_test.go (including 503 on POST .../update-branch without forge, GET /release-train returning mode="patch-only" and forgeConfigured=false without forge, and [dependencies]/[release_train] config validation).
    acceptance_tests: |
      `mise run go:test` and `mise run go:lint` pass.

  - id: hubui-release-train-and-dependencies-tab
    title: Refactor ReleaseTrainPanel (inverted controls + held PR actions) and add Dependencies tab to RepoPage
    owner: ux-designer
    depends_on:
      - hubserver-gate-override-sync-and-deps-api
    files:
      - internal/hubui/web/src/types.ts
      - internal/hubui/web/src/api.ts
      - internal/hubui/web/src/screens/RepoPage.tsx
      - internal/hubui/web/src/screens/Dependencies.tsx
      - internal/hubui/web/test/releaseTrain.test.tsx
      - internal/hubui/web/e2e/fixtures.ts
      - internal/hubui/web/e2e/overview-repos.spec.ts
    spec: |
      - types.ts: expand ReleaseTrainPR/PRView (baseRef, headSha, baseSha, draft, mergeable, mergeStateStatus, checksState, readyToMerge, notReadyReason, isDependency, depBumpKind, syncStatus, syncError, lastSyncedAt) and ReleaseTrainView (forgeConfigured, dependencyPrs); add PRMergeResult and PRUpdateBranchResult.
      - api.ts: add mergePR(hubRepoId, number, headSha, opts?: { method?: string; override?: boolean }) and updatePRBranch(hubRepoId, number, headSha?).
      - RepoPage.tsx:
        - Lift ReleaseTrainView state into RepoPage (one GET /release-train shared across ReleaseTrainPanel, tab badge, and Dependencies tab; refresh on releaseTrainVersion SSE and post-action callback).
        - Add ["dependencies", "Dependencies"] to REPO_TABS with live count badge (dependencyPrs.length).
        - Refactor ReleaseTrainPanel: inverted badge "Patch-only (default)" vs "Capability mode"; toggle "Enter capability mode" <-> "Return to patch-only"; remove old .0 approval-card prompt banner and approvals fetch; keep separate emergency "Deploy hold" and "Release hold" switches + optional reason input; render prominent held/human-gated PR list (safe https?:// GitHub link, classification/hold reason, CI & sync/conflict badges, manual "Update branch" button, direct "Merge" button disabled with clear reason when !readyToMerge || releaseHold and opening accessible ConfirmDialog before posting override: true).
      - Dependencies.tsx (NEW):
        - Dedicated tab listing pending dependencyPrs with safe GitHub link, author, branch, semver bump badge (major/minor/patch/digest/unknown), Draft badge, CI & mergeability/behind/conflict state, manual "Update branch" button, and direct "Merge" button (ConfirmDialog + override: true, disabled with clear reason when not ready or under Release hold). Clean empty states and responsive 390px layout.
      - Update test/releaseTrain.test.tsx, e2e/fixtures.ts (default mode "patch-only"), and e2e/overview-repos.spec.ts covering ReleaseTrainPanel (inverted controls, held feat: + major Release Please PRs, Merge confirm modal, Update branch) and Dependencies tab (count badge, bump badges, draft, Merge & Update branch) with axe-core WCAG 2.2 AA and zero console errors.
    acceptance_tests: |
      `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` pass with zero console errors and zero serious/critical WCAG 2.2 AA violations across desktop/mobile x dark/light themes.

  # ---- Wave 4: Tier-1 Integration Tests & Documentation (2 parallel, strictly file-disjoint) ----
  - id: itest-release-train-capability-gate
    title: Update IT-HUB-07, add IT-HUB-08 for release-train capability gate, branch sync, and dependency PRs, and seal manifests.go
    owner: mid-engineer
    depends_on:
      - hubcmd-sync-and-deps-config-wiring
      - cli-pr-override-and-update-branch
    files:
      - internal/itest/seam_hub_test.go
      - internal/itaudit/manifests.go
    spec: |
      - internal/itest/seam_hub_test.go:
        - Update IT-HUB-07 (add `// itaudit:drift-reviewed=release-train-capability-gate`): verify fresh repo starts in patch-only default, POST /prs/2/closeout succeeds (202) on a held capability PR in patch-only without merging, and automated merge of PR #2 is refused 409 in patch-only then merges after release-train/open.
        - Register IT-HUB-08 (Boundary: "hub", SpecRefs: ["openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification", "openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests", "openspec/specs/lotan/supervisor-server-actions/spec.md#Configurable pending dependency-update pull request view"]).
          Start real compiled lotan-server with [forge] + [release_train] (watch=true, short watch_interval & sync_interval) + [dependencies] over loopback fake GitHub + bare upstream git repo + SQLite hubstore + poisoned gh shim:
          1. Verify patch-only default and GET /release-train splits held feat: + Major Release Please (1.0.0) into heldPrs and renovate[bot]/dependabot[bot] into dependencyPrs with bump kinds.
          2. Verify Patch (0.14.1) & Minor (0.14.0) Release Please PRs merge in patch-only; Major (1.0.0) Release Please PR is refused 409 even in accepting-capabilities; RoleSupervisor override:true is refused 403.
          3. Verify RoleAdmin direct merge (override:true) is refused 409 while CI pending or branch behind, succeeds 200 when green & clean while keeping repo in patch-only, and is refused 409 under releaseHold.
          4. Verify continuous BranchSyncer sends PUT /pulls/{n}/update-branch with expected_head_sha for behind held feat: PR, never targets Renovate/Dependabot or Release Please PRs, backs off on 422 conflict for same (headSha, baseSha) surfacing syncStatus="conflict" in GET /prs & GET /release-train, and manual POST /prs/{n}/update-branch returns 202 / 409 merge-conflict.
          5. Push a new v0.15.0 tag to upstream bare repo and WaitFor ReleaseTrainWatcher to silently return an accepting-capabilities repo to patch-only with a release_train.auto_close audit row and zero hub_approvals cards.
      - internal/itaudit/manifests.go: bind POST /api/v1/repos/{repoId}/prs/{number}/update-branch to "it:IT-HUB-08" and /prs* + /release-train* routes to "it:IT-HUB-07,IT-HUB-08".
    acceptance_tests: |
      `mise run go:test:it` and `mise run go:it:audit` pass within budget with zero `time.Sleep`.

  - id: docs-release-train-and-arch
    title: Update docs/scheduler-web.md, docs/scheduler-enterprise.md, and ARCHITECTURE.md for release-train capability gate
    owner: junior-engineer
    depends_on:
      - hubcmd-sync-and-deps-config-wiring
      - cli-pr-override-and-update-branch
      - hubui-release-train-and-dependencies-tab
    files:
      - docs/scheduler-web.md
      - docs/scheduler-enterprise.md
      - ARCHITECTURE.md
    spec: |
      - docs/scheduler-web.md: document inverted patch-only default, silent .0 return (audit + SSE, no approval card), Patch/Minor vs Major Release Please gating, direct human merge override (override:true), closeout allowed in patch-only, POST .../prs/{number}/update-branch, [release_train] sync_held_prs/sync_interval, [dependencies] authors/labels, and Hub UI ReleaseTrainPanel + Dependencies tab.
      - docs/scheduler-enterprise.md: document lotan supervisor pr list [--held|--deps], pr merge --override, pr update-branch, and inverted release-train workflow.
      - ARCHITECTURE.md: update hubstore tables (hub_pr_sync_state), hubsupervisor (BranchSyncer, silent ReleaseTrainWatcher), hubforge (UpdateBranch/BranchHeadSHA), and release-train default invariants.
    acceptance_tests: |
      `mise run go:context:lint` and `mise run repo:lint` pass.

consolidation_docs: []
requires_deploy: false
```
