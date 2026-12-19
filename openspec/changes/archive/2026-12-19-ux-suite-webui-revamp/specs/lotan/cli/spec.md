# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: status surfaces resolved lifecycle UX policy and `ux-designer` ownership

`lotan status` (text and `--json`) SHALL include the resolved `ux` policy under `lifecycle` (carrying `surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, and `screenshot_dir`, each with its source layer) whenever lifecycle configuration is present, and SHALL include `ux-designer` under `lifecycle.package_owners` whenever `ux.paths` is non-empty. `lotan verify` SHALL report any invalid `[ux]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle UX policy and package owner

- **WHEN** `.agents/lifecycle.toml` configures `[ux]` with `surface = "web"`, `paths = ["internal/hubui/"]`, and `verify_command = "mise run hubui:verify"`
- **THEN** `lotan --json status` includes `lifecycle.ux.surface.value == "web"`, `lifecycle.ux.paths.value == ["internal/hubui/"]`, `lifecycle.ux.verify_command.value == "mise run hubui:verify"`, and a `lifecycle.package_owners` entry for `ux-designer` with `paths == ["internal/hubui/"]`
- **AND** `lotan status` text renders the `ux [<source>]: ...` line under `lifecycle:` and lists `ux-designer` under `package_owners:`

#### Scenario: Invalid `[ux]` configuration surfaces in `lotan verify`

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "native"` and `ux.paths = ["src/ui/"]` without `verify_command`
- **THEN** `lotan verify` exits non-zero and reports a `lifecycle` finding naming `ux.verify_command`
