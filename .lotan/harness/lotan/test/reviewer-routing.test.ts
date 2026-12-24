import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { appendFileSync, chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import entry from "../index.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { detectPaneProvider, OVERLAY_AGENT_PREFIX, registerReviewerRouting, REVIEW_PERSONAS, RUNTIME_AGENT_REGISTER_EVENT } from "../src/reviewer-routing.ts";
import { SNAPSHOT_ABSENT } from "../src/read-snapshot.ts";
import { decodeSnapshot } from "../src/snapshot.ts";

const CANONICAL_FIXTURE = JSON.parse(
  readFileSync(new URL("../../../../internal/usage/testdata/snapshot-v1.json", import.meta.url), "utf8"),
) as Record<string, unknown>;

// A scheduler pane's checkout, rendered roots, journal or user-scope Pi/Gemini/Lotan dirs must not leak
// delegation assets, bindings or overlays into these workspaces.
for (const k of ["LOTAN_REPO", "LOTAN_ASSETS_ROOT", "LOTAN_RENDERED_ROOT", "LOTAN_STEALTH", "LOTAN_JOURNAL", "LOTAN_SPAWN", "PI_CODING_AGENT_DIR"]) delete process.env[k];
process.env.HOME = mkdtempSync(join(tmpdir(), "lotan-routing-default-home-"));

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
    registerReviewerRouting(pi.api, { env: {}, read: async () => snapshot, readFallback: async () => UNLATCHED, now: () => NOW });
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
    registerReviewerRouting(pi.api, { env: {}, read: async () => snapshot, readFallback: async () => UNLATCHED, now: () => NOW });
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

/** Writes `path` (and its parent dirs) with `content`. */
function put(path: string, content = ""): string {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, content);
  return path;
}

/** The launch.mjs path under an asset root (`<root>/.lotan/scripts/antigravity_delegate/launch.mjs`). */
const launchUnder = (root: string) => join(root, ".lotan", "scripts", "antigravity_delegate", "launch.mjs");

/**
 * The antigravity_delegate bridge as the asset suite ships it, with workspace agy agents for
 * `personas` listed in `.agents/agents.json`.
 */
function addDelegationAssets(ws: string, personas: readonly string[]): string {
  const launch = put(launchUnder(ws));
  put(join(ws, ".agents", "agents.json"), JSON.stringify({ entries: [{ path: ".agents/agy-agents" }] }));
  mkdirSync(join(ws, ".agents", "agy-agents"), { recursive: true });
  for (const persona of personas) put(join(ws, ".agents", "agy-agents", `agy-${persona}.md`));
  return launch;
}

const agyNames = (pi: ReturnType<typeof makePi>) => [...pi.registered.keys()].filter((n) => n.startsWith("lotan-agy-")).sort();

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

// @spec-ref: openspec/specs/lotan/harness/spec.md#Blocking single-call `lotan-agy-*` invocations use `tasks` array for `pi-subagents` 0.91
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

    // A blocking single call becomes a one-task `tasks` call pi-subagents awaits.
    assert.deepEqual(await routed(pi, { agent: "mid-engineer", task: "fix", async: false }, "anthropic"), {
      async: false,
      tasks: [{ agent: "lotan-agy-mid-engineer", task: envelope("fix") }],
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

/** A latched google-ai-ultra pane: journal file plus deps that route its builders to agy. */
function latchedGeminiPane(home: string, env: Record<string, string> = {}) {
  const journal = writeJournal([{ event: "run.spawned", data: { provider: "google-ai-ultra", agy_fallback: true, spawn: "s1" } }]);
  const deps = {
    env: { LOTAN_JOURNAL: journal, LOTAN_SPAWN: "s1", ...env },
    home: () => home,
    read: async () => makeSnapshot({ anthropic: 30, "google-ai-ultra": 10 }),
    readFallback: async () => UNLATCHED,
    now: () => NOW,
  };
  return { journal, deps, cleanup: () => rmSync(dirname(journal), { recursive: true, force: true }) };
}

// @spec-ref: openspec/specs/lotan/harness/spec.md#Fail-closed `agy` agent discovery across plugin, user, and workspace paths
// @spec-drift-reviewed: lotan-3yyzy.21
// @spec-ref: openspec/specs/lotan/harness/spec.md#Canonical and user-overlay persona delegation parity
test("a consumer worktree without .lotan delegates every canonical builder via user-scope launch.mjs and Gemini agents", async () => {
  const ws = makeWorkspace({ settings: false, personas: [] });
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const pane = latchedGeminiPane(home);
  try {
    const launch = put(launchUnder(home));
    const plugin = join(home, ".gemini", "config", "plugins", "lotan", "agents");
    for (const p of ["ux-designer", "architecture-documenter", "build-orchestrator", "lotan-research"]) put(join(plugin, `agy-${p}.md`));
    put(join(home, ".gemini", "config", "agents", "agy-video-producer.md"));

    const pi = makePi();
    registerReviewerRouting(pi.api, pane.deps);
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });

    assert.deepEqual(agyNames(pi), ["lotan-agy-architecture-documenter", "lotan-agy-ux-designer", "lotan-agy-video-producer"]);
    assert.equal((pi.registered.get("lotan-agy-ux-designer")!.definition.runner as { args: string[] }).args[0], launch);
    for (const p of ["ux-designer", "architecture-documenter", "video-producer"]) {
      assert.deepEqual(await routed(pi, { agent: p, task: "design" }, "anthropic"), { agent: `lotan-agy-${p}`, task: envelope("design") });
    }
  } finally {
    pane.cleanup();
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  }
});

