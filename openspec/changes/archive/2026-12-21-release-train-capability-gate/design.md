# Design: Release-Train Capability Gate (`release-train-capability-gate`)

## 1. Architecture Overview & Codebase Anchors

This change refines the release-train state machine, PR classification, branch synchronization, and Hub UI across the existing `lotan-server` action plane without altering `HubService` gRPC/protobuf contracts or `internal/scheduler`'s `NO MERGE BY DESIGN` boundary:

- **Pure classification & policy (`internal/releasetrain/gate.go`, new `internal/releasetrain/deps.go`):** Stdlib-only package classifying Conventional Commit PRs, Release Please PRs (`release-patch`, `release-minor`, `release-major`), direct-merge readiness preconditions, and dependency-update bot matching + semver bump kinds (`major`/`minor`/`patch`/`digest`/`unknown`).
- **Hub persistence (`internal/hubstore/migrations.go:138-150`, `internal/hubstore/supervisor_state.go:104-160,385-430`):** Forward-only migration v3 updates `hub_release_train.mode` SQL default to `'patch-only'` (non-destructively preserving every existing row) and adds `hub_pr_sync_state` for persisted per-PR sync/conflict backoff.
- **Pure-Go forge REST (`internal/hubforge/client.go:545-700,900-1240`, `internal/supervisorforge/forge.go:30-55`):** Adds `BaseSHA` to `PRSummary`, `BranchHeadSHA` (`GET /repos/{owner}/{repo}/git/ref/heads/{branch}`), and `UpdateBranch` (`PUT /repos/{owner}/{repo}/pulls/{number}/update-branch` with `expected_head_sha`) plus typed conflict / head-mismatch / rate-limit errors.
- **Closeout parity (`internal/hubcloseout/merge.go`, `internal/closeout/gate.go:351-430`, `internal/supervisorflows/closeout.go:467-478`):** Aligns server merge gating, epic closeout gate observation (`ReleasePRMerge = "human"` on major Release Please PRs), and `CloseoutFlow.mergeReleasePR` (`WakeReleasePRApproval` on major Release Please PRs) around `internal/releasetrain`.
- **Server-hosted watcher & continuous sync (`internal/hubsupervisor/release_train_watch.go`, new `internal/hubsupervisor/branch_sync.go`, `internal/hubsupervisor/adapters.go`, `internal/hubsupervisor/host.go`):** Silent `.0` return to `patch-only` (audit + SSE, zero approval cards/wakes) and continuous `BranchSyncer` for held/human-gated PRs with persisted conflict backoff and wake dedup.
- **Hub HTTP API & wiring (`internal/hubserver/http.go`, `internal/hubserver/supervisor_actions.go`, `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/supervisor_wire.go`, `internal/hubcmd/hubcmd.go`):** Single-fetch `GET /release-train` returning both `heldPrs` and `dependencyPrs`, `POST /prs/{n}/merge` direct human override (`override: true`), `POST /prs/{n}/closeout` permitted in `patch-only`, new `POST /prs/{n}/update-branch`, and `[dependencies]` + `[release_train]` config.
- **CLI & Hub UI (`internal/cli/supervisor_server_actions.go`, `internal/hubui/web/src/screens/RepoPage.tsx`, new `internal/hubui/web/src/screens/Dependencies.tsx`):** Updated `lotan supervisor pr` subcommands and refactored `ReleaseTrainPanel` + `Dependencies` tab with WCAG 2.2 AA Playwright verification.

## 2. Route Trade-Off Analysis

Three architectural shapes were compared for branch-sync state persistence and Hub UI PR hydration:

| Option | Ownership & Persistence | Failure Modes / Trade-offs | Verdict |
| --- | --- | --- | --- |
| **Route A (Recommended): Persisted `hub_pr_sync_state` (migration v3) + single-fetch `GET /release-train`** | `lotan-server` persists `(hub_repo_id, pr_number, head_sha, base_sha, status, error, conflict_notified, timestamps)` in SQLite/Postgres; `GET /release-train` performs one `ListOpenPRs` + one `ListPRSyncStates` query and returns both `heldPrs` and `dependencyPrs`. | Requires a small, strictly additive migration v3. Survives pod restarts with zero duplicate conflict wakes or repeated 422s; cold-start UI immediately renders conflict badges; halves GitHub API calls on `RepoPage` load/SSE refresh. | **Adopt.** Lowest steady-state GitHub API load and restart-safe conflict backoff. |
| **Route B: In-memory backoff map + separate `GET /prs?kind=dependencies` UI fetch** | Zero DB schema change; backoff stored in `BranchSyncer` memory; `RepoPage` calls both `GET /release-train` and `GET /prs?kind=dependencies`. | Pod restart forgets conflict backoff and emits duplicate `SupervisorWake`s; doubles `ListOpenPRs` calls (and per-PR detail/CI REST calls) on every `RepoPage` load and SSE tick, risking GitHub rate limits on repos with many open PRs. | Rejected; would only be preferable if DB migrations were frozen. |
| **Route C: Supervisor-laptop / worker-side branch sync via git mirrors** | Sync runs via `git merge` + push over bare mirrors (`hubcloseout.Mirrors`) instead of GitHub's `PUT .../update-branch`. | Requires cloning/fetching mirrors for every held PR on every tick, fails when laptops sleep, duplicates conflict handling, and bypasses GitHub's signed/API-verified merge-commit update flow. | Rejected; contradicts settled decision 3 and `server-forge-access` no-mirror-clone goals. |

