import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { estimateContextTokens, estimateMessageTokens, readStateSummary, registerSupervisorContext, STATE_SUMMARY_MAX_BYTES, trimThresholds } from "../src/supervisor-context.ts";

type Msg = Record<string, unknown>;
type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

function setup(env: Record<string, string | undefined>) {
  const handlers = new Map<string, Handler>();
  const pi: HarnessApi = { on: (event: string, h: Handler) => void handlers.set(event, h) };
  registerSupervisorContext(pi, { env });
  const ctx = {} as HarnessContext;
  return {
    compact: () => handlers.get("session_before_compact")!({ type: "session_before_compact" }, ctx),
    context: (messages: Msg[]) => handlers.get("context")!({ type: "context", messages }, ctx) as { messages: Msg[] } | undefined,
  };
}

const text = (role: string, s: string): Msg => ({ role, content: [{ type: "text", text: s }] });
const user = (s: string) => text("user", s);
const assistant = (s: string): Msg => text("assistant", s);
const call = (id: string, pad: string): Msg => ({ role: "assistant", content: [{ type: "toolCall", id, name: "bash", arguments: { pad } }] });
const result = (id: string, pad: string): Msg => ({ role: "toolResult", toolCallId: id, content: [{ type: "text", text: pad }] });

/** `turns` turns of user prompt, tool call and result, and an answer, each ~`bytes` bytes (bytes/4 tokens) of payload. */
function conversation(turns: number, bytes: number): Msg[] {
  const pad = "x".repeat(bytes);
  const out: Msg[] = [];
  for (let i = 0; i < turns; i++) out.push(user(`prompt ${i}`), call(`c${i}`, pad), result(`c${i}`, pad), assistant(`done ${i}`));
  return out;
}

const SKILL = '<skill name="lotan-supervisor" location="/s/SKILL.md">\nbody\n</skill>\n\nrun';
const LIMITS = { LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS: "2000", LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS: "1000" };

function stateFile(content: string): string {
  const file = join(mkdtempSync(join(tmpdir(), "lotan-supctx-")), "runtime-state.json");
  writeFileSync(file, content);
  return file;
}

// @spec-ref: openspec/specs/lotan/harness/spec.md#Supervisor runtime context windowing in the Lotan Pi extension
test("without LOTAN_SUPERVISOR_RUNTIME=1 compaction proceeds and context is untouched", () => {
  for (const flag of [undefined, "0", "true"]) {
    const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: flag });
    assert.equal(h.compact(), undefined);
    assert.equal(h.context(conversation(10, 4000)), undefined);
  }
});

test("supervisor runtime cancels built-in compaction", () => {
  assert.deepEqual(setup({ LOTAN_SUPERVISOR_RUNTIME: "1" }).compact(), { cancel: true });
});

test("trimThresholds derives target as 70% whenever target is omitted", () => {
  assert.deepEqual(trimThresholds({}), { high: 200000, target: 140000 });
  assert.deepEqual(trimThresholds({ LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS: "90000" }), { high: 90000, target: 63000 });
  assert.deepEqual(trimThresholds({ LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS: "150000" }), { high: 150000, target: 105000 });
  assert.deepEqual(trimThresholds({ LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS: "300000" }), { high: 300000, target: 210000 });
});

const withUsage = (m: Msg, totalTokens: number): Msg => ({ ...m, usage: { input: totalTokens, output: 0, cacheRead: 0, cacheWrite: 0, totalTokens } });
/** `messages` with the final assistant message carrying recorded usage of `totalTokens`. */
function measuredAs(messages: Msg[], totalTokens: number): Msg[] {
  return [...messages.slice(0, -1), withUsage(messages[messages.length - 1]!, totalTokens)];
}

test("between the target and high watermarks a multi-turn conversation passes through unmodified", () => {
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  const messages = conversation(3, 1200);
  const estimate = estimateContextTokens(messages);
  assert.ok(estimate > 1000 && estimate < 2000, `estimate ${estimate}`);
  assert.equal(h.context(messages), undefined);
});

test("recorded usage of the final assistant message outranks the byte estimate in both directions", () => {
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  // Byte estimate far above high, recorded usage below it: no trim.
  const heavy = conversation(8, 1600);
  assert.ok(estimateContextTokens(heavy) > 2000);
  assert.equal(h.context(measuredAs(heavy, 1500)), undefined);

  // Byte estimate below high, recorded usage above it: trims.
  const light = conversation(2, 400);
  assert.ok(estimateContextTokens(light) < 2000);
  const trimmed = h.context(measuredAs(light, 2500))?.messages;
  assert.ok(trimmed, "expected a trim");
  assert.ok(trimmed.length < light.length);
});

