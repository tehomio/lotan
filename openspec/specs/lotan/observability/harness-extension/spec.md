# lotan/observability/harness-extension Specification

## Purpose
Lotan harness telemetry extension: chat, tool, and subagent spans, stuck-tool watchdog, adapter installation, bundle gRPC export, resource attributes, and disabled-mode logging.

## Requirements
### Requirement: Chat spans (R3)

The harness adapter SHALL emit a live span `chat {gen_ai.request.model}` per model call with `gen_ai.operation.name=chat`, `gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.usage.input_tokens` (non-cached), `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_creation.input_tokens`, and `lotan.usage.reasoning_tokens` and `lotan.request.effort` when reported or exposed.

#### Scenario: A model call becomes a chat span with token usage

- **WHEN** an agent completes a model call that reports input, output, cache-read and cache-write tokens
- **THEN** a `chat {gen_ai.request.model}` span is exported carrying the four token attributes, with `gen_ai.usage.input_tokens` counting only non-cached prompt tokens

### Requirement: Tool execution spans are redacted (R3)

The harness adapter SHALL emit a live span `execute_tool {gen_ai.tool.name}` per tool execution with `gen_ai.operation.name=execute_tool`, `gen_ai.tool.name`, `gen_ai.tool.call.id`, `lotan.tool.outcome` ∈ {`ok`, `error`, `interrupted`, `incomplete`} (`interrupted` when the harness reports the call was aborted), or `incomplete` with `lotan.span.incomplete=true` for a call still in flight at shutdown, `lotan.tool.long_running=true` when it crossed the stuck threshold (R3 Stuck tool watchdog), and `lotan.tool.arguments_bytes`, and SHALL NOT record tool arguments, results or file contents.

#### Scenario: A secret-bearing tool call leaks nothing

- **WHEN** an agent runs a shell tool call whose command contains a secret
- **THEN** the exported `execute_tool` span carries only the tool name, call id, outcome, argument byte size and position attributes
- **AND** the secret appears in no exported span, log or metric

### Requirement: Invoke-agent spans (R3)

Each subagent process SHALL emit `invoke_agent {gen_ai.agent.name}` parented to the spawning `execute_tool` span, with `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.provider.name`, `lotan.request.effort`, own `gen_ai.usage.*` (sum of its chat spans), `lotan.usage.total_input_tokens` and `lotan.usage.total_output_tokens` (including descendants), `lotan.agent.depth`, `lotan.agent.tool_calls` and `lotan.agent.subagent_calls`.

#### Scenario: Parallel subagents parent to their spawning tool span

- **WHEN** one `execute_tool` span spawns two subagent processes in parallel
- **THEN** both `invoke_agent` spans have that `execute_tool` span as parent and the worker's trace id

#### Scenario: The two-level roll-up equals the sum of the leaves

- **WHEN** a root agent has two children that each have one child
- **THEN** the root's `lotan.usage.total_input_tokens` and `lotan.usage.total_output_tokens` equal the sum of every agent's own tokens in that tree

### Requirement: Degraded in-process subagents (R3)

A foreground subagent that runs inside its parent's process and emits no spans of its own SHALL be represented by one `invoke_agent` span emitted by the parent from the usage the spawner reports, with `lotan.agent.degraded=true` and no `chat` or `execute_tool` children.

#### Scenario: An in-process child yields one degraded span

- **WHEN** a subagent runs in-process and no usage line arrives from a child process
- **THEN** the parent emits exactly one `invoke_agent` span for it with `lotan.agent.degraded=true` and no children

### Requirement: Harness spans and metrics carry workflow position (R3)

All harness spans SHALL carry `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round` and (when non-empty) `lotan.step.arm`, and all agent metrics SHALL carry `lotan.workflow`, `lotan.workflow.step` and `lotan.step.round`. A subagent SHALL take its position from its binding; the top-level agent SHALL take the current step (R2, including end reports) of the position reports in `$LOTAN_JOURNAL` in a scheduler pane, or in `$LOTAN_TELEMETRY_POSITION_FILE` in a manual session (R12), at span start, counting rounds per (phase, arm). The attributes SHALL be absent when no current step exists.

#### Scenario: Position follows the journal tail

- **WHEN** the journal's latest matching `worker.phase` is the second `build.verify` entry and a chat span starts
- **THEN** the span carries `lotan.workflow=build`, `lotan.workflow.step=verify` and `lotan.step.round=2`

#### Scenario: A subagent keeps the position it was spawned in

- **WHEN** a subagent spawned during `build.verify` round 2 makes a model call after the journal has moved to another phase
- **THEN** its spans carry `lotan.workflow=build`, `lotan.workflow.step=verify` and `lotan.step.round=2`
- **AND** its metrics carry the same `lotan.workflow`, `lotan.workflow.step` and `lotan.step.round`

#### Scenario: No position outside a step

- **WHEN** the journal holds no grammar-matching `worker.phase`
- **THEN** harness spans and metrics carry no `lotan.workflow`, `lotan.workflow.step` or `lotan.step.round`

### Requirement: Harness identity (R3)

The harness adapter SHALL put `lotan.harness.name` (a constant of that adapter) and `lotan.harness.version` (read from the running harness, absent when unavailable) on every span it emits and on every agent metric point, and SHALL write them to the usage summary as `harness_name` and `harness_version`.