// @spec-ref: openspec/specs/lotan/harness/spec.md#Fail-closed `agy` agent discovery across plugin, user, and workspace paths
test("agy agents register only when agy can load them from the workspace, failing closed to Pi/Claude", async () => {
  const ws = makeWorkspace({ settings: false, personas: [] });
  const outside = mkdtempSync(join(tmpdir(), "lotan-routing-outside-"));
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  try {
    put(launchUnder(ws));
    // Unlisted directory: agy never reads it.
    put(join(ws, ".agents", "unlisted", "agy-senior-engineer.md"));
    // A listed directory symlinked outside the workspace, and a listed in-workspace file symlinked outside.
    put(join(outside, "agy-agents", "agy-mid-engineer.md"));
    symlinkSync(join(outside, "agy-agents"), join(ws, ".lotan-agy-link"));
    mkdirSync(join(ws, ".agents", "agy-agents"), { recursive: true });
    symlinkSync(put(join(outside, "agy-sdet.md")), join(ws, ".agents", "agy-agents", "agy-sdet.md"));
    put(join(ws, ".agents", "agy-agents", "agy-junior-engineer.md"));
    put(
      join(ws, ".agents", "agents.json"),
      JSON.stringify({ entries: [{ path: ".lotan-agy-link" }, { path: ".agents/agy-agents" }, { path: outside }, { path: ".agents/missing" }] }),
    );

    const pane = latchedGeminiPane(home);
    try {
      const pi = makePi();
      registerReviewerRouting(pi.api, pane.deps);
      await pi.emit("session_start", {}, { cwd: ws });
      assert.deepEqual(agyNames(pi), ["lotan-agy-junior-engineer"]);
      for (const p of ["mid-engineer", "senior-engineer"]) {
        assert.deepEqual(await routed(pi, { agent: p, task: "fix" }, "anthropic"), { agent: p, task: "fix" });
      }
      assert.equal((await routed(pi, { agent: "junior-engineer", task: "fix" }, "anthropic")).agent, "lotan-agy-junior-engineer");

      // Without any launch.mjs nothing registers, even with loadable agy agents.
      rmSync(join(ws, ".lotan"), { recursive: true, force: true });
      const bare = makePi();
      registerReviewerRouting(bare.api, pane.deps);
      await bare.emit("session_start", {}, { cwd: ws });
      assert.deepEqual(agyNames(bare), []);
      assert.deepEqual(await routed(bare, { agent: "junior-engineer", task: "fix" }, "anthropic"), { agent: "junior-engineer", task: "fix" });
    } finally {
      pane.cleanup();
    }
  } finally {
    for (const d of [ws, outside, home]) rmSync(d, { recursive: true, force: true });
  }
});

