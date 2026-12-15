# Proposal: Close Untrusted-Repo Config & Lifecycle RCE Trust-Boundary Gaps

## Problem

Even when a solo operator runs `shachar` locally in zero-commit stealth mode on a shared company repository, pulling a commit that adds `.agents/scheduler.toml`, `.agents/lifecycle.toml`, `.agents/tiers.toml`, `.shachar/adapters/{tiers,lifecycle}.toml`, or `.agents/overlay/` can bypass the existing committed-layer trust boundary and achieve unsandboxed host RCE, credential redirection, sandbox escape, or user-global guardrail weakening:

1. **Fragile denylist in `internal/config/enterprise.go:151-159` omits host-RCE, credential-redirection, and sandbox-escape keys:**
   - `[worker] wrapper` (`internal/scheduler/spawnpane.go:334-350`) replaces the `shachar` wrapper binary outside the OS sandbox.
   - `[worker] env` (`cmd/shachar/worker_cmd.go:275-290`, `internal/worker/worker.go:1021-1042`) merges *after* `ScrubEnv` and *overwrites* provider `harnessEnv`, enabling `LD_PRELOAD`/`NODE_OPTIONS`/`PATH`/endpoint injection.
   - `[worktree] setup_commands` (`internal/worktrees/worktrees.go:1113-1123`) runs arbitrary argv directly on the host with full `os.Environ()`.
   - `[forge] host` (`internal/forge/github.go:89-122`) sets `GH_HOST` while forwarding `GH_TOKEN`/`GH_ENTERPRISE_TOKEN` to an attacker-controlled host.
   - `[compact]` (`internal/compact/compact.go:519-549,633,642,747`) runs `tokens_command` directly on the host (resolving relative paths inside `RepoRoot`) and injects `reset_line`/`skill_command` keystrokes into the operator's interactive home pane.
   - `state_dir`, `[worktree] root`, `[worktree] name_template`, `[worktree] enabled`, `[worktree] copy_paths`, `[worktree] base_ref` (SCP-syntax remote fetch via `RemoteOf`), `[worktree] branch_template`, `[prompts]` absolute paths, `[repo] mode`, `[worker.limits]`, `[guardrails]`, `[zellij] {session,max_panes}`, `[multiplexer]`, and `[usage] mode` (which can disable `[usage.api_budget]`) can escape sandbox write roots, exfiltrate gitignored local secrets, flip stealth off, or weaken local workstation caps.
2. **Unsandboxed host RCE via `[release] mode = "command"` in repo-tracked `lifecycle.toml`:** `internal/lifecycleconfig/resolve.go:22,251` and `release.go:49-52` accept `[release] mode = "command"` + `command` from `.agents/lifecycle.toml` (and repo-backed `.shachar/adapters/lifecycle.toml`), and `internal/scheduler/epiccloseout.go:476-505` executes it on the host via `env ... sh -c <command>` without env scrubbing.
3. **Stealth-mode bleed & `CoreRoot == RepoRoot` bypasses:**
   - `config.Load`, `ReadTrackerIdentity`, `ResolveTelemetryPolicy`, `config.LifecycleOptions`, `tiers.LoadLayered`, `overlay.LoadLayered`, `adapters.RenderStealth`, and `install.InstallStealth` still read repo-committed `.agents/*` files in stealth mode (and `config.LifecycleOptions` hardcodes `CoreRoot: repoRoot`).
   - `internal/tiers/load.go:91` loads `.shachar/adapters/tiers.toml` with `committed: false` even when `CoreRoot == RepoRoot`, bypassing `[providers.*]` committed-layer refusals, and `.agents/tiers.toml` still permits `[providers.*]` `backend`/`region`/`project`/`deployment`/`api_version`.
   - Home-scoped `tiers.toml` and `lifecycle.toml` are read with plain `os.ReadFile` instead of `fspath.OpenPrivateRegular`, and `.agents/lifecycle.toml` can weaken user-global `~/.shachar/lifecycle.toml` `terminal_gate` and `review` policies.
4. **Local `worktree.copy_paths` source-symlink gap:** `internal/worktrees/worktrees.go:813-814` enforces target containment inside the worktree but calls `os.Stat` on `source` without checking that source symlinks stay inside `repoRoot`.

## Scope

### In scope
- **Stealth-mode complete repo-layer isolation** across `internal/config`, `internal/assetroots`, `internal/tiers`, `internal/lifecycleconfig`, `internal/adapters`, `internal/install`, and `internal/scheduler` (zero checkout leakage; repo `.agents/{scheduler,lifecycle,tiers}.toml` and `.agents/overlay/` completely ignored in explicit stealth mode).
- **Default-deny committable-key allowlist** for committed `.agents/scheduler.toml` in `internal/config`, plus committed `[prompts]` relative-path validation and `worktree.{base_ref,branch_template}` validation.
- **Local-only `[worker] env` hardening:** fail closed at `config.Load` when any `[worker] env` key matches `[worker.env_policy] deny`; apply provider `harnessEnv` after `[worker] env` in `cmd/shachar/worker_cmd.go`.
- **Local-only `[forge] host` and entire `[providers.*]` table** in `internal/tiers`, plus `committed: true` enforcement whenever `CoreRoot == RepoRoot`.
- **Local-only `[release] mode = "command"` and `command`** in `internal/lifecycleconfig`, env scrubbing per `[worker.env_policy]` when `epiccloseout.go` executes a local release probe, monotonic tightening over user-global `terminal_gate` and `review` (`stance`/`rounds`) in committed mode, and `fspath.OpenPrivateRegular` on home `tiers.toml` and `lifecycle.toml`.
- **Source-symlink containment** for local `worktree.copy_paths` in `internal/worktrees`.
- **Documentation & migration guide** in `docs/scheduler-enterprise.md`, `docs/scheduler.md`, `docs/scheduler-configuration-zellij-1.md`, and `docs/agent-tooling.md`.

