# Design: Repository CI/CD, Security Automation, Release Please, and Parallel-Epic Integration Branches (`repo-cicd`)

## 1. PR CI Topology, `setup-ci`, and Static Lints

### 1.1 `setup-ci` Compatibility Across `ubuntu-latest` and `lotan-trusted`
`.github/actions/setup-ci/action.yml` currently assumes `mise` is preinstalled (true inside `registry.rinn.io/ci-mise:latest`, false on GitHub-hosted `ubuntu-latest`).

- Add a conditional bootstrap step before `Install tools`: when `mise` is not on `PATH` (`! command -v mise >/dev/null 2>&1`), install `mise` via `jdx/mise-action@<pinned-sha>` with `install: false` and `cache: false`, keeping `setup-ci` as the sole owner of `mise install $TOOLS` (`[tool_config] locked = true`) and the `actions/cache` main-writer policy.
- Replace root-only cache paths (`/root/.cache/go-build`, `/root/go/pkg/mod`) in `ci.yml` with user-home paths (`~/.cache/go-build`, `~/go/pkg/mod`, `~/.npm`), since `ubuntu-latest` executes as `runner` (`/home/runner`). `actions/cache` expands `~/` natively; Go resolves `GOCACHE`/`GOMODCACHE` relative to `$HOME` when unset.
- Preserve `setup-ci`'s existing cache write discipline: only `push` to `refs/heads/main` saves caches; all other events (`pull_request`, `schedule`, `workflow_dispatch`, tags) restore-only.

### 1.2 Pinned Static Lints & `hubui:build`
- Add `.config/mise/conf.d/repo.toml`:
  - `repo:lint`: runs `actionlint`, `shellcheck` (all `*.sh` under `.config/mise/scripts/` and `.shachar/`), `yamllint` (using `.yamllint.yml` over `.github/` and YAML config files), `taplo check` + `taplo format --check` (over `mise.toml`, `.config/mise/conf.d/*.toml`, `.beads/formulas/*.toml`, `.agents/*.toml`), and `buf lint` (matching `buf.yaml`).
  - `security:govulncheck`: runs `govulncheck ./...` with `depends = ["go:generate"]` (required for gitignored `internal/payload/payload.tar.gz`, `internal/hubui/dist/`, and `internal/hubpb/`), using a pinned tool version (pinned in `mise.toml`/`mise.lock` via `go:golang.org/x/vuln/cmd/govulncheck`).
- Add `.yamllint.yml` at repo root tuned for GitHub Actions YAML (line-length relaxed or disabled for long expressions/hashes, `truthy: { allowed-values: ["true", "false"], check-keys: false }` so `on:` does not trigger `truthy`).
- Add `hubui:build` in `.config/mise/conf.d/go.toml` (`dir = "internal/hubui/web"`, `run = "npm ci --ignore-scripts --no-audit --no-fund && npm run build"`), exercising `tsc --noEmit -p tsconfig.json && vite build`.
- Remove `tevel-untrusted` from `.github/actionlint.yaml` once `ci.yml` no longer references it (retaining `lotan-trusted` for `release.yml`, `nightly_publish.yml`, `nightly_tests.yml`, and `release_rehydrate.yml`).

### 1.3 Parallel `ci.yml` Behind Single `ci` Aggregator Gate
`.github/workflows/ci.yml` triggers on:
```yaml
on:
  pull_request:
    branches: [main, "epic/*"]
  push:
    branches: [main]
```
All jobs run on `ubuntu-latest` with `permissions: contents: read` and `concurrency` cancelling superseded PR runs:

| Job | Tools (`setup-ci`) | Cache | Commands |
|---|---|---|---|
| `static-lint` | `actionlint shellcheck yamllint taplo buf` | none | `mise run repo:lint` |
| `go-lint` | `go node buf golangci-lint` | Go + npm | `mise run go:lint`, `go:adapters:check`, `go:skills:lint`, `go:personas:lint` |
| `go-test` | `go node buf` | Go + npm | `mise run go:test` (with `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0="$GITHUB_WORKSPACE"`) |
| `web-and-harness` | `node` | npm (`~/.npm`, key `**/package-lock.json`) | `mise run hubui:build`, `hubui:test`, `harness-telemetry:lint`, `harness-telemetry:test`, `harness-telemetry:bundle:check` |
| `security` | `go node buf` (+ `govulncheck` & Snyk CLI) | Go + npm | `mise run security:govulncheck`; Snyk Open Source (`snyk test --all-projects --severity-threshold=high`); Snyk Code (`snyk code test --severity-threshold=high`) |
| `pr-title` | none (`amannn/action-semantic-pull-request@<sha>`) | none | Runs only when `github.event_name == 'pull_request' && github.base_ref == 'main'`. Enforces types: `feat`, `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`. |
| `ci` | none (aggregator gate) | none | `if: always()`, `needs: [static-lint, go-lint, go-test, web-and-harness, security, pr-title]`. Verifies every job is `success`, allowing `skipped` **only** for `pr-title` when not a PR targeting `main`. |

