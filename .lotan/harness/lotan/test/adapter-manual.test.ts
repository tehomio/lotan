// Manual-session (depth 0, neither TRACEPARENT nor LOTAN_RUN) end-to-end tests: the
// adapter owns the workflow/step spans fed by the per-session position file.
import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, chmodSync, existsSync, mkdtempSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";
import { setImmediate } from "node:timers/promises";
import { SpanStatusCode } from "@opentelemetry/api";
import type { ReadableSpan } from "@opentelemetry/sdk-trace-base";
import type { ResourceMetrics } from "@opentelemetry/sdk-metrics";
import register from "../src/adapter.ts";
import type { AdapterDeps, HarnessApi, HarnessContext } from "../src/adapter.ts";
import type { Runner } from "../src/lookups.ts";
import type { Providers, TestExporters } from "../src/otel.ts";
import * as A from "../src/attrs.ts";
import { createMemoryExporters, points } from "./memory.ts";
import type { MemoryExporters } from "./memory.ts";
import { NO_OTLP_FILE } from "./fixtures.ts";

// ---- fake harness (duplicated in the adapter-*.test.ts files: one file per test process) ----

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

class FakePi implements HarnessApi {
  readonly handlers = new Map<string, Handler[]>();
  calls = 0;
  on(event: string, handler: Handler): void {
    this.calls++;
    this.handlers.set(event, [...(this.handlers.get(event) ?? []), handler]);
  }
  async emit(event: string, payload: Record<string, unknown>, ctx: HarnessContext = {}): Promise<unknown[]> {
    const out: unknown[] = [];
    for (const h of this.handlers.get(event) ?? []) out.push(await h({ type: event, ...payload }, ctx));
    return out;
  }
}

/**
 * The in-memory exporters reset themselves on shutdown; keep what they hold for assertions. Each
 * agent has its own MeterProvider, so its latest (cumulative) metric export is remembered per agent.
 */
const latest = new WeakMap<MemoryExporters, { rm?: ResourceMetrics }[]>();
function keep(mem: MemoryExporters): TestExporters {
  const e = mem.exporters;
  const mine: { rm?: ResourceMetrics } = {};
  latest.set(mem, [...(latest.get(mem) ?? []), mine]);
  return {
    spanExporter: { export: (s, cb) => e.spanExporter.export(s, cb), shutdown: async () => {}, forceFlush: async () => {} },
    metricExporter: {
      export: (m, cb) => {
        mine.rm = m;
        e.metricExporter.export(m, cb);
      },
      shutdown: async () => {},
      forceFlush: async () => {},
    },
    logExporter: { export: (l, cb) => e.logExporter.export(l, cb), shutdown: async () => {}, forceFlush: async () => {} },
  };
}

interface Agent {
  pi: FakePi;
  clock: { t: number };
  providers(): Providers;
  ticks: (() => void)[];
  cleared: unknown[];
  chat(o?: { model?: string; provider?: string; usage?: Record<string, number>; stopReason?: string }): Promise<void>;
  toolStart(id: string, name: string, input: Record<string, unknown>): Promise<void>;
  toolEnd(id: string, name: string, o?: { result?: unknown; isError?: boolean; ctx?: HarnessContext }): Promise<void>;
  tool(id: string, name: string, input: Record<string, unknown>, result?: unknown): Promise<void>;
  shutdown(): Promise<void>;
}

const T0 = 1_700_000_000_000;

