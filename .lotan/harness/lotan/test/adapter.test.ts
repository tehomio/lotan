// Scheduler-mode (depth 0, TRACEPARENT + journal) end-to-end tests of the adapter hook wiring.
import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, chmodSync, mkdtempSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { SpanStatusCode, type Attributes } from "@opentelemetry/api";
import type { ReadableSpan, SpanExporter } from "@opentelemetry/sdk-trace-base";
import type { ResourceMetrics } from "@opentelemetry/sdk-metrics";
import register from "../src/adapter.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { deriveSpanId } from "../src/contract.ts";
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
  o: { clock?: { t: number }; harnessVersion?: string | null; run?: Runner; tmpdir?: string } = {},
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
    test: keep(mem),
    setInterval: (fn) => {
      ticks.push(fn);
      return ticks.length;
    },
    clearInterval: (h) => cleared.push(h),
    stderr: () => {},
    flushBudgetMs: 2000,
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

// ---- scheduler fixtures ----

const TRACE = "4bf92f3577b34da6a3ce929d0e0e4736";
const WORKER = "00f067aa0ba902b7";
const RA =
  "lotan.bead.id=tevel-b1,lotan.run.id=run-1,lotan.drain.epic=tevel-e9,lotan.epic.id=tevel-e2,lotan.epic.root=tevel-e1,lotan.version=0.9.0";

function schedulerEnv(extra: Record<string, string> = {}): { env: Record<string, string | undefined>; journal: string; dir: string } {
  const dir = mkdtempSync(join(tmpdir(), "adapter-sched-"));
  const journal = join(dir, "journal.jsonl");
  writeFileSync(journal, "");
  return {
    dir,
    journal,
    env: {
      OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9",
      TRACEPARENT: `00-${TRACE}-${WORKER}-01`,
      LOTAN_RUN: "run-1",
      LOTAN_JOURNAL: journal,
      LOTAN_USAGE_FILE: join(dir, "usage.json"),
      LOTAN_STATE_DIR: join(dir, "state"),
      LOTAN_AGENT_PERSONA: "senior-engineer",
      OTEL_RESOURCE_ATTRIBUTES: RA,
      PATH: "",
      ...extra,
    },
  };
}

function journalEvent(path: string, seq: number, event: string, data: Record<string, unknown> = {}): void {
  appendFileSync(path, JSON.stringify({ actor: "worker", data, event, run: "run-1", seq, ts: new Date(T0 + seq * 1000).toISOString() }) + "\n");
}
const phase = (path: string, seq: number, p: string, detail = ""): void => journalEvent(path, seq, "worker.phase", { phase: p, detail });

const byName = (spans: ReadableSpan[], prefix: string): ReadableSpan[] => spans.filter((s) => s.name.startsWith(prefix));
const parentId = (s: ReadableSpan): string | undefined => s.parentSpanContext?.spanId;

function keysOf(a: Attributes): string[] {
  return Object.keys(a).sort();
}

// ---- tests ----

