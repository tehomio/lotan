import assert from "node:assert/strict";
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { performance } from "node:perf_hooks";
import { mock, test } from "node:test";
import register from "../src/adapter.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { NO_OTLP_FILE } from "./fixtures.ts";
import { createMemoryExporters } from "./memory.ts";
import { installTraps } from "./usage-harness.ts";

type Handler = (event: any, ctx: HarnessContext) => unknown;
type Counts = { opens: number; appends: number; closes: number; writes: number; reads: number; paths: number; runs: number; blocked: number };
type Sample = { kind: string; ms: number; io: Counts };
const NS = "tevel-telemetry/1";
const zero = (): Counts => ({ opens: 0, appends: 0, closes: 0, writes: 0, reads: 0, paths: 0, runs: 0, blocked: 0 });
const delta = (a: Counts, b: Counts): Counts => Object.fromEntries(Object.keys(a).map(k => [k, b[k as keyof Counts] - a[k as keyof Counts]])) as Counts;
const median = (a: number[]) => [...a].sort((x, y) => x - y)[Math.floor(a.length / 2)]!;

function positionLines() {
  return Array.from({ length: 50 }, (_, i) => {
    if (i === 0) return "build.intake mol=build-root parent= step=build-step bead=goal";
    if (i === 10) return "review-panel.scope mol=panel parent=build-step step=panel-step";
    if (i === 24) return "review-panel.end mol=panel outcome=completed";
    if (i === 29) return "build.end mol=build-root outcome=completed";
    if (i === 30) return "research.intake mol=research-root parent= step=research-step";
    if (i === 49) return "research.end mol=research-root outcome=completed";
    return i < 10 ? `build.work mol=build-root step=b${i}` : i < 24 ? `review-panel.work mol=panel step=p${i}` : i < 29 ? `build.work mol=build-root step=b${i}` : `research.work mol=research-root step=r${i}`;
  });
}

async function child(binding: unknown, grandchild: boolean, env: Record<string, string | undefined>, dir: string, record: boolean) {
  const hs = new Map<string, Handler[]>();
  const childEnv = { ...env, PI_SUBAGENT_EXTENSION_BINDINGS: JSON.stringify({ [NS]: binding }) };
  await register({ on: (name, h) => { hs.set(name, [...(hs.get(name) ?? []), h]); } }, {
    env: childEnv, readOTLPFile: NO_OTLP_FILE, now: Date.now, tmpdir: dir, uid: process.getuid?.(), recordManualRun: record,
    run: async () => ({ code: 1, stdout: "" }), localLogReport: () => {}, test: createMemoryExporters().exporters,
    setInterval: () => 1, clearInterval: () => {}, stderr: () => {}, flushBudgetMs: 2000,
  });
  const send = async (name: string, payload: Record<string, unknown>) => {
    for (const h of hs.get(name) ?? []) assert.equal(await h({ type: name, ...payload }, {}), undefined);
  };
  await send("session_start", {});
  if (grandchild) {
    const input: Record<string, unknown> = { agent: "grandchild" };
    await send("tool_execution_start", { toolCallId: "nested", toolName: "subagent", args: input });
    await send("tool_call", { toolCallId: "nested", toolName: "subagent", input });
    const bindings = input.extensionBindings as Record<string, unknown>;
    assert.ok(bindings?.[NS]);
    await child(bindings[NS], false, env, dir, record);
    await send("tool_execution_end", { toolCallId: "nested", toolName: "subagent", result: {}, isError: false });
  }
  await send("session_shutdown", {});
}

