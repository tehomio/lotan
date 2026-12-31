# lotan/observability/metrics-and-logs Specification

## Purpose
Token semantics, agent/scheduler/host/subscription/disk/DevOps metrics, worker usage summaries, correlated journal logs, telemetry redaction, and journal data allowlisting.

## Requirements
### Requirement: Token semantics (R4)

The `input` token count SHALL be non-cached prompt tokens, normalized across providers, so that total prompt tokens = `input` + `cache_read` + `cache_write`. `gen_ai.client.token.usage` SHALL label each point with `gen_ai.token.type` ∈ {`input`, `output`, `cache_read`, `cache_write`, `reasoning`}.

#### Scenario: Providers that report cache differently normalize identically

- **WHEN** one provider reports cached tokens inside its input count and another reports them separately, for the same underlying usage
- **THEN** both produce identical `gen_ai.client.token.usage` points per `gen_ai.token.type`

### Requirement: Agent model metrics (R5)

Every agent process SHALL emit `gen_ai.client.token.usage` (histogram, `{token}`) by `gen_ai.token.type`, `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.provider.name`, and `gen_ai.client.operation.duration` (s) by `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.provider.name`; both also by `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round`, `lotan.harness.name`, `lotan.harness.version`, `lotan.version` and (when known) `lotan.drain.epic`, `lotan.epic.id`, `lotan.epic.root` and `lotan.request.effort`. `lotan.request.effort` on these two metrics SHALL carry the same value as the chat span's `lotan.request.effort` (the message thinking level, else the context thinking level) and SHALL be omitted, never defaulted, when neither is known; no other metric SHALL carry `lotan.request.effort`. No agent metric SHALL carry `lotan.domain`.

#### Scenario: Token usage is broken down by model, persona and position

- **WHEN** a persona makes model calls during step `build.implement`
- **THEN** `gen_ai.client.token.usage` points carry the token type, agent name, request model, provider, `lotan.workflow=build` and `lotan.workflow.step=implement`

#### Scenario: Model metrics carry the request effort

- **WHEN** a persona running at thinking level `high` makes a model call
- **THEN** that call's `gen_ai.client.token.usage` and `gen_ai.client.operation.duration` points carry `lotan.request.effort=high`, and no `lotan.agent.*` point carries `lotan.request.effort`

#### Scenario: Unknown effort is omitted, not defaulted

- **WHEN** a model call's message and context expose no thinking level
- **THEN** its `gen_ai.client.token.usage` and `gen_ai.client.operation.duration` points carry no `lotan.request.effort` attribute

### Requirement: Agent tool and subagent metrics (R5)

Every agent process SHALL emit `lotan.agent.tool.calls` (counter) by `gen_ai.agent.name`, `gen_ai.tool.name`, `outcome`; `lotan.agent.tool.duration` (s) by `gen_ai.agent.name`, `gen_ai.tool.name`; `lotan.agent.subagent.calls` by `gen_ai.agent.name`, `lotan.agent.child`, `lotan.agent.depth`, `outcome`; and `lotan.agent.invocations` by `gen_ai.agent.name`, `lotan.agent.depth`, `outcome`; all also by `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round`, `lotan.harness.name`, `lotan.harness.version`, `lotan.version` and (when known) `lotan.drain.epic`, `lotan.epic.id` and `lotan.epic.root`. `outcome` on `lotan.agent.tool.calls` includes `interrupted` and `incomplete`.

#### Scenario: All seven agent instruments are present

- **WHEN** a simulated agent session makes model calls, tool calls (one of them long-running) and one subagent call, then shuts down
- **THEN** the six agent instruments of R5 and `lotan.agent.tool.in_flight_seconds` are exported, each with exactly its specified attribute keys
- **AND** `lotan.agent.subagent.calls` is labelled with the parent persona, the child persona and the depth

### Requirement: Scheduler aggregate metrics (R5)

The scheduler SHALL emit `lotan.workflow.duration{workflow,outcome,origin}` per workflow span, `lotan.run.step.duration{workflow,step,outcome,origin}`, `lotan.run.step.rounds{workflow,step,origin}`, `lotan.run.step.subagents{workflow,step,persona}`, `lotan.run.wait.duration{kind,workflow,step}`, `lotan.run.exhaustions{workflow,step}` (step from `run.exhausted` `at` when it matches the position grammar and its step part is not `end`, else the current step), `lotan.run.duration{result}` and `lotan.focus.duration{outcome}` per closed focus span (`outcome` here is `lotan.focus.outcome`). Every point SHALL also carry `lotan.version`; every point except `lotan.focus.duration` SHALL also carry `drain_epic`, `epic` and `epic_root` when known, and no point SHALL carry `lotan.domain`. `outcome` on `lotan.workflow.duration` is the workflow outcome (R2 end report) for scheduler and manual runs alike, and `ok` or `incomplete` on the step metrics.

