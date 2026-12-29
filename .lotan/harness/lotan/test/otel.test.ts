import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { trace, type Attributes } from "@opentelemetry/api";
import {
  createInstruments,
  createProviders,
  mergeConfiguredAttributes,
  otlpExporterConfig,
  otlpGRPCExporterConfig,
  remoteParentContext,
  spanContextOf,
  wrapMetricExporter,
} from "../src/otel.ts";
import { AggregationTemporality, InstrumentType } from "@opentelemetry/sdk-metrics";
import * as A from "../src/attrs.ts";
import { createMemoryExporters, points } from "./memory.ts";

const all = { traces: true, metrics: true, logs: true };
const traceResource: Attributes = { "service.name": "lotan", [A.BEAD_ID]: "b-1", [A.RUN_ID]: "r-1" };
const metricResource: Attributes = { "service.name": "lotan" };

function setup() {
  const mem = createMemoryExporters();
  const providers = createProviders({ traceResource, metricResource, signals: all, test: mem.exporters });
  return { mem, providers };
}

test("span exported with traceResource attributes", () => {
  const { mem, providers } = setup();
  providers.tracer.startSpan("s").end();
  const [s] = mem.spans();
  assert.equal(s?.resource.attributes[A.BEAD_ID], "b-1");
  assert.equal(s?.resource.attributes[A.RUN_ID], "r-1");
});

test("metric resource lacks bead and run ids while trace resource has them", async () => {
  const { mem, providers } = setup();
  createInstruments(providers.meter).toolCalls.add(1);
  const rms = await mem.collectMetrics(providers);
  assert.ok(rms.length > 0);
  for (const rm of rms) {
    assert.equal(rm.resource.attributes[A.BEAD_ID], undefined);
    assert.equal(rm.resource.attributes[A.RUN_ID], undefined);
    assert.equal(rm.resource.attributes["service.name"], "lotan");
  }
});

test("remoteParentContext parents a child span", () => {
  const { mem, providers } = setup();
  const traceId = "0af7651916cd43dd8448eb211c80319c";
  const spanId = "b7ad6b7169203331";
  providers.tracer.startSpan("child", {}, remoteParentContext(traceId, spanId)).end();
  const [s] = mem.spans();
  assert.equal(s?.spanContext().traceId, traceId);
  assert.equal(s?.parentSpanContext?.spanId, spanId);
});

test("spanContextOf parents a child to a live span", () => {
  const { mem, providers } = setup();
  const parent = providers.tracer.startSpan("p");
  providers.tracer.startSpan("c", {}, spanContextOf(parent)).end();
  parent.end();
  const c = mem.spans().find((s) => s.name === "c");
  assert.equal(c?.parentSpanContext?.spanId, parent.spanContext().spanId);
});

test("all ten instruments exist with specified names and units", async () => {
  const { mem, providers } = setup();
  const i = createInstruments(providers.meter);
  i.tokenUsage.record(1);
  i.operationDuration.record(1);
  i.toolCalls.add(1);
  i.toolDuration.record(1);
  i.subagentCalls.add(1);
  i.invocations.add(1);
  i.workflowDuration.record(1);
  i.stepDuration.record(1);
  i.stepRounds.record(1);
  i.inFlight.addCallback((r) => r.observe(3));
  const rms = await mem.collectMetrics(providers);
  const seen = new Map<string, string>();
  for (const rm of rms)
    for (const sm of rm.scopeMetrics)
      for (const m of sm.metrics) seen.set(m.descriptor.name, m.descriptor.unit);
  const want: [string, string][] = [
    [A.M_TOKEN_USAGE, "{token}"],
    [A.M_OPERATION_DURATION, "s"],
    [A.M_TOOL_CALLS, "{call}"],
    [A.M_TOOL_DURATION, "s"],
    [A.M_SUBAGENT_CALLS, "{call}"],
    [A.M_INVOCATIONS, "{invocation}"],
    [A.M_TOOL_IN_FLIGHT, "s"],
    [A.M_WORKFLOW_DURATION, "s"],
    [A.M_STEP_DURATION, "s"],
    [A.M_STEP_ROUNDS, "{round}"],
  ];
  for (const [name, unit] of want) assert.equal(seen.get(name), unit, name);
  assert.equal(want.length, 10);
});

