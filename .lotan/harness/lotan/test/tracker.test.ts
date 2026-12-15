// Asserts the R2 position tracker against every vector of workflow-trees.json (read from disk).
import assert from "node:assert/strict";
import { test } from "node:test";
import { PositionTracker } from "../src/tracker.ts";
import type { MetricPoint, ParentRef, StepNode, TrackerEvent } from "../src/tracker.ts";
import { loadWorkflowTrees } from "./fixtures.ts";
import type { TreeVector } from "./fixtures.ts";

const SESSION_END = 1e9;

interface Run {
  tracker: PositionTracker;
  current: (string | null)[];
  events: TrackerEvent[][];
  closeEvents: TrackerEvent[];
}

function run(v: TreeVector): Run {
  const tracker = new PositionTracker();
  const current: (string | null)[] = [];
  const events: TrackerEvent[][] = [];
  v.reports.forEach((r, i) => {
    events.push(tracker.apply({ seq: i, time: i, phase: r.phase, detail: r.detail }));
    const c = tracker.current();
    current.push(c === undefined ? null : `step:${c.report}`);
  });
  const closeEvents = tracker.close(SESSION_END);
  return { tracker, current, events, closeEvents };
}

function parentKey(p: ParentRef, steps: readonly StepNode[]): string {
  if (p.kind === "worker") return "worker";
  if (p.kind === "workflow") return `workflow:${p.mol}`;
  return `step:${steps[p.step]!.report}`;
}

// time == report index, so an end time is the closing report's index; only the session end differs.
function endOf(end: number | null): number | "session_end" {
  assert.notEqual(end, null);
  return end === SESSION_END ? "session_end" : end!;
}

type Span = {
  key: string;
  name: string;
  parent: string;
  start: number;
  end: number | "session_end";
  attrs: Record<string, string | number>;
};

function spansOf(t: PositionTracker): Span[] {
  const out: Span[] = [];
  const steps = t.steps();
  for (const s of steps) {
    const attrs: Record<string, string | number> = { "tevel.step.round": s.round };
    if (s.arm !== null) attrs["tevel.step.arm"] = s.arm;
    if (s.bead !== null) attrs["tevel.step.bead"] = s.bead;
    out.push({
      key: `step:${s.report}`,
      name: `step ${s.workflow}.${s.step}`,
      parent: parentKey(s.parent, steps),
      start: s.start,
      end: endOf(s.end),
      attrs,
    });
  }
  for (const w of t.workflows()) {
    out.push({
      key: `workflow:${w.mol}`,
      name: `workflow ${w.workflow}`,
      parent: parentKey(w.parent, steps),
      start: w.firstReport,
      end: endOf(w.end),
      attrs: { "tevel.workflow.steps": w.steps },
    });
  }
  return out;
}

const byKey = (a: { key: string }, b: { key: string }): number => (a.key < b.key ? -1 : 1);

// Durations aggregate per distinct (name, attrs) with value = number of points (as the
// fixture describes); rounds points are one per (phase, arm) and pass through unchanged.
function aggregate(points: MetricPoint[]): MetricPoint[] {
  const m = new Map<string, MetricPoint>();
  const rounds = points.filter((p) => p.name === "tevel.run.step.rounds");
  for (const p of points.filter((q) => q.name !== "tevel.run.step.rounds")) {
    const k = JSON.stringify([p.name, Object.entries(p.attrs).sort()]);
    const prev = m.get(k);
    m.set(k, { name: p.name, attrs: p.attrs, value: (prev?.value ?? 0) + 1 });
  }
  return [...rounds, ...m.values()];
}

const norm = (ps: MetricPoint[]): string[] =>
  ps.map((p) => JSON.stringify([p.name, Object.entries(p.attrs).sort(), p.value])).sort();

const trees = loadWorkflowTrees();

for (const v of trees.vectors) {
  test(`vector ${v.name}`, () => {
    const r = run(v);
    const got = spansOf(r.tracker).sort(byKey);
    const want = [...v.spans].sort(byKey);
    assert.deepEqual(got, want);
    assert.deepEqual(r.current, v.current);
    const points: MetricPoint[] = [
      ...r.tracker.roundsPoints(),
      ...r.tracker.steps().map((s) => r.tracker.stepDurationPoint(s, "ok")),
      ...r.tracker.workflows().map((w) => r.tracker.workflowDurationPoint(w)),
    ];
    assert.deepEqual(norm(aggregate(points)), norm(v.metrics));
  });
}

test("step-reentered-three-times has rounds 1..3 and one rounds point of 3", () => {
  const v = trees.vectors.find((x) => x.name === "step-reentered-three-times");
  assert.ok(v);
  const r = run(v);
  const verify = r.tracker.steps().filter((s) => s.step === "verify");
  assert.deepEqual(verify.map((s) => s.round), [1, 2, 3]);
  const pts = r.tracker.roundsPoints().filter((p) => p.attrs["tevel.workflow.step"] === "verify");
  assert.equal(pts.length, 1);
  assert.equal(pts[0]!.value, 3);
});

