package telemetry

import "go.opentelemetry.io/otel/attribute"

// The default service.name and the service.namespace every resource carries.
const (
	DefaultServiceName      = "lotan"
	DefaultServiceNamespace = "lotan"
)

// Resource and identity attribute keys.
const (
	AttrServiceName       attribute.Key = "service.name"
	AttrServiceVersion    attribute.Key = "service.version"
	AttrServiceNamespace  attribute.Key = "service.namespace"
	AttrServiceInstanceID attribute.Key = "service.instance.id"
	AttrComponent         attribute.Key = "lotan.component"
	AttrLotanVersion      attribute.Key = "lotan.version"
	AttrBeadID            attribute.Key = "lotan.bead.id"
	AttrRunID             attribute.Key = "lotan.run.id"
	AttrEpicID            attribute.Key = "lotan.epic.id"
	AttrEpicRoot          attribute.Key = "lotan.epic.root"
)

// Workflow attribute keys.
const (
	AttrWorkflow           attribute.Key = "lotan.workflow"
	AttrWorkflowStep       attribute.Key = "lotan.workflow.step"
	AttrWorkflowMolecule   attribute.Key = "lotan.workflow.molecule"
	AttrWorkflowParentStep attribute.Key = "lotan.workflow.parent_step"
	AttrWorkflowSteps      attribute.Key = "lotan.workflow.steps"
	AttrWorkflowOrigin     attribute.Key = "lotan.workflow.origin"
	AttrWorkflowOutcome    attribute.Key = "lotan.workflow.outcome"
	// AttrWorkflowPhase is the workflow phase (intake, plan, implement, review,
	// ship, deploy, close or unknown) of a run-end phase or token point.
	AttrWorkflowPhase attribute.Key = "lotan.workflow.phase"
)

// Run-end metric attribute keys (runend.go). Each takes values from a closed set.
const (
	// AttrConfigFingerprint is a run's composite12 config fingerprint: 12
	// lowercase hex digits, else unknown.
	AttrConfigFingerprint attribute.Key = "lotan.config.fingerprint"
	// AttrRunTimeClass is the run-time class of a lotan.run.time point.
	AttrRunTimeClass attribute.Key = "lotan.run.time.class"
	// AttrTokenType is the token type of a lotan.run.tokens point.
	AttrTokenType attribute.Key = "lotan.token.type"
	// AttrReviewSeverity is the severity of a lotan.run.review.findings point.
	AttrReviewSeverity attribute.Key = "lotan.review.severity"
)

// AttrBuildLane is the Build lane (fleet or direct) of a run.summary.
const AttrBuildLane attribute.Key = "lotan.build.lane"

// Step attribute keys.
const (
	AttrStepRound         attribute.Key = "lotan.step.round"
	AttrStepBead          attribute.Key = "lotan.step.bead"
	AttrStepArm           attribute.Key = "lotan.step.arm"
	AttrStepSubagentCalls attribute.Key = "lotan.step.subagent_calls"
)

// Harness and focus attribute keys.
const (
	AttrHarnessName    attribute.Key = "lotan.harness.name"
	AttrHarnessVersion attribute.Key = "lotan.harness.version"
	AttrFocusEpic      attribute.Key = "lotan.focus.epic"
	AttrFocusOutcome   attribute.Key = "lotan.focus.outcome"
)

// Span and session attribute keys.
const (
	AttrSpanIncomplete       attribute.Key = "lotan.span.incomplete"
	AttrSessionOutcome       attribute.Key = "lotan.session.outcome"
	AttrSessionReleaseReason attribute.Key = "lotan.session.release_reason"
)