#### Scenario: Rounds and subagents aggregate per step

- **WHEN** a session that entered `build.verify` three times with verifier subagent counts per round ends
- **THEN** `lotan.run.step.rounds` records 3 for `build`/`verify`
- **AND** `lotan.run.step.subagents` records the sum of the per-round verifier counts

### Requirement: Host and subscription gauges (R5)

The conducting process SHALL emit the `lotan.host.memory.*` gauges once per rotation; the scheduler SHALL emit `lotan.scheduler.candidates` as one series for the repository's single fleet, with no fleet or drain attribute, `lotan.subscription.usage_ratio` from accepted usage snapshot observations and `lotan.subscription.account_state` per discovered member. Per-account series SHALL label `account` with the verified stable non-secret rotation member ID; the provider aggregate is `account=pool`. No candidates, subscription, host memory or focus metric SHALL carry `lotan.domain`.

#### Scenario: Memory samples become gauges, not a file

- **WHEN** a Go-driven tick samples host memory
- **THEN** the `lotan.host.memory.*` gauges are set once, with no `lotan.domain`
- **AND** no `metrics.jsonl` line is written

#### Scenario: Subscription usage follows the poll

- **WHEN** a validated matching snapshot holds a fresh Claude member `claude-main` with both windows
- **THEN** `lotan.subscription.usage_ratio` is set for windows `five_hour` and `seven_day`

#### Scenario: Subscription usage follows the polls

- **WHEN** Claude rotation members `claude-main` (five_hour 0.90, seven_day 0.50) and `claude-reserve` (five_hour 0.20, seven_day 0.30) are `fresh`
- **THEN** `lotan.subscription.usage_ratio` carries those four values under their `account` and `window`, each with `lotan.usage.state` `fresh`
- **AND** the `pool` series are five_hour 0.20 and seven_day 0.30 and carry no `lotan.usage.state`

#### Scenario: A carried account keeps its series

There is no `carried` state: a still-usable reading classified stale keeps its series as `stale` regardless of whether it aged or was retained after a failed poll.

- **WHEN** the accepted reading for `claude-reserve` is source-stale or beyond its effective freshness bound, with five_hour 0.20 whose `resets_at` has since passed and seven_day 0.30 whose `resets_at` has not
- **THEN** `lotan.subscription.usage_ratio` carries `claude-reserve` five_hour 0 and seven_day 0.30 with `lotan.usage.state` `stale`
- **AND** `lotan.subscription.account_state` carries `account` `claude-reserve` with `lotan.usage.state` `stale`

#### Scenario: An unreadable account has no series

There are no `held` or `excluded` states: an account with no reading is `absent`.

- **WHEN** the matching snapshot marks `claude-reserve` unavailable, with no usable reading
- **THEN** no `lotan.subscription.usage_ratio` series carries `account` `claude-reserve`
- **AND** `lotan.subscription.account_state` carries `account` `claude-reserve` with `lotan.usage.state` `absent`

#### Scenario: A held rise shows on the pool gauge

- **WHEN** `claude-main` is `fresh` at 100 % and `claude-reserve` is `stale` at 35 %
- **THEN** no `lotan.subscription.throttle_held` series is emitted, and the `pool` series carry the windows of `claude-reserve`, whose reading sets the level

#### Scenario: A 7-day-only account

- **WHEN** `claude-main` reports only a 7-day window at 0.60 and is `fresh`
- **THEN** `lotan.subscription.usage_ratio` carries `claude-main` seven_day 0.60 and no `claude-main` five_hour series

#### Scenario: One account

- **WHEN** only `claude-main` is discovered and its reading is fresh
- **THEN** the `claude-main` and `pool` series carry the same value for each window

#### Scenario: Metric label filtering does not change the throttle or pool gauges

- **WHEN** an accepted level-setting observation has a member ID that fails the bounded lowercase token rule or equals `pool`
- **THEN** neither subscription metric emits a per-account series for that ID, but the provider's aggregate `pool` still uses the same windows and values

#### Scenario: Host gauges describe the host, not a fleet

