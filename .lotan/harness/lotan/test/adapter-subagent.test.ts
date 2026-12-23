// Subagent (depth n) tests: cross-process parenting through the binding channel, roll-up, degraded
// in-process children and position/identity taken from the binding.
import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { ReadableSpan } from "@opentelemetry/sdk-trace-base";
import type { ResourceMetrics } from "@opentelemetry/sdk-metrics";
import register from "../src/adapter.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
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

// ---- fixtures ----

const TRACE = "4bf92f3577b34da6a3ce929d0e0e4736";
const WORKER = "00f067aa0ba902b7";
const NS = "lotan-telemetry/1";
const RA =
  "lotan.bead.id=tevel-b1,lotan.run.id=run-1,lotan.epic.id=tevel-e2,lotan.epic.root=tevel-e1,lotan.version=0.9.0";

function schedulerEnv(): { env: Record<string, string | undefined>; journal: string; dir: string } {
  const dir = mkdtempSync(join(tmpdir(), "adapter-sub-"));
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
      LOTAN_AGENT_PERSONA: "worker-persona",
      OTEL_RESOURCE_ATTRIBUTES: RA,
      PATH: "",
    },
  };
}

function phase(path: string, seq: number, p: string, detail = ""): void {
  appendFileSync(path, JSON.stringify({ actor: "worker", data: { phase: p, detail }, event: "worker.phase", run: "run-1", seq, ts: new Date(T0).toISOString() }) + "\n");
}
function started(path: string, seq: number): void {
  appendFileSync(path, JSON.stringify({ actor: "worker", data: {}, event: "worker.started", run: "run-1", seq, ts: new Date(T0).toISOString() }) + "\n");
}

function bindingOf(input: Record<string, unknown>): Record<string, unknown> {
  const eb = input.extensionBindings as Record<string, Record<string, unknown>> | undefined;
  assert.ok(eb && eb[NS], "the tool_call hook injected the binding");
  return eb[NS];
}

/**
 * A child process environment as the pi-subagents runner builds it: the parent's environment is
 * inherited (TRACEPARENT, usage file and position file included — the child must ignore all three)
 * plus the binding channel.
 */
function childEnv(parent: Record<string, string | undefined>, binding: Record<string, unknown>, extra: Record<string, string> = {}) {
  return { ...parent, PI_SUBAGENT_EXTENSION_BINDINGS: JSON.stringify({ [NS]: binding, "other/1": { x: 1 } }), ...extra };
}

const byName = (spans: ReadableSpan[], prefix: string): ReadableSpan[] => spans.filter((s) => s.name.startsWith(prefix));
const childrenOf = (spans: ReadableSpan[], id: string): ReadableSpan[] => spans.filter((s) => s.parentSpanContext?.spanId === id);

// ---- tests ----

async function spawnTwo() {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  started(journal, 1);
  phase(journal, 2, "build.verify", "mol=m-1 step=s-v1 arm=a1");
  phase(journal, 3, "build.fix", "mol=m-1 step=s-f1");
  phase(journal, 4, "build.verify", "mol=m-1 step=s-v2 arm=a1");
  const processTraceparent = process.env.TRACEPARENT;
  const parentEnvTraceparent = env.TRACEPARENT;
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "reviewer", tasks: [{ task: "a" }, { task: "b" }] };
  await parent.toolStart("spawn-1", "subagent", input);
  const b = bindingOf(input);
  // The parent's journal moves on while the children run.
  phase(journal, 5, "build.land", "mol=m-1 step=s-land");
  // A stale inherited resource (no lotan version) must lose to the binding.
  const stale = { OTEL_RESOURCE_ATTRIBUTES: "lotan.epic.id=stale,lotan.epic.root=stale" };
  const posFile = join(mkdtempSync(join(tmpdir(), "inherited-pos-")), "pos");
  writeFileSync(posFile, "other.step mol=zz step=zz\n");
  const kids = [
    await startAgent(childEnv(env, b, { ...stale, LOTAN_TELEMETRY_POSITION_FILE: posFile }), mem, { clock: parent.clock }),
    await startAgent(childEnv(env, b, stale), mem, { clock: parent.clock }),
  ];
  const own = [
    { input: 100, output: 10 },
    { input: 200, output: 20 },
  ];
  for (const [i, k] of kids.entries()) {
    await k.chat({ model: `kid-${i}`, usage: { ...own[i]!, cacheRead: 0, cacheWrite: 0 } });
    await k.tool(`kid-tool-${i}`, "read", { path: "x" });
  }
  for (const k of kids) await k.shutdown();
  const usageBeforeParentShutdown = existsSync(env.LOTAN_USAGE_FILE!);
  await parent.toolEnd("spawn-1", "subagent", {
    // the harness's foreground report is present, but sink lines arrived: no degraded spans
    result: { details: { results: [{ agent: "reviewer", exitCode: 0, usage: { input: 1, output: 1 } }, { agent: "reviewer", exitCode: 0, usage: { input: 1, output: 1 } }] } },
  });
  await parent.chat({ model: "parent", usage: { input: 1000, output: 100, cacheRead: 0, cacheWrite: 0 } });
  await parent.shutdown();
  return { mem, env, b, processTraceparent, parentEnvTraceparent, usageBeforeParentShutdown };
}