test("no registration without an endpoint, when the SDK is disabled, or on a malformed endpoint", async () => {
  const mem = createMemoryExporters();
  const none = new FakePi();
  await register(none, { readOTLPFile: NO_OTLP_FILE, env: { TRACEPARENT: `00-${TRACE}-${WORKER}-01` }, test: mem.exporters, stderr: () => {} });
  assert.equal(none.calls, 0);

  const disabled = new FakePi();
  await register(disabled, {
    readOTLPFile: NO_OTLP_FILE,
    env: { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", OTEL_SDK_DISABLED: "true" },
    test: mem.exporters,
    stderr: () => {},
  });
  assert.equal(disabled.calls, 0);

  const errs: string[] = [];
  const bad = new FakePi();
  await register(bad, { readOTLPFile: NO_OTLP_FILE, env: { OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "ftp://secret-host:1" }, stderr: (s) => errs.push(s) });
  assert.equal(bad.calls, 0);
  assert.equal(errs.length, 1);
  assert.match(errs[0]!, /OTEL_EXPORTER_OTLP_TRACES_ENDPOINT/);
  assert.doesNotMatch(errs[0]!, /secret-host/);

  // fixture honesty: the same call with an endpoint registers all eight handlers.
  const on = new FakePi();
  await register(on, { readOTLPFile: NO_OTLP_FILE, env: { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9" }, test: mem.exporters, stderr: () => {} });
  assert.deepEqual([...on.handlers.keys()].sort(), [
    "before_agent_start", "message_end", "message_start", "session_shutdown", "session_start",
    "tool_call", "tool_execution_end", "tool_execution_start",
  ]);
});

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Top-level spans parent to the current step (R10)
test("tool-spans-under-step: chat and execute_tool parent to TRACEPARENT before a mol-carrying phase and to step:<seq> after it", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  // A mol-carrying phase from an EARLIER spawn must not count: only reports after the latest worker.started.
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.intake", "mol=m-old step=s-old");
  journalEvent(journal, 3, "worker.started");
  const a = await startAgent(env, mem);

  await a.chat();
  await a.tool("t1", "read", { path: "x" });
  phase(journal, 41, "build.prep", "step=s-prep"); // no mol: still TRACEPARENT
  await a.chat();
  phase(journal, 42, "build.implement", "mol=m-1 step=s-impl");
  await a.chat();
  await a.tool("t2", "bash", { command: "ls" });
  // a fresh worker in the same journal: the earlier step no longer applies
  journalEvent(journal, 43, "worker.started");
  await a.chat();
  await a.shutdown();

  const chats = byName(mem.spans(), "chat ");
  const tools = byName(mem.spans(), "execute_tool ");
  assert.equal(chats.length, 4);
  assert.equal(parentId(chats[3]!), WORKER, "a later worker.started resets the position");
  assert.equal(chats[3]!.attributes[A.WORKFLOW], undefined);
  assert.equal(tools.length, 2);
  const derived = deriveSpanId(TRACE, "step:42");
  assert.notEqual(derived, WORKER);
  for (const s of [...chats, ...tools]) assert.equal(s.spanContext().traceId, TRACE);
  assert.equal(parentId(chats[0]!), WORKER);
  assert.equal(parentId(tools[0]!), WORKER);
  assert.equal(parentId(chats[1]!), WORKER);
  assert.equal(parentId(chats[2]!), derived);
  assert.equal(parentId(tools[1]!), derived);
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness spans and metrics carry workflow position (R3)
test("position stamping follows the journal tail and counts rounds per (phase, arm); metrics carry workflow, step and round", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.verify", "mol=m-1 step=s-v1");
  phase(journal, 3, "build.fix", "mol=m-1 step=s-f1");
  phase(journal, 4, "build.verify", "mol=m-1 step=s-v2");
  const a = await startAgent(env, mem);
  await a.chat({ model: "m-verify2" });
  phase(journal, 5, "build.verify", "mol=m-1 step=s-v3 arm=a1");
  await a.chat({ model: "m-arm" });
  await a.shutdown();

  const [c1, c2] = byName(mem.spans(), "chat ");
  assert.equal(c1!.attributes[A.WORKFLOW], "build");
  assert.equal(c1!.attributes[A.WORKFLOW_STEP], "verify");
  assert.equal(c1!.attributes[A.STEP_ROUND], 2);
  assert.equal(c1!.attributes[A.STEP_ARM], undefined);
  // a new arm of the same phase is round 1 of its own (phase, arm) key
  assert.equal(c2!.attributes[A.STEP_ROUND], 1);
  assert.equal(c2!.attributes[A.STEP_ARM], "a1");

  const tok = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "m-verify2");
  assert.equal(tok.length, 4);
  for (const p of tok) {
    assert.equal(p.attributes[A.WORKFLOW], "build");
    assert.equal(p.attributes[A.WORKFLOW_STEP], "verify");
    assert.equal(p.attributes[A.STEP_ROUND], 2);
  }
  // metrics never carry the arm, even when the current step has one
  const armed = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "m-arm");
  assert.equal(armed.length, 4);
  assert.equal(c2!.attributes[A.STEP_ARM], "a1", "fixture honesty: the step carrying these points has an arm");
  for (const p of armed) {
    assert.equal(p.attributes[A.STEP_ROUND], 1);
    assert.equal(p.attributes[A.STEP_ARM], undefined);
  }
});

test("position-after-end (scheduler): after a nested end report spans and metrics carry the invoking step, never step end", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  journalEvent(journal, 1, "worker.started");
  phase(journal, 20, "build.implement", "mol=m-1 step=s-impl");
  phase(journal, 21, "review-panel.scope", "mol=m-rp parent=s-impl step=s-scope");
  const a = await startAgent(env, mem);
  await a.chat({ model: "inside" });
  phase(journal, 22, "review-panel.end", "mol=m-rp outcome=completed");
  await a.chat({ model: "after" });
  await a.tool("t1", "bash", { command: "true" });
  await a.shutdown();

  const inside = byName(mem.spans(), "chat inside")[0]!;
  assert.equal(inside.attributes[A.WORKFLOW], "review-panel", "fixture honesty: the nested step was current");
  const after = [byName(mem.spans(), "chat after")[0]!, byName(mem.spans(), "execute_tool bash")[0]!];
  for (const s of after) {
    assert.equal(s.attributes[A.WORKFLOW], "build");
    assert.equal(s.attributes[A.WORKFLOW_STEP], "implement");
    assert.equal(s.attributes[A.STEP_ROUND], 1);
    assert.equal(parentId(s), deriveSpanId(TRACE, "step:20"));
  }
  const pts = [
    ...points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "after"),
    ...points(finalMetrics(mem), A.M_TOOL_CALLS),
  ];
  assert.ok(pts.length >= 5);
  for (const p of pts) {
    assert.equal(p.attributes[A.WORKFLOW], "build");
    assert.equal(p.attributes[A.WORKFLOW_STEP], "implement");
  }
  for (const s of mem.spans()) assert.notEqual(s.attributes[A.WORKFLOW_STEP], "end");
});

