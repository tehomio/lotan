// The local telemetry log writer (contract local-log): location, private modes, one OTLP JSON
// request per line, rotation at min(4 MiB, cap/8), the cap, cap 0, and the refusals of a symlinked,
// foreign-owned or permissive directory or active file, each with a safe-path positive control.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  chmodSync,
  existsSync,
  lstatSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  statSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { ROOT_CONTEXT } from "@opentelemetry/api";
import { BasicTracerProvider, SimpleSpanProcessor } from "@opentelemetry/sdk-trace-base";
import {
  LOCAL_LOG_MAX_SEGMENT,
  LocalLog,
  localLogDir,
  localLogErrorLine,
  localLogSegmentLimit,
  localLogSpanExporter,
  onceReporter,
} from "../src/locallog.ts";
import type { LocalLogError } from "../src/locallog.ts";
import { nodeOTLPFs } from "../src/otlpfile.ts";

const UID = process.getuid?.();
const ROTATED = /^(traces|metrics|logs)-[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}\.jsonl$/;

function fresh(): string {
  return mkdtempSync(join(tmpdir(), "locallog-"));
}

/** A writer under a fresh state root; errors collects every reported failure. */
function writer(cap: number, o: { dir?: string; uid?: number; now?: () => number } = {}) {
  const errors: LocalLogError[] = [];
  const dir = o.dir ?? join(fresh(), "lotan", "telemetry");
  let n = 0;
  const log = new LocalLog(dir, cap, {
    uid: o.uid ?? UID,
    report: (e) => errors.push(e),
    now: o.now ?? (() => 1_700_000_000_000 + 1000 * n++),
  });
  return { log, dir, errors };
}

const line = (n: number, c = "x"): Buffer => Buffer.from(c.repeat(n));
const jsonl = (dir: string): string[] => readdirSync(dir).filter((f) => f.endsWith(".jsonl")).sort();
const total = (dir: string): number => jsonl(dir).reduce((sum, f) => sum + statSync(join(dir, f)).size, 0);

test("localLogDir: an absolute XDG_STATE_HOME verbatim, else ~/.local/state; no absolute home is none", () => {
  assert.equal(localLogDir({ XDG_STATE_HOME: "/x/state" }), "/x/state/lotan/telemetry");
  const noResolve = { ...nodeOTLPFs, realpath: (p: string) => p };
  assert.equal(localLogDir({ XDG_STATE_HOME: "rel", HOME: "/h" }, noResolve), "/h/.local/state/lotan/telemetry");
  assert.equal(localLogDir({ HOME: "" }, { ...noResolve, homedir: () => "/db" }), "/db/.local/state/lotan/telemetry");
  assert.equal(localLogDir({ HOME: "relative" }, { ...noResolve, homedir: () => undefined }), "");
});

test("the segment limit is min(4 MiB, cap/8), at least 1", () => {
  assert.equal(localLogSegmentLimit(104857600), LOCAL_LOG_MAX_SEGMENT);
  assert.equal(localLogSegmentLimit(1048576), 131072);
  assert.equal(localLogSegmentLimit(7), 1);
  assert.equal(localLogSegmentLimit(0), 1);
});

test("a fresh state directory is created 0700 with 0600 files, one line per append", () => {
  const { log, dir, errors } = writer(104857600);
  assert.equal(log.append("traces", Buffer.from('{"a":1}')), undefined);
  assert.equal(log.append("traces", Buffer.from('{"a":2}')), undefined);
  assert.equal(log.append("logs", Buffer.from('{"b":1}')), undefined);
  assert.deepEqual(errors, []);
  assert.equal(statSync(dir).mode & 0o777, 0o700);
  assert.equal(statSync(join(dir, "..")).mode & 0o777, 0o700, "missing parents are created 0700 too");
  assert.equal(statSync(join(dir, "traces.jsonl")).mode & 0o777, 0o600);
  assert.equal(readFileSync(join(dir, "traces.jsonl"), "utf8"), '{"a":1}\n{"a":2}\n');
  assert.equal(readFileSync(join(dir, "logs.jsonl"), "utf8"), '{"b":1}\n');
});

test("cap 0 writes nothing and creates no directory", () => {
  const { log, dir, errors } = writer(0);
  assert.equal(log.append("traces", Buffer.from("{}")), undefined);
  assert.equal(existsSync(dir), false);
  assert.deepEqual(errors, []);
});

