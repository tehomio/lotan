# Tasks: Repository CI/CD, Security Automation, Release Please, and Parallel-Epic Integration Branches (`repo-cicd`)

> Engineer owners follow the lowest capable tier per task complexity (`junior-engineer`, `mid-engineer`, `senior-engineer`, `technical-writer`). Parallel tasks in each phase have disjoint file sets.

## Phase 1: Parallel Foundations (Tooling, Renovate, Release Path Filter, Core Go Primitives)

- [ ] **T1. Update `setup-ci` for `ubuntu-latest` and wire pinned static lints + `hubui:build`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `.github/actions/setup-ci/action.yml`, `.yamllint.yml`, `.config/mise/conf.d/repo.toml`, `.config/mise/conf.d/go.toml`, `mise.toml`, `mise.lock`
  - **Acceptance:** `setup-ci` bootstraps `mise` when absent (preserving `lotan-trusted` `ci-mise` behavior and main-only cache writes). `mise run repo:lint` executes `actionlint`, `shellcheck`, `yamllint`, `taplo check`/`taplo format --check`, and `buf lint` cleanly on the repository. `mise run hubui:build` runs `tsc --noEmit && vite build` cleanly. `mise run security:govulncheck` declares `depends = ["go:generate"]` and runs a pinned `govulncheck ./...` cleanly on a fresh checkout.

- [ ] **T2. Add grouped weekly Renovate configuration**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `renovate.json`
  - **Acceptance:** `renovate.json` configures Renovate (consistent with `tevel`) with weekly grouped PRs, `chore(deps)` semantic commit prefix, GitHub Actions SHA digest pinning, and managers covering `gomod` (`/`), `npm` (`/internal/hubui/web` and `/.shachar/harness/lotan`), `github-actions`, and `mise` (`mise.toml`/`mise.lock`). JSON is valid and passes Renovate schema/config validation.

- [ ] **T3. Align `release.yml` main-push path filter with `shachar-nightly-tag.sh`**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `.github/workflows/release.yml`
  - **Acceptance:** `.github/workflows/release.yml` `on.push.paths` includes `cmd/**`, `internal/**`, `proto/**`, `go.mod`, `go.sum`, `buf.yaml`, `.shachar/**`, `.beads/formulas/**`, `.github/workflows/release.yml`, `.config/mise/scripts/shachar-release.sh`, and `.config/mise/scripts/shachar-server-image.sh`; `actionlint` passes; `lotan-trusted` runner and `workflow_call` contract are preserved.

- [ ] **T4. Add epic integration branch primitives in `worktrees`, `model`, `events`, and `refresh`**
  - **Owner:** `mid-engineer`
  - **Depends on:** none
  - **Files:** `internal/worktrees/worktrees.go`, `internal/worktrees/epic_test.go`, `internal/events/vocabulary.go`, `internal/model/runstate.go`, `internal/model/fold.go`, `internal/refresh/refresh.go`, `internal/refresh/refresh_test.go`
  - **Acceptance:** `worktrees.EnsureEpicBranch` creates `epic/<id>` from `cfg.Worktree.BaseRef` on remote if absent (handling concurrent push races idempotently) and rejects dash-led/invalid IDs; `worktrees.EnsureWithBase` / `EnsureForGenerationWithBase` branch from the supplied base ref (defaulting to `cfg.Worktree.BaseRef` when empty); `model.RunState` folds `BaseRef` and `TargetBranch` from `run.worktree_ready`; `refresh.Refresh` rebases each worker against its recorded `Target.BaseRef` rather than `cfg.Worktree.BaseRef`. Behavior-driven unit tests pass under `mise run go:test`.

## Phase 2: Parallel CI Migration, Release Please, and Scheduler Wiring

- [ ] **T5. Migrate `ci.yml` to parallel `ubuntu-latest` jobs behind `ci` aggregator gate + Snyk/`govulncheck` + PR title lint**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `.github/workflows/ci.yml`, `.github/actionlint.yaml`
  - **Acceptance:** `.github/workflows/ci.yml` runs on PRs targeting `main` and `epic/*` plus pushes to `main`, on `ubuntu-latest`, with parallel jobs `static-lint`, `go-lint`, `go-test`, `web-and-harness`, `security` (installing `go node buf` for `go:generate`, running `mise run security:govulncheck` + Snyk Open Source `--all-projects` + Snyk Code failing on `high`/`critical` via `SNYK_TOKEN`), `pr-title` (Conventional Commits on `main` PRs), and `ci` aggregator gate. `tevel-untrusted` is removed from `.github/actionlint.yaml`; `actionlint` and `yamllint` pass.

