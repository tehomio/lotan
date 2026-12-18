# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Lifecycle architecture documentation table

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL support an optional `[architecture]` table with `path` (non-empty repository-relative path without leading `/`, `\`, `..` segments, or control characters; default `"ARCHITECTURE.md"`) and optional `guidance` (string; empty string clears lower layers). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution.

#### Scenario: Default core lifecycle resolves ARCHITECTURE.md with Miro disabled

- **WHEN** a repository defines no `[architecture]` table in `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `architecture.path = "ARCHITECTURE.md"` (source `core`), `architecture.guidance` unset, and `architecture.miro.enabled = false` (source `core`)

#### Scenario: Traversal architecture path is refused

- **WHEN** a layer sets `architecture.path = "../ARCHITECTURE.md"` or an absolute path
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.path` and `lotan verify` reports a lifecycle finding

### Requirement: Lifecycle architecture Miro board table

`[architecture]` SHALL accept an optional `[architecture.miro]` table with `enabled` (bool, default `false`), `mode` (`"shared-board"` | `"per-repo"`), `board_url` (absolute `https` URL with host and no userinfo or control characters), and `section` (non-empty single-line string). When effective `enabled` is `true`, `mode` and `board_url` SHALL be required; `section` SHALL be required for `"shared-board"` and refused if non-empty for `"per-repo"`. Violations SHALL fail load naming the key.

#### Scenario: Repository configures shared-board Miro sync

- **WHEN** `.agents/lifecycle.toml` sets `[architecture]` with `path = "ARCHITECTURE.md"`, non-empty `guidance`, and `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, `board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

#### Scenario: Home-local layer disables Miro over repository config

- **WHEN** `.agents/lifecycle.toml` enables Miro with `mode = "shared-board"`, `board_url`, and `section`, and `~/.lotan/repos/<key>/lifecycle.toml` sets `[architecture.miro] enabled = false`
- **THEN** `lifecycleconfig.ResolveLayered` returns `architecture.miro.enabled = false` with source `home-local`

#### Scenario: Shared-board mode without section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, and a valid `board_url` but omits `section`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section` and `lotan verify` reports a lifecycle finding

#### Scenario: Per-repo mode with non-empty section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "per-repo"`, a valid `board_url`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section`

#### Scenario: Non-HTTPS Miro board URL is refused

- **WHEN** a layer sets `architecture.miro.board_url = "http://miro.com/app/board/x/"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.board_url`
