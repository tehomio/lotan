# shachar/throttling Specification Delta

## MODIFIED Requirements

### Requirement: API billing mode builds no subscription usage machinery
In API billing mode (`[usage] mode = "api"`), Shachar SHALL NOT build subscription usage throttling, account discovery, `<stateDir>/usage/`, usage lease, usage-writer record, usage snapshot, or subscription handoffs, leaving any existing usage ledger untouched. Host-pressure fleet sizing and optional local-only `[usage.api_budget]` spend caps and HTTP 429 backoff (persisted under `<stateDir>/budget/api-backoff.json`) SHALL remain active.

#### Scenario: An API-mode loop builds no usage machinery
- **WHEN** a conductor loop or a registered tick runs with `[usage] mode = "api"`
- **THEN** it creates no usage directory under the state directory, reads no usage snapshot, takes no usage lease, writes no usage-writer record and requests no handoff
- **AND** the host-pressure probe still sizes the fleet

#### Scenario: Recorded usage state survives a mode change
- **WHEN** the usage ledger records a halt, a hardened cap and a pending handoff and a tick runs with `[usage] mode = "api"`
- **THEN** the ledger file is left byte-identical and no pane is closed
- **AND** a subscription-mode loop started afterwards reads that ledger as recorded

#### Scenario: API-mode loop writes no subscription usage directory while honoring spend caps
- **WHEN** a conductor loop runs with `[usage] mode = "api"` and `[usage.api_budget] max_usd_per_day = 20.0`
- **THEN** `<stateDir>/usage/` is not created, no subscription lease or snapshot is touched, and host-pressure sizing plus API spend caps remain enforced

## ADDED Requirements

### Requirement: Active API spend guardrails and user-overridable pricing
When `[usage] mode = "api"` and any local-only `[usage.api_budget]` cap (`max_usd_per_run`, `max_usd_per_day`, `max_tokens_per_run`, `max_tokens_per_day`) is positive, the scheduler SHALL price usage from embedded `prices.toml` overlaid with `~/.shachar/prices.toml` and `~/.shachar/repos/<key>/prices.toml`. Daily caps SHALL hold spawns, `warn_ratio` SHALL emit `budget.warn`, and breaches SHALL terminate and park runs (`api-budget-exceeded`) with `budget.exceeded`.

#### Scenario: Daily USD cap holds admission and per-run cap parks runaway worker
- **WHEN** `usage.mode = "api"`, `max_usd_per_run = 5.0`, `max_usd_per_day = 20.0`, and an active run's journaled token usage prices to `$5.40`
- **THEN** the scheduler emits `budget.exceeded`, terminates the pane, and parks the run with `needs-human`

#### Scenario: User-overridable pricing table prices enterprise Bedrock/proxy model IDs
- **WHEN** `~/.shachar/prices.toml` defines rates for `provider = "corp-bedrock"` and an enterprise model ID
- **THEN** `pricing.LoadPricesWithOverrides` computes USD cost for that model using the user-supplied rates

### Requirement: HTTP 429 exponential backoff in API billing mode
When a worker in `usage.mode = "api"` exits with a `rate_limited` (HTTP 429) signal, the scheduler SHALL record per-provider exponential backoff in `<stateDir>/budget/api-backoff.json` bounded by `backoff_base_seconds` and `backoff_max_seconds`, holding subsequent spawns and revives on that provider until the window expires and resetting upon clean completion.

#### Scenario: Repeated 429 exits double backoff up to configured ceiling
- **WHEN** a provider records consecutive `rate_limited` exits with `backoff_base_seconds = 30` and `backoff_max_seconds = 120`
- **THEN** the scheduler holds spawns on that provider with exponentially increasing windows capped at `120s` and journals `usage.api_backoff`