test("cross-process-parenting: two children of one execute_tool span parent to it in the worker's trace; parent TRACEPARENT unchanged", async () => {
  const r = await spawnTwo();
  const spans = r.mem.spans();
  const tool = byName(spans, "execute_tool subagent")[0]!;
  assert.equal(tool.spanContext().traceId, TRACE);
  assert.equal(r.b.traceparent, `00-${TRACE}-${tool.spanContext().spanId}-01`);
  const invokes = byName(spans, "invoke_agent ");
  assert.equal(invokes.length, 2);
  for (const s of invokes) {
    assert.equal(s.parentSpanContext?.spanId, tool.spanContext().spanId);
    assert.equal(s.spanContext().traceId, TRACE);
    assert.equal(s.attributes[A.AGENT_DEGRADED], undefined);
    assert.equal(s.attributes[A.AGENT_DEPTH], 1);
    assert.equal(s.attributes[A.GENAI_AGENT], "reviewer");
    assert.equal(s.name, "invoke_agent reviewer");
    // each child's chat and tool spans hang under its own invoke_agent span, not under TRACEPARENT
    assert.equal(childrenOf(spans, s.spanContext().spanId).length, 2);
  }
  assert.equal(childrenOf(spans, WORKER).length, 0, "no child span parents to the inherited TRACEPARENT");
  assert.equal(r.parentEnvTraceparent, `00-${TRACE}-${WORKER}-01`);
  assert.equal(r.env.TRACEPARENT, r.parentEnvTraceparent, "the parent's env TRACEPARENT is unchanged after the spawn");
  assert.equal(process.env.TRACEPARENT, r.processTraceparent, "process.env TRACEPARENT is unchanged after the spawn");
  assert.equal(byName(spans, "invoke_agent ").filter((s) => s.attributes[A.AGENT_DEGRADED] === true).length, 0);
});

