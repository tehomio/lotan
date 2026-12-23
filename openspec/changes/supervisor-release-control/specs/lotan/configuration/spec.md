## ADDED Requirements

### Requirement: Trusted per-repository release control settings

`--supervisor-config` SHALL accept `[repos."<id>".release_control]` with `enabled`, `max_attempts` (`1..3`), soak lengths, gate paths, rollout location, fleet switch and operator targets. It SHALL exit `2` at startup on unknown keys, invalid values, a missing forge or a repository without `[release_pipeline]`. Repository files SHALL NOT set any of these.

#### Scenario: Too many attempts are refused

- **WHEN** the server starts with `max_attempts = 4`
- **THEN** it exits with code `2` naming the key

### Requirement: Local-only choice to follow the hub's version

`[update] follow = "hub"` SHALL make a host follow the version its hub approves. It SHALL be local-only, default to off and be refused together with `auto_update = true`.

#### Scenario: Two update sources are refused

- **WHEN** a host sets both `follow = "hub"` and `auto_update = true`
- **THEN** configuration loading fails naming both keys
