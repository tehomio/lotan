# Proposal: Repository CI/CD, Security Automation, Release Please, and Parallel-Epic Integration Branches (`repo-cicd`)

## Problem

`tehomio/lotan` currently runs PR CI as a single sequential job on the self-hosted `tevel-untrusted` runner (`registry.rinn.io/ci-mise:latest`), leaving several operational and governance gaps:

1. **Monolithic, self-hosted PR CI with unwired linters:** `.github/workflows/ci.yml` executes all Go, JS/TS, skill, and persona checks serially in one job on `tevel-untrusted`. Five pinned tools in `mise.toml` (`actionlint`, `shellcheck`, `yamllint`, `taplo`, `buf`) are never invoked in CI, `internal/hubui/web` runs `vitest` without `npm run build` (`tsc --noEmit && vite build`) or npm caching, and PR CI depends on internal runner availability.
2. **Missing security scanning & dependency automation:** No automated vulnerability or SAST scanning (`govulncheck`, Snyk Open Source, Snyk Code) runs on PRs, and there is no Renovate configuration (`renovate.json`) for Go modules, npm workspaces (`internal/hubui/web`, `.shachar/harness/lotan`), GitHub Actions SHA pins, or `mise.toml`/`mise.lock` tool versions.
3. **Manual versioning, no changelog, and incomplete release path filter:** Stable `shachar/<X.Y.Z>` releases are tagged by hand with no `CHANGELOG.md` or Conventional Commit enforcement, and `.github/workflows/release.yml`'s `main` push `paths:` filter omits `internal/**`, `go.mod`, `go.sum`, `buf.yaml`, `.shachar/**`, and `.beads/formulas/**` that `.config/mise/scripts/shachar-nightly-tag.sh` tracks.
4. **No epic integration branch isolation in `shachar`:** Every child bead of a drained epic branches from `origin/main` and opens PRs directly against `main`, intermixing partial work from parallel epics on `main` and causing premature or fragmented releases instead of merging one coherent `feat:` PR per closed epic.

## Scope

### In scope
- **PR CI migration & parallelization:** Migrate `.github/workflows/ci.yml` to GitHub-hosted `ubuntu-latest` runners with parallel jobs (`static-lint`, `go-lint`, `go-test`, `web-and-harness`, `security`, `pr-title`) gated by a single `ci` aggregator job (preserving the `ci` required status check), triggered on PRs targeting `main` and `epic/*` plus pushes to `main`. Update `.github/actions/setup-ci/action.yml` to bootstrap `mise` when absent and support npm caching.
- **Pinned static lints & hubui build:** Wire `actionlint`, `shellcheck`, `yamllint`, `taplo`, and `buf lint` into a `mise run repo:lint` task, and add `mise run hubui:build` (`tsc --noEmit && vite build`).
- **Security & dependency automation:** Run Snyk Open Source (`--all-projects`), Snyk Code (failing on `high`/`critical`, using `SNYK_TOKEN`), and `govulncheck` in PR CI; add `renovate.json` (matching `tevel`) with weekly grouped PRs covering `gomod`, `npm` (`internal/hubui/web` and `.shachar/harness/lotan`), `github-actions` SHA pins, and `mise` (`mise.toml`/`mise.lock`).
- **Conventional Commits, Release Please, and release pipeline fix:** Enforce Conventional Commit PR titles on `main`; add Release Please (`release-please-config.json`, `.release-please-manifest.json`, `.github/workflows/release-please.yml`) managing `CHANGELOG.md` and `shachar/<X.Y.Z>` tags and invoking `.github/workflows/release.yml` via `workflow_call`; fix `release.yml`'s `main` push path filter to match `shachar-nightly-tag.sh`. Keep `release.yml`, `nightly_publish.yml`, and `nightly_tests.yml` on `lotan-trusted`.
- **`shachar` scheduler & workflow support for `epic/<id>` integration branches:** Update `internal/worktrees`, `internal/model`, `internal/refresh`, `internal/worker`, `internal/github`, `internal/scheduler`, `cmd/shachar`, `.shachar/skills/shachar-pull-request.md`, `.shachar/personas/release-mechanic.md`, and `.beads/formulas/shachar-build*.formula.toml` so epic-drain child beads branch from and PR into `epic/<id>`, while non-epic / single-bead drains continue targeting `main`, and closing an epic opens/awaits the `epic/<id> -> main` integration PR.
- **Branch & merge governance on `main`:** Enforce squash-only merges, `delete_branch_on_merge: true`, `allow_auto_merge: true`, `strict_required_status_checks_policy: true`, `0` required approving reviews, and `ci` as the required status check.

### Out of scope
- Cluster / GitOps deployment of `shachar-server` (remains decoupled from artifact/image publication).
- Migrating `release.yml`, `nightly_publish.yml`, `nightly_tests.yml`, or `release_rehydrate.yml` off `lotan-trusted` (required for Vault OIDC + BuildKit mTLS).
- Signing/notarizing `darwin/arm64` binaries or changing `shachar-release.sh`'s published binary/sidecar contract.

## Settled decisions

1. **End-to-end scope:** CI + Release pipeline through artifact/image publication; cluster/GitOps deployment of `shachar-server` stays decoupled.
2. **PR CI topology & runners:** Migrate PR/main CI (`ci.yml`) from `tevel-untrusted` (`registry.rinn.io/ci-mise:latest`) to GitHub-hosted `ubuntu-latest` runners. Split into parallel jobs behind a single `ci` aggregator gate job (preserving the `ci` required status check), wiring missing pinned tool lints (`actionlint`, `shellcheck`, `yamllint`, `taplo`, `buf lint`), adding npm caching + `hubui` build/typecheck, and keeping `go:test:race` and `go:repro` in `nightly_tests.yml` on `lotan-trusted`.
3. **Security & dependency automation:**
   - Run **Snyk Open Source + Snyk Code** on PRs (failing on `high`/`critical` severity, using `SNYK_TOKEN` secret) alongside **`govulncheck`**.
   - Use **Renovate** (`renovate.json`, matching `tevel`) with weekly grouped PRs covering `gomod`, `npm` (`internal/hubui/web`, `.shachar/harness/lotan`), `github-actions` SHA pins, and `mise` (`mise.toml`/`mise.lock`).