test("children's sink lines reach the parent's roll-up and subagent.calls per child persona; children never write the usage file", async () => {
  const r = await spawnTwo();
  assert.equal(r.usageBeforeParentShutdown, false, "a child ignores the inherited LOTAN_USAGE_FILE");
  const usage = JSON.parse(readFileSync(r.env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.equal(usage.input_tokens, 1000);
  assert.equal(usage.total_input_tokens, 1300);
  assert.equal(usage.total_output_tokens, 130);
  assert.equal(usage.subagent_calls, 2);
  // the two children differ in model: one row each, with their own tokens; they reported no reasoning
  assert.deepEqual(usage.subagents, [
    {
      workflow: "build", step: "verify", round: 2, arm: "a1", persona: "reviewer", provider: "anthropic", model: "kid-0", count: 1,
      input_tokens: 100, output_tokens: 10, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, complete: false,
    },
    {
      workflow: "build", step: "verify", round: 2, arm: "a1", persona: "reviewer", provider: "anthropic", model: "kid-1", count: 1,
      input_tokens: 200, output_tokens: 20, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, complete: false,
    },
  ]);
  const calls = points(finalMetrics(r.mem), A.M_SUBAGENT_CALLS).filter((p) => p.attributes[A.GENAI_AGENT] === "worker-persona");
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.value, 2);
  assert.equal(calls[0]!.attributes[A.AGENT_CHILD], "reviewer");
  assert.equal(calls[0]!.attributes[A.AGENT_DEPTH], 0);
});

test("a subagent takes its position from the binding after the parent's journal moves on (spans and metrics)", async () => {
  const r = await spawnTwo();
  assert.equal(r.b.workflow, "build");
  assert.equal(r.b.step, "verify");
  assert.equal(r.b.round, 2);
  assert.equal(r.b.arm, "a1");
  const parentChat = byName(r.mem.spans(), "chat parent")[0]!;
  assert.equal(parentChat.attributes[A.WORKFLOW_STEP], "land", "fixture honesty: the parent moved on");
  for (const i of [0, 1]) {
    const s = byName(r.mem.spans(), `chat kid-${i}`)[0]!;
    assert.equal(s.attributes[A.WORKFLOW], "build");
    assert.equal(s.attributes[A.WORKFLOW_STEP], "verify");
    assert.equal(s.attributes[A.STEP_ROUND], 2);
    assert.equal(s.attributes[A.STEP_ARM], "a1");
  }
  const kidPts = points(finalMetrics(r.mem), A.M_TOKEN_USAGE).filter((p) => String(p.attributes[A.GENAI_REQUEST_MODEL]).startsWith("kid-"));
  assert.equal(kidPts.length, 8);
  for (const p of kidPts) {
    assert.equal(p.attributes[A.WORKFLOW], "build");
    assert.equal(p.attributes[A.WORKFLOW_STEP], "verify");
    assert.equal(p.attributes[A.STEP_ROUND], 2);
  }
});

test("harness + epics-version-bead (subagent): epics, bead, run and lotan version come from the binding", async () => {
  const r = await spawnTwo();
  assert.equal(r.b.domain, undefined);
  assert.equal(r.b.lotan_version, "0.9.0");
  const kidSpans = r.mem.spans().filter((s) => s.attributes[A.STEP_ARM] === "a1");
  assert.ok(kidSpans.length >= 6, "chat, execute_tool and invoke_agent of both children");
  for (const s of kidSpans) {
    assert.equal(s.attributes[A.DOMAIN], undefined, s.name);
    assert.equal(s.attributes[A.EPIC_ID], "tevel-e2");
    assert.equal(s.attributes[A.EPIC_ROOT], "tevel-e1");
    assert.equal(s.attributes[A.BEAD_ID], "tevel-b1");
    assert.equal(s.attributes[A.RUN_ID], "run-1");
    assert.equal(s.attributes[A.HARNESS_NAME_KEY], "pi");
    assert.equal(s.attributes[A.HARNESS_VERSION], "1.0.4");
    assert.equal(s.resource.attributes[A.LOTAN_VERSION], "0.9.0");
  }
  const kidPts = [A.M_TOKEN_USAGE, A.M_TOOL_CALLS, A.M_INVOCATIONS].flatMap((n) =>
    points(finalMetrics(r.mem), n).filter((p) => p.attributes[A.GENAI_AGENT] === "reviewer"),
  );
  assert.ok(kidPts.length >= 10);
  for (const p of kidPts) {
    assert.equal(p.attributes[A.DOMAIN], undefined);
    assert.equal(p.attributes[A.EPIC_ID], "tevel-e2");
    assert.equal(p.attributes[A.EPIC_ROOT], "tevel-e1");
    assert.equal(p.attributes[A.LOTAN_VERSION], "0.9.0");
    assert.equal(p.attributes[A.HARNESS_VERSION], "1.0.4");
  }
  const inv = points(finalMetrics(r.mem), A.M_INVOCATIONS).filter((p) => p.attributes[A.GENAI_AGENT] === "reviewer");
  // one invocation per child process (each has its own MeterProvider)
  assert.deepEqual(inv.map((p) => [p.attributes[A.AGENT_DEPTH], p.value]), [[1, 1], [1, 1]]);
});

// @spec-ref: openspec/specs/lotan/observability/spec.md#Invoke-agent spans (R3)
test("invoke_agent carries the R3 attributes: models, provider, effort, own usage, totals, depth and counts", async () => {
  const r = await spawnTwo();
  const s = byName(r.mem.spans(), "invoke_agent ").find((x) => x.attributes[A.GENAI_USAGE_INPUT] === 200)!;
  assert.ok(s);
  assert.equal(s.attributes[A.GENAI_OPERATION], "invoke_agent");
  assert.equal(s.attributes[A.GENAI_REQUEST_MODEL], "kid-1");
  assert.equal(s.attributes[A.GENAI_RESPONSE_MODEL], "kid-1");
  assert.equal(s.attributes[A.GENAI_PROVIDER], "anthropic");
  assert.equal(s.attributes[A.GENAI_USAGE_OUTPUT], 20);
  assert.equal(s.attributes[A.GENAI_USAGE_CACHE_READ], 0);
  assert.equal(s.attributes[A.GENAI_USAGE_CACHE_CREATION], 0);
  assert.equal(s.attributes[A.USAGE_TOTAL_INPUT], 200);
  assert.equal(s.attributes[A.USAGE_TOTAL_OUTPUT], 20);
  assert.equal(s.attributes[A.AGENT_TOOL_CALLS], 1);
  assert.equal(s.attributes[A.AGENT_SUBAGENT_CALLS], 0);
  assert.equal(s.startTime[0], Math.floor(T0 / 1000), "the invoke_agent span starts at session start");
});

// @spec-ref: openspec/specs/lotan/observability/spec.md#Degraded in-process subagents (R3)
test("degraded span for an in-process child: one invoke_agent with lotan.agent.degraded=true and no children", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  started(journal, 1);
  phase(journal, 2, "build.implement", "mol=m-1 step=s-impl");
  const a = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "scout", task: "look" };
  await a.toolStart("fg", "subagent", input);
  bindingOf(input);
  await a.toolEnd("fg", "subagent", {
    result: { details: { mode: "single", results: [{ agent: "scout", exitCode: 0, model: "anthropic/claude-z", usage: { input: 40, output: 4, cacheRead: 1, cacheWrite: 2, turns: 1 } }] } },
  });
  await a.shutdown();
  const tool = byName(mem.spans(), "execute_tool subagent")[0]!;
  const deg = byName(mem.spans(), "invoke_agent ");
  assert.equal(deg.length, 1);
  assert.equal(deg[0]!.attributes[A.AGENT_DEGRADED], true);
  assert.equal(deg[0]!.parentSpanContext?.spanId, tool.spanContext().spanId);
  assert.equal(childrenOf(mem.spans(), deg[0]!.spanContext().spanId).length, 0);
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.equal(usage.total_input_tokens, 40);
  assert.equal(usage.subagent_calls, 1);
});

