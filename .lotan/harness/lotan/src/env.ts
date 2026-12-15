// Environment-derived decisions: OTEL_SDK_DISABLED, resource attributes, the child-only
// subagent binding, run mode and the stuck-tool threshold. Pure: nothing here
// mutates an env object. Which signals export is decided by exportplan.ts.
//
// Binding channel: pi-subagents src/runs/shared/extension-bindings.js:1-6 — the
// env var PI_SUBAGENT_EXTENSION_BINDINGS holds plain JSON keyed by a namespace
// matching ^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,62})\/[1-9][0-9]{0,8}$ (<= 16 KiB);
// ours is "tevel-telemetry/1", or "lotan-telemetry/1" (its version field spelled lotan_version)
// under the lotan namespace. The reader accepts both, preferring the lotan one.
import * as A from "./attrs.ts";
import { parseTraceparent, safeToken } from "./contract.ts";
import type { ParsedTraceparent } from "./contract.ts";

export type Env = Record<string, string | undefined>;

/** Which signals this instance records (exported, or written to the local log). */
export interface EndpointState {
  enabled: boolean;
  signals: { traces: boolean; metrics: boolean; logs: boolean };
}

function isSet(v: string | undefined): v is string {
  return v !== undefined && v !== "";
}

/** OTEL_SDK_DISABLED=true (case-insensitive, trimmed): read from the environment only. */
export function sdkDisabled(env: Env): boolean {
  return (env.OTEL_SDK_DISABLED ?? "").trim().toLowerCase() === "true";
}

export function parseResourceAttributes(raw: string | undefined): Record<string, string> {
  const out: Record<string, string> = {};
  if (!raw) return out;
  for (const part of raw.split(",")) {
    const eq = part.indexOf("=");
    if (eq < 0) continue;
    const key = part.slice(0, eq).trim();
    if (key === "") continue;
    try {
      out[key] = decodeURIComponent(part.slice(eq + 1).trim());
    } catch {
      continue;
    }
  }
  return out;
}

export interface Binding {
  traceparent?: string;
  depth?: number;
  persona?: string;
  usage_sink?: string;
  workflow?: string;
  step?: string;
  round?: number;
  arm?: string;
  bead?: string;
  run?: string;
  domain?: string; // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
  epic?: string;
  epic_root?: string;
  shachar_version?: string;
}

const NAME_GRAMMAR = /^[a-z][a-z0-9-]*$/;

function byteLen(s: string): number {
  return Buffer.byteLength(s, "utf8");
}

function boundedString(v: unknown, max: number): string | undefined {
  if (typeof v !== "string") return undefined;
  const n = byteLen(v);
  return n >= 1 && n <= max ? v : undefined;
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

const MAX_SINK_PATH_BYTES = 4096;
const MAX_DEPTH = 64;

function intIn(v: unknown, min: number, max: number): number | undefined {
  return typeof v === "number" && Number.isInteger(v) && v >= min && v <= max ? v : undefined;
}

function nameToken(v: unknown): string | undefined {
  return typeof v === "string" && NAME_GRAMMAR.test(v) ? v : undefined;
}

function safeTokenOrUndefined(v: unknown): string | undefined {
  return safeToken(v) ?? undefined;
}

function absoluteSinkPath(v: unknown): string | undefined {
  if (typeof v !== "string" || !v.startsWith("/")) return undefined;
  return byteLen(v) <= MAX_SINK_PATH_BYTES && !v.includes("\0") ? v : undefined;
}

/** One validator per binding field; a field is kept only when its validator returns a value. */
const BINDING_FIELDS: { [K in keyof Binding]-?: (v: unknown) => Binding[K] } = {
  traceparent: (v) => (typeof v === "string" && parseTraceparent(v) !== null ? v : undefined),
  depth: (v) => intIn(v, 1, MAX_DEPTH),
  persona: (v) => boundedString(v, A.MAX_STR_BYTES),
  usage_sink: absoluteSinkPath,
  workflow: nameToken,
  step: nameToken,
  round: (v) => intIn(v, 1, Number.POSITIVE_INFINITY),
  arm: safeTokenOrUndefined,
  bead: safeTokenOrUndefined,
  run: safeTokenOrUndefined,
  domain: () => undefined, // accepted, ignored: older bindings may still carry it
  epic: safeTokenOrUndefined,
  epic_root: safeTokenOrUndefined,
  shachar_version: (v) => boundedString(v, A.MAX_STR_BYTES),
};

/** The binding's version field under the lotan binding key (shachar_version under the tevel one). */
const LOTAN_VERSION_FIELD = "lotan_version";

/**
 * The raw object under our binding key in the bindings JSON — lotan-telemetry/1, else
 * tevel-telemetry/1 — with a lotan binding's lotan_version read as shachar_version; or undefined.
 */
function namespacedBinding(raw: string | undefined): Record<string, unknown> | undefined {
  if (!raw) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return undefined;
  }
  if (!isPlainObject(parsed)) return undefined;
  const lotan = parsed[A.LOTAN_BINDING_NAMESPACE];
  if (isPlainObject(lotan)) {
    const { [LOTAN_VERSION_FIELD]: version, shachar_version: _ignored, ...rest } = lotan;
    return { ...rest, shachar_version: version };
  }
  const v = parsed[A.BINDING_NAMESPACE];
  return isPlainObject(v) ? v : undefined;
}

export function readBinding(env: Env): Binding | undefined {
  const v = namespacedBinding(env.PI_SUBAGENT_EXTENSION_BINDINGS);
  if (v === undefined) return undefined;
  const b: Record<string, unknown> = {};
  for (const [k, validate] of Object.entries(BINDING_FIELDS)) {
    const val = validate(v[k]);
    if (val !== undefined) b[k] = val;
  }
  return b as Binding;
}

/** The binding's JSON object; under the lotan namespace shachar_version is written as lotan_version. */
export function buildBinding(b: Binding, ns: A.Namespace = A.NAMESPACE_TEVEL): Record<string, string | number> {
  const out: Record<string, string | number> = {};
  for (const [k, val] of Object.entries(b)) {
    const key = ns === A.NAMESPACE_LOTAN && k === "shachar_version" ? LOTAN_VERSION_FIELD : k;
    if (typeof val === "string" || typeof val === "number") out[key] = val;
  }
  return out;
}

export type Mode =
  | { kind: "subagent"; depth: number; binding: Binding }
  | { kind: "scheduler"; parent?: ParsedTraceparent }
  | { kind: "manual" };

export function resolveMode(env: Env, binding: Binding | undefined): Mode {
  if (binding) return { kind: "subagent", depth: binding.depth ?? 1, binding };
  const parent = parseTraceparent(env.TRACEPARENT);
  if (parent) return { kind: "scheduler", parent };
  if (isSet(env.TEVEL_SCHEDULER_RUN)) return { kind: "scheduler" };
  return { kind: "manual" };
}

export function stuckSeconds(env: Env): number {
  const raw = env.TEVEL_TELEMETRY_TOOL_STUCK_SECONDS?.trim();
  if (raw === undefined || !/^\d+$/.test(raw)) return 600;
  const n = Number.parseInt(raw, 10);
  if (!Number.isSafeInteger(n)) return 600;
  return n < 60 ? 60 : n;
}
