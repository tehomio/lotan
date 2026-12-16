import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { registerSupervisorContext, STATE_SUMMARY_MAX_BYTES } from "../src/supervisor-context.ts";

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

test("at or below the high watermark the messages pass through unmodified", () => {
  const h = setup({ ...LIMITS, LOTAN_SUPERVISOR_RUNTIME: "1" });
  assert.equal(h.context(conversation(1, 400)), undefined);
  // Recorded usage is trusted over the byte estimate.
  const measured = [user("hi"), { ...assistant("ok"), usage: { input: 1500, output: 400, cacheRead: 0, cacheWrite: 0, totalTokens: 1900 } }];
  assert.equal(h.context(measured), undefined);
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
  assert.ok(Buffer.byteLength(JSON.stringify((trimmed[2]!.content as { text: string }[])[0]!.text)) <= STATE_SUMMARY_MAX_BYTES + 2);

  // The newest turn survives whole, older turns are dropped from the front, and no pair is split.
  assert.deepEqual(trimmed.slice(-4), messages.slice(-4));
  const rest = trimmed.slice(3);
  assert.equal(rest[0]!.role, "user");
  const calls = rest.filter((m) => m.role === "assistant" && (m.content as { type: string }[])[0]!.type === "toolCall").map((m) => (m.content as { id: string }[])[0]!.id);
  const results = rest.filter((m) => m.role === "toolResult").map((m) => m.toolCallId);
  assert.deepEqual(results, calls);

  const bytes = trimmed.reduce((n, m) => n + Buffer.byteLength(JSON.stringify(m.content)), 0);
  assert.ok(bytes / 4 <= 1000 + 1, `trimmed to ${bytes / 4} tokens`);

  // Already at target: the next call leaves the window alone.
  assert.equal(h.context(trimmed), undefined);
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