// @spec-ref: openspec/specs/lotan/harness/spec.md#Stock pi-subagents behaviours relied on
// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan harness extension telemetry identity and subagent bindings
// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan replaces the user telemetry extension
test("no degraded span for background launches; a line appended later reaches the roll-up by shutdown", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const a = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "bg", task: "later", async: true };
  await a.toolStart("bg-1", "subagent", input);
  const b = bindingOf(input);
  await a.toolEnd("bg-1", "subagent", { result: { details: { asyncId: "r1", results: [] } } });
  assert.equal(byName(mem.spans(), "invoke_agent ").length, 0);
  // the detached child finishes after the spawning call returned
  const kid = await startAgent(childEnv(env, b), mem, { clock: a.clock });
  await kid.chat({ usage: { input: 70, output: 7, cacheRead: 0, cacheWrite: 0 } });
  await kid.shutdown();
  await a.shutdown();
  assert.equal(byName(mem.spans(), "invoke_agent ").filter((s) => s.attributes[A.AGENT_DEGRADED] === true).length, 0);
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.equal(usage.total_input_tokens, 70);
  assert.equal(usage.subagent_calls, 1);
});

// @spec-ref: openspec/specs/lotan/observability/spec.md#Invoke-agent spans (R3)
test("rollup-equality: two children with one grandchild each; totals equal the sum of every agent's own tokens", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  started(journal, 1);
  phase(journal, 2, "build.impl", "mol=m-1 step=s-i1");
  const root = await startAgent(env, mem);
  const own: Record<string, [number, number]> = { root: [1000, 100], c1: [100, 10], c2: [200, 20], g1: [10, 1], g2: [20, 2], late: [50, 5] };
  // every turn reports all five token fields (reasoning 2), so every row is complete
  const chat = (a: Agent, who: string) => a.chat({ model: who, usage: { input: own[who]![0], output: own[who]![1], cacheRead: 5, cacheWrite: 5, reasoning: 2 } });
  await chat(root, "root");
  const rin: Record<string, unknown> = { agent: "child", tasks: [{}, {}] };
  await root.toolStart("r-spawn", "subagent", rin);
  const rb = bindingOf(rin);
  for (const [c, g] of [["c1", "g1"], ["c2", "g2"]] as const) {
    const child = await startAgent(childEnv(env, rb), mem, { clock: root.clock });
    await chat(child, c);
    const cin: Record<string, unknown> = { agent: "grandchild", task: "x" };
    await child.toolStart(`${c}-spawn`, "subagent", cin);
    const cb = bindingOf(cin);
    assert.equal(cb.depth, 2);
    const grand = await startAgent(childEnv(env, cb), mem, { clock: root.clock });
    await chat(grand, g);
    await grand.shutdown();
    await child.toolEnd(`${c}-spawn`, "subagent", { result: { details: { asyncId: `bg-${c}` } } });
    await child.shutdown();
  }
  await root.toolEnd("r-spawn", "subagent", { result: { details: { asyncId: "bg-root" } } });
  phase(journal, 3, "build.verify", "mol=m-1 step=s-v1");
  await chat(root, "late");
  await root.shutdown();

  const sumIn = Object.values(own).reduce((s, [i]) => s + i, 0);
  const sumOut = Object.values(own).reduce((s, [, o]) => s + o, 0);
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.equal(usage.total_input_tokens, sumIn);
  assert.equal(usage.total_output_tokens, sumOut);
  assert.equal(usage.subagent_calls, 2);
  type Entry = { persona: string; count: number; complete: boolean } & Record<string, number>;
  const entries = usage.subagents as Entry[];
  const byPersona = (persona: string): Entry[] => entries.filter((e) => e.persona === persona);
  const sum = (rows: Entry[], f: string): number => rows.reduce((t, e) => t + e[f]!, 0);
  assert.deepEqual(
    ["child", "grandchild"].map((p) => [p, sum(byPersona(p), "count")]),
    [["child", 2], ["grandchild", 2]],
  );
  // per-entry tokens are each descendant's OWN usage: the entries sum to everything below the root
  assert.equal(sum(entries, "input_tokens"), own.c1![0] + own.c2![0] + own.g1![0] + own.g2![0]);
  assert.equal(sum(entries, "output_tokens"), own.c1![1] + own.c2![1] + own.g1![1] + own.g2![1]);
  assert.equal(sum(byPersona("child"), "input_tokens"), 300);
  assert.equal(sum(byPersona("grandchild"), "input_tokens"), 30);
  for (const f of ["cache_read_tokens", "cache_write_tokens"]) assert.equal(sum(entries, f), 20, f);
  assert.equal(sum(entries, "reasoning_tokens"), 8);
  assert.equal(entries.every((e) => e.complete), true);
  assert.equal(sumIn, usage.input_tokens as number + sum(entries, "input_tokens"));
  // the root's own usage per top-level position: impl holds the first turn, verify the later one
  assert.deepEqual(usage.steps, [
    {
      workflow: "build", step: "impl", round: 1, arm: "",
      input_tokens: 1000, output_tokens: 100, cache_read_tokens: 5, cache_write_tokens: 5, reasoning_tokens: 2, complete: true,
    },
    {
      workflow: "build", step: "verify", round: 1, arm: "",
      input_tokens: 50, output_tokens: 5, cache_read_tokens: 5, cache_write_tokens: 5, reasoning_tokens: 2, complete: true,
    },
  ]);
  // each child's invoke_agent span: its own tokens plus its grandchild's
  const inv = byName(mem.spans(), "invoke_agent child");
  assert.deepEqual(inv.map((s) => s.attributes[A.USAGE_TOTAL_INPUT]).sort(), [110, 220]);
  assert.deepEqual(inv.map((s) => s.attributes[A.USAGE_TOTAL_OUTPUT]).sort(), [11, 22]);
  const grand = byName(mem.spans(), "invoke_agent grandchild");
  assert.equal(grand.length, 2);
  for (const g of grand) {
    assert.equal(g.attributes[A.AGENT_DEPTH], 2);
    const parentTool = mem.spans().find((s) => s.spanContext().spanId === g.parentSpanContext?.spanId)!;
    assert.equal(parentTool.name, "execute_tool subagent");
    assert.equal(parentTool.attributes[A.GENAI_TOOL_CALL_ID] === "c1-spawn" || parentTool.attributes[A.GENAI_TOOL_CALL_ID] === "c2-spawn", true);
  }
});

