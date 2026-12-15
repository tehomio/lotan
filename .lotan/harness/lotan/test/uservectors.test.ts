// The extended user file (contract user-file-format): every case of the shared Go/TypeScript
// internal/telemetry/testdata/user-config-vectors.json, run through the adapter's reader
// and resolver exactly as the vectors file's description says (uservectors_test.go is the Go side).
// Failure messages name the case and the field, never a file value.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  ENDPOINT_KEYS,
  OTLP_KEYS,
  RULE_CLEARTEXT_ENDPOINT,
  otlpEndpointProtected,
  readOTLPFile,
  resolveOTLP,
  resourceAttributesProblem,
} from "../src/otlpfile.ts";
import type { OTLPFile, OTLPSettings, OTLPValue } from "../src/otlpfile.ts";
import { loadUserVectors } from "./fixtures.ts";

const vectors = loadUserVectors();

/** content in a fresh current-user 0600 file, read by the adapter's reader. */
function readUserFile(content: string): OTLPFile {
  const dir = mkdtempSync(join(tmpdir(), "user-vec-"));
  mkdirSync(join(dir, "shachar"), { mode: 0o700 });
  const path = join(dir, "shachar", "otlp.env");
  writeFileSync(path, content);
  chmodSync(path, 0o600);
  return readOTLPFile(path);
}

/** Every OTEL routing key that resolved non-empty, with its value and source. */
function effectiveRouting(s: OTLPSettings): Record<string, { value: string; source: string }> {
  const keyed: Record<string, OTLPValue> = {
    OTEL_EXPORTER_OTLP_ENDPOINT: s.endpoint,
    OTEL_EXPORTER_OTLP_PROTOCOL: s.protocol,
    OTEL_EXPORTER_OTLP_HEADERS: s.headers,
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: s.tracesEndpoint,
    OTEL_EXPORTER_OTLP_METRICS_ENDPOINT: s.metricsEndpoint,
    OTEL_EXPORTER_OTLP_LOGS_ENDPOINT: s.logsEndpoint,
  };
  assert.deepEqual(Object.keys(keyed).sort(), [...OTLP_KEYS].sort(), "fixture honesty: every routing key is compared");
  const out: Record<string, { value: string; source: string }> = {};
  for (const [k, v] of Object.entries(keyed)) if (v.source !== undefined) out[k] = { value: v.value, source: v.source };
  return out;
}

for (const c of vectors.cases) {
  test(`user vector ${c.name}`, () => {
    const f = readUserFile(c.content);
    assert.equal(f.problem !== undefined, c.expect.refused, "refusal");
    if (c.expect.rule !== undefined) assert.equal(f.problem?.rule, c.expect.rule, "rule");
    if (c.expect.file_values !== undefined) assert.deepEqual(f.values, c.expect.file_values, "accepted file values");
    const s = resolveOTLP(c.env, f);
    assert.equal(s.disabled, c.expect.disabled, "disabled");
    assert.equal(s.sdkDisabled, c.expect.sdk_disabled, "sdk_disabled");
    assert.equal(s.localLogMaxBytes, c.expect.local_log_max_bytes, "local_log_max_bytes");
    assert.deepEqual(effectiveRouting(s), c.expect.effective, "effective");
    assert.deepEqual(s.signalsOff, c.expect.signals_off, "signals_off");
    assert.deepEqual(s.resourceAttributes, c.expect.resource_attributes, "resource_attributes");
    assert.deepEqual(s.resourceAttributesAdd, c.expect.resource_attributes_add, "resource_attributes_add");
    // A refusal line names the key and rule only: no file value appears in it.
    if (f.problem !== undefined) assert.ok(!f.problem.rule.includes("private"), "a refusal echoed a value");
  });
}

for (const c of vectors.endpoint_cases) {
  test(`user endpoint vector ${c.name}: every endpoint key, under both protocols`, () => {
    assert.equal(otlpEndpointProtected(c.endpoint), c.allowed, "cleartext protection");
    for (const key of ENDPOINT_KEYS) {
      for (const proto of ["", "OTEL_EXPORTER_OTLP_PROTOCOL=grpc\n", "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\n"]) {
        const f = readUserFile(`${key}=${c.endpoint}\n${proto}OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n`);
        assert.equal(f.problem?.rule ?? null, c.allowed ? null : RULE_CLEARTEXT_ENDPOINT, `${key} ${proto.trim()}`);
      }
    }
  });
}

/** Percent-encodes every byte but unreserved ones; the reader decodes it as Go url.PathUnescape. */
function encodePairs(m: Record<string, string>): string {
  const enc = (s: string): string =>
    [...Buffer.from(s, "utf8")]
      .map((b) => (/[A-Za-z0-9._~-]/.test(String.fromCharCode(b)) ? String.fromCharCode(b) : `%${b.toString(16).toUpperCase().padStart(2, "0")}`))
      .join("");
  return Object.keys(m)
    .sort()
    .map((k) => `${enc(k)}=${enc(m[k]!)}`)
    .join(",");
}

for (const c of vectors.attribute_cases) {
  test(`user attribute vector ${c.name}`, () => {
    const problem = resourceAttributesProblem(c.local, c.add);
    assert.equal(problem === undefined, c.allowed, "bound verdict");
    if (problem !== undefined) assert.ok(!problem.includes("private"), "a bound refusal echoed a value");
    const lines = [
      `SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES=${encodePairs(c.local)}`,
      `SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=${encodePairs(c.add)}`,
    ];
    const f = readUserFile(`${lines.join("\n")}\n`);
    assert.equal(f.problem === undefined, c.allowed, "reader verdict");
    if (f.problem !== undefined) assert.ok(!f.problem.rule.includes("private"), "a reader refusal echoed a value");
    if (f.problem === undefined) {
      const s = resolveOTLP({}, f);
      assert.deepEqual(s.resourceAttributes, c.local, "decoded local attributes");
      assert.deepEqual(s.resourceAttributesAdd, c.add, "decoded add attributes");
    }
  });
}
