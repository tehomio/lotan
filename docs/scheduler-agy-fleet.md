# Multi-Harness & Antigravity (`agy`) Fleet Operations

This guide covers the architecture, configuration, day-to-day operation, and
troubleshooting of multi-harness and Antigravity (`agy`) worker fleets in
`lotan`. For the system-wide package map, see
[`ARCHITECTURE.md`](../ARCHITECTURE.md). For general scheduler setup, see
[`scheduler.md`](./scheduler.md).

## Current rollout boundary

The following capabilities are implemented on this branch and documented below:

- Multi-harness `[worker] harnesses`, `[worker.profiles.<name>]`, the `agy`
  ACP adapter (`internal/harness/agy.go`), and per-pane `harness.Select` in the
  scheduler (each pane's harness follows its routed provider, see
  [Per-pane harness selection](#per-pane-harness-selection)).
- `lotan worker --harness <name>` and `--oneshot`: an `agy` pane's wrapper
  drives `agy acp` over ACP through the ACP worker loop, wires the
  `lotan-subagent` stdio MCP server (`<lotan> subagent mcp`) and delegation
  `systemPrompt.append` into `session/new`, and `main-sync` on an `agy`-first
  fleet runs through `lotan worker --oneshot`.
- In-pane subagent broker (`internal/subagent`) and `lotan subagent run|mcp`
  (`lotan_run_subagent`), wired into `agy` worker `session/new` `mcpServers`.
- Unified ACP worker execution loop (`internal/worker/acp_runner.go`), run-dir
  steering IPC (`steer-*.json`), heartbeat (`worker-heartbeat.json`), rolling
  stream log (`worker-stream.jsonl`), and error classification with bounded
  retry (`internal/worker/retry.go`).
- Fail-closed per-harness runtime bundle verification (`internal/payload/archive`
  and `lotan verify`).
- Dual-family `agy-gemini` / `agy-claude` quota observation and independent
  fleet throttling (`internal/conductor/agy.go`, `internal/cli/usage_wiring.go`).
- Operator inspection and steering via `lotan attach --run` and ACP-aware
  `lotan brief --run`, plus scheduler steer-file delivery (`internal/scheduler/deliver.go`).
- Worker-health watchdog (`internal/watchdog`, tick phase 8.6) for crashed and
  unresponsive workers.
- Bounded-cardinality `lotan.fleet.*` OTLP metrics and `lotan.fleet.audit/v1`
  structured OTel audit logs (`internal/telemetry/fleet.go`, `internal/audit`).

The following sibling capabilities are **pending** and not wired into
production paths yet:

- The shared `internal/agyacp` client: `lotan worker` drives `agy acp` through a
  thin adapter over the supervisor's `AgyACPDriver` until it is extracted.
- `adapters.OrchestratorFloorForAgy`: the scheduler applies the same floor rule
  to `agy-tiers.toml` bindings with a scheduler-local stand-in until it lands.
- First-class `agy` OS sandbox staging in `internal/sandbox`.
- Heartbeat-backed Hub `PaneDigest` for pane-less `headless` runs (today
  `PaneDigest` reads `worker-heartbeat.json` for live runs that hold a pane and
  returns an empty digest when `run.Lost` or `pane_id` is empty).

---

## Architecture overview for operators

A multi-harness fleet keeps `lotan loop` as the deterministic outer control
plane and `lotan worker` as the per-pane wrapper:

```text
lotan loop (conductor)
  ├─ Usage wiring ──▶ agy usage --json ──▶ agy-gemini (gemini-5h/weekly)
  │                                    └──▶ agy-claude (3p-5h/weekly)
  ├─ Delivery (phase) ──▶ atomic 0600 steer-*.json (when worker-acp.json is live)
  ├─ Watchdog (phase 8.6) ──▶ wrapper PID probe + worker-heartbeat.json
  └─ Multiplexer pane ──▶ lotan worker
                            ├─ ACP runner (agy acp --process-per-session)
                            ├─ Bounded retry (transient vs fatal)
                            └─ Run dir (<StateDir>/runs/<run-id>/):
                                 worker-acp.json
                                 worker-heartbeat.json
                                 worker-stream.jsonl (+ .1 at 4 MiB)
                                 steer-<id>.json -> .acked
```

### Run-directory IPC files

ACP workers render a formatted event stream in their pane instead of an
interactive prompt, so `lotan` communicates through private (`0600`) files in
the run directory (`<StateDir>/runs/<run-id>/`):

| File | Schema | Owner | Purpose |
|---|---|---|---|
| `worker-acp.json` | `lotan.worker.acp/v1` | `lotan worker` | Live marker carrying `pid`, `spawn`, `harness`, `model`, `started_at`; removed on exit. |
| `worker-heartbeat.json` | `lotan.worker.heartbeat/v1` | `lotan worker` | Liveness state (`event_seq`, `last_event_at`, `turn_active`, `last_event_kind`, `context_used_tokens`, `rate_limited`, `rate_limit_detail`, `state_digest`). |
| `worker-stream.jsonl` | NDJSON (`ACPStreamRecord`) | `lotan worker` | Secret-scrubbed rolling event log; rotates once to `worker-stream.jsonl.1` at 4 MiB. |
| `steer-<id>.json` | `lotan.worker.steer/v1` | Scheduler or operator | Atomic `0600` steering message (max 16 KiB; `kind`: `brief`, `refresh`, `review`, `handoff`, or `operator`). Claimed by rename to `.acked` (up to 32 per pass) and removed after delivery. |

When `worker-acp.json` matches the run's current spawn token and names a live
PID, `deliverPaneMessage` (`internal/scheduler/deliver.go`) writes
`steer-<id>.json` instead of typing with `Mux.WriteChars`. A failed steer write
never falls back to keystroke injection.

### Harness adapter contract (`agy`)

The `agy` adapter (`internal/harness/agy.go`) enforces:

- Command argv must begin with `agy` (or a literal absolute path to `agy`) and
  the `acp` subcommand (`agy acp ...`).
- `--server` and `--server=<value>` are refused at config load and launch.
- `--process-per-session` is added automatically when absent.
- In consumer repositories, `--add-dir <renderedRoot>` is appended when the
  rendered root exists.
- `LOTAN_AGY_FAMILY` is exported as `"gemini"` or `"claude"` when the routed
  provider is `agy-gemini` or `agy-claude` (including account slots).

### Per-pane harness selection

Each Build, Research and Acceptance pane is routed to a provider first (the
headroom choice over `[usage] auth_keys`, counting only providers some listed
harness can serve), then `harness.Select` picks the first harness in
`[worker] harnesses` that serves that provider: `agy-gemini` and `agy-claude`
run on `agy`, every other provider on the first non-`agy` harness listed. A
command that uses neither `{model}` nor `{effort}` (so the scheduler chooses no
provider) runs on `harnesses[0]`.

- The pane launches the selected harness's `[worker.profiles.<name>]` command
  (`harnesses[0]` falls back to the top-level `[worker]` commands).
- An `agy` pane resolves `{model}` and `{effort}` from the persona's
  `agy-tiers.toml` binding for the provider's family (`gemini` or `claude`),
  and a Build pane is held to the orchestrator floor over those bindings
  (its orchestrator must not share a model with `workflow-mechanic` or
  `release-mechanic`).
- When `[worker] harnesses` lists more than one harness, the wrapper argv
  carries `worker --harness <selected>` and `run.spawned` / `run.revived`
  record `worker_harness`; a single-harness fleet's argv and journal are
  unchanged.
- No listed harness serving the provider refuses the pane as a configuration
  error naming the provider and the configured harnesses.

`lotan worker --harness agy` runs the agent through the ACP worker loop
instead of exec'ing it on the pane: the wrapper splits `agy acp ...` into the
subprocess argv, the model (`session/set_model`) and the trailing prompt
(`session/prompt`), wires `lotan subagent mcp` (`lotan-subagent`) into
`session/new` `mcpServers` alongside the delegation `systemPrompt.append`,
wraps the subprocess in the sandbox and limits as before, and writes the
run-directory files below. It exits when the turn ends with no steer pending,
and journals `worker.finished` like any agent.

`main-sync` always runs on `harnesses[0]`. On `agy` its pane runs
`lotan worker --oneshot --harness agy -- agy acp ... <merge prompt>`: one ACP
session with no `--run`, no run directory (so no steering or heartbeat), and,
like the bare main-sync agent on other harnesses, no sandbox or limits.

---

## Configuration

`[worker] harnesses`, `[worker.profiles.*]`, `[antigravity] claude_review_order`
and `[antigravity] publish_mixed_cache` are **local-only** (set them in
`~/.lotan/config.toml`, `~/.lotan/overlay/config.toml`, or
`~/.lotan/repos/<hash>/config.toml`, never in the committed
`.agents/lotan.toml`; the committed layer is a default-deny allowlist and
refuses them). `[antigravity] default_family` is the one Antigravity key that
may be committed. Run `lotan config --paths` to see the active config layers
for a repository.

Worker commands expand only the known placeholders (`{bead}`, `{title}`,
`{worktree}`, `{run_dir}`, `{journal}`, `{repo}`, `{grants}`, plus `{model}`
and `{effort}`); an unknown placeholder such as `{prompt}` is rejected at spawn.

### `[worker]` harnesses and profiles

```toml
# Pure agy workstation (local-only config)
[worker]
harnesses = ["agy"]
command = ["agy", "acp", "--model", "{model}", "--effort", "{effort}", "Run the lotan-build skill for {bead}. {grants}"]
research_command = ["agy", "acp", "--model", "{model}", "--effort", "{effort}", "Run the lotan-research skill for {bead}. {grants}"]
```

```toml
# Mixed fleet: agy primary with Pi secondary profile (local-only config)
[worker]
harnesses = ["agy", "pi"]

[worker.profiles.agy]
command = ["agy", "acp", "--model", "{model}", "--effort", "{effort}", "Run the lotan-build skill for {bead}. {grants}"]
research_command = ["agy", "acp", "--model", "{model}", "--effort", "{effort}", "Run the lotan-research skill for {bead}. {grants}"]

[worker.profiles.pi]
command = ["pi", "--model", "{model}", "--thinking", "{effort}", "Run the lotan-build skill for {bead}. {grants}"]
research_command = ["pi", "--model", "{model}", "--thinking", "{effort}", "Run the lotan-research skill for {bead}. {grants}"]
```

| Key | Type | Default | Rules |
|---|---|---|---|
| `[worker] harnesses` | `[]string` | `["pi"]` | Local-only, non-empty, unique, drawn from `pi`, `claude`, `codex`, `agy`, `generic`. Scalar `[worker] harness` is kept as a 1-element alias (`harness == harnesses[0]`). |
| `[worker.profiles.<name>]` | table | none | Local-only. Keys: `command`, `research_command`, `acceptance_command`. Required for every harness after `harnesses[0]`; `<name>` must be in `harnesses`. |

### `[antigravity]`

| Key | Type | Default | Rules |
|---|---|---|---|
| `[antigravity] publish_mixed_cache` | `bool` | `true` | Local-only. Publishes polled Antigravity quota into the `antigravity` section of `~/.lotan/usage.json`. Also published automatically whenever `"agy"` is in `[worker] harnesses`. |
| `[antigravity] default_family` | `string` | `""` | Optional `"gemini"` or `"claude"` default family for `agy` tier resolution. May be set in the committed `.agents/lotan.toml` as well as local config. |
| `[antigravity] claude_review_order` | `[]string` | `["agy", "pi"]` | Local-only, non-empty, unique subset of `{"agy", "pi"}`. Refused in committed `.agents/lotan.toml`. |

### `[usage]` and dual-family quota keys

When `[usage] auth_keys` is unset:

- `harnesses = ["agy"]` defaults to `["agy-gemini", "agy-claude"]`.
- Mixed `harnesses = ["agy", "pi"]` defaults to `["agy-gemini", "anthropic"]`.
- Any non-`agy` primary harness keeps the existing default (`["anthropic"]`).

Config load fails closed (exit `2`) if:

- Any `[usage] auth_keys` provider has no compatible harness in
  `[worker] harnesses` (`agy-gemini` and `agy-claude` require `agy`; all other
  providers require a non-`agy` harness).
- An `agy` provider's family (`gemini` or `claude`) is missing from the layered
  `agy-tiers.toml`.
- `[usage.api_budget]` sets any positive USD or token cap while `"agy"` is in
  `[worker] harnesses` (`agy` runs under the Antigravity subscription and
  cannot be metered against a hard API spend cap).

See [The agy-gemini and agy-claude providers](./scheduler-usage-throttle.md#the-agy-gemini-and-agy-claude-providers)
for full quota-throttling rules.

### Watchdog thresholds

The worker-health watchdog (`internal/watchdog`, phase 8.6) reuses existing
scheduler knobs:

| Key | Default | Watchdog effect |
|---|---|---|
| `[stall] enabled` | `true` | `false` disables the unresponsive-heartbeat check. |
| `[stall] grace_seconds` | `900` | Maximum time an ACP worker's `worker-heartbeat.json` (plus any off-screen git/session activity) may stand still before replacement. `0` disables the check. |
| `[guardrails] dead_worker_grace_seconds` | `120` | Minimum quiet time after a vanished wrapper PID (`ESRCH` with no `worker.finished`/`worker.failed`) before replacement. `0` disables the check. |

Replacement limits are fixed in code: at most `2` replacements per episode
(`watchdog.DefaultMaxReplacements`), and a `5m` grace window
(`workerReplacementGrace`) for a pane ended by the watchdog to disappear.

### Telemetry and fleet audit sinks

Fleet metrics and audit logs use the standard `[telemetry]` OTLP pipeline (see
[`scheduler-package-notes.md#telemetry`](./scheduler-package-notes.md#telemetry)).
Without an OTLP endpoint configured, telemetry touches no network and never
affects scheduler behavior or exit codes.

**Fleet metrics** (`internal/telemetry/fleet.go`, all attributes normalized to
closed sets with zero run, bead, or session IDs):

| Metric | Kind | Unit | Purpose |
|---|---|---|---|
| `lotan.fleet.operations` | Counter | `{operation}` | Fleet lifecycle operations (`spawn`, `reap`, `revive`, `release`, handoffs, etc.) |
| `lotan.fleet.harness.selections` | Counter | `{selection}` | Harness selection outcomes (`selected`, `failed`). Emitted by `harness.Select` on every pane spawn, revive and main-sync launch |
| `lotan.fleet.harness.failovers` | Counter | `{failover}` | Transitions from `harnesses[0]` to a secondary harness: `harness.Select` choosing a later harness for the pane's provider, and the agy-fallback path (a Build pane routed to `google-ai-ultra` with a run ID records `agy` → the effective harness, `reason=agy_fallback`, plus a `harness.failover` audit event) |
| `lotan.fleet.scale.target` | Gauge | `{slot}` | Per-provider slot target |
| `lotan.fleet.scale.decisions` | Counter | `{decision}` | Throttle and scaling decisions (`allow`, `throttle`, `halt`, etc.) |
| `lotan.fleet.worker.retries` | Counter | `{retry}` | Error classification and retry decisions |
| `lotan.fleet.worker.retry.backoff_seconds` | Histogram | `s` | Retry backoff duration |
| `lotan.fleet.acp.events` | Counter | `{event}` | ACP worker lifecycle events |
| `lotan.fleet.acp.duration` | Histogram | `s` | ACP worker session duration |

**Fleet audit logs** (`internal/audit`): emits secret-redacted,
control-character-stripped, length-bounded `lotan.fleet.audit/v1` records
(`lotan.audit.schema`, `lotan.audit.category`, `lotan.audit.action`,
`lotan.audit.actor`) to the process OpenTelemetry logger across categories
`fleet`, `harness`, `throttle`, `worker`, and `acp`. The package also ships a
`0600` rolling NDJSON `FileSink` (4 MiB rotation to `<path>.1`), which is a
library sink not yet wired by the scheduler.

---

## Operator guidelines

### Inspecting and steering ACP workers

Use `lotan attach --run <run-id>` to inspect a worker's stream log and pending
`lotan ask` questions without opening its multiplexer pane:

```sh
# Print existing worker-stream.jsonl and any pending questions, then exit
lotan attach --run <run-id>

# Follow live stream and steer interactively
lotan attach --run <run-id> --follow

# Send a one-shot steering message (atomic 0600 steer-<id>.json, kind=operator)
lotan attach --run <run-id> --steer "Re-run go test after fixing the import"

# Machine-readable NDJSON output
lotan --json attach --run <run-id> --follow
```

Inside `--follow` on a terminal:

- Plain text or `/steer <text>` writes a `kind: "operator"` `steer-<id>.json`.
- `/answer [<question-id>] <text>` answers a pending `lotan ask` question in
  the run journal (omitting `<question-id>` works when exactly one question is
  pending).
- `/quit` or `/q` exits cleanly.

`lotan brief --run <run-id> <text>` is also ACP-aware: when `worker-acp.json`
names a live ACP worker for the run's spawn token, it writes `steer-<id>.json`
directly without touching the multiplexer; otherwise it falls back to
`Mux.WriteChars`.

Do not combine `--run` with conductor-only `attach` flags (`--max-priority`,
`--interval`, `--max-ticks`, `--no-revive`, `--verbose`, `--no-reload`); `lotan`
refuses that combination with exit `2`. Bare `lotan attach` (without `--run`)
keeps its existing conductor-attach behavior.

### Verifying harness bundles

Run `lotan verify` after installing or upgrading `lotan`. Both `internal/payload/gen`
and `lotan verify` enforce fail-closed per-harness runtime bundle completeness:

- `pi`: `.lotan/harness/pi/extensions/lotan/index.js` (present, non-empty)
- `agy`: `.lotan/harness/gemini/plugins/lotan/{plugin.json,hooks.json,index.cjs}`
  (all present, non-empty)

### Scaling, dual-family quotas, and failover

- **Independent families:** `agy-gemini` (`gemini-5h`, `gemini-weekly`) and
  `agy-claude` (`3p-5h`, `3p-weekly`) receive separate weighted shares, soft
  caps, halts, and 95% forced handoffs. If `3p-5h` hits 96% while `gemini-*` is
  healthy, only `agy-claude` halts and hands off; `agy-gemini` absorbs spare
  share and continues admitting.
- **Hub capability advertisement:** In hub worker mode, registration advertises
  every harness listed in `[worker] harnesses` as a worker capability.
- **Instant rollback to Pi:** Because `[worker] harnesses` is local-only,
  setting `[worker] harness = "pi"` (and removing `harnesses`) in local config
  reverts worker orchestration to Pi on the next loop restart without touching
  the repository.
- **Manual fallback latch (Pi `google-ai-ultra`):** `lotan fallback status|on|off|clear`
  continues to manage the `~/.lotan/agy-fallback.json` latch for Pi fleets; see
  [`scheduler-usage-throttle.md#the-agy-fallback`](./scheduler-usage-throttle.md#the-agy-fallback).

---

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Config load exits `2`: `usage.api_budget sets a spend cap, but worker.harnesses lists "agy"` | `[usage.api_budget]` has a positive USD or token cap alongside `agy` in `[worker] harnesses`. | Remove the `[usage.api_budget]` caps (use subscription mode) or remove `"agy"` from `[worker] harnesses`. |
| Config load exits `2`: `lists provider "...", which no harness in worker.harnesses ... can serve` | `agy-gemini`/`agy-claude` listed without `"agy"`, or `anthropic`/`google-ai-ultra`/`openai-codex` listed with only `["agy"]`. | Align `[usage] auth_keys` with `[worker] harnesses`, or unset `auth_keys` to use the harness-aware defaults. |
| Config load exits `2`: `must run the acp subcommand` or `must not pass --server` | An `agy` command in `[worker]` or `[worker.profiles.agy]` omits `acp` or passes `--server`. | Use `["agy", "acp", ...]` without `--server` (`--process-per-session` is added automatically). |
| Config load exits `2` on `worker.harnesses`, `worker.profiles.*`, or `antigravity.claude_review_order` | Key was placed in committed `.agents/lotan.toml`, or a secondary harness lacks `[worker.profiles.<name>]`. | Move the key to local config (`~/.lotan/config.toml` or `~/.lotan/repos/<hash>/config.toml`) and define `[worker.profiles.<name>]` for every harness after `harnesses[0]`. |
| `lotan verify` fails with `incomplete pi runtime bundle` or `incomplete agy runtime bundle` | Required generated bundle file (`index.js`, `index.cjs`, `plugin.json`, or `hooks.json`) is missing or empty. | `lotan verify` checks the payload embedded in the `lotan` binary itself, so on-disk asset refreshes do not repair it. Consumer: reinstall or upgrade the `lotan` binary to a release with a complete embedded payload. `tehomio/lotan` source checkout: run `mise run go:generate` to rebuild the harness bundles and `payload.tar.gz`, then rebuild the binary. (`lotan update --assets-only` only fixes drift in rendered on-disk assets, not this check.) |
| One `agy` family halts or triggers 95% forced handoff while the other runs normally | Dual-family throttling tracks `gemini-*` and `3p-*` independently; one family hit its threshold or a window became stale/absent (fail-closed). | Check `agy usage --json` and `~/.lotan/usage.json` (`antigravity` section). If `agy` is logged out or returning partial buckets, re-authenticate `agy`; the held family resumes once both of its windows report fresh headroom. |
| Worker repeatedly replaced by watchdog (`run.respawned`, `by: watchdog`) or parked with `run.exhausted` (`reason: worker-watchdog`) | Wrapper PID died without reporting exit (SIGKILL/OOM past `dead_worker_grace_seconds`), or ACP `worker-heartbeat.json` stopped advancing past `stall.grace_seconds` with no off-screen activity. Runs at merge/deploy steps park immediately; other runs park after 2 replacements or if a killed pane stays open for 5 minutes. | Inspect `<StateDir>/runs/<run-id>/worker-stream.jsonl` via `lotan attach --run <run-id>`, check host memory/OOM logs and `dmesg`, verify `agy` health, then clear/resume the run once the root cause is resolved. Note: a worker with `rate_limited: true` in `worker-heartbeat.json` is not treated as unresponsive. |
| ACP worker exits immediately without retrying, or exhausts retries | `internal/worker/retry.go` retries only `transient` classes (`rate_limit`, `overloaded`, `timeout`, `connection`, `startup_eof`) up to 4 attempts (1 s base, 30 s max, equal jitter). `fatal` classes (`auth`, `config`, `invalid_argv`, `sandbox_refusal`, `canceled`, `unknown`) and mid-run stream closes after progress fail fast. | Read the single-line error diagnostic in `worker-stream.jsonl` or the run journal. For `auth`, re-authenticate `agy`; for `invalid_argv`/`config`, check `[worker]` commands; for `sandbox_refusal`, run `lotan doctor`; for `rate_limit`/`overloaded`, check provider quota and reset times. |
| `lotan attach --run` exits `2` with `cannot be combined with conductor-only flags` | `--run` was combined with `--max-priority`, `--interval`, `--max-ticks`, `--no-revive`, `--verbose`, or `--no-reload`. | Drop the conductor-only flags when using `--run`, or omit `--run` to attach to the conductor. |
| `lotan attach --run <id> --steer ...` warns `no live ACP worker; steer will apply on next ACP spawn` or fails with size error | Either `worker-acp.json` is absent/stale (worker exited or is non-ACP), or the JSON steer payload exceeds 16 KiB (`SteerMaxBytes`). | Check `lotan status` to confirm the run is live and running an ACP worker; shorten steering messages to stay under 16 KiB. Leftover steer files are removed when the worker exits. |
| Cannot find a local fleet audit log file on disk | `internal/audit` emits `lotan.fleet.audit/v1` records to the OpenTelemetry log pipeline (`[telemetry]`). `FileSink` is not wired by the scheduler yet. | Query your configured OTLP log backend for `lotan.audit.schema = "lotan.fleet.audit/v1"`, or inspect per-run journals under `<StateDir>/runs/<run-id>/journal.jsonl` for local run history. |
