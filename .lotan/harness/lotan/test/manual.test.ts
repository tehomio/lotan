// Asserts ManualTraces against every vector of workflow-trees.json (read from disk) plus the
// manual-session scenarios of the R12 contract.
import assert from "node:assert/strict";
import { test } from "node:test";
import { SpanStatusCode, type Attributes } from "@opentelemetry/api";
import type { ReadableSpan } from "@opentelemetry/sdk-trace-base";
import * as A from "../src/attrs.ts";
import { parseDetail } from "../src/contract.ts";
import { ManualTraces } from "../src/manual.ts";
import type { ManualIdentity } from "../src/manual.ts";
import { createInstruments, createProviders } from "../src/otel.ts";
import { createMemoryExporters, points } from "./memory.ts";
import { loadWorkflowTrees } from "./fixtures.ts";

// Epoch-scale base so OTel treats times as epoch milliseconds; report i is at BASE + i seconds.
const BASE = Date.UTC(2026, 0, 1);
const all = { traces: true, metrics: true, logs: true };
const LOTAN_VERSION = "9.9.9";

function setup(resolve?: ManualIdentity["resolveEpics"], calls?: string[]) {
  const mem = createMemoryExporters();
  const providers = createProviders({
    traceResource: { "service.name": "lotan" },
    metricResource: { "service.name": "lotan" },
    signals: all,
    test: mem.exporters,
  });
  const identity: ManualIdentity = {
    harnessName: "pi",
    harnessVersion: "1.2.3",
    lotanVersion: LOTAN_VERSION,
    resolveEpics:
      resolve ??
      (async (bead) => {
        calls?.push(bead);
        return {};
      }),
  };
  const manual = new ManualTraces({
    tracer: providers.tracer,
    instruments: createInstruments(providers.meter),
    identity,
  });
  return { mem, providers, manual };
}

const ms = (t: [number, number]): number => Math.round(t[0] * 1000 + t[1] / 1e6);
const parentId = (s: ReadableSpan): string | undefined => s.parentSpanContext?.spanId;
const lines = (reports: { phase: string; detail: string }[]) =>
  reports.map((r, i) => ({ phase: r.phase, detail: r.detail, time: BASE + i * 1000 }));

// Fixture key of an exported span: workflows by molecule, steps by their report index (== start).
function keyOf(s: ReadableSpan): string {
  const mol = s.attributes[A.WORKFLOW_MOLECULE];
  if (s.name.startsWith("workflow ")) return `workflow:${String(mol)}`;
  return `step:${(ms(s.startTime) - BASE) / 1000}`;
}

const sorted = (xs: string[]): string[] => [...xs].sort();
const round6 = (n: number): number => Math.round(n * 1e6) / 1e6;

// Metric points aggregated per (name, attrs): sum of values.
function aggregate(ps: { name: string; attrs: Record<string, unknown>; value: number }[]): string[] {
  const m = new Map<string, number>();
  for (const p of ps) {
    const k = JSON.stringify([p.name, Object.entries(p.attrs).sort()]);
    m.set(k, (m.get(k) ?? 0) + p.value);
  }
  return sorted([...m].map(([k, v]) => `${k}=${round6(v)}`));
}

async function metricsOf(env: ReturnType<typeof setup>) {
  const rms = await env.mem.collectMetrics(env.providers);
  const out: { name: string; attrs: Record<string, unknown>; value: number }[] = [];
  for (const name of [A.M_STEP_DURATION, A.M_STEP_ROUNDS, A.M_WORKFLOW_DURATION]) {
    for (const p of points(rms, name)) out.push({ name, attrs: p.attributes as Attributes, value: p.value });
  }
  return out;
}

const trees = loadWorkflowTrees();

const reportOf = (key: string): number => Number(key.slice("step:".length));

