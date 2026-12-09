package telemetry

import "go.opentelemetry.io/otel/attribute"

// Resource and identity attribute keys.
const (
	AttrServiceName       attribute.Key = "service.name"
	AttrServiceVersion    attribute.Key = "service.version"
	AttrServiceNamespace  attribute.Key = "service.namespace"
	AttrServiceInstanceID attribute.Key = "service.instance.id"
	AttrComponent         attribute.Key = "tevel.component"
	AttrShacharVersion    attribute.Key = "tevel.shachar.version"
	AttrBeadID            attribute.Key = "tevel.bead.id"
	AttrRunID             attribute.Key = "tevel.run.id"
	AttrEpicID            attribute.Key = "tevel.epic.id"
	AttrEpicRoot          attribute.Key = "tevel.epic.root"
)

// Workflow attribute keys.
const (
	AttrWorkflow           attribute.Key = "tevel.workflow"
	AttrWorkflowStep       attribute.Key = "tevel.workflow.step"
	AttrWorkflowMolecule   attribute.Key = "tevel.workflow.molecule"
	AttrWorkflowParentStep attribute.Key = "tevel.workflow.parent_step"
	AttrWorkflowSteps      attribute.Key = "tevel.workflow.steps"
	AttrWorkflowOrigin     attribute.Key = "tevel.workflow.origin"
	AttrWorkflowOutcome    attribute.Key = "tevel.workflow.outcome"
	// AttrWorkflowPhase is the workflow phase (intake, plan, implement, review,
	// ship, deploy, close or unknown) of a run-end phase or token point.
	AttrWorkflowPhase attribute.Key = "tevel.workflow.phase"
)

// Run-end metric attribute keys (runend.go). Each takes values from a closed set.
const (
	// AttrConfigFingerprint is a run's composite12 config fingerprint: 12
	// lowercase hex digits, else unknown.
	AttrConfigFingerprint attribute.Key = "tevel.config.fingerprint"
	// AttrRunTimeClass is the run-time class of a tevel.run.time point.
	AttrRunTimeClass attribute.Key = "tevel.run.time.class"
	// AttrTokenType is the token type of a tevel.run.tokens point.
	AttrTokenType attribute.Key = "tevel.token.type"
	// AttrReviewSeverity is the severity of a tevel.run.review.findings point.
	AttrReviewSeverity attribute.Key = "tevel.review.severity"
)

// AttrBuildLane is the Build lane (fleet or direct) of a run.summary.
const AttrBuildLane attribute.Key = "tevel.build.lane"

// Step attribute keys.
const (
	AttrStepRound         attribute.Key = "tevel.step.round"
	AttrStepBead          attribute.Key = "tevel.step.bead"
	AttrStepArm           attribute.Key = "tevel.step.arm"
	AttrStepSubagentCalls attribute.Key = "tevel.step.subagent_calls"
)

// Harness and focus attribute keys.
const (
	AttrHarnessName    attribute.Key = "tevel.harness.name"
	AttrHarnessVersion attribute.Key = "tevel.harness.version"
	AttrFocusEpic      attribute.Key = "tevel.focus.epic"
	AttrFocusOutcome   attribute.Key = "tevel.focus.outcome"
)

// Span and session attribute keys.
const (
	AttrSpanIncomplete       attribute.Key = "tevel.span.incomplete"
	AttrSessionOutcome       attribute.Key = "tevel.session.outcome"
	AttrSessionReleaseReason attribute.Key = "tevel.session.release_reason"
)

// Run attribute keys.
const (
	AttrRunResult    attribute.Key = "tevel.run.result"
	AttrRunBlockedBy attribute.Key = "tevel.run.blocked_by"
	AttrRunExitCode  attribute.Key = "tevel.run.exit_code"
	AttrRunState     attribute.Key = "tevel.run.state"
	AttrRunPRNumber  attribute.Key = "tevel.run.pr.number"
	AttrRunPRState   attribute.Key = "tevel.run.pr.state"
	AttrRunPRCI      attribute.Key = "tevel.run.pr.ci"
	AttrRunTruncated attribute.Key = "tevel.run.truncated"
)

// Run incident attribute keys.
const (
	AttrRunIncidentsLost        attribute.Key = "tevel.run.incidents.lost"
	AttrRunIncidentsRevives     attribute.Key = "tevel.run.incidents.revives"
	AttrRunIncidentsStalls      attribute.Key = "tevel.run.incidents.stalls"
	AttrRunIncidentsBlocks      attribute.Key = "tevel.run.incidents.blocks"
	AttrRunIncidentsExhaustions attribute.Key = "tevel.run.incidents.exhaustions"
	AttrRunIncidentsBriefs      attribute.Key = "tevel.run.incidents.briefs"
	AttrRunIncidentsPhases      attribute.Key = "tevel.run.incidents.phases"
	AttrRunIncidentsQuestions   attribute.Key = "tevel.run.incidents.questions"
	AttrRunIncidentsPRUpdates   attribute.Key = "tevel.run.incidents.pr_updates"
)

// Tool attribute keys.
const (
	AttrToolLongRunning    attribute.Key = "tevel.tool.long_running"
	AttrToolElapsedSeconds attribute.Key = "tevel.tool.elapsed_seconds"
	AttrToolOutcome        attribute.Key = "tevel.tool.outcome"
	AttrToolArgumentsBytes attribute.Key = "tevel.tool.arguments_bytes"
)

