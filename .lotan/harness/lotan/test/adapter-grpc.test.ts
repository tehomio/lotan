// OTLP/gRPC export through register() (contract export-selection): a user file selecting grpc
// exports every on signal to a loopback collector over plaintext gRPC with the file's headers as
// metadata; per-signal endpoints and LOTAN_TELEMETRY_SIGNALS_OFF select signals as under
// http/protobuf; the grpc endpoint shape and the cleartext rule refuse by key, never by value.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import register from "../src/adapter.ts";
import type { AdapterDeps, HarnessApi, HarnessContext } from "../src/adapter.ts";
import { grpcCollector, LOGS_EXPORT, METRICS_EXPORT, TRACE_EXPORT } from "./grpc-collector.ts";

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

function configFile(content: string): Record<string, string> {
  const xdg = mkdtempSync(join(tmpdir(), "adapter-grpc-"));
  mkdirSync(join(xdg, "lotan"), { mode: 0o700 });
  const path = join(xdg, "lotan", "otlp.env");
  writeFileSync(path, content);
  chmodSync(path, 0o600);
  return { XDG_CONFIG_HOME: xdg };
}

async function session(env: Record<string, string>, deps: Partial<AdapterDeps> = {}): Promise<FakePi> {
  const pi = new FakePi();
  await register(pi, {
    env: { ...env, TRACEPARENT: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" },
    run: async () => ({ code: null, stdout: "" }),
    stderr: () => {},
    onProviders: (p) => p.logger.emit({ body: "probe" }),
    ...deps,
  });
  await pi.emit("session_start", { reason: "startup" });
  await pi.emit("message_start", { message: { role: "assistant" } });
  await pi.emit("message_end", {
    message: { role: "assistant", provider: "anthropic", model: "grpc-model", usage: { input: 1, output: 1 }, stopReason: "stop", timestamp: Date.now() },
  });
  await pi.emit("session_shutdown", { reason: "quit" });
  return pi;
}

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension exports over gRPC from its bundle
test("grpc to a loopback collector: every signal over plaintext gRPC with the file's headers as metadata", async () => {
  const rx = await grpcCollector();
  try {
    const env = configFile(
      `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:${rx.port}\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20s3cret,X-Team=core\n`,
    );
    const pi = await session(env);
    assert.equal(pi.calls, 8);
    for (const path of [TRACE_EXPORT, METRICS_EXPORT, LOGS_EXPORT]) assert.ok(await rx.waitFor(path), `no call to ${path}`);
    for (const c of rx.calls) {
      assert.equal(c.metadata.authorization, "Bearer s3cret");
      assert.equal(c.metadata["x-team"], "core");
      assert.equal(c.metadata["content-type"], "application/grpc");
    }
    const span = rx.calls.find((c) => c.path === TRACE_EXPORT)!;
    assert.ok(span.message.includes(Buffer.from("chat grpc-model")), "the chat span is in the trace export");
  } finally {
    await rx.close();
  }
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension selects exporters like the Go processes
test("grpc: LOTAN_TELEMETRY_SIGNALS_OFF=metrics keeps metrics off while traces and logs export", async () => {
  const rx = await grpcCollector();
  try {
    const env = configFile(
      `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:${rx.port}\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nLOTAN_TELEMETRY_SIGNALS_OFF=metrics\n`,
    );
    await session(env);
    assert.ok(await rx.waitFor(TRACE_EXPORT));
    assert.ok(await rx.waitFor(LOGS_EXPORT));
    await new Promise((r) => setTimeout(r, 100));
    assert.ok(rx.calls.every((c) => c.path !== METRICS_EXPORT), "metrics exported although listed off");
  } finally {
    await rx.close();
  }
});

test("grpc: a per-signal file endpoint routes only its signal", async () => {
  const traces = await grpcCollector();
  try {
    const env = configFile(`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://127.0.0.1:${traces.port}/\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\n`);
    await session(env);
    assert.ok(await traces.waitFor(TRACE_EXPORT));
    assert.ok(traces.calls.every((c) => c.path === TRACE_EXPORT), JSON.stringify(traces.calls.map((c) => c.path)));
  } finally {
    await traces.close();
  }
});

test("grpc: an endpoint with a path is refused naming the key, never the value", async () => {
  const env = configFile("OTEL_EXPORTER_OTLP_ENDPOINT=https://secret-host.example:4317/v1/traces\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\n");
  const errs: string[] = [];
  const pi = await session(env, { stderr: (s) => errs.push(s) });
  assert.equal(pi.calls, 0);
  assert.deepEqual(errs, [
    'lotan-telemetry: OTEL_EXPORTER_OTLP_ENDPOINT is not a valid grpc endpoint (http:// or https:// host[:port] with an empty or "/" path); telemetry disabled\n',
  ]);
});

test("grpc: a remote cleartext per-signal endpoint with file headers is refused by the cleartext rule", async () => {
  for (const key of ["OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"]) {
    const env = configFile(`${key}=http://secret-host.example:4317\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20s3cret\n`);
    const errs: string[] = [];
    const pi = await session(env, { stderr: (s) => errs.push(s) });
    assert.equal(pi.calls, 0, key);
    assert.equal(errs.length, 1, key);
    assert.match(errs[0]!, /: cleartext-endpoint\n$/);
    assert.doesNotMatch(errs[0]!, /secret-host|s3cret/);
  }
});
