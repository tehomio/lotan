import assert from "node:assert/strict";
import { appendFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import entry from "../index.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { detectPaneProvider, registerReviewerRouting, REVIEW_PERSONAS, RUNTIME_AGENT_REGISTER_EVENT } from "../src/reviewer-routing.ts";
import { SNAPSHOT_ABSENT } from "../src/read-snapshot.ts";
import { decodeSnapshot } from "../src/snapshot.ts";

const CANONICAL_FIXTURE = JSON.parse(
  readFileSync(new URL("../../../../internal/usage/testdata/snapshot-v1.json", import.meta.url), "utf8"),
) as Record<string, unknown>;

// A scheduler pane's checkout must not leak delegation assets into these workspaces.
delete process.env.LOTAN_REPO;

const NOW = 1760000600000;
const PROVIDERS = ["anthropic", "openai-codex", "google-ai-ultra"] as const;
const MODELS: Record<string, string> = {
  anthropic: "anthropic/claude-opus-5-5",
  "openai-codex": "openai-codex/gpt-6",
  "google-ai-ultra": "google-ai-ultra/gemini-4-neon",
};

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;
type Ctx = HarnessContext & { model?: { provider?: string } };

/** A workspace as `lotan activate` and the adapter renderer leave it for three bound providers. */
function makeWorkspace(opts: { settings?: boolean; personas?: readonly string[] } = {}): string {
  const dir = mkdtempSync(join(tmpdir(), "lotan-routing-ws-"));
  if (opts.settings !== false) {
    const reviewerBindings = Object.fromEntries(
      REVIEW_PERSONAS.map((persona) => [persona, Object.fromEntries(PROVIDERS.map((p) => [p, { model: MODELS[p], thinking: "high" }]))]),
    );
    mkdirSync(join(dir, ".pi"), { recursive: true });
    writeFileSync(join(dir, ".pi", "settings.json"), JSON.stringify({ defaultProvider: "anthropic", subagents: { reviewerBindings } }));
  }
  mkdirSync(join(dir, ".agents", "agents"), { recursive: true });
  for (const persona of opts.personas ?? REVIEW_PERSONAS) {
    writeFileSync(
      join(dir, ".agents", "agents", `${persona}.md`),
      `---\nname: "${persona}"\ndescription: "Review as ${persona}: \\"read-only\\""\nmodel: "anthropic/claude-opus-5-5"\nthinking: "medium"\nexcludeTools: "edit, write"\n---\n\nRead \`.lotan/personas/${persona}.md\` now.\n`,
    );
  }
  return dir;
}

/** Snapshot with each provider's used percentage, or halted when omitted. */
function makeSnapshot(used: Partial<Record<(typeof PROVIDERS)[number], number>>) {
  const doc = structuredClone(CANONICAL_FIXTURE);
  const rotations = doc.rotations as { provider: string; members: { status: string; fiveHour?: { usedPercent: number }; sevenDay?: { usedPercent: number } }[] }[];
  for (const rot of rotations) {
    const pct = used[rot.provider as (typeof PROVIDERS)[number]];
    for (const m of rot.members) {
      if (m.status !== "fresh") continue;
      m.fiveHour!.usedPercent = pct ?? 99;
      m.sevenDay!.usedPercent = pct === undefined ? 10 : Math.min(pct, 10);
    }
  }
  const gemini = used["google-ai-ultra"];
  const remaining = gemini === undefined ? 0.01 : 1 - gemini / 100;
  doc.antigravity = {
    sampledAtMs: NOW - 1000,
    buckets: {
      "gemini-5h": { remainingFraction: remaining, resetAtMs: NOW + 60000 },
      "gemini-weekly": { remainingFraction: remaining, resetAtMs: NOW + 60000 },
    },
  };
  return decodeSnapshot(Buffer.from(JSON.stringify(doc)), NOW);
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
    async emit(event: string, payload: Record<string, unknown>, ctx: Ctx = {}) {
      for (const h of handlers.get(event) ?? []) await h({ type: event, ...payload }, ctx);
    },
  };
}

