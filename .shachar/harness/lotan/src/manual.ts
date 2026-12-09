// Manual-session workflow and step spans (R12) and the manual workflow metrics.
//
// A manual session has no scheduler, so the adapter owns the "workflow <w>" and "step <w>.<s>"
// spans itself, driven online by the PositionTracker (an online port of tree.go). Span ids are
// random (SDK default); a span is exported as soon as the tracker closes it.
//
// Assumption 3 (rounds at shutdown): tevel.run.step.rounds is counted per SESSION per
// (phase, arm), not per workflow, so the points are recorded ONCE, in shutdown(), in first-seen
// (phase, arm) order and valued at the max round (as fold_metrics.go foldRoundPoints). The
// workflow-trees.json vectors two-nested-invocations-with-end-reports (one review-panel/scope
// point of 2), step-without-mol and workflow-under-a-mol-less-step (rounds points for steps with
// no workflow) are the evidence. Step and workflow duration points are recorded live.
//
// Assumption 4 (sweep-closed workflow never reopens), as implemented: the tracker closes a
// workflow "abandoned" as soon as nothing under it is open (its sweep rule), but the vector
// nested-workflow-beside-open-arms shows the explicit end report can still arrive afterwards (the
// per-arm build.end reports close every step, then the final build.end carries outcome=completed
// at report 7, not 6). Ending the span at the sweep would contradict the fixture, so a
// sweep-closed workflow is only PENDING: its span stays open and is finalized when a later end
// report completes it (using the tracker's final end/outcome), or at shutdown. It never reopens
// after finalization: finalization is exactly once, so there is one workflow.duration point.
//
// Root rule: a top-level workflow, or a step with no workflow (parent "worker"), starts a NEW
// trace. Trace identity (bead/epics) comes from the ROOT of a span's tree.
import { ROOT_CONTEXT, type Context, type Span, type Tracer } from "@opentelemetry/api";
import * as A from "./attrs.ts";
import type { Position } from "./contract.ts";
import { spanContextOf, type Instruments } from "./otel.ts";
import { PositionTracker } from "./tracker.ts";
import type { MetricPoint, Report, StepNode, TrackerEvent, WorkflowNode } from "./tracker.ts";

export interface ManualIdentity {
  harnessName: string;
  harnessVersion?: string;
  shacharVersion?: string;
  resolveEpics: (bead: string) => Promise<{ epic?: string; epicRoot?: string }>;
}

export interface ManualDeps {
  tracer: Tracer;
  instruments: Pick<Instruments, "workflowDuration" | "stepDuration" | "stepRounds">;
  identity: ManualIdentity;
}

export interface CurrentIdentity {
  position?: Position;
  bead?: string;
  domain?: string; // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains (session.ts reads it; never set)
  epic?: string;
  epicRoot?: string;
}

interface Epics {
  epic?: string;
  epicRoot?: string;
}

interface RootInfo {
  key: string;
  bead: string | null;
}

interface Observation {
  before?: () => void;
  position?: (r: Report, tracker: PositionTracker) => void;
  after?: () => void;
}

function observe(fn: (() => void) | undefined): void {
  try {
    fn?.();
  } catch {
    // Journal recording is independent of trace export.
  }
}

export class ManualTraces {
  private readonly tracker = new PositionTracker();
  private readonly stepSpans = new Map<number, Span>();
  private readonly workflowSpans = new Map<number, Span>();
  private readonly epics = new Map<string, Epics>();
  private readonly deps: ManualDeps;
  private ordinal = 0;
  private readonly pending = new Set<number>();
  private readonly finalized = new Set<number>();
  private roundsRecorded = false;
  private queue: Promise<void> = Promise.resolve();

  constructor(deps: ManualDeps) {
    this.deps = deps;
  }