- **WHEN** the conducting process samples host memory for a rotation
- **THEN** it sets `lotan.host.memory.available_mb`, `lotan.host.memory.total_mb`, `lotan.host.memory.pressure.some_avg10` and `lotan.host.memory.pressure.full_avg10` once for that rotation, with no `lotan.domain`, because they describe the host, not a fleet
- **AND** `lotan.scheduler.candidates` is reported as one series for the fleet, with no `lotan.domain`, independently of the host sample

#### Scenario: Host gauges are shared by every fleet

- **WHEN** the conducting process samples host memory
- **THEN** it sets `lotan.host.memory.available_mb`, `lotan.host.memory.total_mb`, `lotan.host.memory.pressure.some_avg10` and `lotan.host.memory.pressure.full_avg10` once per sample, not once per fleet or drain, with neither `lotan.domain` nor `lotan.drain.epic`

#### Scenario: Usage series follow snapshot freshness

- **WHEN** the scheduler reads accepted usage snapshot observations
- **THEN** each `fresh` or `stale` member has one `lotan.subscription.usage_ratio` series per present window, carrying its `lotan.usage.state`, with freshness following the throttling contract, including the source status and re-aging at use
- **AND** a stale reading is a lower bound, with a present window whose reset passed reading 0
- **AND** a missing window emits no series

#### Scenario: A member's series end

- **WHEN** a member is `absent` or is no longer discovered
- **THEN** its `lotan.subscription.usage_ratio` series end

#### Scenario: Pool series follow the level-setting account

- **WHEN** a provider has a reading
- **THEN** the scheduler emits one `account=pool` series of `lotan.subscription.usage_ratio` per present window of that provider's level-setting account, without `lotan.usage.state`
- **AND** the provider's pool series end when none of its accounts has a usable reading

#### Scenario: Account state is a fixed gauge

- **WHEN** a member is discovered
- **THEN** `lotan.subscription.account_state` remains a gauge with unit `1` and value 1 by provider and account, with `lotan.usage.state` exactly `fresh`, `stale` or `absent`
- **AND** a snapshot `unavailable` with no usable reading maps to `absent`, not to a new attribute value

#### Scenario: The account label is the member ID

- **WHEN** a per-account series of either subscription metric carries an `account` label
- **THEN** the label is the verified stable non-secret rotation member ID, not the auth lookup key as such, the Pi selector, a credential, an email or a value derived from credentials
- **AND** the provider aggregate series carries the reserved label `account=pool` instead

#### Scenario: An omitted account series changes nothing else

- **WHEN** a member ID fails the existing bounded lowercase token rule or equals the reserved aggregate label `pool`
- **THEN** neither subscription metric emits a per-account series for that ID
- **AND** the omission does not change polling, throttling, Lotan display or aggregate selection

### Requirement: Live per-active-run gauges (R5)

For each active run the scheduler SHALL emit each tick `lotan.run.active{bead,drain_epic,epic,epic_root,state,workflow,step}=1`, `lotan.run.step.age_seconds{bead,drain_epic,workflow,step}`, `lotan.run.step.round{bead,drain_epic,workflow,step}` and `lotan.run.idle_seconds{bead,drain_epic}`, `drain_epic` absent when the run has no drain entry, and a run's series SHALL end when the run is no longer active. While any focus is active the conducting process SHALL emit `lotan.focus.active{focus_epic}=1` and `lotan.focus.age_seconds{focus_epic}`, one series per active focus, each series ending when its focus ends.

#### Scenario: Live series stop when the run ends

- **WHEN** a run is active on one tick and reaped before the next collection
- **THEN** the four live gauge series for that bead exist in the first collection and are absent from the second

#### Scenario: Two drains, two series

- **WHEN** drains A and B are active
- **THEN** `lotan.focus.active` and `lotan.focus.age_seconds` each carry one series for A and one for B, and clearing A ends A's series only

#### Scenario: Live gauges carry the drain epic

- **WHEN** a run admitted under drain `tevel-e1` is active
- **THEN** its four live gauge series carry `lotan.drain.epic=tevel-e1`

### Requirement: Live run state precedence (R5)

The `state` label of `lotan.run.active` SHALL be one of `working`, `waiting_input`, `blocked`, `stalled`, `exhausted`, `memory_wedged`, `throttled`, chosen by the precedence exhausted > blocked > waiting_input > memory_wedged > stalled > throttled > working.

#### Scenario: Blocked outranks waiting for input

- **WHEN** an active run is both blocked and has an unanswered `input.requested`
- **THEN** its `lotan.run.active` series carries `state=blocked`

### Requirement: Scheduler metric attribute keys (R5)

