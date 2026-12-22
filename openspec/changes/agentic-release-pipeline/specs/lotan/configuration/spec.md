## ADDED Requirements

### Requirement: Committable data-only `[release.pipeline]` lifecycle table

`.agents/lifecycle.toml` SHALL support an optional `[release.pipeline]` table layered `Core -> Global -> Repo -> HomeLocal` declaring `archetype` (`versioned-artifact`, `staged-monorepo`, or `continuous-gitops`), hard RC caps (`deterministic_timeout_minutes` `1..20`, `agentic_timeout_minutes` `1..15`, `max_rc_cycles` `1..2`), `staging_required_for`, `golden_dataset_dir`, Tier A/B bounds, and repo-relative `risk_paths`. It SHALL remain strictly data-only with zero commands, URLs, or secrets.

#### Scenario: Invalid caps or unsafe risk paths in `[release.pipeline]` fail validation closed

- **WHEN** a repository sets `deterministic_timeout_minutes = 30`, `max_rc_cycles = 5`, or a `../` path under `[release.pipeline.risk_paths]`
- **THEN** lifecycle config loading refuses the configuration naming the offending key

### Requirement: Local-only `[release_pipeline]` config and trusted server `--supervisor-config` bounds

Top-level `[release_pipeline]` in `lotan` configuration SHALL be strictly local-only and refused with exit code `2` if present in a committed `.agents/lotan.toml`. In `lotan-server --supervisor-config`, `[release_pipeline]` and `[repos."<id>".release_pipeline]` SHALL reject unknown keys, caps exceeding `20m`/`15m`/`2` cycles, unknown adapter references, or `enabled = true` without a configured server forge, exiting with code `2` at startup.

#### Scenario: Committed `[release_pipeline]` or invalid server caps fail closed with exit 2

- **WHEN** a committed `.agents/lotan.toml` declares `[release_pipeline]` OR `lotan-server serve` loads `--supervisor-config` with `agentic_cap = "25m"` or `enabled = true` without a forge
- **THEN** both `lotan` and `lotan-server` refuse startup with exit code `2` without echoing secret values
