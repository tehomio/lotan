// Usage normalization, roll-up, subagent sink lines and the R6 usage file.
//
// Go counterparts: internal/telemetry/usage.go (usage-file schema) and
// internal/worker/worker.go (the wrapper that adds `spawn`).
//
// Token normalization: pi-ai already reports `input` as NON-cached prompt tokens for every
// provider (pi-ai dist/api/openai-responses-shared.js:445-446 subtracts cached and cache-write
// tokens; Anthropic reports them separately), so normalizeUsage is a clamp-and-copy.
//
// Degraded children: a foreground pi-subagents call returns `details.results: SingleResult[]`
// (pi-subagents src/shared/types.d.ts:1126-1220) whose `usage` is {input, output, cacheRead,
// cacheWrite, cost, turns} (types.d.ts:241-248).
//
// Pure module: no I/O (the sink and usage-file I/O is in usage-io.ts).
import { MAX_STR_BYTES } from "./attrs.ts";
import type { Position } from "./contract.ts";

export type TokenField = "input_tokens" | "output_tokens" | "cache_read_tokens" | "cache_write_tokens" | "reasoning_tokens";

export const TOKEN_FIELDS: readonly TokenField[] = ["input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens"];

/** The TokenUsage key each usage-file token field is read from. */
const USAGE_KEY: Record<TokenField, keyof TokenUsage> = {
  input_tokens: "input",
  output_tokens: "output",
  cache_read_tokens: "cacheRead",
  cache_write_tokens: "cacheWrite",
  reasoning_tokens: "reasoning",
};

/** At most this many rows in each of the usage file's `steps` and `subagents` lists, other rows included. */
export const MAX_USAGE_ROWS = 80;

export interface TokenUsage {
  input: number;
  output: number;
  cacheRead: number;
  cacheWrite: number;
  reasoning: number;
}

export interface ChatInfo {
  provider?: string;
  requestModel?: string;
  responseModel?: string;
  effort?: string;
}

/** "" = unknown. */
export interface SpawnKey {
  workflow: string;
  step: string;
  round?: number;
  arm: string;
}

/** The own token usage of one position (workflow, step, round, arm); an absent field was never reported. */
export interface StepRow {
  workflow: string;
  step: string;
  round?: number;
  arm: string;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  reasoning_tokens?: number;
  /** Every grouped turn reported every token field. */
  complete: boolean;
}

export interface SubagentEntry {
  workflow: string;
  step: string;
  round?: number;
  arm: string;
  persona: string;
  provider?: string;
  model?: string;
  effort?: string;
  count: number;
  input_tokens?: number;
  output_tokens?: number;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  reasoning_tokens?: number;
  complete: boolean;
}

export interface SinkLine {
  persona: string;
  provider: string;
  request_model: string;
  response_model: string;
  effort: string;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  reasoning: number;
  total_input: number;
  total_output: number;
  chat_calls: number;
  tool_calls: number;
  subagent_calls: number;
  subagents: SubagentEntry[];
  /** The writing child's own turns all reported every token field. */
  complete?: boolean;
}

export interface DegradedChild {
  agent: string;
  usage: TokenUsage;
  turns: number;
  model?: string;
  requestedModel?: string;
  thinking?: string;
  toolCalls: number;
  outcome: "ok" | "error" | "interrupted";
}

export function nonNegInt(n: unknown): number {
  return typeof n === "number" && Number.isFinite(n) && n >= 0 ? Math.trunc(n) : 0;
}

/** An integer >= 0 as is, else 0 (no truncation: a float is rejected, unlike nonNegInt). */
function nonNegIntOr0(v: unknown): number {
  return typeof v === "number" && Number.isInteger(v) && v >= 0 ? v : 0;
}

export function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function shortString(v: unknown): v is string {
  return typeof v === "string" && Buffer.byteLength(v, "utf8") <= MAX_STR_BYTES;
}

export function normalizeUsage(u: unknown): TokenUsage {
  const r = isRecord(u) ? u : {};
  return {
    input: nonNegInt(r.input),
    output: nonNegInt(r.output),
    cacheRead: nonNegInt(r.cacheRead),
    cacheWrite: nonNegInt(r.cacheWrite),
    reasoning: nonNegInt(r.reasoning),
  };
}

