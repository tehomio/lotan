import { randomBytes } from "node:crypto";
import { ROOT_CONTEXT, SpanStatusCode, type Attributes } from "@opentelemetry/api";
import * as A from "./attrs.ts";
import { AgyState, hash } from "./agy-state.ts";
import { journalManualTurn } from "./agy-manual.ts";
import { parseTraceparent, safeToken, type Position } from "./contract.ts";
import { parseResourceAttributes } from "./env.ts";
import { otlpFilePath, readOTLPFile } from "./otlpfile.ts";
import { createInstruments, createProviders, remoteParentContext, spanContextOf } from "./otel.ts";
import { readSnapshot } from "./read-snapshot.ts";
import { JournalTail } from "./sources.ts";
import { resolveEndpoints } from "./telemetry-config.ts";
import { PositionTracker } from "./tracker.ts";
import { isRecord } from "./usage.ts";

export const EVENT_NAMES = ["SessionStart", "PreInvocation", "PostInvocation", "PreToolUse", "PostToolUse", "Stop"] as const;
export type EventName = typeof EVENT_NAMES[number];
type HookResult = Record<string, unknown>;
const uuid = (v: unknown) => typeof v === "string" && /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(v) ? v.toLowerCase() : undefined;
const id = (v: unknown) => typeof v === "string" && /^[a-zA-Z0-9_.:-]{1,128}$/.test(v) ? v : undefined;
const number = (v: unknown) => typeof v === "number" && Number.isSafeInteger(v) && v >= 0 ? v : 0;
const conversationSpan = (conversation: string) => hash("conversation", conversation).slice(0, 16);

async function quotaNotice(): Promise<HookResult> {
  if (process.env.SHACHAR_AGY_QUOTA_NOTICE !== "1") return {};
  const snapshot = await readSnapshot(Date.now());
  if (typeof snapshot !== "object" || !snapshot?.antigravity) return {};
  const high = (keys: (keyof NonNullable<typeof snapshot.antigravity>)[]) => keys.some(key => {
    const window = snapshot.antigravity?.[key];
    return window && !window.stale && window.usedPercent >= 95;
  });
  const families = [high(["gemini-5h", "gemini-weekly"]) && "Gemini", high(["3p-5h", "3p-weekly"]) && "Claude"].filter(Boolean);
  if (!families.length) return {};
  return { injectSteps: [{ systemMessage: { systemMessage: "", metadata: {
    user_markdown: `Lotan quota notice: Antigravity ${families.join(" and ")} has a window at or above 95% used.`,
  } } }] };
}

export async function handleHook(event: EventName, input: unknown): Promise<HookResult> {
  if (!isRecord(input) || (input.hookEventName !== undefined && input.hookEventName !== event)) return {};
  const conversation = uuid(input.conversationId);
  if (!conversation) return {};
  const parent = uuid(input.parentConversationId);
  const root = uuid(input.rootConversationId) ?? parent ?? conversation;
  const child = root !== conversation || (parent !== undefined && parent !== conversation);
  // Only a static UI-only notice can influence hook output. No permissions or tool changes.
  const notice = event === "SessionStart" && !child ? quotaNotice().catch(() => ({})) : {};
  try { await emit(event, input, conversation, root, child, parent); } catch { /* ignore telemetry errors */ }
  return notice;
}

function schedulerPosition(path: string | undefined, now: number): Position | undefined {
  if (!path) return undefined;
  const tail = new JournalTail(path);
  const { reports } = tail.poll(now);
  // A fresh process cannot attribute against a partial fold. Bound tracker work as well as reads.
  if (!tail.caughtUp || reports.length > 4096) return undefined;
  const tracker = new PositionTracker();
  for (const report of reports) tracker.apply(report);
  const current = tracker.current();
  if (!current) return undefined;
  const workflow = safeToken(current.workflow), step = safeToken(current.step);
  if (workflow && step) return { workflow, step, round: current.round, arm: current.arm ?? undefined };
}

