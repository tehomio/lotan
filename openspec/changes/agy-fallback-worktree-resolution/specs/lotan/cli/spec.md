# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan activate --user` merges user-scope Pi subagent bindings
`lotan [--json] activate --user [--json]` SHALL take no `<profile>` arg (exit `2`) and merge only `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}` into `$PI_CODING_AGENT_DIR/settings.json` from user tiers (no repo reads). It SHALL preserve existing keys, omit `defaultProvider`/`defaultModel`/`modelScope`, enforce tier floors, refuse symlinks/corrupt JSON, write atomically, emit `lotan.activate.user/v1` for `--json`, and refuse `--json` on `activate <profile>` (exit `2`).

#### Scenario: `lotan activate --user` merges subagent bindings while preserving user settings
- **WHEN** `$PI_CODING_AGENT_DIR/settings.json` contains custom `defaultProvider`, `defaultModel`, `packages`, and `extensions`, and the operator runs `lotan activate --user --json`
- **THEN** the command exits `0`, emits `lotan.activate.user/v1` with `changed: true`, preserves all existing top-level keys, merges `subagents.agentOverrides`, `subagents.agentOverridesByProvider`, and `subagents.reviewerBindings`, omits `subagents.modelScope`, and a second run reports `changed: false`

#### Scenario: `lotan activate --user` refuses symlinked or corrupt settings and rejects profile arguments
- **WHEN** `$PI_CODING_AGENT_DIR/settings.json` is a symbolic link or contains invalid JSON, or the operator runs `lotan activate --user claude`
- **THEN** the command exits non-zero (`2` for extra profile arg) and writes nothing

### Requirement: `lotan fallback status` reports `effective_reason` when an active latch is ineffective
Whenever fallback is active or forced (`active || forced`) and `effective` is `false`, `lotan fallback status` SHALL include `effective_reason` in JSON (and a parenthetical explanation on the `effective: false (...)` text line) using one of: `api-billing-mode`, `policy-off`, `outside-repo-unconfigured`, `provider-unconfigured`, or `agy-unavailable`. When `effective` is `true` or fallback is neither active nor forced, `effective_reason` SHALL be omitted.

#### Scenario: Fallback status outside a repository explains why active latch is not effective
- **WHEN** `~/.lotan/agy-fallback.json` holds an active latch and `lotan --json fallback status` runs in `~` (outside any git repository) where user-level config omits `google-ai-ultra` from `[usage] auth_keys`
- **THEN** the command exits `0`, emits `active: true`, `effective: false`, and `effective_reason: "outside-repo-unconfigured"`, and text output renders `effective: false` with a parenthetical advising `--repo <target>`

#### Scenario: Missing `agy` binary reports `agy-unavailable`
- **WHEN** fallback is active in a configured subscription-mode repository without `agy` on `PATH` and `lotan --json fallback status` runs
- **THEN** the command exits `0` and emits `effective: false` with `effective_reason: "agy-unavailable"`

### Requirement: Offline `lotan tiers resolve` CLI resolver
The CLI SHALL provide offline, read-only `lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family F] [--provider P] [--user] [--json] <persona>` backed by `internal/tiers`. It SHALL exit `2` on invalid usage, resolve split `(CoreRoot, RepoRoot)` worktrees without `.lotan/`, skip checkout `.agents/` under `LOTAN_STEALTH=1`, `[repo] mode = "stealth"`, or `--user`, enforce tier floors, exit `1` on lookup/validation errors, and emit `lotan.tiers.resolve/v1` for `--json`.

#### Scenario: Consumer worktree without `.lotan/` resolves `agy` binding from primary checkout plus worktree overrides
- **WHEN** `lotan tiers resolve --agy mid-engineer --json` runs inside a linked git worktree that lacks `.lotan/` but contains a branch-local `.agents/agy-tiers.toml` override while the primary checkout holds `.lotan/adapters/`
- **THEN** the command exits `0` and outputs valid `lotan.tiers.resolve/v1` JSON carrying `target: "agy"`, `family`, `model`, and `effort` reflecting the primary checkout defaults layered with the worktree override

#### Scenario: Stealth mode ignores checkout tier overrides and overlays
- **WHEN** `LOTAN_STEALTH=1` is set in a repository containing `.agents/agy-tiers.toml` and `.agents/overlay/overlay.toml`
- **THEN** `lotan tiers resolve --agy mid-engineer --json` resolves from `$LOTAN_ASSETS_ROOT` / `~/.lotan/user-assets/` and trusted home layers without reading checkout `.agents/` files

#### Scenario: Conflicting flags exit with usage code 2
- **WHEN** an operator invokes `lotan tiers resolve --agy --provider anthropic mid-engineer` or `lotan tiers resolve --family gemini mid-engineer`
- **THEN** the command exits `2` with a usage diagnostic on stderr

### Requirement: User-scope `lotan init`, `update`, and `verify` publish inlined `agy` and Pi persona agents
User-scope `lotan init --user`, `lotan update --user`, and `lotan verify --user` SHALL install, refresh, and verify inlined canonical Antigravity persona agents at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` and inlined canonical Pi persona agents at `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md`. `lotan verify --user` SHALL flag missing, modified, or stray files in both subdirectories while leaving sibling `$PI_CODING_AGENT_DIR/agents/*.md` files untouched.

#### Scenario: `lotan init --user` and `lotan verify --user` manage both user-scope persona directories
- **WHEN** `lotan init --user --yes` runs in an environment with `HOME` and `PI_CODING_AGENT_DIR` configured
- **THEN** both `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` and `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` exist for every canonical persona and `lotan verify --user` exits `0`
