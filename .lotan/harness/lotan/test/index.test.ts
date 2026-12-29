import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { BUNDLE_PATH } from "../build.mjs";
import entry, { HARNESS_MODULE, harnessVersion, load } from "../index.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { grpcCollector, TRACE_EXPORT } from "./grpc-collector.ts";

function fakeApi(): { api: HarnessApi; events: string[] } {
  const events: string[] = [];
  return { api: { on: (e: string) => events.push(e) }, events };
}

function captureStderr(): { lines: string[]; restore: () => void } {
  const lines: string[] = [];
  const orig = process.stderr.write.bind(process.stderr);
  process.stderr.write = ((chunk: string | Uint8Array) => {
    lines.push(String(chunk));
    return true;
  }) as typeof process.stderr.write;
  return { lines, restore: () => (process.stderr.write = orig) };
}

// Runs first in this file: `warned` is module state, so the once-per-process rule is observable.
test("an adapter that fails to load logs exactly one fixed stderr line across two loads and registers nothing", async () => {
  const { api, events } = fakeApi();
  const cap = captureStderr();
  let imports = 0;
  const failing = () => {
    imports++;
    return Promise.reject(new Error("Cannot find package '@opentelemetry/api'"));
  };
  try {
    await load(api, failing);
    await load(api, failing);
  } finally {
    cap.restore();
  }
  assert.equal(imports, 2, "fixture honesty: both loads attempted the import");
  assert.deepEqual(cap.lines, [
    "lotan-telemetry: the adapter failed to load; telemetry disabled\n",
  ]);
  assert.deepEqual(events, []);
});

test("a resolving import calls register with the fake api and the harness version", async () => {
  const { api } = fakeApi();
  const calls: { pi: HarnessApi; deps: unknown }[] = [];
  const mod = {
    default: async (pi: HarnessApi, deps?: unknown) => {
      calls.push({ pi, deps });
    },
  };
  await load(api, () => Promise.resolve(mod), () => Promise.resolve({ VERSION: "1.0.4" }));
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.pi, api);
  assert.deepEqual(calls[0]!.deps, { harnessVersion: "1.0.4" });
});

test("a register that throws never escapes load", async () => {
  const { api } = fakeApi();
  const mod = { default: async () => Promise.reject(new Error("boom")) };
  await load(api, () => Promise.resolve(mod), () => Promise.resolve({ VERSION: "1.0.4" }));
});

test("the harness version is undefined on any failure and outside the harness", async () => {
  assert.equal(await harnessVersion(() => Promise.resolve({ VERSION: "1.0.4" })), "1.0.4");
  assert.equal(await harnessVersion(() => Promise.reject(new Error("nope"))), undefined);
  assert.equal(await harnessVersion(() => Promise.resolve({ VERSION: 7 })), undefined);
  assert.equal(await harnessVersion(() => Promise.resolve({ VERSION: "" })), undefined);
  assert.equal(await harnessVersion(() => Promise.resolve({ VERSION: "x".repeat(129) })), undefined);
  assert.equal(await harnessVersion(() => Promise.resolve(null)), undefined);
});

test("the default importer imports the given specifier: deterministic success and failure", async () => {
  assert.equal(HARNESS_MODULE, "@earendil-works/pi-coding-agent");
  const ok = "data:text/javascript,export const VERSION = '9.8.7';";
  assert.equal(await harnessVersion(undefined, ok), "9.8.7");
  const wrongType = "data:text/javascript,export const VERSION = 42;";
  assert.equal(await harnessVersion(undefined, wrongType), undefined);
  assert.equal(await harnessVersion(undefined, "lotan-telemetry-no-such-package-xyz"), undefined);
  const throwing = "data:text/javascript,throw new Error('load failure');";
  assert.equal(await harnessVersion(undefined, throwing), undefined);
});

/**
 * Run `fn` with process.env holding exactly `set` for the OTEL/binding variables. XDG_CONFIG_HOME
 * points at an empty temporary directory unless `set` names one, so the real adapter never reads
 * the operator's own user OTLP config file.
 */
