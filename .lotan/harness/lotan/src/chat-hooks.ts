// Chat hooks of the harness telemetry adapter: the persona fallback from the system prompt, and
// one `chat` span plus the gen_ai token/duration metrics per assistant message carrying usage.
import { SpanStatusCode, type Attributes, type Tracer } from "@opentelemetry/api";
import type { HarnessContext } from "./adapter.ts";
import * as A from "./attrs.ts";
import type { Instruments } from "./otel.ts";
import { agentName, rec, safeRefresh, short } from "./session.ts";
import type { Position } from "./contract.ts";
import type { Session, Snapshot } from "./session.ts";
import { normalizeUsage, reportedTokenFields } from "./usage.ts";
import type { TokenUsage } from "./usage.ts";

// The persona charset is ASCII, so the character bound is the MAX_STR_BYTES byte bound.
const ACTIVE_AGENT = new RegExp(`<active_agent name="([A-Za-z0-9._-]{1,${A.MAX_STR_BYTES}})"/>`);

interface Chat {
  usage: TokenUsage;
  /** Reasoning tokens are reported (non-zero, or explicitly present in the raw usage). */
  withReasoning: boolean;
  provider?: string;
  requestModel?: string;
  responseModel?: string;
  effort?: string;
}

/** A subagent without a bound persona takes it from the pi-subagents system prompt marker. */
export function beforeAgentStart(s: Session, ev: unknown): void {
  if (s.mode.kind !== "subagent" || s.persona !== undefined) return;
  const sp = rec(ev).systemPrompt;
  if (typeof sp !== "string") return;
  const m = ACTIVE_AGENT.exec(sp);
  if (m !== null) s.persona = m[1];
}

export function messageStart(s: Session, ev: unknown): void {
  if (rec(rec(ev).message).role === "assistant") s.chatStart = s.now();
}

// Reading ctx.thinkingLevel can throw on a stale context: no effort then.
function contextEffort(ctx: HarnessContext | undefined): string | undefined {
  try {
    return short(ctx?.thinkingLevel);
  } catch {
    return undefined;
  }
}

function chatOf(msg: Record<string, unknown>, ctx: HarnessContext | undefined): Chat {
  const rawUsage = rec(msg.usage);
  const usage = normalizeUsage(rawUsage);
  const ctxEffort = contextEffort(ctx);
  const requestModel = short(msg.model);
  return {
    usage,
    withReasoning: usage.reasoning > 0 || typeof rawUsage.reasoning === "number",
    provider: short(msg.provider),
    requestModel,
    responseModel: short(msg.responseModel) ?? requestModel,
    effort: short(msg.thinkingLevel) ?? ctxEffort,
  };
}

/** The chat span starts at message_start, else the message timestamp, else now. */
function chatStartTime(s: Session, ts: unknown): number {
  if (s.chatStart !== undefined) return s.chatStart;
  return typeof ts === "number" && Number.isFinite(ts) ? ts : s.now();
}

function chatSpanAttrs(c: Chat, snap: Snapshot): Attributes {
  const attrs: Attributes = {
    [A.GENAI_OPERATION]: "chat",
    [A.GENAI_USAGE_INPUT]: c.usage.input,
    [A.GENAI_USAGE_OUTPUT]: c.usage.output,
    [A.GENAI_USAGE_CACHE_READ]: c.usage.cacheRead,
    [A.GENAI_USAGE_CACHE_CREATION]: c.usage.cacheWrite,
    ...snap.spanAttrs,
  };
  if (c.provider !== undefined) attrs[A.GENAI_PROVIDER] = c.provider;
  if (c.requestModel !== undefined) attrs[A.GENAI_REQUEST_MODEL] = c.requestModel;
  if (c.responseModel !== undefined) attrs[A.GENAI_RESPONSE_MODEL] = c.responseModel;
  if (c.withReasoning) attrs[A.USAGE_REASONING] = c.usage.reasoning;
  if (c.effort !== undefined) attrs[A.REQUEST_EFFORT] = c.effort;
  return attrs;
}

function recordChatSpan(tracer: Tracer, c: Chat, snap: Snapshot, times: { start: number; end: number }, failed: boolean): void {
  const span = tracer.startSpan(
    c.requestModel !== undefined ? `chat ${c.requestModel}` : "chat",
    { startTime: times.start, attributes: chatSpanAttrs(c, snap) },
    snap.parentCtx,
  );
  if (failed) span.setStatus({ code: SpanStatusCode.ERROR });
  span.end(times.end);
}

function recordChatMetrics(ins: Instruments, agent: string, c: Chat, snap: Snapshot, seconds: number): void {
  const common: Attributes = { [A.GENAI_AGENT]: agent };
  if (c.requestModel !== undefined) common[A.GENAI_REQUEST_MODEL] = c.requestModel;
  if (c.provider !== undefined) common[A.GENAI_PROVIDER] = c.provider;
  if (c.effort !== undefined) common[A.REQUEST_EFFORT] = c.effort;
  const types: [string, number][] = [
    ["input", c.usage.input],
    ["output", c.usage.output],
    ["cache_read", c.usage.cacheRead],
    ["cache_write", c.usage.cacheWrite],
  ];
  if (c.withReasoning) types.push(["reasoning", c.usage.reasoning]);
  for (const [type, n] of types) {
    ins.tokenUsage.record(n, { [A.GENAI_TOKEN_TYPE]: type, ...common, ...snap.metricAttrs });
  }
  ins.operationDuration.record(seconds, { ...common, ...snap.metricAttrs });
}

async function refreshAfterChat(s: Session, c: Chat, msg: Record<string, unknown>, hasUsage: boolean): Promise<Snapshot> {
  const record = (position?: Position) => s.rollup.addChat(
    c.usage,
    { provider: c.provider, requestModel: c.requestModel, responseModel: c.responseModel, effort: c.effort },
    position,
    reportedTokenFields(msg.usage),
  );
  let recorded = false;
  const snap = await safeRefresh(s, s.manualJournal === undefined ? undefined : {
    before: (journal) => {
      // The just-ended chat precedes any position lines this hook observes. Do this on the
      // position queue so already queued reports still take effect before the chat.
      if (hasUsage) {
        record(s.manual?.currentIdentity().position);
        recorded = true;
      }
      journal.observeChat({ provider: c.provider, requestModel: c.requestModel, effort: c.effort, tier: short(msg.tier) });
    },
  });
  if (hasUsage && !recorded) record(snap.position);
  return snap;
}

export async function messageEnd(s: Session, ev: unknown, ctx: HarnessContext | undefined): Promise<void> {
  const msg = rec(rec(ev).message);
  if (msg.role !== "assistant") {
    if (s.manualJournal !== undefined) await safeRefresh(s);
    return;
  }
  const hasUsage = msg.usage !== undefined && msg.usage !== null;
  if (!hasUsage) {
    if (s.manualJournal !== undefined) await refreshAfterChat(s, chatOf(msg, ctx), msg, false);
    return;
  }
  const providers = s.providers;
  const instruments = s.instruments;
  if (providers === undefined || instruments === undefined) return;
  const c = chatOf(msg, ctx);
  const snap = await refreshAfterChat(s, c, msg, true);
  const start = chatStartTime(s, msg.timestamp);
  s.chatStart = undefined;
  const end = s.now();
  s.lastStopReason = typeof msg.stopReason === "string" ? msg.stopReason : undefined;
  if (snap.parentCtx !== undefined) recordChatSpan(providers.tracer, c, snap, { start, end }, msg.stopReason === "error");
  recordChatMetrics(instruments, agentName(s), c, snap, Math.max(0, end - start) / 1000);
}