test("an append past the segment limit rotates the active file to <signal>-<UTC stamp>-<hex>.jsonl", () => {
  const { log, dir, errors } = writer(800); // S = 100
  assert.equal(log.segment, 100);
  log.append("metrics", line(59, "a")); // 60 bytes with the newline
  log.append("metrics", line(59, "b")); // 120 > 100: rotate first
  assert.deepEqual(errors, []);
  const files = jsonl(dir);
  assert.equal(files.length, 2);
  const rotated = files.find((f) => f !== "metrics.jsonl")!;
  assert.match(rotated, ROTATED);
  assert.ok(rotated.startsWith("metrics-20231114T221320Z-"), rotated);
  assert.equal(readFileSync(join(dir, rotated), "utf8"), `${"a".repeat(59)}\n`);
  assert.equal(readFileSync(join(dir, "metrics.jsonl"), "utf8"), `${"b".repeat(59)}\n`);
  assert.equal(statSync(join(dir, rotated)).mode & 0o777, 0o600);
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension writes the local log while disabled
test("the oldest rotated files are deleted so every *.jsonl stays within the cap", () => {
  const { log, dir, errors } = writer(400); // S = 50
  for (let i = 0; i < 40; i++) {
    assert.equal(log.append("traces", line(39, String.fromCharCode(97 + (i % 26)))), undefined);
    assert.ok(total(dir) <= 400, `over the cap after append ${i}: ${total(dir)}`);
  }
  assert.deepEqual(errors, []);
  const rotated = jsonl(dir).filter((f) => f !== "traces.jsonl");
  assert.ok(rotated.length >= 8, "fixture honesty: rotation happened");
  // The newest rotated segment is kept: the one just before the active file's line.
  const newest = rotated.sort().at(-1)!;
  assert.equal(readFileSync(join(dir, newest), "utf8"), `${String.fromCharCode(97 + (38 % 26)).repeat(39)}\n`);
});

test("active and foreign *.jsonl files count toward the cap but are never deleted; a line that cannot fit is dropped", () => {
  const { log, dir, errors } = writer(160); // S = 20
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  writeFileSync(join(dir, "foreign.jsonl"), "z".repeat(150), { mode: 0o600 });
  assert.equal(log.append("logs", line(15))?.rule, "cap");
  assert.equal(readFileSync(join(dir, "foreign.jsonl"), "utf8").length, 150);
  assert.equal(readFileSync(join(dir, "logs.jsonl"), "utf8"), "", "the dropped line was not written");
  assert.equal(errors.length, 1);
});

test("a line longer than the segment limit is dropped and reported without content", () => {
  const { log, dir, errors } = writer(800); // S = 100
  const err = log.append("traces", line(100, "S"));
  assert.equal(err?.rule, "segment-limit");
  assert.equal(existsSync(join(dir, "traces.jsonl")), false);
  assert.deepEqual(errors, [{ path: dir, rule: "segment-limit" }]);
  assert.ok(!localLogErrorLine(errors[0]!).includes("SSS"));
});

test("a symlinked state directory is never written through; a safe path is (positive control)", () => {
  const root = fresh();
  const target = join(root, "target");
  mkdirSync(target, { mode: 0o700 });
  mkdirSync(join(root, "state", "lotan"), { recursive: true, mode: 0o700 });
  symlinkSync(target, join(root, "state", "lotan", "telemetry"));
  const linked = writer(104857600, { dir: join(root, "state", "lotan", "telemetry") });
  assert.equal(linked.log.append("traces", Buffer.from("{}"))?.rule, "symlink");
  assert.deepEqual(readdirSync(target), []);
  // An ancestor that is a symlink is refused the same way.
  symlinkSync(join(root, "state"), join(root, "linked-state"));
  const viaAncestor = writer(104857600, { dir: join(root, "linked-state", "lotan", "x") });
  assert.equal(viaAncestor.log.append("traces", Buffer.from("{}"))?.rule, "symlink");
  const safe = writer(104857600, { dir: join(root, "state", "lotan", "safe") });
  assert.equal(safe.log.append("traces", Buffer.from("{}")), undefined);
  assert.equal(readFileSync(join(root, "state", "lotan", "safe", "traces.jsonl"), "utf8"), "{}\n");
});

test("a state directory owned by another user or more permissive than 0700 is never written to", () => {
  const foreign = writer(104857600, { uid: (UID ?? 0) + 1 });
  assert.equal(foreign.log.append("traces", Buffer.from("{}"))?.rule, "owner");
  assert.equal(existsSync(join(foreign.dir, "traces.jsonl")), false);

  const loose = writer(104857600);
  mkdirSync(loose.dir, { recursive: true, mode: 0o700 });
  chmodSync(loose.dir, 0o755);
  assert.equal(loose.log.append("traces", Buffer.from("{}"))?.rule, "mode");
  assert.equal(existsSync(join(loose.dir, "traces.jsonl")), false);
  assert.equal(statSync(loose.dir).mode & 0o777, 0o755, "the directory is refused, not repaired");
});

test("an active file that is a symlink, more permissive than 0600 or not regular is never written to", () => {
  const link = writer(104857600);
  mkdirSync(link.dir, { recursive: true, mode: 0o700 });
  const outside = join(fresh(), "outside.jsonl");
  writeFileSync(outside, "", { mode: 0o600 });
  symlinkSync(outside, join(link.dir, "traces.jsonl"));
  assert.equal(link.log.append("traces", Buffer.from("{}"))?.rule, "symlink");
  assert.equal(readFileSync(outside, "utf8"), "");

  const loose = writer(104857600);
  mkdirSync(loose.dir, { recursive: true, mode: 0o700 });
  writeFileSync(join(loose.dir, "logs.jsonl"), "", { mode: 0o644 });
  chmodSync(join(loose.dir, "logs.jsonl"), 0o644);
  assert.equal(loose.log.append("logs", Buffer.from("{}"))?.rule, "mode");
  assert.equal(readFileSync(join(loose.dir, "logs.jsonl"), "utf8"), "");

  const foreign = writer(104857600, { uid: (UID ?? 0) + 1 });
  mkdirSync(foreign.dir, { recursive: true, mode: 0o700 });
  assert.equal(foreign.log.append("logs", Buffer.from("{}"))?.rule, "owner");

  const dirAsFile = writer(104857600);
  mkdirSync(join(dirAsFile.dir, "metrics.jsonl"), { recursive: true, mode: 0o700 });
  assert.ok(dirAsFile.log.append("metrics", Buffer.from("{}")) !== undefined);
  assert.ok(lstatSync(join(dirAsFile.dir, "metrics.jsonl")).isDirectory());
});

test("onceReporter writes the first failure only, naming the directory and rule, never content", () => {
  const lines: string[] = [];
  const report = onceReporter((s) => lines.push(s));
  report({ path: "/s/lotan/telemetry", rule: "symlink" });
  report({ path: "/s/lotan/telemetry", rule: "mode" });
  assert.deepEqual(lines, ["lotan-telemetry: telemetry local log: /s/lotan/telemetry: symlink\n"]);
});

test("the span exporter appends one OTLP JSON trace export request per export", async () => {
  const { log, dir, errors } = writer(104857600);
  const provider = new BasicTracerProvider({ spanProcessors: [new SimpleSpanProcessor(localLogSpanExporter(log))] });
  const tracer = provider.getTracer("t");
  tracer.startSpan("one", {}, ROOT_CONTEXT).end();
  tracer.startSpan("two", {}, ROOT_CONTEXT).end();
  await provider.forceFlush();
  assert.deepEqual(errors, []);
  const lines = readFileSync(join(dir, "traces.jsonl"), "utf8").split("\n");
  assert.equal(lines.pop(), "", "every line ends with a newline");
  assert.equal(lines.length, 2);
  for (const [i, l] of lines.entries()) {
    const req = JSON.parse(l) as { resourceSpans: { scopeSpans: { spans: { name: string; traceId: string; spanId: string }[] }[] }[] };
    const span = req.resourceSpans[0]!.scopeSpans[0]!.spans[0]!;
    assert.equal(span.name, ["one", "two"][i]);
    assert.match(span.traceId, /^[0-9a-f]{32}$/, "OTLP JSON ids are lowercase hex");
    assert.match(span.spanId, /^[0-9a-f]{16}$/);
  }
});
