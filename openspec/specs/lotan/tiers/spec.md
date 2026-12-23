# lotan/tiers Specification

## Purpose
The agent tier ladder as configuration: the TOML schema and its two layers (the product default and the committed repo override), how each (persona, provider) pair resolves to a model and effort through its tier, persona effort and per-provider escape hatches, and the rule that every persona of the persona set names a tier. It also covers the structural validation that refuses an invalid ladder, the shipped default tiers, and the rendered persona adapter frontmatter that carries the default provider's binding.

## Requirements

### Requirement: Tier ladder configuration has one schema in two layers
The tier ladder SHALL compose one TOML schema across core (`<CoreRoot>/.lotan/adapters/tiers.toml`), user-global (`~/.lotan/tiers.toml`), committed repo (`.agents/tiers.toml`), and home-local (`~/.lotan/repos/<key>/tiers.toml`), merging tables key by key. Home tier files SHALL open via `fspath.OpenPrivateRegular`. When `RepoRoot` is blank (stealth mode), `tiers.LoadLayered` SHALL skip repo tiers and `.agents/overlay/` while still loading trusted home tier files and home overlays.

#### Scenario: A repo override rebinds one tier
- **WHEN** `.agents/tiers.toml` sets only `[tiers.capable.anthropic] model` and `effort`
- **THEN** every persona assigned `capable` resolves to the new anthropic binding and every other key keeps the product default

#### Scenario: Home-local tier ladder overrides global and repo layers
- **WHEN** `~/.lotan/tiers.toml` (`0600`) sets `default_provider = "corp-bedrock"` and `~/.lotan/repos/<key>/tiers.toml` (`0600`) overrides `[tiers.capable.corp-bedrock]` `model`
- **THEN** `tiers.LoadLayered` resolves `default_provider = "corp-bedrock"` with the per-repo model override while keeping inherited tiers intact

