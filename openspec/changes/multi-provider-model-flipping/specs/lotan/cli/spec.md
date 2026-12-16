# shachar/cli Specification Delta

## MODIFIED Requirements

### Requirement: `activate` writes the Pi persona settings from the tier ladder
`shachar activate <profile>` SHALL write `.pi/settings.json` in the checkout from the tier ladder (`tiers.Load`), the `[roles]` table of `.shachar/adapters/adapter.toml`, and the `defaultProvider` and `defaultModel` of `.pi/persona-profiles/<profile>.json`; it SHALL ignore every other profile key. It SHALL emit `subagents.agentOverridesByProvider`, a structured per-provider reviewer bindings map consumed by the Lotan Pi extension, and strict `subagents.modelScope.agents` allowlists for every native Pi cross-family reviewer runtime agent (`shachar-review-<provider>-<persona>`, including `anthropic-account-2..10` mirrors for `anthropic`). The command SHALL be offline and SHALL preserve unowned keys of `.pi/settings.json`. `.pi/settings.same-family.json` is no longer required.

#### Scenario: Activating a profile
- **WHEN** `shachar activate claude` runs in a checkout with a valid ladder and profile
- **THEN** `.pi/settings.json` is written, `defaultProvider` and `defaultModel` equal the profile's, and each persona override is its ladder binding on that provider

#### Scenario: An unknown profile
- **WHEN** `shachar activate nope` runs and `.pi/persona-profiles/nope.json` does not exist
- **THEN** the command exits non-zero naming the profile and writes no settings file

#### Scenario: An untiered persona
- **WHEN** a persona of the persona set has no tier assignment in the ladder
- **THEN** the command exits non-zero naming the file and the persona and writes no settings file

#### Scenario: Activate emits native reviewer bindings and strict modelScope entries for google-ai-ultra
- **WHEN** `shachar activate` runs against a tier ladder binding `anthropic` and `google-ai-ultra`
- **THEN** `.pi/settings.json` contains reviewer bindings and `modelScope.agents["shachar-review-google-ai-ultra-review-senior-engineer"]` allowing `google-ai-ultra/gemini-4-neon`
