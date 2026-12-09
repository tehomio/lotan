// The adapter's use of the user OTLP config file (design D3): read once in register(), merged into
// a copy of the environment, never into process.env, and passed to the OTLP exporters as explicit
// url/headers options only for file-sourced values. The end-to-end cases run real OTLP exporters
// against a local HTTP receiver, so they prove the file's endpoint and header reach the wire.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import type { IncomingHttpHeaders } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import register from "../src/adapter.ts";
import type { HarnessApi, HarnessContext } from "../src/adapter.ts";
import { planExport } from "../src/exportplan.ts";
import { otlpExporterConfig } from "../src/otel.ts";
import { otlpFilePath, readOTLPFile, resolveOTLP } from "../src/otlpfile.ts";
import type { OTLPFile } from "../src/otlpfile.ts";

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

/** A user config file under a fresh XDG_CONFIG_HOME; returns the environment that locates it. */
function configFile(content: string, mode: number): { env: Record<string, string>; path: string } {
  const xdg = mkdtempSync(join(tmpdir(), "adapter-otlp-"));
  mkdirSync(join(xdg, "shachar"), { mode: 0o700 });
  const path = join(xdg, "shachar", "otlp.env");
  writeFileSync(path, content);
  chmodSync(path, mode);
  return { env: { XDG_CONFIG_HOME: xdg }, path };
}

/** The default reader, counting its calls. */
function countingReader(): { read: (env: Record<string, string | undefined>) => OTLPFile; calls: () => number } {
  let n = 0;
  return {
    read: (env) => {
      n++;
      return readOTLPFile(otlpFilePath(env));
    },
    calls: () => n,
  };
}

function snapshotEnv(): Record<string, string | undefined> {
  return { ...process.env };
}

const VALID = "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:9\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20s3cret\n";

test("OTEL_SDK_DISABLED=true with a valid file registers nothing and writes nothing", async () => {
  const { env } = configFile(VALID, 0o600);
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env: { ...env, OTEL_SDK_DISABLED: "true" }, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, []);
});

test("OTEL_SDK_DISABLED=true is checked before the file is read: a refused file writes nothing", async () => {
  const { env } = configFile(VALID, 0o640);
  const reader = countingReader();
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env: { ...env, OTEL_SDK_DISABLED: "true" }, readOTLPFile: reader.read, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.equal(reader.calls(), 0);
  assert.deepEqual(errs, []);
});

test("check order: the protocol is checked before endpoint validity", async () => {
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, {
    env: { OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "ftp://bad", OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" },
    readOTLPFile: () => ({ path: "" }),
    stderr: (s) => errs.push(s),
  });
  assert.equal(pi.calls, 0);
  assert.equal(errs.length, 1);
  assert.match(errs[0]!, /OTEL_EXPORTER_OTLP_PROTOCOL=http\/json is not supported/);
});

test("check order: an unsupported protocol with no endpoint is silent", async () => {
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env: { OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" }, readOTLPFile: () => ({ path: "" }), stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, []);
});

test("check order: a refused file's line comes before the protocol line", async () => {
  const { env, path } = configFile(VALID, 0o640);
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, {
    env: { ...env, OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" },
    stderr: (s) => errs.push(s),
  });
  assert.equal(pi.calls, 0);
  assert.equal(errs.length, 2);
  assert.equal(errs[0], `tevel-telemetry: telemetry config file ignored: ${path}: mode\n`);
  assert.match(errs[1]!, /OTEL_EXPORTER_OTLP_PROTOCOL=http\/json is not supported/);
});

test("a mode-0640 file with no OTEL_* variable registers nothing and writes exactly one line", async () => {
  const { env, path } = configFile(VALID, 0o640);
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, [`tevel-telemetry: telemetry config file ignored: ${path}: mode\n`]);
  assert.doesNotMatch(errs[0]!, /s3cret|127\.0\.0\.1|Authorization/);
});

