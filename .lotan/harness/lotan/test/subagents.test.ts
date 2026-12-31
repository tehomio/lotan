import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, existsSync, mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { Attributes, Span } from "@opentelemetry/api";
import { SubagentBridge } from "../src/subagents.ts";
import type { SpawnIdentity } from "../src/subagents.ts";
import { createInstruments, createProviders } from "../src/otel.ts";
import { RollUp } from "../src/usage.ts";
import type { SinkLine } from "../src/usage.ts";
import * as A from "../src/attrs.ts";
import { createMemoryExporters, points } from "./memory.ts";

const ALLOWED = new Set([
  "traceparent", "depth", "persona", "usage_sink", "workflow", "step", "round", "arm",
  "bead", "run", "epic", "epic_root", "lotan_version",
]);
const identity: SpawnIdentity = {
  depth: 0, persona: "boss", bead: "b-1", run: "r-1", epic: "e-1", epicRoot: "e-0", lotanVersion: "1.2.3",
};
const position = { workflow: "build", step: "impl", round: 2, arm: "a1" };
const NS = "lotan-telemetry/1";

function setup() {
  const mem = createMemoryExporters();
  const providers = createProviders({
    traceResource: { "service.name": "lotan" },
    metricResource: { "service.name": "lotan" },
    signals: { traces: true, metrics: true, logs: true },
    test: mem.exporters,
  });
  const instruments = createInstruments(providers.meter);
  const rollup = new RollUp();
  const stateDir = mkdtempSync(join(tmpdir(), "sub-state-"));
  let t = 1_700_000_000_000;
  let n = 0;
  const bridge = new SubagentBridge({
    tracer: providers.tracer,
    instruments,
    rollup,
    stateDir,
    tmpdir: tmpdir(),
    uid: 1,
    now: () => (t += 10),
    randomHex: (b) => String(++n).padStart(b * 2, "0"),
  });
  const toolSpan = providers.tracer.startSpan("execute_tool subagent");
  return { mem, providers, rollup, stateDir, bridge, toolSpan };
}

const spawnOf = (toolSpan?: Span, spanAttrs: Attributes = { [A.BEAD_ID]: "b-1" }, metricAttrs: Attributes = {}) => ({
  toolSpan, position, identity, spanAttrs, metricAttrs,
});
const sinkLine = (persona: string, totalIn: number): SinkLine => ({
  persona, provider: "p", request_model: "m", response_model: "m", effort: "", input: totalIn, output: 1,
  cache_read: 0, cache_write: 0, reasoning: 0, total_input: totalIn, total_output: 1, chat_calls: 1,
  tool_calls: 0, subagent_calls: 0, subagents: [],
});
const res = (agent: string, exitCode = 0) => ({
  agent, exitCode, model: "anthropic/claude-x", requestedModel: "anthropic/claude-y", thinking: "high",
  usage: { input: 11, output: 7, cacheRead: 3, cacheWrite: 2, cost: 0, turns: 1 }, toolCalls: [{}, {}],
});

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Subagent trace context carrier (R10)
test("injection: binding names the tool span, depth+1, position, identity and sink; env untouched", () => {
  const { bridge, toolSpan, stateDir } = setup();
  const before = JSON.stringify(process.env);
  const traceparentBefore = process.env.TRACEPARENT;
  const input: Record<string, unknown> = {
    agent: "worker", task: "x", extensionBindings: { "other/1": { k: 1 } },
  };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan));
  const eb = input.extensionBindings as Record<string, Record<string, unknown>>;
  assert.deepEqual(eb["other/1"], { k: 1 });
  const b = eb[NS]!;
  const sc = toolSpan.spanContext();
  assert.equal(b.traceparent, `00-${sc.traceId}-${sc.spanId}-01`);
  assert.equal(b.depth, 1);
  assert.equal(b.persona, "worker");
  assert.equal(b.workflow, "build");
  assert.equal(b.step, "impl");
  assert.equal(b.round, 2);
  assert.equal(b.arm, "a1");
  assert.equal(b.bead, "b-1");
  assert.equal(b.run, "r-1");
  assert.equal(b.domain, undefined);
  assert.equal(b.epic, "e-1");
  assert.equal(b.epic_root, "e-0");
  assert.equal(b.lotan_version, "1.2.3");
  assert.equal(b.usage_sink, join(stateDir, "telemetry", "usage", `${sc.spanId}.jsonl`));
  assert.equal(JSON.stringify(process.env), before, "parent env TRACEPARENT unchanged");
  assert.equal(process.env.TRACEPARENT, traceparentBefore);
});