// Run attribute keys.
const (
	AttrRunResult    attribute.Key = "lotan.run.result"
	AttrRunBlockedBy attribute.Key = "lotan.run.blocked_by"
	AttrRunExitCode  attribute.Key = "lotan.run.exit_code"
	AttrRunState     attribute.Key = "lotan.run.state"
	AttrRunPRNumber  attribute.Key = "lotan.run.pr.number"
	AttrRunPRState   attribute.Key = "lotan.run.pr.state"
	AttrRunPRCI      attribute.Key = "lotan.run.pr.ci"
	AttrRunTruncated attribute.Key = "lotan.run.truncated"
)

// Run incident attribute keys.
const (
	AttrRunIncidentsLost        attribute.Key = "lotan.run.incidents.lost"
	AttrRunIncidentsRevives     attribute.Key = "lotan.run.incidents.revives"
	AttrRunIncidentsStalls      attribute.Key = "lotan.run.incidents.stalls"
	AttrRunIncidentsBlocks      attribute.Key = "lotan.run.incidents.blocks"
	AttrRunIncidentsExhaustions attribute.Key = "lotan.run.incidents.exhaustions"
	AttrRunIncidentsBriefs      attribute.Key = "lotan.run.incidents.briefs"
	AttrRunIncidentsPhases      attribute.Key = "lotan.run.incidents.phases"
	AttrRunIncidentsQuestions   attribute.Key = "lotan.run.incidents.questions"
	AttrRunIncidentsPRUpdates   attribute.Key = "lotan.run.incidents.pr_updates"
)

// Tool attribute keys.
const (
	AttrToolLongRunning    attribute.Key = "lotan.tool.long_running"
	AttrToolElapsedSeconds attribute.Key = "lotan.tool.elapsed_seconds"
	AttrToolOutcome        attribute.Key = "lotan.tool.outcome"
	AttrToolArgumentsBytes attribute.Key = "lotan.tool.arguments_bytes"
)

// Usage and request attribute keys.
const (
	AttrUsageTotalInputTokens  attribute.Key = "lotan.usage.total_input_tokens"
	AttrUsageTotalOutputTokens attribute.Key = "lotan.usage.total_output_tokens"
	AttrUsageReasoningTokens   attribute.Key = "lotan.usage.reasoning_tokens"
	AttrAgyBucket              attribute.Key = "lotan.antigravity.bucket"
	AttrUsageWindow            attribute.Key = "lotan.usage.window"
	AttrUsageAccount           attribute.Key = "lotan.usage.account"
	AttrUsageState             attribute.Key = "lotan.usage.state"
	// AttrUsageProvider is the provider auth key a subscription account pools
	// under (anthropic-account-N pools under anthropic); carried on
	// lotan.subscription.usage_ratio and lotan.subscription.account_state.
	AttrUsageProvider attribute.Key = "lotan.usage.provider"
	AttrRequestEffort attribute.Key = "lotan.request.effort"
)

// Agent attribute keys.
const (
	AttrAgentDepth         attribute.Key = "lotan.agent.depth"
	AttrAgentToolCalls     attribute.Key = "lotan.agent.tool_calls"
	AttrAgentSubagentCalls attribute.Key = "lotan.agent.subagent_calls"
	AttrAgentChild         attribute.Key = "lotan.agent.child"
	AttrAgentDegraded      attribute.Key = "lotan.agent.degraded"
)

// Wait and worker attribute keys.
const (
	AttrWaitKind    attribute.Key = "lotan.wait.kind"
	AttrWorkerPID   attribute.Key = "lotan.worker.pid"
	AttrWorkerSpawn attribute.Key = "lotan.worker.spawn"
)

// Tick attribute keys.
const (
	AttrTickReaped   attribute.Key = "lotan.tick.reaped"
	AttrTickReleased attribute.Key = "lotan.tick.released"
	AttrTickRevived  attribute.Key = "lotan.tick.revived"
	AttrTickSpawned  attribute.Key = "lotan.tick.spawned"
)