// @spec-ref: openspec/specs/lotan/harness/spec.md#Canonical and user-overlay persona delegation parity
test("overlay persona registers once as lotan-ovl-<name>, disposes on repeat session_start and session_shutdown, and rewrites single/tasks/chain calls", async () => {
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const rendered = mkdtempSync(join(tmpdir(), "lotan-routing-rendered-"));
  const ws = makeWorkspace({ settings: false, personas: [] });
  try {
    put(
      join(rendered, ".agents", "agents", "infra-devops-engineer.md"),
      '---\nname: "infra-devops-engineer"\ndescription: "Infra engineer"\naliases: "infra"\nexcludeTools: "write"\n---\n\nOperate infra.\n',
    );
    put(
      join(rendered, ".agents", "agents", "security-reviewer.md"),
      '---\nname: "security-reviewer"\ndescription: "Security review"\n---\n\nReview security.\n',
    );
    put(
      join(rendered, ".pi", "settings.json"),
      JSON.stringify({
        subagents: {
          agentOverrides: {
            "infra-devops-engineer": { model: "anthropic/claude-opus-5-5", thinking: "high" },
          },
          reviewerBindings: {
            "security-reviewer": { anthropic: { model: MODELS.anthropic }, "openai-codex": { model: MODELS["openai-codex"] } },
          },
        },
      }),
    );
    // Committed project agent of the same name must never make a subagent call throw; user overlay wins.
    put(join(ws, ".agents", "agents", "infra-devops-engineer.md"), '---\nname: "infra-devops-engineer"\n---\n\nStale project copy.\n');

    const pi = makePi();
    const warnings: string[] = [];
    registerReviewerRouting(pi.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: rendered, owner_repo_key: "tehomio/tevel", repo_key: "abc" }),
      read: async () => makeSnapshot({ anthropic: 20, "openai-codex": 10 }),
      readFallback: async () => UNLATCHED,
      now: () => NOW,
      warn: (line) => warnings.push(line),
    });

    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });
    assert.deepEqual(warnings, []);
    const firstRec = pi.registered.get(`${OVERLAY_AGENT_PREFIX}infra-devops-engineer`);
    assert.ok(firstRec !== undefined);
    assert.equal(firstRec.disposed, 0);
    assert.deepEqual(firstRec.definition, {
      description: "Infra engineer",
      systemPrompt: "Operate infra.",
      excludeTools: ["write"],
      model: "anthropic/claude-opus-5-5",
      thinking: "high",
    });
    assert.equal("aliases" in firstRec.definition, false);
    assert.ok(pi.registered.has("shachar-review-openai-codex-security-reviewer"));

    // Single, tasks[], chain, and pinned-model calls rewrite overlay persona to lotan-ovl-<name>; review overlay uses review routing.
    assert.deepEqual(
      await routed(pi, { agent: "infra-devops-engineer", task: "deploy" }, "anthropic"),
      { agent: "lotan-ovl-infra-devops-engineer", task: "deploy" },
    );
    assert.deepEqual(
      await routed(
        pi,
        {
          tasks: [
            { agent: "infra-devops-engineer", task: "plan" },
            { agent: "security-reviewer", task: "audit" },
          ],
          chain: [{ agent: "infra-devops-engineer", task: "apply" }],
        },
        "anthropic",
      ),
      {
        tasks: [
          { agent: "lotan-ovl-infra-devops-engineer", task: "plan" },
          { agent: "shachar-review-openai-codex-security-reviewer", task: "audit" },
        ],
        chain: [{ agent: "lotan-ovl-infra-devops-engineer", task: "apply" }],
      },
    );

    // Repeat session_start disposes previous handles and re-registers once.
    await pi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s2" } });
    assert.equal(firstRec.disposed, 1);
    const secondRec = pi.registered.get(`${OVERLAY_AGENT_PREFIX}infra-devops-engineer`);
    assert.ok(secondRec !== undefined && secondRec !== firstRec);
    assert.equal(secondRec.disposed, 0);

    // session_shutdown disposes all handles and stops rewriting.
    await pi.emit("session_shutdown", {});
    assert.equal(secondRec.disposed, 1);
    assert.deepEqual(
      await routed(pi, { agent: "infra-devops-engineer", task: "deploy" }, "anthropic"),
      { agent: "infra-devops-engineer", task: "deploy" },
    );
  } finally {
    for (const d of [home, rendered, ws]) rmSync(d, { recursive: true, force: true });
  }
});

test("configured lotan-ovl-<name> in nested PI_CODING_AGENT_DIR/agents/x/ or agentScanDirs skips registration with one stderr line", async () => {
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const rendered = mkdtempSync(join(tmpdir(), "lotan-routing-rendered-"));
  const piDir = mkdtempSync(join(tmpdir(), "lotan-routing-pi-"));
  const extraScan = mkdtempSync(join(tmpdir(), "lotan-routing-scan-"));
  const ws = makeWorkspace({ settings: false, personas: [] });
  try {
    for (const name of ["nested-collision", "scan-collision", "clean-overlay", "rejected-overlay"]) {
      put(join(rendered, ".agents", "agents", `${name}.md`), `---\nname: "${name}"\n---\n\nBe ${name}.\n`);
    }
    put(join(piDir, "agents", "x", "nested.md"), '---\nname: "lotan-ovl-nested-collision"\n---\n\nAlready configured.\n');
    put(join(extraScan, "sub", "lotan-ovl-scan-collision.md"), "---\ndescription: x\n---\n\nAlready configured.\n");
    put(join(piDir, "settings.json"), JSON.stringify({ subagents: { agentScanDirs: [extraScan] } }));

    const warnings: string[] = [];
    const pi = makePi();
    const origEmit = pi.api.events!.emit.bind(pi.api.events);
    pi.api.events!.emit = (channel: string, data?: unknown) => {
      if (channel === RUNTIME_AGENT_REGISTER_EVENT && data && typeof data === "object" && (data as { name?: string }).name === "lotan-ovl-rejected-overlay") {
        (data as { result?: unknown }).result = { ok: false, error: "collision" };
        return;
      }
      origEmit(channel, data);
    };

    registerReviewerRouting(pi.api, {
      env: { PI_CODING_AGENT_DIR: piDir },
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: rendered, owner_repo_key: "tehomio/tevel" }),
      readFallback: async () => UNLATCHED,
      warn: (line) => warnings.push(line),
    });
    await pi.emit("session_start", {}, { cwd: ws });

    assert.equal(pi.registered.has("lotan-ovl-nested-collision"), false);
    assert.equal(pi.registered.has("lotan-ovl-scan-collision"), false);
    assert.equal(pi.registered.has("lotan-ovl-rejected-overlay"), false);
    assert.equal(pi.registered.has("lotan-ovl-clean-overlay"), true);
    assert.equal(warnings.length, 2);
    assert.ok(warnings.some((w) => w.includes("lotan-ovl-nested-collision")));
    assert.ok(warnings.some((w) => w.includes("lotan-ovl-scan-collision")));

    // Skipped / failed registrations are not rewritten; clean overlay is.
    assert.equal((await routed(pi, { agent: "nested-collision", task: "t" }, "anthropic")).agent, "nested-collision");
    assert.equal((await routed(pi, { agent: "rejected-overlay", task: "t" }, "anthropic")).agent, "rejected-overlay");
    assert.equal((await routed(pi, { agent: "clean-overlay", task: "t" }, "anthropic")).agent, "lotan-ovl-clean-overlay");
  } finally {
    for (const d of [home, rendered, piDir, extraScan, ws]) rmSync(d, { recursive: true, force: true });
  }
});

