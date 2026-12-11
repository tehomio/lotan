# shachar/journal Specification Delta

## MODIFIED Requirements

### Requirement: Additive run data keys
`run.claimed` MAY carry `workflow` (`build` or `research`, absent/empty folding to `build`), `terminal_gate` (resolved lifecycle gate folding into `RunState.TerminalGate`), and `external_ref` (external tracker reference folding into `RunState.ExternalRef`). `run.bead_closed` MAY carry informational `reason`. Legacy journals without these keys SHALL fold unchanged.

#### Scenario: Legacy claim
- **WHEN** a `run.claimed` has no `workflow`, `terminal_gate`, or `external_ref`
- **THEN** the folded run's workflow is `build` and `TerminalGate` and `ExternalRef` fold empty

#### Scenario: Claim records terminal_gate and external_ref
- **WHEN** `run.claimed` carries `terminal_gate: "ready-pr"` and `external_ref: "PROJ-123"`
- **THEN** the folded `RunState` carries `TerminalGate == "ready-pr"` and `ExternalRef == "PROJ-123"`

## ADDED Requirements

### Requirement: Worker sandbox event
`worker.sandbox` (`events.WorkerSandbox`, actor `worker`, data: `backend`, `network`, `active`, `spawn`) SHALL be registered in `events.KnownEvents`, `events.IsWorkerEvent`, `model.deliberateNoOps`, and `model.wrapperOnlyEvents`. Emitting `worker.sandbox` before agent start SHALL NOT clear `RunState.AwaitingFirstReport`.

#### Scenario: Sandbox wrapper event preserves AwaitingFirstReport
- **WHEN** a spawned run folds `worker.started` followed by `worker.sandbox` before any agent event
- **THEN** `RunState.AwaitingFirstReport` remains `true` and `TestDeclaredNoOpsReallyFoldNothing` passes

### Requirement: PR review feedback loop events
`run.pr_feedback_seen` and `run.pr_feedback_dispatched` (actor `scheduler`) SHALL be registered in `events.KnownEvents` and folded by `internal/model`. `run.pr_feedback_seen` SHALL advance `RunState.ReviewFeedbackCursor`, and `run.pr_feedback_dispatched` SHALL advance `ReviewFeedbackCursor` and increment `RunState.ReviewLoopRounds`.

#### Scenario: Review loop dispatch increments round counter across restart
- **WHEN** a run folds two `run.pr_feedback_dispatched` events
- **THEN** `RunState.ReviewLoopRounds` equals `2` and `ReviewFeedbackCursor` holds the latest cursor

### Requirement: API budget and backoff events
`budget.warn`, `budget.exceeded`, and `usage.api_backoff` (actor `scheduler`) SHALL be registered in `events.KnownEvents`. `budget.warn` SHALL fold onto `RunState.BudgetWarned = true` so warnings fire at most once per run across restarts; `budget.exceeded` and `usage.api_backoff` SHALL be registered in `model.deliberateNoOps`.

#### Scenario: Budget warning folds idempotently
- **WHEN** a run replays a journal containing `budget.warn`
- **THEN** `RunState.BudgetWarned` is `true` while `budget.exceeded` and `usage.api_backoff` alter no other folded run state
