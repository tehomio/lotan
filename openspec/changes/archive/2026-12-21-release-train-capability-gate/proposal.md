# Proposal: Release-Train Capability Gate (`release-train-capability-gate`)

## Problem

`lotan-server`'s release-train gate (`internal/releasetrain/gate.go`, `internal/hubstore/supervisor_state.go`, `internal/hubsupervisor/release_train_watch.go`, `internal/hubserver/supervisor_actions.go`) and per-repo Hub UI (`internal/hubui/web/src/screens/RepoPage.tsx`) currently treat `accepting-capabilities` as the default mode and assume operators want an approval card nag after every `.0` release. That creates five concrete operational gaps:

1. **Wrong default posture & approval-card noise:** Uninitialized repositories default to `accepting-capabilities` (`internal/hubstore/migrations.go:142`, `internal/hubstore/supervisor_state.go:410`, `internal/hubserver/supervisor_actions.go:258`, `internal/hubsupervisor/adapters.go:59`). When a `.0` tag lands, `ReleaseTrainWatcher` (`internal/hubsupervisor/release_train_watch.go:108-145`) creates a `hub_approvals` prompt card and emits a `capability-window-prompt` supervisor wake even when the team wants to stay in `patch-only` until a human explicitly opts into capability mode.
2. **Release Please bumps & one-off human overrides are unhandled:** `releasetrain.Classify` (`internal/releasetrain/gate.go:78-92`) inspects only Conventional Commit titles and labels without distinguishing Release Please PRs (`release-please--*` / `autorelease: pending`). As a result, a Major Release Please PR (`chore(main): release 1.0.0`) classifies as `patch-safe` and auto-merges in both `hubsupervisor.ServerForge` and `supervisorflows.CloseoutFlow.mergeReleasePR` (`internal/supervisorflows/closeout.go:467-478`), while there is no one-off direct human merge override for a specific held PR that keeps the repo in `patch-only`, and `POST /prs/{n}/closeout` (`internal/hubserver/supervisor_actions.go:920-924`) unnecessarily blocks preparing/archiving/syncing held PRs in `patch-only`.
3. **Held PRs drift behind `main` without continuous server-side sync:** `lotan-server` has no REST `PUT /repos/{owner}/{repo}/pulls/{number}/update-branch` client (`internal/hubforge/client.go`), no persisted conflict backoff, and no continuous background branch sync loop, so held `feat:` and human-gated PRs go stale behind `main` and accumulate merge conflicts while waiting.
4. **No actionable held-PR controls in `ReleaseTrainPanel`:** `ReleaseTrainPanel` (`internal/hubui/web/src/screens/RepoPage.tsx:37-180`) renders held PRs as a comma-separated string with no GitHub links, no CI/sync/conflict status, no manual `Update branch`, and no direct `Merge` button.
5. **No per-repo dependency update visibility:** Renovate and Dependabot PRs have no dedicated per-repo Hub UI view showing semver bump kind (`major`/`minor`/`patch`/`digest`), draft/CI/behind/conflict state, and manual admin `Merge` & `Update branch` controls, nor configurable bot author/label matching in `--supervisor-config`.

## Scope

### In scope
- **Inverted release-train default & silent `.0` return (`internal/hubstore`, `internal/hubsupervisor`, `internal/hubserver`):**
  - Default new/uninitialized repos to `patch-only` via non-destructive forward-only migration v3 (preserving existing explicit `accepting-capabilities` rows verbatim).
  - `ReleaseTrainWatcher` silently returns `accepting-capabilities` repos to `patch-only` on a new `.0` tag (updating `last_major_tag`, recording a `release_train.auto_close` audit row, and publishing SSE `release-train`) with zero `hub_approvals` cards and zero wakes.
  - Retain `Deploy hold` and `Release hold` as separate emergency stop switches.
- **Release Please bump classification, direct human override & closeout in `patch-only` (`internal/releasetrain`, `internal/hubcloseout`, `internal/closeout`, `internal/supervisorflows`, `internal/hubserver`, `internal/cli`):**
  - Classify Release Please PRs into `release-patch` (`X.Y.Z`, `Z > 0`), `release-minor` (`X.Y.0`, `Y > 0`), and `release-major` (`X.0.0`, `X >= 1`, or unparseable/ambiguous fail-closed).
  - Auto-merge `release-patch` and `release-minor` in both `patch-only` and `accepting-capabilities` (unless `Release hold` is active); hold `release-major` from all automated merges in both modes (including `supervisorflows.CloseoutFlow.mergeReleasePR` and `internal/closeout/gate.go`).
  - Add direct-merge-only human override (`override: true`, `RoleAdmin`-only, refused `403` for `RoleSupervisor`) on `POST /api/v1/repos/{repoId}/prs/{number}/merge` requiring matching `headSha`, green CI, mergeable/clean branch, non-draft, and no `Release hold`, keeping the repo in `patch-only`.
  - Allow `POST /api/v1/repos/{repoId}/prs/{number}/closeout` in `patch-only` mode to prepare/archive/sync held PRs without merging.