Preserving the exact job ID/name `ci` keeps the `main` ruleset's required status check unchanged. `nightly_tests.yml` stays on `lotan-trusted` running `go:test:race` and `go:repro`.

---

## 2. Security & Dependency Automation

### 2.1 Security Scanner Division
- **`govulncheck ./...`:** Go symbol-level reachability analysis across `cmd/...` and `internal/...`; catches actually-called vulnerable Go stdlib/module symbols with low noise.
- **Snyk Open Source (`snyk test --all-projects --severity-threshold=high`):** Scans `go.mod`, `internal/hubui/web/package-lock.json`, and `.shachar/harness/lotan/package-lock.json`, failing on `high` or `critical` vulnerabilities. Because Snyk Open Source already audits both npm lockfiles at `high`+, a separate `npm audit` gate in CI is redundant and omitted to avoid duplicate flaky registry calls.
- **Snyk Code (`snyk code test --severity-threshold=high`):** Static application security testing (SAST) across Go and TypeScript sources, failing on `high`/`critical`.
- **Secret handling:** `SNYK_TOKEN: ${{ secrets.SNYK_TOKEN }}`. On same-repo PRs and `main` pushes, a missing `SNYK_TOKEN` fails closed; if the repository later becomes public, gate Snyk steps on `github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository` so external fork PRs do not fail on unavailable secrets while `govulncheck` still runs.

### 2.2 Renovate (`renovate.json`)
Consistent with `tevel`, configure Renovate via `renovate.json` (with `extends: ["config:recommended", "helpers:pinGitHubActionDigests"]`, `semanticCommits: "enabled"`, `semanticCommitType: "chore"`, `semanticCommitScope: "deps"` so all Renovate PR titles satisfy the `pr-title` Conventional Commits check on `main`, and a weekly schedule):
1. **`gomod`** (`go.mod` / `go.sum`) — grouped weekly (`go-dependencies`), with `postUpdateOptions: ["gomodTidy"]`.
2. **`npm`** (`internal/hubui/web/package.json` and `.shachar/harness/lotan/package.json`) — grouped weekly per workspace (`hubui-npm-dependencies`, `lotan-harness-npm-dependencies`).
3. **`github-actions`** (`.github/workflows/**`, `.github/actions/**`) — grouped weekly (`github-actions`) with full commit SHA digest pinning.
4. **`mise`** (`mise.toml` / `mise.lock`) — grouped weekly (`mise-tools`), keeping pinned CLI/toolchain versions fresh natively.

---

## 3. Versioning, Changelog, Release Please & Release Pipeline Fix

### 3.1 Tag Contract & Release Please Config
`internal/update/release.go:33` (`const TagPrefix = "shachar/"`) and `.config/mise/scripts/shachar-release.sh:48,58` require tags matching `shachar/<X.Y.Z>` (no `v` prefix).

- `release-please-config.json`:
  - `release-type: "simple"`, `component: "shachar"`, `tag-separator: "/"`, `include-component-in-tag: true`, `include-v-in-tag: false`, `changelog-path: "CHANGELOG.md"`.
  - `changelog-sections`:
    - `feat` → `Features` (minor bump)
    - `fix` → `Bug Fixes` (patch bump)
    - `hotfix` → `Hotfixes` (visible in changelog)
    - `perf`, `refactor`, `docs`, `ci`, `chore`, `test`, `build` → hidden or non-bumping per standard config.
  - **Important `hotfix:` bump nuance:** Release Please v4's default semver strategy triggers a patch bump on `fix` / `perf` / `revert` and a minor bump on `feat`, but does **not** treat custom type `hotfix` as a version-bumping type by default. Document clearly in `shachar-pull-request.md` that `fix:` (including `fix(hotfix):`) guarantees a patch bump in Release Please while `hotfix:` is accepted by `pr-title` and rendered in `CHANGELOG.md`.