The brace shorthand in the scheduler metric requirements SHALL denote these exported attribute keys: `workflow` is `lotan.workflow`, `step` is `lotan.workflow.step`, `persona` is `gen_ai.agent.name`, `kind` is `lotan.wait.kind`, `bead` is `lotan.bead.id`, `drain_epic` is `lotan.drain.epic`, `state` is `lotan.run.state`, `window` is `lotan.usage.window`, `account` is `lotan.usage.account`, `origin` is `lotan.workflow.origin` (`scheduler` or `manual`), `epic` is `lotan.epic.id`, `epic_root` is `lotan.epic.root`, `focus_epic` is `lotan.focus.epic`, `result` is `lotan.run.result`, and `outcome` is exported as `outcome`, the same key the agent metrics use.

#### Scenario: Aggregate and agent metrics share one position vocabulary

- **WHEN** a step span closes and an agent records a tool call during that step
- **THEN** the `lotan.run.step.duration` point and the `lotan.agent.tool.calls` point both carry `lotan.workflow` and `lotan.workflow.step` with identical values

#### Scenario: Live gauges use namespaced keys

- **WHEN** an active run admitted under drain `tevel-e1` is collected
- **THEN** its `lotan.run.active` series carries `lotan.bead.id`, `lotan.drain.epic`, `lotan.run.state`, `lotan.workflow` and `lotan.workflow.step`, and no bare `bead` key and no `lotan.domain`

### Requirement: Metrics carry no session identifiers (R5)

No metric SHALL carry a run id, trace id or span id attribute, and no metric other than the live per-active-run gauges SHALL carry a bead id. Epic ids (`lotan.epic.id`, `lotan.epic.root`, `lotan.focus.epic`) are permitted on metrics, bounded by the number of open epics, and no metric resource SHALL carry `lotan.bead.id` or `lotan.run.id`. Correlation from metrics to traces SHALL be by exemplars only.

#### Scenario: Aggregate metrics have no bead attribute

- **WHEN** aggregate scheduler metrics and agent metrics are collected after a session
- **THEN** no data point carries `lotan.bead.id`, `lotan.run.id`, `trace_id` or `span_id`
- **AND** no metric resource carries `lotan.bead.id` or `lotan.run.id`

### Requirement: Worker usage summary event (R6)

The worker wrapper SHALL append one `worker.usage` event (actor `worker`) after the agent exits when `$LOTAN_USAGE_FILE` holds a JSON object of at most 64 KiB, with data equal to that object plus `spawn`. A fold that does not know `worker.usage` SHALL ignore it.

#### Scenario: A usage file becomes exactly one event

- **WHEN** the top-level agent writes a valid usage file and exits
- **THEN** the journal gains exactly one `worker.usage` event with the file's fields plus `spawn`

#### Scenario: A bad usage file is ignored safely

- **WHEN** the usage file exceeds 64 KiB or is not a JSON object
- **THEN** no `worker.usage` event is appended and the worker run does not fail

### Requirement: Worker usage summary fields (R6)

The `worker.usage` data SHALL carry `persona`, `provider`, `request_model`, `response_model`, `effort`, `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens`, `reasoning_tokens`, `total_input_tokens`, `total_output_tokens`, `chat_calls`, `tool_calls`, `subagent_calls`, `subagents` (a list of `{workflow, step, round, arm, persona, count}`), `harness_name`, `harness_version` and `spawn`.

#### Scenario: Missing fields are tolerated

- **WHEN** a `worker.usage` event lacks some of the listed fields
- **THEN** the scheduler still stamps the present fields on the `worker` span and omits the absent ones

### Requirement: Journal appends mirrored as correlated logs (R7)

Every journal append made by a Go lotan process SHALL emit one log record with body = event name and attributes `lotan.journal.seq`, `lotan.journal.actor`, `lotan.journal.event`, `lotan.run.id`, `lotan.bead.id` and data attributes only from the journal data allowlist (R11), carrying the session's trace id and run span id when a session exists.

#### Scenario: Appends after a claim are correlated

- **WHEN** `run.claimed` with a `data.trace_id` is appended, followed by three more events
- **THEN** four log records are emitted, and the last three carry that trace id and the `run` span id

#### Scenario: Argument vectors are recorded by size only

- **WHEN** an appended event's data holds `argv`
- **THEN** the log record carries `lotan.journal.data.argv.bytes` and not the argument values

### Requirement: Scheduler errors and notify messages as logs (R7)