## 3. Load-Bearing Assumptions

1. **GitHub App / token permissions:** The configured server forge credential holds `pull_requests: write` and `contents: write` on target repositories (already required for `MergePR` and `PRCloseoutWorker`), which authorizes `PUT /repos/{owner}/{repo}/pulls/{number}/update-branch`. If a token lacks permission on a fork PR, GitHub returns `403`/`422`; `BranchSyncer` surfaces the scrubbed error and backs off cleanly without crashing.
2. **No foreign keys reference `hub_release_train`:** Verified in `internal/hubstore/migrations.go:22-160` (`hub_release_train` references `hub_repos`, and nothing references `hub_release_train`), making the SQLite table rebuild in migration v3 safe under `PRAGMA foreign_keys = ON`.
3. **Single `ListOpenPRs` fan-out stays within GitHub rate limits:** `hubforge.Client.ListOpenPRs` caps at 200 open PRs (`listPages = 2`). Combining `heldPrs` and `dependencyPrs` into one `GET /release-train` pass and skipping `BranchHeadSHA` when no eligible PR is `BEHIND`/`CONFLICTING`/`DIRTY` keeps steady-state API traffic bounded.
4. **Release Please PR titles carry a single target version:** Release Please default titles (`chore(main): release X.Y.Z` or `chore(main): release <pkg> X.Y.Z`) carry one semver. Multi-package PRs with no version or multiple versions fail closed to `ClassReleaseMajor` (requiring explicit human merge), preventing accidental major auto-merges.

## 4. Database Schema & Migration v3 (`internal/hubstore`)

Append version `3` to `migrations` in `internal/hubstore/migrations.go` (never edit migrations 1–2):

- **Non-destructive `hub_release_train` default change:**
  - Postgres: `ALTER TABLE hub_release_train ALTER COLUMN mode SET DEFAULT 'patch-only'`.
  - SQLite: rebuild `hub_release_train` via `hub_release_train_v3` with `mode TEXT NOT NULL DEFAULT 'patch-only' CHECK (mode IN ('patch-only','accepting-capabilities'))`, copying all existing rows verbatim via `INSERT INTO hub_release_train_v3 (...) SELECT ... FROM hub_release_train`, then `DROP TABLE hub_release_train` and `ALTER TABLE hub_release_train_v3 RENAME TO hub_release_train`.
  - **Invariant:** Every existing row with `mode = 'accepting-capabilities'` is preserved untouched on upgrade.
- **New `hub_pr_sync_state` table (shared SQLite + Postgres DDL):**
  ```sql
  CREATE TABLE hub_pr_sync_state (
    hub_repo_id       TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
    pr_number         INTEGER NOT NULL,
    head_sha          TEXT NOT NULL,
    base_sha          TEXT NOT NULL,
    status            TEXT NOT NULL CHECK (status IN ('synced','conflict','failed')),
    error_message     TEXT NOT NULL DEFAULT '',
    conflict_notified TEXT NOT NULL DEFAULT '',
    last_attempt_at   TEXT NOT NULL,
    last_synced_at    TEXT,
    PRIMARY KEY (hub_repo_id, pr_number)
  )
  ```
- **Go store API (`internal/hubstore/supervisor_state.go`):**
  - `UpsertReleaseTrain` defaults empty `rt.Mode` to `ModePatchOnly` (was `ModeAcceptingCapabilities`).
  - `releaseTrain(...)` helpers in `internal/hubserver/supervisor_actions.go:258` and `internal/hubsupervisor/adapters.go:56` return `Mode: hubstore.ModePatchOnly` on `hubstore.ErrNotFound`.
  - Add `PRSyncSynced = "synced"`, `PRSyncConflict = "conflict"`, `PRSyncFailed = "failed"`, `PRSyncState` struct, and `SupervisorStateStore` methods: `GetPRSyncState`, `ListPRSyncStates`, `UpsertPRSyncState`, `DeletePRSyncState`, `PrunePRSyncStates(ctx, hubRepoID, keepNumbers)`.