// Journal and outcome attribute keys.
const (
	AttrJournalSeq   attribute.Key = "lotan.journal.seq"
	AttrJournalActor attribute.Key = "lotan.journal.actor"
	AttrJournalEvent attribute.Key = "lotan.journal.event"
	AttrOutcome      attribute.Key = "outcome"
)

// Disk hygiene attribute keys. Each takes values from a closed set.
const (
	AttrDiskMount    attribute.Key = "lotan.disk.mount"
	AttrDiskCategory attribute.Key = "lotan.disk.category"
	AttrDiskTier     attribute.Key = "lotan.disk.tier"
	AttrDiskOutcome  attribute.Key = "lotan.disk.outcome"
)

// Dynamic fleet and audit attribute keys. Each metric attribute takes values
// from a closed set (see fleet.go) to keep series cardinality bounded.
const (
	AttrFleetOperation     attribute.Key = "lotan.fleet.operation"
	AttrFleetDecision      attribute.Key = "lotan.fleet.decision"
	AttrFleetReason        attribute.Key = "lotan.fleet.reason"
	AttrFleetErrorClass    attribute.Key = "lotan.fleet.error.class"
	AttrFleetErrorCategory attribute.Key = "lotan.fleet.error.category"
	AttrFleetThrottleLevel attribute.Key = "lotan.fleet.throttle.level"
	AttrFleetACPEvent      attribute.Key = "lotan.fleet.acp.event"
	AttrFleetFromHarness   attribute.Key = "lotan.fleet.from_harness"
	AttrFleetToHarness     attribute.Key = "lotan.fleet.to_harness"
	AttrAuditSchema        attribute.Key = "lotan.audit.schema"
	AttrAuditCategory      attribute.Key = "lotan.audit.category"
	AttrAuditAction        attribute.Key = "lotan.audit.action"
	AttrAuditActor         attribute.Key = "lotan.audit.actor"
)

// OpenTelemetry gen_ai semantic-convention attribute keys.
const (
	AttrGenAIOperationName                 attribute.Key = "gen_ai.operation.name"
	AttrGenAIAgentName                     attribute.Key = "gen_ai.agent.name"
	AttrGenAIProviderName                  attribute.Key = "gen_ai.provider.name"
	AttrGenAIRequestModel                  attribute.Key = "gen_ai.request.model"
	AttrGenAIResponseModel                 attribute.Key = "gen_ai.response.model"
	AttrGenAITokenType                     attribute.Key = "gen_ai.token.type"
	AttrGenAIToolName                      attribute.Key = "gen_ai.tool.name"
	AttrGenAIToolCallID                    attribute.Key = "gen_ai.tool.call.id"
	AttrGenAIUsageInputTokens              attribute.Key = "gen_ai.usage.input_tokens"
	AttrGenAIUsageOutputTokens             attribute.Key = "gen_ai.usage.output_tokens"
	AttrGenAIUsageCacheReadInputTokens     attribute.Key = "gen_ai.usage.cache_read.input_tokens"
	AttrGenAIUsageCacheCreationInputTokens attribute.Key = "gen_ai.usage.cache_creation.input_tokens"
)

// JournalDataPrefix prefixes the attribute key of every exported journal
// data field.
const JournalDataPrefix = "lotan.journal.data."

// Values of the lotan.component resource attribute.
const (
	ComponentScheduler = "scheduler"
	ComponentCLI       = "cli"
	ComponentWorker    = "worker"
	ComponentAgent     = "agent"
	ComponentServer    = "server"
)

// Agent metric names.
const (
	MetricGenAIClientTokenUsage        = "gen_ai.client.token.usage"
	MetricGenAIClientOperationDuration = "gen_ai.client.operation.duration"
	MetricAgentToolCalls               = "lotan.agent.tool.calls"
	MetricAgentToolDuration            = "lotan.agent.tool.duration"
	MetricAgentSubagentCalls           = "lotan.agent.subagent.calls"
	MetricAgentInvocations             = "lotan.agent.invocations"
	MetricAgentToolInFlightSeconds     = "lotan.agent.tool.in_flight_seconds"
)

