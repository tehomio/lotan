// The disabled marker end to end through register() (contracts user-file-format, local-log and
// resource-attributes): the marker beats every OTEL_* variable, the adapter registers, opens no
// socket and writes every signal to the local log with today's scrubbing and redaction, the
// configured attributes merge identically on all three signals, cap 0 and OTEL_SDK_DISABLED write
// nothing, and an unsafe state directory is never written (one stderr line without content).
import { test } from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import register from "../src/adapter.ts";
import type { AdapterDeps, HarnessApi, HarnessContext } from "../src/adapter.ts";
import * as A from "../src/attrs.ts";
import { onceReporter } from "../src/locallog.ts";

type Handler = (ev: unknown, ctx: HarnessContext) => unknown;

// ---- fake harness (duplicated in the adapter-*.test.ts files: one file per test process) ----
class FakePi implements HarnessApi {
  readonly handlers = new Map<string, Handler[]>();
  calls = 0;
  on(event: string, handler: Handler): void {
    this.calls++;
    this.handlers.set(event, [...(this.handlers.get(event) ?? []), handler]);
  }
  async emit(event: string, payload: Record<string, unknown>, ctx: HarnessContext = {}): Promise<void> {
    for (const h of this.handlers.get(event) ?? []) await h({ type: event, ...payload }, ctx);
  }
}

const SECRET = "SENTINEL-l0cal-7c19e2";
const TRACE = "4bf92f3577b34da6a3ce929d0e0e4736";