## 5. PR Classification, Release Please Bumps & Human Override (`internal/releasetrain`, `internal/hubcloseout`, `internal/closeout`, `internal/supervisorflows`)

### 5.1 Classification (`internal/releasetrain/gate.go`)

Add `PRInput` and `ClassifyPR(in PRInput) Classification` (existing `Classify(prTitle, prLabels, beadType, beadLabels)` delegates to `ClassifyPR`):

- **Release Please detection:** `IsReleasePleasePR(headRef string, labels []string) bool` returns `true` when `strings.HasPrefix(headRef, "release-please--")` or `labels` contains `"autorelease: pending"` or `"autorelease: tagged"` (case-insensitive).
- **Release Please bump parsing:** When `IsReleasePleasePR` is `true`, tokenize `in.Title` on whitespace and punctuation separators (`\s`, `,`, `;`, `(`, `)`, `[`, `]`, `/`, `:`) and match each token against `^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$` (avoiding consuming separators across adjacent tokens like `"release 1.0.0 1.0.1"`):
  - Zero matches, >1 distinct matches, `0.0.0`, or `X >= 1 && Y == 0 && Z == 0` (including prerelease `X.0.0-*`) → `ClassReleaseMajor` (`"release-major"`, fail-closed).
  - Non-prerelease `X.Y.Z` with `Z > 0` → `ClassReleasePatch` (`"release-patch"`).
  - Non-prerelease `X.Y.0` with `Y > 0` → `ClassReleaseMinor` (`"release-minor"`).
  - Any other prerelease (e.g. `0.Y.Z-rc.1`) → `ClassReleaseMajor` (fail-closed).
- **Non-Release-Please PRs:** Existing Conventional Commit + capability label / bead type rules (`ClassPatchSafe`, `ClassCapability`, `ClassUnknown`).

### 5.2 Merge Policy Matrix & Direct-Merge Readiness

- `AllowsMerge(mode Mode, releaseHold bool, c Classification) (bool, string)`:
  - `releaseHold == true` → `(false, "release_hold")` for **every** classification.
  - `ClassReleasePatch`, `ClassReleaseMinor`, `ClassPatchSafe` → `(true, "")` in both `ModePatchOnly` and `ModeAcceptingCapabilities`.
  - `ClassReleaseMajor` → `(false, "major_release_requires_human")` in **both** `ModePatchOnly` and `ModeAcceptingCapabilities`.
  - `ClassCapability` → `(false, "capability_not_allowed")` in `ModePatchOnly`, `(true, "")` in `ModeAcceptingCapabilities`.
  - `ClassUnknown` → `(false, "unknown_classification")` in `ModePatchOnly`, `(true, "")` in `ModeAcceptingCapabilities`.
  - Any unknown mode → `(false, "unknown_mode")`.
- `AllowsHumanOverride(releaseHold bool) (bool, string)`: `(false, "release_hold")` when `releaseHold`, else `(true, "")`.
- `CheckMergeReadiness(draft bool, checksState, mergeable, mergeStateStatus string) (ready bool, code string, reason string)`:
  - Refuses in priority order: `draft` (`"pr-draft"`), `checksState == "FAILURE"` (`"ci-failing"`), `checksState == "PENDING"` (`"ci-pending"`), `checksState != "SUCCESS"` (`"ci-unknown"`), `mergeable == "CONFLICTING" || mergeStateStatus == "DIRTY"` (`"pr-conflicting"`), `mergeStateStatus == "BEHIND"` (`"pr-behind"`), `mergeable != "MERGEABLE"` (`"pr-mergeability-unknown"`), `mergeStateStatus == "BLOCKED"` (`"pr-blocked"`).
  - Returns `(true, "", "")` only when non-draft, CI `"SUCCESS"`, `MERGEABLE`, and not `BEHIND`/`DIRTY`/`BLOCKED`.