test("an arm token failing the grammar yields no lotan.step.arm", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.verify", "mol=m-1 step=s-1 arm=Bad_Arm");
  const a = await startAgent(env, mem);
  await a.chat({ model: "bad" });
  phase(journal, 3, "build.verify", "mol=m-1 step=s-2 arm=good-arm");
  await a.chat({ model: "good" });
  await a.shutdown();
  const bad = byName(mem.spans(), "chat bad")[0]!;
  assert.equal(bad.attributes[A.WORKFLOW_STEP], "verify", "fixture honesty: the step itself is current");
  assert.equal(bad.attributes[A.STEP_ARM], undefined);
  assert.equal(byName(mem.spans(), "chat good")[0]!.attributes[A.STEP_ARM], "good-arm");
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Tool execution spans are redacted (R3)
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Telemetry redaction (R11)
test("redaction: a secret-bearing bash call exports only name, call id, outcome, argument size and identity", async () => {
  const SECRET = "SENTINEL-s3cr3t-9f2c41";
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv({ LOTAN_TELEMETRY_TOOL_STUCK_SECONDS: "60" });
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.implement", "mol=m-1 step=s-impl");
  const a = await startAgent(env, mem);
  const args = { command: `curl -H 'Authorization: Bearer ${SECRET}' https://x` };
  await a.toolStart("call-secret", "bash", args);
  a.clock.t += 61_000;
  a.ticks[0]!(); // a long-running WARN record exists, so the log search below is not vacuous
  const mid = await mem.collectMetrics(a.providers());
  await a.toolEnd("call-secret", "bash", { result: { content: [{ type: "text", text: `echo ${SECRET}` }], details: { secret: SECRET } } });
  await a.shutdown();

  const [span] = byName(mem.spans(), "execute_tool bash");
  assert.ok(span);
  assert.deepEqual(keysOf(span.attributes), [
    A.GENAI_OPERATION, A.GENAI_TOOL_CALL_ID, A.GENAI_TOOL_NAME, A.BEAD_ID, A.DRAIN_EPIC, A.EPIC_ID, A.EPIC_ROOT,
    A.HARNESS_NAME_KEY, A.HARNESS_VERSION, A.RUN_ID, A.STEP_ROUND, A.TOOL_ARGUMENTS_BYTES, A.TOOL_LONG_RUNNING,
    A.TOOL_OUTCOME, A.WORKFLOW, A.WORKFLOW_STEP,
  ].sort());
  assert.equal(span.attributes[A.TOOL_ARGUMENTS_BYTES], Buffer.byteLength(JSON.stringify(args)));
  assert.equal(mem.logs().length, 1);
  const everything = JSON.stringify({
    spans: mem.spans().map((s) => ({ n: s.name, a: s.attributes, e: s.events, r: s.resource.attributes })),
    logs: mem.logs().map((l) => ({ b: l.body, a: l.attributes })),
    mid,
    fin: finalMetrics(mem),
  });
  assert.ok(everything.includes("call-secret"), "fixture honesty: the serialization covers the call");
  assert.ok(!everything.includes(SECRET), "the secret leaked into exported telemetry");
  assert.ok(!everything.includes("Authorization"));
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Agent tool and subagent metrics (R5)
test("metric-cardinality: seven agent instruments with exact key sets, no session ids on points or the metric resource, bead on every span", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv({ LOTAN_TELEMETRY_TOOL_STUCK_SECONDS: "60" });
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.implement", "mol=m-1 step=s-impl");
  const a = await startAgent(env, mem);
  await a.chat({ usage: { input: 10, output: 5, cacheRead: 3, cacheWrite: 2, reasoning: 4 } });
  await a.toolStart("long", "bash", { command: "sleep" });
  a.clock.t += 61_000;
  a.ticks[0]!();
  const mid = await mem.collectMetrics(a.providers());
  await a.toolEnd("long", "bash");
  await a.toolStart("sub", "subagent", { agent: "scout", task: "look" });
  await a.toolEnd("sub", "subagent", {
    result: { details: { results: [{ agent: "scout", exitCode: 0, usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, turns: 1 } }] } },
  });
  await a.shutdown();
  const fin = finalMetrics(mem);

  const common = [A.WORKFLOW, A.WORKFLOW_STEP, A.STEP_ROUND, A.HARNESS_NAME_KEY, A.HARNESS_VERSION, A.LOTAN_VERSION, A.DRAIN_EPIC, A.EPIC_ID, A.EPIC_ROOT];
  const expected: Record<string, string[]> = {
    [A.M_TOKEN_USAGE]: [A.GENAI_TOKEN_TYPE, A.GENAI_AGENT, A.GENAI_REQUEST_MODEL, A.GENAI_PROVIDER, ...common],
    [A.M_OPERATION_DURATION]: [A.GENAI_AGENT, A.GENAI_REQUEST_MODEL, A.GENAI_PROVIDER, ...common],
    [A.M_TOOL_CALLS]: [A.GENAI_AGENT, A.GENAI_TOOL_NAME, A.OUTCOME, ...common],
    [A.M_TOOL_DURATION]: [A.GENAI_AGENT, A.GENAI_TOOL_NAME, ...common],
    [A.M_SUBAGENT_CALLS]: [A.GENAI_AGENT, A.AGENT_CHILD, A.AGENT_DEPTH, A.OUTCOME, ...common],
    [A.M_INVOCATIONS]: [A.GENAI_AGENT, A.AGENT_DEPTH, A.OUTCOME, ...common],
    [A.M_TOOL_IN_FLIGHT]: [A.GENAI_AGENT, A.GENAI_TOOL_NAME, ...common],
  };
  for (const [name, keys] of Object.entries(expected)) {
    const pts = name === A.M_TOOL_IN_FLIGHT ? points(mid, name) : points(fin, name);
    assert.ok(pts.length > 0, `${name} missing`);
    for (const p of pts) assert.deepEqual(keysOf(p.attributes), [...keys].sort(), name);
  }
  const sub = points(fin, A.M_SUBAGENT_CALLS)[0]!;
  assert.equal(sub.attributes[A.GENAI_AGENT], "senior-engineer");
  assert.equal(sub.attributes[A.AGENT_CHILD], "scout");
  assert.equal(sub.attributes[A.AGENT_DEPTH], 0);
  assert.equal(points(fin, A.M_INVOCATIONS)[0]!.attributes[A.OUTCOME], "ok");

  const forbidden = [A.BEAD_ID, A.RUN_ID, "trace_id", "span_id", "trace.id", "span.id"];
  for (const rms of [mid, fin]) {
    for (const rm of rms) {
      for (const k of forbidden) assert.equal(rm.resource.attributes[k], undefined, `metric resource carries ${k}`);
      assert.equal(rm.resource.attributes[A.LOTAN_VERSION], "0.9.0");
      for (const sm of rm.scopeMetrics) {
        for (const m of sm.metrics) {
          for (const dp of m.dataPoints) for (const k of forbidden) assert.equal(dp.attributes[k], undefined, `${m.descriptor.name} carries ${k}`);
        }
      }
    }
  }
  assert.ok(mem.spans().length >= 4);
  for (const s of mem.spans()) {
    assert.equal(s.attributes[A.BEAD_ID], "tevel-b1", s.name);
    assert.equal(s.attributes[A.RUN_ID], "run-1", s.name);
  }
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Token semantics (R4)
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Agent model metrics (R5)
test("token types are normalized and broken down by model, persona, workflow and step", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.implement", "mol=m-1 step=s-impl");
  const a = await startAgent(env, mem);
  await a.chat({ model: "model-a", usage: { input: 100, output: 20, cacheRead: 30, cacheWrite: 40 } });
  phase(journal, 3, "build.verify", "mol=m-1 step=s-ver");
  await a.chat({ model: "model-b", usage: { input: 7, output: 3, cacheRead: 0, cacheWrite: 1, reasoning: 2 } });
  await a.shutdown();
  const pts = points(finalMetrics(mem), A.M_TOKEN_USAGE);
  const get = (model: string, type: string) =>
    pts.filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === model && p.attributes[A.GENAI_TOKEN_TYPE] === type);
  assert.deepEqual(get("model-a", "input").map((p) => p.value), [100]);
  assert.deepEqual(get("model-a", "cache_read").map((p) => p.value), [30]);
  assert.deepEqual(get("model-a", "cache_write").map((p) => p.value), [40]);
  assert.deepEqual(get("model-a", "output").map((p) => p.value), [20]);
  assert.equal(get("model-a", "reasoning").length, 0, "reasoning only when the provider reported it");
  assert.deepEqual(get("model-b", "reasoning").map((p) => p.value), [2]);
  assert.equal(get("model-a", "input")[0]!.attributes[A.WORKFLOW_STEP], "implement");
  assert.equal(get("model-b", "input")[0]!.attributes[A.WORKFLOW_STEP], "verify");
  for (const p of pts) {
    assert.equal(p.attributes[A.GENAI_AGENT], "senior-engineer");
    assert.equal(p.attributes[A.WORKFLOW], "build");
  }
  const chatA = byName(mem.spans(), "chat model-a")[0]!;
  assert.equal(chatA.attributes[A.GENAI_USAGE_INPUT], 100);
  assert.equal(chatA.attributes[A.GENAI_USAGE_CACHE_READ], 30);
  assert.equal(chatA.attributes[A.GENAI_USAGE_CACHE_CREATION], 40);
  assert.equal(chatA.attributes[A.GENAI_USAGE_OUTPUT], 20);
  assert.equal(chatA.attributes[A.USAGE_REASONING], undefined);
  assert.equal(byName(mem.spans(), "chat model-b")[0]!.attributes[A.USAGE_REASONING], 2);
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Chat spans (R3)
test("chat span carries the R3 attributes and is ERROR on an error stop reason", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.pi.emit("message_start", { message: { role: "assistant" } });
  a.clock.t += 2500;
  await a.pi.emit(
    "message_end",
    {
      message: {
        role: "assistant", provider: "openai", model: "gpt-x", responseModel: "gpt-x-2026", thinkingLevel: "high",
        usage: { input: 1, output: 2, cacheRead: 0, cacheWrite: 0 }, stopReason: "error", timestamp: 0,
      },
    },
  );
  await a.chat({ model: "fine" });
  await a.shutdown();
  const s = byName(mem.spans(), "chat gpt-x")[0]!;
  assert.equal(s.attributes[A.GENAI_OPERATION], "chat");
  assert.equal(s.attributes[A.GENAI_PROVIDER], "openai");
  assert.equal(s.attributes[A.GENAI_REQUEST_MODEL], "gpt-x");
  assert.equal(s.attributes[A.GENAI_RESPONSE_MODEL], "gpt-x-2026");
  assert.equal(s.attributes[A.REQUEST_EFFORT], "high");
  assert.equal(s.status.code, SpanStatusCode.ERROR);
  assert.equal(byName(mem.spans(), "chat fine")[0]!.status.code, SpanStatusCode.UNSET);
  const dur = points(finalMetrics(mem), A.M_OPERATION_DURATION).find((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "gpt-x")!;
  assert.equal(dur.value, 2.5, "duration runs from message_start to message_end");
  // the last stop reason was "stop", so the invocation is ok
  assert.equal(points(finalMetrics(mem), A.M_INVOCATIONS)[0]!.attributes[A.OUTCOME], "ok");
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Stuck tool watchdog (R3)
test("stuck-tool-watchdog: WARN at 60 s and 120 s in the call's span context, in-flight gauge only while in flight, abort -> interrupted", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv({ LOTAN_TELEMETRY_TOOL_STUCK_SECONDS: "60" });
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.verify", "mol=m-1 step=s-v arm=a1");
  const a = await startAgent(env, mem);
  assert.equal(a.ticks.length, 1, "the watchdog timer starts at session_start");
  await a.toolStart("hang", "bash", { command: "sleep 9999" });
  const start = a.clock.t;
  for (const dt of [30, 59, 60, 90, 119, 120, 150]) {
    a.clock.t = start + dt * 1000;
    a.ticks[0]!();
  }
  const logs = mem.logs();
  assert.equal(logs.length, 2);
  const span = byName(mem.spans(), "execute_tool").length; // still open: not exported yet
  assert.equal(span, 0);
  const inFlight = await mem.collectMetrics(a.providers());
  const g = points(inFlight, A.M_TOOL_IN_FLIGHT);
  assert.equal(g.length, 1);
  assert.equal(g[0]!.value, 150);
  assert.equal(g[0]!.attributes[A.GENAI_AGENT], "senior-engineer");
  assert.equal(g[0]!.attributes[A.GENAI_TOOL_NAME], "bash");

  const ac = new AbortController();
  ac.abort();
  await a.toolEnd("hang", "bash", { isError: true, result: { content: [{ type: "text", text: "Command aborted" }] }, ctx: { signal: ac.signal } });
  const tool = byName(mem.spans(), "execute_tool bash")[0]!;
  assert.equal(tool.attributes[A.TOOL_OUTCOME], "interrupted");
  assert.equal(tool.attributes[A.TOOL_LONG_RUNNING], true);
  assert.equal(tool.status.code, SpanStatusCode.UNSET, "interrupted is not an error");
  for (const [i, l] of logs.entries()) {
    assert.equal(l.severityText, "WARN");
    assert.equal(l.severityNumber, 13);
    assert.equal(l.eventName, A.LOG_TOOL_LONG_RUNNING);
    assert.equal(l.attributes[A.TOOL_ELAPSED_SECONDS], [60, 120][i]);
    assert.equal(l.attributes[A.GENAI_TOOL_NAME], "bash");
    assert.equal(l.attributes[A.GENAI_TOOL_CALL_ID], "hang");
    assert.equal(l.attributes[A.BEAD_ID], "tevel-b1");
    assert.equal(l.attributes[A.EPIC_ID], "tevel-e2");
    assert.equal(l.attributes[A.EPIC_ROOT], "tevel-e1");
    assert.equal(l.attributes[A.WORKFLOW], "build");
    assert.equal(l.attributes[A.WORKFLOW_STEP], "verify");
    assert.equal(l.attributes[A.STEP_ROUND], 1);
    assert.equal(l.attributes[A.STEP_ARM], "a1");
    assert.equal(l.spanContext?.spanId, tool.spanContext().spanId);
    assert.equal(l.spanContext?.traceId, TRACE);
    assert.ok(!JSON.stringify({ a: l.attributes, b: l.body }).includes("sleep 9999"));
  }
  const after = await mem.collectMetrics(a.providers());
  assert.equal(points(after, A.M_TOOL_IN_FLIGHT).length, 0, "no series once nothing is in flight");
  const calls = points(after, A.M_TOOL_CALLS);
  assert.deepEqual(calls.map((p) => p.attributes[A.OUTCOME]), ["interrupted"]);
  await a.shutdown();
  assert.deepEqual(a.cleared, [1], "the timer is stopped at shutdown");
});

test("abort detection: the synthetic 'Operation aborted' result is interrupted; other errors are ERROR", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.toolStart("pre", "bash", {});
  await a.toolEnd("pre", "bash", { isError: true, result: { content: [{ type: "text", text: "Operation aborted" }], details: {} } });
  await a.toolStart("err", "bash", {});
  await a.toolEnd("err", "bash", { isError: true, result: { content: [{ type: "text", text: "exit 1" }] }, ctx: { signal: new AbortController().signal } });
  await a.toolStart("ok", "bash", {});
  const ac = new AbortController();
  ac.abort();
  await a.toolEnd("ok", "bash", { isError: false, ctx: { signal: ac.signal } });
  await a.shutdown();
  const out = Object.fromEntries(byName(mem.spans(), "execute_tool").map((s) => [s.attributes[A.GENAI_TOOL_CALL_ID], s]));
  assert.equal(out.pre!.attributes[A.TOOL_OUTCOME], "interrupted");
  assert.equal(out.err!.attributes[A.TOOL_OUTCOME], "error");
  assert.equal(out.err!.status.code, SpanStatusCode.ERROR);
  assert.equal(out.ok!.attributes[A.TOOL_OUTCOME], "ok");
  assert.equal(out.pre!.attributes[A.TOOL_LONG_RUNNING], undefined);
});

test("a call in flight at shutdown ends incomplete with lotan.span.incomplete=true", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.toolStart("still", "bash", { command: "x" });
  a.clock.t += 5000;
  await a.shutdown();
  await a.shutdown(); // idempotent
  const spans = byName(mem.spans(), "execute_tool bash");
  assert.equal(spans.length, 1);
  assert.equal(spans[0]!.attributes[A.TOOL_OUTCOME], "incomplete");
  assert.equal(spans[0]!.attributes[A.SPAN_INCOMPLETE], true);
  assert.equal(spans[0]!.status.code, SpanStatusCode.UNSET);
  const calls = points(finalMetrics(mem), A.M_TOOL_CALLS);
  assert.deepEqual(calls.map((p) => [p.attributes[A.OUTCOME], p.value]), [["incomplete", 1]]);
  assert.deepEqual(points(finalMetrics(mem), A.M_TOOL_DURATION).map((p) => p.value), [5]);
  assert.equal(points(finalMetrics(mem), A.M_INVOCATIONS).length, 1, "invocations recorded once");
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Worker usage summary fields (R6)
test("the usage file is written atomically with the R6 keys, harness_name and harness_version", async () => {
  const mem = createMemoryExporters();
  const { env, dir } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.chat({ model: "claude-x", usage: { input: 10, output: 5, cacheRead: 3, cacheWrite: 2, reasoning: 1 } });
  await a.tool("t1", "read", {});
  await a.shutdown();
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  // effort is absent: the model call reported no thinking level
  assert.deepEqual(Object.keys(usage).sort(), [
    "cache_read_tokens", "cache_write_tokens", "chat_calls", "harness", "harness_name", "harness_version", "input_tokens",
    "output_tokens", "persona", "provider", "reasoning_tokens", "request_model", "response_model", "steps", "subagent_calls",
    "subagents", "tool_calls", "total_input_tokens", "total_output_tokens",
  ].sort());
  assert.deepEqual(usage.harness, { name: "pi", version: "1.0.4" });
  // no journal position here: the one turn lands on the unpositioned row, complete as it reported every field
  assert.deepEqual(usage.steps, [
    {
      workflow: "", step: "", arm: "",
      input_tokens: 10, output_tokens: 5, cache_read_tokens: 3, cache_write_tokens: 2, reasoning_tokens: 1, complete: true,
    },
  ]);
  assert.equal(usage.persona, "senior-engineer");
  assert.equal(usage.harness_name, "pi");
  assert.equal(usage.harness_version, "1.0.4");
  assert.equal(usage.input_tokens, 10);
  assert.equal(usage.tool_calls, 1);
  assert.equal(usage.chat_calls, 1);
  assert.deepEqual(readdirSync(dir).filter((f) => f.includes(".tmp-")), [], "no temp file left behind");
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness identity (R3)
// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Epic on every span (R1)
// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#lotan version on every signal (R1)
test("harness + drain-epic + epics-version-bead (scheduler): identity comes from the resource on every span and metric point", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  journalEvent(journal, 1, "worker.started");
  phase(journal, 2, "build.implement", "mol=m-1 step=s-impl domain=other bead=tevel-other");
  const a = await startAgent(env, mem);
  await a.chat();
  await a.tool("t1", "bash", { command: "true" });
  await a.shutdown();
  const spans = mem.spans();
  assert.ok(spans.length >= 2);
  for (const s of spans) {
    assert.equal(s.attributes[A.HARNESS_NAME_KEY], "pi");
    assert.equal(s.attributes[A.HARNESS_VERSION], "1.0.4");
    assert.equal(s.attributes[A.DRAIN_EPIC], "tevel-e9", "drain epic comes from the resource, not the report");
    assert.equal(s.attributes[A.DOMAIN], undefined, "a report's domain token is ignored");
    assert.equal(s.attributes[A.EPIC_ID], "tevel-e2");
    assert.equal(s.attributes[A.EPIC_ROOT], "tevel-e1");
    assert.equal(s.resource.attributes[A.LOTAN_VERSION], "0.9.0");
    assert.equal(s.resource.attributes[A.HARNESS_VERSION], "1.0.4");
    assert.equal(s.resource.attributes["service.name"], "lotan");
    assert.equal(s.resource.attributes[A.COMPONENT], "agent");
  }
  const fin = finalMetrics(mem);
  let n = 0;
  for (const name of [A.M_TOKEN_USAGE, A.M_OPERATION_DURATION, A.M_TOOL_CALLS, A.M_TOOL_DURATION, A.M_INVOCATIONS]) {
    for (const p of points(fin, name)) {
      n++;
      assert.equal(p.attributes[A.HARNESS_NAME_KEY], "pi");
      assert.equal(p.attributes[A.HARNESS_VERSION], "1.0.4");
      assert.equal(p.attributes[A.LOTAN_VERSION], "0.9.0");
      assert.equal(p.attributes[A.DRAIN_EPIC], "tevel-e9");
      assert.equal(p.attributes[A.DOMAIN], undefined);
      assert.equal(p.attributes[A.EPIC_ID], "tevel-e2");
      assert.equal(p.attributes[A.EPIC_ROOT], "tevel-e1");
    }
  }
  assert.ok(n >= 8);
});

// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan harness extension telemetry identity and subagent bindings
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Single-namespace metrics, attributes, and service identity
test("every custom span, resource and metric name is lotan-spelled; gen_ai.* and outcome keep theirs", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv({
    OTEL_RESOURCE_ATTRIBUTES: "lotan.bead.id=tevel-b1,lotan.run.id=run-1,lotan.drain.epic=tevel-e9,lotan.version=0.9.0",
  });
  journalEvent(journal, 1, "worker.started");
  const a = await startAgent(env, mem);
  await a.chat();
  await a.tool("t1", "bash", { command: "true" });
  await a.shutdown();
  const legacyKeys = (attrs: Attributes): string[] => Object.keys(attrs).filter((k) => k.startsWith("tevel."));
  const spans = mem.spans();
  assert.ok(spans.length >= 2);
  for (const s of spans) {
    assert.deepEqual(legacyKeys(s.attributes), [], s.name);
    assert.equal(s.attributes["lotan.harness.name"], "pi");
    assert.equal(s.attributes["lotan.drain.epic"], "tevel-e9", "the lotan-spelled resource identity is read");
    assert.deepEqual(legacyKeys(s.resource.attributes), []);
    assert.equal(s.resource.attributes["service.name"], "lotan");
    assert.equal(s.resource.attributes["service.namespace"], "lotan");
    assert.equal(s.resource.attributes["lotan.version"], "0.9.0");
    assert.equal(s.resource.attributes["lotan.component"], "agent");
  }
  assert.ok(spans.some((s) => s.attributes[A.GENAI_OPERATION] !== undefined));
  const fin = finalMetrics(mem);
  const calls = points(fin, A.M_TOOL_CALLS);
  assert.ok(calls.length > 0);
  for (const p of [...calls, ...points(fin, A.M_TOKEN_USAGE)]) {
    assert.deepEqual(legacyKeys(p.attributes), []);
    assert.equal(p.attributes["lotan.version"], "0.9.0");
  }
  assert.ok(calls.every((p) => p.attributes[A.OUTCOME] !== undefined && p.attributes[A.GENAI_TOOL_NAME] === "bash"));
  assert.ok(points(fin, A.M_TOKEN_USAGE).length > 0, "gen_ai.* metrics keep their names");
});

test("without a harness version or resource identity those attributes are absent", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv({ OTEL_RESOURCE_ATTRIBUTES: "" });
  const a = await startAgent(env, mem, { harnessVersion: null });
  await a.chat();
  await a.shutdown();
  const s = byName(mem.spans(), "chat ")[0]!;
  assert.equal(s.attributes[A.HARNESS_NAME_KEY], "pi");
  for (const k of [A.HARNESS_VERSION, A.DRAIN_EPIC, A.EPIC_ID, A.EPIC_ROOT, A.BEAD_ID]) assert.equal(s.attributes[k], undefined, k);
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.equal(usage.harness_version, undefined);
  for (const p of points(finalMetrics(mem), A.M_TOKEN_USAGE)) {
    assert.equal(p.attributes[A.LOTAN_VERSION], undefined);
    assert.equal(p.attributes[A.HARNESS_VERSION], undefined);
  }
});

test("a scheduler pane without TRACEPARENT emits no spans but still records metrics and the usage file", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv({});
  delete env.TRACEPARENT;
  const a = await startAgent(env, mem);
  await a.chat();
  await a.tool("t1", "bash", {});
  await a.shutdown();
  assert.equal(mem.spans().length, 0);
  assert.ok(points(finalMetrics(mem), A.M_TOKEN_USAGE).length > 0);
  assert.equal(JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")).chat_calls, 1);
});

test("malformed events never throw out of a handler", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  for (const ev of ["message_start", "message_end", "tool_execution_start", "tool_call", "tool_execution_end", "before_agent_start"]) {
    for (const payload of [{}, { message: null }, { toolCallId: 5 }, { toolCallId: "x", toolName: "subagent", input: 3 }]) {
      const out = await a.pi.emit(ev, payload as Record<string, unknown>);
      assert.deepEqual(out, [undefined]);
    }
  }
  const cyclic: Record<string, unknown> = {};
  cyclic.self = cyclic;
  await a.toolStart("cyc", "bash", cyclic); // JSON.stringify throws: arguments_bytes is omitted
  await a.toolEnd("cyc", "bash");
  await a.shutdown();
  const s = byName(mem.spans(), "execute_tool bash")[0]!;
  assert.equal(s.attributes[A.TOOL_ARGUMENTS_BYTES], undefined);
  assert.equal(s.attributes[A.TOOL_OUTCOME], "ok");
});

test("a nested call naming a live parent tool call parents to that execute_tool span", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.toolStart("outer", "codemode", { script: "x" });
  await a.pi.emit("tool_execution_start", { toolCallId: "inner", toolName: "read", args: {}, parentToolCallId: "outer" });
  await a.toolEnd("inner", "read");
  await a.toolEnd("outer", "codemode");
  await a.pi.emit("tool_execution_start", { toolCallId: "orphan", toolName: "read", args: {}, parentToolCallId: "gone" });
  await a.toolEnd("orphan", "read");
  await a.shutdown();
  const outer = byName(mem.spans(), "execute_tool codemode")[0]!;
  const [inner, orphan] = byName(mem.spans(), "execute_tool read");
  assert.equal(parentId(inner!), outer.spanContext().spanId);
  assert.equal(parentId(orphan!), WORKER, "an unknown parent call falls back to the session parent");
});

// ---- stuck threshold, persona default, span times, flush budget, fallbacks ----

const hr = (ms: number): [number, number] => [Math.floor(ms / 1000), (ms % 1000) * 1e6];

async function longCallLogs(stuck: string | undefined, seconds: number[]): Promise<number[]> {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv(stuck === undefined ? {} : { LOTAN_TELEMETRY_TOOL_STUCK_SECONDS: stuck });
  if (stuck === undefined) delete env.LOTAN_TELEMETRY_TOOL_STUCK_SECONDS;
  const a = await startAgent(env, mem);
  await a.toolStart("slow", "bash", {});
  const start = a.clock.t;
  const counts: number[] = [];
  for (const s of seconds) {
    a.clock.t = start + s * 1000;
    a.ticks[0]!();
    counts.push(mem.logs().length);
  }
  await a.shutdown();
  return counts;
}

test("the stuck threshold comes from LOTAN_TELEMETRY_TOOL_STUCK_SECONDS (90) and defaults to 600 when unset", async () => {
  assert.deepEqual(await longCallLogs("90", [60, 89, 90, 179, 180]), [0, 0, 1, 1, 2]);
  assert.deepEqual(await longCallLogs(undefined, [60, 120, 599, 600, 1199, 1200]), [0, 0, 0, 1, 1, 2]);
});

test("without LOTAN_AGENT_PERSONA the depth-0 persona is worker (usage file and gen_ai.agent.name)", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  delete env.LOTAN_AGENT_PERSONA;
  const a = await startAgent(env, mem);
  await a.chat();
  await a.tool("t", "read", {});
  await a.shutdown();
  assert.equal(JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")).persona, "worker");
  const pts = [A.M_TOKEN_USAGE, A.M_TOOL_CALLS, A.M_INVOCATIONS].flatMap((n) => points(finalMetrics(mem), n));
  assert.ok(pts.length >= 6);
  for (const p of pts) assert.equal(p.attributes[A.GENAI_AGENT], "worker");
});

test("chat and execute_tool span start and end times follow the harness events on the fake clock", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  a.clock.t = T0 + 10_250;
  await a.chat({ model: "timed" }); // message_start at +10.25 s, message_end 1 s later
  a.clock.t = T0 + 20_125;
  await a.toolStart("tm", "bash", {});
  a.clock.t += 3_000;
  await a.toolEnd("tm", "bash"); // +500 ms inside toolEnd
  await a.shutdown();
  const chat = byName(mem.spans(), "chat timed")[0]!;
  assert.deepEqual(chat.startTime, hr(T0 + 10_250));
  assert.deepEqual(chat.endTime, hr(T0 + 11_250));
  const tool = byName(mem.spans(), "execute_tool bash")[0]!;
  assert.deepEqual(tool.startTime, hr(T0 + 20_125));
  assert.deepEqual(tool.endTime, hr(T0 + 23_625));
});