- `.release-please-manifest.json`: seeded with the current highest stable `shachar/<X.Y.Z>` version (`"0.2.2"` as of Live evidence).

### 3.2 Triggering `release.yml` Without a PAT (`workflow_call`)
GitHub Actions suppresses `on: push: tags` workflows when a tag is pushed with `GITHUB_TOKEN`. Instead of introducing a PAT or GitHub App token, `.github/workflows/release-please.yml` reuses the exact `workflow_call` pattern from `.github/workflows/nightly_publish.yml:122-132`:

```yaml
jobs:
  release-please:
    if: github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    permissions:
      contents: write
      pull-requests: write
    outputs:
      release_created: ${{ steps.release.outputs.release_created }}
      tag_name: ${{ steps.release.outputs.tag_name }}
    steps:
      - id: release
        uses: googleapis/release-please-action@<pinned-sha>
        with:
          config-file: release-please-config.json
          manifest-file: .release-please-manifest.json

  publish-release:
    needs: release-please
    if: needs.release-please.outputs.release_created == 'true' && needs.release-please.outputs.tag_name != ''
    uses: ./.github/workflows/release.yml
    with:
      tag: ${{ needs.release-please.outputs.tag_name }}
    permissions:
      contents: write
      id-token: write
      attestations: write
```

Why this works cleanly with the existing security model:
1. **Vault OIDC preserved:** `release.yml` executes as a reusable workflow on `lotan-trusted`; Vault's `lotan-release` role sees `job_workflow_ref` for `release.yml`, identical to `nightly_publish.yml`.
2. **Idempotent GitHub Release reconciliation:** When Release Please creates the tag `shachar/X.Y.Z` and an initial GitHub Release (with 0 binary assets), `.config/mise/scripts/shachar-release.sh:559-560` hits `shachar_release_reconcile_existing`, sees all 8 release assets pending, uploads them cleanly via `shachar_release_complete_partial`, and proceeds to build/push `registry.rinn.io/shachar-server:<version>` and attest artifacts. (Note: `shachar-release.sh:476` calls `gh release edit --notes-file`, which replaces the GitHub Release body with checksum/verification instructions while `CHANGELOG.md` in git stays intact.)
3. **Zero extra credentials:** Uses only the job-scoped `github.token`.
4. **Ruleset compatibility:** `shachar-release-tags` (ID `29077277`) protects `refs/tags/shachar/*` excluding `*-nightly.*` with admin bypass only. Verify during T9 whether the ruleset allows `github-actions[bot]` bypass directly; if GitHub rulesets require a GitHub App actor for tag bypass, either use a scoped GitHub App token for `release-please.yml` or adjust the tag-ruleset bypass policy.

### 3.3 `release.yml` Main-Push Path Filter Fix
Update `.github/workflows/release.yml:44-52` `on.push.paths` to match `.config/mise/scripts/shachar-nightly-tag.sh:83-86`:
- `cmd/**`, `internal/**`, `proto/**`, `go.mod`, `go.sum`, `buf.yaml`, `.shachar/**`, `.beads/formulas/**`, `.github/workflows/release.yml`, `.config/mise/scripts/shachar-release.sh`, `.config/mise/scripts/shachar-server-image.sh`.

---

## 4. Parallel-Epic Integration Branches (`epic/<id>`) in `shachar`

### 4.1 Scope of Epic vs Non-Epic Drains
In `internal/drains/drains.go:49-61` and `internal/model/runstate.go:70`, `board.Focuses` distinguishes:
- **Epic drain:** `focus.Bead == false` (`focus.Epic` is the epic ID).
- **Single-bead drain:** `focus.Bead == true`.
- **Unfocused backlog:** `candidate.FocusEpic == ""`.

Only children admitted under an **epic drain** (`candidate.FocusEpic != ""` and the matching `focus` in `full.Focuses` has `!focus.Bead`) use an integration branch `epic/<focusEpic>`. Single-bead drains and unfocused runs keep `cfg.Worktree.BaseRef` (`origin/main`) and target branch `main` unchanged.