  // apply feeds report lines in order. Calls are serialized so concurrent callers cannot
  // interleave two lines; it never rejects.
  apply(lines: Omit<Report, "seq">[], observation?: Observation): Promise<void> {
    const run = this.queue.then(async () => {
      observe(observation?.before);
      for (const line of lines) {
        try {
          const report = { ...line, seq: ++this.ordinal };
          const events = this.tracker.apply(report);
          const position = observation?.position;
          if (position !== undefined) observe(() => position(report, this.tracker));
          await this.handle(events, false);
          // finalize pending workflows an end report has since completed
          this.finalizePending(false);
        } catch {
          // telemetry must never break the session
        }
      }
      observe(observation?.after);
    });
    this.queue = run;
    return run;
  }

  currentContext(): Context | undefined {
    try {
      const cur = this.tracker.current();
      const span = cur === undefined ? undefined : this.stepSpans.get(cur.index);
      return span === undefined ? undefined : spanContextOf(span);
    } catch {
      return undefined;
    }
  }

  currentIdentity(): CurrentIdentity {
    try {
      const cur = this.tracker.current();
      if (cur === undefined) return {};
      const out: CurrentIdentity = {
        position: { workflow: cur.workflow, step: cur.step, round: cur.round },
      };
      if (cur.arm !== null) out.position!.arm = cur.arm;
      const root = this.rootOfStep(cur);
      if (root.bead !== null) out.bead = root.bead;
      const e = this.epics.get(root.key);
      if (e?.epic !== undefined) out.epic = e.epic;
      if (e?.epicRoot !== undefined) out.epicRoot = e.epicRoot;
      return out;
    } catch {
      return {};
    }
  }

  // shutdown closes everything still open at `now`, then records the rounds points once.
  shutdown(now: number): Promise<void> {
    const run = this.queue.then(async () => {
      try {
        await this.handle(this.tracker.close(now), true);
      } catch {
        // swallowed
      }
      try {
        this.finalizePending(true);
      } catch {
        // swallowed
      }
      if (this.roundsRecorded) return;
      this.roundsRecorded = true;
      try {
        this.recordRounds();
      } catch {
        // swallowed
      }
    });
    this.queue = run;
    return run;
  }

  private async handle(events: TrackerEvent[], closing: boolean): Promise<void> {
    for (const ev of events) {
      try {
        switch (ev.type) {
          case "workflowOpened":
            await this.onWorkflowOpened(this.tracker.workflows()[ev.workflow]!);
            break;
          case "stepOpened":
            await this.onStepOpened(this.tracker.steps()[ev.step]!);
            break;
          case "stepClosed":
            this.onStepClosed(this.tracker.steps()[ev.step]!);
            break;
          case "workflowClosed":
            this.onWorkflowClosed(this.tracker.workflows()[ev.workflow]!, closing);
            break;
        }
      } catch {
        // one bad event must not drop the rest
      }
    }
  }

  private async onWorkflowOpened(w: WorkflowNode): Promise<void> {
    const root = this.rootOfWorkflow(w);
    await this.resolveEpics(root);
    let parent: Context | undefined;
    if (w.parent.kind === "step") {
      const s = this.stepSpans.get(w.parent.step);
      if (s !== undefined) parent = spanContextOf(s);
    } else if (w.parent.kind === "workflow") {
      const pw = this.tracker.workflowOf(w.parent.mol);
      const s = pw === undefined ? undefined : this.workflowSpans.get(pw.index);
      if (s !== undefined) parent = spanContextOf(s);
    }
    const attrs: Record<string, string | number | boolean> = {
      [A.WORKFLOW]: w.workflow,
      [A.WORKFLOW_MOLECULE]: w.mol,
      [A.WORKFLOW_ORIGIN]: "manual",
      ...this.traceIdentity(root),
    };
    if (w.parentStep !== null) attrs[A.WORKFLOW_PARENT_STEP] = w.parentStep;
    this.workflowSpans.set(w.index, this.start(`workflow ${w.workflow}`, w.start, attrs, parent));
  }