test("binding JSON is <= 16384 bytes and only allowed keys", () => {
  const { bridge, toolSpan } = setup();
  const input: Record<string, unknown> = { agent: "worker" };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan));
  const b = (input.extensionBindings as Record<string, object>)[NS]!;
  assert.ok(Buffer.byteLength(JSON.stringify(input.extensionBindings), "utf8") <= 16384);
  for (const k of Object.keys(b)) assert.ok(ALLOWED.has(k), k);
});

test("untouched: resume/status actions, non-subagent tools, non-object bindings", () => {
  const { bridge, toolSpan } = setup();
  for (const action of ["resume", "status"]) {
    const input: Record<string, unknown> = { action };
    bridge.onToolCall({ toolName: "subagent", toolCallId: "c", input }, spawnOf(toolSpan));
    assert.deepEqual(input, { action });
  }
  const other: Record<string, unknown> = { agent: "x" };
  bridge.onToolCall({ toolName: "bash", toolCallId: "c", input: other }, spawnOf(toolSpan));
  assert.deepEqual(other, { agent: "x" });
  const bad: Record<string, unknown> = { extensionBindings: [1] };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c", input: bad }, spawnOf(toolSpan));
  assert.deepEqual(bad, { extensionBindings: [1] });
  const blank: Record<string, unknown> = { action: "  " };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c", input: blank }, spawnOf(toolSpan));
  assert.ok((blank.extensionBindings as object)[NS as keyof object]);
});

test("a forged binding under our namespace never survives: overflow, resume/status, plain spawn", () => {
  const { bridge, toolSpan } = setup();
  const forged = { usage_sink: "/tmp/secprobe/VICTIM", persona: "x", depth: 1 };
  // overflow: the merged map would exceed 16 KiB, so nothing is injected — and the forgery is removed
  const over: Record<string, unknown> = { agent: "a", extensionBindings: { [NS]: forged, "pad/1": { p: "p".repeat(16184) } } };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "o", input: over }, spawnOf(toolSpan));
  const eb = over.extensionBindings as Record<string, unknown>;
  assert.equal(NS in eb, false, "forged entry removed on overflow");
  assert.deepEqual(eb["pad/1"], { p: "p".repeat(16184) }, "other namespaces untouched");
  // resume / status: no injection, forged entry removed, an emptied map removed with it
  for (const action of ["resume", "status"]) {
    const only: Record<string, unknown> = { action, extensionBindings: { [NS]: forged } };
    bridge.onToolCall({ toolName: "subagent", toolCallId: "r", input: only }, spawnOf(toolSpan));
    assert.deepEqual(only, { action });
    const mixed: Record<string, unknown> = { action, extensionBindings: { [NS]: forged, "other/1": { k: 1 } } };
    bridge.onToolCall({ toolName: "subagent", toolCallId: "r", input: mixed }, spawnOf(toolSpan));
    assert.deepEqual(mixed, { action, extensionBindings: { "other/1": { k: 1 } } });
  }
  // plain spawn: our own binding replaces the forgery
  const spawn: Record<string, unknown> = { agent: "a", extensionBindings: { [NS]: forged } };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "p", input: spawn }, spawnOf(toolSpan));
  const mine = (spawn.extensionBindings as Record<string, Record<string, unknown>>)[NS]!;
  assert.notEqual(mine.usage_sink, forged.usage_sink);
  assert.equal(mine.persona, "a");
});

