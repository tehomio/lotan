## ADDED Requirements

### Requirement: Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
Under `[worker] harness = "agy"`, `lotan worker` SHALL drive `agy acp --process-per-session` over stdio JSON-RPC 2.0 (`internal/agyacp`), wire `lotan subagent mcp`, cancel unexpected permissions, stream to stdout and `worker-stream.jsonl`, and write `0600` `worker-acp.json` and `worker-heartbeat.json`. Steering SHALL use `steer-*.json` (no `WriteChars`), stalls and Hub `PaneDigest` SHALL read `worker-heartbeat.json` (no `DumpScreen`), and `main-sync` SHALL use `lotan worker --oneshot`.

#### Scenario: Scheduler briefs and handoffs steer an Agy ACP worker without `WriteChars`
- **WHEN** an active Build or Research run executes under `[worker] harness = "agy"` and the scheduler sends a reload brief, sync notice, review-loop feedback, or forced-handoff request
- **THEN** the scheduler writes an atomic `0600` `<StateRunDir>/steer-*.json` file without calling `Mux.WriteChars`, `lotan worker` claims and delivers it via `acpClient.Steer`, and the event is recorded in `<StateRunDir>/worker-stream.jsonl`

#### Scenario: Stall confirmation and Hub `PaneDigest` use structured heartbeat instead of `DumpScreen`
- **WHEN** an active Agy ACP worker streams tool calls or encounters a rate limit
- **THEN** `lotan worker` updates `<StateRunDir>/worker-heartbeat.json`, scheduler stall checks and Hub `PaneDigest` read `worker-heartbeat.json` without invoking `Mux.DumpScreen`, and an advancing `event_seq` clears stall suspicion even on `headless` multiplexers

#### Scenario: `main-sync` runs via `lotan worker --oneshot` under `[worker] harness = "agy"`
- **WHEN** Phase 13 spawns a `main-sync` pane for a repository configured with `[worker] harness = "agy"`
- **THEN** the pane launches `lotan worker --oneshot -- agy acp --process-per-session ...` and streams its merge session without requiring a bead run directory

### Requirement: First-class Agy OS sandbox confinement on bwrap and Seatbelt
Under `[worker.sandbox]` with an `"agy"` worker, `bwrap` and `sandbox-exec` SHALL deny host `~/.gemini` by default, mount an isolated RW `app-data-dir` under `<StateRunDir>`, stage only allowlisted credentials, runtime files, and `plugins/lotan` read-only without copying secrets, expose `~/.pi/agent/auth.json` RO only when `"pi"` is in `[antigravity] claude_review_order`, and preserve `isolated` and `proxy-only` networking. Non-`agy` harnesses SHALL mask all of `~/.gemini`.

#### Scenario: Sandboxed Agy worker accesses staged credentials and isolated state while host `~/.gemini` secrets stay hidden
- **WHEN** a worker with `[worker] harness = "agy"` runs under `bwrap` or `sandbox-exec`
- **THEN** host `~/.gemini/antigravity-cli/{conversations,mcp_oauth_tokens.json,daemon}` and `~/.gemini/config/mcp_config.json` are unreadable, staged `antigravity-oauth-token-unified` and `plugins/lotan` are readable and reject writes (`EROFS`/`EPERM`), per-run `app-data-dir` writes succeed inside `<StateRunDir>`, and zero OAuth token bytes are copied into `StateRunDir`

#### Scenario: Non-Agy harness keeps `~/.gemini` completely masked
- **WHEN** a worker with `[worker] harness = "pi"` or `"claude"` runs under `bwrap` or `sandbox-exec`
- **THEN** every path under `~/.gemini` remains unreadable and unwritable

