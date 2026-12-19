# lotan/throttling Specification Delta

## ADDED Requirements

### Requirement: Persisted google-ai-ultra fallback latch with monthly auto-clear
In subscription billing mode when `google-ai-ultra` is listed in `[usage] auth_keys`, `agy` is available on `PATH`, and `[usage] agy_fallback` is not `"off"`, Lotan SHALL maintain a user-wide fallback latch at `~/.lotan/agy-fallback.json` (same-user `0600` regular file inside `0700` `~/.lotan`, atomically replaced). The latch SHALL auto-activate (`source: "auto"`) immediately on a `google-ai-ultra` HTTP 429 matching monthly or quota exhaustion, or after 2 consecutive `google-ai-ultra` HTTP 429 responses within 5 minutes, with `expiresAtMs` set to `00:00:00 UTC` on the 1st of the next calendar month. When `now` reaches or passes `expiresAtMs`, the auto-latch SHALL auto-clear and the conductor SHALL atomically clear the file. A manual latch (`source: "manual"`) SHALL persist across restarts and calendar month boundaries until cleared via `lotan fallback off` or `lotan fallback clear`. When `[usage] agy_fallback` is `"force"` and `agy` is available, fallback SHALL be treated as active regardless of the latch file; when `"off"`, the latch file SHALL be ignored.

#### Scenario: Immediate latch on monthly quota exhaustion 429
- **WHEN** a `google-ai-ultra` request returns HTTP 429 with a monthly or quota exhaustion message on `2026-12-16T15:00:00Z`
- **THEN** `~/.lotan/agy-fallback.json` latches with `active: true`, `source: "auto"`, `reason: "quota-exhausted"`, and `expiresAtMs` equal to `2027-01-01T00:00:00Z`

#### Scenario: Latch after two consecutive 429s within 5 minutes
- **WHEN** `google-ai-ultra` returns two consecutive generic HTTP 429 responses 3 minutes apart with no intervening successful `google-ai-ultra` response
- **THEN** the second 429 latches fallback with `source: "auto"` and `reason: "consecutive-429"`

#### Scenario: Auto-latch clears at 00:00 UTC on the 1st of the next month
- **WHEN** an auto-latch expires at `2027-01-01T00:00:00Z` and the conductor advances at or after `2027-01-01T00:00:00Z`
- **THEN** fallback becomes inactive, `~/.lotan/agy-fallback.json` is cleared, and `usage.agy_fallback_cleared` is journaled on `_scheduler`

#### Scenario: Manual latch survives restart and month boundary
- **WHEN** an operator runs `lotan fallback on` on `2026-12-31T23:59:00Z` and the conductor restarts on `2027-01-01T00:05:00Z`
- **THEN** fallback remains active until the operator runs `lotan fallback off` or `lotan fallback clear`

### Requirement: Anthropic 95% halt pauses google-ai-ultra fallback admission
While `google-ai-ultra` fallback is active, if `anthropic` enters a halted throttle state, the conductor SHALL mark `google-ai-ultra` halted with `Share = 0` and `Cap = 0` in that rotation's `ThrottleOrders` (since fallback panes require a Claude orchestrator), and SHALL recompute fleet `Halted` across all discovered providers so any unaffected third provider (such as `openai-codex`) may continue running.

#### Scenario: Anthropic halt pauses fallback in a two-provider fleet
- **WHEN** `auth_keys = ["anthropic", "google-ai-ultra"]`, fallback is active, and `anthropic` hits 95% halt while `agy` Gemini quota is at 20%
- **THEN** `google-ai-ultra` is marked halted with `Cap = 0` and the fleet halts admission

#### Scenario: Third provider continues when Anthropic halts during fallback
- **WHEN** `auth_keys = ["anthropic", "google-ai-ultra", "openai-codex"]`, fallback is active, `anthropic` hits 95% halt, and `openai-codex` is healthy
- **THEN** `google-ai-ultra` is marked halted with `Cap = 0`, `openai-codex` remains open, and the fleet is not halted

### Requirement: Immediate recycling of running native google-ai-ultra Build panes on latch activation
When `google-ai-ultra` fallback is active, the conductor SHALL request a handoff (`RequestHandoff` with `Reason: "agy-fallback"`) for every owned, non-parked, non-pending Build run currently running natively on `google-ai-ultra` (`EffectiveProvider() == "google-ai-ultra"` and `AgyFallback == false`) so it is recycled onto a Claude orchestrator with `agy` fallback via the existing handoff/revive mechanism. Already-recycled fallback Build panes (`AgyFallback == true`), parked runs, and Research panes SHALL NOT be recycled by this rule.

#### Scenario: Native google-ai-ultra Build pane is recycled on latch activation
- **WHEN** a native `google-ai-ultra` Build pane (`AgyFallback == false`) and a fallback `google-ai-ultra` Build pane (`AgyFallback == true`) are running when fallback activates
- **THEN** the conductor requests a handoff for the native Build pane only and leaves the already-recycled fallback pane running