/** A span exporter recording forceFlush/shutdown; `hang` makes both never settle. */
function recordingSpanExporter(calls: string[], hang: boolean): SpanExporter {
  const never = new Promise<void>(() => {});
  return {
    export: (_spans, cb) => cb({ code: 0 }),
    forceFlush: () => {
      calls.push("forceFlush");
      return hang ? never : Promise.resolve();
    },
    shutdown: () => {
      calls.push("shutdown");
      return hang ? never : Promise.resolve();
    },
  };
}

async function shutdownWith(hang: boolean, budget: number): Promise<{ calls: string[]; elapsed: number }> {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const calls: string[] = [];
  const pi = new FakePi();
  const kept = keep(mem);
  await register(pi, {
    readOTLPFile: NO_OTLP_FILE,
    env, harnessVersion: "1.0.4", now: Date.now, tmpdir: tmpdir(), run: async () => ({ code: null, stdout: "" }),
    test: { ...kept, spanExporter: recordingSpanExporter(calls, hang) },
    setInterval: () => 0, clearInterval: () => {}, stderr: () => {}, flushBudgetMs: budget,
  });
  await pi.emit("session_start", {});
  const t0 = performance.now();
  let timer: NodeJS.Timeout | undefined;
  const outcome = await Promise.race([
    pi.emit("session_shutdown", { reason: "quit" }).then((r) => ({ r })),
    new Promise<"timeout">((res) => (timer = setTimeout(() => res("timeout"), 1500))),
  ]);
  clearTimeout(timer);
  assert.notEqual(outcome, "timeout", "shutdown did not resolve within its flush budget");
  assert.deepEqual((outcome as { r: unknown[] }).r, [undefined]);
  return { calls, elapsed: performance.now() - t0 };
}