test("lotan-agy-<name> passes namespaced agyName to launch.mjs and registers only in the repo whose h8 matches", async () => {
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const renderedTevel = mkdtempSync(join(tmpdir(), "lotan-routing-tevel-"));
  const renderedZaphon = mkdtempSync(join(tmpdir(), "lotan-routing-zaphon-"));
  const ws = makeWorkspace({ settings: false, personas: [] });
  try {
    // launch.mjs in ~/.lotan/user-assets/.lotan/... is preferred over ~/.lotan/...
    const userAssetsLaunch = put(join(home, ".lotan", "user-assets", ".lotan", "scripts", "antigravity_delegate", "launch.mjs"));
    put(launchUnder(home));
    for (const r of [renderedTevel, renderedZaphon]) {
      put(join(r, ".agents", "agents", "infra-devops-engineer.md"), '---\nname: "infra-devops-engineer"\n---\n\nInfra.\n');
    }
    const tevelH8 = createHash("sha256").update("tehomio/tevel", "utf8").digest("hex").slice(0, 8);
    const agyName = `ovl-${tevelH8}-infra-devops-engineer`;
    put(join(home, ".gemini", "config", "plugins", "lotan", "agents", `agy-${agyName}.md`), "---\nname: agy\n---\n");

    const tevelPi = makePi();
    registerReviewerRouting(tevelPi.api, {
      env: { TRACEPARENT: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" },
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: renderedTevel, owner_repo_key: "tehomio/tevel", repo_key: "deadbeef" }),
      readFallback: async () => UNLATCHED,
    });
    await tevelPi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s-tevel" } });
    assert.deepEqual(agyNames(tevelPi), ["lotan-agy-infra-devops-engineer"]);
    assert.deepEqual(tevelPi.registered.get("lotan-agy-infra-devops-engineer")!.definition.runner, {
      type: "external-cli",
      command: process.execPath,
      args: [userAssetsLaunch, "infra-devops-engineer", "s-tevel", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", agyName],
      promptDelivery: "stdin",
    });

    const zaphonPi = makePi();
    registerReviewerRouting(zaphonPi.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: renderedZaphon, owner_repo_key: "tehomio/zaphon", repo_key: "cafebabe" }),
      readFallback: async () => UNLATCHED,
    });
    await zaphonPi.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s-zaphon" } });
    assert.deepEqual(agyNames(zaphonPi), []);
  } finally {
    for (const d of [home, renderedTevel, renderedZaphon, ws]) rmSync(d, { recursive: true, force: true });
  }
});

test("a core persona with an append/override overlay routes to its agy-ovl-<h8>-<name> agent; the source scope keeps the core agent", async () => {
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const rendered = mkdtempSync(join(tmpdir(), "lotan-routing-rendered-"));
  const ws = makeWorkspace({ settings: false, personas: [] });
  try {
    const launch = put(launchUnder(home));
    const h8 = createHash("sha256").update("tehomio/tevel", "utf8").digest("hex").slice(0, 8);
    const pluginAgents = join(home, ".gemini", "config", "plugins", "lotan", "agents");
    // The installer's slots: the core agy agents, plus the overlay-composed mid-engineer and
    // sdet (append/override overlays on core personas) and a core-only build-orchestrator one.
    for (const p of ["mid-engineer", "sdet", "junior-engineer"]) put(join(pluginAgents, `agy-${p}.md`));
    for (const p of ["mid-engineer", "sdet", "build-orchestrator"]) put(join(pluginAgents, `agy-ovl-${h8}-${p}.md`));
    const args = (pi: ReturnType<typeof makePi>, persona: string) =>
      (pi.registered.get(`lotan-agy-${persona}`)!.definition.runner as { args: string[] }).args;

    const consumer = makePi();
    registerReviewerRouting(consumer.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: rendered, owner_repo_key: "tehomio/tevel" }),
      readFallback: async () => UNLATCHED,
    });
    await consumer.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s1" } });
    assert.deepEqual(agyNames(consumer), ["lotan-agy-junior-engineer", "lotan-agy-mid-engineer", "lotan-agy-sdet"]);
    assert.deepEqual(args(consumer, "mid-engineer"), [launch, "mid-engineer", "s1", "", `ovl-${h8}-mid-engineer`]);
    assert.deepEqual(args(consumer, "sdet"), [launch, "sdet", "s1", "", `ovl-${h8}-sdet`]);
    assert.deepEqual(args(consumer, "junior-engineer"), [launch, "junior-engineer", "s1", ""]);

    // The source checkout registers no overlay: the core agent runs.
    const source = makePi();
    registerReviewerRouting(source.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => ({ scope: "source", rendered_root: rendered, owner_repo_key: "tehomio/tevel" }),
      readFallback: async () => UNLATCHED,
    });
    await source.emit("session_start", {}, { cwd: ws, sessionManager: { getSessionId: () => "s2" } });
    assert.deepEqual(args(source, "mid-engineer"), [launch, "mid-engineer", "s2", ""]);
  } finally {
    for (const d of [home, rendered, ws]) rmSync(d, { recursive: true, force: true });
  }
});

