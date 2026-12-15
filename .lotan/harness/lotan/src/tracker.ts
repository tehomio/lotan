// R2 position tracker: an ONLINE port of internal/sessiontrace/tree.go.
//
// Method map (TS -> tree.go):
//   apply()                 -> treeBuilder.report (+ openWorkflow, resolve, endReport,
//                              stepReport, stepEndsOn, descends, stepReaches)
//   close()                 -> tree.close / tree.closeWorkflow / tree.isChildOf
//   sweep (private)         -> NEW online rule with no tree.go counterpart: a workflow with
//                              nothing open is closed "abandoned" as soon as that is known,
//                              so a live span can be ended before the session does. The
//                              result agrees with close() on every workflow-trees.json vector.
//   current()               -> treeBuilder.current (tail of treeBuilder.report)
//   roundsPoints()          -> fold_metrics.go foldRoundPoints
//   stepDurationPoint()     -> fold_metrics.go step duration points
//   workflowDurationPoint() -> fold_metrics.go foldWorkflowDurationPoints
// The R2 report cap is not ported: tree.go on this branch is the pre-cap version.
import * as A from "./attrs.ts";
import { parseDetail, splitPhase } from "./contract.ts";
import type { DetailTokens } from "./contract.ts";

type PhaseParts = NonNullable<ReturnType<typeof splitPhase>>;

export interface Report {
  seq: number;
  time: number;
  phase: string;
  detail: string;
}

export type ParentRef =
  | { kind: "worker" }
  | { kind: "step"; step: number }
  | { kind: "workflow"; mol: string };

export interface StepNode {
  index: number;
  report: number;
  seq: number;
  workflow: string;
  step: string;
  round: number;
  arm: string | null;
  bead: string | null;
  mol: string | null;
  beadToken: string | null;
  parent: ParentRef;
  start: number;
  end: number | null;
  endReport: number | null;
  openAtEnd: boolean;
}

export type WorkflowOutcome = "completed" | "superseded" | "blocked" | "exhausted" | "abandoned";

export interface WorkflowNode {
  index: number;
  mol: string;
  workflow: string;
  firstReport: number;
  start: number;
  parentStep: string | null;
  parent: ParentRef;
  endReport: number | null;
  outcome: WorkflowOutcome | null;
  steps: number;
  end: number | null;
  closed: boolean;
  openAtEnd: boolean;
  bead: string | null;
}

export type TrackerEvent =
  | { type: "workflowOpened"; workflow: number }
  | { type: "stepClosed"; step: number }
  | { type: "stepOpened"; step: number }
  | { type: "workflowClosed"; workflow: number };

export interface MetricPoint {
  name: string;
  attrs: Record<string, string>;
  value: number;
}

const OUTCOMES: readonly WorkflowOutcome[] = ["completed", "superseded", "blocked", "exhausted", "abandoned"];

function isOutcome(v: string | null): v is WorkflowOutcome {
  return v !== null && (OUTCOMES as readonly string[]).includes(v);
}

export class PositionTracker {
  private readonly _steps: StepNode[] = [];
  private readonly _workflows: WorkflowNode[] = [];
  private readonly byMol = new Map<string, number>();
  private readonly rounds = new Map<string, number>();
  private reports = 0;
  private _current: StepNode | undefined;
  private finished = false;

  apply(r: Report): TrackerEvent[] {
    const events: TrackerEvent[] = [];
    const i = this.reports++;
    const split = splitPhase(r.phase);
    if (split === null) return events;
    const tok = parseDetail(r.detail);
    const outcome: WorkflowOutcome = isOutcome(tok.outcome) ? tok.outcome : "completed";

    if (tok.mol !== null && !this.byMol.has(tok.mol)) {
      const parent = this.resolve(tok.parent);
      const w: WorkflowNode = {
        index: this._workflows.length,
        mol: tok.mol,
        workflow: split.workflow,
        firstReport: i,
        start: r.time,
        parentStep: tok.parent,
        parent,
        endReport: null,
        outcome: null,
        steps: 0,
        end: null,
        closed: false,
        openAtEnd: false,
        bead: tok.bead,
      };
      this.byMol.set(tok.mol, w.index);
      this._workflows.push(w);
      events.push({ type: "workflowOpened", workflow: w.index });
    }

    if (split.step === "end") {
      this.endReport(i, r, tok, outcome, events);
    } else {
      this.stepReport(i, r, split, tok, events);
    }
    this.sweep(events);
    this._current = undefined;
    for (let s = this._steps.length - 1; s >= 0; s--) {
      if (this._steps[s]!.endReport === null && !this._steps[s]!.openAtEnd) {
        this._current = this._steps[s];
        break;
      }
    }
    return events;
  }