- `hubcloseout.MergeRequest` gains `HeadRef string` and `HumanOverride bool`. `CheckMerge` classifies with `ClassifyPR`; when `HumanOverride` is `true`, only `AllowsHumanOverride(req.ReleaseHold)` is checked (caller enforces `RoleAdmin` and `CheckMergeReadiness`).
- **Closeout parity:**
  - `internal/closeout/gate.go:397`: when open Release Please PR classifies as `ClassReleaseMajor`, set `next.ReleasePRMerge = "human"` so scheduler, hub closeout, UI, and supervisor agree.
  - `internal/supervisorflows/closeout.go:467`: `mergeReleasePR` checks `ClassifyPR(...) == ClassReleaseMajor` alongside `r.e.ReleasePRMerge != "auto"` and emits `WakeReleasePRApproval` with `facts["major_release"] = true` instead of calling `Forge.MergePR`.

### 5.3 Dependency Matching & Bump Classification (`internal/releasetrain/deps.go`)

- `DepMatcher{Authors []string, Labels []string}`:
  - `DefaultDepMatcher()` returns `Authors: []string{"renovate[bot]", "dependabot[bot]"}`.
  - `LoginKey(s)` folds lowercase, trims `app/` prefix and `[bot]` suffix (matching `hubforge.loginKey`).
  - `Matches(author string, labels []string) bool`: matches when author matches any entry in `Authors` OR any label matches `Labels` (case-insensitive); returns `false` when both lists are empty.
  - `Validate() error`: rejects empty strings, whitespace, or control characters in `Authors` or `Labels`.
- `ClassifyDependencyBump(title, body string, labels []string) DepBumpKind`:
  - Returns `"major"`, `"minor"`, `"patch"`, `"digest"`, or `"unknown"` by inspecting `!:` / `(major)` / `update major` / `major`/`type/major` label / Renovate markdown table `| major|minor|patch|digest|pin|lockFileMaintenance |` / version arrows (`` `1.2.3` -> `2.0.0` `` and `from 1.2.3 to 2.0.0`) / digest & lockfile patterns. Highest bump wins on grouped PRs (`major > minor > patch > digest`).

## 6. Pure-Go Forge REST Additions (`internal/supervisorforge`, `internal/hubforge`)

- Add `BaseSHA string` to `supervisorforge.PRSummary`, and define typed sentinel errors `ErrUpdateBranchConflict`, `ErrUpdateBranchHeadMismatch`, `ErrRateLimited`, and `RateLimitError{RetryAfter time.Duration, Err error}` (implementing `Unwrap` and `Is(ErrRateLimited)`) in `internal/supervisorforge/forge.go` (already imported by `hubforge`, `hubserver`, and `hubsupervisor`, avoiding any test import cycle between `hubserver` and `hubforge`).
- Add `SHA string \`json:"sha"\`` to `prWire.Base` in `internal/hubforge/client.go` (populated in `listOpenPRs` from PR detail/list).
- Add `BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)` calling `GET /repos/{owner}/{repo}/git/ref/heads/{escaped-branch}` (validates branch non-empty, no leading `-`, no control chars; validates returned `object.sha` via `isHexSHA`).
- Add `UpdateBranch(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error` calling `PUT /repos/{owner}/{repo}/pulls/{number}/update-branch` with `{"expected_head_sha": expectedHeadSHA}`:
  - Validates `number > 0` and `isHexSHA(expectedHeadSHA)`.
  - `202` / `2xx` → `nil`.
  - `422` → inspect scrubbed GitHub message: if it mentions `expected head sha` / `expected_head_sha`, return `supervisorforge.ErrUpdateBranchHeadMismatch`; otherwise return `supervisorforge.ErrUpdateBranchConflict` (wrapping `*APIError`).
  - `403` with `X-RateLimit-Remaining: 0` or `429` → return `*supervisorforge.RateLimitError` (parses `Retry-After` or `X-RateLimit-Reset`, capped to `[5s, 15m]`).
- Expose both on `*PullRequestsAdapter`. Never reference `statusCheckRollup` in non-test Go code; `internal/scheduler` never imports `internal/hubforge`.

## 7. Continuous Branch Sync State Machine & Silent Watcher (`internal/hubsupervisor`)

### 7.1 Silent `ReleaseTrainWatcher` (`internal/hubsupervisor/release_train_watch.go`)

