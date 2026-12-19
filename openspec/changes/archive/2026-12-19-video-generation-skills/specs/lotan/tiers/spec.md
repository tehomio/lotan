# lotan/tiers Specification Delta

## ADDED Requirements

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
