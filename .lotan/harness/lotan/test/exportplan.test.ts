// The per-signal export selection (contract export-selection, Go PlanExport's mirror): which
// signals export, over which protocol, to which explicit url with which file headers, and every
// refusal, which names a key and a rule and never a value.
import { test } from "node:test";
import assert from "node:assert/strict";
import { grpcEndpoint, planExport } from "../src/exportplan.ts";
import type { PlanResult } from "../src/exportplan.ts";
import { ENDPOINT_KEYS, resolveOTLP } from "../src/otlpfile.ts";

const PATH = "/cfg/otlp.env";

/** planExport over env and accepted file values, as register() runs it. */
function plan(env: Record<string, string>, values?: Record<string, string>): PlanResult {
  return planExport(resolveOTLP(env, { path: PATH, ...(values === undefined ? {} : { values }) }), env, PATH);
}

const on = (r: PlanResult) => ({ traces: r.plan?.traces.on, metrics: r.plan?.metrics.on, logs: r.plan?.logs.on });

test("OTEL_SDK_DISABLED=true (trimmed, any case) exports nothing; false exports", () => {
  assert.deepEqual(plan({ OTEL_SDK_DISABLED: " True ", OTEL_EXPORTER_OTLP_ENDPOINT: "http://h:4318" }), {});
  assert.ok(plan({ OTEL_SDK_DISABLED: "false", OTEL_EXPORTER_OTLP_ENDPOINT: "http://h" }).plan);
});

test("no endpoint, or an empty one, is today's silent no-op", () => {
  assert.deepEqual(plan({}), {});
  assert.deepEqual(plan({ OTEL_EXPORTER_OTLP_ENDPOINT: "" }), {});
});

test("an environment general endpoint turns every signal on and leaves url and headers to the SDK", () => {
  const r = plan({ OTEL_EXPORTER_OTLP_ENDPOINT: "https://collector:4318", OTEL_EXPORTER_OTLP_HEADERS: "a=1" });
  assert.deepEqual(r.plan, {
    protocol: "http/protobuf",
    traces: { on: true },
    metrics: { on: true },
    logs: { on: true },
  });
});

test("environment per-signal endpoints turn on only their signals", () => {
  assert.deepEqual(on(plan({ OTEL_EXPORTER_OTLP_METRICS_ENDPOINT: "http://m:4318/v1/metrics" })), {
    traces: false,
    metrics: true,
    logs: false,
  });
  const t = plan({ OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "http://t", OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: "http://l" });
  assert.deepEqual(on(t), { traces: true, metrics: false, logs: true });
});

