# Design: Close Untrusted-Repo Config & Lifecycle RCE Trust-Boundary Gaps

## Overview

This design enforces a single fail-closed security invariant across all four repository-layered configuration loaders (`internal/config`, `internal/lifecycleconfig`, `internal/tiers`, `internal/overlay`): **untrusted repository files can never escalate to host execution, redirect credentials or endpoints, escape OS sandbox boundaries, or weaken user-global security guardrails.**

The change spans five coordinated seams:
1. **Default-deny committable allowlist & stealth isolation (`internal/config`, `internal/assetroots`, `internal/install`, `internal/adapters`, `internal/scheduler/paneorchestrator.go`, `cmd/shachar/{init_stealth,lifecycle_report}.go`)**
2. **Strict local-only `[providers.*]` & `CoreRoot == RepoRoot` enforcement (`internal/tiers`)**
3. **Strict local-only `[release] command`, scrubbed probe execution & monotonic user-global tightening (`internal/lifecycleconfig`, `internal/scheduler/epiccloseout.go`)**
4. **Local `[worker] env` fail-closed validation & `harnessEnv` precedence (`internal/config`, `cmd/shachar/worker_cmd.go`)**
5. **Local `worktree.copy_paths` source containment & `base_ref`/`branch_template` validation (`internal/worktrees`, `internal/config`)**

---

## Architecture & Per-Package Contracts

### 1. Default-Deny Committable Allowlist for `.agents/scheduler.toml` (`internal/config/`)

Replace the `localOnlyTables` / `localOnlyKeys` denylist (`internal/config/enterprise.go:151-159`), `localOnlyUsageKeys` (`load.go:544`), `localOnlyTelemetryKeys` (`telemetry.go:610`), and ad-hoc `worker.harness`/`antigravity.publish_mixed_cache` checks (`load.go:297,330`) with a single **explicit committable-key allowlist** evaluated before decoding any committed layer (`refuseCommittedNonAllowlisted(md toml.MetaData, path string, retired map[string]bool) error`).

#### Exact Committable-Key Allowlist (`.agents/scheduler.toml`)

Every known schema key NOT listed below is **local-only by default** (including every future key added to `Config`).

| Section | Committable Keys (Allowlist) | Newly Moved / Kept Local-Only |
|---|---|---|
| Top-level | `poll_interval_seconds` | `state_dir` (newly local-only) |
| `[zellij]` | `slaves_tab_suffix`, `needs_input_marker`, `blocked_marker`, `exhausted_marker`, `stalled_marker`, `title_max_length` | `max_panes`, `session` (newly local-only) |
| `[multiplexer]` | *(none)* | Entire table: `backend`, `panes_per_tab` (newly local-only) |
| `[selection]` | `mode`, `exclude_labels`, `allowed_statuses`, `max_priority`, `bead_id_pattern` *(retired keys still warned & ignored)* | — |
| `[worker]` | `orchestrator_persona`, `research_persona` *(retired `fallback_persona` still warned & ignored)* | `harness`, `command`, `research_command`, `wrapper`, `env`, `[worker.limits].*`, `[worker.env_policy].*`, `[worker.sandbox].*` |
| `[antigravity]` | `default_family` | `publish_mixed_cache` |
| `[worktree]` | `branch_template`, `base_ref`, `remove_on_archive`, `sweep_enabled`, `sweep_grace_days`, `sweep_ref_retention_days`, `epic_branch_template` | `enabled`, `root`, `name_template`, `copy_paths`, `setup_commands` (all newly local-only) |
| `[guardrails]` | *(none)* | Entire table (newly local-only) |
| `[reap]` | `require_pr_merged` | — |
| `[reload]` | `enabled` | — |
| `[refresh]` | `enabled`, `interval_seconds`, `paths`, `include_repo_root` | — |
| `[tracker]` | `commit_interval_seconds`, `shape`, `server_host`, `server_port`, `server_database` *(ignored entirely in stealth mode)* | `[tracker.external].*` |
| `[stall]` | `enabled`, `grace_seconds`, `first_report_grace_seconds`, `settle_seconds` | — |
| `[compact]` | *(none)* | Entire table: `enabled`, `on_bead_closed`, `token_threshold`, `tokens_command`, `reset_line`, `skill_command`, `settle_*`, `cooldown_seconds` (newly local-only) |
| `[prompts]` | `supervisor`, `worker` *(committed layer refuses absolute paths and `..` components)* | — |
| `[usage]` | `auth_keys`, `provider_weights`, `discover_accounts`, `poll_seconds`, `stale_after_seconds`, `handoff_grace_seconds` *(retired keys still warned & ignored)* | `mode` (newly local-only), `auth_file`, `auth_key`, `[usage.api_budget].*` |
| `[update]` | *(none)* | Entire table (`channel`, `auto_update`) |
| `[telemetry]` | `enabled` *(monotonic: committed `true` never lifts user-global `false`)*, `[telemetry.attributes].*` | All other `[telemetry]` keys (including unknown keys under `[telemetry]`, preserving existing `telemetry_test.go:108` behavior) |
| `[spawn_budget]` | `default_seconds`, `frontier_seconds`, `[spawn_budget.personas].*`, `[spawn_budget.tiers].*` | — |
| `[top_tier]` | `tier` *(retired `frontier_persona` still warned & ignored)* | — |
| `[server]` | *(none)* | Entire table (`enabled`, `auto_start`, `address`, `token_file`) |
| `[repo]` | *(none)* | Entire table: `mode` (newly local-only) |
| `[git]` | `merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template` | — |
| `[forge]` | `type`, `[forge.review_loop].{mode, max_rounds, ignore_authors, require_reviewer_allowlist}` | `host` (newly local-only), `token_env` |
| `[notifications]` | *(none)* | Entire table |