### Requirement: Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
Tick phase 8.6 (`checkWorkerHealth`, `internal/watchdog`) SHALL monitor live runs across all harnesses for crashed wrappers (PID probes `ESRCH` past `dead_worker_grace_seconds` with no reported exit) and unresponsive ACP workers (current-spawn heartbeat stale past `stall.grace_seconds` while not rate-limited). Eligible runs SHALL journal `run.respawned` (`by = "watchdog"`) and close the pane up to 2 times per episode; others SHALL journal `run.exhausted` (`reason = "worker-watchdog"`).

#### Scenario: Watchdog replaces a silently crashed wrapper of any harness
- **WHEN** an active run (including a `pi` worker) recorded `worker.started` with a wrapper PID that later probes `ESRCH` without journaling `worker.finished` or `worker.failed` and has been quiet for at least `guardrails.dead_worker_grace_seconds`
- **THEN** tick phase 8.6 journals `run.respawned` with `by = "watchdog"` and `state = "crashed"` and closes the worker pane so the next tick revives the run with a fresh `SpawnToken`

#### Scenario: Watchdog replaces an unresponsive ACP worker while sparing rate-limited and active workers
- **WHEN** an active ACP worker's `worker-heartbeat.json` for the current `SpawnToken` has `rate_limited = false` and has not advanced for at least `stall.grace_seconds` with no newer journal or off-screen pane activity
- **THEN** tick phase 8.6 journals `run.respawned` with `by = "watchdog"` and `state = "unresponsive"` and closes the pane
- **AND** a worker with a fresh heartbeat, `rate_limited = true`, a heartbeat stamped with another spawn token, a recent journal event, or recent off-screen pane activity is left running

#### Scenario: Watchdog parks runs after exhausting replacements, at merge/deploy steps, or when pane close stalls
- **WHEN** a crashed or unresponsive run has already reached `DefaultMaxReplacements` (2) watchdog replacements in the current episode, or is at a merge or deploy step, or its watchdog-ended pane remains open past `workerReplacementGrace` (5 minutes)
- **THEN** tick phase 8.6 journals `run.exhausted` with `reason = "worker-watchdog"` without replacing the pane so park routes the run to a human

#### Scenario: Watchdog respects disabled thresholds and concurrent reported exits
- **WHEN** `stall.enabled` is false and `guardrails.dead_worker_grace_seconds` is 0, or the worker journals `worker.failed` or `worker.finished` before the watchdog acts
- **THEN** tick phase 8.6 performs no replacement and leaves reported exits to phase 9

### Requirement: Bounded ACP worker retry policy with fail-closed error classification
`worker.ClassifyError` SHALL classify failures as `transient` (`rate_limit`, `overloaded`, `timeout`, `connection`, `startup_eof`) or fail-closed `fatal` (`canceled`, `sandbox_refusal`, `invalid_argv`, `auth`, `config`, `unknown`, mid-run ACP stream close). `Retry` and `RunACPWithRetry` SHALL retry transient errors with capped exponential backoff and equal jitter (default 4 attempts), fail fast on fatal errors with a single-line redacted `*RetryError`, and abort immediately on cancel or signals.

#### Scenario: Transient ACP startup and turn failures retry with capped exponential backoff and recover
- **WHEN** `Retry` or `RunACPWithRetry` encounters transient failures (`rate_limit`, `overloaded`, `timeout`, `connection`, or `startup_eof` before session progress) and a subsequent attempt within `MaxAttempts` succeeds
- **THEN** each retry waits a capped exponential backoff delay with equal jitter in `[d/2, d]` and returns exit code `0` and `nil` error on recovery

#### Scenario: Fatal errors and mid-run stream closes fail fast with a single-line redacted diagnostic
- **WHEN** `ClassifyError`, `Retry`, or `RunACPWithRetry` encounters a fatal error (`auth`, `config`, `invalid_argv`, `sandbox_refusal`, `canceled`, an unrecognized error, or a mid-run ACP event stream close after `event_seq > 0`)
- **THEN** execution fails immediately on attempt 1 without backoff sleep and returns a `*RetryError` whose `Error()` is a single-line, secret-redacted diagnostic naming the class, category, and attempt count