  private async onStepOpened(s: StepNode): Promise<void> {
    const root = this.rootOfStep(s);
    await this.resolveEpics(root);
    let parent: Context | undefined;
    if (s.mol !== null) {
      const w = this.tracker.workflowOf(s.mol);
      const ws = w === undefined ? undefined : this.workflowSpans.get(w.index);
      if (ws !== undefined) parent = spanContextOf(ws);
    }
    const attrs: Record<string, string | number | boolean> = {
      [A.WORKFLOW]: s.workflow,
      [A.WORKFLOW_STEP]: s.step,
      [A.STEP_ROUND]: s.round,
      [A.WORKFLOW_ORIGIN]: "manual",
      ...this.traceIdentity(root),
    };
    if (s.bead !== null) attrs[A.STEP_BEAD] = s.bead;
    if (s.arm !== null) attrs[A.STEP_ARM] = s.arm;
    if (s.mol !== null) attrs[A.WORKFLOW_MOLECULE] = s.mol;
    this.stepSpans.set(s.index, this.start(`step ${s.workflow}.${s.step}`, s.start, attrs, parent));
  }

  private onStepClosed(s: StepNode): void {
    const span = this.stepSpans.get(s.index);
    if (span === undefined) return;
    if (s.openAtEnd) span.setAttribute(A.SPAN_INCOMPLETE, true);
    span.end(s.end ?? s.start);
    const p = this.tracker.stepDurationPoint(s, "incomplete");
    this.deps.instruments.stepDuration.record(p.value, this.metricAttrs(p, this.rootOfStep(s)));
  }

  // A workflow closed with no end report is the tracker's sweep (or the session close): the
  // sweep case stays pending (see assumption 4 in the header).
  private onWorkflowClosed(w: WorkflowNode, closing: boolean): void {
    if (w.endReport === null && !closing) {
      this.pending.add(w.index);
      return;
    }
    this.finalizeWorkflow(w);
  }

  private finalizePending(all: boolean): void {
    for (const i of [...this.pending]) {
      const w = this.tracker.workflows()[i]!;
      if (all || w.endReport !== null) this.finalizeWorkflow(w);
    }
  }

  private finalizeWorkflow(w: WorkflowNode): void {
    if (!this.pending.delete(w.index) && this.finalized.has(w.index)) return;
    this.finalized.add(w.index);
    const span = this.workflowSpans.get(w.index);
    if (span === undefined) return;
    const { end, incomplete } = this.workflowExtent(w);
    span.setAttribute(A.WORKFLOW_STEPS, w.steps);
    span.setAttribute(A.WORKFLOW_OUTCOME, w.outcome ?? "abandoned");
    if (incomplete) span.setAttribute(A.SPAN_INCOMPLETE, true);
    span.end(end);
    const p = this.tracker.workflowDurationPoint(w);
    p.value = (end - w.start) / 1000;
    this.deps.instruments.workflowDuration.record(p.value, this.metricAttrs(p, this.rootOfWorkflow(w)));
  }

  // The tracker's end/openAtEnd, except that without an end report a step opened after the sweep
  // keeps the workflow alive until its own end.
  private workflowExtent(w: WorkflowNode): { end: number; incomplete: boolean } {
    let end = w.end ?? w.start;
    let incomplete = w.openAtEnd;
    if (w.endReport !== null) return { end, incomplete };
    for (const s of this.tracker.steps()) {
      if (s.mol !== w.mol || s.end === null) continue;
      if (s.end > end) end = s.end;
      incomplete = incomplete || s.openAtEnd;
    }
    return { end, incomplete };
  }

  private recordRounds(): void {
    const points = this.tracker.roundsPoints();
    // roundsPoints is one point per distinct (phase, arm) in first-seen order; walk the steps
    // the same way to find each point's first step.
    const firsts: StepNode[] = [];
    const seen = new Set<string>();
    for (const s of this.tracker.steps()) {
      const k = `${s.workflow}.${s.step}\u0000${s.arm ?? ""}`;
      if (seen.has(k)) continue;
      seen.add(k);
      firsts.push(s);
    }
    points.forEach((p, i) => {
      const first = firsts[i];
      this.deps.instruments.stepRounds.record(
        p.value,
        this.metricAttrs(p, first === undefined ? undefined : this.rootOfStep(first)),
      );
    });
  }