async function routed(pi: ReturnType<typeof makePi>, input: Record<string, unknown>, provider?: string): Promise<Record<string, unknown>> {
  await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c", input }, provider === undefined ? {} : { model: { provider } });
  return input;
}

test("session_start registers a native review agent per bound provider and session_shutdown disposes them", async () => {
  const ws = makeWorkspace();
  try {
    const pi = makePi();
    registerReviewerRouting(pi.api, { read: async () => makeSnapshot({ "google-ai-ultra": 10 }), readFallback: async () => UNLATCHED, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });

    assert.deepEqual(
      [...pi.registered.keys()].sort(),
      REVIEW_PERSONAS.flatMap((persona) => PROVIDERS.map((p) => `shachar-review-${p}-${persona}`)).sort(),
    );
    assert.deepEqual(pi.registered.get("shachar-review-google-ai-ultra-sdet")!.definition, {
      description: 'Review as sdet: "read-only"',
      systemPrompt: "Read `.lotan/personas/sdet.md` now.",
      excludeTools: ["edit", "write"],
      model: "google-ai-ultra/gemini-4-neon",
      thinking: "high",
    });
    for (const [name, rec] of pi.registered) assert.equal(rec.definition.runner, undefined, name);

    await pi.emit("session_shutdown", {});
    for (const rec of pi.registered.values()) assert.equal(rec.disposed, 1);
    assert.deepEqual(await routed(pi, { agent: "sdet", task: "review" }, "anthropic"), { agent: "sdet", task: "review" });
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("missing reviewer bindings, persona files or pi-subagents listener leave calls untouched without reading usage", async () => {
  const cases = [
    { ws: makeWorkspace({ settings: false }), listener: true },
    { ws: makeWorkspace({ personas: [] }), listener: true },
    { ws: makeWorkspace(), listener: false },
  ];
  try {
    let reads = 0;
    for (const { ws, listener } of cases) {
      const pi = makePi(listener);
      registerReviewerRouting(pi.api, { read: async () => (reads++, makeSnapshot({ "google-ai-ultra": 10 })), readFallback: async () => UNLATCHED, now: () => NOW });
      await pi.emit("session_start", {}, { cwd: ws });
      assert.equal(pi.registered.size, 0);
      assert.deepEqual(await routed(pi, { agent: "sdet", task: "review" }, "anthropic"), { agent: "sdet", task: "review" });
    }
    assert.equal(reads, 0);
  } finally {
    for (const { ws } of cases) rmSync(ws, { recursive: true, force: true });
  }
});

test("review calls route to the available non-self provider with the lowest used percentage", async () => {
  const ws = makeWorkspace();
  try {
    let snapshot: ReturnType<typeof makeSnapshot> | typeof SNAPSHOT_ABSENT = makeSnapshot({ anthropic: 20, "openai-codex": 65, "google-ai-ultra": 30 });
    const pi = makePi();
    registerReviewerRouting(pi.api, { read: async () => snapshot, readFallback: async () => UNLATCHED, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });

    // An anthropic account-slot pane never picks anthropic, however healthy; gemini beats codex.
    const single = await routed(pi, { agent: "review-senior-engineer", task: "review" }, "anthropic-account-3");
    assert.equal(single.agent, "shachar-review-google-ai-ultra-review-senior-engineer");

    // Parallel tasks and chain steps route per review item; authors and pinned models stay put.
    const fanout = await routed(
      pi,
      {
        tasks: [
          { agent: "senior-engineer", task: "fix" },
          { agent: "sdet", task: "review {previous}" },
          { agent: "test-verifier", task: "verify", model: "anthropic/claude-x" },
        ],
        chain: [{ agent: "plan-architect", task: "ground" }, { parallel: [{ agent: "test-verifier", task: "verify" }] }],
      },
      "openai-codex",
    );
    assert.deepEqual(fanout, {
      tasks: [
        { agent: "senior-engineer", task: "fix" },
        { agent: "shachar-review-anthropic-sdet", task: "review {previous}" },
        { agent: "test-verifier", task: "verify", model: "anthropic/claude-x" },
      ],
      chain: [
        { agent: "shachar-review-anthropic-plan-architect", task: "ground" },
        { parallel: [{ agent: "shachar-review-anthropic-test-verifier", task: "verify" }] },
      ],
    });

    // Equal headroom breaks toward bindings order (anthropic before google-ai-ultra).
    snapshot = makeSnapshot({ anthropic: 40, "openai-codex": 40, "google-ai-ultra": 40 });
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "openai-codex")).agent, "shachar-review-anthropic-sdet");
    // Unspecified anthropic is halted (99% used) and skipped; google-ai-ultra beats openai-codex on headroom.
    snapshot = makeSnapshot({ "openai-codex": 80, "google-ai-ultra": 50 });
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "openai-codex")).agent, "shachar-review-google-ai-ultra-sdet");
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("review calls fall back to the pane's own provider when every other provider is halted or usage is unknown", async () => {
  const ws = makeWorkspace();
  try {
    let snapshot: ReturnType<typeof makeSnapshot> | typeof SNAPSHOT_ABSENT | null = makeSnapshot({ "google-ai-ultra": 90 });
    const pi = makePi();
    registerReviewerRouting(pi.api, { read: async () => snapshot, readFallback: async () => UNLATCHED, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });

    assert.equal(
      (await routed(pi, { agent: "review-senior-engineer", task: "r" }, "google-ai-ultra")).agent,
      "shachar-review-google-ai-ultra-review-senior-engineer",
    );
    for (const unknown of [SNAPSHOT_ABSENT, null] as const) {
      snapshot = unknown;
      assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "anthropic")).agent, "shachar-review-anthropic-sdet");
    }
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("control actions, workflow scripts and pinned-model calls are never rewritten", async () => {
  const ws = makeWorkspace();
  try {
    const pi = makePi();
    registerReviewerRouting(pi.api, { read: async () => makeSnapshot({ "google-ai-ultra": 10 }), readFallback: async () => UNLATCHED, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });
    for (const input of [
      { action: "status", agent: "sdet", task: "r" },
      { workflowScript: "x", agent: "sdet", task: "r" },
      { workflow: "build", agent: "sdet", task: "r" },
      { agent: "sdet", task: "r", options: { model: "openai-codex/gpt-6" } },
    ]) {
      const before = structuredClone(input);
      assert.deepEqual(await routed(pi, input, "anthropic"), before);
    }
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
    [[spawned("google-ai-ultra"), filler], "google-ai-ultra"],
    [[spawned("google-ai-ultra"), filler, revived("openai-codex"), filler], "openai-codex"],
    [[spawned()], "anthropic"],
    [[filler, "not json"], "anthropic"],
    // Spawn event read back across 1 MiB chunk boundaries and an over-long line.
    [[spawned("google-ai-ultra"), ...Array(6000).fill(filler), { event: "worker.phase", data: { detail: "y".repeat(70000) } }, ...Array(6000).fill(filler)], "google-ai-ultra"],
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
  const path = writeJournal([spawned("anthropic", "s1"), revived("google-ai-ultra", "s2"), spawned("anthropic", "s3")]);
  try {
    assert.equal(detectPaneProvider(path, "s2"), "google-ai-ultra");
    assert.equal(detectPaneProvider(path, "s1"), "anthropic");
    assert.equal(detectPaneProvider(path, "s4"), undefined);
  } finally {
    rmSync(join(path, ".."), { recursive: true, force: true });
  }
  assert.equal(detectPaneProvider(undefined, "s1"), undefined);
});

test("without a live session model the journal's spawn provider is the pane, re-checked until the spawn is journaled", async () => {
  const ws = makeWorkspace();
  const journal = writeJournal([spawned("openai-codex", "earlier")]);
  try {
    const pi = makePi();
    registerReviewerRouting(pi.api, {
      env: { LOTAN_JOURNAL: journal, LOTAN_SPAWN: "current" },
      read: async () => makeSnapshot({ anthropic: 10, "openai-codex": 10 }),
      readFallback: async () => UNLATCHED,
      now: () => NOW,
    });
    await pi.emit("session_start", {}, { cwd: ws });
    // Unjournaled spawn reads as anthropic, so the review leaves anthropic.
    assert.equal((await routed(pi, { agent: "sdet", task: "r" })).agent, "shachar-review-openai-codex-sdet");
    appendFileSync(journal, JSON.stringify(spawned("openai-codex", "current")) + "\n");
    assert.equal((await routed(pi, { agent: "sdet", task: "r" })).agent, "shachar-review-anthropic-sdet");
    // A live session model wins over the journal.
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "anthropic")).agent, "shachar-review-openai-codex-sdet");
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(join(journal, ".."), { recursive: true, force: true });
  }
});

