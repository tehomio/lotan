import assert from "node:assert/strict";
import { appendFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import entry from "../index.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import * as A from "../src/attrs.ts";
import {
  AUTHOR_PERSONAS,
  DELEGABLE_PERSONAS,
  detectPaneProvider,
  registerReviewerRouting,
  REVIEW_PERSONAS,
  RUNTIME_AGENT_REGISTER_EVENT,
} from "../src/reviewer-routing.ts";
import { SNAPSHOT_ABSENT } from "../src/read-snapshot.ts";
import { decodeSnapshot } from "../src/snapshot.ts";

const CANONICAL_FIXTURE = JSON.parse(
  readFileSync(new URL("../../../../internal/usage/testdata/snapshot-v1.json", import.meta.url), "utf8"),
) as Record<string, unknown>;

const NOW = 1760000600000;
const TP_DIRECT = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
const TP_BOUND = "00-4bf92f3577b34da6a3ce929d0e0e4736-1111111111111111-01";

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

function makeWorkspace(missing?: "launch" | "agent"): string {
  const dir = mkdtempSync(join(tmpdir(), "lotan-routing-ws-"));
  if (missing !== "launch") {
    mkdirSync(join(dir, ".shachar", "scripts", "antigravity_delegate"), { recursive: true });
    writeFileSync(join(dir, ".shachar", "scripts", "antigravity_delegate", "launch.mjs"), "// launch stub\n");
  }
  mkdirSync(join(dir, ".shachar", "agy-agents"), { recursive: true });
  for (const persona of DELEGABLE_PERSONAS) {
    if (missing === "agent" && persona === "mid-engineer") continue;
    writeFileSync(join(dir, ".shachar", "agy-agents", `agy-${persona}.md`), `---\nname: agy-${persona}\n---\n`);
  }
  return dir;
}

function makeSnapshot(remaining: number, now = NOW, anthropicFiveHourUsed?: number) {
  const doc = structuredClone(CANONICAL_FIXTURE);
  if (anthropicFiveHourUsed !== undefined) {
    const members = (doc.rotations as { members: { fiveHour?: { usedPercent: number } }[] }[])[0]!.members;
    members[0]!.fiveHour!.usedPercent = anthropicFiveHourUsed;
  }
  doc.antigravity = {
    sampledAtMs: now - 1000,
    buckets: {
      "gemini-5h": { remainingFraction: remaining, resetAtMs: now + 60000 },
      "gemini-weekly": { remainingFraction: remaining, resetAtMs: now + 60000 },
    },
  };
  return decodeSnapshot(Buffer.from(JSON.stringify(doc)), now);
}

function makePi(withListener = true) {
  const handlers = new Map<string, Handler[]>();
  const registered = new Map<string, { name: string; definition: Record<string, unknown>; disposed: number }>();
  const api: HarnessApi = {
    on(event: string, handler: Handler) {
      handlers.set(event, [...(handlers.get(event) ?? []), handler]);
    },
    events: {
      emit(channel: string, data?: unknown) {
        if (!withListener || channel !== RUNTIME_AGENT_REGISTER_EVENT || !data || typeof data !== "object") return;
        const req = data as { name: string; definition: Record<string, unknown>; result?: unknown };
        const rec = { name: req.name, definition: req.definition, disposed: 0 };
        registered.set(req.name, rec);
        req.result = { ok: true, registration: { dispose: () => { rec.disposed++; } } };
      },
    },
  };
  return {
    api,
    registered,
    async emit(event: string, payload: Record<string, unknown>, ctx: HarnessContext = {}) {
      for (const h of handlers.get(event) ?? []) await h({ type: event, ...payload }, ctx);
    },
  };
}

async function withIsolatedEnv(set: Record<string, string | undefined>, fn: () => Promise<void>): Promise<void> {
  const keys = new Set([
    ...Object.keys(process.env).filter(
      (k) => k.startsWith("OTEL_") || k.startsWith("TEVEL_") || k === "PI_SUBAGENT_EXTENSION_BINDINGS" || k === "XDG_CONFIG_HOME" || k === "XDG_STATE_HOME" || k === "TRACEPARENT" || k === "HOME",
    ),
    ...Object.keys(set),
  ]);
  const saved = Object.fromEntries([...keys].map((k) => [k, process.env[k]]));
  for (const k of keys) {
    if (set[k] === undefined) delete process.env[k];
    else process.env[k] = set[k];
  }
  try {
    await fn();
  } finally {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  }
}

test("session_start registers all fourteen shachar-agy external-cli personas with TRACEPARENT propagation and session_shutdown disposes them", async () => {
  const ws = makeWorkspace();
  try {
    const pi = makePi(true);
    const binding = JSON.stringify({ [A.BINDING_NAMESPACE]: { depth: 1, traceparent: TP_BOUND } });
    registerReviewerRouting(pi.api, {
      env: { TRACEPARENT: TP_DIRECT, PI_SUBAGENT_EXTENSION_BINDINGS: binding },
      read: async () => makeSnapshot(0.5),
      now: () => NOW,
    });
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "parent-sess-1" } });

    assert.deepEqual([...pi.registered.keys()], DELEGABLE_PERSONAS.map((p) => `shachar-agy-${p}`));
    assert.equal(pi.registered.size, 14);
    const sdet = pi.registered.get("shachar-agy-sdet")!;
    assert.equal(sdet.definition.defaultAsync, true);
    assert.deepEqual(sdet.definition.runner, {
      type: "external-cli",
      command: process.execPath,
      args: [join(ws, ".shachar", "scripts", "antigravity_delegate", "launch.mjs"), "sdet", "parent-sess-1", TP_BOUND],
      promptDelivery: "stdin",
    });

    await pi.emit("session_shutdown", {});
    for (const rec of pi.registered.values()) assert.equal(rec.disposed, 1);

    // After shutdown, review calls are no longer rewritten.
    const input: Record<string, unknown> = { agent: "sdet", task: "review" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "t1", input });
    assert.deepEqual(input, { agent: "sdet", task: "review" });
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("missing delegation assets or absent pi.events listener fails silently with no snapshot read", async () => {
  const dirs = [makeWorkspace("launch"), makeWorkspace("agent")];
  try {
    let reads = 0;
    for (const [cwd, withListener] of [[dirs[0]!, true], [dirs[1]!, true], [makeWorkspace(), false]] as const) {
      const pi = makePi(withListener);
      registerReviewerRouting(pi.api, {
        read: async () => {
          reads++;
          return makeSnapshot(0.9);
        },
        now: () => NOW,
      });
      await pi.emit("session_start", {}, { cwd, sessionManager: { getSessionId: () => "s1" } });
      assert.equal(pi.registered.size, 0);
      const input: Record<string, unknown> = { agent: "sdet", task: "review" };
      await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c1", input });
      assert.deepEqual(input, { agent: "sdet", task: "review" });
      if (!withListener) rmSync(cwd, { recursive: true, force: true });
    }
    assert.equal(reads, 0);
  } finally {
    for (const d of dirs) rmSync(d, { recursive: true, force: true });
  }
});