/** A TCP listener counting every connection: the env endpoint the marker must never contact. */
async function connectionCounter(): Promise<{ url: string; connections: () => number; close: () => Promise<void> }> {
  let n = 0;
  const server = createServer((s) => {
    n++;
    s.destroy();
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const port = (server.address() as AddressInfo).port;
  return { url: `http://127.0.0.1:${port}`, connections: () => n, close: () => new Promise<void>((r) => server.close(() => r())) };
}

interface Fixture {
  env: Record<string, string>;
  state: string;
  dir: string;
  journal: string;
}

/** A user file holding content, a fresh state home, and a scheduler-mode environment. */
function fixture(content: string, extra: Record<string, string> = {}): Fixture {
  const root = mkdtempSync(join(tmpdir(), "adapter-locallog-"));
  mkdirSync(join(root, "config", "lotan"), { recursive: true, mode: 0o700 });
  const file = join(root, "config", "lotan", "otlp.env");
  writeFileSync(file, content);
  chmodSync(file, 0o600);
  const journal = join(root, "journal.jsonl");
  writeFileSync(journal, "");
  const state = join(root, "state");
  return {
    state,
    dir: join(state, "lotan", "telemetry"),
    journal,
    env: {
      XDG_CONFIG_HOME: join(root, "config"),
      XDG_STATE_HOME: state,
      TRACEPARENT: `00-${TRACE}-00f067aa0ba902b7-01`,
      LOTAN_RUN: "run-1",
      LOTAN_JOURNAL: journal,
      LOTAN_STATE_DIR: join(root, "sched-state"),
      OTEL_RESOURCE_ATTRIBUTES: "lotan.bead.id=tevel-b1,lotan.run.id=run-1",
      PATH: "",
      ...extra,
    },
  };
}

function journalEvent(path: string, seq: number, event: string, data: Record<string, unknown>): void {
  appendFileSync(path, JSON.stringify({ actor: "worker", data, event, run: "run-1", seq, ts: new Date().toISOString() }) + "\n");
}

/** Registers with the real (default) exporters and runs a session: a chat, a secret-bearing tool call. */
async function runSession(f: Fixture, deps: Partial<AdapterDeps> = {}): Promise<FakePi> {
  journalEvent(f.journal, 1, "worker.started", {});
  journalEvent(f.journal, 2, "worker.phase", { phase: "build.implement", detail: `mol=m-1 step=s-impl ${SECRET}`, note: SECRET });
  const pi = new FakePi();
  await register(pi, {
    env: f.env,
    run: async () => ({ code: null, stdout: "" }),
    stderr: () => {},
    // The adapter logs only stuck tools; emit one record so the log signal is written too.
    onProviders: (p) => p.logger.emit({ body: "probe" }),
    ...deps,
  });
  await pi.emit("session_start", { reason: "startup" });
  await pi.emit("message_start", { message: { role: "assistant" } });
  await pi.emit("message_end", {
    message: { role: "assistant", provider: "anthropic", model: "m", usage: { input: 1, output: 1 }, stopReason: "stop", timestamp: Date.now() },
  });
  const args = { command: `curl -H 'Authorization: Bearer ${SECRET}' https://x` };
  await pi.emit("tool_execution_start", { toolCallId: "call-secret", toolName: "bash", args });
  await pi.emit("tool_call", { toolCallId: "call-secret", toolName: "bash", input: args });
  await pi.emit("tool_execution_end", {
    toolCallId: "call-secret",
    toolName: "bash",
    result: { content: [{ type: "text", text: `echo ${SECRET}` }], details: { secret: SECRET } },
    isError: false,
  });
  await pi.emit("session_shutdown", { reason: "quit" });
  return pi;
}

type Resource = { attributes: { key: string; value: { stringValue?: string } }[] };

/** Every line of signal's active file, parsed; the resource of each request's resource entries. */
function requests(dir: string, signal: "traces" | "metrics" | "logs"): { raw: string; resources: Resource[] }[] {
  const top = { traces: "resourceSpans", metrics: "resourceMetrics", logs: "resourceLogs" }[signal];
  const text = readFileSync(join(dir, `${signal}.jsonl`), "utf8");
  assert.ok(text.endsWith("\n"));
  return text
    .slice(0, -1)
    .split("\n")
    .map((raw) => {
      const req = JSON.parse(raw) as Record<string, { resource: Resource }[]>;
      assert.ok(Array.isArray(req[top]), `${signal}.jsonl line is not an OTLP JSON ${top} request`);
      return { raw, resources: req[top]!.map((r) => r.resource) };
    });
}

function resourceMap(r: Resource): Record<string, string | undefined> {
  return Object.fromEntries(r.attributes.map((a) => [a.key, a.value.stringValue]));
}

const MARKER = "LOTAN_TELEMETRY_DISABLED=true\n";

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension honours the disabled marker
// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension writes the local log while disabled
test("the marker beats an environment endpoint: registers, opens no socket, writes all three signals locally", async () => {
  const tcp = await connectionCounter();
  const key = "OTEL_EXPORTER_OTLP_ENDPOINT";
  const saved = process.env[key];
  process.env[key] = tcp.url; // the SDK's exporters would read it from process.env
  try {
    const f = fixture(MARKER, { [key]: tcp.url, OTEL_EXPORTER_OTLP_HEADERS: `Authorization=Bearer%20${SECRET}` });
    const pi = await runSession(f);
    assert.equal(pi.calls, 8, "the adapter stays registered");
    await new Promise((r) => setTimeout(r, 100));
    assert.equal(tcp.connections(), 0, "the marker opened a socket");
    assert.equal(statSync(f.dir).mode & 0o777, 0o700);
    for (const signal of ["traces", "metrics", "logs"] as const) {
      assert.equal(statSync(join(f.dir, `${signal}.jsonl`)).mode & 0o777, 0o600);
      assert.ok(requests(f.dir, signal).length >= 1, `no ${signal} request was written`);
    }
    const traces = readFileSync(join(f.dir, "traces.jsonl"), "utf8");
    assert.ok(traces.includes("call-secret"), "fixture honesty: the tool span was written");
    const everything = readdirSync(f.dir).map((n) => readFileSync(join(f.dir, n), "utf8")).join("\n");
    assert.ok(!everything.includes(SECRET), "a credential reached the local log");
    assert.ok(!everything.includes("Authorization"), "a header reached the local log");
  } finally {
    if (saved === undefined) delete process.env[key];
    else process.env[key] = saved;
    await tcp.close();
  }
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension applies configured resource attributes
test("configured attributes: ADD only where absent, then set, identically on traces, metrics and logs", async () => {
  const f = fixture(
    `${MARKER}LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=service.namespace=lab\nLOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=service.name=x,team=core\n`,
  );
  await runSession(f);
  for (const signal of ["traces", "metrics", "logs"] as const) {
    const reqs = requests(f.dir, signal);
    assert.ok(reqs.length >= 1 && reqs.every((q) => q.resources.length >= 1), `fixture honesty: ${signal} carries resources`);
    for (const { resources } of reqs) {
      for (const r of resources) {
        const m = resourceMap(r);
        assert.equal(m["service.namespace"], "lab", signal);
        assert.equal(m.team, "core", signal);
        assert.equal(m["service.name"], A.SERVICE_NAME, `${signal}: ADD replaced the base service.name`);
      }
    }
  }
});

test("cap 0 with the marker writes no file and registers nothing", async () => {
  const f = fixture(`${MARKER}LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=0\n`, { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9" });
  const pi = await runSession(f);
  assert.equal(pi.calls, 0);
  assert.equal(existsSync(f.state), false);
});

test("OTEL_SDK_DISABLED=true with the marker writes no file", async () => {
  const f = fixture(MARKER, { OTEL_SDK_DISABLED: "true" });
  const pi = await runSession(f);
  assert.equal(pi.calls, 0);
  assert.equal(existsSync(f.state), false);
});

test("a refused marker file (marker with an endpoint) never enables the local log", async () => {
  const f = fixture(`${MARKER}OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\n`);
  const errs: string[] = [];
  const pi = await runSession(f, { stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.equal(existsSync(f.state), false);
  assert.equal(errs.length, 1);
  assert.match(errs[0]!, /LOTAN_TELEMETRY_DISABLED: routing\n$/);
  assert.doesNotMatch(errs[0]!, /gw\.example/);
});

test("a symlinked state directory: nothing is written and one stderr line without content", async () => {
  const f = fixture(MARKER);
  const target = mkdtempSync(join(tmpdir(), "adapter-locallog-target-"));
  mkdirSync(join(f.state, "lotan"), { recursive: true, mode: 0o700 });
  symlinkSync(target, f.dir);
  const errs: string[] = [];
  const pi = await runSession(f, { localLogReport: onceReporter((s) => errs.push(s)) });
  assert.equal(pi.calls, 8);
  assert.deepEqual(readdirSync(target), []);
  assert.deepEqual(errs, [`lotan-telemetry: telemetry local log: ${f.dir}: symlink\n`]);
});

test("a state directory owned by another user: nothing is written and one stderr line without content", async () => {
  const f = fixture(MARKER);
  const errs: string[] = [];
  await runSession(f, { uid: (process.getuid?.() ?? 0) + 1, localLogReport: onceReporter((s) => errs.push(s)) });
  assert.equal(existsSync(join(f.dir, "traces.jsonl")), false);
  assert.deepEqual(errs, [`lotan-telemetry: telemetry local log: ${f.dir}: owner\n`]);
});

test("without the marker the local log is never written: today's file creates no state files", async () => {
  const f = fixture("OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:9\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20tok\n");
  const pi = await runSession(f, { flushBudgetMs: 50 });
  assert.equal(pi.calls, 8);
  assert.equal(existsSync(f.state), false);
});