test("entry wires reviewer routing with telemetry off", async () => {
  const ws = makeWorkspace();
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const xdgConfig = mkdtempSync(join(tmpdir(), "lotan-routing-xdg-"));
  const saved = { HOME: process.env.HOME, XDG_CONFIG_HOME: process.env.XDG_CONFIG_HOME, LOTAN_JOURNAL: process.env.LOTAN_JOURNAL };
  try {
    mkdirSync(join(home, ".lotan"), { mode: 0o700 });
    process.env.HOME = home;
    process.env.XDG_CONFIG_HOME = xdgConfig;
    delete process.env.LOTAN_JOURNAL;
    const pi = makePi();
    await entry(pi.api);
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "off-sess" } });
    assert.equal(pi.registered.size, REVIEW_PERSONAS.length * PROVIDERS.length);
    // No usage.json: same-family fallback for the live pane provider.
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "openai-codex")).agent, "shachar-review-openai-codex-sdet");
    await pi.emit("session_shutdown", {});
  } finally {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
    rmSync(xdgConfig, { recursive: true, force: true });
  }
});

/** The antigravity_delegate bridge as the asset suite ships it, with agy agents for `personas`. */
function addDelegationAssets(ws: string, personas: readonly string[]): string {
  const launch = join(ws, ".lotan", "scripts", "antigravity_delegate", "launch.mjs");
  mkdirSync(join(launch, ".."), { recursive: true });
  writeFileSync(launch, "");
  mkdirSync(join(ws, ".lotan", "agy-agents"), { recursive: true });
  for (const persona of personas) writeFileSync(join(ws, ".lotan", "agy-agents", `agy-${persona}.md`), "");
  return launch;
}