for (const v of trees.vectors) {
  test(`vector ${v.name}`, async () => {
    const env = setup();
    const sessionEnd = BASE + v.reports.length * 1000;
    await env.manual.apply(lines(v.reports));
    await env.manual.shutdown(sessionEnd);

    const spans = env.mem.spans();
    assert.equal(spans.length, v.spans.length);
    const keys = new Map(spans.map((s) => [s.spanContext().spanId, keyOf(s)]));

    const got = spans.map((s) => ({
      key: keyOf(s),
      name: s.name,
      parent: parentId(s) === undefined ? "worker" : keys.get(parentId(s)!) ?? "?",
      start: (ms(s.startTime) - BASE) / 1000,
      end: ms(s.endTime) === sessionEnd ? "session_end" : (ms(s.endTime) - BASE) / 1000,
    }));
    const want = v.spans.map((s) => ({
      key: s.key,
      name: s.name,
      parent: s.parent,
      start: s.start,
      end: s.end,
    }));
    const byKey = (a: { key: string }, b: { key: string }): number => (a.key < b.key ? -1 : 1);
    assert.deepEqual(got.sort(byKey), want.sort(byKey));

    for (const s of spans) {
      const fx = v.spans.find((x) => x.key === keyOf(s))!;
      for (const [k, val] of Object.entries(fx.attrs)) assert.equal(s.attributes[k], val, `${fx.key} ${k}`);
      assert.equal(s.attributes[A.WORKFLOW_ORIGIN], "manual");
      assert.equal(s.attributes[A.RUN_ID], undefined);
      assert.equal(s.attributes[A.HARNESS_NAME_KEY], "pi");
      assert.equal(s.attributes[A.HARNESS_VERSION], "1.2.3");
      assert.equal(s.attributes["lotan.domain"], undefined, fx.key);
      assert.equal(s.attributes[A.SPAN_INCOMPLETE], fx.end === "session_end" ? true : undefined);
      assert.notEqual(s.status.code, SpanStatusCode.ERROR);
    }

    // The documented manual transform: spans ending at session_end are incomplete, and their
    // step.duration points carry outcome "incomplete" instead of "ok". Durations are recomputed
    // from the fixture span times; rounds and workflow.duration come straight from the fixture.
    const common = (_at: number): Record<string, string> => ({
      [A.WORKFLOW_ORIGIN]: "manual",
      [A.LOTAN_VERSION]: LOTAN_VERSION,
    });
    const firstReport = (workflow: string, step: string): number =>
      reportOf(v.spans.find((x) => x.name === `step ${workflow}.${step}`)!.key);
    const sessionEndKey = v.reports.length;
    // The fixture's duration values are per-key point counts (see tracker.test.ts), not seconds,
    // so durations are recomputed from the fixture span times (report index == seconds).
    const fixtureOutcomes = v.metrics
      .filter((m) => m.name === A.M_WORKFLOW_DURATION)
      .map((m) => `${m.attrs[A.WORKFLOW]}:${m.attrs[A.OUTCOME]}`);
    const gotOutcomes = spans
      .filter((s) => s.name.startsWith("workflow "))
      .map((s) => `${s.attributes[A.WORKFLOW]}:${s.attributes[A.WORKFLOW_OUTCOME]}`);
    assert.deepEqual(sorted(gotOutcomes), sorted(fixtureOutcomes));
    const wantPoints = [
      ...v.metrics
        .filter((m) => m.name === A.M_STEP_ROUNDS)
        .map((m) => ({ name: m.name, attrs: { ...m.attrs, ...common(firstReport(m.attrs[A.WORKFLOW]!, m.attrs[A.WORKFLOW_STEP]!)) }, value: m.value })),
      ...spans
        .filter((s) => s.name.startsWith("workflow "))
        .map((s) => ({
          name: A.M_WORKFLOW_DURATION,
          attrs: {
            [A.WORKFLOW]: String(s.attributes[A.WORKFLOW]),
            [A.OUTCOME]: String(s.attributes[A.WORKFLOW_OUTCOME]),
            ...common(v.reports.findIndex((r) => parseDetail(r.detail).mol === s.attributes[A.WORKFLOW_MOLECULE])),
          },
          value: (ms(s.endTime) - ms(s.startTime)) / 1000,
        })),
      ...v.spans
        .filter((s) => s.name.startsWith("step "))
        .map((s) => {
          const [wf, st] = s.name.slice("step ".length).split(".") as [string, string];
          const end = s.end === "session_end" ? sessionEndKey : s.end;
          return {
            name: A.M_STEP_DURATION,
            attrs: {
              [A.WORKFLOW]: wf,
              [A.WORKFLOW_STEP]: st,
              [A.OUTCOME]: s.end === "session_end" ? "incomplete" : "ok",
              ...common(reportOf(s.key)),
            },
            value: end - s.start,
          };
        }),
    ];
    assert.deepEqual(aggregate(await metricsOf(env)), aggregate(wantPoints));
  });
}

test("a top-level workflow is a root span of a new trace; a nested review-panel joins its build step", async () => {
  const env = setup();
  const v = trees.vectors.find((x) => x.name === "two-nested-invocations-with-end-reports")!;
  await env.manual.apply(lines(v.reports));
  await env.manual.shutdown(BASE + 1e6);
  const spans = env.mem.spans();
  const build = spans.find((s) => s.name === "workflow build")!;
  assert.equal(parentId(build), undefined);
  const gate = spans.find((s) => s.name === "step build.review-gate")!;
  const panels = spans.filter((s) => s.name === "workflow review-panel");
  assert.equal(panels.length, 2);
  for (const p of panels) {
    assert.equal(parentId(p), gate.spanContext().spanId);
    assert.equal(p.spanContext().traceId, build.spanContext().traceId);
  }
  // two sequential top-level workflows are two traces
  const env2 = setup();
  await env2.manual.apply(
    lines([
      { phase: "build.intake", detail: "step=s1 mol=m1" },
      { phase: "build.end", detail: "step=s2 mol=m1 outcome=completed" },
      { phase: "build.intake", detail: "step=s3 mol=m2" },
    ]),
  );
  await env2.manual.shutdown(BASE + 1e6);
  const wfs = env2.mem.spans().filter((s) => s.name === "workflow build");
  assert.equal(wfs.length, 2);
  assert.notEqual(wfs[0]!.spanContext().traceId, wfs[1]!.spanContext().traceId);
});