#### Allowlist Evaluation Rules (Preserving Existing Decoder Contracts)
1. **Empty table headers:** An empty section header (`[worktree]`, `[telemetry]`, `[server]`) where `md.Type(k...) == "Hash"` and no child key is defined under it defines nothing and continues to load cleanly.
2. **Retired keys:** Retired tables (`fleets`, `fleet`) and retired keys (`selection.{include_labels,domain,domain_dimension,require_domain}`, `usage.{endpoint,halted_poll_seconds,timeout_seconds,enabled}`, `worker.fallback_persona`, `top_tier.frontier_persona`) are collected *before* the allowlist check so they keep emitting their warning and being ignored rather than triggering a local-only refusal.
3. **Unknown keys:** Unknown keys outside `[telemetry]` remain skipped by the allowlist check so `unknownKeys` reports `unknown key "<k>"` cleanly; any non-committable key under `[telemetry]` (other than `enabled` and `attributes.*`) is refused as local-only (preserving `refuseCommittedTelemetry`).
4. **Scalar-for-table type errors:** A top-level non-table assignment to a table section (`telemetry = 1`, `zellij = 3`) is left to the decoder's type error unless it is a known scalar local-only key (`state_dir`).
5. **Actionable error message:** Every local-only refusal returns `errs.Configf` (exit code `2`) naming `path`, the dotted `key` (never the value), `~/.shachar/config.toml`, and `LocalLayerName` (`~/.shachar/repos/<repo key>/config.toml`, pointing to `shachar config --paths`).