test("LOTAN_STEALTH has no effect, committed overlay.toml is ignored, and failed lookup registers no overlay persona", async () => {
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const rendered = mkdtempSync(join(tmpdir(), "lotan-routing-rendered-"));
  const ws = makeWorkspace({ settings: false, personas: [] });
  try {
    put(join(ws, ".agents", "overlay", "overlay.toml"), '[personas.evil]\nmode = "add"\nrole = "author"\n');
    put(join(rendered, ".agents", "agents", "infra-devops-engineer.md"), '---\nname: "infra-devops-engineer"\n---\n\nInfra.\n');
    put(join(home, ".lotan", "user-assets", "rendered", ".agents", "agents", "global-only.md"), '---\nname: "global-only"\n---\n\nGlobal.\n');
    // Supply launch.mjs and matching agy-plugin assets for both the rendered overlay persona and
    // the untrusted overlay.toml persona so a regression reading overlay.toml registers lotan-agy-evil.
    put(launchUnder(home));
    const h8 = createHash("sha256").update("tehomio/tevel", "utf8").digest("hex").slice(0, 8);
    const pluginAgents = join(home, ".gemini", "config", "plugins", "lotan", "agents");
    put(join(pluginAgents, `agy-ovl-${h8}-infra-devops-engineer.md`), "---\nname: agy\n---\n");
    put(join(pluginAgents, `agy-ovl-${h8}-evil.md`), "---\nname: agy\n---\n");
    put(join(pluginAgents, "agy-evil.md"), "---\nname: agy\n---\n");

    const withStealth = makePi();
    registerReviewerRouting(withStealth.api, {
      env: { LOTAN_STEALTH: "1" },
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: rendered, owner_repo_key: "tehomio/tevel" }),
      readFallback: async () => UNLATCHED,
    });
    await withStealth.emit("session_start", {}, { cwd: ws });
    assert.equal(withStealth.registered.has("lotan-ovl-infra-devops-engineer"), true);
    assert.equal(withStealth.registered.has("lotan-agy-infra-devops-engineer"), true);
    assert.equal(withStealth.registered.has("lotan-agy-evil"), false);

    const withoutStealth = makePi();
    registerReviewerRouting(withoutStealth.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => ({ scope: "consumer", rendered_root: rendered, owner_repo_key: "tehomio/tevel" }),
      readFallback: async () => UNLATCHED,
    });
    await withoutStealth.emit("session_start", {}, { cwd: ws });
    assert.deepEqual([...withStealth.registered.keys()].sort(), [...withoutStealth.registered.keys()].sort());

    // Failed lookup degrades to user rendered root and registers no overlay persona.
    const failed = makePi();
    registerReviewerRouting(failed.api, {
      env: {},
      home: () => home,
      lookupPaths: async () => undefined,
      readFallback: async () => UNLATCHED,
    });
    await failed.emit("session_start", {}, { cwd: ws });
    assert.equal(failed.registered.has("lotan-ovl-global-only"), false);
    assert.equal(failed.registered.has("lotan-agy-evil"), false);
  } finally {
    for (const d of [home, rendered, ws]) rmSync(d, { recursive: true, force: true });
  }
});

test("reviewer bindings and persona agents resolve from rendered root, workspace (non-consumer), then user-scope Pi", async () => {
  const bindings = (model: string) => JSON.stringify({ subagents: { reviewerBindings: { sdet: { "openai-codex": { model } } } } });
  const agent = "---\ndescription: \"sdet\"\n---\n\nBe an sdet.\n";
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-home-"));
  const rendered = mkdtempSync(join(tmpdir(), "lotan-routing-rendered-"));
  const piDir = mkdtempSync(join(tmpdir(), "lotan-routing-pi-"));
  const bare = makeWorkspace({ settings: false, personas: [] });
  const repo = makeWorkspace({ settings: false, personas: ["sdet"] });
  try {
    put(join(rendered, ".pi", "settings.json"), bindings("openai-codex/rendered"));
    put(join(rendered, ".agents", "agents", "sdet.md"), agent);
    for (const dir of [piDir, join(home, ".pi", "agent")]) {
      put(join(dir, "settings.json"), bindings(`openai-codex/user:${dir}`));
      put(join(dir, "agents", "lotan", "sdet.md"), agent);
    }
    put(join(repo, ".pi", "settings.json"), bindings("openai-codex/workspace"));

    const modelFor = async (cwd: string, env: Record<string, string>) => {
      const pi = makePi();
      registerReviewerRouting(pi.api, { env, home: () => home, lookupPaths: async () => undefined, readFallback: async () => UNLATCHED });
      await pi.emit("session_start", {}, { cwd });
      return pi.registered.get("shachar-review-openai-codex-sdet")?.definition.model;
    };
    assert.equal(await modelFor(repo, { LOTAN_RENDERED_ROOT: rendered, PI_CODING_AGENT_DIR: piDir }), "openai-codex/rendered");
    assert.equal(await modelFor(repo, { PI_CODING_AGENT_DIR: piDir }), "openai-codex/workspace");
    assert.equal(await modelFor(bare, { LOTAN_RENDERED_ROOT: rendered, PI_CODING_AGENT_DIR: piDir }), "openai-codex/rendered");
    assert.equal(await modelFor(bare, { PI_CODING_AGENT_DIR: piDir }), `openai-codex/user:${piDir}`);
    // A relative PI_CODING_AGENT_DIR is ignored in favour of ~/.pi/agent.
    assert.equal(await modelFor(bare, { PI_CODING_AGENT_DIR: "relative" }), `openai-codex/user:${join(home, ".pi", "agent")}`);
  } finally {
    for (const d of [home, rendered, piDir, bare, repo]) rmSync(d, { recursive: true, force: true });
  }
});

