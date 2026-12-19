# shachar/journal Specification Delta

## REMOVED Requirements

### Requirement: Research spawns carry the review family but no provider
**Reason**: Scheduler-dispatched Research panes now participate in N-provider headroom flipping and record their chosen `provider` on `run.spawned` and `run.revived` just like Build panes.
**Migration**: Journal readers that fold Research spawns now read `provider` from `run.spawned` / `run.revived` when present (historical Research events without `provider` remain valid).

## MODIFIED Requirements

### Requirement: Spawn records the pane provider and review family
`run.spawned` and `run.revived` for both Build runs and scheduler-dispatched Research runs SHALL carry `provider` (the auth store key of the provider the pane started on, for example `anthropic`, `google-ai-ultra`, or `openai-codex`) and `cross_family` (boolean). The fold SHALL record both on the run, the latest spawn or revive winning, and SHALL read a run whose records carry no `provider` as `anthropic`.

#### Scenario: Codex spawn
- **WHEN** a Build pane starts on openai-codex with cross-family reviewers
- **THEN** its `run.spawned` carries `provider: openai-codex` and `cross_family: true`

#### Scenario: Legacy run folds as anthropic
- **WHEN** a run's `run.spawned` has no `provider` key
- **THEN** the run folds with provider `anthropic`

#### Scenario: Revive overrides the spawn
- **WHEN** a run spawned with `cross_family: false` is revived with `cross_family: true`
- **THEN** the folded run's `cross_family` is true

#### Scenario: Research spawn journals chosen provider and cross_family
- **WHEN** a scheduler-dispatched Research pane spawns on `google-ai-ultra` while `anthropic` is healthy
- **THEN** `run.spawned` records `provider: "google-ai-ultra"` and `cross_family: true`