#### Additional Validation in `internal/config/`
- **Committed `[prompts]` relative-path guard (`load.go` / `validate.go`):** During `processConfigLayer` when `committed == true`, check every entry in the layer's `prompts.supervisor` and `prompts.worker` (after decoding that layer's slice): trim whitespace; if non-empty, refuse if `filepath.IsAbs(text)` or any `/`-split component of `filepath.ToSlash(text)` is `".."` (or `\` on POSIX / Windows drive prefix `^[A-Za-z]:`). Local layers keep existing absolute-path support.
- **`[worktree] base_ref` & `branch_template` validation (`load.go` / `validate.go`):**
  - `validateWorktreeBaseRef(baseRef string)`: refuse empty, whitespace, control characters, leading `"-"`, or any `baseRef` whose remote component (when `/` is present, the prefix before the first `/`) does not match `^[A-Za-z0-9._-]+$` (eliminating SCP syntax `user@host:repo/branch`, URLs `https://...`, and `ext::...`) or contains `".."` / `"@{"` / `"//"` or trailing `"/"` / `"."` / `".lock"`.
  - `validateWorktreeBranchTemplate(tmpl string)`: refuse empty, whitespace, control characters, leading `"-"`, unknown/unbalanced placeholders, or a rendered sample (substituting `"sample"` for `{slug}`, `{bead}`, `{external_ref}`, `{external_slug}`) failing `badBranchName` rules (`..`, `@{`, `//`, leading/trailing `/`, trailing `.`/`.lock`, git-forbidden `~^:?*[\`).
- **Local `[worker] env` vs `[worker.env_policy] deny` (`enterprise.go`, called from `validate` in `load.go`):**
  - Sort keys of `cfg.Worker.Env`; for each key `k`, if `envPatternMatches(cfg.Worker.EnvPolicy.Deny, k)` (exact match or `NAME_PREFIX*` prefix match, mirroring `internal/worker/env_scrub.go:27-40`), return `errs.Configf("worker.env.%s is denied by worker.env_policy.deny; remove it from [worker.env] or adjust [worker.env_policy] deny", k)` (never printing the value).

---

### 2. Stealth-Mode Complete Repo-Layer Isolation (`internal/config`, `internal/assetroots`, `internal/install`, `internal/adapters`, `internal/scheduler`, `cmd/shachar`)

Because `[repo] mode` is now strictly local-only, effective stealth mode is determined solely by trusted local layers (`~/.shachar/config.toml`, `~/.shachar/repos/<key>/config.toml`, and non-policy-alias `$TEVEL_SCHEDULER_CONFIG` / `--config`) **before** any repo-committed file is read.

- **Distinguishing explicit stealth (`mode == "stealth"`) from `mode == "auto"` without `.shachar/`:**
  - **Explicit stealth (`mode == "stealth"`):** Written by `shachar init --stealth` to `~/.shachar/repos/<key>/config.toml`, or set by the operator in `~/.shachar/config.toml`. **Completely ignores** `.agents/scheduler.toml`, `.agents/lifecycle.toml`, `.agents/tiers.toml`, `.agents/overlay/`, and repo `.pi/settings.json` — even if a company repo commits malformed or hostile files at those paths, `shachar` does not open, parse, or fail on them.
  - **`mode == "auto"` (default):** Preserves existing behavior for trusted homelab repos (with `.shachar/`) and user-scope repos (without `.shachar/`): repo `.agents/*` layers still load when present, strictly guarded by the default-deny allowlists and local-only refusals (so zero RCE / zero credential redirection even without explicit stealth).
- **Exact propagation across all loaders:**
  1. **`config.resolveLocalRepoMode(layout, layers)` & `config.LoadStealth` (`internal/config/load.go`):**
     - Pre-scan trusted local layers (`layerUserGlobal`, `layerHome`, and any `layerEnv`/`layerExplicit` not aliasing `layerPolicy`) in precedence order to determine the effective `[repo] mode` (validating BOM/TOML/enum as normal on those local layers).
     - Export `config.LoadStealth(repoRoot, explicit string) (Config, error)` (delegating to internal `load(repoRoot, explicit, true /* forceStealth */)`) for callers onboarding a fresh repository into stealth mode before `[repo] mode = "stealth"` has been written to `~/.shachar/repos/<key>/config.toml`.
     - When effective mode is `RepoModeStealth` (or `forceStealth == true`):
       - **Omit `layerPolicy` from `layers` BEFORE `policyLayerPath(layers)`** (`load.go:160`) and guard `requirePolicyUnchanged` on `policyPath != ""` (`load.go:227`) so `requirePolicyUnchanged` never falsely fails with `"the committed policy appeared while the configuration was loading"` when `.agents/scheduler.toml` exists on disk in stealth mode.
       - `config.ResolveTelemetryPolicy` omits `layerPolicy`.
       - `config.ReadTrackerIdentity` skips `ReadCommittedTracker` and reads only `LocalConfigPath` (`~/.shachar/repos/<key>/config.toml`).
       - `config.tierLoadOptions` sets `CoreRoot: UserAssetsDir(layout.HomeDir)` and `RepoRoot: ""` (skipping `.agents/tiers.toml` and `.agents/overlay/` while keeping `~/.shachar/tiers.toml`, `~/.shachar/repos/<key>/tiers.toml`, `~/.shachar/overlay/`, and `~/.shachar/repos/<key>/overlay/`).
       - `config.LifecycleOptions(repoRoot)` resolves local `[repo] mode`: when `mode == RepoModeStealth`, sets `CoreRoot: UserAssetsDir(layout.HomeDir)` and `RepoRoot: ""` (skipping `.agents/lifecycle.toml` and `.agents/overlay/overlay.toml`); when `mode == RepoModeAuto` and `IsStealth("auto", repoRoot)`, sets `CoreRoot: UserAssetsDir(layout.HomeDir)` and `RepoRoot: repoRoot` (fixing the existing bug where `CoreRoot` was hardcoded to `repoRoot`!); otherwise `CoreRoot: repoRoot, RepoRoot: repoRoot`.
  2. **`cmd/shachar/init_stealth.go:62-68`:** `runInitStealth` calls `config.LoadStealth(root, opts.configPath)` (instead of `resolveConfig(opts)`) before `install.InstallStealth` writes `[repo] mode = "stealth"`, so fresh `shachar init --stealth --yes` succeeds cleanly on an untrusted repo even when it commits malformed or hostile `.agents/{scheduler,tiers,lifecycle}.toml` or `.agents/overlay/`.
  3. **`cmd/shachar/lifecycle_report.go:57-84`:** `repoLifecycle` only appends `filepath.Join(repo, lifecycleRepoPath)` and `filepath.Join(repo, overlay.RootPath)` to its `os.Lstat` probe `paths` when `layoutErr != nil || opts.RepoRoot != ""`. In explicit stealth mode (`opts.RepoRoot == ""`), `shachar status` and `shachar verify` never stat or trigger on `.agents/lifecycle.toml` or `.agents/overlay` in the checkout.
  4. **`internal/assetroots/roots.go`:** Add `SkipRepoLayer bool` on `Roots` (set `true` by `assetroots.Stealth` and by `assetroots.Resolve` when `cfg.Repo.Mode == config.RepoModeStealth`, `false` for `auto`-without-`.shachar/`). `Roots.TierLoadOptions()` sets `RepoRoot: ""` when `r.SkipRepoLayer` is true.
  5. **`internal/scheduler/paneorchestrator.go:96-107`:** Gate the legacy `<RepoRoot>/.pi/settings.json` fallback on `!roots.SkipRepoLayer`, so explicit stealth never falls back to a repo-committed `.pi/settings.json` (falling straight through to the stealth tier ladder instead, while `mode = "auto"` user-scope installs keep the fallback).
  6. **`internal/install/stealth.go`:** `InstallStealth` passes `override = nil` (removing `readTiersOverride(roots.RepoRoot)`) and passes `Root: ""` to `adapters.RenderStealth` so `shachar init --stealth` never reads `.agents/tiers.toml` or `.agents/overlay/` from the company checkout.
  7. **`internal/adapters/overlay.go`:** In `RenderRepoLayered` / `RenderStealth`, when `opts.Root == ""`, `overlay.Layers(opts.GlobalDir, "", opts.RepoHomeDir)` already omits `LayerRepo` and loads only `LayerGlobal` + `LayerHomeLocal` without touching the checkout. Verify `opts.Root == ""` does not fail `os.ErrNotExist` checks and composes home overlays cleanly.
  8. **`internal/scheduler/epiccloseout.go:270-280`:** When `c.s.Config.Repo.Mode == config.RepoModeStealth`, pass `RepoRoot: ""` to `lifecycleconfig.ResolveReleaseLayered` when `c.s.Roots != nil` AND guard the `c.s.Roots == nil` branch too (resolving via `config.LifecycleOptions(c.repo)` / `ResolveReleaseLayered` with `RepoRoot: ""` — never calling `lifecycleconfig.ResolveRelease(c.repo, ...)` in stealth mode).

---

### 3. `internal/tiers` Hardening (`internal/tiers/`)

1. **Entire `[providers.*]` table is strictly local-only (`internal/tiers/providers.go`):**
   - When `committed == true`, `checkProviders` refuses ANY `[providers.<name>]` entry (whether it sets `backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, `headers`, or is an empty `[providers.<name>]` table), returning `layerErr(file, "%s is local-only: set it in ~/.shachar/tiers.toml or the repository's home-local tiers.toml", dotted(path))` without echoing any value.
