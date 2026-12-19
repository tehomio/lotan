# shachar/tiers Specification Delta

## MODIFIED Requirements

### Requirement: The shipped default ladder reproduces the existing bindings
The shipped ladder SHALL tier every persona, using effort overrides where needed, and SHALL contain no repository-specific identifier. It SHALL ship default bindings for both `anthropic` (reproducing existing `anthropic` bindings) and `google-ai-ultra` (`frontier`: `gemini-4-neon`/`xhigh`, `capable`: `gemini-4-neon`/`high`, `balanced`: `gemini-4-neon`/`medium`, `efficient`: `gemini-4-hydrogen`/`low`). `build-orchestrator` SHALL be `capable` with `medium` effort.

#### Scenario: Defaults reproduce today's bindings
- **WHEN** adapters are rendered and a profile is activated from the shipped ladder with no repo override
- **THEN** the rendered `anthropic` bindings reproduce the prior defaults alongside the new `google-ai-ultra` defaults

#### Scenario: Product default ladder resolves google-ai-ultra bindings without a repo override
- **WHEN** a repository has no `.agents/tiers.toml` override and resolves any built-in persona for provider `google-ai-ultra`
- **THEN** `frontier` resolves to `gemini-4-neon` with effort `xhigh`, `capable` to `gemini-4-neon` with effort `high` (or the persona's effort override), `balanced` to `gemini-4-neon` with effort `medium`, and `efficient` to `gemini-4-hydrogen` with effort `low` (or the persona's effort override)