When `LatestReleaseTag` returns a tag matching `releasetrain.IsMajorMinorZeroTag(tag)` and `newerRelease(tag, rt.LastMajorTag)`:
1. Upsert `hub_release_train` with `Mode: hubstore.ModePatchOnly`, `LastMajorTag: tag`, `PromptApprovalID: ""`, `UpdatedBy: actor`, `UpdatedAt: now`.
2. Append `hub_action_audit` row (if `Audit != nil`): `ActorRole: "system"`, `ActorName: actor`, `HubRepoID: repo.HubRepoID`, `Action: "release_train.auto_close"`, `Target: tag`, `Outcome: hubstore.AuditOK`, `Reason: "returned to patch-only after " + tag`, `DetailJSON: {"tag", "previousMode", "previousLastMajorTag", "mode"}`.
3. Call `OnChange(repo.HubRepoID)` (SSE `release-train`).
4. Return `nil, nil` — **no** `hub_approvals` row and **no** `SupervisorWake`.

### 7.2 `BranchSyncer` (`internal/hubsupervisor/branch_sync.go`)

Runs in `hubsupervisor.Host` under its own 1-buffered semaphore (`BranchSyncFlowName = "branch-sync"`, default interval `5m`, initial `syncedAt = now` so startup does not race repo registration). In `hubsupervisor.New`, when `o.Tick <= 0`, clamp the default tick to `min(DefaultTick, active WatchInterval, active BranchSyncInterval)` with a `50ms` floor so short configured intervals fire promptly. `BranchSyncer`'s `Forge` interface uses the 2-arg `ListOpenPRs(ctx, repo)` matching `*hubforge.PullRequestsAdapter`:

1. If in rate-limit backoff (`now.Before(retryAfter)`), return `nil, nil`.
2. For each repo in `Store.ListRepos(ctx)`:
   - Load `rt` (`releaseTrain` defaulting to `patch-only`), `open` PRs (`Forge.ListOpenPRs`), and existing `hub_pr_sync_state` rows (`Store.ListPRSyncStates`).
   - Prune closed/merged PRs via `Store.PrunePRSyncStates(ctx, repo.HubRepoID, openNumbers)`.
   - Determine eligible held/human-gated PRs:
     - Skip if `pr.Draft`, `releasetrain.IsReleasePleasePR(pr.HeadRef, pr.Labels)`, or `Deps.Matches(pr.Author, pr.Labels)`.
     - Eligible iff `!allowsAutomatedMerge` (under `rt.Mode`, `rt.ReleaseHold`) OR PR carries label `needs-human`.
   - For each eligible PR:
     - If `pr.Mergeable == "MERGEABLE" && pr.MergeStateStatus == "CLEAN"`: if stored row exists with `Status != PRSyncSynced || HeadSHA != pr.HeadSHA`, update to `PRSyncSynced` (clears resolved conflict) and mark changed.
     - Collect PRs needing action (`CONFLICTING`/`DIRTY` or `BEHIND`).
   - Only if at least one eligible PR is `CONFLICTING`/`DIRTY`/`BEHIND`, resolve `baseSHA` once per distinct `baseRef` via `Forge.BranchHeadSHA` (falling back to `pr.BaseSHA`).
   - For each PR needing action (respecting `MaxUpdatesPerRepo = 5` PUT calls per repo per tick):
     - Pair key: `pairKey = pr.HeadSHA + ":" + baseSHA`.
     - If `pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY"`:
       - Persist `PRSyncConflict` for `(pr.HeadSHA, baseSHA)`; if `prev.ConflictNotified != pairKey`, emit one `WakeBranchSyncConflict` (`flow: "branch-sync"`, `kind: "branch-sync-conflict"`, `dedupKey: "branch-sync|conflict|<repo>|#<n>|<headSha>|<baseSha>"`) and stamp `ConflictNotified = pairKey`; publish `OnChange`. Never call `UpdateBranch`.
     - Else (`pr.MergeStateStatus == "BEHIND"`):
       - **Conflict backoff:** if `prev.Status == PRSyncConflict && prev.HeadSHA == pr.HeadSHA && prev.BaseSHA == baseSHA`, skip without calling GitHub.
       - **Cooldown:** if `prev.HeadSHA == pr.HeadSHA && prev.BaseSHA == baseSHA && now.Sub(prev.LastAttemptAt) < Cooldown (2m)`, skip (prevents re-PUT before GitHub finishes advancing `headSha` or tight-looping transient errors).
       - Call `Forge.UpdateBranch(ctx, repo, pr.Number, pr.HeadSHA)`:
         - `nil`: upsert `PRSyncSynced` (`LastSyncedAt = &now`), audit `pr.sync` `ok`, call `OnChange`, increment `updatesThisRepo`.
         - `supervisorforge.ErrUpdateBranchConflict`: upsert `PRSyncConflict` + `ErrorMessage`, emit `WakeBranchSyncConflict` once per `pairKey` (`ConflictNotified = pairKey`), audit `pr.sync` `failed` (`"merge-conflict"`), call `OnChange`.
         - `supervisorforge.ErrUpdateBranchHeadMismatch`: skip cleanly (head moved; retry next tick, no conflict recorded).
         - `*supervisorforge.RateLimitError`: set `retryAfter = now.Add(rl.RetryAfter)` and stop the tick cleanly (do not mark PR as conflicted).
         - Other error: upsert `PRSyncFailed` with scrubbed error, audit `pr.sync` `failed`, call `OnChange`.