test("eligible review calls rewrite with SHACHAR_AGY_TASK_V2 round-trip and dynamically fallback and recover across quota shifts", async () => {
  const ws = makeWorkspace();
  try {
    let currentSnapshot: ReturnType<typeof makeSnapshot> | typeof SNAPSHOT_ABSENT = makeSnapshot(0.8);
    let reads = 0;
    const pi = makePi(true);
    registerReviewerRouting(pi.api, {
      env: { TRACEPARENT: TP_DIRECT },
      read: async () => {
        reads++;
        return currentSnapshot;
      },
      now: () => NOW,
    });
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });

    // Non-review author persona never reads quota or rewrites.
    const authorInput: Record<string, unknown> = { agent: "senior-engineer", task: "implement feature" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "a1", input: authorInput });
    assert.deepEqual(authorInput, { agent: "senior-engineer", task: "implement feature" });
    assert.equal(reads, 0);

    // Single review call preserves literal "{task}" inside brief text and encodes UTF-8 cleanly.
    const brief = "Line 1: review {task}\n\nLine 2: שלום $(not-shell)";
    const singleInput: Record<string, unknown> = { agent: "review-senior-engineer", task: brief };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "r1", input: singleInput });
    assert.equal(singleInput.agent, "shachar-agy-review-senior-engineer");
    const encoded = String(singleInput.task);
    assert.ok(encoded.startsWith("SHACHAR_AGY_TASK_V2:"));
    assert.equal(Buffer.from(encoded.slice("SHACHAR_AGY_TASK_V2:".length), "base64url").toString("utf8"), brief);

    // Halted at <= 5% or absent falls back to same-family Pi.
    currentSnapshot = makeSnapshot(0.05);
    const haltedInput: Record<string, unknown> = { agent: "plan-architect", task: "check plan" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "r2", input: haltedInput });
    assert.deepEqual(haltedInput, { agent: "plan-architect", task: "check plan" });

    currentSnapshot = SNAPSHOT_ABSENT;
    const absentInput: Record<string, unknown> = { agent: "test-verifier", task: "verify tests" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "r3", input: absentInput });
    assert.deepEqual(absentInput, { agent: "test-verifier", task: "verify tests" });

    // Recovery in the same session re-enables Antigravity routing.
    currentSnapshot = makeSnapshot(0.25);
    const recoveredInput: Record<string, unknown> = { agent: "test-verifier", task: "verify tests" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "r4", input: recoveredInput });
    assert.equal(recoveredInput.agent, "shachar-agy-test-verifier");
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

