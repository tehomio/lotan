# lotan/tiers Specification Delta

## MODIFIED Requirements

### Requirement: Bindings resolve per persona and provider

The binding of a (persona, provider) pair SHALL be the persona's escape hatch for that provider when present, otherwise the tier's binding for that provider with the persona's `effort` applied when set. Every persona of the persona set has a tier, so every binding resolves through the ladder. The Go package `internal/tiers` SHALL be the sole resolver for both Pi `(persona, provider)` and Antigravity `(persona, family)` bindings; neither ladder has a Python reader.

#### Scenario: A persona effort override applies on every provider
- **WHEN** a persona is assigned tier `capable` with `effort = "medium"` and `capable` binds anthropic and openai-codex at effort `high`
- **THEN** both of that persona's bindings carry effort `medium` and the tier's model ids

#### Scenario: No Python tier reader exists in the bundled delegation scripts
- **WHEN** `antigravity_delegate/launch.mjs` resolves an Antigravity binding for a delegated persona
- **THEN** it invokes `lotan tiers resolve --agy <persona> --json` backed by `internal/tiers`, and `.lotan/scripts/antigravity_delegate/resolve.py` does not exist

## ADDED Requirements

### Requirement: Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution
`tiers.LoadLayered` SHALL initialize `agy` resolution whenever `CoreRoot` is non-empty (including empty `RepoRoot` in stealth/user scopes) and merge up to four layers: `<CoreRoot>/.lotan/adapters/agy-tiers.toml` (sole layer allowing `named_agents`), `<GlobalDir>/agy-tiers.toml`, `<RepoRoot>/.agents/agy-tiers.toml` (skipped when `RepoRoot` is empty), and `<RepoHomeDir>/agy-tiers.toml`. Home layers SHALL open via `fspath.OpenPrivateRegular`, failing closed if insecure.

#### Scenario: Split CoreRoot and RepoRoot compose primary defaults with worktree overrides
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot` pointing to a primary checkout containing `.lotan/adapters/agy-tiers.toml` and `RepoRoot` pointing to a linked worktree containing `.agents/agy-tiers.toml` (and no `.lotan/`)
- **THEN** `AgyBinding` resolves core defaults merged with the worktree's `.agents/agy-tiers.toml` overrides

#### Scenario: Stealth and user scope load core and home `agy-tiers.toml` without reading checkout overrides
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot = ~/.lotan/user-assets`, `GlobalDir = ~/.lotan`, `RepoRoot = ""`, and `~/.lotan/agy-tiers.toml` (`0600`) overrides a tier binding
- **THEN** `AgyBinding` applies the trusted home override and never reads any repository `.agents/agy-tiers.toml`

#### Scenario: Insecure home `agy-tiers.toml` fails closed
- **WHEN** `~/.lotan/agy-tiers.toml` or `~/.lotan/repos/<key>/agy-tiers.toml` has mode `0644` or is a symbolic link
- **THEN** `ValidateAgy` / `AgyBinding` fails closed naming the offending file