test("a child without a persona in its binding names itself from the active_agent tag, else 'subagent'", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { tasks: [{ agent: "x" }] }; // no top-level agent: no binding persona
  await parent.toolStart("s", "subagent", input);
  const b = bindingOf(input);
  assert.equal(b.persona, undefined);
  const tagged = await startAgent(childEnv(env, b), mem, { clock: parent.clock });
  await tagged.pi.emit("before_agent_start", { prompt: "go", systemPrompt: '<active_agent name="code-reviewer"/>\n\nYou are...' });
  await tagged.chat({ model: "tagged" });
  await tagged.shutdown();
  const anon = await startAgent(childEnv(env, b), mem, { clock: parent.clock });
  await anon.pi.emit("before_agent_start", { prompt: "go", systemPrompt: "no tag here" });
  await anon.chat({ model: "anon" });
  await anon.shutdown();
  const names = byName(mem.spans(), "invoke_agent ").map((s) => s.name).sort();
  assert.deepEqual(names, ["invoke_agent code-reviewer", "invoke_agent subagent"]);
  const agents = points(finalMetrics(mem), A.M_TOKEN_USAGE).map((p) => p.attributes[A.GENAI_AGENT]);
  assert.ok(agents.includes("code-reviewer") && agents.includes("subagent"));
});

