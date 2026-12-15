// Per-instance session state of the harness telemetry adapter, and the position/identity
// snapshot every hook stamps on its spans and metrics.
//
// One Session is created by register() (adapter.ts) per extension instance; the hook modules
// (startup.ts, chat-hooks.ts, tool-hooks.ts, shutdown.ts) receive it explicitly instead of sharing
// closure variables. Fields marked "set at session_start" stay undefined until startup.ts runs.
//
// The binding is read ONCE, by register(), before this state exists (see the BINDING SNAPSHOT
// RULE in adapter.ts); nothing here re-reads it from the environment.
import type { Attributes, Context, Span } from "@opentelemetry/api";
import type { AdapterDeps } from "./adapter.ts";
import * as A from "./attrs.ts";
import { deriveSpanId, identityStep } from "./contract.ts";
import type { ParsedTraceparent, Position } from "./contract.ts";
import type { Binding, EndpointState, Env, Mode } from "./env.ts";
import type { ExportPlan } from "./exportplan.ts";
import type { LocalLog } from "./locallog.ts";
import type { ManualJournal } from "./manual-journal.ts";
import type { ManualTraces } from "./manual.ts";
import { remoteParentContext, spanContextOf } from "./otel.ts";
import type { Instruments, Providers } from "./otel.ts";
import type { OTLPSettings } from "./otlpfile.ts";
import type { JournalTail, PositionFileReader } from "./sources.ts";
import type { SubagentBridge, SpawnIdentity } from "./subagents.ts";
import { PositionTracker } from "./tracker.ts";
import type { StepNode } from "./tracker.ts";
import { RollUp } from "./usage.ts";
import type { Watchdog } from "./watchdog.ts";

export interface Identity {
  bead?: string;
  run?: string;
  domain?: string;
  epic?: string;
  epicRoot?: string;
  drainEpic?: string;
}

export interface Snapshot {
  position?: Position;
  parentCtx?: Context;
  ident: Identity;
  spanAttrs: Attributes;
  metricAttrs: Attributes;
}

export interface CallData {
  span?: Span;
  snap: Snapshot;
}

/** Exactly one of plan (export) and localLog (the disabled marker's local log) is set. */
export interface Sink {
  plan?: ExportPlan;
  localLog?: LocalLog;
}

export interface Session {
  readonly deps: AdapterDeps;
  readonly env: Env;
  readonly endpoints: EndpointState;
  /** The effective OTLP endpoint/protocol/headers and where each came from (env or the user file). */
  readonly otlp: OTLPSettings;
  /** Where the signals go: the export plan, or the local log while the disabled marker is set. */
  readonly sink: Sink;
  /** The child-only binding, snapshotted at register(). */
  readonly binding: Binding | undefined;
  readonly mode: Mode;
  /** The telemetry namespace (attrs.ts resolveNamespace). */
  readonly namespace: A.Namespace;
  /** Parsed OTEL_RESOURCE_ATTRIBUTES, keys in the canonical (tevel) spelling. */
  readonly ra: Record<string, string>;
  readonly depth: number;
  readonly harnessVersion: string | undefined;
  readonly now: () => number;
  readonly rollup: RollUp;
  /** Open execute_tool spans by tool call id (parents of nested tool calls). */
  readonly toolSpans: Map<string, Span>;
  persona: string | undefined;
  started: boolean;
  stopped: boolean;
  sessionStart: number;
  /** The scheduler journal position source and its tracker (scheduler mode). */
  journal?: JournalTail;
  tracker: PositionTracker;
  // set at session_start
  shacharVer?: string;
  providers?: Providers;
  instruments?: Instruments;
  watchdog?: Watchdog<CallData>;
  bridge?: SubagentBridge;
  /** Manual mode: the per-session position file, its reader and the manual traces. */
  positionPath?: string;
  reader?: PositionFileReader;
  manual?: ManualTraces;
  manualJournal?: ManualJournal;
  /** Subagent mode: this agent's invoke_agent span. */
  invokeSpan?: Span;
  // per-hook
  chatStart?: number;
  lastStopReason?: string;
  /** The latest snapshot (the fallback when a refresh fails). */
  last: Snapshot;
}

export function rec(v: unknown): Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : {};
}