  close(end: number): TrackerEvent[] {
    const events: TrackerEvent[] = [];
    if (this.finished) return events;
    this.finished = true;
    for (const s of this._steps) {
      if (s.endReport === null && !s.openAtEnd) {
        s.end = end;
        s.openAtEnd = true;
        events.push({ type: "stepClosed", step: s.index });
      }
    }
    this._current = undefined;
    for (let wi = this._workflows.length - 1; wi >= 0; wi--) {
      const w = this._workflows[wi]!;
      if (w.closed) continue;
      this.closeWorkflow(w);
      events.push({ type: "workflowClosed", workflow: wi });
    }
    return events;
  }

  current(): StepNode | undefined {
    return this._current;
  }

  steps(): readonly StepNode[] {
    return this._steps;
  }

  workflows(): readonly WorkflowNode[] {
    return this._workflows;
  }

  workflowOf(mol: string): WorkflowNode | undefined {
    const i = this.byMol.get(mol);
    return i === undefined ? undefined : this._workflows[i];
  }

  // root: follow parents upward (step -> workflow -> that workflow's parent step -> ...)
  // to the top. `workflow` is the topmost workflow and `step` the step directly under it
  // on the path from the argument; a mol-less step (or one whose workflow is unknown)
  // returns {step} alone.
  root(step: StepNode): { workflow?: WorkflowNode; step: StepNode } {
    let cur = step;
    let top: WorkflowNode | undefined;
    const seen = new Set<string>();
    let parent: ParentRef = step.parent;
    while (parent.kind === "workflow" && !seen.has(parent.mol)) {
      seen.add(parent.mol);
      const w = this.workflowOf(parent.mol);
      if (w === undefined) break;
      top = w;
      if (w.parent.kind === "step") cur = this._steps[w.parent.step]!;
      parent = w.parent.kind === "worker" ? w.parent : w.parent.kind === "step" ? cur.parent : w.parent;
    }
    return top === undefined ? { step: cur } : { workflow: top, step: cur };
  }

  stepDurationPoint(s: StepNode, openAtEndOutcome: "ok" | "incomplete"): MetricPoint {
    return {
      name: A.M_STEP_DURATION,
      attrs: {
        [A.WORKFLOW]: s.workflow,
        [A.WORKFLOW_STEP]: s.step,
        [A.OUTCOME]: s.openAtEnd ? openAtEndOutcome : "ok",
      },
      value: ((s.end ?? s.start) - s.start) / 1000,
    };
  }

  workflowDurationPoint(w: WorkflowNode): MetricPoint {
    return {
      name: A.M_WORKFLOW_DURATION,
      attrs: { [A.WORKFLOW]: w.workflow, [A.OUTCOME]: w.outcome ?? "abandoned" },
      value: ((w.end ?? w.start) - w.start) / 1000,
    };
  }

  roundsPoints(): MetricPoint[] {
    const order: string[] = [];
    const max = new Map<string, number>();
    const first = new Map<string, StepNode>();
    for (const s of this._steps) {
      const k = `${s.workflow}.${s.step}\u0000${s.arm ?? ""}`;
      if (!max.has(k)) {
        order.push(k);
        first.set(k, s);
      }
      max.set(k, Math.max(max.get(k) ?? 0, s.round));
    }
    return order.map((k) => {
      const s = first.get(k)!;
      return {
        name: A.M_STEP_ROUNDS,
        attrs: { [A.WORKFLOW]: s.workflow, [A.WORKFLOW_STEP]: s.step },
        value: max.get(k)!,
      };
    });
  }

  // resolve: the latest existing step whose bead (step token) is p, else an existing
  // workflow with mol p, else the worker. Runs before the new workflow registers.
  private resolve(p: string | null): ParentRef {
    if (p === null) return { kind: "worker" };
    for (let s = this._steps.length - 1; s >= 0; s--) {
      if (this._steps[s]!.bead === p) return { kind: "step", step: s };
    }
    if (this.byMol.has(p)) return { kind: "workflow", mol: p };
    return { kind: "worker" };
  }

  private endStep(s: StepNode, i: number, time: number, events: TrackerEvent[]): void {
    s.endReport = i;
    s.end = time;
    events.push({ type: "stepClosed", step: s.index });
  }

  private endReport(i: number, r: Report, tok: DetailTokens, outcome: WorkflowOutcome, events: TrackerEvent[]): void {
    const { mol, arm } = tok;
    if (mol === null) return;
    for (const s of this._steps) {
      if (this.isOpen(s) && s.mol === mol && (arm === null || s.arm === arm)) this.endStep(s, i, r.time, events);
    }
    if (arm === null) this.endWorkflow(this._workflows[this.byMol.get(mol)!]!, i, r.time, outcome, events);
  }

