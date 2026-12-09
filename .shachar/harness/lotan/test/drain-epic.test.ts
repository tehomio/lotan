// tevel.drain.epic from the scheduler resource: stamped on every span and agent metric point when present, absent otherwise.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import register from "../src/adapter.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import type { Providers, TestExporters } from "../src/otel.ts";
import * as A from "../src/attrs.ts";
import { createMemoryExporters, points } from "./memory.ts";
import type { MemoryExporters } from "./memory.ts";
import { NO_OTLP_FILE } from "./fixtures.ts";

// ---- fake harness (duplicated in the adapter-*.test.ts files: one file per test process) ----

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

class FakePi implements HarnessApi {
  readonly handlers = new Map<string, Handler[]>();
  on(event: string, handler: Handler): void {
    this.handlers.set(event, [...(this.handlers.get(event) ?? []), handler]);
  }
  async emit(event: string, payload: Record<string, unknown>): Promise<void> {
    for (const h of this.handlers.get(event) ?? []) await h({ type: event, ...payload }, {});
  }
}

/** The in-memory exporters reset themselves on shutdown; keep what they hold for assertions. */
function keep(mem: MemoryExporters): TestExporters {
  const e = mem.exporters;
  const noop = { shutdown: async () => {}, forceFlush: async () => {} };
  return {
    spanExporter: { export: (s, cb) => e.spanExporter.export(s, cb), ...noop },
    metricExporter: { export: (m, cb) => e.metricExporter.export(m, cb), ...noop },
    logExporter: { export: (l, cb) => e.logExporter.export(l, cb), ...noop },
  };
}

const TRACE = "4bf92f3577b34da6a3ce929d0e0e4736";
const WORKER = "00f067aa0ba902b7";
const T0 = 1_700_000_000_000;

/** Runs one scheduler-mode session (one chat, one tool call) under the given resource attributes. */
async function runSession(resourceAttrs: string, mem: MemoryExporters) {
  const dir = mkdtempSync(join(tmpdir(), "drain-epic-"));
  const journal = join(dir, "journal.jsonl");
  writeFileSync(journal, "");
  const env = {
    OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9",
    TRACEPARENT: `00-${TRACE}-${WORKER}-01`,
    TEVEL_SCHEDULER_RUN: "run-1",
    TEVEL_SCHEDULER_JOURNAL: journal,
    TEVEL_SCHEDULER_USAGE_FILE: join(dir, "usage.json"),
    TEVEL_SCHEDULER_STATE_DIR: join(dir, "state"),
    TEVEL_AGENT_PERSONA: "senior-engineer",
    OTEL_RESOURCE_ATTRIBUTES: resourceAttrs,
    PATH: "",
  };
  const pi = new FakePi();
  const clock = { t: T0 };
  let providers: Providers | undefined;
  await register(pi, {
    readOTLPFile: NO_OTLP_FILE,
    env,
    harnessVersion: "1.0.4",
    now: () => clock.t,
    tmpdir: dir,
    uid: process.getuid?.(),
    run: async () => ({ code: null, stdout: "" }),
    test: keep(mem),
    setInterval: () => 1,
    clearInterval: () => {},
    stderr: () => {},
    flushBudgetMs: 2000,
    onProviders: (p) => (providers = p),
  });
  await pi.emit("session_start", { reason: "startup" });
  await pi.emit("message_start", { message: { role: "assistant" } });
  clock.t += 1000;
  await pi.emit("message_end", {
    message: {
      role: "assistant",
      provider: "anthropic",
      model: "claude-x",
      usage: { input: 10, output: 5, cacheRead: 3, cacheWrite: 2 },
      stopReason: "stop",
      timestamp: clock.t - 1000,
    },
  });
  await pi.emit("tool_execution_start", { toolCallId: "t1", toolName: "bash", args: { command: "true" } });
  await pi.emit("tool_call", { toolCallId: "t1", toolName: "bash", input: { command: "true" } });
  clock.t += 500;
  await pi.emit("tool_execution_end", { toolCallId: "t1", toolName: "bash", result: { content: [{ type: "text", text: "ok" }] }, isError: false });
  // Collect cumulative metrics before shutdown resets the in-memory exporters.
  const rms = await mem.collectMetrics(providers!);
  await pi.emit("session_shutdown", { reason: "quit" });
  const pts = [A.M_TOKEN_USAGE, A.M_OPERATION_DURATION, A.M_TOOL_CALLS, A.M_TOOL_DURATION, A.M_INVOCATIONS].flatMap((n) => points(rms, n));
  return { spans: mem.spans(), points: pts };
}

test("drain-epic (a): tevel.drain.epic from the resource rides every span and agent metric point", async () => {
  const { spans, points: pts } = await runSession("tevel.bead.id=tevel-b1,tevel.run.id=run-1,tevel.drain.epic=tevel-e9", createMemoryExporters());
  assert.ok(spans.length >= 2);
  for (const s of spans) assert.equal(s.attributes[A.DRAIN_EPIC], "tevel-e9", s.name);
  assert.ok(pts.length >= 5);
  for (const p of pts) assert.equal(p.attributes[A.DRAIN_EPIC], "tevel-e9");
});

test("drain-epic (b): without the resource entry no span or metric point carries tevel.drain.epic", async () => {
  const { spans, points: pts } = await runSession("tevel.bead.id=tevel-b1,tevel.run.id=run-1", createMemoryExporters());
  assert.ok(spans.length >= 2);
  for (const s of spans) assert.equal(s.attributes[A.DRAIN_EPIC], undefined, s.name);
  assert.ok(pts.length >= 5);
  for (const p of pts) assert.equal(p.attributes[A.DRAIN_EPIC], undefined);
});

