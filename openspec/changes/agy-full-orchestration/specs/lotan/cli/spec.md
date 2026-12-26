## ADDED Requirements

### Requirement: In-pane subagent broker CLI and MCP server with cross-family failover
`lotan` SHALL expose `lotan subagent run` (`lotan.subagent.run/v1`, exit `0`/`1`/`2`) and stdio MCP `lotan subagent mcp` (`lotan_run_subagent`), resolving 4-layer `agy-tiers.toml`/`tiers.toml`, overlay agents, and read-only `~/.lotan/usage.json` with `Setpgid` timeouts. Cross-family Claude reviews SHALL iterate `[antigravity] claude_review_order` (default `["agy", "pi"]`) across `agy --no-server -p` and `pi -p` on halt/429, degrading to `agy` Gemini if all fail.

#### Scenario: Cross-family Claude review honors `[antigravity] claude_review_order` and fails over on 429
- **WHEN** `claude_review_order = ["pi", "agy"]` (Neon builder on `agy`, Claude reviewer on `pi`) and `lotan subagent run --persona review-senior-engineer --parent-family gemini --prompt "Review diff" --json` runs
- **THEN** the broker invokes `pi -p` with `review-senior-engineer`'s Anthropic binding and read-only tool exclusions first (`backend: "pi-anthropic"`, `cross_family: true`, `degraded: false`)
- **AND** if Pi Anthropic is halted or returns HTTP 429, the broker automatically fails over to `agy --no-server -p` on `3p-*` Claude (`backend: "agy-3p"`), recording both attempts

#### Scenario: Default `claude_review_order = ["agy", "pi"]` prefers `agy` `3p-*` and fails over to `pi -p`
- **WHEN** `claude_review_order` is unset (defaults to `["agy", "pi"]`) and `agy` `3p-*` is halted in `~/.lotan/usage.json` or returns HTTP 429 while Pi Anthropic is available
- **THEN** the broker fails over to `pi -p` with `review-senior-engineer`'s Anthropic binding and emits `lotan.subagent.run/v1` with `backend: "pi-anthropic"`, `resolved_family: "claude"`, `cross_family: true`, `degraded: false`, and both attempts recorded

#### Scenario: Dual Claude exhaustion degrades to same-family Gemini with explicit metadata
- **WHEN** both `agy` `3p-*` and Pi Anthropic fail with exhaustion/429 (or Pi failover is unavailable) during a cross-family review
- **THEN** the broker executes `agy --no-server -p` on `review-senior-engineer`'s Gemini binding and emits `lotan.subagent.run/v1` with `backend: "agy-gemini"`, `resolved_family: "gemini"`, `cross_family: false`, and `degraded: true`

#### Scenario: Unknown persona or invalid flags exit 2 without invoking any model
- **WHEN** `lotan subagent run --persona no-such-persona --prompt "hi"` runs
- **THEN** the command exits `2` naming the unknown persona and invokes neither `agy` nor `pi`

### Requirement: Operator worker inspection and interactive steering via lotan attach --run
`lotan attach` SHALL accept `--run <run-id> [--follow] [--steer TEXT]` to stream `<StateRunDir>/worker-stream.jsonl`, surface pending `lotan ask` prompts, and send steering via atomic `steer-*.json` IPC. Combining `--run` with conductor-only flags (such as `--max-priority`) SHALL exit `2`. Invoking `lotan attach` without `--run` SHALL preserve existing conductor attachment behavior unchanged.

#### Scenario: Operator steers a live Agy ACP worker via `lotan attach --run --steer`
- **WHEN** an operator runs `lotan attach --run lotan-abc --steer "Check edge case X"` for an active ACP worker run
- **THEN** `lotan` writes an atomic `0600` `steer-*.json` into `lotan-abc`'s run directory and exits `0`

#### Scenario: Combining `--run` with `--max-priority` exits 2
- **WHEN** an operator runs `lotan attach --run lotan-abc --max-priority 1`
- **THEN** `lotan` exits `2` naming the conflicting flags without writing any registration or steering file
