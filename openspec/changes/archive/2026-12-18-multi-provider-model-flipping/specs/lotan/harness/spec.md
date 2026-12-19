# shachar/harness Specification Delta

## ADDED Requirements

### Requirement: Dynamic N-provider cross-family reviewer routing
The Lotan Pi extension SHALL register native Pi runtime agents (`shachar-review-<provider>-<persona>`) from `.pi/settings.json` reviewer bindings and SHALL NOT register `shachar-agy-*` external-CLI agents. On review `subagent` calls, it SHALL read `~/.shachar/usage.json` and route to the available non-self provider with lowest used percentage, falling back to same-family only when all other providers are unavailable or halted.

#### Scenario: Review call routes to healthiest other provider in a 3-provider fleet
- **WHEN** a pane runs on `anthropic`, `google-ai-ultra` is available at 30% used, and `openai-codex` is available at 65% used
- **THEN** a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-google-ai-ultra-review-senior-engineer`

#### Scenario: Review call falls back to same-family when all other providers are halted
- **WHEN** a pane runs on `google-ai-ultra` and both `anthropic` and `openai-codex` are halted or unavailable in `~/.shachar/usage.json`
- **THEN** a `subagent` call to `review-senior-engineer` is rewritten to `shachar-review-google-ai-ultra-review-senior-engineer`

## MODIFIED Requirements

### Requirement: Interactive Lotan usage status
Lotan SHALL show usage from `~/.shachar/usage.json` (accepting N provider rotations with `rotations.length >= 1` plus optional `antigravity` Gemini buckets) in any interactive Pi session, including outside a workspace and without telemetry. It SHALL match the live public session selection uniquely, highlight `G:` as `*G:` when the active model provider is `google-ai-ultra`, and use only the private snapshot without provider calls, auth reads, or Shachar subprocesses. When `~/.shachar` or `usage.json` does not exist (`ENOENT`), Lotan SHALL clear its status entry and render no usage text.

#### Scenario: Account switches with the same model ID
- **WHEN** stock Pi switches provider/account selection without changing the model ID
- **THEN** the uniquely matched new account is shown first in that session only
- **AND** other members keep stable order and other sessions keep their own selection

#### Scenario: Usage or active identity cannot be established
- **WHEN** a valid snapshot cannot be matched uniquely to the current selection
- **THEN** rotations are shown with no active marker; stale and unavailable states are explicit and missing windows never display as zero
- **AND** an unsafe, unsupported, invalid, expired, oversize, changed, or empty snapshot shows usage unavailable without guessing identity or displaying prior data as current

#### Scenario: Snapshot does not exist
- **WHEN** `~/.shachar` or `~/.shachar/usage.json` does not exist, as in API billing mode where nothing writes the snapshot
- **THEN** Lotan clears its lotan status entry and renders no usage text, neither usage unavailable nor any row
- **AND** a snapshot that appears later is rendered at the next refresh, and one that disappears hides the footer again at the next refresh

#### Scenario: Snapshot left by earlier subscription use
- **WHEN** a snapshot written under subscription billing mode remains after the mode becomes API
- **THEN** Lotan renders it while it is valid and shows usage unavailable once it expires, because it reads no Shachar configuration

#### Scenario: Statusline highlights Gemini segment on google-ai-ultra
- **WHEN** the active Pi session model provider is `google-ai-ultra` and `~/.shachar/usage.json` contains fresh `antigravity` Gemini buckets
- **THEN** the Lotan statusline highlights the `G:` segment as active (`*G:`)