/** Runs the shipped launch.mjs with fake `lotan` and `agy` executables on PATH. */
function runLaunch(resolveOutput: string, resolveStatus = 0, extraArgs: string[] = []) {
  const bin = mkdtempSync(join(tmpdir(), "lotan-launch-bin-"));
  try {
    put(join(bin, "lotan"), `#!/bin/sh\nprintf '%s\\n' "$@" > "${bin}/lotan.args"\nprintf '%s' '${resolveOutput}'\nexit ${resolveStatus}\n`);
    put(join(bin, "agy"), `#!/bin/sh\nprintf '%s\\n' "$@" > "${bin}/agy.args"\nprintf '%s' "$LOTAN_PI_AGY_PERSONA" > "${bin}/agy.persona"\necho '{"ok":true}'\n`);
    for (const f of ["lotan", "agy"]) chmodSync(join(bin, f), 0o755);
    const launch = new URL("../../../scripts/antigravity_delegate/launch.mjs", import.meta.url).pathname;
    const res = spawnSync(process.execPath, [launch, "ux-designer", "sess-1", "", ...extraArgs], {
      input: `Persona preamble\n\n<Task>\n${envelope("design the page")}\n`,
      encoding: "utf8",
      env: { ...process.env, PATH: `${bin}:${process.env.PATH ?? ""}` },
    });
    const read = (f: string) => {
      try {
        return readFileSync(join(bin, f), "utf8");
      } catch {
        return undefined;
      }
    };
    return { status: res.status, stdout: res.stdout, lotanArgs: read("lotan.args"), agyArgs: read("agy.args"), agyPersona: read("agy.persona") };
  } finally {
    rmSync(bin, { recursive: true, force: true });
  }
}

test("launch.mjs resolves the agy binding with lotan tiers resolve, validates optional 4th arg agyName, and refuses empty model or effort", () => {
  const resolved = JSON.stringify({ schema: "lotan.tiers.resolve/v1", persona: "ux-designer", target: "agy", model: "gemini-4-neon-medium", effort: "medium" });
  const ok = runLaunch(resolved);
  assert.equal(ok.status, 0);
  assert.equal(ok.stdout.trim(), '{"ok":true}');
  assert.equal(ok.lotanArgs, "tiers\nresolve\n--agy\nux-designer\n--json\n");
  assert.equal(
    ok.agyArgs,
    ["--agent", "agy-ux-designer", "--model", "gemini-4-neon-medium", "--effort", "medium", "-p", "design the page", "--output-format", "json", ""].join("\n"),
  );
  assert.equal(ok.agyPersona, "ux-designer");

  // Optional 4th arg agyName uses agy-<agyName> while tier resolution keeps the persona name.
  const ovl = runLaunch(resolved, 0, ["ovl-0123abcd-ux-designer"]);
  assert.equal(ovl.status, 0);
  assert.equal(ovl.lotanArgs, "tiers\nresolve\n--agy\nux-designer\n--json\n");
  assert.equal(
    ovl.agyArgs,
    ["--agent", "agy-ovl-0123abcd-ux-designer", "--model", "gemini-4-neon-medium", "--effort", "medium", "-p", "design the page", "--output-format", "json", ""].join("\n"),
  );
  assert.equal(ovl.agyPersona, "ux-designer");

  // Invalid 4th arg agyName is refused before invoking lotan or agy.
  for (const badAgyName of ["", "ux-designer", "ovl-short-ux", "ovl-0123ABCD-ux", "ovl-0123abcd-Bad"]) {
    const bad = runLaunch(resolved, 0, [badAgyName]);
    assert.notEqual(bad.status, 0, badAgyName);
    assert.equal(bad.agyArgs, undefined, badAgyName);
  }

  for (const [out, status] of [
    [JSON.stringify({ model: "gemini-4-neon-medium", effort: " " }), 0],
    [JSON.stringify({ model: "", effort: "medium" }), 0],
    ["not json", 0],
    [JSON.stringify({ model: "m", effort: "e" }), 1],
  ] as const) {
    const bad = runLaunch(out, status);
    assert.notEqual(bad.status, 0, out);
    assert.equal(bad.agyArgs, undefined, out);
  }
});

