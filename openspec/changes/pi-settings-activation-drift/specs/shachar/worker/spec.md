# shachar/worker Specification Delta

## MODIFIED Requirements

### Requirement: Build pane provider is chosen by headroom
In subscription billing mode, at every Build and scheduler-dispatched Research pane spawn, revive, and resume, the scheduler SHALL pick the lowest-used discovered, un-halted, routable `[usage] auth_keys` provider below cap (ties in `auth_keys` order). It SHALL fall back to ignoring cap ONLY when no discovered, un-halted provider with spare cap was skipped as unroutable; otherwise it SHALL defer without exceeding cap. Any skipped unroutable provider SHALL emit a `_scheduler` drift diagnostic.

#### Scenario: Lower usage wins
- **WHEN** a Build pane spawns, anthropic is at 60 % and openai-codex at 30 %, and both are below their caps
- **THEN** the pane starts on openai-codex with the persona's openai-codex route

#### Scenario: Tie goes to anthropic
- **WHEN** `[usage] auth_keys = ["anthropic", "openai-codex"]` and both providers are at 50 % and below their caps
- **THEN** the pane starts on anthropic because anthropic is first in `auth_keys`

#### Scenario: A full share is skipped
- **WHEN** openai-codex has the lower usage but already runs as many panes as its cap
- **THEN** the pane starts on the next eligible provider below cap

#### Scenario: Revive re-chooses
- **WHEN** a run that spawned on openai-codex is revived while openai-codex is halted
- **THEN** the revived pane starts on an eligible un-halted provider

#### Scenario: Unroutable sibling does not cause Pass 2 to exceed another provider's throttle cap
- **WHEN** `anthropic` is at `cap = 1` with 1 live pane, `google-ai-ultra` is discovered, un-halted, and below its cap, and `.pi/settings.json` lacks a `google-ai-ultra` binding
- **THEN** a second pane spawn does NOT exceed `anthropic`'s cap; the scheduler journals a drift diagnostic naming `google-ai-ultra` and `.pi/settings.json` and defers the spawn without parking the bead

#### Scenario: Unroutable sibling still allows spawning on a routable provider below cap with a drift diagnostic
- **WHEN** `anthropic` is below its cap (`live < cap`), `google-ai-ultra` is discovered and un-halted with lower usage, and `.pi/settings.json` lacks a `google-ai-ultra` binding
- **THEN** the pane spawns on `anthropic` AND the scheduler journals a drift diagnostic on `_scheduler` naming `google-ai-ultra` and `.pi/settings.json`

## ADDED Requirements

### Requirement: Cross-family reviewer flag requires a routable sibling provider
`run.spawned` and `run.revived` SHALL set `cross_family` to `true` only when, in subscription billing mode, at least one other provider (`q != provider`) in the current tick's throttle orders is discovered, not halted, AND routable in the active harness binding (including `subagents.reviewerBindings` when running on Pi activated settings). Otherwise `cross_family` SHALL be `false`.

#### Scenario: Unroutable sibling provider yields `cross_family = false`
- **WHEN** `anthropic` and `google-ai-ultra` are both discovered and un-halted, a pane spawns on `anthropic`, and `.pi/settings.json` lacks `google-ai-ultra` or `subagents.reviewerBindings`
- **THEN** `run.spawned` journals `cross_family: false`