// Aggregate metric names.
const (
	MetricWorkflowDuration = "lotan.workflow.duration"
	MetricRunStepDuration  = "lotan.run.step.duration"
	MetricRunStepRounds    = "lotan.run.step.rounds"
	MetricRunStepSubagents = "lotan.run.step.subagents"
	MetricRunWaitDuration  = "lotan.run.wait.duration"
	MetricRunExhaustions   = "lotan.run.exhaustions"
	MetricRunStalls        = "lotan.run.stalls"
	MetricRunWallClock     = "lotan.run.wall_clock"
	MetricRunDuration      = "lotan.run.duration"
	MetricFocusDuration    = "lotan.focus.duration"
)

// Run-end metric names (runend.go), recorded once per finished run.
const (
	MetricRunRecords        = "lotan.run.records"
	MetricRunTime           = "lotan.run.time"
	MetricRunPhaseActive    = "lotan.run.phase.active"
	MetricRunTokens         = "lotan.run.tokens"
	MetricRunReviewFindings = "lotan.run.review.findings"
)

// Host, scheduler and subscription metric names.
const (
	MetricHostMemoryAvailableMB       = "lotan.host.memory.available_mb"
	MetricHostMemoryTotalMB           = "lotan.host.memory.total_mb"
	MetricHostMemoryPressureSomeAvg10 = "lotan.host.memory.pressure.some_avg10"
	MetricHostMemoryPressureFullAvg10 = "lotan.host.memory.pressure.full_avg10"
	MetricHostDiskAvailableBytes      = "lotan.host.disk.available_bytes"
	MetricHostDiskTotalBytes          = "lotan.host.disk.total_bytes"
	MetricHostDiskFreeInodes          = "lotan.host.disk.free_inodes"
	MetricHostDiskTotalInodes         = "lotan.host.disk.total_inodes"
	MetricHostDiskHold                = "lotan.host.disk.hold"
	MetricDiskReclaimedBytes          = "lotan.disk.reclaimed_bytes"
	MetricDiskReclaimRuns             = "lotan.disk.reclaim_runs"
	MetricSchedulerCandidates         = "lotan.scheduler.candidates"
	MetricAgyAdmissionHold            = "lotan.antigravity.admission_hold"
	MetricAgyProbeHealthy             = "lotan.antigravity.probe_healthy"
	MetricAgyUsageRatio               = "lotan.antigravity.usage_ratio"
	MetricSubscriptionUsageRatio      = "lotan.subscription.usage_ratio"
	MetricSubscriptionAccountState    = "lotan.subscription.account_state"
)

// Live metric names.
const (
	MetricRunActive         = "lotan.run.active"
	MetricRunStepAgeSeconds = "lotan.run.step.age_seconds"
	MetricRunStepRound      = "lotan.run.step.round"
	MetricRunIdleSeconds    = "lotan.run.idle_seconds"
	MetricFocusActive       = "lotan.focus.active"
	MetricFocusAgeSeconds   = "lotan.focus.age_seconds"
)

// Dynamic fleet metric names (fleet.go).
const (
	MetricFleetOperations         = "lotan.fleet.operations"
	MetricFleetHarnessSelections  = "lotan.fleet.harness.selections"
	MetricFleetHarnessFailovers   = "lotan.fleet.harness.failovers"
	MetricFleetScaleTarget        = "lotan.fleet.scale.target"
	MetricFleetScaleDecisions     = "lotan.fleet.scale.decisions"
	MetricFleetWorkerRetries      = "lotan.fleet.worker.retries"
	MetricFleetWorkerRetryBackoff = "lotan.fleet.worker.retry.backoff_seconds"
	MetricFleetACPEvents          = "lotan.fleet.acp.events"
	MetricFleetACPDuration        = "lotan.fleet.acp.duration"
)