async function startAgent(
  env: Record<string, string | undefined>,
  mem: MemoryExporters,
  o: { clock?: { t: number }; harnessVersion?: string | null } &
    Partial<Pick<AdapterDeps, "run" | "tmpdir" | "recordManualRun" | "humanQuestionTools" | "localLogReport" | "flushBudgetMs">> = {},
): Promise<Agent> {
  const pi = new FakePi();
  const clock = o.clock ?? { t: T0 };
  const ticks: (() => void)[] = [];
  const cleared: unknown[] = [];
  let providers: Providers | undefined;
  await register(pi, {
    readOTLPFile: NO_OTLP_FILE,
    env,
    harnessVersion: o.harnessVersion === null ? undefined : (o.harnessVersion ?? "1.0.4"),
    now: () => clock.t,
    tmpdir: o.tmpdir ?? mkdtempSync(join(tmpdir(), "adapter-tmp-")),
    uid: process.getuid?.(),
    run: o.run ?? (async () => ({ code: null, stdout: "" })),
    recordManualRun: o.recordManualRun,
    humanQuestionTools: o.humanQuestionTools,
    localLogReport: o.localLogReport ?? (() => {}),
    test: keep(mem),
    setInterval: (fn) => {
      ticks.push(fn);
      return ticks.length;
    },
    clearInterval: (h) => cleared.push(h),
    stderr: () => {},
    flushBudgetMs: o.flushBudgetMs ?? 2000,
    onProviders: (p) => (providers = p),
  });
  await pi.emit("session_start", { reason: "startup" });
  const agent: Agent = {
    pi,
    clock,
    ticks,
    cleared,
    providers: () => providers!,
    async chat(c = {}) {
      await pi.emit("message_start", { message: { role: "assistant" } });
      clock.t += 1000;
      await pi.emit("message_end", {
        message: {
          role: "assistant",
          provider: c.provider ?? "anthropic",
          model: c.model ?? "claude-x",
          usage: c.usage ?? { input: 10, output: 5, cacheRead: 3, cacheWrite: 2 },
          stopReason: c.stopReason ?? "stop",
          timestamp: clock.t - 1000,
        },
      });
    },
    async toolStart(id, name, input) {
      await pi.emit("tool_execution_start", { toolCallId: id, toolName: name, args: input });
      await pi.emit("tool_call", { toolCallId: id, toolName: name, input });
    },
    async toolEnd(id, name, e = {}) {
      clock.t += 500;
      await pi.emit(
        "tool_execution_end",
        { toolCallId: id, toolName: name, result: e.result ?? { content: [{ type: "text", text: "ok" }] }, isError: e.isError ?? false },
        e.ctx ?? {},
      );
    },
    async tool(id, name, input, result) {
      await agent.toolStart(id, name, input);
      await agent.toolEnd(id, name, { result });
    },
    async shutdown() {
      await pi.emit("session_shutdown", { reason: "quit" });
    },
  };
  return agent;
}

/** Final cumulative metrics: every agent's latest export (shutdown flushes once more). */
function finalMetrics(mem: MemoryExporters): ResourceMetrics[] {
  return (latest.get(mem) ?? []).flatMap((x) => (x.rm === undefined ? [] : [x.rm]));
}

// ---- manual fixtures ----

const NS = "lotan-telemetry/1";

/** A PATH holding executable `lotan` and `bd` stubs (lookups only run what PATH resolves). */
function stubPath(): string {
  const dir = mkdtempSync(join(tmpdir(), "adapter-bin-"));
  for (const name of ["lotan", "bd"]) {
    writeFileSync(join(dir, name), "#!/bin/sh\nexit 1\n");
    chmodSync(join(dir, name), 0o755);
  }
  return dir;
}

const CHAIN: Record<string, Record<string, unknown>> = {
  "tevel-x1": { id: "tevel-x1", issue_type: "task", parent: "tevel-e2" },
  "tevel-e2": { id: "tevel-e2", issue_type: "epic", parent: "tevel-e1" },
  "tevel-e1": { id: "tevel-e1", issue_type: "epic", parent: null },
};

function stubRunner(calls: string[][]): Runner {
  return async (file, args) => {
    calls.push([basename(file), ...args]);
    if (basename(file) === "lotan" && args[0] === "--version") return { code: 0, stdout: "1.2.3 (abc123)\nextra\n" };
    if (basename(file) === "bd" && args[0] === "show") {
      const r = CHAIN[args[1]!];
      return r === undefined ? { code: 1, stdout: "" } : { code: 0, stdout: JSON.stringify([r]) };
    }
    return { code: 1, stdout: "" };
  };
}
const failingRunner: Runner = async () => ({ code: 1, stdout: "" });

