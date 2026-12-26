## ADDED Requirements

### Requirement: Trusted server-side Vault policy, registry, allowlist, and pre-flight configuration

`lotan-server` `--supervisor-config` SHALL parse `[vault]` operational keys, `[vault.secrets."<id>"]` registry entries, `[repos."<id>".vault]` prefix allowlists, and deploy `preflight_vault` arrays. All Vault policy, registry, allowlist, and pre-flight config SHALL come solely from trusted `--supervisor-config` and fail `lotan-server serve` startup with exit `2` on invalid keys, paths, prefixes, bounds, duplicates, or `human` generators.

#### Scenario: Invalid Vault registry or prefix configuration fails server startup with exit code 2

- **WHEN** `--supervisor-config` declares a `[vault.secrets."bad"]` entry with `source = "human"` and `generator = "random"`, OR declares a prefix without a trailing slash (`probe_prefixes = ["kv/app"]`), OR declares `preflight_vault` without a `[vault]` table
- **THEN** `lotan-server serve` refuses to start and exits with code `2` before opening the hub store