## 8. HTTP API, Auth/RBAC, Config & CLI Contracts

### 8.1 `--supervisor-config` Extensions (`internal/hubcmd/supervisor_config.go`)

```toml
[release_train]
watch = true
watch_interval = "5m"
sync_held_prs = true         # optional bool, default true when server forge is active
sync_interval = "5m"         # optional positive duration, default 5m

[dependencies]
authors = ["renovate[bot]", "dependabot[bot]"]   # optional; omitted uses default, [] disables author matching
labels  = []                                     # optional case-insensitive label matchers
```

- Unknown keys refused at startup (exit `2`).
- `BranchSyncer` runs whenever `forgeClient != nil && effectiveSup.SyncHeldPRs` (including `--forge-*` without `--supervisor-config`, using `DefaultSupervisorConfig()`).

### 8.2 HTTP Routes (`internal/hubserver/http.go`, `supervisor_actions.go`)

- **`GET /api/v1/repos/{repoId}/release-train`** (`RoleAdmin` + repo-scoped `RoleSupervisor`):
  - Returns `mode` (`"patch-only"` default), `lastMajorTag`, `deployHold`, `releaseHold`, `holdReason`, `promptApprovalId`, `updatedBy`, `updatedAt`, `forgeConfigured` (`bool`), `heldPrs` (`[]prView`, non-dependency PRs where `!mergeAllowed`), `dependencyPrs` (`[]prView`, open PRs matching `[dependencies]`), `prsError`.
  - Hydrates all `prView` items from one `ListOpenPRs` + one `ListPRSyncStates` query.
- **`GET /api/v1/repos/{repoId}/prs[?kind=held|dependencies]`** (`RoleAdmin` + repo-scoped `RoleSupervisor`):
  - Each `prView` carries additive fields: `baseSha`, `readyToMerge`, `notReadyReason`, `isDependency`, `depBumpKind`, `syncStatus`, `syncError`, `lastSyncedAt`. Invalid `kind` returns `400 bad-request`.
- **`POST /api/v1/repos/{repoId}/prs/{number}/merge`**:
  - Body: `{"headSha": "...", "method"?: "squash|merge|rebase", "beadId"?: "...", "override"?: bool}`.
  - `override: true` with `RoleSupervisor` → `403 forbidden` + `denied` audit row.
  - `override: true` with `RoleAdmin`:
    - Refuses `409 release-train-blocked` if `rt.ReleaseHold` is `true`.
    - Refuses `409 head-moved` if `pr.HeadSHA != body.HeadSHA`.
    - Enforces `releasetrain.CheckMergeReadiness` → `409` with exact code (`pr-draft`, `ci-failing`, `ci-pending`, `ci-unknown`, `pr-conflicting`, `pr-behind`, `pr-mergeability-unknown`, `pr-blocked`).
    - Merges pinned to `headSha`, keeps repo in current mode (`patch-only` stays `patch-only`), audits `pr.merge` `ok` with `override: true`, and publishes SSE `ChangeReleaseTrain`.
- **`POST /api/v1/repos/{repoId}/prs/{number}/closeout`**:
  - Removes `hubcloseout.CheckMerge` gate so held PRs can be prepared/archived/synced in `patch-only` mode (never merges).
- **NEW `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`** (`RoleAdmin` + repo-scoped `RoleSupervisor`, refused `403` for `RoleWorker` and cross-repo supervisors):
  - Body: `{"headSha"?: "..."}`. Verifies `headSha` when supplied (`409 head-moved`).
  - Calls `prs.UpdateBranch(ctx, repo, pr.Number, pr.HeadSHA)`.
  - Responses: `202 Accepted` `{"updated": true, "number": n, "headSha": sha}` (persists `synced`, audits `pr.update_branch` `ok`, publishes SSE `ChangeReleaseTrain`); `409 merge-conflict` (persists `conflict` while preserving `prev.ConflictNotified` when `(headSha, baseSha)` is unchanged, audits `failed`); `409 head-moved`; `429 rate-limited`; `502 forge-error`; `503 unavailable` when forge unconfigured.