function manualEnv(): Record<string, string | undefined> {
  return { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", PATH: stubPath(), LOTAN_AGENT_PERSONA: "operator" };
}

/** A tool call whose subprocess appends a position line (as `lotan` would) before it ends. */
async function reportingTool(a: Agent, env: Record<string, string | undefined>, id: string, line: string): Promise<void> {
  await a.toolStart(id, "bash", { command: "lotan position report" });
  appendFileSync(env.LOTAN_TELEMETRY_POSITION_FILE!, line + "\n");
  await a.toolEnd(id, "bash");
}

const L = {
  intake: "build.intake mol=m-build step=s-intake domain=agentic bead=tevel-x1",
  impl: "build.implement mol=m-build step=s-impl domain=agentic bead=tevel-x1",
  scope: "review-panel.scope mol=m-rp parent=s-impl step=s-scope",
  rpEnd: "review-panel.end mol=m-rp outcome=completed",
  buildEnd: "build.end mol=m-build outcome=completed",
};

const one = (spans: ReadableSpan[], name: string): ReadableSpan => {
  const found = spans.filter((s) => s.name === name);
  assert.equal(found.length, 1, `exactly one span named ${name}`);
  return found[0]!;
};
const pid = (s: ReadableSpan): string | undefined => s.parentSpanContext?.spanId;
const sid = (s: ReadableSpan): string => s.spanContext().spanId;

async function runBuild(run: Runner) {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run });
  await a.chat({ model: "before" });
  await reportingTool(a, env, "w1", L.intake);
  const readAt = a.clock.t; // lines are read (and timestamped) right after the tool ends
  await a.chat({ model: "intake" });
  await reportingTool(a, env, "w2", L.impl);
  await reportingTool(a, env, "w3", L.scope);
  await a.chat({ model: "scope" });
  await a.tool("inner", "read", { path: "f" });
  await reportingTool(a, env, "w4", L.rpEnd);
  await a.chat({ model: "after-rp" });
  await reportingTool(a, env, "w5", L.buildEnd);
  await a.chat({ model: "outside" });
  await a.shutdown();
  return { mem, env, a, readAt };
}

// ---- tests ----