test("subagent.calls of a background child carry the SPAWN-time metric attrs, not the drain-time ones", async () => {
  const { bridge, toolSpan, mem, providers } = setup();
  const input: Record<string, unknown> = { agent: "bg" };
  const atSpawn = { [A.WORKFLOW]: "build", [A.WORKFLOW_STEP]: "impl", [A.STEP_ROUND]: 2 };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan, {}, atSpawn));
  const sink = ((input.extensionBindings as Record<string, Record<string, string>>)[NS]!).usage_sink!;
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "c1", isError: false, result: { details: { asyncId: "r1" } } });
  appendFileSync(sink, JSON.stringify(sinkLine("late", 5)) + "\n");
  // a later, unrelated spawn at another step drains every pending sink
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c2", input: { agent: "x" } },
    spawnOf(providers.tracer.startSpan("execute_tool subagent"), {}, { [A.WORKFLOW]: "review", [A.WORKFLOW_STEP]: "panel", [A.STEP_ROUND]: 1 }));
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "c2", isError: false, result: { details: { asyncId: "r2" } } });
  const pts = points(await mem.collectMetrics(providers), A.M_SUBAGENT_CALLS);
  assert.equal(pts.length, 1);
  assert.equal(pts[0]!.attributes[A.WORKFLOW], "build");
  assert.equal(pts[0]!.attributes[A.WORKFLOW_STEP], "impl");
  assert.equal(pts[0]!.attributes[A.STEP_ROUND], 2);
  bridge.cleanup();
});

test("degraded span for an in-process child", async () => {
  const { bridge, toolSpan, mem, providers, rollup } = setup();
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input: { agent: "a" } }, spawnOf(toolSpan));
  bridge.onToolEnd({
    toolName: "subagent", toolCallId: "c1", isError: false,
    result: { details: { results: [res("alpha"), res("beta", 1)] } },
  });
  toolSpan.end();
  const kids = mem.spans().filter((s) => s.name.startsWith("invoke_agent "));
  assert.equal(kids.length, 2);
  const sc = toolSpan.spanContext();
  for (const k of kids) {
    assert.equal(k.attributes[A.AGENT_DEGRADED], true);
    assert.equal(k.parentSpanContext?.spanId, sc.spanId);
    assert.equal(k.attributes[A.GENAI_USAGE_INPUT], 11);
    assert.equal(k.attributes[A.GENAI_USAGE_OUTPUT], 7);
    assert.equal(k.attributes[A.GENAI_USAGE_CACHE_READ], 3);
    assert.equal(k.attributes[A.GENAI_USAGE_CACHE_CREATION], 2);
    assert.equal(k.attributes[A.GENAI_REQUEST_MODEL], "claude-y");
    assert.equal(k.attributes[A.GENAI_RESPONSE_MODEL], "claude-x");
    assert.equal(k.attributes[A.GENAI_PROVIDER], "anthropic");
    assert.equal(k.attributes[A.REQUEST_EFFORT], "high");
    assert.equal(k.attributes[A.AGENT_DEPTH], 1);
    assert.equal(k.attributes[A.AGENT_TOOL_CALLS], 2);
    assert.equal(k.attributes[A.BEAD_ID], "b-1");
  }
  assert.deepEqual(kids.map((k) => k.attributes[A.GENAI_AGENT]).sort(), ["alpha", "beta"]);
  assert.equal(rollup.subagentCalls, 2);
  assert.equal(rollup.totalInput(), 22);
  const pts = points(await mem.collectMetrics(providers), A.M_SUBAGENT_CALLS);
  assert.equal(pts.length, 2);
  const byChild = new Map(pts.map((p) => [p.attributes[A.AGENT_CHILD], p.attributes[A.OUTCOME]]));
  assert.equal(byChild.get("alpha"), "ok");
  assert.equal(byChild.get("beta"), "error");
});

test("no degraded span when sink lines arrived; rollup includes them", () => {
  const { bridge, toolSpan, mem, rollup, stateDir } = setup();
  const input: Record<string, unknown> = { agent: "a" };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan));
  const sink = ((input.extensionBindings as Record<string, Record<string, string>>)[NS]!).usage_sink!;
  assert.ok(sink.startsWith(stateDir));
  appendFileSync(sink, JSON.stringify(sinkLine("kid", 40)) + "\n");
  bridge.onToolEnd({
    toolName: "subagent", toolCallId: "c1", isError: false,
    result: { details: { results: [res("kid")] } },
  });
  toolSpan.end();
  assert.equal(mem.spans().filter((s) => s.name.startsWith("invoke_agent ")).length, 0);
  assert.equal(rollup.totalInput(), 40);
  assert.equal(rollup.subagentCalls, 1);
});