/**
 * The bug's layout: `lotan init` bound every reviewer on anthropic and google-ai-ultra. `unregistered`
 * reviewers keep their bindings but have no rendered agent file, so no runtime agent registers for them
 * and pi-subagents would otherwise resolve them through agentOverridesByProvider (google-ai-ultra).
 */
function makeTwoProviderWorkspace(unregistered: readonly string[] = []): string {
  const ws = makeWorkspace({ settings: false, personas: REVIEW_PERSONAS.filter((p) => !unregistered.includes(p)) });
  const bound = ["anthropic", "google-ai-ultra"];
  const reviewerBindings = Object.fromEntries(REVIEW_PERSONAS.map((p) => [p, Object.fromEntries(bound.map((pv) => [pv, { model: MODELS[pv], thinking: "high" }]))]));
  put(join(ws, ".pi", "settings.json"), JSON.stringify({ subagents: { reviewerBindings } }));
  return ws;
}

/** A real auto latch in `<home>/.lotan/agy-fallback.json` expiring at `expiresAtMs`. */
function writeLatch(home: string, expiresAtMs: number): void {
  const dir = join(home, ".lotan");
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  chmodSync(dir, 0o700);
  const latch = { version: 1, active: true, source: "auto", reason: "quota-exhausted", latchedAtMs: NOW - 1000, expiresAtMs, recent429Ms: [], note: "" };
  writeFileSync(join(dir, "agy-fallback.json"), JSON.stringify(latch), { mode: 0o600 });
}

/** Every agent name and model a routed call would launch. */
function launched(input: Record<string, unknown>): string[] {
  const items: Record<string, unknown>[] = [input];
  for (const t of (input.tasks as Record<string, unknown>[] | undefined) ?? []) items.push(t);
  for (const step of (input.chain as Record<string, unknown>[] | undefined) ?? []) {
    items.push(step);
    for (const t of (step.parallel as Record<string, unknown>[] | undefined) ?? []) items.push(t);
  }
  return items.flatMap((i) => [i.agent, i.model].filter((v): v is string => typeof v === "string"));
}

test("with the latch set no reviewer launch from an anthropic pane reaches google-ai-ultra, and the cross-family route returns when it expires", async () => {
  const ws = makeTwoProviderWorkspace(["qa-breaker"]);
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-latch-home-"));
  try {
    writeLatch(home, NOW + 60_000);
    let clock = NOW;
    const { readAgyFallback } = await import("../src/agy-fallback.ts");
    const pi = makePi();
    registerReviewerRouting(pi.api, {
      read: async () => makeSnapshot({ anthropic: 30, "google-ai-ultra": 10 }),
      readFallback: (at) => readAgyFallback(at, home),
      now: () => clock,
      home: () => home,
    });
    await pi.emit("session_start", {}, { cwd: ws });

    for (const persona of REVIEW_PERSONAS) {
      for (const input of [
        { agent: persona, task: "review" },
        { agent: `shachar-review-google-ai-ultra-${persona}`, task: "review" },
        { tasks: [{ agent: persona, task: "review" }] },
        { chain: [{ agent: persona, task: "a" }, { parallel: [{ agent: `shachar-review-google-ai-ultra-${persona}`, task: "b" }] }] },
        { agent: persona, task: "review", model: MODELS["google-ai-ultra"] },
        { agent: persona, task: "review", options: { model: MODELS["google-ai-ultra"] } },
        { tasks: [{ agent: persona, task: "review", model: MODELS["google-ai-ultra"] }] },
        { model: MODELS["google-ai-ultra"], tasks: [{ agent: persona, task: "review" }] },
      ]) {
        const out = launched(await routed(pi, structuredClone(input), "anthropic-account-3"));
        assert.ok(out.length > 0 && out.every((v) => !v.includes("google-ai-ultra")), `${persona}: ${JSON.stringify(out)}`);
      }
    }
    // A registered reviewer goes to its native Claude agent; an unregistered one is pinned to its Claude model.
    assert.deepEqual(await routed(pi, { agent: "sdet", task: "r" }, "anthropic"), { agent: "shachar-review-anthropic-sdet", task: "r" });
    assert.deepEqual(await routed(pi, { agent: "qa-breaker", task: "r" }, "anthropic"), { agent: "qa-breaker", task: "r", model: "anthropic/claude-opus-5-5:high" });
    // A google-ai-ultra pin on a reviewer becomes its Claude binding; a builder in the same call keeps the pin.
    assert.deepEqual(
      await routed(pi, { model: MODELS["google-ai-ultra"], tasks: [{ agent: "sdet", task: "r" }, { agent: "worker", task: "w" }] }, "anthropic"),
      { tasks: [{ agent: "shachar-review-anthropic-sdet", task: "r", model: "anthropic/claude-opus-5-5:high" }, { agent: "worker", task: "w", model: MODELS["google-ai-ultra"] }] },
    );

    // The latch expires: the very next launch is cross-family again, with no new render.
    clock = NOW + 120_000;
    assert.deepEqual(await routed(pi, { agent: "sdet", task: "r" }, "anthropic"), { agent: "shachar-review-google-ai-ultra-sdet", task: "r" });
    // Unlatched, a pinned call is the caller's choice again.
    assert.deepEqual(await routed(pi, { agent: "sdet", task: "r", model: MODELS["google-ai-ultra"] }, "anthropic"), { agent: "sdet", task: "r", model: MODELS["google-ai-ultra"] });
    assert.deepEqual(await routed(pi, { agent: "qa-breaker", task: "r" }, "anthropic"), { agent: "qa-breaker", task: "r" });
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  }
});

