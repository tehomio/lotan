# lotan/journal Specification Delta

## ADDED Requirements

### Requirement: Fallback lifecycle events and spawn marker
The journal event vocabulary SHALL include `usage.agy_fallback_activated` (written on `_scheduler` with `source`, `reason`, `expires_at`, and `recycled_runs`) and `usage.agy_fallback_cleared` (written on `_scheduler` with `reason`). `run.spawned` and `run.revived` SHALL accept the additive boolean key `agy_fallback`, emitted when `true` and omitted when `false`, which folds onto `model.RunState.AgyFallback` (defaulting to `false` for older journals).

#### Scenario: Fallback Build spawn records agy_fallback true
- **WHEN** a Build pane spawns on `google-ai-ultra` while fallback is active
- **THEN** `run.spawned` records `"provider": "google-ai-ultra"` and `"agy_fallback": true`, and folding the journal sets `RunState.AgyFallback` to `true`

#### Scenario: Legacy or non-fallback spawn folds agy_fallback false
- **WHEN** a journal contains `run.spawned` without an `agy_fallback` key
- **THEN** folding the journal sets `RunState.AgyFallback` to `false`