- **Pure-Go `UpdateBranch` & continuous server-side branch sync (`internal/hubforge`, `internal/hubstore`, `internal/hubsupervisor`, `internal/hubserver`, `internal/hubcmd`, `internal/cli`):**
  - Add `PUT /repos/{owner}/{repo}/pulls/{number}/update-branch` (with `expected_head_sha`, merge commit only, never rebase) and `GET /repos/{owner}/{repo}/git/ref/heads/{branch}` + `base.sha` to `internal/hubforge`.
  - Persist per-PR sync/conflict backoff state in `hub_pr_sync_state` (migration v3) and run `hubsupervisor.BranchSyncer` continuously for held/human-gated PRs (excluding Renovate/Dependabot and Release Please PRs), emitting a deduped `branch-sync-conflict` supervisor wake per `(headSha, baseSha)` conflict.
  - Expose manual `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` and `lotan supervisor pr {list [--held|--deps], merge --override, update-branch}`.
- **Configurable pending dependency updates & per-repo Hub UI (`internal/releasetrain`, `internal/hubcmd`, `internal/hubserver`, `internal/hubui`):**
  - Add `[dependencies]` (`authors` defaulting to `["renovate[bot]", "dependabot[bot]"]`, `labels`) and `[release_train]` (`sync_held_prs`, `sync_interval`) to `--supervisor-config`.
  - Refactor `ReleaseTrainPanel` (inverted `Patch-only (default)` ↔ `Enter capability mode` / `Return to patch-only`, emergency holds, prominent held/human-gated PR list with GitHub links, CI & sync/conflict badges, `Merge` modal, `Update branch`).
  - Add `Dependencies` tab with live count badge on `RepoPage` showing semver bump kind (`major`/`minor`/`patch`/`digest`/`unknown`), draft/CI/behind/conflict status, GitHub links, and admin `Merge` & `Update branch` buttons, verified by `mise run hubui:verify` (Playwright + WCAG 2.2 AA).
- **Tier-1 integration tests & docs (`internal/itest/seam_hub_test.go`, `internal/itaudit/manifests.go`, `docs/scheduler-web.md`, `docs/scheduler-enterprise.md`, `ARCHITECTURE.md`).**

### Out of scope
- "Approve when green" / deferred auto-merge queues for human merges (human merges are strictly direct-merge-only).
- Changing `internal/forge.Forge` (`NO MERGE BY DESIGN`) or allowing `internal/scheduler` to import `internal/hubforge` / `internal/supervisorforge`.
- Running background branch auto-sync on Renovate/Dependabot PRs or Release Please PRs.
- Editing `.lotan/skills/` or `.lotan/workflows/` (existing PR title/label and supervisor closeout instructions remain valid).
- Protobuf or gRPC wire changes (`HubService` is unchanged).

## Settled decisions

1. **Inverted release-train default & lifecycle:**
   - Every repository defaults to `patch-only` mode (replacing `accepting-capabilities` as the default for new/uninitialized rows).
   - Existing explicit `accepting-capabilities` rows in `hub_release_train` are preserved on upgrade (non-destructive migration).
   - Humans explicitly dictate entering `accepting-capabilities` ("Enter capability mode") and may manually return to `patch-only` ("Return to patch-only") at any time.
   - When a `.0` release tag is cut, `ReleaseTrainWatcher` silently returns a repo in `accepting-capabilities` to `patch-only` (recording `last_major_tag`, audit log, and SSE event) without creating a `hub_approvals` prompt card or nagging wake.
   - `Deploy hold` and `Release hold` remain separate emergency stop switches (blocking all deploys / blocking all merges including `fix:` patches).

2. **PR classification, Release Please bumps & human merge override:**
   - Patch (`X.Y.Z`, `Z > 0`) and Minor (`X.Y.0`, `Y > 0`) Release Please PRs auto-merge always (unless `Release hold` is active), regardless of `patch-only` vs `accepting-capabilities`.
   - Major (`X.0.0`, `X >= 1`) Release Please PRs ALWAYS require explicit human merge (held from automated merges even in `accepting-capabilities` mode; completely blocked when `Release hold` is active).
   - Held capability (`feat:`) PRs (and unclassifiable PRs) wait in `patch-only` mode until a human either merges a specific PR individually (a one-off human override that keeps the repo in `patch-only`) or enters capability mode.
   - Human merge from UI/CLI is direct-merge-only when CI is green and the branch is mergeable (pinned to `headSha`, disabled with clear reason while CI is pending/failing or branch is behind/conflicting; no "approve when green" queue).
   - PR closeout (`POST /prs/{n}/closeout`) is permitted to prepare/archive/sync held PRs while in `patch-only` mode (since closeout never merges).