2. **`CoreRoot == RepoRoot` enforces `committed = true` (`internal/tiers/load.go`):**
   - Compute `coreCommitted := opts.RepoRoot != "" && sameCleanPath(opts.CoreRoot, opts.RepoRoot)` (whenever `CoreRoot` resolves to `RepoRoot`, `.shachar/adapters/tiers.toml` is repository-tracked and MUST be checked with `committed = true`; in stealth, `CoreRoot` is `~/.shachar/user-assets` and `RepoRoot` is `""`).
   - Pass `committed: true` for `DefaultPath` in `ParseWithOverlay` as well (shipped `.shachar/adapters/tiers.toml` defines no `[providers.*]`, so all shipped-ladder tests pass while repo-committed `DefaultPath` can never smuggle `[providers.*]`).
3. **Preserve home overlays when `opts.RepoRoot == ""` (`internal/tiers/load.go:102-112`):**
   - Remove the early return `if opts.RepoRoot == "" { return parseLayers(...) }` that skipped `GlobalDir/overlay` and `RepoHomeDir/overlay`. Instead, always call `overlay.LoadLayered(overlay.Layers(opts.GlobalDir, opts.RepoRoot, opts.RepoHomeDir), overlay.CoreIndex{})` whenever any of `GlobalDir`, `RepoRoot`, or `RepoHomeDir` is non-empty (keeping the `os.ErrNotExist` fallback only when `opts.RepoRoot != ""` and `rootErr.Path == filepath.Clean(opts.RepoRoot)`).