Tick report errors and notify messages SHALL be emitted as WARN or ERROR log records, correlated to the tick span when one exists. They SHALL carry no `lotan.domain`.

#### Scenario: A tick error becomes a correlated warning

- **WHEN** a tick's report carries an error
- **THEN** a WARN log record with no `lotan.domain` is emitted, correlated to that tick's span

### Requirement: Manual workflow metrics (R12)

The adapter SHALL record, with `lotan.workflow.origin=manual` and exactly the attribute keys the scheduler uses (R5): `lotan.run.step.duration` once per step span as it closes; and, when a workflow span closes, `lotan.workflow.duration` once for it and `lotan.run.step.rounds` once per distinct (phase, arm) of that workflow, equal to its round count. `outcome` SHALL be `incomplete` for a span that ended at shutdown and `ok` otherwise. For the same reports the adapter and the scheduler SHALL record the same points apart from origin.

#### Scenario: Three manual rounds record one rounds point of 3

- **WHEN** a manual `build` run enters `build.verify` three times and then reports `build.end`
- **THEN** three `step build.verify` spans carry `lotan.step.round` 1, 2 and 3
- **AND** exactly one `lotan.run.step.rounds` point of 3 is recorded for `build`/`verify` with `lotan.workflow.origin=manual`

#### Scenario: Scheduler and manual build durations share one metric

- **WHEN** one `build` run completes in a scheduler pane and one in a manual session
- **THEN** `lotan.workflow.duration` has a point for each, with `lotan.workflow=build` and `lotan.workflow.origin` `scheduler` and `manual` respectively

### Requirement: Telemetry redaction (R11)

Telemetry SHALL NOT record tool arguments, tool results or file contents, and SHALL NOT place credentials in span attributes, metric attributes or log records.

#### Scenario: Credentials never reach telemetry

- **WHEN** a journal event or tool call carries a credential-bearing value
- **THEN** no exported span, metric or log record contains that value

### Requirement: Journal data allowlist (R11)

Journal data SHALL be mirrored verbatim into log records and span events only through one allowlist: a key is exported verbatim as `lotan.journal.data.<key>` only when it is one of `trace_id`, `prev_trace_id`, `prev_span_id`, `spawn`, `pid`, `exit_code`, `signal`, `state`, `ci`, `number`, `is_draft`, `phase`, `bead`, `domain`, `pane`, `round`, `provider`, `cross_family`, `tier`, or `at` when it matches the position grammar, and its value is a bool, a number or a string of at most 128 bytes.

#### Scenario: Structured scalars are exported verbatim

- **WHEN** a `worker.finished` event carries `exit_code` and `spawn`
- **THEN** its log record carries `lotan.journal.data.exit_code` and `lotan.journal.data.spawn` with their values

#### Scenario: Provider and review family are exported verbatim

- **WHEN** a `run.spawned` event carries `provider: openai-codex` and `cross_family: false`
- **THEN** its log record, whose `lotan.journal.event` is `run.spawned`, carries `lotan.journal.data.provider` = `openai-codex` and `lotan.journal.data.cross_family` = false

#### Scenario: Tier is exported verbatim

- **WHEN** a `run.spawned` event carries `tier: frontier`
- **THEN** its log record and its span event carry `lotan.journal.data.tier` = `frontier` (Loki `lotan_journal_data_tier`)

#### Scenario: An event without a tier exports as before

- **WHEN** a `run.spawned` event carries no `tier`
- **THEN** its log record and span event carry no `lotan.journal.data.tier` attribute and are otherwise unchanged

### Requirement: Typed journal derivations are bounded (R11)

Attributes the fold derives from journal data SHALL be bounded: `worker.usage` numbers, and its model, provider, persona and effort strings only when at most 128 bytes; `lotan.step.bead`, `lotan.step.arm`, `lotan.workflow.molecule`, `lotan.workflow.parent_step`, `lotan.workflow.outcome` (and its closed set), `lotan.epic.id`, `lotan.epic.root` and each `lotan.run.blocked_by` entry only when the token matches `^[a-z0-9][a-z0-9._-]{0,127}$`; `lotan.session.release_reason` only as one of `dead_worker`, `throttle_handoff`, `spawn_failed`.

#### Scenario: Free text never becomes a derived attribute

- **WHEN** a release's reason text or a detail token carries a sentinel secret
- **THEN** no span attribute carries the sentinel
- **AND** `lotan.session.release_reason` is one of the three release kinds

### Requirement: Other journal data is exported only as a size (R11)

