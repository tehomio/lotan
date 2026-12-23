## MODIFIED Requirements

### Requirement: The shipped default ladder defines four tiers

The shipped default ladder SHALL define four tiers bound on `anthropic` and `google-ai-ultra`: frontier (claude-fable-5-2, gemini-4-neon), capable (claude-opus-5-5, gemini-4-neon), balanced (claude-sonnet-5-5, gemini-4-neon) and efficient (claude-haiku-5-5, gemini-4-hydrogen), with `default_provider = "anthropic"`.

#### Scenario: The shipped tiers

- **WHEN** the shipped `.lotan/adapters/tiers.toml` is read with no repo override
- **THEN** it defines exactly `frontier`, `capable`, `balanced` and `efficient`, each bound on `anthropic` and `google-ai-ultra`, and `default_provider` is `anthropic`