async function emit(event: EventName, input: Record<string, unknown>, conversation: string, root: string, child: boolean, parent?: string): Promise<void> {
  const now = Date.now();
  const env = process.env;
  const resolved = resolveEndpoints({ env, readOTLPFile: e => readOTLPFile(otlpFilePath(e)),
    localLogReport: () => {}, stderr: () => {}, now: Date.now, uid: process.getuid?.() });
  if (!resolved) return;
  const state = new AgyState();
  const inherited = parseTraceparent(env.TRACEPARENT);
  const traceId = inherited?.traceId ?? hash("agy-trace", root).slice(0, 32);
  const execution = id(input.executionId);
  const execKey = hash("execution", traceId, conversation, execution ?? "");
  const invokeKey = hash("invocation", execKey, number(input.invocationNum));
  const tool = isRecord(input.toolCall) ? input.toolCall : {};
  const toolId = id(tool.id);
  const toolKey = toolId === undefined ? undefined : hash("tool", traceId, conversation, toolId);
  const snapshotPosition = () => schedulerPosition(env.TEVEL_SCHEDULER_JOURNAL, now);
  if (event === "PreToolUse") {
    if (toolKey !== undefined) state.set(toolKey, now, snapshotPosition());
    return;
  }
  if (event === "PreInvocation") {
    const position = snapshotPosition();
    if (!state.get(execKey, now)) state.set(execKey, now, position);
    state.set(invokeKey, now, position);
    return;
  }
  const started = event === "PostInvocation" ? state.get(invokeKey, now)
    : event === "PostToolUse" ? (toolKey === undefined ? undefined : state.get(toolKey, now))
    : event === "Stop" ? state.get(execKey, now) : { time: now, position: snapshotPosition() };
  const position = started?.position;

  const { es, otlp, sink } = resolved;
  const namespace = A.resolveNamespace(env, otlp.namespace);
  const traceResource: Attributes = {
    ...A.canonicalAttributes(namespace, parseResourceAttributes(env.OTEL_RESOURCE_ATTRIBUTES)),
    [A.SERVICE_NAME_KEY]: A.SERVICE_NAME, [A.COMPONENT]: A.COMPONENT_AGENT, [A.HARNESS_NAME_KEY]: "agy",
  };
  const metricResource = { ...traceResource };
  delete metricResource[A.RUN_ID];
  delete metricResource[A.BEAD_ID];
  let spanId: string | undefined, rootTrace: string | undefined;
  const providers = createProviders({ traceResource, metricResource, signals: es.signals, ...sink,
    resourceAttributes: otlp.resourceAttributes, resourceAttributesAdd: otlp.resourceAttributesAdd,
    deltaMetrics: true, namespace, idGenerator: {
      generateSpanId: () => spanId ?? randomBytes(8).toString("hex"),
      generateTraceId: () => rootTrace ?? randomBytes(16).toString("hex"),
    } });
  try {
    const instruments = createInstruments(providers.meter);
    const operation = event === "PostToolUse" ? "execute_tool" : event === "PostInvocation" ? "invocation_loop" : "invoke_agent";
    const agent = safeToken(input.agentName) ?? "agy";
    const toolName = safeToken(tool.name) ?? "unknown";
    const model = safeToken(input.modelName) ?? undefined;
    const term = input.terminationReason;
    const outcome = term === "USER_CANCELED" ? "interrupted" : term === "ERROR" || (typeof input.error === "string" && input.error !== "") ? "error" : "ok";
    const metricAttrs: Attributes = { [A.GENAI_AGENT]: agent, [A.OUTCOME]: outcome, [A.GENAI_OPERATION]: operation };
    if (operation === "invocation_loop" && model) metricAttrs[A.GENAI_REQUEST_MODEL] = model;
    if (operation === "execute_tool") metricAttrs[A.GENAI_TOOL_NAME] = toolName;
    if (position) {
      metricAttrs[A.WORKFLOW] = position.workflow;
      metricAttrs[A.WORKFLOW_STEP] = position.step;
      metricAttrs[A.STEP_ROUND] = position.round;
    }
    const attrs: Attributes = { ...metricAttrs, "agy.hook.event": event };
    if (position?.arm) attrs[A.STEP_ARM] = position.arm;
    const anchor = conversationSpan(conversation);
    let context = remoteParentContext(traceId, execution ? execKey.slice(0, 16) : anchor);
    const start = started?.time;
    if (event === "SessionStart") {
      spanId = anchor;
      rootTrace = traceId;
      const upstream = parent && parent !== conversation ? parent : root !== conversation ? root : undefined;
      context = upstream ? remoteParentContext(traceId, conversationSpan(upstream))
        : inherited ? remoteParentContext(traceId, inherited.spanId) : ROOT_CONTEXT;
      if (child) instruments.subagentCalls.add(1, { ...metricAttrs, [A.AGENT_CHILD]: agent });
    } else if (event === "Stop") {
      if (execution) spanId = execKey.slice(0, 16);
      context = remoteParentContext(traceId, anchor);
      if (!execution) state.set(execKey, 0);
      instruments.invocations.add(1, metricAttrs);
    } else if (event === "PostInvocation") {
      // Native PostInvocation arrives after tools/permission checks, not at model completion.
      if (start !== undefined) providers.meter.createHistogram(A.M_INVOCATION_LOOP_DURATION, { unit: "s" })
        .record((now - start) / 1000, metricAttrs);
    } else {
      instruments.toolCalls.add(1, metricAttrs);
      if (start !== undefined) instruments.toolDuration.record((now - start) / 1000, metricAttrs);
    }
    if (start === undefined) attrs[A.SPAN_INCOMPLETE] = true;
    const span = providers.tracer.startSpan(event === "SessionStart" ? `conversation ${agent}`
      : `${operation} ${operation === "execute_tool" ? toolName : operation === "invocation_loop" ? model ?? "agy" : agent}`,
    { startTime: start ?? now, attributes: attrs }, context);
    if (outcome === "error") span.setStatus({ code: SpanStatusCode.ERROR });
    providers.logger.emit({ body: `agy.${event}`, attributes: attrs, context: spanContextOf(span), timestamp: now });
    span.end(now);
    spanId = rootTrace = undefined;
    const flush = () => providers.forceFlush(1500);
    if (event === "Stop" && !child) {
      await journalManualTurn(conversation, now, model, providers, instruments, outcome !== "ok").catch(() => {});
    }
    await flush();
  } finally {
    await providers.shutdown(100);
  }
}
