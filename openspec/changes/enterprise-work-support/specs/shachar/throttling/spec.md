# shachar/throttling Specification Delta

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
When a worker in `usage.mode = "api"` exits with a `rate_limited` (HTTP 429) signal, the scheduler SHALL record per-provider exponential backoff bounded by `[usage.api_budget] backoff_base_seconds` and `backoff_max_seconds`, holding subsequent spawns and revives on that provider until the backoff expires and resetting consecutive count upon a clean completion.

#### Scenario: Repeated 429 exits double backoff up to configured ceiling
- **WHEN** a provider records consecutive `rate_limited` exits with `backoff_base_seconds = 30` and `backoff_max_seconds = 120`
- **THEN** the scheduler holds spawns on that provider with exponentially increasing windows capped at `120s` and journals `usage.api_backoff`