/** A 1..MAX_STR_BYTES-byte string, else undefined. */
export function short(v: unknown): string | undefined {
  if (typeof v !== "string") return undefined;
  const n = Buffer.byteLength(v, "utf8");
  return n >= 1 && n <= A.MAX_STR_BYTES ? v : undefined;
}

export function str(v: unknown): string | undefined {
  return typeof v === "string" && v !== "" ? v : undefined;
}

export function createSession(
  deps: AdapterDeps,
  endpoints: EndpointState,
  otlp: OTLPSettings,
  sink: Sink,
  binding: Binding | undefined,
  mode: Mode,
  ra: Record<string, string>,
  namespace: A.Namespace = A.NAMESPACE_TEVEL,
): Session {
  return {
    namespace,
    deps,
    env: deps.env,
    endpoints,
    otlp,
    sink,
    binding,
    mode,
    ra,
    depth: mode.kind === "subagent" ? mode.depth : 0,
    harnessVersion: short(deps.harnessVersion),
    now: deps.now,
    rollup: new RollUp(),
    toolSpans: new Map<string, Span>(),
    persona: mode.kind === "subagent" ? mode.binding.persona : (short(deps.env.LOTAN_AGENT_PERSONA) ?? "worker"),
    started: false,
    stopped: false,
    sessionStart: 0,
    tracker: new PositionTracker(),
    last: { ident: {}, spanAttrs: {}, metricAttrs: {} },
  };
}

export function agentName(s: Session): string {
  return s.persona ?? "subagent";
}

function positionOf(step: StepNode): Position {
  const p: Position = { workflow: step.workflow, step: step.step, round: step.round };
  if (step.arm !== null) p.arm = step.arm;
  return p;
}

function bindingPosition(b: Binding): Position | undefined {
  if (b.workflow === undefined || b.step === undefined || b.round === undefined) return undefined;
  const p: Position = { workflow: b.workflow, step: b.step, round: b.round };
  if (b.arm !== undefined) p.arm = b.arm;
  return p;
}

function identity(s: Session): Identity {
  const ra = s.ra;
  if (s.mode.kind === "scheduler") {
    return {
      bead: ra[A.BEAD_ID],
      run: ra[A.RUN_ID],
      domain: ra[A.DOMAIN], // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
      epic: ra[A.EPIC_ID],
      epicRoot: ra[A.EPIC_ROOT],
      drainEpic: ra[A.DRAIN_EPIC],
    };
  }
  if (s.mode.kind === "subagent") {
    const b = s.mode.binding;
    return { bead: b.bead ?? ra[A.BEAD_ID], run: b.run ?? ra[A.RUN_ID], domain: b.domain, epic: b.epic, epicRoot: b.epic_root };
  }
  if (s.manual === undefined) return {};
  const ci = s.manual.currentIdentity();
  return { bead: ci.bead, domain: ci.domain, epic: ci.epic, epicRoot: ci.epicRoot };
}

function addPositionAttrs(spanAttrs: Attributes, metricAttrs: Attributes, position: Position): void {
  spanAttrs[A.WORKFLOW] = position.workflow;
  spanAttrs[A.WORKFLOW_STEP] = position.step;
  spanAttrs[A.STEP_ROUND] = position.round;
  if (position.arm) spanAttrs[A.STEP_ARM] = position.arm;
  metricAttrs[A.WORKFLOW] = position.workflow;
  metricAttrs[A.WORKFLOW_STEP] = position.step;
  metricAttrs[A.STEP_ROUND] = position.round;
}

// Bead and run are span-only (high cardinality); a manual session has no run id.
function addIdentityAttrs(s: Session, spanAttrs: Attributes, metricAttrs: Attributes, ident: Identity): void {
  const b = str(ident.bead);
  const r = s.mode.kind === "manual" ? undefined : str(ident.run);
  if (b !== undefined) spanAttrs[A.BEAD_ID] = b;
  if (r !== undefined) spanAttrs[A.RUN_ID] = r;
  for (const [key, val] of [
    [A.DOMAIN, ident.domain], // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
    [A.EPIC_ID, ident.epic],
    [A.EPIC_ROOT, ident.epicRoot],
    [A.DRAIN_EPIC, ident.drainEpic],
  ] as const) {
    const v = str(val);
    if (v === undefined) continue;
    spanAttrs[key] = v;
    metricAttrs[key] = v;
  }
}

