// Subagent bridge: binding injection, usage-sink drain and degraded in-process child spans.
//
// Harness facts (evidence from the installed pi-subagents and pi packages; settled, not re-derived):
//  - Foreground (async:false) children are in-process sessions that load NO ambient (project)
//    extensions: pi-subagents src/runs/shared/child-launch.js:106 and :205-206. They therefore never
//    write a sink line; their usage is reported in the tool result `details.results: SingleResult[]`
//    (src/shared/types.d.ts:1126-1220; usage shape types.d.ts:241-248).
//  - Background children run in a detached runner process which applies the binding as env var
//    PI_SUBAGENT_EXTENSION_BINDINGS (child-launch.js:49-51, :224; src/runs/shared/extension-bindings.js)
//    and loads project extensions; a background launch returns `details.asyncId` with `results: []`
//    (src/runs/background/async-execution.js:1440, :2011).
//  - `extensionBindings` is a top-level `subagent` param (src/extension/schemas.js:141) shared by every
//    child of one call; namespace regex and 16 KiB cap in extension-bindings.js:6; rejected for
//    action "resume" (src/runs/foreground/subagent-executor.js:4724-4725) and external runners (:2187-2188).
//  - Hook order (pi-agent-core dist/agent-loop.js:376-437, :485-500): tool_execution_start fires BEFORE
//    the tool_call hook, so the execute_tool span exists when the binding is built; tool_call `input` is
//    mutable in place. A throwing tool_call handler BLOCKS the tool, so nothing here ever throws.
//
// The parent process.env is never read or written here (no TRACEPARENT leakage into siblings).
import { unlinkSync } from "node:fs";
import { join } from "node:path";
import type { Attributes, Span, Tracer } from "@opentelemetry/api";
import * as A from "./attrs.ts";
import { formatTraceparent } from "./contract.ts";
import type { Position } from "./contract.ts";
import { buildBinding } from "./env.ts";
import type { Binding } from "./env.ts";
import { spanContextOf } from "./otel.ts";
import type { Instruments } from "./otel.ts";
import { degradedChildren } from "./usage.ts";
import { readSinkSince, sinkDir } from "./usage-io.ts";
import type { DegradedChild, RollUp, SpawnKey } from "./usage.ts";

const MAX_BINDING_BYTES = 16384;
const MAX_SINK_PATH_BYTES = 4096;
const EXTERNAL_AGENT_PREFIX = "shachar-agy-";

export interface SpawnIdentity {
  /** This agent's depth. */
  depth: number;
  persona: string;
  bead?: string;
  run?: string;
  domain?: string; // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
  epic?: string;
  epicRoot?: string;
  shacharVersion?: string;
}

interface Pending {
  toolCallId: string;
  sinkPath: string;
  offset: number;
  /** True while the drain is skipping an over-long sink line (usage-io.ts readSinkSince). */
  skipping: boolean;
  lines: number;
  spawnKey: SpawnKey;
  toolSpan?: Span;
  spanAttrs: Attributes;
  startTime: number;
  identity: SpawnIdentity;
  /** The spawner's metric attrs at SPAWN time: every subagent.calls point of this spawn carries them. */
  metricAttrs: Attributes;
}

interface ExternalPending {
  childAgents: string[];
  identity: SpawnIdentity;
  metricAttrs: Attributes;
}

export interface SubagentBridgeDeps {
  tracer: Tracer;
  instruments: Pick<Instruments, "subagentCalls">;
  rollup: RollUp;
  stateDir?: string;
  tmpdir: string;
  uid?: number;
  now: () => number;
  randomHex: (bytes: number) => string;
  /** The telemetry namespace: the binding key (and its version field) a child is handed. */
  namespace?: A.Namespace;
}

/** Both binding keys: either may be forged, and either is ours. */
const BINDING_KEYS = [A.LOTAN_BINDING_NAMESPACE, A.BINDING_NAMESPACE] as const;

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function modelPart(m: string | undefined): string | undefined {
  if (m === undefined) return undefined;
  const i = m.indexOf("/");
  return i >= 0 ? m.slice(i + 1) : m;
}