4. **Parallel-epic branching, versioning & changelog model:**
   - **Epic integration branches (`epic/<id>`):** Child beads of an epic branch from and PR into `epic/<id>`. Only when the epic closes does `epic/<id>` merge into `main` (squash/merge PR with `feat:` title). Standalone bug fixes for closed epics PR directly into `main` (`fix:`/`hotfix:`).
   - **Conventional Commits:** Enforce Conventional Commit PR titles on `main` (`feat`, `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`).
   - **Release Please on `main`:** Auto-maintained Release PR on `main` using `shachar/<version>` tag format (matching `internal/update/release.go` contract: `shachar/X.Y.Z`). `feat:` queues a minor bump; `fix:`/`hotfix:` queues a patch bump; merging the Release PR updates `CHANGELOG.md` and creates the `shachar/X.Y.Z` tag, which triggers `release.yml`.
   - **Release pipeline fix:** Fix the incomplete `main` push path filter in `release.yml` to match `shachar-nightly-tag.sh`, and keep `lotan-trusted` for `release.yml` / `nightly_*.yml` (required for Vault OIDC + BuildKit mTLS).
5. **Scheduler Go changes in scope:** Include `shachar` scheduler Go changes (and any required `.shachar/` skill/workflow prompt updates) so epic drains automatically create/target `epic/<id>` as the worktree base ref and PR target branch, while non-epic / single-bead drains continue targeting `main`.
6. **Branch & merge governance on `main`:** Squash-only merges, `delete_branch_on_merge: true`, `allow_auto_merge: true`, `strict_required_status_checks_policy: true`, keep `0` required approving reviews. Run PR CI on PRs targeting both `main` and `epic/*`.

## Live evidence

- **Repository visibility & default branch** (`gh repo view --json nameWithOwner,isPrivate,defaultBranchRef,visibility`):
  `{"defaultBranchRef":{"name":"main"},"isPrivate":true,"nameWithOwner":"tehomio/lotan","visibility":"PRIVATE"}`
- **Tags & recent releases** (`git tag -l --sort=-creatordate | head -n 15`, `gh release view shachar/0.2.2`):
  Tags: `shachar/0.2.2`, `shachar/0.2.1`, `shachar/0.2.2-nightly.20261209061442.288f92f`, `shachar/0.2.0`. Latest stable `shachar/0.2.2` published with 8 binary+`.sha256` assets and boilerplate-only release notes (no changelog).
- **Workflow runs** (`gh run list --limit 15`):
  Recent `ci` runs pass in `2m55s`–`6m22s`; `release` on `shachar/0.2.2` passed in `5m21s`; `nightly_publish` passed in `9m22s`; `nightly_tests` has 0 runs recorded yet.
- **GitHub Rulesets** (`gh api repos/tehomio/lotan/rulesets/29077275` & `29077277`):
  - `main-protection` (ID `29077275`, active): blocks force-push/deletion, `pull_request` (`required_approving_review_count: 0`, `allowed_merge_methods: [merge, squash, rebase]`), `required_status_checks: [{context: "ci"}]`, `strict_required_status_checks_policy: false`.
  - `shachar-release-tags` (ID `29077277`, active): protects `refs/tags/shachar/*` excluding `*-nightly.*` (admin bypass).
- **Repository merge & security settings** (`gh api repos/tehomio/lotan --jq '{allow_merge_commit, allow_squash_merge, allow_rebase_merge, allow_auto_merge, delete_branch_on_merge, security_and_analysis}'`):
  `allow_auto_merge: false`, `delete_branch_on_merge: false`, all 3 merge methods enabled; `security_and_analysis` features all `disabled`.
- **Workflow & runner baseline (repo tree verified):**
  - `.github/workflows/ci.yml` runs one monolithic job `ci` on `tevel-untrusted` (`registry.rinn.io/ci-mise:latest`) with `/root/.cache/go-build` and `/root/go/pkg/mod`.
  - `.github/actionlint.yaml` lists `tevel-untrusted` and `lotan-trusted`.
  - `.github/workflows/release.yml:44-52` filters `main` pushes on only 8 paths, omitting `internal/**`, `go.mod`, `go.sum`, `buf.yaml`, `.shachar/**`, and `.beads/formulas/**` (all checked in `.config/mise/scripts/shachar-nightly-tag.sh:83-86`).
  - `mise.toml` pins `go 1.26`, `node 24`, `golangci-lint 2.15.0`, `taplo 0.10.0`, `buf 1.70.0`, `actionlint 1.7.7`, `yamllint 1.38.0`, `shellcheck 0.10.0`, `python 3.12`, `gh 2.96.0`, `jq 1.7.1`, `protobuf 31.1` with `locked = true`.
  - `internal/hubui/web/package.json` defines `"build": "tsc --noEmit -p tsconfig.json && vite build"`, but `.config/mise/conf.d/go.toml:154-163` only defines `hubui:test`.
  - `internal/update/release.go:33` and `.config/mise/scripts/shachar-release.sh:48,58` require tags shaped `shachar/<X.Y.Z>` (no `v` prefix).
  - No `renovate.json` exists yet.