/** Token fields of one raw provider usage object that carry a finite non-negative number under the key normalizeUsage reads. */
export function reportedTokenFields(raw: unknown): Set<TokenField> {
  const r = isRecord(raw) ? raw : {};
  const out = new Set<TokenField>();
  for (const f of TOKEN_FIELDS) {
    const v = r[USAGE_KEY[f]];
    if (typeof v === "number" && Number.isFinite(v) && v >= 0) out.add(f);
  }
  return out;
}

type Row = StepRow | SubagentEntry;
type Loose = Record<string, string | number | boolean | undefined>;

const loose = (r: Row): Loose => r as unknown as Loose;
const isSubagent = (r: Row): r is SubagentEntry => "persona" in r;

const STEP_HEAD = ["workflow", "step", "round", "arm"] as const;
const SUBAGENT_HEAD = [...STEP_HEAD, "persona", "provider", "model", "effort"] as const;

/** a and b merged: count summed, each token field summed over the rows carrying it, complete only when both are. */
export function mergeRow<T extends StepRow | SubagentEntry>(a: T, b: T): T {
  const x = loose(a);
  const y = loose(b);
  const out: Loose = {};
  for (const k of isSubagent(a) ? SUBAGENT_HEAD : STEP_HEAD) {
    if (x[k] !== undefined) out[k] = x[k];
  }
  if (isSubagent(a)) out.count = (x.count as number) + ((y.count as number | undefined) ?? 0);
  for (const f of TOKEN_FIELDS) {
    if (x[f] !== undefined || y[f] !== undefined) out[f] = ((x[f] as number | undefined) ?? 0) + ((y[f] as number | undefined) ?? 0);
  }
  out.complete = a.complete && b.complete;
  return out as unknown as T;
}

function key(parts: readonly (string | number | undefined)[]): string {
  return parts.map((p) => (p === undefined ? "" : String(p))).join("|");
}

export function subagentKey(e: {
  workflow: string;
  step: string;
  round?: number;
  arm: string;
  persona: string;
  provider?: string;
  model?: string;
  effort?: string;
}): string {
  return key([e.workflow, e.step, e.round, e.arm, e.persona, e.provider, e.model, e.effort]);
}

export function stepKey(e: { workflow: string; step: string; round?: number; arm: string }): string {
  return key([e.workflow, e.step, e.round, e.arm]);
}

const rowKey = (r: Row): string => (isSubagent(r) ? subagentKey(r) : stepKey(r));

function otherSeed(workflow: string, subagent: boolean): Row {
  const head = { workflow, step: "other", arm: "" };
  return subagent ? { ...head, persona: "other", count: 0, complete: true } : { ...head, complete: true };
}

/** rows folded into one `other` row of `workflow`: counts and tokens summed, complete false. */
function foldRows<T extends Row>(rows: readonly T[], workflow: string, subagent: boolean): T {
  let acc = otherSeed(workflow, subagent) as T;
  for (const r of rows) acc = mergeRow(acc, r);
  return { ...acc, complete: false };
}

/**
 * At most `max` rows in first-seen order. Over the bound, the first k rows are kept (k the largest
 * value with k + distinct workflows among the rest <= max) and the rest fold into one `other` row
 * per workflow; when the workflows alone exceed max the surplus folds into one `other` workflow.
 */
export function boundRows<T extends StepRow | SubagentEntry>(rows: readonly T[], max: number): T[] {
  const limit = Math.max(1, Math.floor(max));
  if (rows.length <= limit) return rows.map((r) => ({ ...r }));
  const n = rows.length;
  const distinct = new Array<number>(n + 1).fill(0);
  const seen = new Set<string>();
  for (let i = n - 1; i >= 0; i--) {
    seen.add(rows[i]!.workflow);
    distinct[i] = seen.size;
  }
  let k = 0;
  for (let i = 0; i <= n; i++) if (i + distinct[i]! <= limit) k = i;
  const subagent = isSubagent(rows[0]!);
  const kept = rows.slice(0, k).map((r) => ({ ...r }));
  const byWorkflow = new Map<string, T[]>();
  for (const r of rows.slice(k)) {
    const group = byWorkflow.get(r.workflow);
    if (group) group.push(r);
    else byWorkflow.set(r.workflow, [r]);
  }
  let folds = [...byWorkflow].map(([workflow, group]) => foldRows(group, workflow, subagent));
  if (kept.length + folds.length > limit) {
    folds = [...folds.slice(0, limit - 1), foldRows(folds.slice(limit - 1), "other", subagent)];
  }
  // A fold whose key a kept row already holds (a previous other row) joins it: keys stay unique.
  for (const f of folds) {
    const at = kept.findIndex((r) => rowKey(r) === rowKey(f));
    if (at >= 0) kept[at] = mergeRow(kept[at]!, f);
    else kept.push(f);
  }
  return kept;
}