/** An omitted, null or blank `action` is a fresh spawn; any other action (e.g. "resume") is not. */
function isBlankAction(a: unknown): boolean {
  return a === undefined || a === null || (typeof a === "string" && a.trim() === "");
}

/**
 * A subagent spawn-style call whose input we may annotate: blank action, no `workflow` property and
 * no malformed binding map. An action-omitted call carrying a `workflow` property is a workflow
 * selector, not a spawn: pi-subagents forwards `extensionBindings` as that workflow's child defaults,
 * which makes a later retained resume inside the workflow reject them. The property's mere presence
 * refuses injection, whatever its value (false, null, undefined and "" included); the workflow
 * source, args, paths, names and retained IDs are never inspected.
 */
function isSpawnCall(input: Record<string, unknown>): boolean {
  if (!isBlankAction(input.action)) return false;
  if (Object.hasOwn(input, "workflow")) return false;
  const existing = input.extensionBindings;
  return existing === undefined || isPlainObject(existing);
}

/**
 * Removes any entry under OUR binding keys (either namespace) that the calling agent put in `extensionBindings` itself.
 * Only the binding this adapter builds may reach a child (it names the child's usage sink, which the
 * child appends to); a forged one must not survive any path that does not inject — overflow, a
 * resume/status action, a throw. A map left empty is removed with it.
 */
function stripForgedBinding(input: Record<string, unknown>): void {
  const eb = input.extensionBindings;
  if (!isPlainObject(eb) || !BINDING_KEYS.some((k) => Object.hasOwn(eb, k))) return;
  const rest: Record<string, unknown> = { ...eb };
  for (const k of BINDING_KEYS) delete rest[k];
  if (Object.keys(rest).length === 0) delete input.extensionBindings;
  else input.extensionBindings = rest;
}

function boundedPersona(agent: unknown): string | undefined {
  if (typeof agent !== "string") return undefined;
  const n = Buffer.byteLength(agent, "utf8");
  return n >= 1 && n <= A.MAX_STR_BYTES ? agent : undefined;
}

function copyIdentity(b: Binding, id: SpawnIdentity): void {
  if (id.bead) b.bead = id.bead;
  if (id.run) b.run = id.run;
  if (id.epic) b.epic = id.epic;
  if (id.epicRoot) b.epic_root = id.epicRoot;
  if (id.shacharVersion) b.shachar_version = id.shacharVersion;
}

/**
 * The child-only binding for one spawn: depth+1, the execute_tool span as parent, the requested
 * persona, the sink path (when it fits), this agent's position and identity.
 */
function buildChildBinding(
  agent: unknown,
  spanCtx: { traceId: string; spanId: string } | undefined,
  sinkPath: string | null,
  pos: Position | undefined,
  id: SpawnIdentity,
): Binding {
  const b: Binding = { depth: id.depth + 1 };
  if (spanCtx) b.traceparent = formatTraceparent(spanCtx.traceId, spanCtx.spanId);
  const persona = boundedPersona(agent);
  if (persona !== undefined) b.persona = persona;
  if (sinkPath !== null && Buffer.byteLength(sinkPath, "utf8") <= MAX_SINK_PATH_BYTES) b.usage_sink = sinkPath;
  if (pos) {
    b.workflow = pos.workflow;
    b.step = pos.step;
    b.round = pos.round;
    if (pos.arm) b.arm = pos.arm;
  }
  copyIdentity(b, id);
  return b;
}

function spawnKeyOf(pos: Position | undefined): SpawnKey {
  return { workflow: pos?.workflow ?? "", step: pos?.step ?? "", round: pos?.round, arm: pos?.arm ?? "" };
}

function isBackground(details: unknown): boolean {
  return isPlainObject(details) && (typeof details.asyncId === "string" || details.background === true);
}