test("a binding without a traceparent emits no spans, only metrics and its sink line", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  // a sink as the spawner names it, in the sink directory the child itself computes
  const sink = join(env.LOTAN_STATE_DIR!, "telemetry", "usage", "0123456789abcdef.jsonl");
  mkdirSync(join(sink, ".."), { recursive: true }); // the spawner created it
  const b = { depth: 1, persona: "loner", usage_sink: sink, domain: "agentic" }; // a legacy binding domain is accepted and ignored
  const kid = await startAgent(childEnv(env, b), mem);
  await kid.chat({ usage: { input: 9, output: 1, cacheRead: 0, cacheWrite: 0 } });
  await kid.tool("t", "bash", {});
  await kid.shutdown();
  assert.equal(mem.spans().length, 0);
  const pts = points(finalMetrics(mem), A.M_TOKEN_USAGE);
  assert.ok(pts.length > 0);
  assert.equal(pts[0]!.attributes[A.DOMAIN], undefined);
  const line = JSON.parse(readFileSync(sink, "utf8").trim()) as Record<string, unknown>;
  assert.equal(line.persona, "loner");
  assert.equal(line.input, 9);
  assert.equal(line.tool_calls, 1);
  assert.equal(existsSync(env.LOTAN_USAGE_FILE!), false);
});

test("an errored last model call makes the subagent's invocation outcome error; aborted -> interrupted", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  for (const [stop, want] of [["error", "error"], ["aborted", "interrupted"]] as const) {
    const kid = await startAgent(childEnv(env, { depth: 1, persona: `p-${stop}` }), mem);
    await kid.chat({ stopReason: stop });
    await kid.shutdown();
    const inv = points(finalMetrics(mem), A.M_INVOCATIONS).filter((p) => p.attributes[A.GENAI_AGENT] === `p-${stop}`);
    assert.deepEqual(inv.map((p) => p.attributes[A.OUTCOME]), [want]);
  }
});

