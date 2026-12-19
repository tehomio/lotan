# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: status surfaces resolved lifecycle architecture policy

`lotan status` (text and `--json`) SHALL include the resolved `architecture` policy under `lifecycle` (carrying `path`, optional `guidance`, and `miro` settings with per-field source attribution) whenever lifecycle configuration is present. `lotan verify` SHALL report any invalid `[architecture]` or `[architecture.miro]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle architecture policy

- **WHEN** `.agents/lifecycle.toml` configures `[architecture]` with `path = "ARCHITECTURE.md"` and `[architecture.miro]` in `shared-board` mode with `section = "lotan"`
- **THEN** `lotan --json status` includes `lifecycle.architecture.path.value == "ARCHITECTURE.md"`, `lifecycle.architecture.miro.enabled.value == true`, and `lifecycle.architecture.miro.section.value == "lotan"`, and `lotan status` text renders the `architecture` line under `lifecycle:`