async function replay(record: boolean) {
  const dir = fs.mkdtempSync(join(tmpdir(), "passive-overhead-"));
  const bin = join(dir, "shachar");
  fs.writeFileSync(bin, "stub"); fs.chmodSync(bin, 0o755);
  const env: Record<string, string | undefined> = { PATH: dir, OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", TEVEL_SCHEDULER_USAGE_FILE: join(dir, "usage.json") };
  const handlers = new Map<string, Handler[]>();
  const api: HarnessApi = { on: (name, h) => { handlers.set(name, [...(handlers.get(name) ?? []), h]); } };
  const trap = installTraps();
  const count = zero();
  const restores: (() => void)[] = [];
  for (const [name, key] of [["openSync", "opens"], ["appendFileSync", "appends"], ["closeSync", "closes"], ["writeFileSync", "writes"], ["writeSync", "writes"], ["readSync", "reads"]] as const) {
    const original = fs[name] as (...args: any[]) => any;
    const m = mock.method(fs, name, (...args: any[]) => { count[key]++; return original(...args); });
    restores.push(() => m.mock.restore());
  }
  syncBuiltinESMExports();
  let runnerMs = 0;
  const handoffs: number[] = [];
  const samples: Sample[] = [], outputs: unknown[] = [], delivered: string[] = [];
  const snapshot = (): Counts => ({ ...count, paths: trap.opens.length, blocked: trap.blocked.length });
  const emit = async (name: string, payload: Record<string, unknown>, kind = name) => {
    const event: Record<string, unknown> = { type: name, ...payload };
    const issued = structuredClone(event);
    const before = snapshot(), start = performance.now(), runnerBefore = runnerMs;
    for (const handler of handlers.get(name) ?? []) {
      const result = await handler(event, {});
      outputs.push(result);
      assert.equal(result, undefined, name);
      delivered.push(name);
    }
    samples.push({ kind, ms: performance.now() - start - (runnerMs - runnerBefore), io: delta(before, snapshot()) });
    const observed = structuredClone(event);
    if (name === "tool_call" && payload.toolName === "subagent") {
      delete (observed.input as Record<string, unknown>).extensionBindings;
    }
    assert.deepEqual(observed, issued, `${name} must not rewrite the event`);
  };
  try {
    await register(api, { env, readOTLPFile: NO_OTLP_FILE, now: Date.now, tmpdir: dir, uid: process.getuid?.(), recordManualRun: record,
      run: async (_bin, args, options) => { const t = performance.now(); count.runs++; if (args[0] === "baseline") handoffs.push(options.timeoutMs); const result = { code: 1, stdout: "" }; runnerMs += performance.now() - t; return result; },
      localLogReport: () => {}, test: createMemoryExporters().exporters, setInterval: () => 1, clearInterval: () => {}, stderr: () => {}, flushBudgetMs: 2000 });
    await emit("session_start", {});
    const position = env.TEVEL_TELEMETRY_POSITION_FILE!;
    assert.ok(position);
    const lines = positionLines();
    const started = performance.now();
    for (let i = 0; i < 400; i++) {
      if (i < 200) {
        await emit("message_start", { message: { role: "assistant" } });
        await emit("message_end", { message: { role: "assistant", provider: "anthropic", model: "fixed", usage: { input: 10, output: 5 }, stopReason: "stop", timestamp: 1700000000000 } });
      }
      const name = i >= 1 && i <= 4 ? "ask_user_question" : i >= 10 && i < 13 ? "subagent" : "read";
      const id = `tool-${i}`, input: Record<string, unknown> = name === "subagent" ? { agent: `worker-${i}` } : { path: "fixed" };
      await emit("tool_execution_start", { toolCallId: id, toolName: name, args: input }, name === "ask_user_question" ? "question-start" : "tool_execution_start");
      const original = structuredClone(input);
      await emit("tool_call", { toolCallId: id, toolName: name, input });
      if (name === "subagent") {
        const bindings = input.extensionBindings as Record<string, unknown>;
        assert.ok(bindings?.[NS]);
        const { extensionBindings: _binding, ...rest } = input;
        assert.deepEqual(rest, original);
        await child(bindings[NS], i < 12, env, dir, record);
      } else assert.deepEqual(input, original);
      const report = i % 8 === 0 ? i / 8 : -1;
      if (report >= 0) fs.appendFileSync(position, lines[report]! + "\n");
      const kind = report >= 0 ? (report === 0 || report === 30 ? "root-start" : report === 29 || report === 49 ? "root-end" : "position") : name === "ask_user_question" ? "question-end" : "tool_execution_end";
      await emit("tool_execution_end", { toolCallId: id, toolName: name, result: { content: [{ type: "text", text: "ok" }] }, isError: false }, kind);
    }
    const elapsed = performance.now() - started - runnerMs;
    await emit("session_shutdown", {});
    const usage = JSON.parse(fs.readFileSync(env.TEVEL_SCHEDULER_USAGE_FILE!, "utf8"));
    assert.deepEqual(trap.blocked, []);
    assert.equal(handoffs.length, record ? 2 : 0);
    assert.ok(handoffs.every(timeout => timeout <= 10_000 && timeout > 0));
    assert.deepEqual([usage.chat_calls, usage.tool_calls, usage.subagent_calls], [200, 400, 3]);
    return { samples, elapsed, usage: [usage.chat_calls, usage.tool_calls, usage.subagent_calls], delivered, outputs };
  } finally {
    for (const restore of restores.reverse()) restore();
    trap.restore(); syncBuiltinESMExports();
  }
}

test("passive recording: identical behavior, bounded hook I/O, hot hooks <0.5 ms and hand-off <20 ms", async (t) => {
  const pairs = [];
  for (let i = 0; i < 5; i++) {
    const off = await replay(false), on = await replay(true);
    assert.equal(on.delivered.filter(x => x === "message_end").length, 200);
    for (const name of ["tool_execution_start", "tool_call", "tool_execution_end"]) assert.equal(on.delivered.filter(x => x === name).length, 400);
    assert.deepEqual(on.delivered, off.delivered);
    assert.deepEqual(on.outputs, off.outputs);
    assert.deepEqual(on.usage, off.usage);
    pairs.push({ off, on });
  }
  const kinds = ["message_end", "tool_execution_start", "tool_call", "tool_execution_end", "position", "root-start", "root-end", "question-start", "question-end"];
  const medians: Record<string, number> = {};
  for (const kind of kinds) {
    const differences = pairs.map(({ off, on }) => {
      const a = off.samples.filter(s => s.kind === kind), b = on.samples.filter(s => s.kind === kind);
      assert.equal(a.length, b.length); assert.ok(a.length > 0, kind);
      for (let i = 0; i < a.length; i++) {
        const d = delta(a[i]!.io, b[i]!.io);
        assert.equal(d.blocked, 0);
        if (["message_end", "tool_execution_start", "tool_call", "tool_execution_end"].includes(kind)) assert.deepEqual([d.opens, d.appends, d.writes, d.reads, d.paths, d.runs], [0, 0, 0, 0, 0, 0], kind);
        if (kind === "position") { assert.ok(d.appends <= 1, `${kind} ${i}: ${JSON.stringify(d)}`); assert.equal(d.reads, 0); assert.equal(d.paths, 0); }
        if (kind === "question-start" || kind === "question-end") { assert.equal(d.appends, 1, kind); assert.equal(d.opens, 0); assert.equal(d.reads, 0); assert.equal(d.paths, 0); assert.equal(d.runs, 0); }
        if (kind === "root-start") { assert.equal(d.opens, 1); assert.equal(d.paths, 1); assert.equal(d.reads, 0); }
        if (kind === "root-end") { assert.equal(d.appends, 3); assert.equal(d.closes, 1); assert.equal(d.paths, 0); assert.equal(d.reads, 0); assert.ok(d.runs <= 1); }
      }
      return median(b.map((s, i) => s.ms - a[i]!.ms));
    });
    medians[kind] = median(differences);
  }
  for (const kind of ["message_end", "tool_execution_start", "tool_execution_end", "position"]) assert.ok(medians[kind]! < 0.5, `${kind}: ${medians[kind]} ms`);
  assert.ok(medians["root-end"]! < 20, `root-end: ${medians["root-end"]} ms`);
  assert.ok(median(pairs.map(p => p.on.elapsed)) <= 2 * median(pairs.map(p => p.off.elapsed)) + 50);
  t.diagnostic(JSON.stringify({ medians, elapsed: pairs.map(p => [p.off.elapsed, p.on.elapsed]) }));
});
