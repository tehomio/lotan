// session_shutdown for the harness telemetry adapter: the ordered, exactly-once teardown. Every
// step swallows its own errors so a failing step never skips the ones after it:
//   1. stop the watchdog; end every in-flight tool call "incomplete"
//   2. drain the subagent sinks
//   3. take the final snapshot (reads the last position lines), THEN close the manual tracker —
//      in that order, so the invocations point keeps the identity that was current; start
//      closing manual journals and handing them off
//   4. subagent: end this agent's invoke_agent span; append the parent's sink line
//   5. record tevel.agent.invocations
//   6. depth 0: write the R6 usage file
//   7. manual: remove the position file and its environment variable
//   8. remove the sink files we created; flush and shut the providers down within the budget
import type { Attributes } from "@opentelemetry/api";
import * as A from "./attrs.ts";
import type { Binding } from "./env.ts";
import { agentName, safeRefresh, str } from "./session.ts";
import type { Session, Snapshot } from "./session.ts";
import { removePositionFile } from "./sources.ts";
import { endTool } from "./tool-hooks.ts";
import { appendSinkLine, writeUsageFileAtomic } from "./usage-io.ts";

async function step(fn: () => unknown): Promise<void> {
  try {
    await fn();
  } catch {
    // every shutdown step swallows its errors
  }
}

function endInFlight(s: Session): void {
  const t = s.now();
  for (const call of s.watchdog?.inFlight() ?? []) {
    s.watchdog?.end(call.id);
    endTool(s, call, "incomplete", t);
  }
}

function invokeSpanAttrs(s: Session, snap: Snapshot): Attributes {
  const r = s.rollup;
  const line = r.toSinkLine(agentName(s));
  const own = r.own();
  const attrs: Attributes = {
    ...snap.spanAttrs,
    [A.GENAI_OPERATION]: "invoke_agent",
    [A.GENAI_AGENT]: agentName(s),
    [A.GENAI_USAGE_INPUT]: own.input,
    [A.GENAI_USAGE_OUTPUT]: own.output,
    [A.GENAI_USAGE_CACHE_READ]: own.cacheRead,
    [A.GENAI_USAGE_CACHE_CREATION]: own.cacheWrite,
    [A.USAGE_TOTAL_INPUT]: r.totalInput(),
    [A.USAGE_TOTAL_OUTPUT]: r.totalOutput(),
    [A.AGENT_DEPTH]: s.depth,
    [A.AGENT_TOOL_CALLS]: r.toolCalls,
    [A.AGENT_SUBAGENT_CALLS]: r.subagentCalls,
  };
  if (line.request_model !== "") attrs[A.GENAI_REQUEST_MODEL] = line.request_model;
  if (line.response_model !== "") attrs[A.GENAI_RESPONSE_MODEL] = line.response_model;
  if (line.provider !== "") attrs[A.GENAI_PROVIDER] = line.provider;
  if (line.effort !== "") attrs[A.REQUEST_EFFORT] = line.effort;
  return attrs;
}

async function finishSubagent(s: Session, b: Binding, snap: Snapshot): Promise<void> {
  await step(() => {
    const span = s.invokeSpan;
    if (span === undefined) return;
    const attrs = invokeSpanAttrs(s, snap);
    span.updateName(`invoke_agent ${agentName(s)}`);
    span.setAttributes(attrs);
    span.end(s.now());
  });
  await step(() => {
    if (b.usage_sink !== undefined) appendSinkLine(b.usage_sink, s.rollup.toSinkLine(agentName(s)));
  });
}

function invocationOutcome(stopReason: string | undefined): "ok" | "error" | "interrupted" {
  if (stopReason === "error") return "error";
  return stopReason === "aborted" ? "interrupted" : "ok";
}

function recordInvocation(s: Session, snap: Snapshot): void {
  s.instruments?.invocations.add(1, {
    [A.GENAI_AGENT]: agentName(s),
    [A.AGENT_DEPTH]: s.depth,
    [A.OUTCOME]: invocationOutcome(s.lastStopReason),
    ...snap.metricAttrs,
  });
}

function writeUsageFile(s: Session): void {
  const path = str(s.env.TEVEL_SCHEDULER_USAGE_FILE);
  if (path === undefined) return;
  writeUsageFileAtomic(path, s.rollup.toUsageFile(agentName(s), A.HARNESS_NAME, s.harnessVersion));
}

// The delete matching startup.ts's one environment write, only while it still names our file.
function removeOwnPositionFile(s: Session): void {
  const path = s.positionPath;
  if (path === undefined) return;
  removePositionFile(path);
  if (s.env.TEVEL_TELEMETRY_POSITION_FILE === path) delete s.env.TEVEL_TELEMETRY_POSITION_FILE;
}

async function flush(s: Session): Promise<void> {
  const p = s.providers;
  if (p === undefined) return;
  const budget = s.deps.flushBudgetMs;
  const t0 = performance.now();
  await step(() => p.forceFlush(budget));
  const remaining = Math.max(0, budget - (performance.now() - t0));
  await step(() => p.shutdown(remaining));
}

export async function shutdown(s: Session): Promise<void> {
  if (!s.started || s.stopped) return;
  s.stopped = true;
  await step(() => s.watchdog?.stop());
  await step(() => endInFlight(s));
  await step(() => s.bridge?.drainAll());
  const snap = await safeRefresh(s);
  await step(() => s.manual?.shutdown(s.now()));
  const handoffs = s.manualJournal === undefined ? undefined : step(() => s.manualJournal?.shutdown(s.deps.flushBudgetMs));
  if (s.mode.kind === "subagent") await finishSubagent(s, s.mode.binding, snap);
  await step(() => recordInvocation(s, snap));
  if (s.depth === 0) await step(() => writeUsageFile(s));
  // An outstanding fold must not consume the exporters' flush window. Wait for both within
  // that window, running them concurrently, and keep the position file until handoffs settle.
  const flushing = handoffs === undefined ? undefined : flush(s);
  if (handoffs !== undefined) await handoffs;
  await step(() => removeOwnPositionFile(s));
  await step(() => s.bridge?.cleanup());
  await (flushing ?? flush(s));
}