3. **Server-side continuous branch sync:**
   - `lotan-server` continuously keeps held / human-gated PRs (capability PRs held by `patch-only` and non-self-updating human-gated PRs) up to date with `base_ref` (`main`) using GitHub's REST `PUT /repos/{owner}/{repo}/pulls/{number}/update-branch` with `expected_head_sha` (merge commit, never rebase).
   - Includes per-PR conflict backoff (stop retrying a conflicting `(headSha, baseSha)` pair, surface conflict state in API/UI, emit supervisor wake) and manual on-demand Update-branch trigger.
   - Background auto-sync does NOT target Renovate/Dependabot PRs (avoids fighting their rebase flows) or self-updating Release Please PRs.

4. **Per-repo Hub UI & pending dependency updates:**
   - Top `ReleaseTrainPanel`: inverted controls (`Patch-only (default)` ↔ `Enter capability mode` / `Return to patch-only`), separate emergency `Deploy hold` and `Release hold` switches, and a prominent list of held / human-gated PRs (held `feat:` PRs + held Major Release Please PRs) with GitHub links, classification/hold reason, CI & sync/conflict state, direct `Merge` button, and manual `Update branch` button.
   - Dedicated `Dependencies` tab (with live count badge) on `RepoPage`: lists pending open dependency-update PRs matched by configurable bot authors/labels (defaulting to `renovate[bot]` and `dependabot[bot]`, overridable in `--supervisor-config`), showing semver bump kind (`major`/`minor`/`patch`/`digest`), CI & mergeability/behind state, draft badge, direct GitHub link, and manual `Merge` & `Update branch` buttons for human admins.

## Blast-radius & rollback summary

- **Blast radius:**
  - `lotan-server` + `hubstore`: Forward-only migration v3 updates `hub_release_train.mode` SQL default to `'patch-only'` (preserving all existing explicit rows verbatim) and adds `hub_pr_sync_state`. Repositories that never wrote a `hub_release_train` row shift from implicit `accepting-capabilities` to `patch-only` on upgrade; repos with an explicit `accepting-capabilities` row stay in `accepting-capabilities` until a `.0` tag or manual return.
  - HTTP API & CLI: Strictly additive fields on `prView`/`releaseTrainView`, additive `override` boolean on `POST .../prs/{n}/merge`, new `POST .../prs/{n}/update-branch` route, and additive `lotan supervisor pr` flags/subcommand. Zero protobuf or gRPC changes.
  - Closeout & supervisor flows: Major (`X.0.0`) Release Please PRs stop auto-merging in both server and local `CloseoutFlow`, surfacing `WakeReleasePRApproval` and `ReleasePRMerge = "human"`.
  - Hub UI: Refactored `ReleaseTrainPanel` and new `/repos/:client/dependencies` tab.
- **Rollout sequence (expand-then-contract):**
  1. Ship `lotan-server` and `lotan` CLI together. Migration v3 applies idempotently on startup (SQLite and Postgres) without mutating existing `hub_release_train` rows.
  2. Optionally add `[dependencies]` or `[release_train] sync_held_prs` / `sync_interval` overrides to `--supervisor-config` (defaults work out of the box whenever `[forge]` or `--forge-*` is active).
  3. Operators enter capability mode explicitly per repository via Hub UI (`Enter capability mode`) or `lotan supervisor release-train open` when ready to accept `feat:` PRs.
- **Reversibility & rollback:**
  - Rolling back `lotan-server` to the prior release leaves `hub_pr_sync_state` unused and `hub_release_train` schema-compatible (identical column set and CHECK constraint).
  - Background branch sync can be disabled immediately via `[release_train] sync_held_prs = false` without restart side effects; every branch update uses GitHub's non-destructive merge commit endpoint (`PUT .../update-branch` with `expected_head_sha`, never rebase or force-push).
  - Any legacy pending `release-train` approval card from pre-upgrade servers remains resolvable through `POST .../release-train/open` and `POST /api/v1/approvals/{id}/decide`.

## Affected Public Surfaces

- `lotan/supervisor-server-actions` — inverted `patch-only` default, silent `.0` return, Major vs Patch/Minor Release Please classification, direct human override merge, closeout in `patch-only`, server-side continuous branch sync, `POST .../update-branch`, and `[dependencies]`/`[release_train]` `--supervisor-config`.
- `lotan/forge` — pure-Go `hubforge` `PUT /pulls/{n}/update-branch`, `GET /git/ref/heads/{branch}`, and `base.sha` reads while preserving `NO MERGE BY DESIGN` in `internal/forge`, scheduler isolation, and zero `statusCheckRollup`.
- `lotan/web` — inverted `ReleaseTrainPanel` with actionable held/human-gated PR list and dedicated `Dependencies` tab with live count badge, verified by `mise run hubui:verify`.
- `lotan/cli` — `lotan supervisor pr merge --override`, `lotan supervisor pr update-branch`, and `lotan supervisor pr list [--held|--deps]`.
