// Attribute key and metric name constants for the harness telemetry adapter.
// Values match exactly internal/telemetry/attrs.go.

// Component constants
export const HARNESS_NAME = "pi";
export const BINDING_NAMESPACE = "tevel-telemetry/1";
export const SUBAGENT_TOOL = "subagent";
export const SERVICE_NAME = "shachar";
export const COMPONENT_AGENT = "agent";

/** Byte cap (UTF-8) for every short free-form string the adapter accepts (persona, model, version...). */
export const MAX_STR_BYTES = 128;

// Attribute keys for resource, span and metric attributes
export const SERVICE_NAME_KEY = "service.name";
export const COMPONENT = "tevel.component";
export const SHACHAR_VERSION = "tevel.shachar.version";
export const BEAD_ID = "tevel.bead.id";
export const RUN_ID = "tevel.run.id";
export const DOMAIN = "tevel.domain"; // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
export const EPIC_ID = "tevel.epic.id";
export const EPIC_ROOT = "tevel.epic.root";
export const DRAIN_EPIC = "tevel.drain.epic";

// Workflow and step attributes
export const WORKFLOW = "tevel.workflow";
export const WORKFLOW_STEP = "tevel.workflow.step";
export const WORKFLOW_MOLECULE = "tevel.workflow.molecule";
export const WORKFLOW_PARENT_STEP = "tevel.workflow.parent_step";
export const WORKFLOW_STEPS = "tevel.workflow.steps";
export const WORKFLOW_ORIGIN = "tevel.workflow.origin";
export const WORKFLOW_OUTCOME = "tevel.workflow.outcome";

// Step attributes
export const STEP_ROUND = "tevel.step.round";
export const STEP_BEAD = "tevel.step.bead";
export const STEP_ARM = "tevel.step.arm";

// Harness attributes
export const HARNESS_NAME_KEY = "tevel.harness.name";
export const HARNESS_VERSION = "tevel.harness.version";

// Span attributes
export const SPAN_INCOMPLETE = "tevel.span.incomplete";

// Tool attributes
export const TOOL_LONG_RUNNING = "tevel.tool.long_running";
export const TOOL_ELAPSED_SECONDS = "tevel.tool.elapsed_seconds";
export const TOOL_OUTCOME = "tevel.tool.outcome";
export const TOOL_ARGUMENTS_BYTES = "tevel.tool.arguments_bytes";

// Usage attributes
export const USAGE_TOTAL_INPUT = "tevel.usage.total_input_tokens";
export const USAGE_TOTAL_OUTPUT = "tevel.usage.total_output_tokens";
export const USAGE_REASONING = "tevel.usage.reasoning_tokens";

// Request attributes
export const REQUEST_EFFORT = "tevel.request.effort";

// Agent attributes
export const AGENT_DEPTH = "tevel.agent.depth";
export const AGENT_TOOL_CALLS = "tevel.agent.tool_calls";
export const AGENT_SUBAGENT_CALLS = "tevel.agent.subagent_calls";
export const AGENT_CHILD = "tevel.agent.child";
export const AGENT_DEGRADED = "tevel.agent.degraded";

// General outcome attribute
export const OUTCOME = "outcome";

// OpenTelemetry semantic convention attributes
export const GENAI_OPERATION = "gen_ai.operation.name";
export const GENAI_AGENT = "gen_ai.agent.name";
export const GENAI_PROVIDER = "gen_ai.provider.name";
export const GENAI_REQUEST_MODEL = "gen_ai.request.model";
export const GENAI_RESPONSE_MODEL = "gen_ai.response.model";
export const GENAI_TOKEN_TYPE = "gen_ai.token.type";
export const GENAI_TOOL_NAME = "gen_ai.tool.name";
export const GENAI_TOOL_CALL_ID = "gen_ai.tool.call.id";
export const GENAI_USAGE_INPUT = "gen_ai.usage.input_tokens";
export const GENAI_USAGE_OUTPUT = "gen_ai.usage.output_tokens";
export const GENAI_USAGE_CACHE_READ = "gen_ai.usage.cache_read.input_tokens";
export const GENAI_USAGE_CACHE_CREATION = "gen_ai.usage.cache_creation.input_tokens";

// Metric names
export const M_TOKEN_USAGE = "gen_ai.client.token.usage";
export const M_OPERATION_DURATION = "gen_ai.client.operation.duration";
export const M_INVOCATION_LOOP_DURATION = "tevel.agent.invocation_loop.duration";
export const M_TOOL_CALLS = "tevel.agent.tool.calls";
export const M_TOOL_DURATION = "tevel.agent.tool.duration";
export const M_SUBAGENT_CALLS = "tevel.agent.subagent.calls";
export const M_INVOCATIONS = "tevel.agent.invocations";
export const M_TOOL_IN_FLIGHT = "tevel.agent.tool.in_flight_seconds";
export const M_WORKFLOW_DURATION = "tevel.workflow.duration";
export const M_STEP_DURATION = "tevel.run.step.duration";
export const M_STEP_ROUNDS = "tevel.run.step.rounds";

// Log constants
export const LOG_TOOL_LONG_RUNNING = "tool.long_running";