/** The degraded invoke_agent span attributes of one foreground child (no sink line arrived). */
function degradedSpanAttrs(c: DegradedChild, spanAttrs: Attributes, depth: number): Attributes {
  const attrs: Attributes = {
    ...spanAttrs,
    [A.GENAI_OPERATION]: "invoke_agent",
    [A.GENAI_AGENT]: c.agent,
    [A.AGENT_DEPTH]: depth + 1,
    [A.AGENT_TOOL_CALLS]: c.toolCalls,
    [A.AGENT_SUBAGENT_CALLS]: 0,
    [A.AGENT_DEGRADED]: true,
    [A.GENAI_USAGE_INPUT]: c.usage.input,
    [A.GENAI_USAGE_OUTPUT]: c.usage.output,
    [A.GENAI_USAGE_CACHE_READ]: c.usage.cacheRead,
    [A.GENAI_USAGE_CACHE_CREATION]: c.usage.cacheWrite,
    [A.USAGE_TOTAL_INPUT]: c.usage.input,
    [A.USAGE_TOTAL_OUTPUT]: c.usage.output,
  };
  const reqModel = modelPart(c.requestedModel ?? c.model);
  if (reqModel !== undefined) attrs[A.GENAI_REQUEST_MODEL] = reqModel;
  if (c.model !== undefined) {
    attrs[A.GENAI_RESPONSE_MODEL] = modelPart(c.model)!;
    const slash = c.model.indexOf("/");
    if (slash >= 0) attrs[A.GENAI_PROVIDER] = c.model.slice(0, slash);
  }
  if (c.thinking !== undefined) attrs[A.REQUEST_EFFORT] = c.thinking;
  return attrs;
}

function pushExternalTarget(out: string[], agent: unknown): void {
  if (typeof agent !== "string") return;
  const trimmed = agent.trim();
  if (!trimmed.startsWith(EXTERNAL_AGENT_PREFIX)) return;
  out.push(boundedPersona(trimmed) ?? "subagent");
}

function externalTargets(input: Record<string, unknown>): string[] {
  const out: string[] = [];
  const hasTasks = Array.isArray(input.tasks) && input.tasks.length > 0;
  const hasChain = Array.isArray(input.chain) && input.chain.length > 0;
  if (hasTasks || hasChain) {
    if (hasTasks) {
      for (const item of input.tasks as unknown[]) {
        if (isPlainObject(item)) pushExternalTarget(out, item.agent);
      }
    }
    if (hasChain) {
      for (const step of input.chain as unknown[]) {
        if (!isPlainObject(step)) continue;
        if (Array.isArray(step.parallel)) {
          for (const item of step.parallel) {
            if (isPlainObject(item)) pushExternalTarget(out, item.agent);
          }
        } else if (isPlainObject(step.parallel)) {
          pushExternalTarget(out, step.parallel.agent);
        } else {
          pushExternalTarget(out, step.agent);
        }
      }
    }
    return out;
  }
  pushExternalTarget(out, input.agent);
  return out;
}

export class SubagentBridge {
  readonly #d: SubagentBridgeDeps;
  readonly #pending = new Map<string, Pending>();
  readonly #external = new Map<string, ExternalPending>();
  readonly #created: string[] = [];

  constructor(deps: SubagentBridgeDeps) {
    this.#d = deps;
  }

