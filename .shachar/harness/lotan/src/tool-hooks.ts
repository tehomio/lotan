// Tool hooks of the harness telemetry adapter: execute_tool spans, tool metrics, the stuck-tool
// log, and the subagent bridge's tool_call/tool_execution_end entry points.
//
// HOOK ORDER (see adapter.ts): tool_execution_start -> tool_call -> (tool runs) ->
// tool_execution_end, so the execute_tool span started in toolStart exists when toolCall builds
// the subagent binding.
//
// AMBIGUITY 2 — ABORT DETECTION (decided): a call is "interrupted" iff the harness reports it as an
// error AND (ctx.signal?.aborted === true OR its first text content is exactly "Operation
// aborted"). Evidence: tool_execution_end carries only {toolCallId, toolName, result, isError}
// (agent-session.js:951-958). ctx.signal is the agent's active-run AbortController signal
// (runner.js:662-664 -> agent-session.js:2752 getSignal: () => this.agent.signal ->
// pi-agent-core agent.js:214-215 activeRun.abortController.signal), and activeRun is only cleared
// in finishRun() after the loop returns (agent.js:341-386), while tool_execution_end is awaited
// INSIDE the loop — so the signal state is observable, and is `aborted` after an abort, at
// tool_execution_end. A tool aborted mid-run reports its own error text (bash: "Command aborted",
// tools/bash.js:270-271), which only the signal identifies; a call aborted before it ran reports
// the synthetic "Operation aborted" result (agent-loop.js:430-437, :497-501, :519-523), which the
// text check identifies even if a later reader saw no signal. Reading ctx.signal can throw on a
// stale context (runner.js:488-491 assertActive); that counts as "no signal".
import { SpanStatusCode, type Attributes, type Context, type Span, type Tracer } from "@opentelemetry/api";
import { SeverityNumber } from "@opentelemetry/api-logs";
import type { HarnessContext } from "./adapter.ts";
import * as A from "./attrs.ts";
import { spanContextOf } from "./otel.ts";
import { agentName, rec, safeRefresh, spawnIdentity } from "./session.ts";
import type { CallData, Session, Snapshot } from "./session.ts";
import type { InFlightCall } from "./watchdog.ts";

/** tevel.tool.outcome / the tool.calls `outcome` attribute. */
export type ToolOutcome = "ok" | "error" | "interrupted" | "incomplete";

const LONG_RUNNING_ATTRS = [A.WORKFLOW, A.WORKFLOW_STEP, A.STEP_ROUND, A.STEP_ARM, A.BEAD_ID, A.EPIC_ID, A.EPIC_ROOT];

/** True when the harness reported the call as aborted (see header, ambiguity 2). */
export function isAborted(ev: { isError?: unknown; result?: unknown }, ctx: HarnessContext | undefined): boolean {
  if (ev.isError !== true) return false;
  try {
    if (ctx?.signal?.aborted === true) return true;
  } catch {
    // a stale context throws on access: no signal
  }
  const content = rec(ev.result).content;
  if (!Array.isArray(content)) return false;
  const first = rec(content[0]);
  return first.type === "text" && first.text === "Operation aborted";
}

function toolOutcome(e: Record<string, unknown>, ctx: HarnessContext | undefined): ToolOutcome {
  if (e.isError !== true) return "ok";
  return isAborted(e, ctx) ? "interrupted" : "error";
}

/** The watchdog's long-running callback: one WARN log record per stuck call. */
export function onLongRunning(s: Session, call: InFlightCall<CallData>, elapsedSeconds: number): void {
  if (s.providers === undefined) return;
  const snap = call.data.snap;
  const attributes: Attributes = {
    [A.GENAI_TOOL_NAME]: call.tool,
    [A.GENAI_TOOL_CALL_ID]: call.id,
    [A.TOOL_ELAPSED_SECONDS]: elapsedSeconds,
  };
  for (const k of LONG_RUNNING_ATTRS) {
    const v = snap.spanAttrs[k];
    if (v !== undefined) attributes[k] = v;
  }
  s.providers.logger.emit({
    timestamp: s.now(),
    severityNumber: SeverityNumber.WARN,
    severityText: "WARN",
    eventName: A.LOG_TOOL_LONG_RUNNING,
    body: A.LOG_TOOL_LONG_RUNNING,
    attributes,
    context: call.data.span !== undefined ? spanContextOf(call.data.span) : undefined,
  });
}