test("shutdown force-flushes, then shuts the providers down", async () => {
  const { calls } = await shutdownWith(false, 2000);
  assert.deepEqual(calls, ["forceFlush", "shutdown"]);
});

test("an exporter that never completes cannot hold shutdown past the flush budget", async () => {
  const { calls, elapsed } = await shutdownWith(true, 50);
  assert.deepEqual(calls, ["forceFlush", "shutdown"], "both are still attempted, in order");
  assert.ok(elapsed < 1000, `shutdown took ${elapsed} ms with a 50 ms budget`);
});

test("effort falls back to ctx.thinkingLevel; start falls back to message.timestamp; non-assistant message_start is ignored", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  a.clock.t = T0 + 1_000;
  await a.pi.emit("message_start", { message: { role: "user" } }); // must not start the chat timer
  a.clock.t = T0 + 9_000;
  await a.pi.emit(
    "message_end",
    { message: { role: "assistant", provider: "p", model: "fallback", usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0 }, stopReason: "stop", timestamp: T0 + 7_000 } },
    { thinkingLevel: "low" },
  );
  await a.shutdown();
  const s = byName(mem.spans(), "chat fallback")[0]!;
  assert.equal(s.attributes[A.REQUEST_EFFORT], "low");
  assert.deepEqual(s.startTime, hr(T0 + 7_000));
  assert.deepEqual(s.endTime, hr(T0 + 9_000));
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Agent model metrics (R5)
test("gen_ai token and duration metrics carry lotan.request.effort; omitted when unknown; no lotan.agent.* metric carries it", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.pi.emit(
    "message_end",
    { message: { role: "assistant", provider: "p", model: "with-effort", usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0 }, stopReason: "stop", thinkingLevel: "high" } },
    {},
  );
  await a.chat({ model: "no-effort" });
  await a.tool("t1", "read", {});
  await a.shutdown();
  const span = byName(mem.spans(), "chat with-effort")[0]!;
  for (const name of [A.M_TOKEN_USAGE, A.M_OPERATION_DURATION]) {
    const mine = points(finalMetrics(mem), name).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "with-effort");
    assert.ok(mine.length > 0);
    for (const p of mine) assert.equal(p.attributes[A.REQUEST_EFFORT], span.attributes[A.REQUEST_EFFORT]);
    assert.equal(span.attributes[A.REQUEST_EFFORT], "high");
    const none = points(finalMetrics(mem), name).filter((p) => p.attributes[A.GENAI_REQUEST_MODEL] === "no-effort");
    assert.ok(none.length > 0);
    for (const p of none) assert.ok(!(A.REQUEST_EFFORT in p.attributes));
  }
  for (const name of [A.M_TOOL_CALLS, A.M_TOOL_DURATION, A.M_INVOCATIONS]) {
    for (const p of points(finalMetrics(mem), name)) assert.ok(!(A.REQUEST_EFFORT in p.attributes), name);
  }
});

