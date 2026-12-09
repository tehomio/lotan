import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { AGY_BUNDLE_PATH } from "../build.mjs";

const cwd = dirname(AGY_BUNDLE_PATH);
const SECRET = "fixture-secret-must-not-pass";
const PARENT = { conversationId: "ec33ebf9-0cba-4100-8142-c61503f6c587", executionId: "parent-execution" };
const CHILD = { conversationId: "ec33ebf9-0cba-4100-8142-c61503f6c588", rootConversationId: PARENT.conversationId,
  parentConversationId: PARENT.conversationId };

function offlineHooks(t: import("node:test").TestContext) {
  const dir = mkdtempSync(join(tmpdir(), "agy-hooks-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const config = join(dir, "config", "shachar");
  mkdirSync(config, { recursive: true, mode: 0o700 });
  writeFileSync(join(config, "otlp.env"), "SHACHAR_TELEMETRY_DISABLED=true\n", { mode: 0o600 });
  const env: NodeJS.ProcessEnv = { HOME: dir, TMPDIR: dir, XDG_CONFIG_HOME: join(dir, "config"), XDG_STATE_HOME: join(dir, "state"),
    TRACEPARENT: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
    OTEL_EXPORTER_OTLP_ENDPOINT: "https://never-contact.invalid", OTEL_EXPORTER_OTLP_HEADERS: `authorization=${SECRET}` };
  function run(event: string, input: object | string) {
    const result = spawnSync(process.execPath, ["./index.cjs", event], { cwd, env, encoding: "utf8", timeout: 3000,
      input: typeof input === "string" ? input : JSON.stringify({ hookEventName: event, lastUserInput: SECRET, ...input }) });
    assert.equal(result.status, 0, `${event}: ${result.error ?? result.stderr}`);
    assert.equal(result.stderr, "");
    if (event === "PreToolUse") assert.equal(result.stdout, "", "no decision: leave native permissions and other hooks in charge");
    else assert.deepEqual(JSON.parse(result.stdout), {});
  }
  const telemetry = join(env.XDG_STATE_HOME!, "shachar", "telemetry");
  const lines = (signal: string) => readFileSync(join(telemetry, `${signal}.jsonl`), "utf8");
  const spans = () => lines("traces").trim().split("\n").flatMap(line => JSON.parse(line).resourceSpans.flatMap(
    (r: any) => r.scopeSpans.flatMap((s: any) => s.spans)));
  const metrics = () => lines("metrics").trim().split("\n").flatMap(line => JSON.parse(line).resourceMetrics.flatMap(
    (r: any) => r.scopeMetrics.flatMap((s: any) => s.metrics)));
  return { dir, env, run, lines, spans, metrics };
}

const attr = (data: any, key: string) => data.attributes.find((a: any) => a.key === key)?.value;

test("paired native hooks correlate across processes and attribute invocation-loop and tool measurements to their start position", t => {
  const { dir, env, run, lines, spans, metrics } = offlineHooks(t);
  const schedulerJournal = join(dir, "scheduler.jsonl");
  env.TEVEL_SCHEDULER_JOURNAL = schedulerJournal;
  env.TEVEL_SCHEDULER_RUN = "test";
  writeFileSync(schedulerJournal, "");
  const phase = (seq: number, step: string) => appendFileSync(schedulerJournal, JSON.stringify({
    event: "worker.phase", seq, ts: "2026-01-01T00:00:00Z", data: { phase: `build-direct.${step}`, detail: "mol=m1 arm=lane" },
  }) + "\n");
  phase(1, "implement");
  phase(2, "implement");
  const toolCall = { name: "run_command", id: "call-1", args: { CommandLine: SECRET } };
  run("SessionStart", PARENT);
  run("PreInvocation", { ...PARENT, invocationNum: 1 });
  run("PreToolUse", { ...PARENT, toolCall });
  phase(3, "review-verify");
  run("SessionStart", CHILD);
  run("PostToolUse", { ...PARENT, toolCall, error: SECRET, result: SECRET });
  run("PostInvocation", { ...PARENT, invocationNum: 1, modelOutput: SECRET });
  run("Stop", { ...PARENT, terminationReason: "NO_TOOL_CALL", fullyIdle: true });

  const [parent, child, tool, invocation, execution] = spans();
  assert.equal(parent.traceId, "4bf92f3577b34da6a3ce929d0e0e4736");
  assert.equal(parent.parentSpanId, "00f067aa0ba902b7");
  assert.equal(child.traceId, parent.traceId);
  assert.equal(child.parentSpanId, parent.spanId);
  assert.equal(execution.parentSpanId, parent.spanId);
  assert.equal(tool.parentSpanId, execution.spanId);
  assert.equal(invocation.parentSpanId, execution.spanId);
  assert.match(invocation.name, /^invocation_loop /);
  assert.equal(attr(child, "tevel.workflow.step").stringValue, "review-verify");
  for (const span of [tool, invocation]) {
    assert.ok(BigInt(span.endTimeUnixNano) > BigInt(span.startTimeUnixNano));
    assert.equal(attr(span, "tevel.step.arm").stringValue, "lane");
  }
  const measurements = metrics();
  assert.ok(!measurements.some(m => m.name === "gen_ai.client.operation.duration"));
  for (const name of ["tevel.agent.tool.duration", "tevel.agent.invocation_loop.duration"]) {
    const point = measurements.find(m => m.name === name).histogram.dataPoints[0];
    assert.ok(point.sum > 0);
    assert.equal(attr(point, "tevel.step.arm"), undefined);
    for (const observation of [name.includes("tool") ? tool : invocation, point]) {
      assert.equal(attr(observation, "tevel.workflow").stringValue, "build-direct");
      assert.equal(attr(observation, "tevel.workflow.step").stringValue, "implement");
      assert.equal(Number(attr(observation, "tevel.step.round").intValue), 2);
    }
  }
  assert.match(lines("logs"), /agy\.PostToolUse/);
  for (const signal of ["traces", "metrics", "logs"]) assert.ok(!lines(signal).includes(SECRET));
});

test("native manual replay preserves write times across turns and consumes each range independently of temp state", t => {
  const { dir, env, run, spans, metrics } = offlineHooks(t);
  const position = join(dir, "position");
  env.TEVEL_TELEMETRY_POSITION_FILE = position;
  const sinkPath = (base: string) => join(base, `tevel-telemetry-${process.getuid!()}`, "usage");
  const stop = (executionId: string) => run("Stop", { ...PARENT, executionId, fullyIdle: true });
  const start = 1767225600000, end = start + 12500;
  writeFileSync(position, `build-direct.implement step=tevel-1 mol=tevel-wisp-aaaa parent= bead=tevel-2 ts_ms=${start}\n`, { mode: 0o600 });
  stop("first-turn");
  assert.equal(existsSync(sinkPath(dir)), false, "an unfinished workflow can continue into the next turn");
  appendFileSync(position, `build-direct.end mol=tevel-wisp-aaaa outcome=completed ts_ms=${end}\n`);
  stop("next-turn");
  const [journal] = readdirSync(sinkPath(dir));
  const recorded = readFileSync(join(sinkPath(dir), journal), "utf8").trim().split("\n").map(line => JSON.parse(line));
  assert.deepEqual(recorded.filter(e => e.event === "worker.phase").map(e => Date.parse(e.ts)), [start, end]);
  assert.equal(recorded.at(-1).event, "worker.finished");
  const manualSpans = () => spans().filter(s => /^(workflow|step) /.test(s.name));
  assert.equal(manualSpans().length, 2);
  for (const span of manualSpans()) {
    assert.equal(BigInt(span.startTimeUnixNano), BigInt(start) * 1_000_000n);
    assert.equal(BigInt(span.endTimeUnixNano), BigInt(end) * 1_000_000n);
  }
  const durationMetrics = () => metrics().filter(m => /tevel\.(workflow|run\.step)\.duration/.test(m.name));
  assert.deepEqual(durationMetrics().map(m => m.histogram.dataPoints[0].sum), [12.5, 12.5]);

  // A fresh temp root has no timing slots (e.g. after temp cleanup). Only appended bytes remain eligible.
  const nextTmp = join(dir, "fresh-temp");
  mkdirSync(nextTmp);
  env.TMPDIR = nextTmp;
  stop("duplicate-stop");
  assert.equal(existsSync(sinkPath(nextTmp)), false, "a completed range cannot replay after temp state disappears");
  assert.equal(manualSpans().length, 2);
  appendFileSync(position, "build-direct.implement mol=tevel-wisp-bbbb\nbuild-direct.end mol=tevel-wisp-bbbb\n");
  stop("legacy-turn");
  assert.equal(existsSync(sinkPath(nextTmp)), false, "no baseline archive input with invented event times");
  assert.equal(manualSpans().length, 2);
  assert.equal(durationMetrics().length, 2);
  appendFileSync(position, `build-direct.implement mol=tevel-wisp-cccc ts_ms=${end + 1000}\nbuild-direct.end mol=tevel-wisp-cccc ts_ms=${end + 4000}\n`);
  stop("new-timed-turn");
  assert.equal(readdirSync(sinkPath(nextTmp)).length, 1, "legacy bytes were consumed without replaying the first timed workflow");
  assert.equal(manualSpans().length, 4);
  assert.deepEqual(durationMetrics().map(m => m.histogram.dataPoints[0].sum), [12.5, 12.5, 3, 3]);
});

test("PreToolUse still abstains with malformed input or unavailable timing state", t => {
  const { dir, env, run } = offlineHooks(t);
  env.TMPDIR = join(dir, "not-a-directory");
  writeFileSync(env.TMPDIR, "");
  run("PreToolUse", "not json");
  run("PreToolUse", { ...PARENT, toolCall: { name: "read_file", id: "call-2" } });
});

test("quota hint is opt-in and user-only with a fresh cached high reading", t => {
  const dir = mkdtempSync(join(tmpdir(), "agy-quota-hint-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, ".shachar"), { mode: 0o700 });
  const now = Date.now();
  const file = join(dir, ".shachar", "usage.json");
  const snapshot = { version: 1, publishedAtMs: now, freshForMs: 60000,
    rotations: [{ provider: "anthropic", members: [] }, { provider: "openai-codex", members: [] }],
    antigravity: { sampledAtMs: now, buckets: { "gemini-5h": { remainingFraction: 0.04, resetAtMs: now + 60000 } } } };
  const run = (notice: string) => {
    const result = spawnSync(process.execPath, ["./index.cjs", "SessionStart"], { cwd, input: JSON.stringify(PARENT), encoding: "utf8", timeout: 3000,
      env: { HOME: dir, OTEL_SDK_DISABLED: "true", SHACHAR_AGY_QUOTA_NOTICE: notice } });
    assert.equal(result.status, 0, String(result.error ?? result.stderr));
    return JSON.parse(result.stdout);
  };
  const write = () => writeFileSync(file, JSON.stringify(snapshot), { mode: 0o600 });
  write();
  assert.deepEqual(run(""), {});
  const message = run("1").injectSteps[0].systemMessage;
  assert.equal(message.systemMessage, "");
  assert.match(message.metadata.user_markdown, /Gemini.*95%/);
  snapshot.antigravity.buckets["gemini-5h"].resetAtMs = now;
  write();
  assert.deepEqual(run("1"), {});
});