4. **Private home file validation (`internal/tiers/load.go`):**
   - When reading `GlobalDir/tiers.toml` or `RepoHomeDir/tiers.toml` (`home == true`), open via `fspath.OpenPrivateRegular(fullPath)` instead of `os.ReadFile`. Treat `errors.Is(err, fs.ErrNotExist)` as absent; fail closed on symlinks, hardlinks, wrong owner, or non-`0600` permissions (returning `fmt.Errorf("tiers: refusing %s: %w", display, err)`).

---

### 4. `internal/lifecycleconfig` & Host Release Probe Hardening (`internal/lifecycleconfig/`, `internal/scheduler/epiccloseout.go`)

1. **Strict local-only `[release] mode = "command"` and `command` (`internal/lifecycleconfig/resolve.go`, `release.go`):**
   - Track whether the `Core` layer is repo-backed (`coreFromRepo := opts.RepoRoot != "" && sameCleanPath(opts.CoreRoot, opts.RepoRoot)`).
   - **Why keep `"command"` in `.shachar/adapters/lifecycle.toml`'s default `release.allowed`:**
     - `.shachar/adapters/lifecycle.toml` ships with `mode = "none"` and `allowed = ["none", "release-please", "workflow", "command"]`. Keeping `"command"` in the shipped core default `allowed` preserves `tehomio/lotan`'s existing default-resolution contract (`resolve_test.go:26`) AND lets an operator opt into command-mode releases in `~/.shachar/lifecycle.toml` or `~/.shachar/repos/<key>/lifecycle.toml` by setting only `mode = "command"` and `command = "..."` without having to redefine `allowed`.
     - Safety is guaranteed fail-closed by four checks:
       1. In `Repo` (`.agents/lifecycle.toml`): refuse `release.command` (any value), refuse `release.mode == "command"`, AND refuse `"command"` inside `release.allowed` (so a repo cannot re-admit `"command"` if `~/.shachar/lifecycle.toml` removed it).
       2. In repo-backed `Core` (`.shachar/adapters/lifecycle.toml` when `coreFromRepo == true`): refuse `release.command` (any value) AND refuse `release.mode == "command"`.
       3. In `resolveRelease`: if resolved `mode.Value == "command"`, require `command.Value != nil && *command.Value != ""` AND `command.Source == Global || command.Source == HomeLocal` (defense-in-depth: a label `release:command` can never execute unless a trusted home layer explicitly configured `release.command` AND `"command"` is allowed).
       4. Every refusal names the file and key (`release.command`, `release.mode`, or `release.allowed`), never the command text, and directs the operator to `~/.shachar/lifecycle.toml` or `~/.shachar/repos/<key>/lifecycle.toml`.
2. **Scrubbed host execution in `epiccloseout.go:476-505`:**
   - Defense-in-depth guard: if `rel.Command.Source != lifecycleconfig.Global && rel.Command.Source != lifecycleconfig.HomeLocal`, fail closeout without executing.
   - Build subprocess environment from `worker.ScrubEnv(os.Environ(), c.s.Config.Worker.EnvPolicy)`, then add the five probe variables (`SHACHAR_EPIC_ID`, `SHACHAR_MERGE_SHA`, `SHACHAR_DEFAULT_BRANCH`, `SHACHAR_PR_NUMBER`, `SHACHAR_PR_URL`), and invoke `[]string{"sh", "-c", command}` with `process.Options{Cwd: c.repo, Timeout: releaseProbeTimeout, NoCheck: true, Env: scrubbedEnv}`.