  // An explicit end report: the first one sets the workflow's end and outcome.
  private endWorkflow(w: WorkflowNode, i: number, time: number, outcome: WorkflowOutcome, events: TrackerEvent[]): void {
    if (w.endReport !== null) return;
    w.endReport = i;
    w.end = time;
    w.outcome = outcome;
    if (w.closed) return;
    w.closed = true;
    events.push({ type: "workflowClosed", workflow: w.index });
  }

  private isOpen(s: StepNode): boolean {
    return s.endReport === null && !s.openAtEnd;
  }

  private stepReport(i: number, r: Report, split: PhaseParts, tok: DetailTokens, events: TrackerEvent[]): void {
    const { workflow, step } = split;
    for (const s of this._steps) {
      if (this.isOpen(s) && this.stepEndsOn(s, tok.mol, tok.arm)) {
        this.endStep(s, i, r.time, events);
      }
    }
    const key = `${r.phase}\u0000${tok.arm ?? ""}`;
    const round = (this.rounds.get(key) ?? 0) + 1;
    this.rounds.set(key, round);
    let parent: ParentRef = { kind: "worker" };
    if (tok.mol !== null) {
      parent = { kind: "workflow", mol: tok.mol };
      this._workflows[this.byMol.get(tok.mol)!]!.steps++;
    }
    const node: StepNode = {
      index: this._steps.length,
      report: i,
      seq: r.seq,
      workflow,
      step,
      round,
      arm: tok.arm,
      bead: tok.step,
      mol: tok.mol,
      beadToken: tok.bead,
      parent,
      start: r.time,
      end: null,
      endReport: null,
      openAtEnd: false,
    };
    this._steps.push(node);
    events.push({ type: "stepOpened", step: node.index });
  }

  private stepEndsOn(s: StepNode, mol: string | null, arm: string | null): boolean {
    if (mol === null) return s.mol === null && s.arm === arm;
    if (s.mol === mol) return s.arm === arm;
    return !this.descends(mol, s);
  }

  // descends: whether workflow mol runs inside step s (walk up from mol).
  private descends(mol: string, s: StepNode): boolean {
    const visited = new Set<string>();
    let m: string | boolean = mol;
    while (typeof m === "string" && !visited.has(m)) {
      visited.add(m);
      m = this.descendsStep(m, s);
    }
    return m === true;
  }

  // One step of descends: true/false when decided at workflow m, else the next mol up.
  private descendsStep(m: string, s: StepNode): string | boolean {
    const wi = this.byMol.get(m);
    if (wi === undefined) return false;
    const p = this._workflows[wi]!.parent;
    if (p.kind === "worker") return false;
    const sameMol = (x: string | null): boolean => s.mol !== null && x === s.mol;
    if (p.kind === "workflow") return sameMol(p.mol) || p.mol;
    const pStep = this._steps[p.step]!;
    if (pStep === s || sameMol(pStep.mol)) return true;
    return pStep.mol ?? false;
  }

  private isChildOf(c: WorkflowNode, mol: string): boolean {
    if (c.parent.kind === "workflow") return c.parent.mol === mol;
    if (c.parent.kind === "step") return this._steps[c.parent.step]!.mol === mol;
    return false;
  }

  // Close workflow w as abandoned at the latest end of its own steps and direct
  // child workflows (its start when none); openAtEnd when any of those is.
  private closeWorkflow(w: WorkflowNode): void {
    w.closed = true;
    w.openAtEnd = false;
    if (w.endReport !== null) return;
    w.outcome = "abandoned";
    let end = w.start;
    let seen = false;
    const take = (e: number | null, open: boolean): void => {
      if (e === null) return;
      if (!seen || e > end) end = e;
      seen = true;
      w.openAtEnd = w.openAtEnd || open;
    };
    for (const s of this._steps) if (s.mol === w.mol) take(s.end, s.openAtEnd);
    for (const c of this._workflows) {
      if (c.index > w.index && this.isChildOf(c, w.mol)) take(c.end, c.openAtEnd);
    }
    w.end = end;
  }

  private sweep(events: TrackerEvent[]): void {
    for (let wi = this._workflows.length - 1; wi >= 0; wi--) {
      const w = this._workflows[wi]!;
      if (w.closed || w.endReport !== null || w.steps < 1) continue;
      const openStep = this._steps.some((s) => s.mol === w.mol && s.endReport === null && !s.openAtEnd);
      if (openStep) continue;
      const openChild = this._workflows.some((c) => !c.closed && this.isChildOf(c, w.mol));
      if (openChild) continue;
      this.closeWorkflow(w);
      events.push({ type: "workflowClosed", workflow: wi });
    }
  }
}