test("an observable gauge series observed once has no data point once unobserved", async () => {
  const { mem, providers } = setup();
  const i = createInstruments(providers.meter);
  let observe = true;
  i.inFlight.addCallback((r) => {
    if (observe) r.observe(7, { "gen_ai.tool.call.id": "c1" });
  });
  const first = points(await mem.collectMetrics(providers), A.M_TOOL_IN_FLIGHT);
  assert.deepEqual(first.map((p) => p.value), [7]);
  observe = false;
  const second = points(await mem.collectMetrics(providers), A.M_TOOL_IN_FLIGHT);
  assert.deepEqual(second, []);
});

test("wrapMetricExporter selects DELTA only for observable gauges", () => {
  const { exporters } = createMemoryExporters();
  const w = wrapMetricExporter(exporters.metricExporter);
  const sel = w.selectAggregationTemporality;
  assert.ok(sel);
  assert.equal(sel(InstrumentType.OBSERVABLE_GAUGE), AggregationTemporality.DELTA);
  assert.equal(sel(InstrumentType.COUNTER), AggregationTemporality.CUMULATIVE);
  assert.equal(sel(InstrumentType.HISTOGRAM), AggregationTemporality.CUMULATIVE);
});

test("forceFlush with a never-resolving exporter returns within budget", async () => {
  const mem = createMemoryExporters();
  const hang = new Promise<void>(() => {});
  const test_ = {
    ...mem.exporters,
    spanExporter: {
      export: () => {},
      shutdown: () => hang,
      forceFlush: () => hang,
    },
  };
  const providers = createProviders({ traceResource, metricResource, signals: all, test: test_ });
  providers.tracer.startSpan("s").end();
  const t0 = Date.now();
  await providers.forceFlush(200);
  assert.ok(Date.now() - t0 < 300, `took ${Date.now() - t0}ms`);
  const t1 = Date.now();
  await providers.shutdown(200);
  assert.ok(Date.now() - t1 < 300);
});

test("a never-resolving exporter does not keep the process alive after shutdown", () => {
  // withBudget's own timer is unref'd; the SDK's per-processor flush timer is not, and at its 30s
  // default it held every process (and `node --test` file) that hit a hung exporter open for 30s.
  const src = new URL("../src/otel.ts", import.meta.url).href;
  const mem = new URL("./memory.ts", import.meta.url).href;
  const script = `
    import { createProviders } from ${JSON.stringify(src)};
    import { createMemoryExporters } from ${JSON.stringify(mem)};
    const hang = new Promise(() => {});
    const m = createMemoryExporters();
    const p = createProviders({
      traceResource: {}, metricResource: {}, signals: { traces: true, metrics: true, logs: true },
      test: { ...m.exporters, spanExporter: { export() {}, shutdown: () => hang, forceFlush: () => hang } },
    });
    const keepAlive = setInterval(() => {}, 1000); // the budgets' own timers are unref'd
    p.tracer.startSpan("s").end();
    await p.forceFlush(200);
    await p.shutdown(200);
    clearInterval(keepAlive);
  `;
  const t0 = Date.now();
  const r = spawnSync(process.execPath, ["--input-type=module", "-e", script], { timeout: 20_000 });
  assert.equal(r.status, 0, String(r.stderr));
  assert.ok(Date.now() - t0 < 5_000, `process lingered ${Date.now() - t0}ms after shutdown`);
});

test("disabled signals produce no-op providers", async () => {
  const mem = createMemoryExporters();
  const providers = createProviders({
    traceResource,
    metricResource,
    signals: { traces: false, metrics: false, logs: false },
    test: mem.exporters,
  });
  providers.tracer.startSpan("s").end();
  providers.logger.emit({ body: "x" });
  assert.equal(mem.spans().length, 0);
  assert.equal(mem.logs().length, 0);
});

test("no global provider is registered", () => {
  setup();
  assert.equal(trace.getTracer("x").startSpan("n").isRecording(), false);
});

test("logs reach the log exporter with the trace resource", () => {
  const { mem, providers } = setup();
  providers.logger.emit({ body: "tool.long_running" });
  const [l] = mem.logs();
  assert.equal(l?.body, "tool.long_running");
  assert.equal(l?.resource.attributes[A.BEAD_ID], "b-1");
});