### Out of scope
- Non-Pi harness changes (Pi is the in-scope enterprise harness).
- Agent OS sandbox enforcement defaults or new sandbox backends (tracked separately in E2).
- Changing `.agents/overlay/` `add`/`append`/`override` semantics in committed mode (unchanged; stealth ignores repo overlays).
- Introducing a multi-tier repo-signing or `shachar trust` ledger subsystem.
- Modifying homelab opt-ins in `~/.shachar/config.toml` or `~/.shachar/repos/<key>/config.toml` (all local-only keys remain fully supported in local layers).

## Settled decisions

1. **Stealth-mode isolation:** In stealth mode, `shachar` ignores repo-committed `.agents/{scheduler,lifecycle,tiers}.toml` and `.agents/overlay/` entirely; only `~/.shachar/user-assets`, `~/.shachar/*`, and `~/.shachar/repos/<key>/*` load, and `[repo] mode` is strictly local-only.
2. **Committed `scheduler.toml` allowlist:** Switch from a local-only denylist to an explicit committable-key allowlist (default-deny / local-only for all future keys). Move `worker.wrapper`, `worker.env`, `worktree.{setup_commands,copy_paths,root,name_template,enabled}`, `compact.*`, `state_dir`, `repo.mode`, `forge.host`, `worker.limits.*`, `guardrails.*`, `zellij.{session,max_panes}`, `multiplexer.*`, and `usage.mode` to local-only. Keep relative `[prompts]` globs (forbidding absolute host paths) and validated `worktree.base_ref` / `branch_template` committable.
3. **`[release] mode = "command"` & `command`:** Strictly local-only in `~/.shachar/lifecycle.toml` or `~/.shachar/repos/<key>/lifecycle.toml` (refused in repo-committed `.agents/lifecycle.toml` and repo-backed `.shachar/adapters/lifecycle.toml`); when executed locally, scrub the environment per `env_policy`.
4. **`[forge] host` & `tiers.toml` `[providers.*]`:** Both `[forge] host` and the entire `[providers.*]` table (including `backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, `headers`) are strictly local-only, and `tiers.LoadLayered` enforces committed-layer rules whenever `CoreRoot == RepoRoot`.
5. **Local `[worker] env` precedence:** Fail closed at `config.Load` if any local `[worker] env` key matches `env_policy.deny`, and apply provider `harnessEnv` after `[worker] env` so provider bindings cannot be silently clobbered.
6. **`[repo] mode = "auto"` posture:** Keep `mode = "auto"` working unchanged for trusted homelab repos that commit `.shachar/`; `[repo] mode` is local-only so a repo commit can never override user-global or home-local `mode = "stealth"`.
7. **Committed-mode lifecycle tightening, home-file checks & overlays:** Enforce monotonic tightening over user-global (`~/.shachar/lifecycle.toml`) for `terminal_gate` and `review` (`stance`/`rounds`) in committed mode, require `fspath.OpenPrivateRegular` on home `tiers.toml` and `lifecycle.toml`, and keep committed `.agents/overlay/` `add`/`append`/`override` behavior unchanged (stealth ignores repo overlays).
8. **Migration & `copy_paths` hardening:** Immediate hard fail-closed refusal (exit code 2) for newly local-only keys with actionable error pointing to `~/.shachar/repos/<key>/*`, paired with migration docs; harden local `worktree.copy_paths` against source symlinks escaping `repoRoot`.

## Migration & Compatibility

- **Trusted homelab / committed repos:** Any committed `.agents/scheduler.toml`, `.agents/tiers.toml`, or `.agents/lifecycle.toml` defining a newly local-only key fails closed at load with exit code `2`, naming the offending key (never its value) and the exact home-local destination (`~/.shachar/config.toml` or `~/.shachar/repos/<key>/{config,tiers,lifecycle}.toml`). Operators move workstation/host settings to `~/.shachar/config.toml` or `~/.shachar/repos/<key>/*` (`shachar config --paths` prints the path).
- **Home file permissions:** `~/.shachar/{tiers,lifecycle}.toml` and `~/.shachar/repos/<key>/{tiers,lifecycle}.toml` must be owner-owned `0600` regular single-link files inside `0700` directories (matching `~/.shachar/config.toml`); looser permissions or symlinks fail closed with a clear remediation message.
- **`tehomio/lotan` itself:** Commits no `.agents/scheduler.toml`, no `.agents/tiers.toml`, and only `[release] mode = "release-please"` in `.agents/lifecycle.toml` — zero breakage.

## Affected Public Surfaces

- `shachar/configuration` — default-deny committable-key allowlist for `.agents/scheduler.toml`, stealth-mode isolation of committed layers, local-only `[repo] mode`, `[usage] mode`, `[forge] host`, `[release] command`, monotonic user-global lifecycle tightening, private home `lifecycle.toml`, `[worker] env` vs `env_policy.deny` refusal, committed `[prompts]` and `[worktree]` ref/branch validation.
- `shachar/forge` — `[forge] host` strictly local-only alongside `[forge] token_env`.
- `shachar/tiers` — entire `[providers.*]` table strictly local-only, `CoreRoot == RepoRoot` committed enforcement, stealth-mode repo-layer skip preserving home overlays, private home `tiers.toml`.
- `shachar/worker` — `harnessEnv` precedence over `[worker] env`, `env_policy.deny` enforcement on `[worker] env`, scrubbed environment for local `[release] mode = "command"` probe execution, source-symlink containment for local `worktree.copy_paths`.