- **Unchanged routes with updated semantics:** `POST .../release-train/open` (enters `accepting-capabilities`, still resolves any legacy pending `release-train` approval cards for backwards compatibility) and `POST .../release-train/holds` (`deployHold`, `releaseHold`, `patchOnly: true`).

### 8.3 CLI (`internal/cli/supervisor_server_actions.go`)

- `lotan supervisor pr list --hub-repo R [--held | --deps] [--json]`
- `lotan supervisor pr merge --hub-repo R --head-sha SHA [--method squash|merge|rebase] [--bead ID] [--override] [--json] NUMBER`
- `lotan supervisor pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER`

## 9. Hub UI Design (`internal/hubui/web/`)

- **Single shared fetch in `RepoPage.tsx`:** Lift `api.releaseTrain(hubRepoId)` state into `RepoPage` (re-fetched on `releaseTrainVersion` SSE and passed `onRefresh` after any mutation), feeding `ReleaseTrainPanel`, the `Dependencies` tab count badge, and the `Dependencies` tab screen without duplicate GitHub calls.
- **`ReleaseTrainPanel`:**
  - Status pill: `Patch-only (default)` vs `Capability mode`.
  - Primary toggle button: `Enter capability mode` (`POST .../release-train/open`) ↔ `Return to patch-only` (`POST .../release-train/holds` `{patchOnly: true}`). Removes the old `.0` approval-card alert banner and `api.approvals` query.
  - Separate emergency `Deploy hold` and `Release hold` checkboxes + optional reason input.
  - Prominent held / human-gated PR list (`heldPrs`): safe `https?://` GitHub link, classification/hold reason (`Major release — human merge required`, `Capability — held in patch-only`, `Unclassified — held in patch-only`, `Release hold`), CI badge, sync/conflict state badge (`Up to date`, `Behind <base>`, `Merge conflict`, `Sync failed`), manual `Update branch` button, and direct `Merge` button (disabled with clear accessible reason when `!readyToMerge || releaseHold`; clicking opens accessible `ConfirmDialog` stating pinned short SHA and one-off override / major release notice, then posts `override: true`).
- **`Dependencies` tab (`internal/hubui/web/src/screens/Dependencies.tsx`):**
  - Added to `REPO_TABS` (`["dependencies", "Dependencies"]`) with live badge showing `dependencyPrs.length` (automatically available in `CommandPalette` and `/repos/:client/dependencies`).
  - Lists each pending dependency PR with safe GitHub link, author, branch, semver bump badge (`major`/`minor`/`patch`/`digest`/`unknown`), `Draft` badge, CI & mergeability/behind/conflict state, manual `Update branch` button, and direct `Merge` button (same `ConfirmDialog` + `override: true` + disabled-reason gating).
  - Clean empty states (standalone repo, unconfigured forge, forge error, zero pending deps), responsive mobile 390px layout with zero horizontal overflow, dark & light theme contrast passing WCAG 2.2 AA (`mise run hubui:verify`).

## 10. Failure Modes, Security & Rollback

- **PR head races:** `expected_head_sha` on `PUT .../update-branch` and `sha` on `PUT .../merge` prevent merging or updating unseen commits; `head-moved` returns `409` without mutating state.
- **Privilege escalation:** `RoleSupervisor` sending `override: true` on `POST .../prs/{n}/merge` is refused `403` and audited `denied`. `RoleWorker` remains blocked `403` on all `/api/*` routes.
- **Untrusted PR text / URLs:** PR titles, errors, and labels are scrubbed before audit/wake/CLI rendering (`term.ScrubTerminalText` / `redact.Secrets`); Hub UI validates `^https?://` before rendering external `href` attributes.
- **GitHub rate limits:** `BranchSyncer` caps `MaxUpdatesPerRepo = 5` per tick, enforces `2m` per-PR cooldown, backs off permanently per `(headSha, baseSha)` conflict, skips `BranchHeadSHA` when no PR is behind/conflicting, and honors `Retry-After`/`X-RateLimit-Reset`.

## 11. Testing Strategy (`docs/testing.md`)