#### Scenario: Exhausting transient attempts or receiving cancellation/termination signal stops cleanly
- **WHEN** transient failures persist through `MaxAttempts`, or `ctx` is canceled, or a termination signal arrives on `opts.Signals` during backoff
- **THEN** exhaustion returns a `*RetryError` reporting `transient/<category>` and `MaxAttempts/MaxAttempts`, context cancellation aborts without further attempts, and a termination signal returns `-int(sig)` immediately

## MODIFIED Requirements

### Requirement: Multi-harness worker execution
The scheduler SHALL support pluggable `HarnessAdapter` implementations for `pi`, `claude`, `codex`, `agy`, and `generic` across `[worker] harnesses`, dynamically selecting each pane's compatible harness and `[worker.profiles.<name>]` command by provider headroom. On `"agy"` panes, Build, Research, and Acceptance SHALL resolve `(model, effort)` from 4-layer `agy-tiers.toml`, enforce `OrchestratorFloorForAgy`, and pass `--add-dir <RenderedRoot>` for consumer repos.

#### Scenario: Claude Code worker command passes validation and receives Bedrock env
- **WHEN** `[worker] harness = "claude"` with `command = ["claude", "--model", "{model}", "-p", "{grants}"]` and a Bedrock provider binding in `~/.lotan/overlay/tiers.toml`
- **THEN** the scheduler validates the command, injects `CLAUDE_CODE_USE_BEDROCK=1` and `AWS_REGION`, and spawns the worker

#### Scenario: Multi-harness fleet dynamically launches `agy` for `agy-gemini` and `pi` for `anthropic`
- **WHEN** `[worker] harnesses = ["agy", "pi"]` and `[usage] auth_keys = ["agy-gemini", "anthropic"]`
- **THEN** panes routed to `agy-gemini` launch `lotan worker --harness agy` using `[worker.profiles.agy]`, 4-layer `agy-tiers.toml` (`OrchestratorFloorForAgy`), `--process-per-session`, and `LOTAN_AGY_FAMILY=gemini`
- **AND** panes routed to `anthropic` (e.g., when `agy-gemini` is halted or has less headroom) launch `lotan worker --harness pi` using `[worker.profiles.pi]`

### Requirement: Conductor-side local multiplexer screen hashing for `PaneDigest`
A `lotan loop` conductor answering `Request.pane_digest` SHALL, for each active non-lost run with a non-empty `pane_id`, first hash `state_digest` from `<StateRunDir>/worker-heartbeat.json` (when readable, matching `SpawnToken`, and non-empty) without calling `DumpScreen`. Otherwise, it SHALL fall back to `DumpScreen` on `herdr-core`, `tmux`, or `zellij`, discarding raw text immediately, and return an empty `sha256` only when neither source is available.

#### Scenario: Conductor hashes ACP heartbeat `state_digest` first without calling `DumpScreen`
- **WHEN** a conductor receives `Request.pane_digest` for an active run whose `worker-heartbeat.json` matches its `SpawnToken` and has a non-empty `state_digest` (including on a `headless` multiplexer)
- **THEN** it returns `sha256` equal to the lowercase hex SHA-256 of `state_digest`, does not invoke `DumpScreen`, and returns only `run_id`, `pane_id`, `sha256`, and `pending_question`

#### Scenario: Conductor hashes local multiplexer pane screen without exporting raw bytes
- **WHEN** a conductor receives `Request.pane_digest` for an active run without a matching non-empty `state_digest`
- **THEN** it reads the pane via `DumpScreen` on `herdr-core`, `tmux`, or `zellij` (discarding raw text after hashing), returns only `run_id`, `pane_id`, `sha256`, and `pending_question`, and returns an empty `sha256` only if the pane is lost/gone or the backend is `headless` with no matching ACP heartbeat