#### Scenario: Every agent signal names its harness

- **WHEN** an agent makes a model call and a tool call and then shuts down
- **THEN** its `chat` and `execute_tool` spans and every agent metric point carry `lotan.harness.name` and `lotan.harness.version`

### Requirement: Stuck tool watchdog (R3)

The harness adapter SHALL watch every in-flight tool call. When one has run longer than `LOTAN_TELEMETRY_TOOL_STUCK_SECONDS` (default 600), and again at every further multiple of it, the adapter SHALL emit a WARN log record `tool.long_running` carrying `gen_ai.tool.name`, `gen_ai.tool.call.id`, `lotan.tool.elapsed_seconds`, the position attributes, `lotan.bead.id`, `lotan.epic.id` and `lotan.epic.root` when known, and the trace context of that call's `execute_tool` span. It SHALL expose `lotan.agent.tool.in_flight_seconds` (gauge, s): the longest elapsed time among in-flight calls, by `gen_ai.agent.name` and `gen_ai.tool.name`, with no series when nothing is in flight.

#### Scenario: A hung tool call is visible before anyone stops it

- **WHEN** a shell tool call waits for 25 minutes and an operator then interrupts it
- **THEN** WARN `tool.long_running` records are emitted at 10 and 20 minutes with the run's bead, epics and the call's trace context
- **AND** `lotan.agent.tool.in_flight_seconds` reports the elapsed time until the interruption, and the `execute_tool` span ends with `lotan.tool.outcome=interrupted` and `lotan.tool.long_running=true`

### Requirement: Harness adapter installation (R3)

The harness adapter SHALL be one prebuilt JavaScript file carrying its runtime dependencies, installed by `lotan init` into the harness's user-level extension directory, so that the harness loads it for every session whatever its working directory. Running it SHALL need no package installation on the machine and no file inside a repository checkout, and a repository SHALL NOT also carry the adapter as a project extension.

#### Scenario: A fresh worktree's session emits chat spans

- **WHEN** a scheduler pane starts a harness session in a newly created worktree with no installed packages, on a machine where `lotan init` installed the adapter and wrote the user telemetry configuration file
- **THEN** the session's model calls are exported as `chat` spans and its agent metrics are recorded

### Requirement: Harness extension honours the disabled marker

The harness telemetry extension SHALL read the user telemetry configuration file as the R13 file format, refusal and precedence requirements of this capability define it and, when the accepted file carries LOTAN_TELEMETRY_DISABLED, SHALL stay registered, export nothing and open no network connection, whatever OTEL_* variables the environment holds. LOTAN_TELEMETRY_* keys SHALL be honoured from the file only.

#### Scenario: marker beats an environment endpoint

- **WHEN** the user file holds LOTAN_TELEMETRY_DISABLED=true and the environment sets OTEL_EXPORTER_OTLP_ENDPOINT
- **THEN** the extension loads, exports no signal and contacts no endpoint

#### Scenario: today's file unchanged

- **WHEN** the user file holds only today's three OTEL_EXPORTER_OTLP_* keys
- **THEN** the extension exports exactly as before this change

### Requirement: Harness extension selects exporters like the Go processes

The harness extension SHALL select exporters as the requirements `Export protocol (R13)`, `Per-signal routing (R13)` and `Cleartext endpoints are loopback only (R13)` define for the Go processes, and SHALL pass every case in user-config-vectors.json.

#### Scenario: one signal off

- **WHEN** LOTAN_TELEMETRY_SIGNALS_OFF=metrics
- **THEN** traces and logs export and metrics do not

### Requirement: Harness extension exports over gRPC from its bundle

The extension's gRPC export SHALL use @opentelemetry/exporter-trace-otlp-grpc, exporter-metrics-otlp-grpc and exporter-logs-otlp-grpc at 0.223.0, inlined in the single-file bundle, so it needs no package installation.

#### Scenario: grpc to a loopback collector

- **WHEN** the user file selects grpc and an http://127.0.0.1 endpoint
- **THEN** the extension exports over plaintext gRPC with the file's headers as metadata

### Requirement: Harness extension applies configured resource attributes

The harness extension SHALL apply LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES and LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD from the user file as the requirement `Configured resource attributes (R13)` defines, on traces, metrics and logs alike, whether exported or written to the local log.

#### Scenario: add never overrides

- **WHEN** LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD names a key the extension's base resource already sets
- **THEN** the base value is kept

#### Scenario: neither key

- **WHEN** the file carries neither key
- **THEN** the resource is byte-identical to today's

### Requirement: Harness extension writes the local log while disabled

While the accepted user file carries LOTAN_TELEMETRY_DISABLED and the cap is not 0, the harness extension SHALL write every signal to the local log as the requirements `Local telemetry log while disabled (R13)` and `Local telemetry log rotation and cap (R13)` define (traces.jsonl, metrics.jsonl, logs.jsonl in the user state directory, OTLP JSON lines, size rotation, cap from LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES) with today's redaction, and SHALL never write it while telemetry is enabled.

#### Scenario: cap zero

- **WHEN** LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=0 with the marker
- **THEN** the extension writes no file

#### Scenario: log failure

- **WHEN** the state directory is a symlink
- **THEN** nothing is written and one stderr line without content is printed
