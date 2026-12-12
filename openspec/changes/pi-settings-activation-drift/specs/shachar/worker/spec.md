# shachar/worker Specification Delta

## MODIFIED Requirements

### Requirement: Build pane provider is chosen by headroom
In subscription billing mode, at every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL choose the pane's provider among all N configured providers in `[usage] auth_keys` that are discovered, not halted, routable, and below their cap in live panes (counted from the provider each Build or Research run folded), taking the one with the lowest used percentage on its binding window. If no eligible provider is below cap, the scheduler SHALL fall back to lowest used percentage ignoring cap ONLY when no discovered, un-halted provider with remaining cap was skipped for being unroutable in the active harness binding; when a routable provider is at or above its cap while an unroutable sibling has remaining cap, the scheduler SHALL NOT exceed the routable provider's cap and SHALL defer the spawn with a drift diagnostic (releasing the claim without parking the bead). Whenever any discovered, un-halted provider in `[usage] auth_keys` is skipped because it is unroutable in the active binding, the scheduler SHALL emit a drift diagnostic on `_scheduler` naming the unroutable provider(s), the active settings path, and remediation (`shachar activate`). Ties SHALL be broken by `[usage] auth_keys` order, and when no throttle order selects a provider the scheduler SHALL fall back to the first routable provider in `[usage] auth_keys`. In API billing mode, the provider SHALL be chosen as `API-mode Build pane provider` states.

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
