## ADDED Requirements

### Requirement: qa-breaker capable tier binding and minimum tier floor

The default tier ladder (`.lotan/adapters/tiers.toml`) and Agy ladder (`.lotan/adapters/agy-tiers.toml`) SHALL bind `qa-breaker` to the `capable` tier. `adapters.ValidatePersonaFloors` SHALL enforce a minimum `capable` tier floor for `qa-breaker` across provider and Agy family bindings so adversarial QA cannot silently downgrade to a lower tier.

#### Scenario: Rebinding qa-breaker below capable tier is refused
- **WHEN** a repository `.agents/tiers.toml` or `.agents/agy-tiers.toml` binds `qa-breaker` to `efficient` or `balanced`
- **THEN** `adapters.ValidatePersonaFloors` and `lotan persona lint` fail closed naming `qa-breaker` and the `capable` minimum tier floor