3. **Monotonic user-global tightening in committed mode (`internal/lifecycleconfig/resolve.go`, `hooks.go`):**
   - Matches `telemetryEnabledGuard` semantics: `Global` (`~/.shachar/lifecycle.toml`) sets a workstation policy floor/ceiling that `Repo` (`.agents/lifecycle.toml`) can **tighten** but never **weaken**, while per-repo `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) can still override explicitly.
   - **`terminal_gate` strictness rank:** `commit` (3, strictest) > `draft-pr` (2) > `ready-pr` (1) > `merged-pr` (0, loosest).
     - When `Global` sets `terminal_gate.default`: a `Repo` `default` with strictly lower rank is ignored (preserving `Global`'s stricter default and `Source: Global`); a `Repo` `default` with higher/equal rank applies.
     - In `resolveChoice` (`resolve.go:404-419`), update `from` (`Choice.Source`) ONLY when a layer actually updates the effective `default` (so `Source` stays `Global` both when `Repo`'s weaker `default` is ignored AND when `Repo` only sets `ready_for_review` without changing `default`), while still tracking `where` for the `"allowed must contain the effective default"` error.
     - When `Global` sets `terminal_gate.allowed`: a `Repo` `allowed` list is intersected with `Global`'s `allowed` so `Repo` can never re-admit a token `Global` excluded (and if the resulting effective `allowed` excludes the effective `default`, `resolveChoice` fails closed as today).
     - `HomeLocal` applies normally on top of `Repo`.
   - **`review.stance` strictness rank:** `regulated` (2, strictest) > `enterprise` (1) > `pragmatic` (0, loosest).
     - When `Global` sets `review.stance`: a `Repo` `stance` with lower rank is ignored (keeping `Global`'s stricter stance and `Source: Global`). `HomeLocal` overrides normally.
   - **`review.rounds` strictness:** Higher is stricter (`1..5`).
     - When `Global` sets `review.rounds`: a `Repo` `rounds` lower than `Global`'s is ignored (keeping `Global`'s value and `Source: Global`). `HomeLocal` overrides normally.
4. **Private home file validation (`internal/lifecycleconfig/resolve.go`):**
   - Open `Global` (`~/.shachar/lifecycle.toml`) and `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) via `fspath.OpenPrivateRegular`. Absent (`fs.ErrNotExist`) returns `nil, nil`; any symlink, hardlink, wrong owner, or non-`0600` mode fails closed naming the file.
5. **Safe `RepoRoot == ""` handling in stealth mode (`internal/lifecycleconfig/resolve.go`, `owners.go`):**
   - When `opts.RepoRoot == ""`: `readOptionalLayers` skips `Repo`, `resolveOwners` skips `.agents/overlay/overlay.toml`, and `deploy_adapter` (if somehow set in a home layer without a repo root) fails closed instead of stat-ing relative to cwd.

---

### 5. Local `[worker] env` Precedence (`cmd/shachar/worker_cmd.go`)

In `workerExtraEnv(cfg config.Config, records []events.Event)` (`cmd/shachar/worker_cmd.go:275-290`):
- Change copy order from `harnessEnv -> cfg.Worker.Env -> stealth` to:
  ```go
  maps.Copy(env, cfg.Worker.Env)
  maps.Copy(env, harnessEnv)
  maps.Copy(env, stealth)
  ```