- **Unit tests (`mise run go:test`):**
  - `internal/releasetrain`: classification matrix (Conventional Commits, Release Please patch/minor/major/unparseable/multi-version/prerelease), `AllowsMerge`, `AllowsHumanOverride`, `CheckMergeReadiness`, `DepMatcher`, and `ClassifyDependencyBump`.
  - `internal/hubstore`: migration v2→v3 upgrade preserving existing `accepting-capabilities` rows while defaulting new rows to `patch-only`; `hub_pr_sync_state` CRUD and pruning on SQLite.
  - `internal/hubforge`: `UpdateBranch` (202, 422 conflict, 422 head mismatch, 429/403 rate limit), `BranchHeadSHA`, `BaseSHA`, plus `pat_guard_test.go` and `boundary_test.go`.
  - `internal/closeout` & `internal/supervisorflows`: Major Release Please PR sets `ReleasePRMerge = "human"` and emits `WakeReleasePRApproval`; Patch/Minor auto-merge.
  - `internal/hubsupervisor`: silent `.0` watcher (zero cards/wakes, audit row, `patch-only`), `BranchSyncer` eligibility, conflict backoff + deduped wake, cooldown, rate-limit backoff, Renovate/Dependabot/Release Please exclusion.
  - `internal/hubserver`: `patch-only` default, `override: true` RBAC + readiness enforcement, closeout permitted in `patch-only`, `POST .../update-branch`, `GET /prs?kind=*`, `GET /release-train` held/dependency split + sync hydration.
  - `internal/hubcmd` & `internal/cli`: `[dependencies]` and `[release_train]` config parsing/validation, `pr list --held|--deps`, `pr merge --override`, `pr update-branch`.
- **UI tests (`mise run hubui:build`, `mise run hubui:test`, `mise run hubui:verify`):** Vitest unit tests + Playwright E2E + axe-core WCAG 2.2 AA across desktop/mobile × dark/light themes covering `ReleaseTrainPanel` and `Dependencies` tab.
- **Tier-1 integration tests (`mise run go:test:it`, `mise run go:it:audit`):** Real compiled `lotan-server` over loopback fake GitHub + SQLite + bare git repo (zero `gh`, zero `time.Sleep`).

## 12. IT Impact

- **`update` `IT-HUB-07`** (`internal/itest/seam_hub_test.go`): Bound to `openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification` (add `// itaudit:drift-reviewed=release-train-capability-gate`). Update to verify new repo starts in `patch-only` default, `POST /prs/{n}/closeout` succeeds on a held capability PR in `patch-only` without merging, and automated merge of a capability PR is refused `409` until `release-train/open`.
- **`add` `IT-HUB-08`** (`internal/itest/seam_hub_test.go`, `Boundary: "hub"`, bringing Tier-1 count from 43 to 44 within the 25–45 target): End-to-end journey on compiled `lotan-server` (zero `gh`) exercising:
  1. `patch-only` default + `GET /release-train` splitting `heldPrs` (held `feat:` + Major Release Please `1.0.0`) from `dependencyPrs` (`renovate[bot]`/`dependabot[bot]` with bump kinds).
  2. Patch (`0.14.1`) / Minor (`0.14.0`) Release Please auto-merge in `patch-only`; Major (`1.0.0`) Release Please blocked `409` even in `accepting-capabilities`; `RoleSupervisor` `override: true` refused `403`.
  3. Admin direct human override (`override: true`): refused `409` while CI pending or branch behind, succeeds `200` once green & clean while keeping repo in `patch-only`, refused `409` under `releaseHold`.
  4. Continuous branch sync (`PUT /pulls/{n}/update-branch` with `expected_head_sha`) on behind held `feat:` PR, skipping Renovate/Dependabot & Release Please PRs, conflict `422` backoff on `(headSha, baseSha)` surfaced in `GET /prs` & `GET /release-train`, and manual `POST /prs/{n}/update-branch`.
  5. Silent `.0` return to `patch-only` on new upstream `.0` tag (`release_train.auto_close` audit row, zero `hub_approvals` cards).
- **`retire`**: none.
- **`internal/itaudit/manifests.go` route registrations:**
  - Add `"POST /api/v1/repos/{repoId}/prs/{number}/update-branch": {Auth: AuthAdmin, Coverage: "it:IT-HUB-08"}` (initially `unitSupActions` in Wave 2 so `go:it:audit` stays green at every merge, upgraded to `"it:IT-HUB-08"` in Wave 4).
  - Upgrade `"GET /api/v1/repos/{repoId}/release-train"`, `"POST /api/v1/repos/{repoId}/release-train/open"`, `"POST /api/v1/repos/{repoId}/release-train/holds"` to `"it:IT-HUB-07,IT-HUB-08"`.
  - Update `"GET /api/v1/repos/{repoId}/prs"`, `"POST /api/v1/repos/{repoId}/prs/{number}/merge"`, `"POST /api/v1/repos/{repoId}/prs/{number}/closeout"` to `"it:IT-HUB-07,IT-HUB-08"`.
