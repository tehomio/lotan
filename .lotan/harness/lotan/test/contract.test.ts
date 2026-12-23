// Tests for the contract module: span id derivation, token validation, detail/position parsing, traceparent.
// Uses fixtures from ../test/fixtures.ts; all fixture values are read at call time, never re-typed.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  safeToken,
  splitPhase,
  parseDetail,
  parsePositionLine,
  deriveSpanId,
  formatTraceparent,
  parseTraceparent,
  PHASE_GRAMMAR,
} from "../src/contract.ts";
import { loadContractVectors } from "../test/fixtures.ts";

const vectors = loadContractVectors();

test("span_ids: deriveSpanId matches fixture", () => {
  for (const entry of vectors.span_ids) {
    const derived = deriveSpanId(entry.trace_id, entry.identity);
    assert.strictEqual(derived, entry.span_id, `deriveSpanId(${entry.trace_id}, ${entry.identity})`);
  }
});

// @spec-ref: openspec/specs/lotan/observability/spec.md#Position report detail (R9)
test("details: parseDetail matches fixture", () => {
  for (const entry of vectors.details) {
    const parsed = parseDetail(entry.detail);
    assert.deepStrictEqual(parsed, entry.tokens, `parseDetail("${entry.detail}")`);
  }
});

test("position_lines: parsePositionLine matches fixture", () => {
  for (const entry of vectors.position_lines) {
    const parsed = parsePositionLine(entry.line);
    assert.notStrictEqual(parsed, null, `parsePositionLine("${entry.line}") should not be null`);
    assert.strictEqual(parsed!.phase, entry.phase, `parsePositionLine phase`);
    assert.strictEqual(parsed!.detail, entry.line.substring(entry.phase.length + 1), `parsePositionLine detail`);
    assert.deepStrictEqual(parsed!.tokens, entry.tokens, `parsePositionLine tokens`);
  }
});

test("safe_tokens: safeToken matches fixture", () => {
  for (const entry of vectors.safe_tokens) {
    const result = safeToken(entry.token);
    const ok = result !== null;
    assert.strictEqual(ok, entry.ok, `safeToken("${entry.token}") ok=${ok}, expected ${entry.ok}`);
  }
});

test("parsePositionLine: invalid grammar returns null", () => {
  // Build.Intake (capital B) - uppercase not allowed
  const result = parsePositionLine("Build.Intake x");
  assert.strictEqual(result, null, "parsePositionLine should reject uppercase phase");
});

test("parsePositionLine: no phase returns null", () => {
  // "warmup step=a" has no dot in phase
  const result = parsePositionLine("warmup step=a");
  assert.strictEqual(result, null, "parsePositionLine should reject phase without dot");
});

test("parsePositionLine: empty detail is valid", () => {
  // "build.verify" with no space and no detail
  const result = parsePositionLine("build.verify");
  assert.notStrictEqual(result, null, "parsePositionLine should accept phase with no detail");
  assert.strictEqual(result!.phase, "build.verify");
  assert.strictEqual(result!.detail, "");
});

test("formatTraceparent and parseTraceparent round trip", () => {
  const traceId = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1";
  const spanId = "bbbbbbbbbbbbbb1b";
  const formatted = formatTraceparent(traceId, spanId);
  assert.strictEqual(formatted, "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbb1b-01");

  const parsed = parseTraceparent(formatted);
  assert.notStrictEqual(parsed, null);
  assert.strictEqual(parsed!.traceId, traceId);
  assert.strictEqual(parsed!.spanId, spanId);
  assert.strictEqual(parsed!.flags, 0x01);
});

test("parseTraceparent: rejects uppercase hex", () => {
  const result = parseTraceparent("00-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA1-BBBBBBBBBBBBBB1B-01");
  assert.strictEqual(result, null, "parseTraceparent should reject uppercase hex");
});

test("parseTraceparent: rejects wrong length", () => {
  assert.strictEqual(
    parseTraceparent("00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbb1b-0"),
    null,
    "54 chars",
  );
  assert.strictEqual(
    parseTraceparent("00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbb1b-011"),
    null,
    "56 chars",
  );
});

test("parseTraceparent: rejects all-zero trace ID", () => {
  const result = parseTraceparent("00-00000000000000000000000000000000-bbbbbbbbbbbbbb1b-01");
  assert.strictEqual(result, null, "parseTraceparent should reject all-zero trace ID");
});

test("parseTraceparent: rejects all-zero span ID", () => {
  const result = parseTraceparent("00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-0000000000000000-01");
  assert.strictEqual(result, null, "parseTraceparent should reject all-zero span ID");
});

test("deriveSpanId: rejects invalid trace ID length", () => {
  assert.throws(
    () => deriveSpanId("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "run"),
    /Invalid trace ID/,
    "31 char trace ID should throw",
  );
});

test("PHASE_GRAMMAR rejects invalid phases", () => {
  assert.strictEqual(PHASE_GRAMMAR.test("Build.intake"), false, "uppercase not allowed");
  assert.strictEqual(PHASE_GRAMMAR.test("build.Intake"), false, "uppercase not allowed");
  assert.strictEqual(PHASE_GRAMMAR.test("build-intake"), false, "no dot");
  assert.strictEqual(PHASE_GRAMMAR.test("build..intake"), false, "empty part");
});

// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow keys (R9)
test("splitPhase splits valid phases", () => {
  const result = splitPhase("build.intake");
  assert.notStrictEqual(result, null);
  assert.deepStrictEqual(result, { workflow: "build", step: "intake" });
});

test("splitPhase returns null for invalid phases", () => {
  assert.strictEqual(splitPhase("Build.intake"), null);
  assert.strictEqual(splitPhase("build-intake"), null);
});