Every journal data key outside the allowlist, every nested value and every over-long string SHALL be exported only as `lotan.journal.data.<key>.bytes`.

#### Scenario: Free-form text leaves the host only as a size

- **WHEN** `input.requested`, `input.answered`, `run.briefed` and a note carry a sentinel secret in their free-form fields
- **THEN** the sentinel appears in no exported log record or span event
- **AND** each of those fields is present only as its `.bytes` attribute

### Requirement: Telemetry is never fatal (R11)

Export failures SHALL never fail a command or tick; with no OTLP endpoint configured, in the environment or in the user telemetry configuration file (R13), and no `LOTAN_TELEMETRY_DISABLED` marker in that file, every process SHALL be a no-op; exit latency with an unreachable endpoint SHALL be bounded at no more than 3 s for short-lived commands. Export SHALL be OTLP over HTTP (`http/protobuf`) or over gRPC (`grpc`), direct to the configured endpoint; an endpoint outage drops data once the batch queue fills. A refused or unreadable user telemetry configuration file, and any local-log failure, SHALL never change a command's exit status.

#### Scenario: No endpoint means no-op

- **WHEN** no `OTEL_EXPORTER_OTLP_*ENDPOINT` is set and no user telemetry configuration file exists
- **THEN** every lotan command and tick behaves exactly as before and exports nothing

#### Scenario: An unreachable endpoint bounds exit latency

- **WHEN** the endpoint accepts connections and never answers, over either protocol
- **THEN** a short-lived command exits with its unchanged exit code within 3 s

#### Scenario: A refused file does not change the exit status

- **WHEN** the user telemetry configuration file is refused and the command otherwise succeeds
- **THEN** the command exits 0 after writing the one refusal line

### Requirement: Direct-lane run summary and step stall metric

When a Build run (lotan-build or lotan-build-direct) reaches a terminal state the scheduler SHALL journal exactly one run.summary event with run, formula, outcome, wall_clock_seconds, step_durations, stalls, lost and respawns, exported through journalotel. The session fold SHALL emit lotan.run.stalls, one point per run.stalled attributed to the current workflow step.

#### Scenario: One summary per Build run
- **WHEN** a Build run ends
- **THEN** one run.summary event is journaled and exported

### Requirement: Build run summary carries its lane

Every Build run that reaches a terminal state SHALL journal one run.summary record carrying its lane (direct, single, multi or unknown), its package count and its wall-clock seconds, and the scheduler SHALL export the wall-clock as the metric lotan.run.wall_clock labelled by lane.

#### Scenario: A single-package build ends
- **WHEN** a single-package Build run reaches a terminal state
- **THEN** exactly one run.summary record with lane single is journalled and one wall-clock observation with that lane is exported

### Requirement: Subscription gauges carry the provider (R5)

Every `lotan.subscription.usage_ratio` and `lotan.subscription.account_state` series SHALL carry `lotan.usage.provider` (Mimir label `lotan_usage_provider`), the configured scheduler provider key under which the verified account pools, as a bounded lowercase token. A series whose provider is not a bounded lowercase token SHALL not be emitted.

#### Scenario: Two pooled series

- **WHEN** `anthropic` is `fresh` at seven_day 0.30 and `openai-codex` is `fresh` at seven_day 0.60
- **THEN** `lotan.subscription.usage_ratio` carries two `pool` seven_day series, 0.30 with `lotan.usage.provider` `anthropic` and 0.60 with `lotan.usage.provider` `openai-codex`

#### Scenario: Account series carry their provider

- **WHEN** verified member `claude-reserve` has a reading under the `anthropic` routing key
- **THEN** its `lotan.subscription.usage_ratio` and `lotan.subscription.account_state` series carry `lotan.usage.provider` `anthropic`

#### Scenario: Equal member IDs in two providers remain independent

- **WHEN** a verified Claude member and a verified Codex member have the same metric-safe member ID
- **THEN** both retain their own account-state series with their respective providers, neither replacing the other
- **AND** each emits only its own present usable usage windows, if any

### Requirement: One pool series per provider (R5)

The `pool` series of `lotan.subscription.usage_ratio` SHALL be emitted once per discovered provider, each holding the windows of the account whose reading sets that provider's level and carrying that provider. With a single provider every series SHALL carry the same values as before, plus `lotan.usage.provider`.

#### Scenario: One provider

- **WHEN** only `anthropic` is discovered
- **THEN** the `pool` series equal today's values and carry `lotan.usage.provider` `anthropic`