// Usage and request attribute keys.
const (
	AttrUsageTotalInputTokens  attribute.Key = "tevel.usage.total_input_tokens"
	AttrUsageTotalOutputTokens attribute.Key = "tevel.usage.total_output_tokens"
	AttrUsageReasoningTokens   attribute.Key = "tevel.usage.reasoning_tokens"
	AttrAgyBucket              attribute.Key = "tevel.antigravity.bucket"
	AttrUsageWindow            attribute.Key = "tevel.usage.window"
	AttrUsageAccount           attribute.Key = "tevel.usage.account"
	AttrUsageState             attribute.Key = "tevel.usage.state"
	// AttrUsageProvider is the provider auth key a subscription account pools
	// under (anthropic-account-N pools under anthropic); carried on
	// tevel.subscription.usage_ratio and tevel.subscription.account_state.
	AttrUsageProvider attribute.Key = "tevel.usage.provider"
	AttrRequestEffort attribute.Key = "tevel.request.effort"
)

// Agent attribute keys.
const (
	AttrAgentDepth         attribute.Key = "tevel.agent.depth"
	AttrAgentToolCalls     attribute.Key = "tevel.agent.tool_calls"
	AttrAgentSubagentCalls attribute.Key = "tevel.agent.subagent_calls"
	AttrAgentChild         attribute.Key = "tevel.agent.child"
	AttrAgentDegraded      attribute.Key = "tevel.agent.degraded"
)

// Wait and worker attribute keys.
const (
	AttrWaitKind    attribute.Key = "tevel.wait.kind"
	AttrWorkerPID   attribute.Key = "tevel.worker.pid"
	AttrWorkerSpawn attribute.Key = "tevel.worker.spawn"
)

// Tick attribute keys.
const (
	AttrTickReaped   attribute.Key = "tevel.tick.reaped"
	AttrTickReleased attribute.Key = "tevel.tick.released"
	AttrTickRevived  attribute.Key = "tevel.tick.revived"
	AttrTickSpawned  attribute.Key = "tevel.tick.spawned"
)

// Journal and outcome attribute keys.
const (
	AttrJournalSeq   attribute.Key = "tevel.journal.seq"
	AttrJournalActor attribute.Key = "tevel.journal.actor"
	AttrJournalEvent attribute.Key = "tevel.journal.event"
	AttrOutcome      attribute.Key = "outcome"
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
const JournalDataPrefix = "tevel.journal.data."

// Values of the tevel.component resource attribute.
const (
	ComponentScheduler = "scheduler"
	ComponentCLI       = "cli"
	ComponentWorker    = "worker"
	ComponentAgent     = "agent"
)

// Agent metric names.
const (
	MetricGenAIClientTokenUsage        = "gen_ai.client.token.usage"
	MetricGenAIClientOperationDuration = "gen_ai.client.operation.duration"
	MetricAgentToolCalls               = "tevel.agent.tool.calls"
	MetricAgentToolDuration            = "tevel.agent.tool.duration"
	MetricAgentSubagentCalls           = "tevel.agent.subagent.calls"
	MetricAgentInvocations             = "tevel.agent.invocations"
	MetricAgentToolInFlightSeconds     = "tevel.agent.tool.in_flight_seconds"
)

// Aggregate metric names.
const (
	MetricWorkflowDuration = "tevel.workflow.duration"
	MetricRunStepDuration  = "tevel.run.step.duration"
	MetricRunStepRounds    = "tevel.run.step.rounds"
	MetricRunStepSubagents = "tevel.run.step.subagents"
	MetricRunWaitDuration  = "tevel.run.wait.duration"
	MetricRunExhaustions   = "tevel.run.exhaustions"
	MetricRunStalls        = "tevel.run.stalls"
	MetricRunWallClock     = "tevel.run.wall_clock"
	MetricRunDuration      = "tevel.run.duration"
	MetricFocusDuration    = "tevel.focus.duration"
)

// Run-end metric names (runend.go), recorded once per finished run.
const (
	MetricRunRecords        = "tevel.run.records"
	MetricRunTime           = "tevel.run.time"
	MetricRunPhaseActive    = "tevel.run.phase.active"
	MetricRunTokens         = "tevel.run.tokens"
	MetricRunReviewFindings = "tevel.run.review.findings"
)

// Host, scheduler and subscription metric names.
const (
	MetricHostMemoryAvailableMB       = "tevel.host.memory.available_mb"
	MetricHostMemoryTotalMB           = "tevel.host.memory.total_mb"
	MetricHostMemoryPressureSomeAvg10 = "tevel.host.memory.pressure.some_avg10"
	MetricHostMemoryPressureFullAvg10 = "tevel.host.memory.pressure.full_avg10"
	MetricSchedulerCandidates         = "tevel.scheduler.candidates"
	MetricAgyAdmissionHold            = "tevel.antigravity.admission_hold"
	MetricAgyProbeHealthy             = "tevel.antigravity.probe_healthy"
	MetricAgyUsageRatio               = "tevel.antigravity.usage_ratio"
	MetricSubscriptionUsageRatio      = "tevel.subscription.usage_ratio"
	MetricSubscriptionAccountState    = "tevel.subscription.account_state"
)

// Live metric names.
const (
	MetricRunActive         = "tevel.run.active"
	MetricRunStepAgeSeconds = "tevel.run.step.age_seconds"
	MetricRunStepRound      = "tevel.run.step.round"
	MetricRunIdleSeconds    = "tevel.run.idle_seconds"
	MetricFocusActive       = "tevel.focus.active"
	MetricFocusAgeSeconds   = "tevel.focus.age_seconds"
)
