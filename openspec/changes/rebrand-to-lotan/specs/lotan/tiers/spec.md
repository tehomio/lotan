## ADDED Requirements

### Requirement: Four-layer tier ladder paths under `.lotan/` and `~/.lotan/`
The four-layer tier ladder SHALL resolve core defaults from `.lotan/adapters/tiers.toml` (or `~/.lotan/user-assets/.lotan/adapters/tiers.toml` in stealth mode), user-global overrides from `~/.lotan/tiers.toml`, committed repository overrides from `.agents/tiers.toml`, and home-local repository overrides from `~/.lotan/repos/<key>/tiers.toml`. Legacy `.shachar/` and `~/.shachar/` fallbacks SHALL apply during Expand only.

#### Scenario: Stealth mode resolves core ladder from `~/.lotan/user-assets/`
- **WHEN** a repository runs in stealth mode with `~/.lotan/` present
- **THEN** `tiers.LoadLayered` loads core defaults from `~/.lotan/user-assets/.lotan/adapters/tiers.toml` and user/repo layers from `~/.lotan/`