test("a provider reporting reasoning: 0 yields lotan.usage.reasoning_tokens=0 and a reasoning point of 0", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  await a.chat({ model: "zero", usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, reasoning: 0 } });
  await a.shutdown();
  assert.equal(byName(mem.spans(), "chat zero")[0]!.attributes[A.USAGE_REASONING], 0);
  const r = points(finalMetrics(mem), A.M_TOKEN_USAGE).filter((p) => p.attributes[A.GENAI_TOKEN_TYPE] === "reasoning");
  assert.deepEqual(r.map((p) => p.value), [0]);
});

test("the lotan --version lookup runs only in manual mode, never in a scheduler pane", async () => {
  const bin = mkdtempSync(join(tmpdir(), "adapter-bin-"));
  writeFileSync(join(bin, "lotan"), "#!/bin/sh\nexit 0\n");
  chmodSync(join(bin, "lotan"), 0o755);
  const calls: string[][] = [];
  const run: Runner = async (file, args) => {
    calls.push([file, ...args]);
    return { code: 0, stdout: "7.7.7\n" };
  };
  const mem = createMemoryExporters();
  const { env } = schedulerEnv({ PATH: bin, OTEL_RESOURCE_ATTRIBUTES: "lotan.bead.id=tevel-b1" });
  const a = await startAgent(env, mem, { run });
  await a.chat();
  await a.shutdown();
  assert.deepEqual(calls, []);
  for (const p of points(finalMetrics(mem), A.M_TOKEN_USAGE)) assert.equal(p.attributes[A.LOTAN_VERSION], undefined);
  // fixture honesty: the same stub IS consulted in a manual session
  const manualMem = createMemoryExporters();
  const m = await startAgent({ OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", PATH: bin }, manualMem, { run });
  await m.chat();
  await m.shutdown();
  assert.equal(calls.length, 1);
  assert.equal(points(finalMetrics(manualMem), A.M_TOKEN_USAGE)[0]!.attributes[A.LOTAN_VERSION], "7.7.7");
});