test("the position file is created 0600 in a 0700 directory, exported to the env, and removed at shutdown", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: failingRunner });
  const path = env.LOTAN_TELEMETRY_POSITION_FILE;
  assert.ok(path, "LOTAN_TELEMETRY_POSITION_FILE is set in the agent's own environment");
  assert.equal(statSync(path).mode & 0o777, 0o600);
  assert.equal(statSync(dirname(path)).mode & 0o777, 0o700);
  await a.shutdown();
  assert.equal(existsSync(path), false);
  assert.equal(env.LOTAN_TELEMETRY_POSITION_FILE, undefined);
});

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Manual workflow traces (R12)
test("manual-workflow-trace: build nesting review-panel is one new trace rooted at workflow build with origin manual", async () => {
  const built = await runBuild(stubRunner([]));
  const { mem } = built;
  const spans = mem.spans();
  const wBuild = one(spans, "workflow build");
  const wRp = one(spans, "workflow review-panel");
  const sIntake = one(spans, "step build.intake");
  const sImpl = one(spans, "step build.implement");
  const sScope = one(spans, "step review-panel.scope");
  assert.equal(pid(wBuild), undefined, "the top-level workflow is the root of a new trace");
  const { readAt } = built;
  assert.deepEqual(sIntake.startTime, [Math.floor(readAt / 1000), (readAt % 1000) * 1e6], "read after tool end, not at the next span");
  assert.equal(wBuild.attributes[A.WORKFLOW_ORIGIN], "manual");
  assert.equal(wRp.attributes[A.WORKFLOW_ORIGIN], "manual");
  assert.equal(pid(wRp), sid(sImpl), "review-panel nests under the invoking build step");
  assert.equal(pid(sIntake), sid(wBuild));
  assert.equal(pid(sImpl), sid(wBuild));
  assert.equal(pid(sScope), sid(wRp));
  assert.equal(pid(one(spans, "chat intake")), sid(sIntake));
  assert.equal(pid(one(spans, "chat scope")), sid(sScope));
  assert.equal(pid(one(spans, "execute_tool read")), sid(sScope));
  const traceIds = new Set(spans.map((s) => s.spanContext().traceId));
  assert.equal(traceIds.size, 1, "everything is one trace");
  assert.notEqual([...traceIds][0], "4bf92f3577b34da6a3ce929d0e0e4736");
  for (const s of [wBuild, wRp]) {
    assert.equal(s.attributes[A.WORKFLOW_OUTCOME], "completed");
    assert.equal(s.attributes[A.SPAN_INCOMPLETE], undefined);
  }
  const wd = points(finalMetrics(mem), A.M_WORKFLOW_DURATION);
  assert.deepEqual(wd.map((p) => [p.attributes[A.WORKFLOW], p.attributes[A.WORKFLOW_ORIGIN], p.attributes[A.OUTCOME]]).sort(), [
    ["build", "manual", "completed"],
    ["review-panel", "manual", "completed"],
  ]);
});

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Manual spans exist only inside a workflow (R12)
test("manual mode: a model call outside any workflow emits no span and records metrics without position", async () => {
  const { mem } = await runBuild(stubRunner([]));
  const names = mem.spans().map((s) => s.name);
  assert.ok(!names.includes("chat before") && !names.includes("chat outside"));
  assert.ok(names.includes("chat intake"), "fixture honesty: in-workflow chats do emit");
  for (const model of ["before", "outside"]) {
    const pts = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === model);
    assert.equal(pts.length, 4);
    for (const p of pts) {
      for (const k of [A.WORKFLOW, A.WORKFLOW_STEP, A.STEP_ROUND, A.DOMAIN]) assert.equal(p.attributes[k], undefined, k);
      assert.equal(p.attributes[A.HARNESS_NAME_KEY], "pi");
    }
  }
  // the reporting tool that opened the first workflow started outside it: no span either
  assert.equal(mem.spans().filter((s) => s.attributes[A.GENAI_TOOL_CALL_ID] === "w1").length, 0);
});

test("position-after-end (manual): after review-panel ends, spans and metrics carry the invoking build step", async () => {
  const { mem } = await runBuild(stubRunner([]));
  const s = one(mem.spans(), "chat after-rp");
  assert.equal(pid(s), sid(one(mem.spans(), "step build.implement")));
  assert.equal(s.attributes[A.WORKFLOW], "build");
  assert.equal(s.attributes[A.WORKFLOW_STEP], "implement");
  assert.equal(s.attributes[A.STEP_ROUND], 1);
  const pts = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "after-rp");
  assert.equal(pts.length, 4);
  for (const p of pts) assert.equal(p.attributes[A.WORKFLOW_STEP], "implement");
  for (const x of mem.spans()) assert.notEqual(x.attributes[A.WORKFLOW_STEP], "end");
});

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Manual trace identity (R12)
test("harness + epics-version-bead (manual): bead from the top-level workflow and no domain even when the report names one, epics from bd, version from lotan", async () => {
  const calls: string[][] = [];
  const { mem } = await runBuild(stubRunner(calls));
  assert.ok(calls.some((c) => c[0] === "lotan" && c[1] === "--version"));
  assert.ok(calls.some((c) => c[0] === "bd" && c[2] === "tevel-x1" && c[3] === "--json"));
  const spans = mem.spans();
  assert.ok(spans.length >= 10);
  for (const s of spans) {
    assert.equal(s.attributes[A.DOMAIN], undefined, s.name);
    assert.equal(s.attributes[A.BEAD_ID], "tevel-x1", s.name);
    assert.equal(s.attributes[A.RUN_ID], undefined, s.name);
    assert.equal(s.attributes[A.EPIC_ID], "tevel-e2", s.name);
    assert.equal(s.attributes[A.EPIC_ROOT], "tevel-e1", s.name);
    assert.equal(s.attributes[A.HARNESS_NAME_KEY], "pi", s.name);
    assert.equal(s.attributes[A.HARNESS_VERSION], "1.0.4", s.name);
    assert.equal(s.resource.attributes[A.LOTAN_VERSION], "1.2.3 (abc123)");
  }
  const inside = [A.M_TOKEN_USAGE, A.M_OPERATION_DURATION, A.M_TOOL_CALLS].flatMap((n) =>
    points(finalMetrics(mem), n).filter((p) => p.attributes[A.WORKFLOW] !== undefined),
  );
  assert.ok(inside.length >= 10);
  for (const p of inside) {
    assert.equal(p.attributes[A.DOMAIN], undefined);
    assert.equal(p.attributes[A.EPIC_ID], "tevel-e2");
    assert.equal(p.attributes[A.EPIC_ROOT], "tevel-e1");
    assert.equal(p.attributes[A.LOTAN_VERSION], "1.2.3 (abc123)");
    assert.equal(p.attributes[A.BEAD_ID], undefined);
  }
});