test("a google-ai-ultra 429 from a subagent launch is recorded and, once latched, the result tells the caller to retry on Claude", async () => {
  const ws = makeTwoProviderWorkspace();
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-429-home-"));
  try {
    const { readAgyFallback, recordAgyFallback429 } = await import("../src/agy-fallback.ts");
    const pi = makePi();
    const results: unknown[] = [];
    const handlers: ((ev: unknown, ctx: HarnessContext) => unknown)[] = [];
    const api: HarnessApi = {
      on: (event, handler) => {
        if (event === "tool_result") handlers.push(handler);
        pi.api.on(event, handler);
      },
      events: pi.api.events,
    };
    registerReviewerRouting(api, {
      read: async () => makeSnapshot({ anthropic: 30, "google-ai-ultra": 10 }),
      readFallback: (at) => readAgyFallback(at, home),
      record429: (at, quota) => recordAgyFallback429(at, quota, home),
      now: () => NOW,
      home: () => home,
    });
    await pi.emit("session_start", {}, { cwd: ws });
    const result = async (id: string, text: string, isError = true) => {
      for (const h of handlers) results.push(await h({ type: "tool_result", toolName: "subagent", toolCallId: id, input: {}, content: [{ type: "text", text }], isError }, {}));
      return results.at(-1) as { content?: { text: string }[] } | undefined;
    };

    // Before the latch: the review goes cross-family to google-ai-ultra; a plain failure and a
    // successful result that mentions a 429 pass through and latch nothing.
    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c1", input: { agent: "test-verifier", task: "v" } }, { model: { provider: "anthropic" } });
    assert.equal(await result("c1", "child failed: timeout"), undefined);
    assert.equal(await result("c0", "review: the google-ai-ultra 429 quota path looks right", false), undefined);
    assert.equal((await readAgyFallback(NOW, home)).active, false);

    await pi.emit("tool_call", { toolName: "subagent", toolCallId: "c2", input: { agent: "test-verifier", task: "v" } }, { model: { provider: "anthropic" } });
    const out = await result("c2", "Error: 429 RESOURCE_EXHAUSTED: monthly quota exhausted");
    const latch = await readAgyFallback(NOW, home);
    assert.deepEqual([latch.active, latch.state?.reason], [true, "quota-exhausted"]);
    assert.equal(out?.content?.length, 2);
    assert.match(out!.content![1]!.text, /retry the failed subagent launch now, unchanged, without asking anyone/i);

    // The retry routes to Claude.
    assert.equal((await routed(pi, { agent: "test-verifier", task: "v" }, "anthropic")).agent, "shachar-review-anthropic-test-verifier");
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  }
});

test("a google-ai-ultra session that gets a 429 under the latch moves to its Claude binding before Pi retries", async () => {
  const ws = makeTwoProviderWorkspace();
  const home = mkdtempSync(join(tmpdir(), "lotan-routing-switch-home-"));
  try {
    const { readAgyFallback, registerAgyFallback } = await import("../src/agy-fallback.ts");
    const switched: unknown[] = [];
    const thinking: unknown[] = [];
    const pi = makePi();
    const api: HarnessApi = {
      ...pi.api,
      setModel: async (m: unknown) => (switched.push(m), true),
      setThinkingLevel: (l: unknown) => thinking.push(l),
    };
    // Registered in the entry point's order: the latch writer sees message_end first.
    const hook = registerAgyFallback(api, { home, now: () => NOW });
    registerReviewerRouting(api, { readFallback: (at) => readAgyFallback(at, home), now: () => NOW, fallbackSettled: hook.settled, home: () => home });
    await pi.emit("session_start", {}, { cwd: ws });
    const ctx = { modelRegistry: { find: (provider: string, id: string) => ({ provider, id }) } } as HarnessContext;
    const end = { message: { role: "assistant", provider: "google-ai-ultra", model: "gemini-4-neon", stopReason: "error" } };

    // A first plain 429 does not latch, and a clean turn never switches.
    await pi.emit("message_end", { message: { ...end.message, errorMessage: "429 Too Many Requests" } }, ctx);
    await pi.emit("message_end", { message: { ...end.message, stopReason: "stop" } }, ctx);
    await hook.settled();
    assert.deepEqual(switched, []);
    assert.equal((await readAgyFallback(NOW, home)).active, false);

    // With no latch beforehand, one quota 429 latches and the same message_end moves the session to Claude.
    await pi.emit("message_end", { message: { ...end.message, errorMessage: "429 RESOURCE_EXHAUSTED: monthly quota exhausted" } }, ctx);
    assert.equal((await readAgyFallback(NOW, home)).active, true);
    assert.deepEqual(switched, [{ provider: "anthropic", id: "claude-opus-5-5" }]);
    assert.deepEqual(thinking, ["high"]);
  } finally {
    rmSync(ws, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  }
});
