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
// STABLE WINDOW: Pi's context transform only alters the copy sent to the model; the stored history keeps
// growing and is handed back in full on every call. So the first kept turn (the boundary) is remembered
// in the handler closure and every later call drops at least up to it, together with the state summary
// frozen at that trim. The window therefore never falls back to the untrimmed history, and the prompt
// prefix stays byte-identical (cache-warm) until the estimate again exceeds the high watermark, when
// the boundary advances to the target. A boundary that no longer appears (new session, reset) clears it.
//
// A turn starts at a user message and runs to the next one, so a tool call and its results always
// live in the same turn and a pair is never split. The newest turn is the active one and is never
// dropped. Pinned, never dropped: system messages and skill injections (user messages carrying the
// `<skill name="..." location="...">` block Pi builds for /skill:), plus a compact summary of the
// runtime state file (LOTAN_SUPERVISOR_STATE_FILE, capped at STATE_SUMMARY_MAX_BYTES) that is
// prepended whenever a trim happens. Any failure fails open: the messages go out unmodified.
//
// TOKEN ESTIMATE: the final assistant message's recorded usage measures exactly the window that was sent
// for that call (system prompt and tool declarations included), which is the same window as now minus
// what was appended since; messages after it, and all messages when it has no usable usage, are counted
// deterministically as ceil(bytes / 4).
import { readFileSync, statSync } from "node:fs";
import type { HarnessApi } from "./adapter.ts";

export const SUPERVISOR_RUNTIME_ENV = "LOTAN_SUPERVISOR_RUNTIME";
export const SUPERVISOR_STATE_FILE_ENV = "LOTAN_SUPERVISOR_STATE_FILE";
export const SUPERVISOR_TRIM_HIGH_ENV = "LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS";
export const SUPERVISOR_TRIM_TARGET_ENV = "LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS";
export const DEFAULT_TRIM_HIGH_TOKENS = 200000;
export const DEFAULT_TRIM_TARGET_TOKENS = 140000;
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
  const explicitTarget = positiveInt(env[SUPERVISOR_TRIM_TARGET_ENV]);
  const target = explicitTarget ?? (DEFAULT_TRIM_TARGET_TOKENS < high ? DEFAULT_TRIM_TARGET_TOKENS : Math.floor((high * 7) / 10));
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

/**
 * Estimated tokens of `messages` as they would be sent: the final assistant message's recorded usage
 * (it measured the window sent for that call) plus the byte/4 estimate of what follows it, or the byte/4
 * estimate of everything when it recorded no usable usage.
 */
export function estimateContextTokens(messages: readonly Message[]): number {
  let base = 0;
  let from = 0;
  for (let i = messages.length - 1; i >= 0; i--) {
    if (messages[i]!.role !== "assistant") continue;
    const t = usageTokens(messages[i]!);
    if (t !== undefined) {
      base = t;
      from = i + 1;
    }
    break;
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
  // The role === "system" arm is defensive: Pi filters system messages out before context handlers run.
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

/** Handler-closure memory of the last trim: which turn starts the kept window, and the state summary sent with it. */
export interface WindowState {
  boundary?: string;
  stateMessage?: Message;
}

/** Identity of a turn's first message; survives the structured clone Pi hands to context handlers. */
function turnKey(m: Message): string {
  return `${String(m.role)}|${String(m.timestamp)}|${JSON.stringify(m.content ?? null).slice(0, 256)}`;
}

/**
 * The windowed messages, or undefined when the history should go out unmodified. Always drops at least
 * up to the remembered boundary; when the resulting estimate still exceeds `high`, the boundary advances
 * (oldest turns go until the estimate is <= `target`; the newest turn stays) and `readState` supplies the
 * summary frozen into the new window.
 */
export function windowMessages(
  messages: Message[],
  t: TrimThresholds,
  win: WindowState,
  readState: () => string | undefined,
): Message[] | undefined {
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

  let floor = 0;
  if (win.boundary !== undefined) {
    floor = turns.findIndex((turn) => turnKey(turn[0]!) === win.boundary);
    if (floor < 0) {
      // The boundary is gone (new session, reset): start over.
      floor = 0;
      delete win.boundary;
      delete win.stateMessage;
    }
  }
  const windowOf = (from: number, state: Message | undefined): Message[] =>
    from === 0 && state === undefined ? messages : [...pinned, ...(state ? [state] : []), ...turns.slice(from).flat()];
  const current = windowOf(floor, win.stateMessage);
  const held = current === messages ? undefined : current;

  const estimate = estimateContextTokens(current);
  if (estimate <= t.high) return held;

  const stateText = readState();
  const state: Message | undefined =
    stateText === undefined ? undefined : { role: "user", content: [{ type: "text", text: stateText }], timestamp: Date.now() };
  let est = estimate + (state ? estimateMessageTokens(state) : 0) - (win.stateMessage ? estimateMessageTokens(win.stateMessage) : 0);
  let drop = floor;
  while (drop < turns.length - 1 && est > t.target) {
    for (const m of turns[drop]!) est -= estimateMessageTokens(m);
    drop++;
  }
  if (drop === floor) return held;

  const out = windowOf(drop, state);
  if (!pairsIntact(out)) return held;
  win.boundary = turnKey(turns[drop]![0]!);
  if (state) win.stateMessage = state;
  else delete win.stateMessage;
  return out;
}

export function registerSupervisorContext(pi: HarnessApi, deps: SupervisorContextDeps = {}): void {
  const env = deps.env ?? process.env;
  const enabled = () => env[SUPERVISOR_RUNTIME_ENV] === "1";

  pi.on("session_before_compact", () => (enabled() ? { cancel: true } : undefined));

  const win: WindowState = {};

  pi.on("context", (event: { messages?: unknown }) => {
    try {
      if (!enabled() || !Array.isArray(event?.messages)) return undefined;
      const messages = event.messages as Message[];
      if (!messages.every(isRecord)) return undefined;
      const thresholds = trimThresholds(env);
      const out = windowMessages(messages, thresholds, win, () => readStateSummary(env[SUPERVISOR_STATE_FILE_ENV]));
      return out === undefined ? undefined : { messages: out };
    } catch {
      return undefined;
    }
  });
}