### 4.2 Worktree Creation & Epic Branch Bootstrap (`internal/worktrees/worktrees.go`)
- Add `EnsureEpicBranch(cfg *config.Config, epicID string, runner process.Runner) (baseRef, targetBranch string, err error)`:
  1. Validate `epicID` is a safe single ref component (`config.ValidRunID(epicID)` and `!strings.HasPrefix(epicID, "-")`).
  2. Derive `remote := RemoteOf(cfg.Worktree.BaseRef)` and `targetBranch = "epic/" + epicID`, `baseRef = remote + "/" + targetBranch`.
  3. Fetch `remote` (`git -C <repo> fetch <remote> --quiet`).
  4. Check `git -C <repo> rev-parse --verify --quiet refs/remotes/<remote>/<targetBranch>`.
  5. If absent, push `cfg.Worktree.BaseRef` to create it on `remote`:
     `git -C <repo> push <remote> <cfg.Worktree.BaseRef>:refs/heads/<targetBranch>`.
     If the push fails (e.g., concurrent worker race), re-fetch `remote` and re-verify `refs/remotes/<remote>/<targetBranch>`; succeed if present, else return the push error.
  6. Return `(baseRef, targetBranch, nil)`.
- Add `EnsureWithBase(cfg *config.Config, beadID, baseRef string, runner process.Runner) (Worktree, error)` and `EnsureForGenerationWithBase(cfg *config.Config, beadID string, generation int, baseRef string, runner process.Runner) (Worktree, error)`. When `baseRef == ""`, default to `cfg.Worktree.BaseRef`, keeping `Ensure` and `EnsureForGeneration` backwards-compatible.

### 4.3 Journal, RunState, Worker Env, and Checkout Refresh
- **Journal & Model (`internal/events/vocabulary.go`, `internal/model/runstate.go`, `internal/model/fold.go`):**
  - Extend `events.RunWorktreeReady` payload with optional `"base_ref"` and `"target_branch"`.
  - Add `BaseRef string` and `TargetBranch string` to `model.RunState` (folded from `run.worktree_ready`; old journals without these keys fold to `""`, meaning default `cfg.Worktree.BaseRef` / `BranchOf(cfg.Worktree.BaseRef)`).
- **Worker Wrapper Contract (`internal/worker/worker.go`, `cmd/shachar/worker_cmd.go`, `internal/scheduler/spawnpane.go`, `internal/scheduler/revive.go`):**
  - Mirror `FlagSpawnBudget` / `EnvSpawnBudget`:
    - `worker.FlagTargetBranch = "target-branch"`
    - `worker.EnvPRBaseBranch = "SHACHAR_PR_BASE_BRANCH"`
  - `Scheduler.wrapAgentArgv` emits `--target-branch <targetBranch>` when non-empty (on both initial spawn in `spawn.go` and revive in `revive.go` from `run.TargetBranch`).
  - `worker.Run` exports `SHACHAR_PR_BASE_BRANCH=<targetBranch>` into the agent environment.
  - `Scheduler.workerSubstitutions` exposes `{base_branch}` (defaulting to `refresh.BranchOf(cfg.Worktree.BaseRef)` when empty).