test("bead and epics identity on every span, never a domain, even when the report carries a domain token; resolved once per root", async () => {
  const calls: string[] = [];
  const env = setup(async (bead) => {
    calls.push(bead);
    return { epic: "tevel-e1", epicRoot: "tevel-e0" };
  });
  await env.manual.apply(
    lines([
      { phase: "build.intake", detail: "step=s1 mol=m1 parent= domain=agentic bead=tevel-x1" },
      { phase: "build.review-gate", detail: "step=s2 mol=m1 parent= domain=agentic bead=tevel-x1" },
      { phase: "review-panel.scope", detail: "step=p1 mol=m2 parent=s2 domain=agentic bead=tevel-x1" },
      { phase: "review-panel.end", detail: "step=p2 mol=m2 parent=s2 outcome=completed" },
      { phase: "build.merge", detail: "step=s3 mol=m1 parent= domain=agentic bead=tevel-x1" },
    ]),
  );
  await env.manual.shutdown(BASE + 1e6);
  const spans = env.mem.spans();
  assert.ok(spans.length >= 6);
  for (const s of spans) {
    assert.equal(s.attributes["lotan.domain"], undefined, s.name);
    assert.equal(s.attributes[A.BEAD_ID], "tevel-x1", s.name);
    assert.equal(s.attributes[A.EPIC_ID], "tevel-e1", s.name);
    assert.equal(s.attributes[A.EPIC_ROOT], "tevel-e0", s.name);
    assert.equal(s.attributes[A.RUN_ID], undefined);
  }
  assert.deepEqual(calls, ["tevel-x1"]);
  const ps = await metricsOf(env);
  assert.ok(ps.length > 0);
  for (const p of ps) {
    assert.equal(p.attrs["lotan.domain"], undefined);
    assert.equal(p.attrs[A.EPIC_ID], "tevel-e1");
    assert.equal(p.attrs[A.EPIC_ROOT], "tevel-e0");
    assert.equal(p.attrs[A.BEAD_ID], undefined);
    assert.equal(p.attrs[A.RUN_ID], undefined);
    assert.equal(p.attrs[A.HARNESS_NAME_KEY], undefined);
    assert.equal(p.attrs[A.HARNESS_VERSION], undefined);
  }
});