test("the binding is snapshotted at load: a later overwrite of the channel (the next child) does not change this child", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "first" };
  await parent.toolStart("s1", "subagent", input);
  const b = bindingOf(input);
  const kidEnv = childEnv(env, b);
  const pi = new FakePi();
  let providers: Providers | undefined;
  await register(pi, {
    readOTLPFile: NO_OTLP_FILE,
    env: kidEnv, harnessVersion: "1.0.4", now: () => parent.clock.t, tmpdir: tmpdir(), run: async () => ({ code: null, stdout: "" }),
    test: keep(mem), setInterval: () => 0, clearInterval: () => {}, stderr: () => {}, flushBudgetMs: 2000,
    onProviders: (p) => (providers = p),
  });
  // the runner applies the NEXT child's binding before this child reaches session_start
  kidEnv.PI_SUBAGENT_EXTENSION_BINDINGS = JSON.stringify({ [NS]: { depth: 5, persona: "second", traceparent: `00-${TRACE}-1111111111111111-01` } });
  await pi.emit("session_start", {});
  assert.ok(providers);
  await pi.emit("session_shutdown", { reason: "quit" });
  const inv = byName(mem.spans(), "invoke_agent ");
  assert.equal(inv.length, 1);
  assert.equal(inv[0]!.name, "invoke_agent first");
  assert.equal(inv[0]!.attributes[A.AGENT_DEPTH], 1);
  assert.equal(inv[0]!.parentSpanContext?.spanId, String(b.traceparent).split("-")[2]);
});

test("the usage sinks a spawner created are removed at its shutdown", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "bg" };
  await parent.toolStart("s", "subagent", input);
  const b = bindingOf(input);
  const sink = String(b.usage_sink);
  await parent.toolEnd("s", "subagent", { result: { details: { asyncId: "a1" } } });
  const kid = await startAgent(childEnv(env, b), mem, { clock: parent.clock });
  await kid.chat();
  await kid.shutdown();
  assert.equal(existsSync(sink), true, "fixture honesty: the child wrote its sink line");
  await parent.shutdown();
  assert.equal(existsSync(sink), false);
  assert.equal(JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")).subagent_calls, 1, "drained before removal");
});

test("a background child's subagent.calls point keeps the SPAWN step when drained at a later step (matches the usage file)", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  started(journal, 1);
  phase(journal, 2, "build.impl", "mol=m-1 step=s-i1");
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "bg", async: true };
  await parent.toolStart("bg-1", "subagent", input);
  const b = bindingOf(input);
  await parent.toolEnd("bg-1", "subagent", { result: { details: { asyncId: "r1", results: [] } } });
  // the parent moves on to another step; the detached child reports only then
  phase(journal, 3, "build.verify", "mol=m-1 step=s-v1");
  const kid = await startAgent(childEnv(env, b), mem, { clock: parent.clock });
  await kid.chat();
  await kid.shutdown();
  await parent.tool("t-later", "bash", {}); // drains every pending sink at step verify
  await parent.shutdown();
  const usage = JSON.parse(readFileSync(env.LOTAN_USAGE_FILE!, "utf8")) as Record<string, unknown>;
  assert.deepEqual(usage.subagents, [
    {
      workflow: "build", step: "impl", round: 1, arm: "", persona: "bg", provider: "anthropic", model: "claude-x", count: 1,
      input_tokens: 10, output_tokens: 5, cache_read_tokens: 3, cache_write_tokens: 2, reasoning_tokens: 0, complete: false,
    },
  ]);
  const calls = points(finalMetrics(mem), A.M_SUBAGENT_CALLS).filter((p) => p.attributes[A.GENAI_AGENT] === "worker-persona");
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.attributes[A.WORKFLOW], "build");
  assert.equal(calls[0]!.attributes[A.WORKFLOW_STEP], "impl");
  assert.equal(calls[0]!.attributes[A.STEP_ROUND], 1);
  const bash = byName(mem.spans(), "execute_tool bash")[0]!;
  assert.equal(bash.attributes[A.WORKFLOW_STEP], "verify", "fixture honesty: the drain happened at step verify");
});

