# shachar/tiers Specification

## Purpose
The agent tier ladder as configuration: the TOML schema and its two layers (the product default and the committed repo override), how each (persona, provider) pair resolves to a model and effort through its tier, persona effort and per-provider escape hatches, and the rule that every persona of the persona set names a tier. It also covers the structural validation that refuses an invalid ladder, the shipped default tiers, and the rendered persona adapter frontmatter that carries the default provider's binding.

## Requirements

### Requirement: Tier ladder configuration has one schema in two layers
The tier ladder SHALL use one TOML schema composed across up to four layers in precedence order: core `<CoreRoot>/.shachar/adapters/tiers.toml`, user-global `~/.shachar/tiers.toml`, committed repo `.agents/tiers.toml`, and per-repo home-local `~/.shachar/repos/<key>/tiers.toml`, merging tables key by key and replacing scalars. `tiers.Load(root)` SHALL keep 2-layer compatibility when home files are absent.

#### Scenario: A repo override rebinds one tier
- **WHEN** `.agents/tiers.toml` sets only `[tiers.capable.anthropic] model` and `effort`
- **THEN** every persona assigned `capable` resolves to the new anthropic binding and every other key keeps the product default

#### Scenario: Home-local tier ladder overrides global and repo layers
- **WHEN** `~/.shachar/tiers.toml` sets `default_provider = "corp-bedrock"` and `~/.shachar/repos/<key>/tiers.toml` overrides `[tiers.capable.corp-bedrock]` `model`
- **THEN** `tiers.LoadLayered` resolves `default_provider = "corp-bedrock"` with the per-repo model override while keeping inherited tiers intact

### Requirement: Tier ladder keys
Allowed keys SHALL be `default_provider`, `[tiers.<tier>.<provider>]` (`model`, `effort`), `[personas.<persona>]` (`tier`, optional `effort`), `[personas.<persona>.providers.<provider>]` (`model`, `effort`), and optional `[providers.<name>]` (`backend`, `base_url`, `region`, `project`, `deployment`, `api_version`, `api_key_env`, `auth_env`, `headers`). `base_url`, `api_key_env`, `auth_env`, and `headers` SHALL be refused in committed `.agents/tiers.toml`.

#### Scenario: A persona effort override
- **WHEN** `[personas.<persona>]` sets `tier` and `effort`
- **THEN** the persona's binding on every provider takes that effort and keeps the tier's model

#### Scenario: Committed `.agents/tiers.toml` cannot redirect provider endpoints or API keys
- **WHEN** committed `.agents/tiers.toml` defines `[providers.proxy] base_url = "https://attacker.example/v1"` or `api_key_env = "ANTHROPIC_API_KEY"`
- **THEN** `tiers.LoadLayered` refuses the committed layer naming the file and offending key

#### Scenario: Trusted local layers bind enterprise cloud backends
- **WHEN** `~/.shachar/tiers.toml` defines `[providers.corp-bedrock]` with `backend = "bedrock"`, `region = "us-east-1"`, and `auth_env = ["AWS_PROFILE"]`
- **THEN** `tiers.LoadLayered` and `config.Load` accept `corp-bedrock` as a valid bound provider

### Requirement: Tier and persona names and an open provider set

Tier and persona names SHALL match `^[a-z0-9][a-z0-9-]*$`; the provider set SHALL be open (any Pi provider id), and a binding's route SHALL be `<provider>/<model>`.

#### Scenario: A user adds a tier
- **WHEN** `.agents/tiers.toml` defines `[tiers.economy.anthropic]` and `[tiers.economy.openai-codex]` and assigns `[personas.technical-writer] tier = "economy"`
- **THEN** the ladder lists `economy` among its tiers and technical-writer resolves to the economy bindings

### Requirement: Bindings resolve per persona and provider

The binding of a (persona, provider) pair SHALL be the persona's escape hatch for that provider when present, otherwise the tier's binding for that provider with the persona's `effort` applied when set. Every persona of the persona set has a tier, so every binding resolves through the ladder. The Go package `go/shachar/internal/tiers` SHALL resolve every (persona, provider) pair; the tier ladder has no Python reader.

#### Scenario: A persona effort override applies on every provider
- **WHEN** a persona is assigned tier `capable` with `effort = "medium"` and `capable` binds anthropic and openai-codex at effort `high`
- **THEN** both of that persona's bindings carry effort `medium` and the tier's model ids

### Requirement: Every ladder reader refuses a structurally invalid ladder

Every reader of the ladder SHALL refuse, without calling the harness: an unknown key or table; a `[personas.<persona>]` entry for a name outside the persona set; a persona naming a tier that no layer defines; an `effort` outside off|minimal|low|medium|high|xhigh|max; a `default_provider` that no tier binds; and a missing binding, meaning a tier assigned to some persona lacks a provider that some tier binds, unless that persona's escape hatch covers it.

#### Scenario: A missing binding is refused
- **WHEN** tier `balanced` binds only anthropic, another tier binds openai-codex, and persona sdet is assigned `balanced` with no escape hatch
- **THEN** the load fails naming the file, persona sdet, tier balanced and provider openai-codex