test("neither a file nor an OTEL_* variable: nothing registers and nothing is written", async () => {
  const xdg = mkdtempSync(join(tmpdir(), "adapter-otlp-none-"));
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env: { XDG_CONFIG_HOME: xdg }, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, []);
});

test("a file-only endpoint enables the adapter, the file is read once and process.env is unchanged", async () => {
  const { env } = configFile(VALID, 0o600);
  const reader = countingReader();
  const before = snapshotEnv();
  const pi = new FakePi();
  const errs: string[] = [];
  const passed = { ...env };
  await register(pi, { env: passed, readOTLPFile: reader.read, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 8);
  assert.equal(reader.calls(), 1);
  assert.deepEqual(errs, []);
  assert.deepEqual(snapshotEnv(), before);
  assert.deepEqual(passed, env, "the environment object handed to register is never written");
});

test("an unsupported file protocol disables the adapter naming the file, never the value", async () => {
  const { env, path } = configFile("OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:9\nOTEL_EXPORTER_OTLP_PROTOCOL=http/json\n", 0o600);
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, [
    `tevel-telemetry: OTEL_EXPORTER_OTLP_PROTOCOL from ${path} is not supported (only http/protobuf or grpc); telemetry disabled\n`,
  ]);
});

test("an unsupported environment protocol disables the adapter", async () => {
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, {
    env: { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:9", OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" },
    readOTLPFile: () => ({ path: "" }),
    stderr: (s) => errs.push(s),
  });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, [
    "tevel-telemetry: OTEL_EXPORTER_OTLP_PROTOCOL=http/json is not supported (only http/protobuf or grpc); telemetry disabled\n",
  ]);
});

test("the exporter config carries the file's url and headers, and nothing for the environment's", () => {
  const file: OTLPFile = { path: "/p", values: { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw", OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20abc" } };
  const fromFile = planExport(resolveOTLP({}, file), {}, "/p").plan;
  for (const signal of ["traces", "metrics", "logs"] as const) {
    assert.deepEqual(otlpExporterConfig(fromFile?.[signal]), { timeoutMillis: 1500, url: `https://gw/v1/${signal}`, headers: { Authorization: "Bearer abc" } });
  }
  const env = { OTEL_EXPORTER_OTLP_ENDPOINT: "https://env", OTEL_EXPORTER_OTLP_HEADERS: "x=1" };
  const fromEnv = planExport(resolveOTLP(env, file), env, "/p").plan;
  assert.deepEqual(otlpExporterConfig(fromEnv?.traces), { timeoutMillis: 1500 });
});

interface Received {
  url: string;
  headers: IncomingHttpHeaders;
}

/** The OTLP/HTTP content type of the only protocol the adapter accepts (http/protobuf). */
const PROTOBUF = "application/x-protobuf";

/**
 * A local OTLP/HTTP receiver recording every request's path and headers. It answers with an empty
 * protobuf body, which decodes as an empty Export*ServiceResponse (full success).
 */
async function receiver(): Promise<{ port: number; got: Received[]; close: () => Promise<void> }> {
  const got: Received[] = [];
  const server = createServer((req, res) => {
    req.resume();
    req.on("end", () => {
      got.push({ url: req.url ?? "", headers: req.headers });
      res.writeHead(200, { "content-type": PROTOBUF });
      res.end();
    });
  });
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  const port = (server.address() as AddressInfo).port;
  return { port, got, close: () => new Promise<void>((r) => server.close(() => r())) };
}

async function chatAndShutdown(pi: FakePi): Promise<void> {
  await pi.emit("session_start", { reason: "startup" });
  await pi.emit("message_start", { message: { role: "assistant" } });
  await pi.emit("message_end", {
    message: { role: "assistant", provider: "anthropic", model: "m", usage: { input: 1, output: 1 }, stopReason: "stop", timestamp: Date.now() },
  });
  await pi.emit("session_shutdown", { reason: "quit" });
}

