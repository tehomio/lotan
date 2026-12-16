# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Fallback management subcommand
The `lotan` CLI SHALL provide a `fallback` subcommand with verbs `status` (default when omitted), `on`, `off`, and `clear` (alias of `off`), supporting `--note TEXT` (on `on`) and global `--json`. `lotan fallback on` SHALL persist a manual latch in `~/.lotan/agy-fallback.json`; `lotan fallback off` and `lotan fallback clear` SHALL clear any active auto or manual latch; `lotan fallback status` SHALL report effective state, config mode, `agy` availability, latch source/reason/timestamps, and recent 429 count without mutating state.

#### Scenario: Manual toggle persists across invocations
- **WHEN** an operator runs `lotan fallback on --note "monthly limit"` followed by `lotan --json fallback status`
- **THEN** `status` exits `0` and reports `active: true`, `source: "manual"`, and `note: "monthly limit"`

#### Scenario: Clear removes an auto or manual latch
- **WHEN** `~/.lotan/agy-fallback.json` holds an active auto-latch and an operator runs `lotan fallback clear`
- **THEN** the command exits `0` and subsequent `lotan --json fallback status` reports `active: false`

## MODIFIED Requirements

### Requirement: Status command reports fleet state
`lotan status` and `lotan --json status` SHALL include an `agy fallback:` line (text) and an `agy_fallback` object (JSON) in subscription billing mode whenever `google-ai-ultra` fallback is active or forced, and SHALL omit both when fallback is inactive or in API billing mode.

#### Scenario: Status shows active fallback
- **WHEN** `google-ai-ultra` fallback is active in subscription mode and an operator runs `lotan --json status`
- **THEN** the JSON output contains `agy_fallback` with `active: true`, `source`, and `reason`, and text output includes an `agy fallback:` line

#### Scenario: Status omits fallback when inactive
- **WHEN** `google-ai-ultra` fallback is inactive and `agy_fallback` is `"auto"`
- **THEN** `lotan status` text and JSON outputs omit `agy_fallback`