test("above the high watermark the oldest turns drop to the target with tool pairs, system, skills and state pinned", () => {
  const state = stateFile(JSON.stringify({ supervisor_id: "host:default", active_skills: ["lotan-supervisor"], pending_approvals: [{ id: "apr-1" }], junk: "y".repeat(10000) }));
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1", LOTAN_SUPERVISOR_STATE_FILE: state });
  const messages = [text("system", "SYSTEM"), user(SKILL), assistant("skill ack"), ...conversation(8, 1600)];
  const trimmed = h.context(messages)?.messages;
  assert.ok(trimmed, "expected a trim");

  assert.ok(trimmed.length < messages.length);
  assert.equal(trimmed[0], messages[0]);
  assert.equal(trimmed[1], messages[1]);
  const stateText = JSON.stringify(trimmed[2]);
  assert.match(stateText, /apr-1/);
  assert.doesNotMatch(stateText, /junk/);

  // The newest turn survives whole, older turns are dropped from the front, and no pair is split.
  assert.deepEqual(trimmed.slice(-4), messages.slice(-4));
  const rest = trimmed.slice(3);
  assert.equal(rest[0]!.role, "user");
  const calls = rest.filter((m) => m.role === "assistant" && (m.content as { type: string }[])[0]!.type === "toolCall").map((m) => (m.content as { id: string }[])[0]!.id);
  const results = rest.filter((m) => m.role === "toolResult").map((m) => m.toolCallId);
  assert.deepEqual(results, calls);

  const bytes = trimmed.reduce((n, m) => n + Buffer.byteLength(JSON.stringify(m.content)), 0);
  assert.ok(bytes / 4 <= 1000 + 1, `trimmed to ${bytes / 4} tokens`);

  // Already at target: the next call keeps the very same window.
  assert.deepEqual(h.context(messages)?.messages, trimmed);
});

test("a single oversized active turn is never dropped", () => {
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  assert.equal(h.context(conversation(1, 20000)), undefined);
});

test("missing or corrupt state fails open: trimming still happens without a state summary", () => {
  const messages = conversation(8, 1600);
  for (const file of [join(tmpdir(), "lotan-supctx-missing", "runtime-state.json"), stateFile("{not json"), stateFile("[1,2]")]) {
    const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1", LOTAN_SUPERVISOR_STATE_FILE: file });
    const trimmed = h.context(messages)?.messages;
    assert.ok(trimmed && trimmed.length < messages.length);
    assert.equal(trimmed[0]!.role, "user");
    assert.ok(!JSON.stringify(trimmed[0]).includes("supervisor runtime state"));
  }
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  assert.equal(h.context(null as never), undefined);
});

test("invalid thresholds fall back to the defaults", () => {
  const h = setup({ LOTAN_SUPERVISOR_RUNTIME: "1", LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS: "1000", LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS: "5000" });
  assert.equal(h.context(conversation(8, 1600)), undefined);
});

test("an oversized summarised field is dropped so the state summary stays within its cap", () => {
  const file = stateFile(JSON.stringify({ pending_approvals: [{ id: "a".repeat(STATE_SUMMARY_MAX_BYTES + 100) }], supervisor_id: "host:default" }));
  const summary = readStateSummary(file);
  assert.ok(summary, "expected a summary");
  assert.ok(Buffer.byteLength(summary, "utf8") <= STATE_SUMMARY_MAX_BYTES);
  assert.match(summary, /supervisor_id/);
  assert.doesNotMatch(summary, /pending_approvals/);
});

test("the window stays trimmed when the trimmed size is fed back as the next usage", () => {
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  const pad = "x".repeat(1600);
  const history: Msg[] = [];
  let firstKept = -1;
  let trims = 0;
  // One model call: the handler windows the history, and Pi records on the new assistant message the
  // size the provider measured for the prompt actually sent (plus a fixed system-prompt overhead).
  const callModel = (assistantMessage: Msg, label: string) => {
    const out = h.context(history)?.messages;
    const sent = out ?? history;
    const measured = sent.reduce((n, m) => n + estimateMessageTokens(m), 0) + 100;
    if (out) trims++;
    if (trims > 0) {
      assert.ok(out, `${label} must stay trimmed, never fall back to the full history`);
      assert.ok(measured <= 2000, `${label} sent ${measured} tokens`);
      const kept = history.findIndex((m) => out.includes(m) && m.role === "user");
      assert.ok(kept >= firstKept, `${label} window moved backwards (${kept} < ${firstKept})`);
      firstKept = kept;
    }
    history.push(withUsage(assistantMessage, measured));
  };
  for (let i = 0; i < 16; i++) {
    history.push(user(`prompt ${i}`));
    callModel(call(`c${i}`, pad), `call ${i}`);
    history.push(result(`c${i}`, pad));
    callModel(assistant(`done ${i}`), `answer ${i}`);
  }
  assert.ok(trims >= 10, `only ${trims} trimmed calls`);
  assert.ok(firstKept > 0);
});

test("the window is stable between trims and a vanished boundary resets it", () => {
  const state = stateFile(JSON.stringify({ supervisor_id: "host:default", pending_approvals: [{ id: "apr-1" }] }));
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1", LOTAN_SUPERVISOR_STATE_FILE: state });
  const history = conversation(6, 1600);
  const first = h.context(history)?.messages;
  assert.ok(first, "expected a trim");
  assert.match(JSON.stringify(first[0]), /apr-1/);

  // Growth that would make a from-scratch trim drop more turns, yet the remembered window still fits.
  const grown = [...history, ...conversation(1, 1200)];
  const remembered = [...first, ...grown.slice(history.length)];
  assert.ok(estimateContextTokens(remembered) <= 2000, `remembered window ${estimateContextTokens(remembered)} tokens`);
  assert.ok(estimateContextTokens(grown) > 2000);
  const second = h.context(grown)?.messages;
  assert.ok(second, "expected the remembered window");
  assert.deepEqual(second.slice(0, first.length), first);
  assert.equal(second.length, remembered.length);

  // A brand-new session no longer contains the boundary: nothing is dropped and no stale state is injected.
  assert.equal(h.context(conversation(1, 400)), undefined);
});