function writeJournal(lines: unknown[]): string {
  const dir = mkdtempSync(join(tmpdir(), "lotan-routing-journal-"));
  const path = join(dir, "journal.jsonl");
  writeFileSync(path, lines.map((l) => (typeof l === "string" ? l : JSON.stringify(l))).join("\n") + "\n");
  return path;
}

const spawned = (provider?: string, spawn?: string) => ({
  event: "run.spawned",
  actor: "scheduler",
  data: { ...(provider === undefined ? {} : { provider }), ...(spawn === undefined ? {} : { spawn }) },
});
const revived = (provider: string, spawn?: string) => ({ event: "run.revived", actor: "scheduler", data: { provider, ...(spawn === undefined ? {} : { spawn }) } });

test("pane provider comes from the latest run.spawned or run.revived journal event and defaults to anthropic", () => {
  const filler = { event: "worker.phase", data: { phase: "implement", detail: "x".repeat(200) } };
  const cases: [unknown[], string][] = [
    [[spawned("antigravity-gemini"), filler], "antigravity-gemini"],
    [[spawned("antigravity-gemini"), filler, revived("anthropic"), filler], "anthropic"],
    [[spawned("anthropic"), revived("antigravity-gemini")], "antigravity-gemini"],
    [[spawned()], "anthropic"],
    [[filler, "not json"], "anthropic"],
    // Spawn event read back across 1 MiB chunk boundaries and an over-long line.
    [[spawned("antigravity-gemini"), ...Array(6000).fill(filler), { event: "worker.phase", data: { detail: "y".repeat(70000) } }, ...Array(6000).fill(filler)], "antigravity-gemini"],
  ];
  for (const [lines, want] of cases) {
    const path = writeJournal(lines);
    try {
      assert.equal(detectPaneProvider(path), want);
    } finally {
      rmSync(join(path, ".."), { recursive: true, force: true });
    }
  }
  assert.equal(detectPaneProvider(undefined), "anthropic");
  assert.equal(detectPaneProvider(join(tmpdir(), "lotan-no-such-journal", "journal.jsonl")), "anthropic");

  // A spawn token matches only its own event; an unjournaled spawn is undefined, not anthropic.
  const path = writeJournal([spawned("anthropic", "s1"), revived("antigravity-gemini", "s2"), spawned("anthropic", "s3")]);
  try {
    assert.equal(detectPaneProvider(path, "s2"), "antigravity-gemini");
    assert.equal(detectPaneProvider(path, "s1"), "anthropic");
    assert.equal(detectPaneProvider(path, "s4"), undefined);
  } finally {
    rmSync(join(path, ".."), { recursive: true, force: true });
  }
  assert.equal(detectPaneProvider(undefined, "s1"), undefined);
});

