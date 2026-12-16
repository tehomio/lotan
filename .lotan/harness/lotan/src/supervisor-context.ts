// Supervisor runtime context windowing for the Lotan-managed Pi supervisor (`lotan supervisor run`).
// Active ONLY when the harness process carries LOTAN_SUPERVISOR_RUNTIME=1; otherwise both handlers
// are no-ops, so interactive and worker sessions never change.
//
//  * session_before_compact -> { cancel: true }: the lossy built-in auto-compaction is disabled.
//  * context (fired before each LLM call; ContextEvent {messages} -> ContextEventResult {messages}):
//    an estimate at or below trimHighTokens returns the messages untouched, which keeps the provider
//    prompt cache warm. Above it, the oldest contiguous completed turns are dropped in one chunk until
//    the estimate is at or below trimTargetTokens.
//
// A turn starts at a user message and runs to the next one, so a tool call and its results always
// live in the same turn and a pair is never split. The newest turn is the active one and is never
// dropped. Pinned, never dropped: system messages and skill injections (user messages carrying the
// `<skill name="..." location="...">` block Pi builds for /skill:), plus a compact summary of the
// runtime state file (LOTAN_SUPERVISOR_STATE_FILE, capped at STATE_SUMMARY_MAX_BYTES) that is
// prepended whenever a trim happens. Any failure fails open: the messages go out unmodified.
//
// TOKEN ESTIMATE: the latest completed assistant message's recorded usage measures everything sent
// up to it (system prompt and tool declarations included); messages after it, and all messages when
// no usage was recorded, are counted deterministically as ceil(bytes / 4).
import { readFileSync, statSync } from "node:fs";
import type { HarnessApi } from "./adapter.ts";