test("end to end: a file-only configuration exports to <endpoint>/v1/<signal> carrying the file's header", async () => {
  const rx = await receiver();
  try {
    const { env } = configFile(
      `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:${rx.port}/base\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20s3cret\n`,
      0o600,
    );
    const before = snapshotEnv();
    const pi = new FakePi();
    await register(pi, {
      env: { ...env, TRACEPARENT: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" },
      run: async () => ({ code: null, stdout: "" }),
      stderr: () => {},
      // The adapter logs only stuck tools; emit one record so the log exporter exports too.
      onProviders: (p) => p.logger.emit({ body: "probe" }),
    });
    await chatAndShutdown(pi);
    for (const signal of ["traces", "metrics", "logs"]) {
      assert.ok(
        rx.got.some((r) => r.url === `/base/v1/${signal}`),
        `no ${signal} export reached /base/v1/${signal}: ${JSON.stringify(rx.got.map((r) => r.url))}`,
      );
    }
    for (const r of rx.got) {
      assert.match(r.url, /^\/base\/v1\/(traces|metrics|logs)$/);
      assert.equal(r.headers.authorization, "Bearer s3cret");
      // The wire matches the protocol check (http/protobuf), not OTLP/HTTP JSON.
      assert.equal(r.headers["content-type"], PROTOBUF);
    }
    assert.deepEqual(snapshotEnv(), before);
  } finally {
    await rx.close();
  }
});

test("end to end: an environment per-signal endpoint beats the file's general endpoint on the wire", async () => {
  const fileRx = await receiver();
  const tracesRx = await receiver();
  const tracesURL = `http://127.0.0.1:${tracesRx.port}/override/traces`;
  const key = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT";
  // The SDK's exporters read per-signal variables from process.env, so the case sets it there too
  // (and restores it); the adapter itself sees it only through the environment handed to register.
  const saved = process.env[key];
  process.env[key] = tracesURL;
  try {
    const { env } = configFile(`OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:${fileRx.port}/base\n`, 0o600);
    const pi = new FakePi();
    await register(pi, {
      env: { ...env, [key]: tracesURL, TRACEPARENT: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" },
      run: async () => ({ code: null, stdout: "" }),
      stderr: () => {},
      onProviders: (p) => p.logger.emit({ body: "probe" }),
    });
    await chatAndShutdown(pi);
    const urls = (rx: Received[]): string[] => rx.map((r) => r.url);
    assert.ok(tracesRx.got.length > 0, "no traces export reached the per-signal endpoint");
    for (const r of tracesRx.got) {
      assert.equal(r.url, "/override/traces", `unexpected export at the traces receiver: ${JSON.stringify(urls(tracesRx.got))}`);
      assert.equal(r.headers["content-type"], PROTOBUF);
    }
    for (const signal of ["metrics", "logs"]) {
      assert.ok(
        fileRx.got.some((r) => r.url === `/base/v1/${signal}`),
        `no ${signal} export reached the file endpoint: ${JSON.stringify(urls(fileRx.got))}`,
      );
    }
    assert.ok(
      fileRx.got.every((r) => r.url !== "/base/v1/traces"),
      `traces reached the file endpoint despite the override: ${JSON.stringify(urls(fileRx.got))}`,
    );
  } finally {
    if (saved === undefined) delete process.env[key];
    else process.env[key] = saved;
    await fileRx.close();
    await tracesRx.close();
  }
});

test("a malformed file-sourced endpoint disables the adapter naming the file, never the value", async () => {
  const { env, path } = configFile("OTEL_EXPORTER_OTLP_ENDPOINT=ftp//SECRETHOST\n", 0o600);
  const pi = new FakePi();
  const errs: string[] = [];
  await register(pi, { env, stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, [
    `tevel-telemetry: OTEL_EXPORTER_OTLP_ENDPOINT from ${path} is not a valid OTLP endpoint; telemetry disabled\n`,
  ]);
});