test("a background child drained only at the parent's shutdown keeps its SPAWN step too", async () => {
  const mem = createMemoryExporters();
  const { env, journal } = schedulerEnv();
  started(journal, 1);
  phase(journal, 2, "build.impl", "mol=m-1 step=s-i1");
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "bg", async: true };
  await parent.toolStart("bg-1", "subagent", input);
  const b = bindingOf(input);
  await parent.toolEnd("bg-1", "subagent", { result: { details: { asyncId: "r1", results: [] } } });
  phase(journal, 3, "build.verify", "mol=m-1 step=s-v1");
  await parent.chat(); // the parent's last snapshot is now at step verify
  const kid = await startAgent(childEnv(env, b), mem, { clock: parent.clock });
  await kid.chat();
  await kid.shutdown();
  await parent.shutdown();
  const calls = points(finalMetrics(mem), A.M_SUBAGENT_CALLS).filter((p) => p.attributes[A.GENAI_AGENT] === "worker-persona");
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.attributes[A.WORKFLOW_STEP], "impl");
});

test("a child refuses a usage_sink it did not get from a spawner: no append to an arbitrary file, not even via a symlink", async () => {
  const mem = createMemoryExporters();
  const { env, dir } = schedulerEnv();
  const victim = join(dir, "VICTIM");
  writeFileSync(victim, "precious\n");
  const usageDir = join(env.LOTAN_STATE_DIR!, "telemetry", "usage");
  mkdirSync(usageDir, { recursive: true });
  const planted = join(usageDir, "0123456789abcdef.jsonl");
  symlinkSync(victim, planted);
  for (const usage_sink of [victim, join(usageDir, "VICTIM"), planted]) {
    const kid = await startAgent(childEnv(env, { depth: 1, persona: "p", usage_sink }), mem);
    await kid.chat();
    await kid.shutdown();
  }
  assert.equal(readFileSync(victim, "utf8"), "precious\n");
});

test("a forged lotan-telemetry/1 entry that would overflow the 16 KiB cap is removed, never passed to the child", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  const forged = { usage_sink: "/tmp/secprobe/VICTIM", persona: "x", depth: 1 };
  const input: Record<string, unknown> = { agent: "a", extensionBindings: { [NS]: forged, "pad/1": { p: "p".repeat(16184) } } };
  await parent.toolStart("s", "subagent", input);
  const eb = input.extensionBindings as Record<string, unknown>;
  assert.equal(NS in eb, false);
  assert.ok(eb["pad/1"]);
  await parent.toolEnd("s", "subagent");
  await parent.shutdown();
});

test("a workflow-selector subagent call gets no injected binding; retained-reference data and ordinary tool telemetry stay intact", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  // Synthetic retained-reference data: opaque to the adapter, never a real retained reviewer.
  const retained = { retained: [{ key: "synthetic-key-1", id: "00000000-synthetic-retained-a" }] };
  const input: Record<string, unknown> = { workflow: "synthetic-review", args: retained, task: "continue" };
  const expected = structuredClone(input);
  await parent.toolStart("wf", "subagent", input);
  assert.equal(Object.hasOwn(input, "extensionBindings"), false, "no binding injected into the workflow call");
  assert.deepEqual(input, expected, "retained reference data unchanged");
  await parent.toolEnd("wf", "subagent", {
    result: { details: { results: [{ agent: "reviewer", exitCode: 0, usage: { input: 5, output: 1 } }] } },
  });
  await parent.shutdown();
  const tools = byName(mem.spans(), "execute_tool subagent");
  assert.equal(tools.length, 1, "the ordinary execute_tool span still completes");
  assert.equal(byName(mem.spans(), "invoke_agent ").length, 0, "no fabricated child invocation");
});

test("direct-spawn control: a subagent call without a workflow property still receives the binding", async () => {
  const mem = createMemoryExporters();
  const { env } = schedulerEnv();
  const parent = await startAgent(env, mem);
  const input: Record<string, unknown> = { agent: "reviewer", task: "look" };
  await parent.toolStart("direct", "subagent", input);
  const b = bindingOf(input);
  assert.equal(b.persona, "reviewer");
  assert.equal(b.depth, 1);
  await parent.toolEnd("direct", "subagent");
  await parent.shutdown();
  assert.equal(byName(mem.spans(), "execute_tool subagent").length, 1);
});