/** Ends a call's execute_tool span (when it has one) and records tool.calls / tool.duration. */
export function endTool(s: Session, call: InFlightCall<CallData>, outcome: ToolOutcome, endTime: number): void {
  const span = call.data.span;
  if (span !== undefined) {
    span.setAttribute(A.TOOL_OUTCOME, outcome);
    if (call.longRunning) span.setAttribute(A.TOOL_LONG_RUNNING, true);
    if (outcome === "incomplete") span.setAttribute(A.SPAN_INCOMPLETE, true);
    if (outcome === "error") span.setStatus({ code: SpanStatusCode.ERROR });
    span.end(endTime);
    s.toolSpans.delete(call.id);
  }
  if (s.instruments === undefined) return;
  const m = call.data.snap.metricAttrs;
  s.instruments.toolCalls.add(1, {
    [A.GENAI_AGENT]: call.agent,
    [A.GENAI_TOOL_NAME]: call.tool,
    [A.OUTCOME]: outcome,
    ...m,
  });
  s.instruments.toolDuration.record(Math.max(0, endTime - call.start) / 1000, {
    [A.GENAI_AGENT]: call.agent,
    [A.GENAI_TOOL_NAME]: call.tool,
    ...m,
  });
}

function argumentsBytes(args: unknown): number | undefined {
  try {
    return Buffer.byteLength(JSON.stringify(args ?? null) ?? "null", "utf8");
  } catch {
    return undefined;
  }
}

/** A nested tool call hangs under its parent tool's span; any other under the snapshot parent. */
function toolParent(s: Session, parentId: unknown, snap: Snapshot): Context | undefined {
  const nested = typeof parentId === "string" ? s.toolSpans.get(parentId) : undefined;
  return nested !== undefined ? spanContextOf(nested) : snap.parentCtx;
}

function startToolSpan(
  s: Session,
  tracer: Tracer,
  call: { id: string; tool: string; argsBytes: number | undefined },
  snap: Snapshot,
  parent: Context,
): Span {
  const attrs: Attributes = {
    [A.GENAI_OPERATION]: "execute_tool",
    [A.GENAI_TOOL_NAME]: call.tool,
    [A.GENAI_TOOL_CALL_ID]: call.id,
    ...snap.spanAttrs,
  };
  if (call.argsBytes !== undefined) attrs[A.TOOL_ARGUMENTS_BYTES] = call.argsBytes;
  const span = tracer.startSpan(`execute_tool ${call.tool}`, { startTime: s.now(), attributes: attrs }, parent);
  s.toolSpans.set(call.id, span);
  return span;
}

export async function toolStart(s: Session, ev: unknown): Promise<void> {
  const providers = s.providers;
  const watchdog = s.watchdog;
  if (providers === undefined || watchdog === undefined) return;
  const e = rec(ev);
  const id = typeof e.toolCallId === "string" ? e.toolCallId : undefined;
  const tool = typeof e.toolName === "string" ? e.toolName : "unknown";
  if (id === undefined) return;
  const snap = await safeRefresh(s, s.manualJournal === undefined ? undefined : {
    after: (journal, time) => journal.questionStart(id, tool, time),
  });
  const argsBytes = argumentsBytes(e.args);
  const parent = toolParent(s, e.parentToolCallId, snap);
  const span = parent === undefined ? undefined : startToolSpan(s, providers.tracer, { id, tool, argsBytes }, snap, parent);
  watchdog.begin(id, agentName(s), tool, { span, snap });
}

/** The very object (never a copy: the bridge mutates it in place), when it is a plain object. */
function plainObject(v: unknown): Record<string, unknown> | undefined {
  return typeof v === "object" && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
}

export function toolCall(s: Session, ev: unknown): Promise<void> | void {
  if (s.bridge === undefined || s.watchdog === undefined) return;
  const e = rec(ev);
  if (typeof e.toolName !== "string" || typeof e.toolCallId !== "string") return;
  const input = plainObject(e.input);
  if (input === undefined) return;
  const call = s.watchdog.inFlight().find((c) => c.id === e.toolCallId);
  const snap = call?.data.snap ?? s.last;
  const result: unknown = s.bridge.onToolCall(
    { toolName: e.toolName, toolCallId: e.toolCallId, input },
    {
      toolSpan: call?.data.span,
      position: snap.position,
      identity: spawnIdentity(s, snap.ident),
      spanAttrs: snap.spanAttrs,
      metricAttrs: snap.metricAttrs,
    },
  );
  if (result instanceof Promise) return result.then(() => undefined);
}

export async function toolEnd(s: Session, ev: unknown, ctx: HarnessContext | undefined): Promise<void> {
  if (s.watchdog === undefined) return;
  const e = rec(ev);
  const id = e.toolCallId;
  if (typeof id !== "string") return;
  const call = s.watchdog.end(id);
  if (call !== undefined) endTool(s, call, toolOutcome(e, ctx), s.now());
  s.rollup.addToolCall();
  s.bridge?.onToolEnd({
    toolName: typeof e.toolName === "string" ? e.toolName : "",
    toolCallId: id,
    result: e.result,
    isError: e.isError === true,
  });
  await safeRefresh(s, s.manualJournal === undefined ? undefined : {
    before: (journal, time) => journal.questionEnd(id, time),
  });
}