test("event order on two-nested-invocations-with-end-reports", () => {
  const v = trees.vectors.find((x) => x.name === "two-nested-invocations-with-end-reports");
  assert.ok(v);
  const r = run(v);
  const flat = r.events.flat();
  // every workflow opens before any of its steps open, and closes after they close
  const tr = r.tracker;
  for (const w of tr.workflows()) {
    const o = flat.findIndex((e) => e.type === "workflowOpened" && e.workflow === w.index);
    const c = flat.findIndex((e) => e.type === "workflowClosed" && e.workflow === w.index);
    assert.ok(o >= 0 && c > o);
    for (const s of tr.steps().filter((x) => x.mol === w.mol)) {
      const so = flat.findIndex((e) => e.type === "stepOpened" && e.step === s.index);
      const sc = flat.findIndex((e) => e.type === "stepClosed" && e.step === s.index);
      assert.ok(o < so && so < sc && sc <= c, `${w.mol} step ${s.index}`);
    }
  }
  // within one report: workflowOpened, stepClosed (ascending), workflowClosed, stepOpened
  const rank = { workflowOpened: 0, stepClosed: 1, workflowClosed: 2, stepOpened: 3 } as const;
  for (const evs of r.events) {
    const ranks = evs.map((e) => rank[e.type]);
    assert.deepEqual(ranks, [...ranks].sort((a, b) => a - b));
    const closed = evs.flatMap((e) => (e.type === "stepClosed" ? [e.step] : []));
    assert.deepEqual(closed, [...closed].sort((a, b) => a - b));
  }
});

test("close() is idempotent and every workflow ends closed", () => {
  const v = trees.vectors[0]!;
  const r = run(v);
  assert.deepEqual(r.tracker.close(SESSION_END + 1), []);
  assert.ok(r.tracker.workflows().every((w) => w.closed));
});

test("non-grammar phases emit nothing but still count toward report indexes", () => {
  const t = new PositionTracker();
  assert.deepEqual(t.apply({ seq: 0, time: 0, phase: "starting", detail: "" }), []);
  const ev = t.apply({ seq: 1, time: 1, phase: "build.intake", detail: "step=s1" });
  assert.deepEqual(ev, [{ type: "stepOpened", step: 0 }]);
  assert.equal(t.steps()[0]!.report, 1);
  assert.equal(t.current()?.index, 0);
});

test("root() climbs from a nested step to the top workflow", () => {
  const v = trees.vectors.find((x) => x.name === "two-nested-invocations-with-end-reports");
  assert.ok(v);
  const t = run(v).tracker;
  const nested = t.workflows().find((w) => w.parent.kind === "step");
  assert.ok(nested);
  const inner = t.steps().find((s) => s.mol === nested.mol)!;
  const top = t.root(inner);
  assert.ok(top.workflow);
  assert.equal(top.workflow.parent.kind, "worker");
  const plain = trees.vectors.find((x) => x.name === "step-without-mol");
  assert.ok(plain);
  const pt = run(plain).tracker;
  assert.deepEqual(pt.root(pt.steps()[0]!), { step: pt.steps()[0]! });
});

// F1 (hygiene round 1): the contract (shachar-observability.md, Go tokens.go WorkflowAbandoned)
// accepts outcome=abandoned on an explicit end report; it must not read as "completed".
test("an explicit end report with outcome=abandoned closes the workflow abandoned", () => {
  const t = new PositionTracker();
  t.apply({ seq: 0, time: 0, phase: "build.implement", detail: "step=s1 mol=m1" });
  const ev = t.apply({ seq: 1, time: 5, phase: "build.end", detail: "mol=m1 outcome=abandoned" });
  assert.deepEqual(ev, [
    { type: "stepClosed", step: 0 },
    { type: "workflowClosed", workflow: 0 },
  ]);
  const w = t.workflowOf("m1")!;
  assert.equal(w.endReport, 1, "closed by the explicit end report, not by the sweep or close()");
  assert.equal(w.end, 5);
  assert.equal(w.outcome, "abandoned");
  assert.deepEqual(t.workflowDurationPoint(w).attrs, { "tevel.workflow": "build", outcome: "abandoned" });
});

test("every contract outcome token round-trips; an unknown one reads as completed", () => {
  for (const [token, want] of [
    ["completed", "completed"],
    ["superseded", "superseded"],
    ["blocked", "blocked"],
    ["exhausted", "exhausted"],
    ["abandoned", "abandoned"],
    ["bogus", "completed"],
  ] as const) {
    const t = new PositionTracker();
    t.apply({ seq: 0, time: 0, phase: "build.implement", detail: "step=s1 mol=m1" });
    t.apply({ seq: 1, time: 1, phase: "build.end", detail: `mol=m1 outcome=${token}` });
    assert.equal(t.workflowOf("m1")!.outcome, want, token);
  }
});