type Tokens = Partial<Record<TokenField, number>>;

function entryOf(
  spawn: SpawnKey,
  persona: string,
  descr: { provider?: string; model?: string; effort?: string },
  tokens: Tokens,
  complete: boolean,
): SubagentEntry {
  const e: Loose = { workflow: spawn.workflow, step: spawn.step };
  if (spawn.round !== undefined) e.round = spawn.round;
  e.arm = spawn.arm;
  e.persona = persona;
  for (const k of ["provider", "model", "effort"] as const) {
    const v = descr[k];
    if (v !== undefined && v !== "") e[k] = v;
  }
  e.count = 1;
  for (const f of TOKEN_FIELDS) {
    if (tokens[f] !== undefined) e[f] = tokens[f];
  }
  e.complete = complete;
  return e as unknown as SubagentEntry;
}

export class RollUp {
  #own: TokenUsage = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, reasoning: 0 };
  #ownComplete = true;
  #childInput = 0;
  #childOutput = 0;
  #chatCalls = 0;
  #toolCalls = 0;
  #subagentCalls = 0;
  #last: ChatInfo = {};
  #subagents = new Map<string, SubagentEntry>();
  #steps = new Map<string, StepRow>();
  #segments = new Map<string, RollUp>();

  addChat(u: TokenUsage, info: ChatInfo, position?: Position, reported?: ReadonlySet<TokenField>): void {
    this.#own.input += u.input;
    this.#own.output += u.output;
    this.#own.cacheRead += u.cacheRead;
    this.#own.cacheWrite += u.cacheWrite;
    this.#own.reasoning += u.reasoning;
    this.#chatCalls++;
    const next: ChatInfo = { ...this.#last };
    for (const k of ["provider", "requestModel", "responseModel", "effort"] as const) {
      if (info[k] !== undefined) next[k] = info[k];
    }
    this.#last = next;
    const has = (f: TokenField): boolean => reported === undefined || reported.has(f);
    const row: Loose = { workflow: position?.workflow ?? "", step: position?.step ?? "" };
    if (typeof position?.round === "number") row.round = position.round;
    row.arm = position?.arm ?? "";
    for (const f of TOKEN_FIELDS) {
      if (has(f)) row[f] = u[USAGE_KEY[f]];
    }
    row.complete = TOKEN_FIELDS.every(has);
    if (!row.complete) this.#ownComplete = false;
    this.#addStep(row as unknown as StepRow);
    for (const seg of this.#segments.values()) seg.addChat(u, info, position, reported);
  }

  addToolCall(): void {
    this.#toolCalls++;
    for (const seg of this.#segments.values()) seg.addToolCall();
  }

  addChild(line: SinkLine, spawn: SpawnKey): void {
    this.#childInput += line.total_input;
    this.#childOutput += line.total_output;
    this.#subagentCalls++;
    this.#addSubagent(
      entryOf(
        spawn,
        line.persona,
        { provider: line.provider, model: line.response_model || line.request_model, effort: line.effort },
        {
          input_tokens: line.input,
          output_tokens: line.output,
          cache_read_tokens: line.cache_read,
          cache_write_tokens: line.cache_write,
          reasoning_tokens: line.reasoning,
        },
        line.complete === true,
      ),
    );
    for (const e of line.subagents) this.#addSubagent(e);
    for (const seg of this.#segments.values()) seg.addChild(line, spawn);
  }

  addDegraded(c: DegradedChild, spawn: SpawnKey): void {
    this.#childInput += c.usage.input;
    this.#childOutput += c.usage.output;
    this.#subagentCalls++;
    const model = c.model ?? c.requestedModel;
    const slash = model === undefined ? -1 : model.indexOf("/");
    this.#addSubagent(
      entryOf(
        spawn,
        c.agent,
        { provider: slash > 0 ? model!.slice(0, slash) : undefined, model, effort: c.thinking },
        { input_tokens: c.usage.input, output_tokens: c.usage.output, cache_read_tokens: c.usage.cacheRead, cache_write_tokens: c.usage.cacheWrite },
        false,
      ),
    );
    for (const seg of this.#segments.values()) seg.addDegraded(c, spawn);
  }

  #addSubagent(e: SubagentEntry): void {
    const k = subagentKey(e);
    const cur = this.#subagents.get(k);
    this.#subagents.set(k, cur ? mergeRow(cur, e) : { ...e });
  }

  #addStep(e: StepRow): void {
    const k = stepKey(e);
    const cur = this.#steps.get(k);
    this.#steps.set(k, cur ? mergeRow(cur, e) : { ...e });
  }

  /** Starts a nested accumulator for everything added from now on; opening an open id is a no-op. */
  openSegment(id: string): void {
    if (!this.#segments.has(id)) this.#segments.set(id, new RollUp());
  }

  /** The usage file of what segment `id` received, which is then dropped; undefined for an unknown id. */
  closeSegment(id: string, persona: string, harnessName: string, harnessVersion?: string): Record<string, unknown> | undefined {
    const seg = this.#segments.get(id);
    if (seg === undefined) return undefined;
    this.#segments.delete(id);
    return seg.toUsageFile(persona, harnessName, harnessVersion);
  }

  own(): TokenUsage {
    return { ...this.#own };
  }
  totalInput(): number {
    return this.#own.input + this.#childInput;
  }
  totalOutput(): number {
    return this.#own.output + this.#childOutput;
  }
  get chatCalls(): number {
    return this.#chatCalls;
  }
  get toolCalls(): number {
    return this.#toolCalls;
  }
  get subagentCalls(): number {
    return this.#subagentCalls;
  }

  subagents(): SubagentEntry[] {
    return [...this.#subagents.values()].map((e) => ({ ...e }));
  }

  steps(): StepRow[] {
    return [...this.#steps.values()].map((e) => ({ ...e }));
  }

  toSinkLine(persona: string): SinkLine {
    return {
      persona,
      provider: this.#last.provider ?? "",
      request_model: this.#last.requestModel ?? "",
      response_model: this.#last.responseModel ?? "",
      effort: this.#last.effort ?? "",
      input: this.#own.input,
      output: this.#own.output,
      cache_read: this.#own.cacheRead,
      cache_write: this.#own.cacheWrite,
      reasoning: this.#own.reasoning,
      total_input: this.totalInput(),
      total_output: this.totalOutput(),
      chat_calls: this.#chatCalls,
      tool_calls: this.#toolCalls,
      subagent_calls: this.#subagentCalls,
      subagents: boundRows(this.subagents(), MAX_USAGE_ROWS),
      complete: this.#ownComplete,
    };
  }

  toUsageFile(persona: string, harnessName: string, harnessVersion?: string, maxRows: number = MAX_USAGE_ROWS): Record<string, unknown> {
    const out: Record<string, unknown> = { persona };
    if (this.#last.provider !== undefined) out.provider = this.#last.provider;
    if (this.#last.requestModel !== undefined) out.request_model = this.#last.requestModel;
    if (this.#last.responseModel !== undefined) out.response_model = this.#last.responseModel;
    if (this.#last.effort !== undefined) out.effort = this.#last.effort;
    out.input_tokens = this.#own.input;
    out.output_tokens = this.#own.output;
    out.cache_read_tokens = this.#own.cacheRead;
    out.cache_write_tokens = this.#own.cacheWrite;
    out.reasoning_tokens = this.#own.reasoning;
    out.total_input_tokens = this.totalInput();
    out.total_output_tokens = this.totalOutput();
    out.chat_calls = this.#chatCalls;
    out.tool_calls = this.#toolCalls;
    out.subagent_calls = this.#subagentCalls;
    out.subagents = boundRows(this.subagents(), maxRows);
    out.harness_name = harnessName;
    if (harnessVersion !== undefined) out.harness_version = harnessVersion;
    out.harness = harnessVersion === undefined ? { name: harnessName } : { name: harnessName, version: harnessVersion };
    out.steps = boundRows(this.steps(), maxRows);
    return out;
  }
}

function isPosInt(v: unknown): v is number {
  return typeof v === "number" && Number.isInteger(v) && v > 0;
}

/**
 * The descriptive strings and token fields of a raw row, copied in order into `out`. False when a
 * present field had the wrong type (it is dropped): the row can then not claim to be complete.
 */
function copyRowFields(e: Record<string, unknown>, out: Loose, strings: readonly string[]): boolean {
  let ok = true;
  for (const k of strings) {
    const v = e[k];
    if (v === undefined) continue;
    if (!shortString(v)) ok = false;
    else if (v !== "") out[k] = v;
  }
  return ok;
}

function copyTokens(e: Record<string, unknown>, out: Loose): boolean {
  let ok = true;
  for (const f of TOKEN_FIELDS) {
    const v = e[f];
    if (v === undefined) continue;
    if (typeof v === "number" && Number.isInteger(v) && v >= 0) out[f] = v;
    else ok = false;
  }
  return ok;
}

/** One validated subagent entry (round optional but, when present, a positive integer). */
function parseSubagent(e: unknown): SubagentEntry | null {
  if (!isRecord(e)) return null;
  if (!shortString(e.workflow) || !shortString(e.step) || !shortString(e.arm) || !shortString(e.persona)) return null;
  if (!isPosInt(e.count)) return null;
  if (e.round !== undefined && !isPosInt(e.round)) return null;
  const out: Loose = { workflow: e.workflow, step: e.step };
  if (e.round !== undefined) out.round = e.round;
  out.arm = e.arm;
  out.persona = e.persona;
  const strings = copyRowFields(e, out, ["provider", "model", "effort"]);
  out.count = e.count;
  const tokens = copyTokens(e, out);
  out.complete = e.complete === true && strings && tokens;
  return out as unknown as SubagentEntry;
}

/** One validated step row (round optional but, when present, a non-negative integer). */
function parseStep(e: unknown): StepRow | null {
  if (!isRecord(e)) return null;
  if (!shortString(e.workflow) || !shortString(e.step) || !shortString(e.arm)) return null;
  if (e.round !== undefined && !(typeof e.round === "number" && Number.isInteger(e.round) && e.round >= 0)) return null;
  const out: Loose = { workflow: e.workflow, step: e.step };
  if (e.round !== undefined) out.round = e.round;
  out.arm = e.arm;
  const tokens = copyTokens(e, out);
  out.complete = e.complete === true && tokens;
  return out as unknown as StepRow;
}

export function parseSteps(v: unknown): StepRow[] {
  if (!Array.isArray(v)) return [];
  const out: StepRow[] = [];
  for (const e of v) {
    const row = parseStep(e);
    if (row !== null) out.push(row);
  }
  return out;
}

export function parseSubagents(v: unknown): SubagentEntry[] {
  if (!Array.isArray(v)) return [];
  const out: SubagentEntry[] = [];
  for (const e of v) {
    const entry = parseSubagent(e);
    if (entry !== null) out.push(entry);
  }
  return out;
}

export function parseSinkLine(text: string): SinkLine | null {
  let v: unknown;
  try {
    v = JSON.parse(text);
  } catch {
    return null;
  }
  if (!isRecord(v)) return null;
  const s = (x: unknown): string => (shortString(x) ? x : "");
  const n = nonNegIntOr0;
  return {
    persona: s(v.persona),
    provider: s(v.provider),
    request_model: s(v.request_model),
    response_model: s(v.response_model),
    effort: s(v.effort),
    input: n(v.input),
    output: n(v.output),
    cache_read: n(v.cache_read),
    cache_write: n(v.cache_write),
    reasoning: n(v.reasoning),
    total_input: n(v.total_input),
    total_output: n(v.total_output),
    chat_calls: n(v.chat_calls),
    tool_calls: n(v.tool_calls),
    subagent_calls: n(v.subagent_calls),
    subagents: parseSubagents(v.subagents),
    complete: v.complete === true,
  };
}

function childOutcome(el: Record<string, unknown>): DegradedChild["outcome"] {
  if (el.interrupted === true) return "interrupted";
  return el.exitCode === 0 ? "ok" : "error";
}

/** One foreground child result, or null when it is not a record with a string agent. */
function degradedChild(el: unknown): DegradedChild | null {
  if (!isRecord(el) || typeof el.agent !== "string") return null;
  const u = isRecord(el.usage) ? el.usage : {};
  const c: DegradedChild = {
    agent: shortString(el.agent) ? el.agent : "subagent",
    usage: normalizeUsage(u),
    turns: nonNegIntOr0(u.turns),
    toolCalls: Array.isArray(el.toolCalls) ? el.toolCalls.length : 0,
    outcome: childOutcome(el),
  };
  if (shortString(el.model)) c.model = el.model;
  if (shortString(el.requestedModel)) c.requestedModel = el.requestedModel;
  if (shortString(el.thinking)) c.thinking = el.thinking;
  return c;
}

export function degradedChildren(details: unknown): DegradedChild[] {
  if (!isRecord(details) || !Array.isArray(details.results)) return [];
  const out: DegradedChild[] = [];
  for (const el of details.results) {
    const c = degradedChild(el);
    if (c !== null) out.push(c);
  }
  return out;
}
