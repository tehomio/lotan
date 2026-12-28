## ADDED Requirements

### Requirement: Dual-family Agy subscription quota throttling and forced handoff
In subscription mode, `conductor.AgyUsage` SHALL observe `gemini` (`gemini-5h`/`gemini-weekly`) and `claude` (`3p-5h`/`3p-weekly`) independently via `ObservedFamily`/`ObservationForFamily`, probing automatically when `"agy"` is in `[worker] harnesses` or `publish_mixed_cache = true`, and publishing both to `~/.lotan/usage.json`. `throttle.FleetController` SHALL apply independent shares, soft caps, halts, and 95% forced handoffs per `agy-gemini` and `agy-claude` provider.

#### Scenario: `3p-5h` hitting 95% halts and hands off `agy-claude` panes while `agy-gemini` continues running
- **WHEN** `auth_keys = ["agy-gemini", "agy-claude"]`, `gemini-5h`/`gemini-weekly` are at 30% used, and `3p-5h` reaches 96% used while panes run on both providers
- **THEN** `agy-claude` enters halt and requests forced handoffs only for `agy-claude` panes (delivered over `steer-*.json` for ACP panes), while `agy-gemini` absorbs the redistributed fleet share and continues admitting work

#### Scenario: Both Agy quota families halted halts the fleet
- **WHEN** `auth_keys = ["agy-gemini", "agy-claude"]` and both `gemini-5h` and `3p-5h` reach 96% used
- **THEN** both providers enter halt and the fleet halts new admission until the earliest binding reset