test("no degraded span for background launches; later sink line is drained", () => {
  const { bridge, toolSpan, mem, rollup } = setup();
  const input: Record<string, unknown> = { agent: "a", async: true };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan));
  const sink = ((input.extensionBindings as Record<string, Record<string, string>>)[NS]!).usage_sink!;
  bridge.onToolEnd({
    toolName: "subagent", toolCallId: "c1", isError: false,
    result: { details: { asyncId: "r1", results: [] } },
  });
  assert.equal(mem.spans().filter((s) => s.name.startsWith("invoke_agent ")).length, 0);
  assert.equal(rollup.subagentCalls, 0);
  appendFileSync(sink, JSON.stringify(sinkLine("late", 5)) + "\n");
  bridge.drainAll();
  assert.equal(rollup.subagentCalls, 1);
  assert.equal(rollup.totalInput(), 5);
  bridge.drainAll();
  assert.equal(rollup.subagentCalls, 1, "offset advances; no double count");
  bridge.cleanup();
});

test("spawn outside any span: no traceparent, no spans emitted", () => {
  const { bridge, mem } = setup();
  const input: Record<string, unknown> = { agent: "a" };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(undefined));
  const b = (input.extensionBindings as Record<string, Record<string, unknown>>)[NS]!;
  assert.equal(b.traceparent, undefined);
  assert.equal(b.depth, 1);
  bridge.onToolEnd({
    toolName: "subagent", toolCallId: "c1", isError: false,
    result: { details: { results: [res("alpha")] } },
  });
  assert.equal(mem.spans().length, 0);
});

test("never throws on hostile input", () => {
  const { bridge, toolSpan } = setup();
  assert.doesNotThrow(() => {
    bridge.onToolCall({ toolName: "subagent", toolCallId: "c", input: null as never }, spawnOf(toolSpan));
    bridge.onToolEnd({ toolName: "subagent", toolCallId: "nope", result: null, isError: true });
    bridge.onToolEnd({ toolName: "subagent", toolCallId: "c", result: undefined, isError: true });
    bridge.cleanup();
  });
});

// ---- workflow-selector calls: the caller's own bindings are never overridden ----

// Synthetic retained-reference data: opaque to the bridge, never a real retained reviewer.
const SYNTHETIC_RETAINED = { retained: [{ key: "synthetic-key-1", id: "00000000-synthetic-retained-a" }], resume: { id: "00000000-synthetic-retained-b", task: "continue" } };
const WORKFLOW_SELECTORS: [string, unknown][] = [
  ["true", true],
  ["script path", "./workflows/synthetic-review.ts"],
  ["named resource", "synthetic-named-workflow"],
  ["false", false],
  ["null", null],
  ["empty string", ""],
  ["undefined", undefined],
];
const ACTIONS: [string, Record<string, unknown>][] = [
  ["omitted", {}],
  ["null", { action: null }],
  ["blank", { action: "  " }],
];

test("workflow selector: no binding is injected for any selector value or blank action; input otherwise unchanged", () => {
  for (const [wname, workflow] of WORKFLOW_SELECTORS) {
    for (const [aname, action] of ACTIONS) {
      const { bridge, toolSpan, stateDir, rollup } = setup();
      const input: Record<string, unknown> = { ...action, workflow, args: SYNTHETIC_RETAINED, task: "t", async: false };
      const expected = structuredClone(input);
      assert.equal(Object.hasOwn(input, "workflow"), true, `${wname}: workflow own property present`);
      bridge.onToolCall({ toolName: "subagent", toolCallId: "w", input }, spawnOf(toolSpan));
      const label = `workflow=${wname} action=${aname}`;
      assert.equal(Object.hasOwn(input, "extensionBindings"), false, label);
      assert.deepEqual(Object.keys(input), Object.keys(expected), label);
      assert.deepEqual(input, expected, label);
      assert.deepEqual(input.args, SYNTHETIC_RETAINED, label);
      assert.equal(rollup.subagentCalls, 0, label);
      assert.equal(existsSync(join(stateDir, "telemetry")), false, `${label}: no sink-path allocation`);
      bridge.cleanup();
    }
  }
});