export const SUPERVISOR_RUNTIME_ENV = "LOTAN_SUPERVISOR_RUNTIME";
export const SUPERVISOR_STATE_FILE_ENV = "LOTAN_SUPERVISOR_STATE_FILE";
export const SUPERVISOR_TRIM_HIGH_ENV = "LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS";
export const SUPERVISOR_TRIM_TARGET_ENV = "LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS";
export const DEFAULT_TRIM_HIGH_TOKENS = 70000;
export const DEFAULT_TRIM_TARGET_TOKENS = 48000;
export const STATE_SUMMARY_MAX_BYTES = 4096;
const STATE_FILE_MAX_BYTES = 1024 * 1024;
const STATE_SUMMARY_HEADER = "[supervisor runtime state]\n";
// Summarized runtime-state.json fields, most important first; each is kept only while the summary fits.
const STATE_SUMMARY_KEYS = [
  "pending_approvals",
  "in_flight_subagents",
  "active_skills",
  "active_plugins",
  "recycle_pending",
  "recycle_reason",
  "session_generation",
  "reset_counters",
  "supervisor_id",
] as const;
const SKILL_BLOCK = /^<skill name="[^"]+" location="[^"]+">\n/;

type Message = Record<string, unknown>;

export interface SupervisorContextDeps {
  env?: Record<string, string | undefined>;
}

export interface TrimThresholds {
  high: number;
  target: number;
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function positiveInt(v: string | undefined): number | undefined {
  if (v === undefined || !/^\d+$/.test(v.trim())) return undefined;
  const n = Number(v.trim());
  return Number.isSafeInteger(n) && n > 0 ? n : undefined;
}

/** The watermarks from env; invalid values or target >= high fall back to the defaults. */
export function trimThresholds(env: Record<string, string | undefined>): TrimThresholds {
  const high = positiveInt(env[SUPERVISOR_TRIM_HIGH_ENV]) ?? DEFAULT_TRIM_HIGH_TOKENS;
  const target = positiveInt(env[SUPERVISOR_TRIM_TARGET_ENV]) ?? DEFAULT_TRIM_TARGET_TOKENS;
  return target < high ? { high, target } : { high: DEFAULT_TRIM_HIGH_TOKENS, target: DEFAULT_TRIM_TARGET_TOKENS };
}

function bytesToTokens(text: string): number {
  return Math.ceil(Buffer.byteLength(text, "utf8") / 4);
}

/** Deterministic byte/4 estimate of one message's content. */
export function estimateMessageTokens(m: Message): number {
  const c = m.content;
  if (typeof c === "string") return bytesToTokens(c);
  if (c === undefined || c === null) return 0;
  try {
    return bytesToTokens(JSON.stringify(c));
  } catch {
    return 0;
  }
}

function usageTokens(m: Message): number | undefined {
  if (m.role !== "assistant" || m.stopReason === "error" || m.stopReason === "aborted" || !isRecord(m.usage)) return undefined;
  const u = m.usage;
  const num = (k: string) => (typeof u[k] === "number" && Number.isFinite(u[k]) && (u[k] as number) >= 0 ? (u[k] as number) : 0);
  const total = num("totalTokens") || num("input") + num("output") + num("cacheRead") + num("cacheWrite");
  return total > 0 ? total : undefined;
}

/** Recorded usage of the latest measured assistant message plus the byte/4 estimate of what follows it. */
export function estimateContextTokens(messages: readonly Message[]): number {
  let base = 0;
  let from = 0;
  for (let i = messages.length - 1; i >= 0; i--) {
    const t = usageTokens(messages[i]!);
    if (t !== undefined) {
      base = t;
      from = i + 1;
      break;
    }
  }
  let sum = base;
  for (let i = from; i < messages.length; i++) sum += estimateMessageTokens(messages[i]!);
  return sum;
}

function firstText(m: Message): string {
  const c = m.content;
  if (typeof c === "string") return c;
  if (Array.isArray(c)) {
    for (const b of c) {
      if (isRecord(b) && b.type === "text" && typeof b.text === "string") return b.text;
    }
  }
  return "";
}

function isPinned(m: Message): boolean {
  return m.role === "system" || (m.role === "user" && SKILL_BLOCK.test(firstText(m)));
}

function truncateBytes(text: string, max: number): string {
  const buf = Buffer.from(text, "utf8");
  return buf.length <= max ? text : buf.subarray(0, max).toString("utf8").replace(/\uFFFD+$/, "");
}

/** The compact state summary (at most STATE_SUMMARY_MAX_BYTES), or undefined when absent or unusable. */
export function readStateSummary(file: string | undefined): string | undefined {
  if (file === undefined || file.trim() === "") return undefined;
  try {
    if (statSync(file).size > STATE_FILE_MAX_BYTES) return undefined;
    const doc: unknown = JSON.parse(readFileSync(file, "utf8"));
    if (!isRecord(doc)) return undefined;
    const kept: Record<string, unknown> = {};
    for (const key of STATE_SUMMARY_KEYS) {
      if (!Object.hasOwn(doc, key)) continue;
      const next = { ...kept, [key]: doc[key] };
      if (Buffer.byteLength(STATE_SUMMARY_HEADER + JSON.stringify(next), "utf8") <= STATE_SUMMARY_MAX_BYTES) Object.assign(kept, next);
    }
    if (Object.keys(kept).length === 0) return undefined;
    return truncateBytes(STATE_SUMMARY_HEADER + JSON.stringify(kept), STATE_SUMMARY_MAX_BYTES);
  } catch {
    return undefined;
  }
}

/** Every toolResult in the kept messages still has its assistant toolCall. */
function pairsIntact(messages: readonly Message[]): boolean {
  const calls = new Set<string>();
  for (const m of messages) {
    if (m.role === "assistant" && Array.isArray(m.content)) {
      for (const b of m.content) {
        if (isRecord(b) && b.type === "toolCall" && typeof b.id === "string") calls.add(b.id);
      }
    }
  }
  return messages.every((m) => m.role !== "toolResult" || (typeof m.toolCallId === "string" && calls.has(m.toolCallId)));
}

/**
 * The windowed messages, or the same array when nothing needs dropping. At or below `high` it is
 * returned as is; above it, oldest turns go until the estimate is <= `target` (the newest turn stays).
 */
export function trimMessages(messages: Message[], t: TrimThresholds, state?: string): Message[] {
  const total = estimateContextTokens(messages);
  if (total <= t.high) return messages;

  const pinned: Message[] = [];
  const turns: Message[][] = [];
  for (const m of messages) {
    if (isPinned(m)) {
      pinned.push(m);
      continue;
    }
    if (m.role === "user" || turns.length === 0) turns.push([]);
    turns[turns.length - 1]!.push(m);
  }
  const stateMessage: Message[] =
    state === undefined ? [] : [{ role: "user", content: [{ type: "text", text: state }], timestamp: Date.now() }];

  let estimate = total + stateMessage.reduce((n, m) => n + estimateMessageTokens(m), 0);
  let drop = 0;
  while (drop < turns.length - 1 && estimate > t.target) {
    for (const m of turns[drop]!) estimate -= estimateMessageTokens(m);
    drop++;
  }
  if (drop === 0) return messages;

  const out = [...pinned, ...stateMessage, ...turns.slice(drop).flat()];
  return pairsIntact(out) ? out : messages;
}

export function registerSupervisorContext(pi: HarnessApi, deps: SupervisorContextDeps = {}): void {
  const env = deps.env ?? process.env;
  const enabled = () => env[SUPERVISOR_RUNTIME_ENV] === "1";

  pi.on("session_before_compact", () => (enabled() ? { cancel: true } : undefined));

  pi.on("context", (event: { messages?: unknown }) => {
    try {
      if (!enabled() || !Array.isArray(event?.messages)) return undefined;
      const messages = event.messages as Message[];
      if (!messages.every(isRecord)) return undefined;
      const thresholds = trimThresholds(env);
      // Cheap pre-check so the state file is only read when a trim is due.
      if (estimateContextTokens(messages) <= thresholds.high) return undefined;
      const trimmed = trimMessages(messages, thresholds, readStateSummary(env[SUPERVISOR_STATE_FILE_ENV]));
      return trimmed === messages ? undefined : { messages: trimmed };
    } catch {
      return undefined;
    }
  });
}