test("failing bd and lotan stubs leave epics and the lotan version absent and fail nothing", async () => {
  const { mem } = await runBuild(failingRunner);
  const spans = mem.spans();
  assert.ok(spans.length >= 10, "spans are still emitted");
  for (const s of spans) {
    assert.equal(s.attributes[A.EPIC_ID], undefined);
    assert.equal(s.attributes[A.EPIC_ROOT], undefined);
    assert.equal(s.resource.attributes[A.LOTAN_VERSION], undefined);
    assert.equal(s.attributes[A.DOMAIN], undefined);
  }
  for (const p of points(finalMetrics(mem), A.M_TOKEN_USAGE)) assert.equal(p.attributes[A.LOTAN_VERSION], undefined);
});

test("a subagent spawned under the manual workflow carries the workflow's bead and position but no domain; outside any workflow it emits only metrics", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: stubRunner([]) });
  const outsideInput: Record<string, unknown> = { agent: "early" };
  await a.toolStart("sub-out", "subagent", outsideInput);
  const outside = (outsideInput.extensionBindings as Record<string, Record<string, unknown>>)[NS]!;
  await a.toolEnd("sub-out", "subagent", { result: { details: { asyncId: "x" } } });
  assert.equal(outside.traceparent, undefined);
  assert.equal(outside.domain, undefined);

  await reportingTool(a, env, "w1", L.intake);
  const input: Record<string, unknown> = { agent: "helper" };
  await a.toolStart("sub-in", "subagent", input);
  const inside = (input.extensionBindings as Record<string, Record<string, unknown>>)[NS]!;
  assert.equal(inside.domain, undefined);
  assert.equal(inside.bead, "tevel-x1");
  assert.equal(inside.run, undefined);
  assert.equal(inside.epic, "tevel-e2");
  assert.equal(inside.workflow, "build");
  assert.equal(inside.step, "intake");
  const toolSpanId = String(inside.traceparent).split("-")[2];

  // children: the inherited env still names our position file — a subagent must ignore it
  const childEnv = (b: Record<string, unknown>) => ({ ...env, PI_SUBAGENT_EXTENSION_BINDINGS: JSON.stringify({ [NS]: b }) });
  const kidIn = await startAgent(childEnv(inside), mem, { clock: a.clock, run: failingRunner });
  await kidIn.chat({ model: "kid-in" });
  await kidIn.shutdown();
  const kidOut = await startAgent(childEnv(outside), mem, { clock: a.clock, run: failingRunner });
  await kidOut.chat({ model: "kid-out" });
  await kidOut.shutdown();
  await a.toolEnd("sub-in", "subagent", { result: { details: { asyncId: "y" } } });
  await a.shutdown();

  const inv = one(mem.spans(), "invoke_agent helper");
  assert.equal(pid(inv), toolSpanId);
  const kidChat = one(mem.spans(), "chat kid-in");
  for (const s of [inv, kidChat]) {
    assert.equal(s.attributes[A.DOMAIN], undefined);
    assert.equal(s.attributes[A.WORKFLOW_STEP], "intake");
  }
  const kidInPts = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "kid-in");
  assert.equal(kidInPts.length, 4);
  for (const p of kidInPts) assert.equal(p.attributes[A.DOMAIN], undefined);

  assert.equal(mem.spans().filter((s) => s.name.includes("early") || s.name === "chat kid-out").length, 0);
  const kidOutPts = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "kid-out");
  assert.equal(kidOutPts.length, 4, "the outside child still records metrics");
  assert.equal(kidOutPts[0]!.attributes[A.DOMAIN], undefined);
});