async function withEnv(set: Record<string, string>, fn: () => Promise<void>): Promise<void> {
  set = { XDG_CONFIG_HOME: mkdtempSync(join(tmpdir(), "index-xdg-")), ...set };
  const keys = Object.keys(process.env).filter(
    (k) =>
      k.startsWith("OTEL_") ||
      k.startsWith("LOTAN_") ||
      k === "PI_SUBAGENT_EXTENSION_BINDINGS" ||
      k === "XDG_CONFIG_HOME" ||
      k === "XDG_STATE_HOME" ||
      k === "TRACEPARENT",
  );
  const saved = Object.fromEntries([...keys, ...Object.keys(set)].map((k) => [k, process.env[k]]));
  for (const k of keys) delete process.env[k];
  Object.assign(process.env, set);
  try {
    await fn();
  } finally {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
  }
}

test("the default export registers usage status, the agy fallback latch, reviewer routing, skill discovery and supervisor context even without a telemetry endpoint", async () => {
  const { api, events } = fakeApi();
  await withEnv({ OTEL_SDK_DISABLED: "true" }, () => entry(api));
  assert.deepEqual(events, [
    "session_start", "session_switch", "model_select", "before_agent_start", "turn_start", "session_shutdown",
    "message_end", "session_start", "tool_call", "tool_result", "message_end", "session_shutdown", "resources_discover", "session_before_compact", "context",
  ]);
});