test("a pane whose spawn event is journaled after session_start resolves its provider by spawn token on the next tool_call", async () => {
  const ws = makeWorkspace();
  const journal = writeJournal([spawned("anthropic", "earlier")]);
  try {
    const pi = makePi(true);
    registerReviewerRouting(pi.api, {
      env: { TEVEL_SCHEDULER_JOURNAL: journal, TEVEL_SCHEDULER_SPAWN: "current" },
      read: async () => makeSnapshot(0.8),
      now: () => NOW,
    });
    await pi.emit("session_start", {}, { cwd: ws });
    assert.equal(pi.registered.size, 14);
    appendFileSync(journal, JSON.stringify(spawned("antigravity-gemini", "current")) + "\n");
    const input: Record<string, unknown> = { tasks: [{ agent: "senior-engineer", task: "build" }] };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "s1", input });
    assert.deepEqual((input.tasks as { agent: string }[]).map((t) => t.agent), ["shachar-agy-senior-engineer"]);
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(join(journal, ".."), { recursive: true, force: true });
  }
});

test("antigravity-gemini pane routes builders to Gemini, keeps reviewers on Pi Opus, and falls back to Gemini reviewers when Anthropic is exhausted", async () => {
  const ws = makeWorkspace();
  const journal = writeJournal([spawned("anthropic"), revived("antigravity-gemini")]);
  try {
    let snapshot = makeSnapshot(0.8);
    const pi = makePi(true);
    registerReviewerRouting(pi.api, { env: { TEVEL_SCHEDULER_JOURNAL: journal }, read: async () => snapshot, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });
    assert.equal(pi.registered.size, 14);

    const panel = (): Record<string, unknown> => ({
      tasks: [
        ...AUTHOR_PERSONAS.map((agent) => ({ agent, task: `build as ${agent}` })),
        ...REVIEW_PERSONAS.map((agent) => ({ agent, task: `review as ${agent}` })),
      ],
    });
    const agents = (input: Record<string, unknown>) => (input.tasks as { agent: string }[]).map((t) => t.agent);

    // Both families available: builders go to Gemini, reviewers stay native Pi Opus.
    const both = panel();
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "g1", input: both });
    assert.deepEqual(agents(both), [...AUTHOR_PERSONAS.map((p) => `shachar-agy-${p}`), ...REVIEW_PERSONAS]);
    const first = (both.tasks as { task: string }[])[0]!.task;
    assert.equal(Buffer.from(first.slice("SHACHAR_AGY_TASK_V2:".length), "base64url").toString("utf8"), "build as architect");
    const review: Record<string, unknown> = { agent: "review-senior-engineer", task: "review", async: false };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "g2", input: review });
    assert.deepEqual(review, { agent: "review-senior-engineer", task: "review", async: false });

    // Anthropic exhausted: reviewers fall back to same-family Gemini.
    snapshot = makeSnapshot(0.8, NOW, 95);
    const exhausted = panel();
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "g3", input: exhausted });
    assert.deepEqual(agents(exhausted), [...AUTHOR_PERSONAS, ...REVIEW_PERSONAS].map((p) => `shachar-agy-${p}`));

    // Gemini quota gone: everything stays on native Pi.
    snapshot = makeSnapshot(0.05, NOW, 95);
    const low = panel();
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "g4", input: low });
    assert.deepEqual(low, panel());
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(join(journal, ".."), { recursive: true, force: true });
  }
});

test("anthropic pane journal keeps builders on Pi Claude and routes reviewers to Gemini even when Anthropic is exhausted", async () => {
  const ws = makeWorkspace();
  const journal = writeJournal([spawned("antigravity-gemini"), revived("anthropic")]);
  try {
    const pi = makePi(true);
    registerReviewerRouting(pi.api, { env: { TEVEL_SCHEDULER_JOURNAL: journal }, read: async () => makeSnapshot(0.8, NOW, 99), now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });
    const input: Record<string, unknown> = { tasks: [{ agent: "mid-engineer", task: "build" }, { agent: "sdet", task: "review" }] };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "a1", input });
    assert.deepEqual((input.tasks as { agent: string }[]).map((t) => t.agent), ["mid-engineer", "shachar-agy-sdet"]);
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(join(journal, ".."), { recursive: true, force: true });
  }
});