test("shutdown with an open workflow ends its spans incomplete, not ERROR, and removes the position file", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: failingRunner });
  const path = env.LOTAN_TELEMETRY_POSITION_FILE!;
  await reportingTool(a, env, "w1", L.intake);
  await a.chat({ model: "mid" });
  await reportingTool(a, env, "w2", L.impl);
  await a.shutdown();
  const w = one(mem.spans(), "workflow build");
  const s = one(mem.spans(), "step build.implement");
  for (const x of [w, s]) {
    assert.equal(x.attributes[A.SPAN_INCOMPLETE], true);
    assert.notEqual(x.status.code, SpanStatusCode.ERROR);
  }
  assert.equal(one(mem.spans(), "step build.intake").attributes[A.SPAN_INCOMPLETE], undefined);
  const sd = points(finalMetrics(mem), A.M_STEP_DURATION).map((p) => [p.attributes[A.WORKFLOW_STEP], p.attributes[A.OUTCOME]]);
  assert.deepEqual(sd.sort(), [["implement", "incomplete"], ["intake", "ok"]]);
  assert.equal(existsSync(path), false);
});

test("a position line written after the last tool still reaches the tracker at shutdown", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: failingRunner });
  await reportingTool(a, env, "w1", L.intake);
  appendFileSync(env.LOTAN_TELEMETRY_POSITION_FILE!, L.buildEnd + "\n");
  await a.shutdown();
  const w = one(mem.spans(), "workflow build");
  assert.equal(w.attributes[A.WORKFLOW_OUTCOME], "completed");
  assert.equal(w.attributes[A.SPAN_INCOMPLETE], undefined);
});

test("shutdown deletes LOTAN_TELEMETRY_POSITION_FILE only while it still names our file", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: failingRunner });
  const ours = env.LOTAN_TELEMETRY_POSITION_FILE!;
  env.LOTAN_TELEMETRY_POSITION_FILE = "/somewhere/else"; // someone re-pointed it meanwhile
  await a.shutdown();
  assert.equal(env.LOTAN_TELEMETRY_POSITION_FILE, "/somewhere/else");
  assert.equal(existsSync(ours), false, "our own file is still removed");
});

test("a position file that cannot be created disables manual spans but metrics keep running", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const notADir = join(mkdtempSync(join(tmpdir(), "adapter-nodir-")), "file");
  writeFileSync(notADir, "x"); // the per-user directory cannot be created under a regular file
  const a = await startAgent(env, mem, { run: failingRunner, tmpdir: notADir });
  assert.equal(env.LOTAN_TELEMETRY_POSITION_FILE, undefined);
  assert.ok(a.providers(), "session_start completed");
  await a.chat({ model: "nofile" });
  await a.tool("t", "bash", {});
  await a.shutdown();
  assert.equal(mem.spans().length, 0);
  const pts = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "nofile");
  assert.equal(pts.length, 4);
  assert.equal(points(finalMetrics(mem), A.M_TOOL_CALLS).length, 1);
  assert.equal(points(finalMetrics(mem), A.M_INVOCATIONS).length, 1);
});