test("an empty or failing epic resolver drops the epic attributes and fails nothing", async () => {
  for (const resolve of [async () => ({}), async (): Promise<{}> => { throw new Error("bd down"); }]) {
    const env = setup(resolve);
    await env.manual.apply(
      lines([{ phase: "build.intake", detail: "step=s1 mol=m1 domain=agentic bead=tevel-x1" }]),
    );
    await env.manual.shutdown(BASE + 1e6);
    const spans = env.mem.spans();
    assert.equal(spans.length, 2);
    for (const s of spans) {
      assert.equal(s.attributes[A.EPIC_ID], undefined);
      assert.equal(s.attributes[A.EPIC_ROOT], undefined);
      assert.equal(s.attributes[A.BEAD_ID], "tevel-x1");
    }
    for (const p of await metricsOf(env)) {
      assert.equal(p.attrs[A.EPIC_ID], undefined);
      assert.equal(p.attrs["lotan.domain"], undefined);
    }
  }
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Manual workflow metrics (R12)
test("three build.verify entries then build.end -> rounds 1,2,3 and exactly one rounds point of 3", async () => {
  const env = setup();
  await env.manual.apply(
    lines([
      { phase: "build.verify", detail: "step=s1 mol=m1" },
      { phase: "build.verify", detail: "step=s2 mol=m1" },
      { phase: "build.verify", detail: "step=s3 mol=m1" },
      { phase: "build.end", detail: "step=s4 mol=m1 outcome=completed" },
    ]),
  );
  // rounds are recorded once at shutdown, never live
  assert.equal(points(await env.mem.collectMetrics(env.providers), A.M_STEP_ROUNDS).length, 0);
  await env.manual.shutdown(BASE + 1e6);
  const steps = env.mem.spans().filter((s) => s.name === "step build.verify");
  assert.deepEqual(
    steps.map((s) => s.attributes[A.STEP_ROUND]).sort(),
    [1, 2, 3],
  );
  const rounds = points(await env.mem.collectMetrics(env.providers), A.M_STEP_ROUNDS);
  assert.equal(rounds.length, 1);
  assert.equal(rounds[0]!.value, 3);
  assert.equal(rounds[0]!.attributes[A.WORKFLOW_STEP], "verify");
  assert.equal(rounds[0]!.attributes[A.WORKFLOW_ORIGIN], "manual");
  // a second shutdown records nothing more
  await env.manual.shutdown(BASE + 2e6);
  assert.equal(points(await env.mem.collectMetrics(env.providers), A.M_STEP_ROUNDS).length, 1);
});

test("shutdown with a step and workflow still open: incomplete, status UNSET, outcome incomplete", async () => {
  const env = setup();
  await env.manual.apply(
    lines([
      { phase: "build.intake", detail: "step=s1 mol=m1" },
      { phase: "build.implement", detail: "step=s2 mol=m1" },
    ]),
  );
  assert.equal(env.mem.spans().length, 1, "only the closed intake step is exported before shutdown");
  await env.manual.shutdown(BASE + 10_000);
  const spans = env.mem.spans();
  const open = spans.find((s) => s.name === "step build.implement")!;
  const wf = spans.find((s) => s.name === "workflow build")!;
  const done = spans.find((s) => s.name === "step build.intake")!;
  for (const s of [open, wf]) {
    assert.equal(s.attributes[A.SPAN_INCOMPLETE], true, s.name);
    assert.equal(s.status.code, SpanStatusCode.UNSET, s.name);
    assert.equal(ms(s.endTime), BASE + 10_000);
  }
  assert.equal(done.attributes[A.SPAN_INCOMPLETE], undefined);
  assert.equal(wf.attributes[A.WORKFLOW_OUTCOME], "abandoned");
  assert.equal(wf.attributes[A.WORKFLOW_STEPS], 2);
  const d = (await metricsOf(env)).filter((p) => p.name === A.M_STEP_DURATION);
  const outcome = (step: string) =>
    d.find((p) => p.attrs[A.WORKFLOW_STEP] === step)!.attrs[A.OUTCOME];
  assert.equal(outcome("implement"), "incomplete");
  assert.equal(outcome("intake"), "ok");
  const w = (await metricsOf(env)).find((p) => p.name === A.M_WORKFLOW_DURATION)!;
  assert.equal(w.attrs[A.OUTCOME], "abandoned");
  assert.equal(w.value, 10);
});

test("currentContext and currentIdentity follow the current step; empty when none", async () => {
  const env = setup(async () => ({ epic: "tevel-e1" }));
  assert.equal(env.manual.currentContext(), undefined);
  assert.deepEqual(env.manual.currentIdentity(), {});
  await env.manual.apply(
    lines([
      { phase: "build.implement", detail: "step=s1 mol=m1 arm=pkg-a domain=agentic bead=tevel-x1" },
    ]),
  );
  assert.ok(env.manual.currentContext());
  assert.deepEqual(env.manual.currentIdentity(), {
    position: { workflow: "build", step: "implement", round: 1, arm: "pkg-a" },
    bead: "tevel-x1",
    epic: "tevel-e1",
  });
  await env.manual.apply(lines([{ phase: "build.end", detail: "mol=m1 outcome=completed" }]));
  assert.equal(env.manual.currentContext(), undefined);
  assert.deepEqual(env.manual.currentIdentity(), {});
  await env.manual.shutdown(BASE + 1e6);
});

test("non-grammar phases and garbage lines are swallowed", async () => {
  const env = setup();
  await env.manual.apply([
    { phase: "planning", detail: "", time: BASE },
    { phase: "", detail: "\u0000", time: BASE },
  ]);
  await env.manual.shutdown(BASE + 1000);
  assert.equal(env.mem.spans().length, 0);
});

test("explicit end report with outcome=abandoned: workflow span and duration point say abandoned", async () => {
  const env = setup();
  await env.manual.apply(
    lines([
      { phase: "build.implement", detail: "step=s1 mol=m1" },
      { phase: "build.end", detail: "mol=m1 outcome=abandoned" },
    ]),
  );
  const wf = env.mem.spans().find((s) => s.name === "workflow build")!;
  assert.ok(wf, "the end report finalizes the workflow span before shutdown");
  assert.equal(wf.attributes[A.WORKFLOW_OUTCOME], "abandoned");
  assert.equal(wf.attributes[A.SPAN_INCOMPLETE], undefined);
  assert.equal(ms(wf.endTime), BASE + 1000);
  const w = (await metricsOf(env)).find((p) => p.name === A.M_WORKFLOW_DURATION)!;
  assert.equal(w.attrs[A.OUTCOME], "abandoned");
  await env.manual.shutdown(BASE + 1e6);
});
