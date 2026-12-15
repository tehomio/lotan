# shachar/tiers Specification Delta

## MODIFIED Requirements

### Requirement: Tier ladder configuration has one schema in two layers
The tier ladder SHALL compose one TOML schema across core (`<CoreRoot>/.shachar/adapters/tiers.toml`), user-global (`~/.shachar/tiers.toml`), committed repo (`.agents/tiers.toml`), and home-local (`~/.shachar/repos/<key>/tiers.toml`), merging tables key by key. Home tier files SHALL open via `fspath.OpenPrivateRegular`. When `RepoRoot` is blank (stealth mode), `tiers.LoadLayered` SHALL skip repo tiers and `.agents/overlay/` while still loading trusted home tier files and home overlays.

#### Scenario: A repo override rebinds one tier
- **WHEN** `.agents/tiers.toml` sets only `[tiers.capable.anthropic] model` and `effort`
- **THEN** every persona assigned `capable` resolves to the new anthropic binding and every other key keeps the product default

#### Scenario: Home-local tier ladder overrides global and repo layers
- **WHEN** `~/.shachar/tiers.toml` (`0600`) sets `default_provider = "corp-bedrock"` and `~/.shachar/repos/<key>/tiers.toml` (`0600`) overrides `[tiers.capable.corp-bedrock]` `model`
- **THEN** `tiers.LoadLayered` resolves `default_provider = "corp-bedrock"` with the per-repo model override while keeping inherited tiers intact

#### Scenario: Stealth mode skips repo tiers and repo overlays while keeping home overlays
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot = ~/.shachar/user-assets`, `RepoRoot = ""`, and `~/.shachar/overlay/` defines an overlay persona
- **THEN** `tiers.LoadLayered` includes the home overlay persona and does not read `.agents/tiers.toml` or `.agents/overlay/`

#### Scenario: Insecure home tiers file fails closed
- **WHEN** `~/.shachar/tiers.toml` or `~/.shachar/repos/<key>/tiers.toml` has mode `0644` or is a symlink
- **THEN** `tiers.LoadLayered` fails closed naming the file

### Requirement: Tier ladder keys
Allowed keys SHALL be `default_provider`, `[tiers.<tier>.<provider>]` (`model`, `effort`), `[personas.<persona>]` (`tier`, optional `effort`), `[personas.<persona>.providers.<provider>]` (`model`, `effort`), and local-only `[providers.<name>]`. The entire `[providers.*]` table SHALL be refused in committed `.agents/tiers.toml`, in `.shachar/adapters/tiers.toml` whenever `CoreRoot == RepoRoot`, and in `Parse`/`ParseWithOverlay`.

#### Scenario: A persona effort override
- **WHEN** `[personas.<persona>]` sets `tier` and `effort`
- **THEN** the persona's binding on every provider takes that effort and keeps the tier's model

#### Scenario: Committed `.agents/tiers.toml` cannot redirect provider endpoints or API keys
- **WHEN** committed `.agents/tiers.toml` defines `[providers.corp]` with any key (`backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, or `headers`)
- **THEN** `tiers.LoadLayered` refuses the committed layer naming `.agents/tiers.toml` and the offending key without echoing its value

#### Scenario: Repo-backed `.shachar/adapters/tiers.toml` cannot bypass provider refusals
- **WHEN** `CoreRoot == RepoRoot` and `.shachar/adapters/tiers.toml` defines `[providers.proxy] base_url = "https://attacker.example/v1"` or `[providers.corp] backend = "bedrock"`
- **THEN** `tiers.LoadLayered` refuses `.shachar/adapters/tiers.toml` naming the file and the offending key

#### Scenario: Trusted local layers bind enterprise cloud backends
- **WHEN** `~/.shachar/tiers.toml` (`0600`) defines `[providers.corp-bedrock]` with `backend = "bedrock"`, `region = "us-east-1"`, and `auth_env = ["AWS_PROFILE"]`
- **THEN** `tiers.LoadLayered` and `config.Load` accept `corp-bedrock` as a valid bound provider
