# Tasks: Close Untrusted-Repo Config & Lifecycle RCE Trust-Boundary Gaps

## Checklist

- [ ] 1.1 **T1** (`mid-engineer`): Harden `internal/tiers` (`[providers.*]` local-only, `CoreRoot == RepoRoot` committed enforcement, private home `tiers.toml`, stealth home-overlay preservation)
- [ ] 1.2 **T2** (`mid-engineer`): Harden `internal/lifecycleconfig` & `epiccloseout` (local-only `[release] command`, env-scrubbed execution, monotonic user-global tightening, private home `lifecycle.toml`)
- [ ] 1.3 **T3** (`mid-engineer`): Harden `internal/worktrees` (`copy_paths` source-symlink containment via `os.OpenRoot`, safe `base_ref` remote & `branch_template` guards)
- [ ] 1.4 **T4** (`senior-engineer`, depends on T1, T2, T3): Enforce `internal/config` default-deny committable allowlist, stealth-mode repo-layer isolation across `config`/`assetroots`/`install`/`adapters`, and local `[worker] env` precedence
- [ ] 1.5 **T5** (`technical-writer`, depends on T4): Update enterprise trust-boundary and migration documentation

---

## Task Details

### T1: Harden `internal/tiers` (local-only `[providers.*]`, `CoreRoot == RepoRoot`, private home files, stealth overlays)
- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/tiers/load.go`
  - `internal/tiers/providers.go`
  - `internal/tiers/load_test.go`
  - `internal/tiers/providers_test.go`
  - `internal/tiers/overlay_test.go`
  - `cmd/shachar/worker_harness_env_test.go`
- **Scope:**
  - In `internal/tiers/providers.go`, refuse any `[providers.<name>]` table or key (`backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, `headers`) when `committed == true`, naming the file and dotted key (never the value) and pointing to `~/.shachar/tiers.toml` / `~/.shachar/repos/<key>/tiers.toml`.
  - In `internal/tiers/load.go`:
    - Enforce `committed = true` for `DefaultPath` (`.shachar/adapters/tiers.toml`) whenever `opts.RepoRoot != ""` and `filepath.Clean(opts.CoreRoot) == filepath.Clean(opts.RepoRoot)` (and in `ParseWithOverlay`).
    - Read `GlobalDir/tiers.toml` and `RepoHomeDir/tiers.toml` via `fspath.OpenPrivateRegular` (treating `fs.ErrNotExist` as absent; refusing symlinks, hardlinks, wrong owner, or non-`0600` mode).
    - Do not skip `GlobalDir`/`RepoHomeDir` overlays when `opts.RepoRoot == ""` so stealth mode (`RepoRoot: ""`) still loads trusted home overlays while ignoring `.agents/overlay/`.
  - Update existing tests (`load_test.go`, `providers_test.go`, `overlay_test.go`, `cmd/shachar/worker_harness_env_test.go`) so home `tiers.toml` fixtures use `0700`/`0600` permissions and `[providers.*]` lives in trusted home layers; add behavioral tests covering every new refusal and stealth home-overlay preservation.
- **Acceptance tests:**
  - `go test ./internal/tiers/... ./cmd/shachar -run TestWorkerHarnessEnv` passes.
  - Behavioral tests verify refusal of every `[providers.*]` key in both `.agents/tiers.toml` and repo-backed `.shachar/adapters/tiers.toml`, refusal of `0644`/symlinked home `tiers.toml`, and loading of home overlays when `RepoRoot == ""`.