- [ ] **T6. Add Release Please configuration and workflow triggering `release.yml` via `workflow_call`**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3
  - **Files:** `release-please-config.json`, `.release-please-manifest.json`, `.github/workflows/release-please.yml`
  - **Acceptance:** `release-please-config.json` targets `shachar/<X.Y.Z>` tags (`include-v-in-tag: false`, `component: "shachar"`, `tag-separator: "/"`, `CHANGELOG.md`); `.release-please-manifest.json` is seeded at `"0.2.2"`. `.github/workflows/release-please.yml` runs on pushes to `main` using `github.token` (`contents: write`, `pull-requests: write`) and invokes `./.github/workflows/release.yml` via `workflow_call` with `tag: ${{ needs.release-please.outputs.tag_name }}` when `release_created == 'true'`. `actionlint` and `yamllint` pass.

- [ ] **T7. Wire `epic/<id>` integration branches and epic-close PR lifecycle into `shachar` scheduler and worker**
  - **Owner:** `senior-engineer`
  - **Depends on:** T4
  - **Files:** `internal/worker/worker.go`, `cmd/shachar/worker_cmd.go`, `cmd/shachar/worker_cmd_test.go`, `internal/github/github.go`, `internal/github/fake.go`, `internal/scheduler/spawn.go`, `internal/scheduler/spawnpane.go`, `internal/scheduler/revive.go`, `internal/scheduler/research.go`, `internal/scheduler/claimretry.go`, `internal/scheduler/epicclose.go`, `internal/scheduler/focus.go`, `internal/scheduler/epic_branch_test.go`
  - **Acceptance:** Epic-drain children (`!focus.Bead`) call `EnsureEpicBranch`, create worktrees off `<remote>/epic/<id>`, journal `base_ref`/`target_branch`, and pass `--target-branch epic/<id>` so `shachar worker` exports `SHACHAR_PR_BASE_BRANCH=epic/<id>` (preserved across revives); single-bead drains (`focus.Bead`) and unfocused runs continue targeting `main`. When all children of a drained epic close with unmerged commits on `<remote>/epic/<id>`, `closeDrainEpics` idempotently opens a `feat(<slug>): <epic-title>` PR into `main` via `s.Github` and records `out.deferred[drain.Epic] = struct{}{}` (checking `pr.State == model.PrOpen`) so `listedDrainScope` keeps the drain alive and holds the epic open until merged. `mise run go:test` and `mise run go:lint` pass.

## Phase 3: Skills/Formulas, GitHub Governance, and Documentation

- [ ] **T8. Update pull-request skill, release-mechanic persona, build formulas, and rendered adapters**
  - **Owner:** `junior-engineer`
  - **Depends on:** T7
  - **Files:** `.shachar/skills/shachar-pull-request.md`, `.shachar/personas/release-mechanic.md`, `.beads/formulas/shachar-build-direct.formula.toml`, `.beads/formulas/shachar-build.formula.toml`, `.agents/skills/shachar-pull-request/SKILL.md`, `.agents/agents/**` (as rendered by `go:adapters:render`)
  - **Acceptance:** `shachar-pull-request`, `release-mechanic`, and both `shachar-build*.formula.toml` formulas honor `${SHACHAR_PR_BASE_BRANCH:-main}` for worktree base, `merge`-step `worktrees sync`/rebase target, and `gh pr create --base`, and list the allowed Conventional Commit types (`feat`, `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`). `mise run go:adapters:render`, `go:adapters:check`, `go:skills:lint`, and `go:personas:lint` pass.

- [ ] **T9. Apply GitHub repository merge settings, `main` & tag ruleset governance, Renovate App, and verify `SNYK_TOKEN` secret**
  - **Owner:** `junior-engineer`
  - **Depends on:** T2, T5, T6
  - **Files:** (GitHub API / repository configuration — no tracked files)
  - **Acceptance:** `tehomio/lotan` has squash-only merges enabled, `delete_branch_on_merge: true`, `allow_auto_merge: true`; `main-protection` ruleset (ID `29077275`) enforces `strict_required_status_checks_policy: true`, required status check `ci`, and `0` required approving reviews; `shachar-release-tags` ruleset (ID `29077277`) allows Release Please to create `shachar/X.Y.Z` tags; Renovate is enabled on `tehomio/lotan`; `SNYK_TOKEN` secret is present and verified green on a test PR.

- [ ] **T10. Update repository docs and `openspec/specs/shachar/README.md`**
  - **Owner:** `technical-writer`
  - **Depends on:** T5, T6, T8
  - **Files:** `AGENTS.md`, `docs/scheduler-drains.md`, `openspec/specs/shachar/README.md`
  - **Acceptance:** `AGENTS.md` documents `mise run repo:lint` and `mise run hubui:build`; `docs/scheduler-drains.md` documents the `epic/<id>` integration branch lifecycle, `SHACHAR_PR_BASE_BRANCH`, and epic-close integration PR hold; `openspec/specs/shachar/README.md` records the `repo-cicd` delta on `worker`.