### Requirement: Single-namespace metrics, attributes, and service identity
Telemetry SHALL emit `service.name="lotan"`, `service.namespace="lotan"`, the `lotan.version` resource attribute, and `lotan.*` custom metrics and attributes only. Standard OTel conventions (`gen_ai.*`, `service.*`, `outcome`) SHALL remain unchanged, and no `tevel.*` name SHALL be emitted.

#### Scenario: Custom metrics emit under `lotan.*` without altering `gen_ai.*`
- **WHEN** a process records metrics and spans
- **THEN** resource attributes carry `service.name = "lotan"`, `service.namespace = "lotan"`, and `lotan.version`, custom metrics emit under `lotan.*`, and `gen_ai.client.token.usage` keeps its OTel semantic name with `lotan.*` custom labels

### Requirement: Host disk gauges and reclaim counters (R5)

When telemetry is enabled, the scheduler SHALL export observable gauges `lotan.host.disk.{available_bytes,total_bytes,free_inodes,total_inodes,hold}` keyed by bounded `lotan.disk.mount` (`repo`|`state`|`cache`|`tmp`) without `lotan.domain`, paths, or session IDs, and SHALL increment `lotan.disk.reclaimed_bytes` and `lotan.disk.reclaim_runs` with closed-set `category`, `tier`, and `outcome` attributes (including `handoff_archive` in the closed `lotan.disk.category` set).

#### Scenario: Host disk gauges omit inode series on zero-inode mounts

- **WHEN** `Live.SetDisk` updates a mount whose `InodesMeasured` is false (`total_inodes == 0`)
- **THEN** `lotan.host.disk.available_bytes` and `lotan.host.disk.total_bytes` are emitted with `lotan.disk.mount` and `lotan.host.disk.free_inodes` and `lotan.host.disk.total_inodes` are omitted

#### Scenario: Reclaim counters record reclaimed bytes and pass outcome

- **WHEN** a soft-tier reclaim pass frees bytes from `artifacts`, `gocache`, and `handoff_archive` without errors
- **THEN** `lotan.disk.reclaimed_bytes` increments per category (`lotan.disk.category` in `worktree|artifacts|gocache|golangci_lint|uv|npm|cargo|archive|handoff_archive|bench|tmp|git_maint|hub_mirror`) with `lotan.disk.tier = "soft"`, and `lotan.disk.reclaim_runs` increments by 1 with `lotan.disk.tier = "soft"` and `lotan.disk.outcome = "ok"`

### Requirement: Server-side OTLP telemetry and bounded-cardinality DevOps velocity metrics

`lotan-server` SHALL install `internal/telemetry` with `service.name="lotan-server"`, `lotan.component="server"`, and `lotan.version`, silent when unconfigured and never-fatal on exporter errors. Both `lotan-server` and `lotan` SHALL export 18 bounded-cardinality, unit-normalized `lotan.devops.*` metrics covering CI latency/queue/runs/reruns/cache, test duration/flakes, SLO compliance/budget/targets, regressions, self-heal wakes/beads, and factory velocity.

#### Scenario: `lotan-server` exports bounded-cardinality DevOps metrics and stays alive if OTLP fails

- **WHEN** `lotan-server` runs with `OTEL_EXPORTER_OTLP_ENDPOINT` pointed at a collector and `DevOpsFlow` evaluates CI runs, tests, SLOs, and regressions
- **THEN** the collector receives `lotan.devops.*` points carrying `service.name="lotan-server"`, `lotan.component="server"`, `lotan.version`, closed-set labels capped at 32 workflows/suites per repo (`"other"` overflow), and zero `head_sha`, `run_id`, `pr_number`, `bead_id`, or `test_name` attributes
- **AND** when the collector is unreachable, `lotan-server` continues serving requests and running flows without error

### Requirement: Dynamic fleet operational metrics

When telemetry is enabled, `lotan` SHALL emit `lotan.fleet.operations`, `lotan.fleet.harness.{selections,failovers}`, `lotan.fleet.scale.{target,decisions}`, `lotan.fleet.worker.{retries,retry.backoff_seconds}`, and `lotan.fleet.acp.{events,duration}`. Every attribute SHALL normalize to a closed-set vocabulary (`other`/`unknown` fallback), no metric SHALL carry run, bead, or session identifiers, non-finite durations SHALL be dropped, and a `nil` meter SHALL be a no-op.

#### Scenario: Fleet metrics record bounded attributes and normalize unknown values

