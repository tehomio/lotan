# lotan/harness Specification Delta

## ADDED Requirements

### Requirement: Lotan offers the rendered skill suite outside the source repository

On `resources_discover`, the Lotan Pi extension SHALL offer nothing when `LOTAN_RENDERED_ROOT` is set, or inside the source repository. Otherwise it SHALL offer `<rendered_root>/.agents/skills` from `lotan --repo <cwd> config --paths` (argv-only, 2000 ms budget), falling back to `~/.lotan/user-assets/rendered/.agents/skills`. It SHALL never throw, and SHALL offer no `pi-resources` wrapper.

#### Scenario: A consumer session gets the full suite once

- **WHEN** Pi starts interactively in a consumer repository whose rendered root holds `lotan-build` and `lotan-research` wrappers
- **THEN** both skills are discoverable exactly once, and no skill-name collision warning is printed

#### Scenario: A failed lookup falls back to the user render

- **WHEN** `lotan` is absent from `PATH` and Pi starts in a consumer repository
- **THEN** the extension offers `~/.lotan/user-assets/rendered/.agents/skills`

#### Scenario: Panes and the source repository get no extra offer

- **WHEN** `LOTAN_RENDERED_ROOT` is set, or `cwd` is inside `tehomio/lotan`
- **THEN** the extension returns no skill path

### Requirement: Canonical and user-overlay persona delegation parity

The delegable set SHALL be the 4 canonical review personas, the 12 canonical non-orchestrator build personas, and every `add`-mode overlay `author` and `review` persona in the session's rendered root. The extension SHALL register each overlay persona at `session_start` through `pi-subagents:runtime-agent-register:v1`, with model and thinking from the rendered `.pi/settings.json`. It SHALL resolve agy agents from `<rendered>/.agents/agy-agents/`, and read no `<cwd>/.agents/overlay/`.

#### Scenario: A per-repository overlay persona is delegated only in its repository

- **WHEN** `~/.lotan/overlay/repos/tehomio/tevel/` declares an `add`-mode author persona `infra-devops-engineer`, and Pi sessions start in `tevel` and in `zaphon`
- **THEN** `infra-devops-engineer` (and `lotan-agy-infra-devops-engineer` when its agy file is rendered) is registered in the `tevel` session only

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