function build(s: Session, position: Position | undefined, parentCtx: Context | undefined, ident: Identity): Snapshot {
  const spanAttrs: Attributes = {};
  const metricAttrs: Attributes = {};
  if (position !== undefined) addPositionAttrs(spanAttrs, metricAttrs, position);
  addIdentityAttrs(s, spanAttrs, metricAttrs, ident);
  spanAttrs[A.HARNESS_NAME_KEY] = A.HARNESS_NAME;
  metricAttrs[A.HARNESS_NAME_KEY] = A.HARNESS_NAME;
  if (s.harnessVersion !== undefined) {
    spanAttrs[A.HARNESS_VERSION] = s.harnessVersion;
    metricAttrs[A.HARNESS_VERSION] = s.harnessVersion;
  }
  if (s.shacharVer !== undefined) metricAttrs[A.SHACHAR_VERSION] = s.shacharVer;
  return { position, parentCtx, ident, spanAttrs, metricAttrs };
}

interface Located {
  position?: Position;
  parentCtx?: Context;
}

// Scheduler: the journal drives the tracker; a step inside a workflow is parented on its derived
// (deterministic) step span id, anything else on the TRACEPARENT span itself.
function schedulerLocation(s: Session, tp: ParsedTraceparent | undefined): Located {
  if (s.journal !== undefined) {
    const r = s.journal.poll(s.now());
    if (r.reset) s.tracker = new PositionTracker();
    for (const rep of r.reports) s.tracker.apply(rep);
  }
  const cur = s.tracker.current();
  const position = cur === undefined ? undefined : positionOf(cur);
  if (tp === undefined) return { position };
  const spanId = cur !== undefined && cur.mol !== null ? deriveSpanId(tp.traceId, identityStep(cur.seq)) : tp.spanId;
  return { position, parentCtx: remoteParentContext(tp.traceId, spanId) };
}

interface ManualHook {
  before?: (journal: ManualJournal, time: number) => void;
  after?: (journal: ManualJournal, time: number) => void;
}

async function manualLocation(s: Session, hook?: ManualHook): Promise<Located> {
  if (s.manual === undefined || s.reader === undefined) return {};
  const observedAt = s.now();
  const lines = s.reader.read(observedAt);
  const journal = s.manualJournal;
  // Bracket the position pass on the same queue, so overlapping hooks cannot reorder
  // question timestamps or bind a request to a root read by a later hook.
  await s.manual.apply(lines, journal === undefined ? undefined : {
    before: hook?.before === undefined ? undefined : () => hook.before?.(journal, observedAt),
    position: lines.length === 0 ? undefined : (r, tracker) => journal.position(r, tracker),
    after: hook?.after === undefined ? undefined : () => hook.after?.(journal, observedAt),
  });
  return { position: s.manual.currentIdentity().position, parentCtx: s.manual.currentContext() };
}

function subagentLocation(s: Session, b: Binding): Located {
  return {
    position: bindingPosition(b),
    parentCtx: s.invokeSpan === undefined ? undefined : spanContextOf(s.invokeSpan),
  };
}

/** Reads the position source and returns the position, parent and identities to stamp. */
export async function refresh(s: Session, hook?: ManualHook): Promise<Snapshot> {
  let loc: Located;
  if (s.mode.kind === "scheduler") loc = schedulerLocation(s, s.mode.parent);
  else if (s.mode.kind === "manual") loc = await manualLocation(s, hook);
  else loc = subagentLocation(s, s.mode.binding);
  s.last = build(s, loc.position, loc.parentCtx, identity(s));
  return s.last;
}

/** refresh, falling back to the last snapshot when it throws. */
export async function safeRefresh(s: Session, hook?: ManualHook): Promise<Snapshot> {
  try {
    return await refresh(s, hook);
  } catch {
    return s.last;
  }
}

export function spawnIdentity(s: Session, ident: Identity): SpawnIdentity {
  const id: SpawnIdentity = { depth: s.depth, persona: agentName(s) };
  if (str(ident.bead)) id.bead = ident.bead;
  if (s.mode.kind !== "manual" && str(ident.run)) id.run = ident.run;
  if (str(ident.domain)) id.domain = ident.domain;
  if (str(ident.epic)) id.epic = ident.epic;
  if (str(ident.epicRoot)) id.epicRoot = ident.epicRoot;
  if (s.shacharVer !== undefined) id.shacharVersion = s.shacharVer;
  return id;
}