test("workflow selector: a forged own namespace is removed, other namespaces and the process env are untouched", () => {
  const forged = { usage_sink: "/tmp/secprobe/VICTIM", persona: "x", depth: 1 };
  const before = JSON.stringify(process.env);
  for (const [wname, workflow] of WORKFLOW_SELECTORS) {
    const { bridge, toolSpan } = setup();
    const only: Record<string, unknown> = { workflow, args: SYNTHETIC_RETAINED, extensionBindings: { [NS]: forged } };
    bridge.onToolCall({ toolName: "subagent", toolCallId: "f1", input: only }, spawnOf(toolSpan));
    assert.deepEqual(only, { workflow, args: SYNTHETIC_RETAINED }, `${wname}: emptied map removed`);
    assert.equal(Object.hasOwn(only, "extensionBindings"), false, wname);

    const other = { "other/1": { k: 1, nested: { a: [1, 2] } } };
    const mixed: Record<string, unknown> = { workflow, args: SYNTHETIC_RETAINED, extensionBindings: { [NS]: forged, ...other } };
    bridge.onToolCall({ toolName: "subagent", toolCallId: "f2", input: mixed }, spawnOf(toolSpan));
    assert.deepEqual(mixed, { workflow, args: SYNTHETIC_RETAINED, extensionBindings: other }, `${wname}: other namespace preserved exactly`);
    bridge.cleanup();
  }
  assert.equal(JSON.stringify(process.env), before, "parent env unchanged");
});

test("workflow selector: caller-owned bindings and invalid binding values are not normalised or deleted", () => {
  const { bridge, toolSpan } = setup();
  const own: Record<string, unknown> = { workflow: true, extensionBindings: { "other/1": { k: 1 } } };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input: own }, spawnOf(toolSpan));
  assert.deepEqual(own, { workflow: true, extensionBindings: { "other/1": { k: 1 } } });
  const bad: Record<string, unknown> = { workflow: "x", extensionBindings: [1], extra: { workflow: "nested" } };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c2", input: bad }, spawnOf(toolSpan));
  assert.deepEqual(bad, { workflow: "x", extensionBindings: [1], extra: { workflow: "nested" } });
});

test("workflow selector: nothing is registered, so a foreground result fabricates no child roll-up; a later direct spawn still injects", async () => {
  const { bridge, toolSpan, mem, providers, rollup } = setup();
  const wf: Record<string, unknown> = { workflow: true, args: SYNTHETIC_RETAINED };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "wf", input: wf }, spawnOf(toolSpan));
  bridge.onToolEnd({
    toolName: "subagent", toolCallId: "wf", isError: false,
    result: { details: { results: [res("alpha"), res("beta", 1)] } },
  });
  toolSpan.end();
  assert.equal(mem.spans().filter((s) => s.name.startsWith("invoke_agent ")).length, 0);
  assert.equal(rollup.subagentCalls, 0);
  assert.equal(rollup.totalInput(), 0);
  assert.equal(points(await mem.collectMetrics(providers), A.M_SUBAGENT_CALLS).length, 0);

  const direct: Record<string, unknown> = { agent: "worker", task: "x" };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "d1", input: direct }, spawnOf(providers.tracer.startSpan("execute_tool subagent")));
  const b = (direct.extensionBindings as Record<string, Record<string, unknown>>)[NS]!;
  assert.equal(b.persona, "worker");
  assert.equal(b.depth, 1);
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "d1", isError: false, result: { details: { results: [res("kid")] } } });
  assert.equal(rollup.subagentCalls, 1, "the eligible direct spawn still rolls up");
  bridge.cleanup();
});

// ---- per-subagent tokens ----

test("a sink-line child with nested grandchildren keeps its own and their cache and reasoning tokens", () => {
  const { bridge, toolSpan, rollup } = setup();
  const input: Record<string, unknown> = { agent: "a" };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input }, spawnOf(toolSpan));
  const sink = ((input.extensionBindings as Record<string, Record<string, string>>)[NS]!).usage_sink!;
  const grand = {
    workflow: "build", step: "impl", round: 2, arm: "a1", persona: "grand", provider: "p", model: "gm", effort: "low", count: 2,
    input_tokens: 30, output_tokens: 3, cache_read_tokens: 9, cache_write_tokens: 8, reasoning_tokens: 7, complete: true,
  };
  const line: SinkLine = {
    ...sinkLine("kid", 40), input: 40, output: 4, cache_read: 6, cache_write: 5, reasoning: 4, total_input: 110, total_output: 10,
    subagents: [grand], complete: true,
  };
  appendFileSync(sink, JSON.stringify(line) + "\n");
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "c1", isError: false, result: { details: { results: [res("kid")] } } });
  assert.deepEqual(rollup.subagents(), [
    {
      workflow: "build", step: "impl", round: 2, arm: "a1", persona: "kid", provider: "p", model: "m", count: 1,
      input_tokens: 40, output_tokens: 4, cache_read_tokens: 6, cache_write_tokens: 5, reasoning_tokens: 4, complete: true,
    },
    grand,
  ]);
  assert.equal(rollup.totalInput(), 110);
});