test("manual invocations point carries the identity current just before the tracker closes at shutdown", async () => {
  const mem = createMemoryExporters();
  const env = manualEnv();
  const a = await startAgent(env, mem, { run: stubRunner([]) });
  await reportingTool(a, env, "w1", L.intake);
  // written after the last tool: only the shutdown-time read sees it, so the snapshot must follow it
  appendFileSync(env.LOTAN_TELEMETRY_POSITION_FILE!, L.impl + "\n");
  await a.shutdown();
  const inv = points(finalMetrics(mem), A.M_INVOCATIONS);
  assert.equal(inv.length, 1);
  const at = inv[0]!.attributes;
  assert.equal(at[A.GENAI_AGENT], "operator");
  assert.equal(at[A.AGENT_DEPTH], 0);
  assert.equal(at[A.WORKFLOW], "build");
  assert.equal(at[A.WORKFLOW_STEP], "implement");
  assert.equal(at[A.STEP_ROUND], 1);
  assert.equal(at[A.DOMAIN], undefined);
  assert.equal(at[A.EPIC_ID], "tevel-e2");
  assert.equal(at[A.EPIC_ROOT], "tevel-e1");
  assert.equal(at[A.BEAD_ID], undefined, "bead stays off metrics");
  assert.equal(at[A.LOTAN_VERSION], "1.2.3 (abc123)");
});

for (const mode of ["success", "nonzero", "missing", "disabled"] as const) {
  test(`manual journal handoff: ${mode}`, async () => {
    const env = manualEnv();
    if (mode === "missing") env.PATH = "";
    const calls: string[] = [];
    const logs: string[] = [];
    let archived = "";
    let finishFold: ((r: Awaited<ReturnType<Runner>>) => void) | undefined;
    const run: Runner = async (bin, args, opts) => {
      if (args[0] !== "baseline") return stubRunner([])(bin, args, opts);
      assert.equal(bin, join(env.PATH!, "lotan"));
      assert.deepEqual(args.slice(0, 3), ["baseline", "fold", "--manual-journal"]);
      assert.equal(opts.timeoutMs, 10_000);
      const file = args[3]!;
      calls.push(file);
      archived = readFileSync(file, "utf8");
      if (mode === "success") return new Promise((resolve) => { finishFold = resolve; });
      return { code: 1, stdout: "" };
    };
    const a = await startAgent(env, createMemoryExporters(), {
      run, recordManualRun: mode === "disabled" ? false : undefined,
      humanQuestionTools: ["custom_question"], localLogReport: (e) => logs.push(e.path),
    });
    const positionPath = env.LOTAN_TELEMETRY_POSITION_FILE!;
    const usageDir = join(dirname(positionPath), "usage");
    await a.chat({ model: "before" });
    await reportingTool(a, env, "start", L.intake.replace("m-build", "tevel-build"));
    const opened = a.clock.t;
    await a.tool("not-configured", "ask_user_question", {});
    const asked = a.clock.t;
    await a.tool("configured", "custom_question", { question: "private-question" }, { answer: "private-answer" });
    const answered = a.clock.t;
    appendFileSync(positionPath, L.impl.replace("m-build", "tevel-build") + "\n");
    await a.chat({ model: "inside", usage: { input: 7, output: 5 } });
    const messageRead = a.clock.t;
    await reportingTool(a, env, "end", L.buildEnd.replace("m-build", "tevel-build"));
    // This hook must return while the fold is still outstanding.
    const files = () => existsSync(usageDir) ? readdirSync(usageDir).map((f) => join(usageDir, f)) : [];
    const before = files();
    const stopped = a.shutdown();
    if (finishFold !== undefined) {
      await setImmediate();
      assert.ok(existsSync(positionPath), "shutdown keeps the position file until the launched fold settles");
      finishFold({ code: 0, stdout: "" });
    }
    await stopped;
    if (mode === "disabled") {
      assert.deepEqual([calls, files(), logs], [[], [], []]);
      return;
    }
    assert.equal(before.length, 1);
    if (mode === "missing") assert.deepEqual(calls, []);
    else assert.deepEqual(calls, before);
    if (mode === "success") assert.deepEqual([files(), logs], [[], []]);
    else assert.deepEqual([files(), logs], [before, before]);
    const text = mode === "missing" ? readFileSync(before[0]!, "utf8") : archived;
    const events = text.trimEnd().split("\n").map((line) => JSON.parse(line));
    assert.ok(events.every((e) => e.data.molecule_root === "tevel-build" && e.data.goal_bead === "tevel-x1"));
    const phases = events.filter((e) => e.event === "worker.phase");
    assert.deepEqual(phases.map((e) => [e.data.line, Date.parse(e.ts)]), [[1, opened], [2, messageRead], [3, a.clock.t]]);
    assert.deepEqual(events.filter((e) => e.event.startsWith("input.")).map((e) => [e.event, Date.parse(e.ts)]),
      [["input.requested", asked], ["input.answered", answered]]);
    assert.equal(events[0].data.model, "before");
    assert.equal(events.find((e) => e.event === "worker.usage").data.input_tokens, 7);
    assert.doesNotMatch(text, /private-question|private-answer/);
  });
}