test("the default export loads the real adapter: an endpoint registers all eight handlers", async () => {
  const { api, events } = fakeApi();
  await withEnv({ OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9" }, () => entry(api));
  assert.deepEqual([...events].sort(), [
    "before_agent_start", "before_agent_start", "context", "message_end", "message_end", "message_end", "message_start", "model_select", "resources_discover",
    "session_before_compact", "session_shutdown", "session_shutdown", "session_shutdown", "session_start", "session_start", "session_start",
    "session_switch", "tool_call", "tool_call", "tool_execution_end", "tool_execution_start", "tool_result", "turn_start",
  ]);
});

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration is read once and never propagated (R13)
test("the default export reads the user OTLP config file: a file-only endpoint registers, process.env untouched", async () => {
  const xdg = mkdtempSync(join(tmpdir(), "index-xdg-"));
  mkdirSync(join(xdg, "lotan"), { mode: 0o700 });
  const file = join(xdg, "lotan", "otlp.env");
  writeFileSync(file, "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:9\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20tok\n");
  chmodSync(file, 0o600);
  const { api, events } = fakeApi();
  let before: Record<string, string | undefined> = {};
  let after: Record<string, string | undefined> = {};
  await withEnv({ XDG_CONFIG_HOME: xdg }, async () => {
    before = { ...process.env };
    await entry(api);
    after = { ...process.env };
  });
  assert.equal(events.length, 23);
  assert.deepEqual(after, before);
  assert.equal(after.OTEL_EXPORTER_OTLP_ENDPOINT, undefined);
  assert.equal(after.OTEL_EXPORTER_OTLP_HEADERS, undefined);
});

test("a load without a version passes no harnessVersion", async () => {
  const { api } = fakeApi();
  let seen: unknown = "unset";
  const mod = {
    default: async (_pi: HarnessApi, deps?: unknown) => {
      seen = deps;
    },
  };
  await load(api, () => Promise.resolve(mod), () => Promise.reject(new Error("absent")));
  assert.deepEqual(seen, {});
});

// ---- the generated single-file bundle (design D4) ----

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

/** A recording harness whose events run every registered handler in order. */
function recordingApi(): { api: HarnessApi; count: () => number; emit: (e: string, p?: Record<string, unknown>) => Promise<void> } {
  const handlers = new Map<string, Handler[]>();
  let n = 0;
  return {
    api: {
      on: (e: string, h: Handler) => {
        n++;
        handlers.set(e, [...(handlers.get(e) ?? []), h]);
      },
    },
    count: () => n,
    emit: async (e, p = {}) => {
      for (const h of handlers.get(e) ?? []) await h({ type: e, ...p }, {});
    },
  };
}

/** The generated bundle copied ALONE into an empty directory (no node_modules anywhere above), imported. */
async function bundleOnly(): Promise<(pi: HarnessApi) => Promise<void>> {
  const dir = mkdtempSync(join(tmpdir(), "bundle-only-"));
  const file = join(dir, "index.js");
  copyFileSync(BUNDLE_PATH, file);
  assert.deepEqual(readdirSync(dir), ["index.js"]);
  const mod = (await import(pathToFileURL(file).href)) as { default: (pi: HarnessApi) => Promise<void> };
  return mod.default;
}

async function chatSession(r: ReturnType<typeof recordingApi>): Promise<void> {
  await r.emit("session_start", { reason: "startup" });
  await r.emit("message_start", { message: { role: "assistant" } });
  await r.emit("message_end", {
    message: { role: "assistant", provider: "anthropic", model: "bundle-model", usage: { input: 1, output: 1 }, stopReason: "stop", timestamp: Date.now() },
  });
  await r.emit("session_shutdown", { reason: "quit" });
}

function userFile(content: string): string {
  const xdg = mkdtempSync(join(tmpdir(), "bundle-xdg-"));
  mkdirSync(join(xdg, "lotan"), { mode: 0o700 });
  writeFileSync(join(xdg, "lotan", "otlp.env"), content);
  chmodSync(join(xdg, "lotan", "otlp.env"), 0o600);
  return xdg;
}

const TP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness adapter installation (R3)
// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension exports over gRPC from its bundle
test("the generated bundle alone, given a user file selecting grpc, delivers a span to a loopback collector", async () => {
  const register = await bundleOnly();
  const rx = await grpcCollector();
  try {
    const xdg = userFile(
      `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:${rx.port}\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20bundle\n`,
    );
    const r = recordingApi();
    await withEnv({ XDG_CONFIG_HOME: xdg, TRACEPARENT: TP }, async () => {
      await register(r.api);
      await chatSession(r);
    });
    assert.equal(r.count(), 23); // eight telemetry + six usage-status + agy fallback + five reviewer-routing handlers + skill discovery + two supervisor-context
    assert.ok(await rx.waitFor(TRACE_EXPORT), `no span reached the collector: ${JSON.stringify(rx.calls.map((c) => c.path))}`);
    const call = rx.calls.find((c) => c.path === TRACE_EXPORT)!;
    assert.equal(call.metadata.authorization, "Bearer bundle");
    assert.ok(call.message.includes(Buffer.from("chat bundle-model")));
  } finally {
    await rx.close();
  }
});

test("the generated bundle alone, given the marker, registers, exports nothing and writes traces.jsonl", async () => {
  const register = await bundleOnly();
  const rx = await grpcCollector();
  try {
    const xdg = userFile("LOTAN_TELEMETRY_DISABLED=true\n");
    const state = mkdtempSync(join(tmpdir(), "bundle-state-"));
    const r = recordingApi();
    await withEnv(
      { XDG_CONFIG_HOME: xdg, XDG_STATE_HOME: state, TRACEPARENT: TP, OTEL_EXPORTER_OTLP_ENDPOINT: `http://127.0.0.1:${rx.port}`, OTEL_EXPORTER_OTLP_PROTOCOL: "grpc" },
      async () => {
        await register(r.api);
        await chatSession(r);
      },
    );
    assert.equal(r.count(), 23); // eight telemetry + six usage-status + agy fallback + five reviewer-routing handlers + skill discovery + two supervisor-context
    await new Promise((res) => setTimeout(res, 100));
    assert.deepEqual(rx.calls, [], "the marker exported");
    const dir = join(state, "lotan", "telemetry");
    assert.equal(statSync(dir).mode & 0o777, 0o700);
    const lines = readFileSync(join(dir, "traces.jsonl"), "utf8").trimEnd().split("\n");
    assert.ok(lines.length >= 1);
    for (const l of lines) assert.ok(Array.isArray((JSON.parse(l) as { resourceSpans?: unknown }).resourceSpans));
    assert.ok(lines.join("\n").includes("chat bundle-model"));
  } finally {
    await rx.close();
  }
});