  private start(
    name: string,
    time: number,
    attributes: Record<string, string | number | boolean>,
    parent: Context | undefined,
  ): Span {
    return parent === undefined
      ? this.deps.tracer.startSpan(name, { startTime: time, attributes, root: true }, ROOT_CONTEXT)
      : this.deps.tracer.startSpan(name, { startTime: time, attributes }, parent);
  }

  // The root of a step: its topmost workflow, or the mol-less step a nested workflow hangs from.
  private rootOfStep(s: StepNode): RootInfo {
    if (s.mol === null) return this.stepRoot(s);
    const w = this.tracker.workflowOf(s.mol);
    return w === undefined ? this.stepRoot(s) : this.rootOfWorkflow(w);
  }

  private rootOfWorkflow(w: WorkflowNode): RootInfo {
    let cur = w;
    const seen = new Set<string>();
    while (!seen.has(cur.mol)) {
      seen.add(cur.mol);
      const p = cur.parent;
      let next: WorkflowNode | undefined;
      if (p.kind === "workflow") {
        next = this.tracker.workflowOf(p.mol);
      } else if (p.kind === "step") {
        const ps = this.tracker.steps()[p.step]!;
        if (ps.mol === null) return this.stepRoot(ps);
        next = this.tracker.workflowOf(ps.mol);
      }
      if (next === undefined) break;
      cur = next;
    }
    return { key: `mol:${cur.mol}`, bead: cur.bead };
  }

  private stepRoot(s: StepNode): RootInfo {
    return { key: `step:${s.report}`, bead: s.beadToken };
  }

  // Epics are resolved once per root, and a root with a bead token shares the answer with every
  // root carrying the same token.
  private async resolveEpics(root: RootInfo): Promise<void> {
    if (root.bead === null || this.epics.has(root.key)) return;
    const shared = `bead:${root.bead}`;
    const known = this.epics.get(shared);
    if (known !== undefined) {
      this.epics.set(root.key, known);
      return;
    }
    let found: Epics = {};
    try {
      found = (await this.deps.identity.resolveEpics(root.bead)) ?? {};
    } catch {
      found = {};
    }
    this.epics.set(shared, found);
    this.epics.set(root.key, found);
  }

  private traceIdentity(root: RootInfo): Record<string, string> {
    const id = this.deps.identity;
    const out: Record<string, string> = {};
    if (root.bead !== null) out[A.BEAD_ID] = root.bead;
    const e = this.epics.get(root.key);
    if (e?.epic !== undefined) out[A.EPIC_ID] = e.epic;
    if (e?.epicRoot !== undefined) out[A.EPIC_ROOT] = e.epicRoot;
    out[A.HARNESS_NAME_KEY] = id.harnessName;
    if (id.harnessVersion !== undefined) out[A.HARNESS_VERSION] = id.harnessVersion;
    return out;
  }

  // Exactly the fold key sets: point attrs + origin + epics (when known) + shachar version.
  private metricAttrs(p: MetricPoint, root: RootInfo | undefined): Record<string, string> {
    const out: Record<string, string> = { ...p.attrs, [A.WORKFLOW_ORIGIN]: "manual" };
    if (root !== undefined) {
      const e = this.epics.get(root.key);
      if (e?.epic !== undefined) out[A.EPIC_ID] = e.epic;
      if (e?.epicRoot !== undefined) out[A.EPIC_ROOT] = e.epicRoot;
    }
    if (this.deps.identity.shacharVersion !== undefined) {
      out[A.SHACHAR_VERSION] = this.deps.identity.shacharVersion;
    }
    return out;
  }
}