- **Checkout Refresh (`internal/refresh/refresh.go`):**
  - Add `BaseRef string` to `refresh.Target`; `refresh.Targets(cfg, board)` sets `Target.BaseRef = run.BaseRef` (falling back to `cfg.Worktree.BaseRef`).
  - `refresh.Refresh` compares and rebases each worker checkout against `target.BaseRef` (never `origin/main` when the run's base is `origin/epic/<id>`).

### 4.4 Epic Close & Integration PR Lifecycle (`internal/scheduler/epicclose.go`, `internal/scheduler/focus.go`, `internal/github/github.go`)
Without an integration-PR guard, `closeDrainEpics` would close an epic as soon as its last child bead closes, leaving `epic/<id>` unmerged on the remote. Furthermore, in `internal/scheduler/focus.go:330-355`, `listedDrainScope` retires a drain (`endFocus`) whenever `len(members) == 0` unless `r.closes.failed[drain.Epic]` or `r.closes.deferred[drain.Epic]` is set.

- Add `CreatePullRequest(head, base, title, body string) (*model.PullRequest, error)` to `internal/github.Client` (`CLI` shells out to `gh pr create --head <head> --base <base> --title <title> --body <body>`; `Fake` records and returns a synthetic PR).
- In `closeDrainEpics` (`internal/scheduler/epicclose.go`), before closing a drained epic `E`:
  1. Check if `refs/remotes/<remote>/epic/<E>` exists locally (after fetch / via `git rev-parse --verify --quiet`). If absent, proceed with existing close logic (backwards-compatible for non-branch epics and already-deleted merged epic branches).
  2. If `refs/remotes/<remote>/epic/<E>` exists, check `s.Github.PullRequestForBranch("epic/" + E)`:
     - If `pr != nil && pr.Merged()`: the integration branch has already landed on `main`; proceed to close `E`.
     - If `pr != nil && pr.State == model.PrOpen`: record `out.deferred[drain.Epic] = struct{}{}` (keeping the drain alive in `focus.go:342` so `listedDrainScope` does not retire it and `closeBacklogEpics` does not close it) and hold `E` open with reason `"epic integration PR #<N> (epic/<E> -> <defaultBranch>) is not yet merged"`.
     - If `pr == nil` (or closed without merge): check `git rev-list --count <BaseRef>..<remote>/epic/<E>`. If `0` commits ahead, proceed to close `E`. If `> 0` commits ahead, idempotently call `s.Github.CreatePullRequest("epic/"+E, defaultBranch, fmt.Sprintf("feat(%s): %s", worktrees.Slugify(E), rec.Title), ...)`, record `out.deferred[drain.Epic] = struct{}{}`, and hold `E` open until that PR merges.
- Once the `epic/<E> -> main` PR is squash-merged (deleting `epic/<E>` via `delete_branch_on_merge: true`), the next tick's `closeDrainEpics` closes `E` cleanly.

### 4.5 Skills, Personas & Formulas
- `.shachar/skills/shachar-pull-request.md`: replace hardcoded `origin/main` and `--base main` with `base="${SHACHAR_PR_BASE_BRANCH:-main}"` (`git log "origin/${base}..HEAD" --oneline`, `gh pr create --base "$base" ...`). Update conventional commit type list to `feat`, `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`, noting `fix:` / `fix(hotfix):` for guaranteed Release Please patch bumps.
- `.shachar/personas/release-mechanic.md`: note that `gh pr create` targets `--base "${SHACHAR_PR_BASE_BRANCH:-main}"`.
- `.beads/formulas/shachar-build-direct.formula.toml` and `.beads/formulas/shachar-build.formula.toml`: pass `--base "origin/${SHACHAR_PR_BASE_BRANCH:-main}"` to `shachar worktrees setup`, `--base "${SHACHAR_PR_BASE_BRANCH:-main}"` to `gh pr create`, and update `merge`-step `shachar worktrees sync` / `origin/main` references to use `origin/${SHACHAR_PR_BASE_BRANCH:-main}`.

---

## 5. Branch & Merge Governance on `main`

Apply on `tehomio/lotan`:
- Repository merge settings: `allow_squash_merge: true`, `allow_merge_commit: false`, `allow_rebase_merge: false`, `delete_branch_on_merge: true`, `allow_auto_merge: true`.
- `main-protection` ruleset (ID `29077275`): `strict_required_status_checks_policy: true`, required status check `ci`, `required_approving_review_count: 0`, `allowed_merge_methods: ["squash"]`, block force pushes and branch deletion.
- `shachar-release-tags` ruleset (ID `29077277`): ensure Release Please (`github-actions[bot]` / repo workflow actor) is permitted to create `shachar/X.Y.Z` tags (or document the exact bypass actor).
- Repository Actions secret: `SNYK_TOKEN` populated for Snyk Open Source + Snyk Code.
- Renovate GitHub App enabled on `tehomio/lotan`.

## 6. Testing Strategy (per `docs/testing.md`)

- **Workflow & static config:** Verified via `mise run repo:lint` (`actionlint`, `shellcheck`, `yamllint`, `taplo`, `buf lint`) and live PR execution on `ubuntu-latest`.
- **Go scheduler & worktree changes:** Behavior-driven tests through public package interfaces (`internal/worktrees/epic_test.go`, `internal/refresh/refresh_test.go`, `cmd/shachar/worker_cmd_test.go`, `internal/scheduler/epic_branch_test.go`) covering real git bare-remote operations (`EnsureEpicBranch`, concurrent push race, `EnsureWithBase`, refresh rebase onto `origin/epic/<id>`), worker env propagation (`SHACHAR_PR_BASE_BRANCH`), and `closeDrainEpics` PR creation + hold + release-on-merge using `github.Fake`.
- **Skills/personas/adapters:** Verified via `mise run go:adapters:check`, `go:skills:lint`, and `go:personas:lint`.