test("message_end accounts chat usage before observing root boundaries", async () => {
  const env = manualEnv();
  let archived = "";
  const run: Runner = async (bin, args, opts) => {
    if (args[0] !== "baseline") return stubRunner([])(bin, args, opts);
    archived = readFileSync(args[3]!, "utf8");
    return { code: 0, stdout: "" };
  };
  const a = await startAgent(env, createMemoryExporters(), { run });
  const path = env.LOTAN_TELEMETRY_POSITION_FILE!;
  const root = "mol=tevel-wisp-5uvdi parent= bead=tevel-4nq1b1.16";
  appendFileSync(path, `build-direct.implement ${root} step=tevel-wisp-jmi4j\n`);
  await a.chat({ model: "opening", usage: { input: 13, output: 5 } });
  const opened = a.clock.t;
  appendFileSync(path, `build-direct.end ${root} step=tevel-wisp-rxj81 outcome=completed\n`);
  await a.chat({ model: "closing", usage: { input: 7, output: 3 } });
  const ended = a.clock.t;
  await a.shutdown();

  const events = archived.trimEnd().split("\n").map((line) => JSON.parse(line));
  assert.equal(events[0].data.molecule_root, "tevel-wisp-5uvdi");
  assert.equal(events[0].data.model, "opening", "opening chat metadata still reaches run.spawned");
  const phases = events.filter((e) => e.event === "worker.phase");
  assert.deepEqual(phases.map((e) => [e.data.step, Date.parse(e.ts)]), [["tevel-wisp-jmi4j", opened], ["tevel-wisp-rxj81", ended]]);
  const usage = events.find((e) => e.event === "worker.usage").data;
  assert.equal(usage.chat_calls, 1);
  assert.equal(usage.request_model, "closing", "only the chat observed while the root was open is counted");
  assert.equal(usage.input_tokens, 7);
  assert.deepEqual(usage.steps.map((row: { step: string; input_tokens: number }) => [row.step, row.input_tokens]), [["implement", 7]]);
});

test("shutdown hands off an unfinished root but does not wait past the budget for a stuck fold", async () => {
  const env = manualEnv();
  let pending: string | undefined;
  const run: Runner = async (bin, args, opts) => {
    if (args[0] !== "baseline") return stubRunner([])(bin, args, opts);
    pending = args[3];
    return new Promise(() => {});
  };
  const a = await startAgent(env, createMemoryExporters(), { run, flushBudgetMs: 20 });
  const position = env.LOTAN_TELEMETRY_POSITION_FILE!;
  await reportingTool(a, env, "start", L.intake.replace("m-build", "tevel-build"));
  assert.equal(pending, undefined);
  let watchdog: NodeJS.Timeout | undefined;
  try {
    await Promise.race([
      a.shutdown(),
      new Promise((_, reject) => { watchdog = setTimeout(() => reject(new Error("shutdown exceeded fold budget")), 1000); }),
    ]);
  } finally {
    clearTimeout(watchdog);
  }
  assert.ok(pending && existsSync(pending), "the closed journal is retained while fold is still pending");
  assert.equal(existsSync(position), false);
});