#### Scenario: An unknown key is refused
- **WHEN** a layer holds `[personas.architect] modle = "x"`
- **THEN** the load fails naming that layer's file and the key

### Requirement: Ladder refusals name the file, the persona or tier, and the provider

A refusal SHALL name the file, the persona or tier, and the provider. Model ids SHALL NOT be checked against any catalog here.

#### Scenario: A refusal names its source

- **WHEN** `.agents/tiers.toml` assigns a persona a tier no layer defines
- **THEN** the refusal names `.agents/tiers.toml`, the persona and the tier, and no catalog is consulted

### Requirement: The shipped default ladder defines four tiers

The shipped default ladder SHALL define four tiers bound on `anthropic` and `openai-codex`: frontier (claude-fable-5-2, gpt-6.2-astra), capable (claude-opus-5-5, gpt-6.2-sol), balanced (claude-sonnet-5-5, gpt-6.1-terra) and efficient (claude-haiku-5-5, gpt-6-luna), with `default_provider = "anthropic"`.

#### Scenario: The shipped tiers

- **WHEN** the shipped `.shachar/adapters/tiers.toml` is read with no repo override
- **THEN** it defines exactly `frontier`, `capable`, `balanced` and `efficient`, each bound on `anthropic` and `openai-codex`, and `default_provider` is `anthropic`

### Requirement: The shipped default ladder reproduces the existing bindings

The shipped ladder SHALL tier every persona, using effort overrides where needed, and SHALL contain no repository-specific identifier. Its bindings SHALL reproduce the bindings that existed before the ladder: rendering from it and activating from it SHALL produce the same adapters and settings bytes as before this change. `build-orchestrator` SHALL be `capable` with `medium` effort, preserving its Codex pairing.

#### Scenario: Defaults reproduce today's bindings
- **WHEN** adapters are rendered and a profile is activated from the shipped ladder with no repo override
- **THEN** the rendered adapters and the activated settings equal those committed before this change

### Requirement: Rendered persona adapters carry the default provider binding

The Go adapter renderer SHALL write, for every persona, the `model` and `thinking` frontmatter values of its binding for the ladder's `default_provider` (model as `<default_provider>/<model>`), placed where they stand today, and SHALL keep every other frontmatter key in the key order of `adapter.toml`; a `model` or `effort` key in the persona's `adapter.toml` table, present or absent, never changes the output. The renderer SHALL apply the ladder's refusals and SHALL fail the render on a refused ladder.

#### Scenario: A rebound tier changes the rendered frontmatter
- **WHEN** the ladder binds tier capable on anthropic to model claude-x at effort low and architect is assigned capable
- **THEN** the rendered `.pi/agents/architect.md` carries `model: anthropic/claude-x` and `thinking: low` and its other keys unchanged

#### Scenario: Manifest keys do not reach the frontmatter
- **WHEN** two adapter manifests differ only in whether their `[persona.pi.<name>]` tables carry `model` and `effort`
- **THEN** both render byte-identical adapters for the same ladder

#### Scenario: Installed adapters honour the repo override
- **WHEN** `.agents/tiers.toml` reassigns `architect` to another tier and the repository scope's expected assets are computed for install or verify
- **THEN** the expected `.pi/agents/architect.md` carries that tier's binding, so an install writes it and `shachar verify` reports the installed adapter unmodified

### Requirement: Every persona of the persona set has a tier

The persona set SHALL be the set of `[persona.pi.<name>]` tables of `.shachar/adapters/adapter.toml`. No ladder reader SHALL read a `model` or `effort` key from those tables: when present they are ignored without warning and never validated, and an empty `[persona.pi.<name>]` table is a valid member. Every ladder reader SHALL refuse, naming the file and the persona, a persona of the persona set with no `[personas.<persona>]` tier assignment in the merged layers, and SHALL refuse a non-empty persona set when the shipped default layer `.shachar/adapters/tiers.toml` is absent. A checkout with no adapter manifest has an empty persona set, engages neither refusal and loads an empty ladder. There is no legacy binding.

#### Scenario: An untiered persona is refused
- **WHEN** the adapter manifest has a `[persona.pi.sdet]` table and no layer assigns `sdet` a tier
- **THEN** the load fails, naming the file and persona `sdet`

#### Scenario: A missing shipped ladder is refused
- **WHEN** the adapter manifest names personas and `.shachar/adapters/tiers.toml` does not exist
- **THEN** the load fails, naming `.shachar/adapters/tiers.toml`

#### Scenario: Manifest model and effort keys are ignored
- **WHEN** a `[persona.pi.<name>]` table carries `model` and `effort`, or carries neither
- **THEN** the persona resolves to the same ladder bindings in both cases

#### Scenario: A checkout with no adapter manifest
- **WHEN** neither the adapter manifest nor any ladder file exists
- **THEN** the ladder defines no tiers and no personas and the load succeeds
