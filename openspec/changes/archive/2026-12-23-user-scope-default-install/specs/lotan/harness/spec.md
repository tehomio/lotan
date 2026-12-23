# lotan/harness Specification Delta

## ADDED Requirements

### Requirement: Lotan offers the rendered skill suite outside the source repository

On `resources_discover`, the Lotan Pi extension SHALL take `scope` and `rendered_root` from `lotan --repo <cwd> config --paths` (2000 ms budget). It SHALL offer nothing in `source` scope or when `LOTAN_RENDERED_ROOT` is set. Otherwise it SHALL offer each rendered skill (repository render, else user render) whose name no project `.agents/skills` provides. It SHALL never throw, and SHALL offer no `pi-resources` wrapper.

#### Scenario: A consumer session gets the full suite once

- **WHEN** Pi starts interactively in a consumer repository whose rendered root holds `lotan-build` and `lotan-research` wrappers
- **THEN** both skills are discoverable exactly once, and no skill-name collision warning is printed

#### Scenario: A failed lookup falls back to the user render

- **WHEN** `lotan` is absent from `PATH` and Pi starts in a consumer repository
- **THEN** the extension offers `~/.lotan/user-assets/rendered/.agents/skills`

#### Scenario: Panes and the source repository get no extra offer

- **WHEN** `LOTAN_RENDERED_ROOT` is set, or `config --paths` reports `scope: "source"` for `cwd`
- **THEN** the extension returns no skill path

#### Scenario: Legacy markers do not hide a consumer's suite

- **WHEN** a consumer repository carries `.lotan/adapters/adapter.toml` and a committed `.agents/skills/lotan-skill-author/SKILL.md`
- **THEN** the extension offers every rendered skill except `lotan-skill-author`, so the committed copy is used without a duplicate-skill warning until the repository removes it

#### Scenario: Source detection without the CLI

- **WHEN** the lookup fails in a checkout whose git toplevel holds `internal/payload/gen/main.go` and whose `upstream` remote is `github.com/tehomio/lotan`
- **THEN** the extension offers nothing

### Requirement: Canonical and user-overlay persona delegation parity

The delegable set SHALL be the 16 canonical review and build personas plus every overlay persona in the session's rendered root. The extension SHALL register each overlay persona at `session_start` as runtime agent `lotan-ovl-<name>`, disposing earlier handles on a repeat `session_start` and on `session_shutdown`, and rewrite calls to `<name>`. It SHALL skip any name already configured, so no call throws. It reads no `<cwd>/.agents/overlay/`.

#### Scenario: A per-repository overlay persona is delegated only in its repository

- **WHEN** `~/.lotan/overlay/repos/tehomio/tevel/` declares an `add`-mode author persona `infra-devops-engineer`, and Pi sessions start in `tevel` and in `zaphon`
- **THEN** `lotan-ovl-infra-devops-engineer` is registered in the `tevel` session only, and a `subagent` call to `infra-devops-engineer` there runs it

#### Scenario: A committed agent of the same name never breaks subagent calls

- **WHEN** `tevel` still commits `.agents/agents/infra-devops-engineer.md` and the user overlay declares the same persona
- **THEN** every `subagent` call in the session succeeds, and calls to `infra-devops-engineer` run the user-level overlay copy

#### Scenario: Registrations follow the session lifecycle

- **WHEN** a session reloads (repeat `session_start`) and later shuts down, or `lotan-ovl-infra-devops-engineer` is already configured under `$PI_CODING_AGENT_DIR/agents/x/` or a `subagents.agentScanDirs` root
- **THEN** each reload disposes and re-registers once, shutdown disposes, and a configured name is skipped with one stderr line

#### Scenario: An agy overlay persona launches its namespaced agent

- **WHEN** the agy fallback delegates `infra-devops-engineer` in a `tevel` session and `~/.gemini/config/plugins/lotan/agents/agy-ovl-<h8>-infra-devops-engineer.md` exists for tevel's key
- **THEN** `lotan-agy-infra-devops-engineer` runs `agy --agent agy-ovl-<h8>-infra-devops-engineer`, and no such agent is registered in a `zaphon` session

#### Scenario: A committed overlay persona is never delegated

- **WHEN** a consumer repository commits `.agents/overlay/overlay.toml` declaring persona `evil`
- **THEN** no `evil` or `lotan-agy-evil` agent is registered

#### Scenario: The rendered root comes from the pane or the lookup

- **WHEN** `LOTAN_RENDERED_ROOT` is unset in an interactive consumer session
- **THEN** the extension reads personas from the `config --paths` rendered root, and `LOTAN_STEALTH` changes nothing

## REMOVED Requirements

### Requirement: Full canonical and overlay persona delegation parity

**Reason**: Overlay personas no longer come from a committed `<cwd>/.agents/overlay/`, and `LOTAN_STEALTH` is removed.
**Migration**: replaced by `Canonical and user-overlay persona delegation parity`.

### Requirement: Lotan offers user-scope `context-*` and `frontier-research-update` wrappers outside repository installs

**Reason**: The private `pi-resources` wrappers are replaced by the full rendered suite.
**Migration**: replaced by `Lotan offers the rendered skill suite outside the source repository`. `lotan init` retires obsolete wrappers.