### T2: Harden `internal/lifecycleconfig` & host release probe execution
- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/lifecycleconfig/resolve.go`
  - `internal/lifecycleconfig/release.go`
  - `internal/lifecycleconfig/hooks.go`
  - `internal/lifecycleconfig/owners.go`
  - `internal/lifecycleconfig/resolve_test.go`
  - `internal/lifecycleconfig/layered_test.go`
  - `internal/scheduler/epiccloseout.go`
  - `internal/scheduler/epiccloseout_test.go`
  - `cmd/shachar/status_lifecycle_test.go`
- **Scope:**
  - In `internal/lifecycleconfig/resolve.go` and `release.go`:
    - Refuse `release.command` and `release.mode = "command"` in both `Repo` (`.agents/lifecycle.toml`) and repo-backed `Core` (`.shachar/adapters/lifecycle.toml` when `opts.RepoRoot != ""` and `filepath.Clean(opts.CoreRoot) == filepath.Clean(opts.RepoRoot)`), and refuse `"command"` inside `release.allowed` in `Repo` (while keeping shipped `.shachar/adapters/lifecycle.toml`'s default `allowed` intact so home-local layers can opt in without redefining `allowed`).
    - Enforce defense-in-depth in `resolveRelease`: when resolved `mode.Value == "command"`, require `command.Source == Global || command.Source == HomeLocal`.
    - Open `Global` (`~/.shachar/lifecycle.toml`) and `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) via `fspath.OpenPrivateRegular` (failing closed on symlink, hardlink, wrong owner, or non-`0600`).
    - Enforce monotonic user-global tightening in committed mode: `Repo` cannot weaken `Global`'s `terminal_gate.default` (`commit > draft-pr > ready-pr > merged-pr`), cannot re-admit tokens `Global`'s `terminal_gate.allowed` excluded, cannot weaken `Global`'s `review.stance` (`regulated > enterprise > pragmatic`), and cannot lower `Global`'s `review.rounds`; `HomeLocal` retains full explicit override power.
    - When `opts.RepoRoot == ""` (stealth), skip `Repo` and `resolveOwners`'s `.agents/overlay/overlay.toml` cleanly, and fail closed if `deploy_adapter` is set without a repo root.
  - In `internal/scheduler/epiccloseout.go`:
    - When `c.s.Config.Repo.Mode == config.RepoModeStealth`, pass `RepoRoot: ""` to `ResolveReleaseLayered`.
    - In `releaseCommand`, refuse execution if `rel.Command.Source != Global && rel.Command.Source != HomeLocal`, and scrub the subprocess environment via `worker.ScrubEnv(os.Environ(), c.s.Config.Worker.EnvPolicy)` merged with the five `SHACHAR_*` probe vars, running `sh -c <command>` with `process.Options.Env`.
  - Update existing tests (`resolve_test.go`, `layered_test.go`, `epiccloseout_test.go`, `status_lifecycle_test.go`) for `0700`/`0600` home `lifecycle.toml` fixtures and local-only `release.command`, and add behavioral tests for repo/core command refusals, monotonic tightening, home permission refusals, and scrubbed probe execution.
- **Acceptance tests:**
  - `go test ./internal/lifecycleconfig/... ./internal/scheduler -run TestEpicCloseout` and `go test ./cmd/shachar -run TestStatusLifecycle` pass.

### T3: Harden `internal/worktrees` (`copy_paths` source containment & git ref/branch guards)
- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:**
  - `internal/worktrees/worktrees.go`
  - `internal/worktrees/worktrees_copy_containment_test.go`
  - `internal/worktrees/worktrees_copy_symlink_test.go`
  - `internal/worktrees/worktrees_test.go`
- **Scope:**
  - In `internal/worktrees/worktrees.go`:
    - Resolve `repoResolved` via `fspath.ResolvePrefix(cfg.RepoRoot)` once in `copyIn` and open `os.OpenRoot(repoResolved)` so `copyEntry` reads the source through the kernel-confined root descriptor (`repoRootHandle.Open(relative)`), refusing leaf and intermediate source symlinks that escape `repoRoot` and dangling source symlinks (with `errs.ErrConfig` / `fspath.ErrDanglingSymlink`), while preserving legitimate in-repo symlinks, non-regular skips (without blocking on FIFOs), and absent-source skips.
    - In `EnsureForExternalRef` and `EnsureEpicBranch`, validate `RemoteOf(baseRef)` matches bare remote name syntax (`^[A-Za-z0-9._-]+$`, rejecting SCP syntax `user@host:repo/branch`, URLs, `ext::`, and leading `-`), and validate rendered `branch` via `badBranchName` before invoking `git`.
  - Add behavioral tests covering escaping leaf/intermediate/dangling source symlinks in `copyIn` and SCP/dash `base_ref` / `branch_template` refusals.
- **Acceptance tests:**
  - `go test ./internal/worktrees/...` passes.

### T4: Enforce `internal/config` default-deny allowlist, stealth isolation, and local `[worker] env` precedence
- **Owner:** `senior-engineer`
- **Depends on:** T1, T2, T3
- **Files:**
  - `internal/config/enterprise.go`
  - `internal/config/load.go`
  - `internal/config/telemetry.go`
  - `internal/config/tracker_identity.go`
  - `internal/config/tiers.go`
  - `internal/config/lifecycle.go`
  - `internal/config/validate.go`
  - `internal/config/enterprise_test.go`
  - `internal/config/load_test.go`
  - `internal/config/decode_test.go`
  - `internal/config/multiplexer_test.go`
  - `internal/config/usage_mode_test.go`
  - `internal/config/telemetry_test.go`
  - `internal/config/tracker_identity_test.go`
  - `internal/config/layout_test.go`
  - `internal/config/tiers_test.go`
  - `internal/assetroots/roots.go`
  - `internal/assetroots/roots_test.go`
  - `internal/install/stealth.go`
  - `internal/install/stealth_test.go`
  - `internal/adapters/overlay.go`
  - `internal/adapters/append_override_test.go`
  - `cmd/shachar/worker_cmd.go`
  - `cmd/shachar/worker_cmd_test.go`
  - Affected `cmd/shachar/*_test.go` fixtures that write newly local-only keys into `.agents/scheduler.toml` (`main_part4_test.go`, `compact_cmd_test.go`, `multiplexer_flag_test.go`, `usage_api_mode_test.go`, `config_multiplexer_doc_test.go`, `config_golden_test.go`, `billing_status_test.go`, `billing_verify_test.go`, `init_stealth_test.go`, and any other `writeTempRepo` caller exercising local-only keys)
