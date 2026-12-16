// Attribute key and metric name constants for the harness telemetry adapter.
// Values match exactly internal/telemetry/attrs.go.

// Component constants
export const HARNESS_NAME = "pi";
/** The PI_SUBAGENT_EXTENSION_BINDINGS key a parent writes and a child reads. */
export const BINDING_NAMESPACE = "lotan-telemetry/1";
export const SUBAGENT_TOOL = "subagent";
export const SERVICE_NAME = "lotan";
export const COMPONENT_AGENT = "agent";

/** Byte cap (UTF-8) for every short free-form string the adapter accepts (persona, model, version...). */
export const MAX_STR_BYTES = 128;

// Attribute keys for resource, span and metric attributes
export const SERVICE_NAME_KEY = "service.name";
export const COMPONENT = "lotan.component";
export const LOTAN_VERSION = "lotan.version";
export const BEAD_ID = "lotan.bead.id";
export const RUN_ID = "lotan.run.id";
export const DOMAIN = "lotan.domain"; // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
export const EPIC_ID = "lotan.epic.id";
export const EPIC_ROOT = "lotan.epic.root";
export const DRAIN_EPIC = "lotan.drain.epic";

// Workflow and step attributes
export const WORKFLOW = "lotan.workflow";
export const WORKFLOW_STEP = "lotan.workflow.step";
export const WORKFLOW_MOLECULE = "lotan.workflow.molecule";
export const WORKFLOW_PARENT_STEP = "lotan.workflow.parent_step";
export const WORKFLOW_STEPS = "lotan.workflow.steps";
export const WORKFLOW_ORIGIN = "lotan.workflow.origin";
export const WORKFLOW_OUTCOME = "lotan.workflow.outcome";

// Step attributes
export const STEP_ROUND = "lotan.step.round";
export const STEP_BEAD = "lotan.step.bead";
export const STEP_ARM = "lotan.step.arm";

// Harness attributes
export const HARNESS_NAME_KEY = "lotan.harness.name";
export const HARNESS_VERSION = "lotan.harness.version";

// Span attributes
export const SPAN_INCOMPLETE = "lotan.span.incomplete";

// Tool attributes
export const TOOL_LONG_RUNNING = "lotan.tool.long_running";
export const TOOL_ELAPSED_SECONDS = "lotan.tool.elapsed_seconds";
export const TOOL_OUTCOME = "lotan.tool.outcome";
export const TOOL_ARGUMENTS_BYTES = "lotan.tool.arguments_bytes";

// Usage attributes
export const USAGE_TOTAL_INPUT = "lotan.usage.total_input_tokens";
export const USAGE_TOTAL_OUTPUT = "lotan.usage.total_output_tokens";
export const USAGE_REASONING = "lotan.usage.reasoning_tokens";

// Request attributes
export const REQUEST_EFFORT = "lotan.request.effort";

// Agent attributes
export const AGENT_DEPTH = "lotan.agent.depth";
export const AGENT_TOOL_CALLS = "lotan.agent.tool_calls";
export const AGENT_SUBAGENT_CALLS = "lotan.agent.subagent_calls";
export const AGENT_CHILD = "lotan.agent.child";
export const AGENT_DEGRADED = "lotan.agent.degraded";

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
export const M_INVOCATION_LOOP_DURATION = "lotan.agent.invocation_loop.duration";
export const M_TOOL_CALLS = "lotan.agent.tool.calls";
export const M_TOOL_DURATION = "lotan.agent.tool.duration";
export const M_SUBAGENT_CALLS = "lotan.agent.subagent.calls";
export const M_INVOCATIONS = "lotan.agent.invocations";
export const M_TOOL_IN_FLIGHT = "lotan.agent.tool.in_flight_seconds";
export const M_WORKFLOW_DURATION = "lotan.workflow.duration";
export const M_STEP_DURATION = "lotan.run.step.duration";
export const M_STEP_ROUNDS = "lotan.run.step.rounds";

// Log constants
export const LOG_TOOL_LONG_RUNNING = "tool.long_running";

/** The service.namespace resource value. */
export const SERVICE_NAMESPACE_KEY = "service.namespace";
export const SERVICE_NAMESPACE = "lotan";
