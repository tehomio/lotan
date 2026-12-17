# lotan/worker Specification Delta

## MODIFIED Requirements

### Requirement: Build pane provider is chosen by headroom
In subscription billing mode, at every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL choose the pane's provider among all N configured providers in `[usage] auth_keys` that are discovered, not halted, routable, and below their cap in live panes (counted from the provider each Build or Research run folded), taking the one with the lowest used percentage on its binding window (falling back to lowest used percentage ignoring cap if all eligible providers are at cap). Ties SHALL be broken by `[usage] auth_keys` order, and when no throttle order selects a provider the scheduler SHALL fall back to the first routable provider in `[usage] auth_keys`.

When `ThrottleOrders.AgyFallback` is active:
- Scheduler-dispatched Research panes SHALL be pinned to `anthropic` and SHALL NOT be assigned to `google-ai-ultra`.
- Build panes assigned to `google-ai-ultra` SHALL retain logical accounting provider `"google-ai-ultra"`, resolve `{model}`, `{effort}`, and the orchestrator floor from the `anthropic` persona binding (launching Claude as the orchestrator), set `agy_fallback: true` on `run.spawned`/`run.revived`, and compute `cross_family` as `true` iff `anthropic` is discovered and not halted.

In API billing mode, the provider SHALL be chosen as `API-mode Build pane provider` states.

#### Scenario: Build pane assigned to google-ai-ultra during fallback launches Claude orchestrator
- **WHEN** `ThrottleOrders.AgyFallback` is true and headroom selects `google-ai-ultra` for a Build pane
- **THEN** `{model}` and `{effort}` expand from `build-orchestrator`'s `anthropic` binding, `run.spawned` records `provider: "google-ai-ultra"` and `agy_fallback: true`, and live pane counting attributes the pane to `google-ai-ultra`

#### Scenario: Research pane is pinned to anthropic during fallback
- **WHEN** `ThrottleOrders.AgyFallback` is true and `google-ai-ultra` has lower used percentage than `anthropic`
- **THEN** a scheduler-dispatched Research pane is assigned to `anthropic` rather than `google-ai-ultra`