test("tasks[] and chain[] selectively rewrite concrete non-placeholder review items while preserving templated and non-review items", async () => {
  const ws = makeWorkspace();
  try {
    const pi = makePi(true);
    registerReviewerRouting(pi.api, { read: async () => makeSnapshot(0.9), now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });

    const tasksInput: Record<string, unknown> = {
      task: "parent goal",
      tasks: [
        { agent: "sdet", task: "audit concrete diff" },
        { agent: "test-verifier", task: "check {task}" },
        { agent: "plan-architect", task: "concrete with model", model: "anthropic/claude-opus-5-5" },
        { agent: "senior-engineer", task: "author step" },
      ],
    };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "t1", input: tasksInput });
    const tasks = tasksInput.tasks as Record<string, unknown>[];
    assert.equal(tasks[0]!.agent, "shachar-agy-sdet");
    assert.ok(String(tasks[0]!.task).startsWith("SHACHAR_AGY_TASK_V2:"));
    assert.deepEqual(tasks[1], { agent: "test-verifier", task: "check {task}" });
    assert.deepEqual(tasks[2], { agent: "plan-architect", task: "concrete with model", model: "anthropic/claude-opus-5-5" });
    assert.deepEqual(tasks[3], { agent: "senior-engineer", task: "author step" });

    const chainInput: Record<string, unknown> = {
      chain: [
        { agent: "plan-architect", task: "step 1 concrete", as: "plan" },
        { agent: "review-senior-engineer", task: "review {outputs.plan}" },
        { agent: "sdet" },
        { parallel: [{ agent: "test-verifier", task: "parallel concrete" }, { agent: "sdet", task: "use {previous}" }] },
      ],
    };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c1", input: chainInput });
    const chain = chainInput.chain as Record<string, unknown>[];
    assert.equal(chain[0]!.agent, "shachar-agy-plan-architect");
    assert.ok(String(chain[0]!.task).startsWith("SHACHAR_AGY_TASK_V2:"));
    assert.deepEqual(chain[1], { agent: "review-senior-engineer", task: "review {outputs.plan}" });
    assert.deepEqual(chain[2], { agent: "sdet" });
    const par = chain[3]!.parallel as Record<string, unknown>[];
    assert.equal(par[0]!.agent, "shachar-agy-test-verifier");
    assert.ok(String(par[0]!.task).startsWith("SHACHAR_AGY_TASK_V2:"));
    assert.deepEqual(par[1], { agent: "sdet", task: "use {previous}" });
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("blocking workflow:parallel panels and single calls route to agy children the parent awaits", async () => {
  const ws = makeWorkspace();
  try {
    let remaining = 0.9;
    const pi = makePi(true);
    registerReviewerRouting(pi.api, { read: async () => makeSnapshot(remaining), now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });
    const decode = (v: unknown) => Buffer.from(String(v).slice("SHACHAR_AGY_TASK_V2:".length), "base64url").toString("utf8");

    // Parallel panel: review items rewrite in place, others stay; async:false and options survive.
    const panel: Record<string, unknown> = {
      workflow: "parallel",
      args: {
        tasks: [
          { agent: "test-verifier", task: "verify diff", label: "tv" },
          { agent: "review-senior-engineer", task: "review diff" },
          { agent: "sdet", task: "pinned", model: "anthropic/claude-opus-5-5" },
          { agent: "senior-engineer", task: "author" },
        ],
      },
      async: false,
      options: { timeoutMs: 3600000 },
    };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "p1", input: panel });
    const tasks = (panel.args as { tasks: Record<string, unknown>[] }).tasks;
    assert.equal(tasks[0]!.agent, "shachar-agy-test-verifier");
    assert.equal(decode(tasks[0]!.task), "verify diff");
    assert.equal(tasks[0]!.label, "tv");
    assert.equal(tasks[1]!.agent, "shachar-agy-review-senior-engineer");
    assert.deepEqual(tasks[2], { agent: "sdet", task: "pinned", model: "anthropic/claude-opus-5-5" });
    assert.deepEqual(tasks[3], { agent: "senior-engineer", task: "author" });
    assert.equal(panel.async, false);
    assert.deepEqual(panel.options, { timeoutMs: 3600000 });

    // Blocking single call (refused by pi-subagents for external-cli) becomes a blocking one-task workflow.
    const single: Record<string, unknown> = { agent: "plan-architect", task: "check plan", async: false, cwd: "/w" };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "s1", input: single });
    assert.equal(Object.hasOwn(single, "agent") || Object.hasOwn(single, "task"), false);
    assert.equal(single.workflow, "parallel");
    assert.equal(single.async, false);
    assert.equal(single.cwd, "/w");
    const [child] = (single.args as { tasks: Record<string, unknown>[] }).tasks;
    assert.equal(child!.agent, "shachar-agy-plan-architect");
    assert.equal(decode(child!.task), "check plan");

    // Encoded tasks that would overflow pi-subagents' 16 KiB workflow input stay untouched.
    const big: Record<string, unknown> = { workflow: "parallel", args: { tasks: [{ agent: "sdet", task: "x".repeat(13000) }] }, async: false };
    const bigBefore = structuredClone(big);
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "b1", input: big });
    assert.deepEqual(big, bigBefore);
    const bigSingle: Record<string, unknown> = { agent: "sdet", task: "y".repeat(13000), async: false };
    const bigSingleBefore = structuredClone(bigSingle);
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "b2", input: bigSingle });
    assert.deepEqual(bigSingle, bigSingleBefore);

    // Low quota leaves both shapes on same-family Pi.
    remaining = 0.04;
    const lowPanel: Record<string, unknown> = { workflow: "parallel", args: { tasks: [{ agent: "sdet", task: "x" }] }, async: false };
    const lowSingle: Record<string, unknown> = { agent: "sdet", task: "x", async: false };
    const lowBefore = [structuredClone(lowPanel), structuredClone(lowSingle)];
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "l1", input: lowPanel });
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "l2", input: lowSingle });
    assert.deepEqual([lowPanel, lowSingle], lowBefore);
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("ineligible controls and incompatible external-cli overrides stay on same-family Pi", async () => {
  const ws = makeWorkspace();
  try {
    const pi = makePi(true);
    registerReviewerRouting(pi.api, { read: async () => makeSnapshot(0.9), now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });

    const blockedCases: Record<string, unknown>[] = [
      { action: "status", agent: "sdet", task: "x" },
      { workflow: true, agent: "sdet", task: "x" },
      { workflow: "review", args: { task: "x" }, async: false },
      { workflow: "parallel", workflowScript: "return 1;", args: { tasks: [{ agent: "sdet", task: "x" }] } },
      { workflow: "parallel", args: { tasks: [{ agent: "sdet", task: "x" }] }, async: false, model: "anthropic/claude-sonnet-5-5" },
      { workflow: "parallel", args: { tasks: [{ agent: "sdet", task: "x" }] }, async: false, foregroundOnly: true },
      { workflow: "parallel", args: { tasks: [{ agent: "sdet", task: "x" }] }, options: { thinking: "high" } },
      { agent: "sdet", task: "x", foregroundOnly: true },
      { agent: "sdet", task: "x", clarify: true },
      { agent: "sdet", task: "x", model: "anthropic/claude-sonnet-5-5" },
      { agent: "sdet", task: "x", options: { fast: true } },
      { agent: "sdet", task: "x", options: { thinking: "high" } },
      { agent: "sdet", task: "x", options: { outputSchema: { type: "object" } } },
      { agent: "sdet", task: "x", options: { acceptance: "auto" } },
      { agent: "sdet", task: "x", options: { agentContract: { version: 1 } } },
      { agent: "sdet", task: "x", options: { toolBudget: { hard: 5 } } },
      { agent: "sdet", task: "x", options: { context: "fork" } },
      { agent: "sdet", task: "x", options: { skill: ["beads"] } },
    ];
    for (const input of blockedCases) {
      const before = structuredClone(input);
      await pi.emit("tool_call", { toolName: "subagent", toolCallId: "b", input });
      assert.deepEqual(input, before, `should stay untouched: ${JSON.stringify(before)}`);
    }

    const allowed: Record<string, unknown> = {
      agent: "sdet",
      task: "review",
      async: true,
      options: { context: "fresh", fast: false, outputSchema: false, skill: false },
    };
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "ok", input: allowed });
    assert.equal(allowed.agent, "shachar-agy-sdet");
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("entry wires reviewer routing before SubagentBridge with telemetry off and telemetry on", async () => {
  const ws = makeWorkspace();
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const xdgConfig = mkdtempSync(join(tmpdir(), "lotan-routing-xdg-"));
  const xdgState = mkdtempSync(join(tmpdir(), "lotan-routing-state-"));
  try {
    mkdirSync(join(home, ".shachar"), { mode: 0o700 });
    const now = Date.now();
    const delta = now - NOW;
    const doc = structuredClone(CANONICAL_FIXTURE);
    doc.publishedAtMs = (doc.publishedAtMs as number) + delta;
    (doc.rotations as { members: { sampledAtMs: number | null; fiveHour?: { resetsAtMs: number }; sevenDay?: { resetsAtMs: number } }[] }[]).forEach(
      (rot) => rot.members.forEach((m) => {
        if (m.sampledAtMs !== null) m.sampledAtMs += delta;
        if (m.fiveHour) m.fiveHour.resetsAtMs += delta;
        if (m.sevenDay) m.sevenDay.resetsAtMs += delta;
      }),
    );
    doc.antigravity = {
      sampledAtMs: now - 1000,
      buckets: {
        "gemini-5h": { remainingFraction: 0.75, resetAtMs: now + 3600000 },
        "gemini-weekly": { remainingFraction: 0.85, resetAtMs: now + 86400000 },
      },
    };
    writeFileSync(join(home, ".shachar", "usage.json"), JSON.stringify(doc), { mode: 0o600 });

    // Telemetry off: reviewer routing still rewrites eligible calls.
    await withIsolatedEnv({ HOME: home, XDG_CONFIG_HOME: xdgConfig }, async () => {
      const pi = makePi(true);
      await entry(pi.api);
      await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "off-sess" } });
      const input: Record<string, unknown> = { agent: "sdet", task: "review telemetry off" };
      await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c1", input });
      assert.equal(input.agent, "shachar-agy-sdet");
      assert.ok(String(input.task).startsWith("SHACHAR_AGY_TASK_V2:"));
      await pi.emit("session_shutdown", {});
    });

    // Telemetry on (local-log marker): routing mutates input before SubagentBridge strips forged bindings and omits extensionBindings.
    mkdirSync(join(xdgConfig, "shachar"), { mode: 0o700 });
    writeFileSync(join(xdgConfig, "shachar", "otlp.env"), "SHACHAR_TELEMETRY_DISABLED=true\n", { mode: 0o600 });
    await withIsolatedEnv({ HOME: home, XDG_CONFIG_HOME: xdgConfig, XDG_STATE_HOME: xdgState, TRACEPARENT: TP_DIRECT }, async () => {
      const pi = makePi(true);
      await entry(pi.api);
      await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "on-sess" } });
      const input: Record<string, unknown> = {
        agent: "sdet",
        task: "review telemetry on",
        extensionBindings: { [A.BINDING_NAMESPACE]: { usage_sink: "/tmp/forged" } },
      };
      await pi.emit("tool_execution_start", { toolCallId: "c2", toolName: "subagent", args: input });
      await pi.emit("tool_call", { toolCallId: "c2", toolName: "subagent", input });
      assert.equal(input.agent, "shachar-agy-sdet");
      assert.ok(String(input.task).startsWith("SHACHAR_AGY_TASK_V2:"));
      assert.equal(Object.hasOwn(input, "extensionBindings"), false);
      await pi.emit("tool_execution_end", {
        toolCallId: "c2",
        toolName: "subagent",
        result: { details: { asyncId: "async-2", results: [] } },
        isError: false,
      });
      await pi.emit("session_shutdown", {});
      const metrics = readFileSync(join(xdgState, "shachar", "telemetry", "metrics.jsonl"), "utf8");
      assert.ok(metrics.includes("shachar-agy-sdet"), "SubagentBridge recorded external target metric");
    });
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
    rmSync(xdgConfig, { recursive: true, force: true });
    rmSync(xdgState, { recursive: true, force: true });
  }
});
