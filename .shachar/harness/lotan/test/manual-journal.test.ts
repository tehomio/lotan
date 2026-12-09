import assert from "node:assert/strict";
import { closeSync, mkdtempSync, openSync, readFileSync, readdirSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { ManualJournal } from "../src/manual-journal.ts";
import type { LocalLogError } from "../src/locallog.ts";
import { PositionTracker } from "../src/tracker.ts";
import { RollUp } from "../src/usage.ts";

const oracle = new URL("../../../../internal/baseline/testdata/manual/accepted/research-bare.jsonl", import.meta.url);
const epoch = Date.parse("2026-11-30T10:00:00Z");

function setup() {
  const dir = mkdtempSync(join(tmpdir(), "manual-journal-"));
  closeSync(openSync(join(dir, "shachar"), "wx", 0o700));
  const reports: LocalLogError[] = [];
  const calls: string[] = [];
  const tracker = new PositionTracker();
  const rollup = new RollUp();
  let seq = 0;
  let hex = 0;
  let now = epoch;
  const journal = new ManualJournal({
    now: () => now,
    randomHex: () => (++hex).toString(16).padStart(8, "0"),
    sinkDir: dir,
    run: async (_file, args) => {
      calls.push(args[3]!);
      return { code: 1, stdout: "" };
    },
    env: { PATH: dir },
    localLogReport: (e) => reports.push(e),
    shacharVersion: "0.8.0",
    harnessName: "pi",
    harnessVersion: "1.7.0",
    persona: () => "principal-architect",
    rollup,
  });
  return {
    journal, reports, calls, rollup,
    at(seconds: number) { now = epoch + seconds * 1000; },
    position(phase: string, detail: string) {
      const r = { seq: ++seq, phase, detail, time: now };
      tracker.apply(r);
      journal.position(r, tracker);
    },
    files: () => readdirSync(dir).filter((f) => f.endsWith(".jsonl")).map((f) => join(dir, f)),
  };
}

// Compare recursive key sets and JSON types, not fixture values (which include dummy spawn tokens).
function shape(v: any): unknown {
  if (Array.isArray(v)) return v.map(shape);
  if (v === null) return null;
  return typeof v === "object"
    ? Object.fromEntries(Object.entries(v).map(([k, val]) => [k, shape(val)]))
    : typeof v;
}

function lines(path: string | URL) {
  return readFileSync(path, "utf8").trimEnd().split("\n").map((line) => JSON.parse(line));
}

test("a bare Research journal matches the accepted wire schema and records only observed position metadata", async () => {
  const s = setup();
  const info = { provider: "openai", requestModel: "gpt-x", responseModel: "gpt-x", effort: "high" };
  const chat = (input: number) => s.rollup.addChat({ input, output: 6, cacheRead: 4, cacheWrite: 2, reasoning: 1 }, info,
    { workflow: "research", step: "claim", round: 1 });
  chat(99); // before worker.started; must not reach the segment
  s.journal.observeChat({ ...info, tier: "capable" });
  s.at(3);
  s.position("research.claim", "step=tevel-mol1.claim mol=tevel-mol1 parent= bead= opaque=must-not-be-retained");
  chat(12);
  s.rollup.addChild({ persona: "reviewer", provider: "openai", request_model: "gpt-x", response_model: "openai/gpt-x",
    effort: "medium", input: 2, output: 1, cache_read: 0, cache_write: 0, reasoning: 1,
    total_input: 2, total_output: 1, chat_calls: 1, tool_calls: 0, subagent_calls: 0, complete: true, subagents: [] },
    { workflow: "research", step: "claim", round: 1, arm: "" });
  s.journal.questionStart("unrelated", "bash", epoch + 3500);
  s.journal.questionEnd("unrelated", epoch + 3700);
  s.journal.questionStart("q", "ask_user_question", epoch + 4000);
  s.journal.questionEnd("q", epoch + 5000);
  s.at(6);
  s.position("research.end", "mol=tevel-mol1 parent= step=tevel-mol1.end outcome=completed");
  await s.journal.shutdown();
  const [file] = s.files();
  assert.ok(file);
  assert.match(file, /manual-tevel-mol1-\d+-[a-f0-9]{8}\.jsonl$/);
  assert.equal(statSync(file).mode & 0o777, 0o600);
  const actual = lines(file);
  const expected = lines(oracle);
  assert.deepEqual(actual.map(shape), expected.map(shape));
  assert.deepEqual(actual.map((e) => [e.event, e.actor, e.seq]), expected.map((e) => [e.event, e.actor, e.seq]));
  assert.deepEqual(actual.slice(2, 6).map((e) => e.ts), expected.slice(2, 6).map((e) => e.ts));
  assert.deepEqual(actual.filter((e) => e.event === "worker.phase").map((e) => e.data.line), [1, 2]);
  assert.ok(actual.every((e) => e.run === "manual-tevel-mol1" && e.data.goal_bead === ""));
  assert.equal(actual[6].data.input_tokens, 12);
  assert.ok(!readFileSync(file, "utf8").includes("must-not-be-retained"));
});

test("nested reports and questions stay with their root across a switch; shutdown closes unfinished roots and input", async () => {
  const s = setup();
  s.position("stray.start", "mol=tevel-orphan parent=missing");
  s.position("outside.start", "step=tevel-outside");
  s.position("build.start", "mol=tevel-a step=tevel-a.start bead=tevel-1");
  s.position("review.start", "mol=tevel-nested parent=tevel-a.start");
  s.journal.questionStart("old", "ask_user_question", epoch);
  s.position("research.start", "mol=tevel-b");
  s.at(2);
  s.journal.questionEnd("old", epoch + 2000);
  s.journal.questionStart("pending", "ask_user_question", epoch + 2000);
  s.position("build.end", "mol=tevel-a");
  assert.equal(s.calls.length, 1, "handoff starts at the root end, before shutdown");
  s.at(5);
  await s.journal.shutdown();
  const [a, b] = s.files();
  assert.ok(a && b);
  assert.deepEqual(s.calls, [a, b]);
  const runs = [lines(a), lines(b)];
  for (const [i, events] of runs.entries()) {
    assert.deepEqual(events.map((e) => e.seq), events.map((_, j) => j + 1));
    assert.deepEqual(events.filter((e) => e.data.spawn !== undefined).map((e) => e.event),
      ["run.spawned", "worker.started", "worker.usage", "worker.finished"]);
    assert.equal(new Set(events.flatMap((e) => e.data.spawn ?? [])).size, 1);
    assert.match(events[0].data.spawn, /^[a-f0-9]{8}$/);
    assert.ok(events.every((e) => e.data.goal_bead === (i === 0 ? "tevel-1" : "")));
    const pair = events.filter((e) => e.event.startsWith("input."));
    assert.deepEqual(pair.map((e) => e.event), ["input.requested", "input.answered"]);
    assert.equal(pair[1].ts, new Date(epoch + (i === 0 ? 2000 : 5000)).toISOString().replace(".000Z", "Z"));
  }
  assert.notEqual(runs[0]![0].data.spawn, runs[1]![0].data.spawn);
  assert.deepEqual(runs[0]!.filter((e) => e.event === "worker.phase").map((e) => [e.data.mol, e.data.line]),
    [["tevel-a", 3], ["tevel-nested", 4], ["tevel-a", 6]]);
});

test("no root produces no file or subprocess, and a repeated unsafe root is reported only once", async () => {
  const s = setup();
  s.position("research.claim", "");
  s.journal.questionStart("outside", "ask_user_question", epoch);
  s.journal.questionEnd("outside", epoch);
  assert.deepEqual(s.reports, []);
  s.position("research.claim", "mol=../escape parent=");
  s.position("research.end", "mol=../escape parent=");
  await s.journal.shutdown();
  assert.deepEqual(s.files(), []);
  assert.deepEqual(s.calls, []);
  assert.equal(s.reports.length, 1);
});