test("an invalid endpoint is refused naming the first invalid variable, never its value", () => {
  for (const bad of [" http://h", "http://h ", "not a url", "ftp://h", "http://", "grpc://h:4317"]) {
    const r = plan({
      OTEL_EXPORTER_OTLP_ENDPOINT: "http://ok",
      OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: bad,
      OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: "bad too",
    });
    assert.equal(r.problem, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is not a valid OTLP endpoint", bad);
    assert.equal(r.plan, undefined);
  }
  assert.equal(plan({ OTEL_EXPORTER_OTLP_ENDPOINT: "::" }).problem, "OTEL_EXPORTER_OTLP_ENDPOINT is not a valid OTLP endpoint");
});

test("an invalid file-sourced per-signal endpoint is named with the file's path", () => {
  for (const key of ENDPOINT_KEYS) {
    const r = plan({}, { [key]: "ftp//SECRETHOST" });
    assert.equal(r.problem, `${key} from ${PATH} is not a valid OTLP endpoint`);
  }
});

test("http/protobuf: a file general endpoint gets /v1/<signal> and the decoded file headers on every signal", () => {
  const r = plan({}, { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw/otlp", OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20abc" });
  for (const signal of ["traces", "metrics", "logs"] as const) {
    assert.deepEqual(r.plan?.[signal], { on: true, url: `https://gw/otlp/v1/${signal}`, headers: { Authorization: "Bearer abc" } });
  }
});

test("http/protobuf: environment values win key by key and are left to the SDK", () => {
  const env = { OTEL_EXPORTER_OTLP_ENDPOINT: "http://env:4318", OTEL_EXPORTER_OTLP_HEADERS: "a=1" };
  const r = plan(env, { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw", OTEL_EXPORTER_OTLP_HEADERS: "b=2" });
  assert.deepEqual(r.plan?.traces, { on: true });
});

test("http/protobuf: a per-signal environment variable beats the file's general value for its signal only", () => {
  const env = { OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "http://t:4318/v1/traces", OTEL_EXPORTER_OTLP_LOGS_HEADERS: "x=1" };
  const r = plan(env, { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw/otlp", OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20abc" });
  assert.deepEqual(r.plan?.traces, { on: true, headers: { Authorization: "Bearer abc" } });
  assert.deepEqual(r.plan?.logs, { on: true, url: "https://gw/otlp/v1/logs" });
  assert.deepEqual(r.plan?.metrics, { on: true, url: "https://gw/otlp/v1/metrics", headers: { Authorization: "Bearer abc" } });
});

test("http/protobuf: a file per-signal endpoint is used verbatim and turns on only its signal", () => {
  const r = plan({}, { OTEL_EXPORTER_OTLP_METRICS_ENDPOINT: "https://m.example/custom/path" });
  assert.deepEqual(r.plan, {
    protocol: "http/protobuf",
    traces: { on: false },
    metrics: { on: true, url: "https://m.example/custom/path" },
    logs: { on: false },
  });
});

test("only http/protobuf, grpc or nothing passes the protocol check; a file value is never echoed", () => {
  const ep = { OTEL_EXPORTER_OTLP_ENDPOINT: "http://127.0.0.1:4318" };
  assert.equal(plan(ep).plan?.protocol, "http/protobuf");
  assert.equal(plan({ ...ep, OTEL_EXPORTER_OTLP_PROTOCOL: "http/protobuf" }).plan?.protocol, "http/protobuf");
  assert.equal(plan({ ...ep, OTEL_EXPORTER_OTLP_PROTOCOL: " grpc " }).plan?.protocol, "grpc");
  assert.equal(plan(ep, { OTEL_EXPORTER_OTLP_PROTOCOL: "grpc" }).plan?.protocol, "grpc");
  assert.equal(
    plan({ ...ep, OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" }).problem,
    "OTEL_EXPORTER_OTLP_PROTOCOL=http/json is not supported (only http/protobuf or grpc)",
  );
  assert.equal(
    plan(ep, { OTEL_EXPORTER_OTLP_PROTOCOL: "grpc-secret" }).problem,
    `OTEL_EXPORTER_OTLP_PROTOCOL from ${PATH} is not supported (only http/protobuf or grpc)`,
  );
});

test("LOTAN_TELEMETRY_SIGNALS_OFF keeps a signal off even under an environment endpoint", () => {
  const r = plan(
    { OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: "https://logs.example" },
    { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw.example", LOTAN_TELEMETRY_SIGNALS_OFF: "logs" },
  );
  assert.deepEqual(on(r), { traces: true, metrics: true, logs: false });
  assert.deepEqual(on(plan({}, { OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw", LOTAN_TELEMETRY_SIGNALS_OFF: "metrics" })), {
    traces: true,
    metrics: false,
    logs: true,
  });
  assert.deepEqual(plan({ OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw" }, { LOTAN_TELEMETRY_SIGNALS_OFF: "traces,metrics,logs" }), {});
});

test("LOTAN_TELEMETRY_* keys in the environment are ignored", () => {
  const env = {
    OTEL_EXPORTER_OTLP_ENDPOINT: "https://gw",
    LOTAN_TELEMETRY_DISABLED: "true",
    LOTAN_TELEMETRY_SIGNALS_OFF: "traces",
  };
  assert.deepEqual(on(plan(env)), { traces: true, metrics: true, logs: true });
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension honours the disabled marker
test("the disabled marker plans nothing whatever OTEL_* the environment holds", () => {
  const env = {
    OTEL_EXPORTER_OTLP_ENDPOINT: "https://env",
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "https://trace",
    OTEL_EXPORTER_OTLP_HEADERS: "X=private",
    OTEL_EXPORTER_OTLP_PROTOCOL: "grpc",
  };
  assert.deepEqual(plan(env, { LOTAN_TELEMETRY_DISABLED: "true" }), {});
});

test("grpc: every signal gets an explicit url verbatim (scheme lowercased) and the file headers", () => {
  const r = plan({}, {
    OTEL_EXPORTER_OTLP_ENDPOINT: "HTTPS://gw.example:4317",
    OTEL_EXPORTER_OTLP_PROTOCOL: "grpc",
    OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20abc",
    OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: "http://127.0.0.1:4317/",
  });
  const h = { Authorization: "Bearer abc" };
  assert.deepEqual(r.plan, {
    protocol: "grpc",
    traces: { on: true, url: "https://gw.example:4317", headers: h },
    metrics: { on: true, url: "https://gw.example:4317", headers: h },
    logs: { on: true, url: "http://127.0.0.1:4317/", headers: h },
  });
  // Environment-sourced endpoints are explicit under grpc too.
  const e = plan({ OTEL_EXPORTER_OTLP_ENDPOINT: "http://localhost:4317", OTEL_EXPORTER_OTLP_PROTOCOL: "grpc" });
  assert.equal(e.plan?.traces.url, "http://localhost:4317");
});

test("grpc: an endpoint path must be empty or /; user info, query and fragment are refused by key only", () => {
  for (const bad of [
    "https://gw.example:4317/v1/traces",
    "https://user@gw.example:4317",
    "https://gw.example:4317?q=1",
    "https://gw.example:4317?",
    "https://gw.example:4317#f",
    "https://",
  ]) {
    for (const key of ENDPOINT_KEYS) {
      const r = plan({ OTEL_EXPORTER_OTLP_PROTOCOL: "grpc", [key]: bad });
      assert.ok(r.problem !== undefined, `${key} ${bad}`);
      assert.ok(r.problem.startsWith(key), r.problem);
      assert.ok(!r.problem.includes("gw.example") && !r.problem.includes("user"), "an endpoint value was echoed");
    }
  }
  assert.equal(grpcEndpoint("http://[::1]:4317"), "http://[::1]:4317");
  assert.equal(grpcEndpoint("Http://h:4317/"), "http://h:4317/");
  assert.equal(grpcEndpoint("https://h:4317/x"), undefined);
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension selects exporters like the Go processes
test("the cleartext rule applies to each file endpoint carrying file headers, under both protocols", () => {
  // The reader already refuses such a file; settings built from raw values are refused here too.
  for (const key of ENDPOINT_KEYS) {
    for (const proto of ["http/protobuf", "grpc"]) {
      const values = {
        [key]: "http://gw.example:4317",
        OTEL_EXPORTER_OTLP_PROTOCOL: proto,
        OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20private",
      };
      const r = planExport(resolveOTLP({}, { path: PATH, values }), {}, PATH);
      assert.equal(r.problem, `${key} from ${PATH}: cleartext-endpoint`, `${key} ${proto}`);
      const loop = planExport(resolveOTLP({}, { path: PATH, values: { ...values, [key]: "http://127.0.0.1:4317" } }), {}, PATH);
      assert.equal(loop.problem, undefined, `${key} ${proto} loopback`);
    }
  }
});
