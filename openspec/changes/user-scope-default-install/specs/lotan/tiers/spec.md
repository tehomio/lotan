# lotan/tiers Specification Delta

## ADDED Requirements

### Requirement: The tier ladder composes core, user and committed layers

The tier ladder SHALL merge one TOML schema key by key across four files:
1. `<CoreRoot>/.lotan/adapters/tiers.toml`;
2. `~/.lotan/overlay/tiers.toml`;
3. the committed `.agents/tiers.toml`;
4. `~/.lotan/overlay/repos/<key>/tiers.toml`.

User files SHALL open via `fspath.OpenPrivateRegular`. Overlay personas SHALL come only from the user overlay layers. A blank `RepoRoot` (outside a repository) skips only the committed file.

#### Scenario: A repo override rebinds one tier

- **WHEN** `.agents/tiers.toml` sets only `[tiers.capable.anthropic] model` and `effort`
- **THEN** every persona assigned `capable` resolves to the new anthropic binding, and every other key keeps the product default

#### Scenario: The per-repository user layer wins over the committed file

- **WHEN** `.agents/tiers.toml` and `~/.lotan/overlay/repos/<key>/tiers.toml` both set `[tiers.capable.anthropic] model`
- **THEN** the per-repository user value is resolved

#### Scenario: A committed overlay persona is not in the ladder

- **WHEN** a consumer checkout carries `.agents/overlay/overlay.toml` declaring persona `wt-specialist` and no user overlay declares it
- **THEN** `tiers.LoadLayered` knows no `wt-specialist`

#### Scenario: Insecure user tiers file fails closed

- **WHEN** `~/.lotan/overlay/tiers.toml` or `~/.lotan/overlay/repos/<key>/tiers.toml` has mode `0644` or is a symlink
- **THEN** `tiers.LoadLayered` fails closed, naming the file

### Requirement: Split-root and four-layer Antigravity (`agy-tiers.toml`) resolution

`tiers.LoadLayered` SHALL initialize `agy` resolution whenever `CoreRoot` is non-empty, and merge up to four layers:
1. `<CoreRoot>/.lotan/adapters/agy-tiers.toml`, the only layer that allows `named_agents`;
2. `~/.lotan/overlay/agy-tiers.toml`;
3. `<RepoRoot>/.agents/agy-tiers.toml`, skipped when `RepoRoot` is empty (outside a repository);
4. `~/.lotan/overlay/repos/<key>/agy-tiers.toml`.

User layers SHALL open via `fspath.OpenPrivateRegular`, failing closed when insecure.

#### Scenario: Consumer worktree composes the user core with the worktree override

- **WHEN** `CoreRoot` is `~/.lotan/user-assets` and a linked worktree carries `.agents/agy-tiers.toml` rebinding `[tiers.balanced.gemini]`
- **THEN** the resolved `agy` binding for a `balanced` persona is the worktree's

## REMOVED Requirements

### Requirement: Tier ladder configuration has one schema in two layers

**Reason**: The user layers moved to `~/.lotan/overlay/`, and a blank `RepoRoot` no longer means stealth.
**Migration**: replaced by `The tier ladder composes core, user and committed layers`.

### Requirement: Four-layer tier ladder paths under `.lotan/` and `~/.lotan/`

**Reason**: The user layers moved to `~/.lotan/overlay/`, and the stealth core path no longer exists.
**Migration**: replaced by `The tier ladder composes core, user and committed layers`. The one-time migration copies `~/.lotan/tiers.toml` and `~/.lotan/repos/<hash>/tiers.toml`.

### Requirement: Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution

**Reason**: Stealth is removed, and the user layer paths moved.
**Migration**: replaced by `Split-root and four-layer Antigravity (agy-tiers.toml) resolution`.