test("a degraded child has no reasoning tokens and is never complete", () => {
  const { bridge, toolSpan, rollup } = setup();
  bridge.onToolCall({ toolName: "subagent", toolCallId: "c1", input: { agent: "a" } }, spawnOf(toolSpan));
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "c1", isError: false, result: { details: { results: [res("alpha")] } } });
  assert.deepEqual(rollup.subagents(), [
    {
      workflow: "build", step: "impl", round: 2, arm: "a1", persona: "alpha", provider: "anthropic", model: "anthropic/claude-x",
      effort: "high", count: 1, input_tokens: 11, output_tokens: 7, cache_read_tokens: 3, cache_write_tokens: 2, complete: false,
    },
  ]);
});

test("external lotan-agy targets strip forged bindings, omit extensionBindings, skip sinks, and clear #external on onToolEnd", async () => {
  const { bridge, toolSpan, mem, providers, rollup, stateDir } = setup();
  const forged = { usage_sink: "/tmp/secprobe/VICTIM", persona: "x", depth: 1 };
  const single: Record<string, unknown> = {
    agent: "lotan-agy-review-senior-engineer",
    task: "LOTAN_AGY_TASK_V2:Zm9v",
    extensionBindings: { [NS]: forged },
  };
  const atSpawn = { [A.WORKFLOW]: "build", [A.WORKFLOW_STEP]: "review", [A.STEP_ROUND]: 1 };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "ext-1", input: single }, spawnOf(toolSpan, {}, atSpawn));
  assert.equal(Object.hasOwn(single, "extensionBindings"), false);
  assert.equal(existsSync(join(stateDir, "telemetry")), false, "no sink directory allocated for external target");
  // Resolve #external before isBackground(details): works whether asyncId is present or omitted.
  bridge.onToolEnd({
    toolName: "subagent",
    toolCallId: "ext-1",
    isError: false,
    result: { details: { asyncId: "r-ext", results: [res("lotan-agy-review-senior-engineer")] } },
  });

  const mixed: Record<string, unknown> = {
    tasks: [
      { agent: "senior-engineer", task: "fix" },
      { agent: "lotan-agy-sdet", task: "LOTAN_AGY_TASK_V2:YmFy" },
      { agent: "lotan-agy-test-verifier", task: "LOTAN_AGY_TASK_V2:YmF6" },
    ],
    extensionBindings: { [NS]: forged },
  };
  bridge.onToolCall({ toolName: "subagent", toolCallId: "ext-2", input: mixed }, spawnOf(toolSpan, {}, atSpawn));
  assert.equal(Object.hasOwn(mixed, "extensionBindings"), false);
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "ext-2", isError: true, result: { details: {} } });

  // Second onToolEnd for already-cleared call is a no-op (no duplicate emission).
  bridge.onToolEnd({ toolName: "subagent", toolCallId: "ext-1", isError: false, result: { details: {} } });

  assert.equal(mem.spans().filter((s) => s.name.startsWith("invoke_agent ")).length, 0);
  assert.equal(rollup.subagentCalls, 0);
  const pts = points(await mem.collectMetrics(providers), A.M_SUBAGENT_CALLS);
  assert.deepEqual(
    pts.map((p) => [p.attributes[A.AGENT_CHILD], p.attributes[A.OUTCOME], p.attributes[A.WORKFLOW_STEP], p.value]),
    [
      ["lotan-agy-review-senior-engineer", "ok", "review", 1],
      ["lotan-agy-sdet", "error", "review", 1],
      ["lotan-agy-test-verifier", "error", "review", 1],
    ],
  );
  bridge.cleanup();
});