  onToolCall(
    ev: { toolName: string; toolCallId: string; input: Record<string, unknown> },
    spawn: { toolSpan?: Span; position?: Position; identity: SpawnIdentity; spanAttrs: Attributes; metricAttrs: Attributes },
  ): void {
    try {
      if (ev.toolName !== A.SUBAGENT_TOOL || !isPlainObject(ev.input)) return;
      const input = ev.input;
      stripForgedBinding(input);
      if (!isSpawnCall(input)) return;
      const childAgents = externalTargets(input);
      if (childAgents.length > 0) {
        this.#external.set(ev.toolCallId, {
          childAgents,
          identity: spawn.identity,
          metricAttrs: spawn.metricAttrs,
        });
        return;
      }
      const existing = input.extensionBindings as Record<string, unknown> | undefined;
      const spanCtx = spawn.toolSpan?.spanContext();
      const b = buildChildBinding(input.agent, spanCtx, this.#sinkPath(spanCtx?.spanId), spawn.position, spawn.identity);
      const ns = this.#d.namespace ?? A.NAMESPACE_TEVEL;
      const next = { ...(existing ?? {}), [A.bindingNamespace(ns)]: buildBinding(b, ns) };
      if (Buffer.byteLength(JSON.stringify(next), "utf8") > MAX_BINDING_BYTES) return;
      input.extensionBindings = next;

      // Without a sink there is nothing to drain, but foreground children still yield degraded spans.
      const sinkPath = b.usage_sink ?? "";
      if (sinkPath !== "") this.#created.push(sinkPath);
      this.#pending.set(ev.toolCallId, {
        toolCallId: ev.toolCallId,
        sinkPath,
        offset: 0,
        skipping: false,
        lines: 0,
        spawnKey: spawnKeyOf(spawn.position),
        toolSpan: spawn.toolSpan,
        spanAttrs: spawn.spanAttrs,
        startTime: this.#d.now(),
        identity: spawn.identity,
        metricAttrs: spawn.metricAttrs,
      });
    } catch {
      // never throw from a tool_call handler
    }
  }

  onToolEnd(ev: { toolName: string; toolCallId: string; result: unknown; isError: boolean }): void {
    try {
      this.drainAll();
      const ext = this.#external.get(ev.toolCallId);
      if (ext) {
        this.#external.delete(ev.toolCallId);
        const outcome = ev.isError ? "error" : "ok";
        for (const child of ext.childAgents) {
          this.#d.instruments.subagentCalls.add(1, {
            [A.GENAI_AGENT]: ext.identity.persona,
            [A.AGENT_CHILD]: child,
            [A.AGENT_DEPTH]: ext.identity.depth,
            [A.OUTCOME]: outcome,
            ...ext.metricAttrs,
          });
        }
        return;
      }
      const rec = this.#pending.get(ev.toolCallId);
      if (!rec) return;
      const details = isPlainObject(ev.result) ? ev.result.details : undefined;
      if (isBackground(details)) return;
      this.#pending.delete(ev.toolCallId);
      if (rec.lines !== 0) return;
      for (const c of degradedChildren(details)) this.#recordDegraded(c, rec);
    } catch {
      // never throw
    }
  }

  // The sink file of one spawn, named after its execute_tool span (random when there is none).
  #sinkPath(spanId: string | undefined): string | null {
    const d = this.#d;
    const dir = sinkDir(d.stateDir, d.tmpdir, d.uid);
    return dir === null ? null : join(dir, `${spanId ?? d.randomHex(8)}.jsonl`);
  }

  #recordDegraded(c: DegradedChild, rec: Pending): void {
    const d = this.#d;
    const id = rec.identity;
    d.rollup.addDegraded(c, rec.spawnKey);
    d.instruments.subagentCalls.add(1, {
      [A.GENAI_AGENT]: id.persona,
      [A.AGENT_CHILD]: c.agent,
      [A.AGENT_DEPTH]: id.depth,
      [A.OUTCOME]: c.outcome,
      ...rec.metricAttrs,
    });
    if (!rec.toolSpan) return;
    const span = d.tracer.startSpan(
      `invoke_agent ${c.agent}`,
      { startTime: rec.startTime, attributes: degradedSpanAttrs(c, rec.spanAttrs, id.depth) },
      spanContextOf(rec.toolSpan),
    );
    span.end(d.now());
  }

  drainAll(): void {
    try {
      const d = this.#d;
      for (const rec of this.#pending.values()) {
        if (rec.sinkPath === "") continue;
        const r = readSinkSince(rec.sinkPath, rec.offset, rec.skipping);
        rec.offset = r.offset;
        rec.skipping = r.skipping;
        for (const line of r.lines) {
          d.rollup.addChild(line, rec.spawnKey);
          rec.lines++;
          d.instruments.subagentCalls.add(1, {
            [A.GENAI_AGENT]: rec.identity.persona,
            [A.AGENT_CHILD]: line.persona || "subagent",
            [A.AGENT_DEPTH]: rec.identity.depth,
            [A.OUTCOME]: "ok",
            ...rec.metricAttrs,
          });
        }
      }
    } catch {
      // never throw
    }
  }

  cleanup(): void {
    for (const p of this.#created) {
      try {
        unlinkSync(p);
      } catch {
        // swallow
      }
    }
  }
}