- **WHEN** `lotan` records fleet operations, harness selections, failovers, worker retries (including a `NaN` backoff), and ACP lifecycle events with both known and out-of-vocabulary harness, provider, and reason strings
- **THEN** all nine `lotan.fleet.*` instruments are exported with out-of-vocabulary harness, provider, and reason values normalized to `other`, non-finite durations dropped, and no run, bead, or session identifier attribute attached

#### Scenario: Fleet scale target and throttle decisions emit per provider without session identifiers

- **WHEN** `throttle.FleetController.Advance` evaluates a multi-provider fleet where `agy-claude` is halted and `agy-gemini` absorbs redistributed slots
- **THEN** `lotan.fleet.scale.target` records the per-provider slot target and throttle level and `lotan.fleet.scale.decisions` increments with `lotan.fleet.decision=halt` and `lotan.fleet.reason=quota_halted` for `agy-claude`

### Requirement: Structured fleet audit log records (lotan.fleet.audit/v1)

Fleet ops SHALL emit `lotan.fleet.audit/v1` OTel log records (body `audit.<action>`, `lotan.audit.*` attributes), coexisting with journal and tick-error logs, across `fleet` (spawn, reap, revive, release), `harness` (select, failover), `throttle` (scale.advance, transition, admit, handoff), `worker` (retry), and `acp` (lifecycle). Severity SHALL map `failed` to `ERROR`, `denied`/`retried` to `WARN`, and `ok`/`skipped` to `INFO`. `FileSink` is a library sink not wired by the scheduler.

#### Scenario: Audit outcomes map to OTel log severities and coexist with journal logs

- **WHEN** `audit.Record` emits `ok`, `denied`, and `failed` events alongside scheduler journal and tick-error logs
- **THEN** the OTel log records are exported with bodies `audit.<action>` and severities `INFO`, `WARN`, and `ERROR` respectively, carrying `lotan.audit.*` attributes without altering or suppressing journal or tick-error log records

#### Scenario: Fleet operations emit correlated audit records across scheduler, harness, throttle, and worker

- **WHEN** the scheduler spawns, revives, releases, and reaps runs, `harness.Select` routes or fails over harnesses, `throttle.FleetController` advances across a throttle transition, and `worker.RunACPWithRetry` retries a transient error and completes
- **THEN** corresponding `audit.fleet.*`, `audit.harness.*`, `audit.scale.advance`, `audit.worker.retry*`, and `audit.acp.*` OTel log records are emitted with redacted details and bounded attributes

### Requirement: Fleet audit record redaction and bounds

Before emission to any sink, `internal/audit` SHALL stamp `lotan.fleet.audit/v1`, replace control, format (`Cf`), and Unicode line/paragraph separator (`U+2028`, `U+2029`) runes with spaces, redact secrets via `redact.Secrets` and `redact.Value`, and bound token fields to 128 UTF-8 bytes, `detail` and string values to 512 UTF-8 bytes, and `fields` to 16 keys.

#### Scenario: Audit records redact secrets, strip control characters, and enforce length bounds

- **WHEN** an audit event carries embedded newlines, bearer tokens, API keys, URL credentials, or secret-named `fields` keys
- **THEN** the sanitized event stamps `schema=lotan.fleet.audit/v1`, strips all control and line-separator characters, redacts every secret value before export, and bounds token fields to 128 bytes, `detail` to 512 bytes, and `fields` to at most 16 keys

### Requirement: Bounded-cardinality lotan.incident.* OpenTelemetry metrics

`lotan-server` SHALL emit six bounded-cardinality OpenTelemetry metrics for the Incident Response Watcher: `lotan.incident.checks` (counter), `lotan.incident.check.duration` (histogram, seconds), `lotan.incident.open` (gauge), `lotan.incident.remediations` (counter), `lotan.incident.notifications` (counter), and `lotan.incident.runners.connected` (gauge). Dynamic check and playbook labels SHALL be capped per repository at 32 distinct values (notifier labels at 16) with overflow bucketed to `"other"`, and high-cardinality identifiers (`incident_id`, `job_id`, `fingerprint`, `pod`, `bead_id`, commit SHAs) SHALL never appear as metric attributes.

#### Scenario: Check, open incident, remediation, notification, and runner metrics enforce per-repo cardinality caps and omit high-cardinality identifiers

- **WHEN** `lotan-server` records patrol checks, open incidents, Tier 1 remediations, outbound notifications, and runner connections across more than 32 distinct check names in one repository
- **THEN** all six `lotan.incident.*` instruments record accurate observations, check names beyond the per-repo cap aggregate under `"other"`, and no high-cardinality identifier attributes are emitted