const AGY_PERSONAS = ["mid-engineer", "review-senior-engineer", "sdet", "test-verifier", "plan-architect"] as const;
const envelope = (task: string) => `LOTAN_AGY_TASK_V2:${Buffer.from(task, "utf8").toString("base64url")}`;
const LATCHED = { active: true, state: null };
const UNLATCHED = { active: false, state: null };

test("session_start registers a lotan-agy external-cli agent for each delegable persona with a rendered agy agent", async () => {
  const ws = makeWorkspace();
  try {
    const launch = addDelegationAssets(ws, ["mid-engineer", "sdet", "build-orchestrator", "custom-persona"]);
    const pi = makePi();
    registerReviewerRouting(pi.api, { env: { TRACEPARENT: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" }, readFallback: async () => UNLATCHED });
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });
    const agy = [...pi.registered.keys()].filter((n) => n.startsWith("lotan-agy-")).sort();
    assert.deepEqual(agy, ["lotan-agy-mid-engineer", "lotan-agy-sdet"]);
    assert.deepEqual(pi.registered.get("lotan-agy-sdet")!.definition.runner, {
      type: "external-cli",
      command: process.execPath,
      args: [launch, "sdet", "s1", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"],
      promptDelivery: "stdin",
    });
    // Without an active fallback nothing routes to agy.
    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix" }, "anthropic"), { agent: "mid-engineer", task: "fix" });
    await pi.emit("session_shutdown", {});
    for (const rec of pi.registered.values()) assert.equal(rec.disposed, 1);
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});

test("a latched google-ai-ultra pane delegates builders to agy and keeps reviews on native Claude", async () => {
  const ws = makeWorkspace();
  const journal = writeJournal([{ event: "run.spawned", data: { provider: "google-ai-ultra", agy_fallback: true, spawn: "s1" } }]);
  try {
    addDelegationAssets(ws, AGY_PERSONAS);
    let snapshot = makeSnapshot({ anthropic: 30, "openai-codex": 90, "google-ai-ultra": 10 });
    const pi = makePi();
    registerReviewerRouting(pi.api, {
      env: { LOTAN_JOURNAL: journal, LOTAN_SPAWN: "s1" },
      read: async () => snapshot,
      readFallback: async () => UNLATCHED,
      now: () => NOW,
    });
    await pi.emit("session_start", {}, { cwd: ws });

    // The pane runs Claude live; the journal's logical provider decides.
    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix ✓" }, "anthropic"), { agent: "lotan-agy-mid-engineer", task: envelope("fix ✓") });
    assert.equal((await routed(pi, { agent: "review-senior-engineer", task: "r" }, "anthropic")).agent, "shachar-review-anthropic-review-senior-engineer");

    // A blocking single call becomes a one-task parallel workflow pi-subagents awaits.
    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix", async: false }, "anthropic"), {
      async: false,
      workflow: "parallel",
      args: { tasks: [{ agent: "lotan-agy-mid-engineer", task: envelope("fix") }] },
    });

    // Non-delegable targets and external-cli-incompatible calls stay on Pi/Claude.
    for (const input of [
      { agent: "build-orchestrator", task: "run" },
      { agent: "senior-engineer", task: "fix" },
      { agent: "mid-engineer", task: "fix", thinking: "high" },
      { agent: "mid-engineer", task: "  " },
      { tasks: [{ agent: "mid-engineer", task: "fix {previous}" }] },
      { tasks: [{ agent: "mid-engineer", task: "x".repeat(16 * 1024) }] },
    ]) {
      const before = structuredClone(input);
      assert.deepEqual(await routed(pi, input, "anthropic"), before);
    }

    // With agy's Gemini quota gone the builder stays on Pi/Claude.
    snapshot = makeSnapshot({ anthropic: 30 });
    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix" }, "anthropic"), { agent: "mid-engineer", task: "fix" });
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(join(journal, ".."), { recursive: true, force: true });
  }
});

test("an anthropic pane under an active latch keeps builders on Claude and reviews on agy, falling back to Claude reviewers", async () => {
  const ws = makeWorkspace();
  try {
    addDelegationAssets(ws, AGY_PERSONAS);
    let snapshot = makeSnapshot({ anthropic: 30, "google-ai-ultra": 10 });
    let view: { active: boolean; state: null } = LATCHED;
    const pi = makePi();
    registerReviewerRouting(pi.api, { env: {}, read: async () => snapshot, readFallback: async () => view, now: () => NOW });
    await pi.emit("session_start", {}, { cwd: ws });

    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix" }, "anthropic"), { agent: "mid-engineer", task: "fix" });
    assert.deepEqual(
      await routed(pi, { tasks: [{ agent: "sdet", task: "review" }, { agent: "mid-engineer", task: "fix" }] }, "anthropic"),
      { tasks: [{ agent: "lotan-agy-sdet", task: envelope("review") }, { agent: "mid-engineer", task: "fix" }] },
    );

    // agy over budget or the call pinning an override: same-family Claude (openai-codex is halted), never native Gemini.
    assert.equal((await routed(pi, { agent: "sdet", task: "r", fast: true }, "anthropic")).agent, "shachar-review-anthropic-sdet");
    assert.equal(
      (await routed(pi, { tasks: [{ agent: "sdet", task: "x".repeat(16 * 1024) }] }, "anthropic") as { tasks: { agent: string }[] }).tasks[0]!.agent,
      "shachar-review-anthropic-sdet",
    );
    snapshot = makeSnapshot({ anthropic: 30, "google-ai-ultra": 96 });
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "anthropic")).agent, "shachar-review-anthropic-sdet");

    // Latch cleared: native cross-family routing resumes.
    view = UNLATCHED;
    snapshot = makeSnapshot({ anthropic: 30, "google-ai-ultra": 10 });
    assert.equal((await routed(pi, { agent: "sdet", task: "r" }, "anthropic")).agent, "shachar-review-google-ai-ultra-sdet");
  } finally {
    rmSync(ws, { recursive: true, force: true });
  }
});
