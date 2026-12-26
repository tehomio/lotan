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