- **Scope:**
  - Replace the denylist in `internal/config/enterprise.go` with the explicit committable-key allowlist (`design.md` §1) so every non-allowlisted known schema key (and all future keys by default) is refused before decode in committed `.agents/scheduler.toml`, while empty table headers and retired keys keep their existing behavior.
  - Add `[prompts]` committed relative-path refusal (forbidding absolute paths, `..`, and drive prefixes in committed layers), `worktree.base_ref` and `worktree.branch_template` validation in `validateWorktree`, and local `[worker] env` vs `[worker.env_policy] deny` fail-closed validation in `validate`.
  - Pre-resolve local `[repo] mode` from trusted local layers before reading `layerPolicy` in `config.Load`, `ResolveTelemetryPolicy`, `ReadTrackerIdentity`, and `LifecycleOptions`:
    - When effective local `[repo] mode == "stealth"`, skip `.agents/scheduler.toml` completely in `Load`, `ResolveTelemetryPolicy`, and `ReadTrackerIdentity`; pass `CoreRoot: UserAssetsDir(home)` and `RepoRoot: ""` in `tierLoadOptions` and `LifecycleOptions`.
    - Under `mode == "auto"` without `.shachar/`, fix `LifecycleOptions` to use `CoreRoot: UserAssetsDir(home)` while keeping `RepoRoot: repoRoot` (preserving user-scope and homelab `auto` behavior).
  - Propagate explicit stealth `SkipRepoLayer` in `internal/assetroots/roots.go` (`Roots.TierLoadOptions()` sets `RepoRoot: ""` in explicit stealth).
  - Update `internal/install/stealth.go` (`InstallStealth` skips `readTiersOverride(roots.RepoRoot)` and passes `Root: ""` to `adapters.RenderStealth`) and `internal/adapters/overlay.go` (`RenderRepoLayered` handles blank `opts.Root` cleanly while still composing home overlays).
  - Update `cmd/shachar/worker_cmd.go` (`workerExtraEnv`) so `harnessEnv` overlays `cfg.Worker.Env` (order: `cfg.Worker.Env -> harnessEnv -> stealth`).
  - Update existing `internal/config/*_test.go` and `cmd/shachar/*_test.go` fixtures that previously wrote newly local-only keys into `.agents/scheduler.toml` to write them to the home-local layer instead, and add behavioral tests for the allowlist, stealth repo-layer isolation (with hostile `.agents/*` files and zero `git status --porcelain` diff), `worker.env` vs `env_policy.deny`, `harnessEnv` precedence, committed `[prompts]` abs/`..` refusals, and `worktree.base_ref`/`branch_template` refusals.
- **Acceptance tests:**
  - `mise run go:test` and `mise run go:lint` pass cleanly across the entire repository.

### T5: Update enterprise trust-boundary and migration documentation
- **Owner:** `technical-writer`
- **Depends on:** T4
- **Files:**
  - `docs/scheduler-enterprise.md`
  - `docs/scheduler.md`
  - `docs/scheduler-configuration-zellij-1.md`
  - `docs/agent-tooling.md`
- **Scope:**
  - Document the default-deny committable-key allowlist for `.agents/scheduler.toml`, complete stealth-mode isolation of `.agents/{scheduler,lifecycle,tiers}.toml` and `.agents/overlay/`, local-only `[forge] host`, `[providers.*]`, `[release] mode = "command"`/`command` (with env scrubbing), monotonic user-global lifecycle tightening, `0600` private home requirements for `tiers.toml` and `lifecycle.toml`, and `[worker] env` vs `env_policy.deny` / `harnessEnv` precedence.
  - Add a concise migration checklist for operators upgrading homelab/committed repositories whose `.agents/scheduler.toml`, `.agents/tiers.toml`, or `.agents/lifecycle.toml` previously set newly local-only keys (how to move them to `~/.shachar/config.toml` or `~/.shachar/repos/<key>/*` using `shachar config --paths`).