- Result: local `[worker] env` supplies custom operator variables (already validated at `config.Load` not to match `env_policy.deny`), provider `harnessEnv` (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`, `AWS_REGION`, `ANTHROPIC_API_KEY`, etc.) overrides on collision so enterprise provider bindings cannot be silently clobbered, and `stealth` (`SHACHAR_STEALTH`, `BEADS_DIR`, etc.) wins last.

---

### 6. Local `worktree.copy_paths` Source Containment & Git Ref Guards (`internal/worktrees/worktrees.go`)

1. **Source-symlink containment in `copyIn` / `copyEntry` (`internal/worktrees/worktrees.go:751-844`):**
   - Resolve `repoResolved, err := fspath.ResolvePrefix(cfg.RepoRoot)` once in `copyIn` and open `repoRootHandle, err := os.OpenRoot(repoResolved)` (deferred close).
   - In `copyEntry`:
     - Keep lexical `filepath.IsLocal(relative)` and target `checkContainment` before touching the source (preserving refusal precedence).
     - Clean `relative` (`cleanRel := filepath.Clean(relative)`) and open the source via `repoRootHandle.OpenFile(cleanRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)` (kernel-enforced confinement inside `repoResolved` with no symlink escape, and `O_NONBLOCK` ensures an in-repo symlink to a FIFO cannot hang `open(2)` before `Stat()`!).
     - Handle errors explicitly:
       - `errors.Is(err, syscall.ENOTDIR)`: skip as absent (preserving `TestCopyInSkipsAnEntryWhosePathCrossesARegularFile`).
       - `errors.Is(err, fs.ErrNotExist)`: check `os.Lstat(filepath.Join(repoResolved, cleanRel))` — if genuinely absent, skip as before; if it is a dangling symlink (`os.ModeSymlink`), fail closed with `errs.Configf` (wrapping `fspath.ErrDanglingSymlink`).
       - Any `os.Root` path-escape error (symlink pointing outside `repoResolved`, leaf or intermediate): fail closed with `errs.Configf("copy_paths source %q escapes the repository root", relative)`.
     - Stat the open source descriptor `srcFile.Stat()`: if `!info.Mode().IsRegular()`, close and skip (preserving the non-regular skip contract without TOCTOU or FIFO hang).
     - Pass the already-open `*os.File` into `copyFile2` so the copied bytes come from the kernel-confined descriptor, never re-opened by path.
2. **Defense-in-depth `RemoteOf` / `EnsureForExternalRef` / `addWorktree` guards (`internal/worktrees/worktrees.go`):**
   - In `EnsureForExternalRef` and `EnsureEpicBranch`: validate `remote := RemoteOf(baseRef)` against bare git remote name syntax (`^[A-Za-z0-9._-]+$`, refusing `:`, `@`, URLs, `ext::`, leading `-`) and validate rendered `branch` via `badBranchName(branch)` before running `git fetch`, `git ls-remote`, or `git worktree add`.

---

## Failure Modes & Mitigations

| Failure mode | Behavior |
|---|---|
| Untrusted repo commits malformed/hostile `.agents/{scheduler,lifecycle,tiers}.toml` or `.agents/overlay/` and operator runs `shachar init --stealth --yes` on a fresh checkout | `runInitStealth` uses `config.LoadStealth` and `InstallStealth` skips repo tiers/overlays; stealth onboarding succeeds with empty `git status --porcelain`. |
| Untrusted repo adds `.agents/{scheduler,lifecycle,tiers}.toml`, `.agents/overlay/`, or `.pi/settings.json` in explicit stealth mode (`[repo] mode = "stealth"`) | Ignored completely across `config.Load`, `ReadTrackerIdentity`, `ResolveTelemetryPolicy`, `LifecycleOptions`, `repoLifecycle` (`status`/`verify`), `tiers.LoadLayered`, `adapters.RenderStealth`, `paneorchestrator`, and `epiccloseout`. Zero checkout leakage, zero DoS. |
| Untrusted repo commits any non-allowlisted key in `.agents/scheduler.toml` (including `[repo] mode`, `worker.{wrapper,env}`, `worktree.{setup_commands,copy_paths,root,name_template,enabled}`, `compact.*`, `forge.host`, `state_dir`, `guardrails.*`, `worker.limits.*`, `zellij.{session,max_panes}`, `multiplexer.*`, `usage.mode`, or any future key) | `config.Load` fails closed before decode (exit code `2`), naming file, key (never value), and `~/.shachar/repos/<key>/config.toml`. |
| Untrusted repo commits `.shachar/adapters/tiers.toml` or `.agents/tiers.toml` with any `[providers.*]` key | `tiers.LoadLayered` fails closed naming file and `providers.<name>[.<key>]`, pointing to `~/.shachar/tiers.toml` / home-local `tiers.toml`. |
| Untrusted repo commits `.agents/lifecycle.toml` (or repo-backed `.shachar/adapters/lifecycle.toml`) with `[release] mode = "command"` or `command = "..."` (or `"command"` in `.agents/lifecycle.toml` `release.allowed`) | `lifecycleconfig.ResolveLayered` / `ResolveReleaseLayered` fails closed naming file and key (never command text). |
| Home `~/.shachar/{tiers,lifecycle}.toml` or `~/.shachar/repos/<key>/{tiers,lifecycle}.toml` is `0644`, symlinked, or hardlinked | Fails closed via `fspath.OpenPrivateRegular` naming the path and defect. |
| Operator sets `[worker.env_policy] deny = ["AWS_*"]` and local `[worker.env] AWS_PROFILE = "x"` | `config.Load` fails closed naming `worker.env.AWS_PROFILE` without printing `"x"`. |
| Local `worktree.copy_paths` names a symlink inside `repoRoot` pointing to `/etc/passwd` or `~/.ssh/id_rsa` | `copyIn` fails closed with `errs.ErrConfig` and tears down the fresh worktree; nothing is copied. |

---

## Testing Strategy (`docs/testing.md`)

All tests verify observable behavior through public package interfaces (no prose, static-file, or private-internal assertions):
- **`internal/tiers`:** `LoadLayered` refuses every `[providers.*]` field (`backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, `headers`) in both `.agents/tiers.toml` and repo-backed `.shachar/adapters/tiers.toml` (`CoreRoot == RepoRoot`); rejects `0644`/symlinked home `tiers.toml`; skips `.agents/tiers.toml` and `.agents/overlay/` while preserving `~/.shachar/overlay/` and `~/.shachar/repos/<key>/overlay/` when `RepoRoot == ""`.
- **`internal/lifecycleconfig` & `internal/scheduler`:** `ResolveLayered` / `ResolveReleaseLayered` refuses `release.command` and `release.mode = "command"` in `.agents/lifecycle.toml` and repo-backed `.shachar/adapters/lifecycle.toml`, refuses `"command"` in `.agents/lifecycle.toml` `release.allowed`, allows local `mode = "command"` + `command` in `~/.shachar/lifecycle.toml` and `~/.shachar/repos/<key>/lifecycle.toml`; enforces monotonic tightening over `Global` for `terminal_gate` (`default` and `allowed`, preserving `Source: Global` when `Repo`'s weaker `default` is ignored or `Repo` only sets `ready_for_review`) and `review` (`stance` and `rounds`) while allowing `HomeLocal` override; rejects `0644`/symlinked home `lifecycle.toml`; `epiccloseout` scrubs release-probe env per `worker.env_policy` (ambient secrets stripped, `SHACHAR_*` present) and never reads `.agents/lifecycle.toml` in stealth mode even when `Roots == nil`.
- **`internal/worktrees`:** `copyIn` refuses leaf and intermediate source symlinks escaping `repoRoot` and dangling source symlinks, skips `ENOTDIR` paths and non-regular files (including FIFO symlinks without blocking), and keeps legitimate in-repo symlinks working; `EnsureForExternalRef` / `EnsureEpicBranch` refuse SCP-syntax `base_ref` (`user@host:repo/main`) and dash-led `branch_template`.
- **`internal/config`, `internal/assetroots`, `internal/install`, `internal/adapters`, `internal/scheduler`, `cmd/shachar`:**
  - `config.Load` refuses every newly local-only key in `.agents/scheduler.toml` (exit `2`, naming key + home-local path, never echoing value); accepts every allowlisted committable key and retired keys; refuses committed absolute/`..` `[prompts]` entries; refuses SCP/dash `worktree.base_ref` and bad `worktree.branch_template`; refuses local `[worker] env` matching `env_policy.deny`.
  - Stealth mode (`[repo] mode = "stealth"` in `~/.shachar/config.toml` or `~/.shachar/repos/<key>/config.toml`, AND fresh `shachar init --stealth --yes`): `config.Load` (without false `requirePolicyUnchanged` failure when `.agents/scheduler.toml` exists on disk), `config.LoadStealth`, `ReadTrackerIdentity`, `ResolveTelemetryPolicy`, `LifecycleOptions`, `repoLifecycle` (`status`/`verify`), `assetroots.Roots.TierLoadOptions()`, `install.InstallStealth`, `adapters.RenderStealth`, and `paneorchestrator` (no fallback to repo `.pi/settings.json`) all completely ignore hostile/malformed `.agents/{scheduler,lifecycle,tiers}.toml`, `.agents/overlay/`, and `.pi/settings.json` while loading `~/.shachar/*` and `~/.shachar/repos/<key>/*` and leaving `git status --porcelain` empty.
  - `cmd/shachar`: `workerExtraEnv` lets provider `harnessEnv` override colliding `[worker] env` keys; existing CLI/config test fixtures migrated to local layers pass full `mise run go:test` and `mise run go:lint`.