test("mergeConfiguredAttributes: with neither key the base itself is returned, unchanged", () => {
  const base: Attributes = { "service.name": "lotan", a: "1" };
  assert.equal(mergeConfiguredAttributes(base), base);
  assert.equal(mergeConfiguredAttributes(base, {}, {}), base);
  assert.deepEqual(base, { "service.name": "lotan", a: "1" });
});

test("mergeConfiguredAttributes: ADD only where the base has no key, then set replaces base and ADD values", () => {
  const base: Attributes = { "service.name": "lotan", a: "1" };
  const merged = mergeConfiguredAttributes(base, { "service.name": "x", team: "core", over: "add" }, { a: "2", over: "set", ns: "lab" });
  assert.deepEqual(merged, { "service.name": "lotan", a: "2", team: "core", over: "set", ns: "lab" });
  assert.deepEqual(base, { "service.name": "lotan", a: "1" }, "the base is not mutated");
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension applies configured resource attributes
test("configured attributes reach traces, metrics and logs identically, after the metric resource drops session ids", async () => {
  const mem = createMemoryExporters();
  const providers = createProviders({
    traceResource,
    metricResource,
    signals: all,
    resourceAttributesAdd: { "service.name": "x", team: "core" },
    resourceAttributes: { "service.namespace": "lab" },
    test: mem.exporters,
  });
  providers.tracer.startSpan("s").end();
  providers.logger.emit({ body: "b" });
  createInstruments(providers.meter).toolCalls.add(1);
  const rms = await mem.collectMetrics(providers);
  const configured = (a: Attributes) => ({ n: a["service.name"], t: a.team, ns: a["service.namespace"] });
  const want = { n: "lotan", t: "core", ns: "lab" };
  assert.deepEqual(configured(mem.spans()[0]!.resource.attributes), want);
  assert.deepEqual(configured(mem.logs()[0]!.resource.attributes), want);
  assert.ok(rms.length > 0);
  for (const rm of rms) {
    assert.deepEqual(configured(rm.resource.attributes), want);
    assert.equal(rm.resource.attributes[A.BEAD_ID], undefined);
  }
});

test("with neither configured key every signal's resource is exactly today's", async () => {
  const today = createMemoryExporters();
  const p0 = createProviders({ traceResource, metricResource, signals: all, test: today.exporters });
  const now = createMemoryExporters();
  const p1 = createProviders({ traceResource, metricResource, signals: all, resourceAttributes: {}, resourceAttributesAdd: {}, test: now.exporters });
  for (const p of [p0, p1]) {
    p.tracer.startSpan("s").end();
    p.logger.emit({ body: "b" });
    createInstruments(p.meter).toolCalls.add(1);
  }
  assert.deepEqual(now.spans()[0]!.resource.attributes, today.spans()[0]!.resource.attributes);
  assert.deepEqual(now.logs()[0]!.resource.attributes, today.logs()[0]!.resource.attributes);
  const [m0] = await today.collectMetrics(p0);
  const [m1] = await now.collectMetrics(p1);
  assert.deepEqual(m1!.resource.attributes, m0!.resource.attributes);
});

test("exporter configs: the plan's url and headers, as HTTP headers or as gRPC metadata", () => {
  assert.deepEqual(otlpExporterConfig(undefined), { timeoutMillis: 1500 });
  assert.deepEqual(otlpExporterConfig({ on: true, url: "https://gw/v1/traces", headers: { a: "1" } }), {
    timeoutMillis: 1500,
    url: "https://gw/v1/traces",
    headers: { a: "1" },
  });
  const g = otlpGRPCExporterConfig({ on: true, url: "http://127.0.0.1:4317", headers: { Authorization: "Bearer abc" } });
  assert.equal(g.timeoutMillis, 1500, "one timeout for both protocols");
  assert.equal(g.url, "http://127.0.0.1:4317");
  assert.deepEqual(g.metadata?.get("authorization"), ["Bearer abc"]);
  assert.deepEqual(otlpGRPCExporterConfig({ on: true, url: "http://h:4317" }), { timeoutMillis: 1500, url: "http://h:4317" });
});