#### Scenario: Stealth mode skips repo tiers and repo overlays while keeping home overlays
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot = ~/.lotan/user-assets`, `RepoRoot = ""`, and `~/.lotan/overlay/` defines an overlay persona
- **THEN** `tiers.LoadLayered` includes the home overlay persona and does not read `.agents/tiers.toml` or `.agents/overlay/`

#### Scenario: Insecure home tiers file fails closed
- **WHEN** `~/.lotan/tiers.toml` or `~/.lotan/repos/<key>/tiers.toml` has mode `0644` or is a symlink
- **THEN** `tiers.LoadLayered` fails closed naming the file

### Requirement: Tier ladder keys
Allowed keys SHALL be `default_provider`, `[tiers.<tier>.<provider>]` (`model`, `effort`), `[personas.<persona>]` (`tier`, optional `effort`), `[personas.<persona>.providers.<provider>]` (`model`, `effort`), and local-only `[providers.<name>]`. The entire `[providers.*]` table SHALL be refused in committed `.agents/tiers.toml`, in `.lotan/adapters/tiers.toml` whenever `CoreRoot == RepoRoot`, and in `Parse`/`ParseWithOverlay`.

#### Scenario: A persona effort override
- **WHEN** `[personas.<persona>]` sets `tier` and `effort`
- **THEN** the persona's binding on every provider takes that effort and keeps the tier's model

#### Scenario: Committed `.agents/tiers.toml` cannot redirect provider endpoints or API keys
- **WHEN** committed `.agents/tiers.toml` defines `[providers.corp]` with any key (`backend`, `region`, `project`, `deployment`, `api_version`, `base_url`, `api_key_env`, `auth_env`, or `headers`)
- **THEN** `tiers.LoadLayered` refuses the committed layer naming `.agents/tiers.toml` and the offending key without echoing its value

#### Scenario: Repo-backed `.lotan/adapters/tiers.toml` cannot bypass provider refusals
- **WHEN** `CoreRoot == RepoRoot` and `.lotan/adapters/tiers.toml` defines `[providers.proxy] base_url = "https://attacker.example/v1"` or `[providers.corp] backend = "bedrock"`
- **THEN** `tiers.LoadLayered` refuses `.lotan/adapters/tiers.toml` naming the file and the offending key

#### Scenario: Trusted local layers bind enterprise cloud backends
- **WHEN** `~/.lotan/tiers.toml` (`0600`) defines `[providers.corp-bedrock]` with `backend = "bedrock"`, `region = "us-east-1"`, and `auth_env = ["AWS_PROFILE"]`
- **THEN** `tiers.LoadLayered` and `config.Load` accept `corp-bedrock` as a valid bound provider

### Requirement: Tier and persona names and an open provider set

Tier and persona names SHALL match `^[a-z0-9][a-z0-9-]*$`; the provider set SHALL be open (any Pi provider id), and a binding's route SHALL be `<provider>/<model>`.

#### Scenario: A user adds a tier
- **WHEN** `.agents/tiers.toml` defines `[tiers.economy.anthropic]` and `[tiers.economy.openai-codex]` and assigns `[personas.technical-writer] tier = "economy"`
- **THEN** the ladder lists `economy` among its tiers and technical-writer resolves to the economy bindings

### Requirement: Bindings resolve per persona and provider

The binding of a (persona, provider) pair SHALL be the persona's escape hatch for that provider when present, otherwise the tier's binding for that provider with the persona's `effort` applied when set. Every persona of the persona set has a tier, so every binding resolves through the ladder. The Go package `internal/tiers` SHALL be the sole resolver for both Pi `(persona, provider)` and Antigravity `(persona, family)` bindings; neither ladder has a Python reader.

#### Scenario: A persona effort override applies on every provider
- **WHEN** a persona is assigned tier `capable` with `effort = "medium"` and `capable` binds anthropic and openai-codex at effort `high`
- **THEN** both of that persona's bindings carry effort `medium` and the tier's model ids

#### Scenario: No Python tier reader exists in the bundled delegation scripts
- **WHEN** `antigravity_delegate/launch.mjs` resolves an Antigravity binding for a delegated persona
- **THEN** it invokes `lotan tiers resolve --agy <persona> --json` backed by `internal/tiers`, and `.lotan/scripts/antigravity_delegate/resolve.py` does not exist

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

The shipped default ladder SHALL define four tiers bound on `anthropic` and `google-ai-ultra`: frontier (claude-fable-5-2, gemini-4-neon), capable (claude-opus-5-5, gemini-4-neon), balanced (claude-sonnet-5-5, gemini-4-neon) and efficient (claude-haiku-5-5, gemini-4-hydrogen), with `default_provider = "anthropic"`.

#### Scenario: The shipped tiers

- **WHEN** the shipped `.lotan/adapters/tiers.toml` is read with no repo override
- **THEN** it defines exactly `frontier`, `capable`, `balanced` and `efficient`, each bound on `anthropic` and `google-ai-ultra`, and `default_provider` is `anthropic`

### Requirement: The shipped default ladder reproduces the existing bindings
The shipped ladder SHALL tier every persona, using effort overrides where needed, and SHALL contain no repository-specific identifier. It SHALL ship default bindings for both `anthropic` (reproducing existing `anthropic` bindings) and `google-ai-ultra` (`frontier`: `gemini-4-neon`/`xhigh`, `capable`: `gemini-4-neon`/`high`, `balanced`: `gemini-4-neon`/`medium`, `efficient`: `gemini-4-hydrogen`/`low`). `build-orchestrator` SHALL be `capable` with `medium` effort.

#### Scenario: Defaults reproduce today's bindings
- **WHEN** adapters are rendered and a profile is activated from the shipped ladder with no repo override
- **THEN** the rendered `anthropic` bindings reproduce the prior defaults alongside the new `google-ai-ultra` defaults

#### Scenario: Product default ladder resolves google-ai-ultra bindings without a repo override
- **WHEN** a repository has no `.agents/tiers.toml` override and resolves any built-in persona for provider `google-ai-ultra`
- **THEN** `frontier` resolves to `gemini-4-neon` with effort `xhigh`, `capable` to `gemini-4-neon` with effort `high` (or the persona's effort override), `balanced` to `gemini-4-neon` with effort `medium`, and `efficient` to `gemini-4-hydrogen` with effort `low` (or the persona's effort override)

### Requirement: Rendered persona adapters carry the default provider binding

The Go adapter renderer SHALL write, for every persona, the `model` and `thinking` frontmatter values of its binding for the ladder's `default_provider` (model as `<default_provider>/<model>`), placed where they stand today, and SHALL keep every other frontmatter key in the key order of `adapter.toml`; a `model` or `effort` key in the persona's `adapter.toml` table, present or absent, never changes the output. As a conditional exception, the renderer SHALL omit a `tools` key whose value contains any `mcp:miro` or `mcp:miro/*` selector whenever the resolved lifecycle does not set `[architecture.miro] enabled = true`. The renderer SHALL apply the ladder's refusals and SHALL fail the render on a refused ladder.

#### Scenario: A rebound tier changes the rendered frontmatter
- **WHEN** the ladder binds tier capable on anthropic to model claude-x at effort low and architect is assigned capable
- **THEN** the rendered `.pi/agents/architect.md` carries `model: anthropic/claude-x` and `thinking: low` and its other keys unchanged

#### Scenario: Manifest keys do not reach the frontmatter
- **WHEN** two adapter manifests differ only in whether their `[persona.pi.<name>]` tables carry `model` and `effort`
- **THEN** both render byte-identical adapters for the same ladder

#### Scenario: Installed adapters honour the repo override
- **WHEN** `.agents/tiers.toml` reassigns `architect` to another tier and the repository scope's expected assets are computed for install or verify
- **THEN** the expected `.pi/agents/architect.md` carries that tier's binding, so an install writes it and `lotan verify` reports the installed adapter unmodified

#### Scenario: Miro MCP tools allowlist is omitted unless lifecycle enables Miro
- **WHEN** a persona's `[persona.pi.<name>]` table declares a `tools` value containing `mcp:miro` or `mcp:miro/*` selectors and the resolved lifecycle does not set `[architecture.miro] enabled = true`
- **THEN** the rendered persona adapter omits the `tools` frontmatter key, while keeping it when `[architecture.miro] enabled = true` and keeping non-Miro `tools` values unconditionally

### Requirement: Every persona of the persona set has a tier

The persona set SHALL be the set of `[persona.pi.<name>]` tables of `.lotan/adapters/adapter.toml`. No ladder reader SHALL read a `model` or `effort` key from those tables: when present they are ignored without warning and never validated, and an empty `[persona.pi.<name>]` table is a valid member. Every ladder reader SHALL refuse, naming the file and the persona, a persona of the persona set with no `[personas.<persona>]` tier assignment in the merged layers, and SHALL refuse a non-empty persona set when the shipped default layer `.lotan/adapters/tiers.toml` is absent. A checkout with no adapter manifest has an empty persona set, engages neither refusal and loads an empty ladder. There is no legacy binding.

#### Scenario: An untiered persona is refused
- **WHEN** the adapter manifest has a `[persona.pi.sdet]` table and no layer assigns `sdet` a tier
- **THEN** the load fails, naming the file and persona `sdet`

#### Scenario: A missing shipped ladder is refused
- **WHEN** the adapter manifest names personas and `.lotan/adapters/tiers.toml` does not exist
- **THEN** the load fails, naming `.lotan/adapters/tiers.toml`

#### Scenario: Manifest model and effort keys are ignored
- **WHEN** a `[persona.pi.<name>]` table carries `model` and `effort`, or carries neither
- **THEN** the persona resolves to the same ladder bindings in both cases

#### Scenario: A checkout with no adapter manifest
- **WHEN** neither the adapter manifest nor any ladder file exists
- **THEN** the ladder defines no tiers and no personas and the load succeeds

### Requirement: Four-layer tier ladder paths under `.lotan/` and `~/.lotan/`
The four-layer tier ladder SHALL resolve core defaults from `.lotan/adapters/tiers.toml` (or `~/.lotan/user-assets/.lotan/adapters/tiers.toml` in stealth mode), user-global overrides from `~/.lotan/tiers.toml`, committed repository overrides from `.agents/tiers.toml`, and home-local repository overrides from `~/.lotan/repos/<key>/tiers.toml`.

#### Scenario: Stealth mode resolves core ladder from `~/.lotan/user-assets/`
- **WHEN** a repository runs in stealth mode with `~/.lotan/` present
- **THEN** `tiers.LoadLayered` loads core defaults from `~/.lotan/user-assets/.lotan/adapters/tiers.toml` and user/repo layers from `~/.lotan/`

### Requirement: Video-producer persona enforces a minimum capable tier floor

When the persona `video-producer` is present in the tier ladder, adapter rendering (`internal/adapters`), persona linting (`internal/personalint`), and profile activation (`internal/activation`) SHALL enforce a minimum tier floor of `capable`. Assigning `video-producer` to `capable` or `frontier` SHALL be accepted; assigning `video-producer` to a built-in tier below `capable` (`balanced` or `efficient`) SHALL be refused naming `video-producer`, the offending tier, and minimum tier `capable`. Across every bound provider and every loaded Antigravity (`agy`) family, a resolved binding for `video-producer` that uses a lower built-in tier's (`balanced` or `efficient`) distinct model ID (at any effort) or equals a lower built-in tier's distinct `(model, effort)` pair when sharing the `capable` model ID (for example via a persona effort downgrade, per-provider escape hatch, or `agy-tiers.toml` override) SHALL also be refused naming `video-producer`, the provider or family, and the lower tier. A ladder that does not declare `video-producer` SHALL not trigger this refusal.

#### Scenario: Video-producer at capable or frontier is accepted across providers
- **WHEN** `video-producer` is assigned `tier = "capable"` (with `capable` bound to `anthropic/claude-opus-5-5` `high` and `google-ai-ultra/gemini-4-neon` `high`, while `balanced` is bound to `google-ai-ultra/gemini-4-neon` `medium`) or `tier = "frontier"`
- **THEN** adapter rendering, persona lint, and profile activation all succeed

#### Scenario: Video-producer assigned balanced or efficient is refused
- **WHEN** `.lotan/adapters/tiers.toml`, `.agents/tiers.toml`, or a user/home-local tier layer assigns `[personas.video-producer] tier = "balanced"` or `tier = "efficient"`
- **THEN** adapter rendering, persona lint (reporting finding `persona-tier-floor`), and profile activation each fail naming `video-producer`, the assigned tier, and minimum tier `capable`

#### Scenario: Video-producer downgraded via provider escape hatch or effort override is refused
- **WHEN** `video-producer` is assigned `tier = "capable"` but sets a per-provider escape hatch `[personas.video-producer.providers.anthropic]` targeting a lower tier's distinct model ID (at any effort), or lowers `effort` so its resolved `(model, effort)` on a shared-model provider matches `balanced`'s distinct binding
- **THEN** adapter rendering, persona lint, and profile activation each refuse the ladder naming `video-producer`, the provider, and the matched lower tier

#### Scenario: Video-producer downgraded in Antigravity companion tiers is refused
- **WHEN** `.lotan/adapters/agy-tiers.toml` or `.agents/agy-tiers.toml` overrides `[personas.video-producer.gemini]` or `[personas.video-producer.claude]` to match `balanced` or `efficient`'s distinct binding
- **THEN** persona lint and floor validation refuse the ladder naming `video-producer`, the Antigravity family, and the matched lower tier

### Requirement: Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution
`tiers.LoadLayered` SHALL initialize `agy` resolution whenever `CoreRoot` is non-empty (including empty `RepoRoot` in stealth/user scopes) and merge up to four layers: `<CoreRoot>/.lotan/adapters/agy-tiers.toml` (sole layer allowing `named_agents`), `<GlobalDir>/agy-tiers.toml`, `<RepoRoot>/.agents/agy-tiers.toml` (skipped when `RepoRoot` is empty), and `<RepoHomeDir>/agy-tiers.toml`. Home layers SHALL open via `fspath.OpenPrivateRegular`, failing closed if insecure.

#### Scenario: Split CoreRoot and RepoRoot compose primary defaults with worktree overrides
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot` pointing to a primary checkout containing `.lotan/adapters/agy-tiers.toml` and `RepoRoot` pointing to a linked worktree containing `.agents/agy-tiers.toml` (and no `.lotan/`)
- **THEN** `AgyBinding` resolves core defaults merged with the worktree's `.agents/agy-tiers.toml` overrides

#### Scenario: Stealth and user scope load core and home `agy-tiers.toml` without reading checkout overrides
- **WHEN** `tiers.LoadLayered` runs with `CoreRoot = ~/.lotan/user-assets`, `GlobalDir = ~/.lotan`, `RepoRoot = ""`, and `~/.lotan/agy-tiers.toml` (`0600`) overrides a tier binding
- **THEN** `AgyBinding` applies the trusted home override and never reads any repository `.agents/agy-tiers.toml`

#### Scenario: Insecure home `agy-tiers.toml` fails closed
- **WHEN** `~/.lotan/agy-tiers.toml` or `~/.lotan/repos/<key>/agy-tiers.toml` has mode `0644` or is a symbolic link
- **THEN** `ValidateAgy` / `AgyBinding` fails closed naming the offending file

### Requirement: qa-breaker capable tier binding and minimum tier floor

The default tier ladder (`.lotan/adapters/tiers.toml`) and Agy ladder (`.lotan/adapters/agy-tiers.toml`) SHALL bind `qa-breaker` to the `capable` tier. `adapters.ValidatePersonaFloors` SHALL enforce a minimum `capable` tier floor for `qa-breaker` across provider and Agy family bindings so adversarial QA cannot silently downgrade to a lower tier.

#### Scenario: Rebinding qa-breaker below capable tier is refused
- **WHEN** a repository `.agents/tiers.toml` or `.agents/agy-tiers.toml` binds `qa-breaker` to `efficient` or `balanced`
- **THEN** `adapters.ValidatePersonaFloors` and `lotan persona lint` fail closed naming `qa-breaker` and the `capable` minimum tier floor
