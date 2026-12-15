import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { MAX_USAGE_ROWS } from "../src/usage.ts";
import type { StepRow, SubagentEntry } from "../src/usage.ts";
import { MAX_USAGE_FILE_BYTES, mergeUsageFiles, writeUsageFileAtomic } from "../src/usage-io.ts";

const tmp = (): string => mkdtempSync(join(tmpdir(), "usage-io-test-"));

const sub = (persona: string, extra: Partial<SubagentEntry> = {}): SubagentEntry => ({
  workflow: "w", step: "s", arm: "", persona, count: 1, complete: true, ...extra,
});
const step = (stepName: string, extra: Partial<StepRow> = {}): StepRow => ({ workflow: "w", step: stepName, arm: "", complete: true, ...extra });
const file = (subagents: SubagentEntry[], steps: StepRow[], extra: Record<string, unknown> = {}): Record<string, unknown> => ({
  persona: "p", input_tokens: 1, subagents, steps, ...extra,
});

test("mergeUsageFiles sums count and every token field per key for subagents and steps; complete only when both were", () => {
  const prev = file(
    [sub("a", { input_tokens: 1, output_tokens: 2, cache_read_tokens: 3, cache_write_tokens: 4, reasoning_tokens: 5 }), sub("b", { input_tokens: 9 })],
    [step("x", { input_tokens: 1, reasoning_tokens: 4 }), step("y", { input_tokens: 2, complete: false })],
    { harness: { name: "old" }, harness_name: "old" },
  );
  const obj = file(
    [sub("a", { count: 2, input_tokens: 10, output_tokens: 20, cache_read_tokens: 30, cache_write_tokens: 40, reasoning_tokens: 50 }), sub("b", { complete: false, cache_read_tokens: 1 })],
    [step("x", { input_tokens: 10, output_tokens: 7 }), step("y", { input_tokens: 20 }), step("z")],
    { harness: { name: "new", version: "2" }, harness_name: "new" },
  );
  const m = mergeUsageFiles(prev, obj);
  assert.equal(m.input_tokens, 2);
  assert.deepEqual(m.harness, { name: "new", version: "2" }, "harness comes from the new object");
  assert.deepEqual(m.subagents, [
    sub("a", { count: 3, input_tokens: 11, output_tokens: 22, cache_read_tokens: 33, cache_write_tokens: 44, reasoning_tokens: 55 }),
    sub("b", { input_tokens: 9, cache_read_tokens: 1, count: 2, complete: false }),
  ]);
  assert.deepEqual(m.steps, [
    step("x", { input_tokens: 11, output_tokens: 7, reasoning_tokens: 4 }),
    step("y", { input_tokens: 22, complete: false }),
    step("z"),
  ]);
  const m2 = mergeUsageFiles({ subagents: [{ workflow: "w", step: "s", arm: "", persona: "old", count: 1 }] }, file([], []));
  assert.deepEqual(m2.subagents, [sub("old", { complete: false })], "an old-format row merges as incomplete");
});

const arms = ["a", "b", "c", "d", "e", "f"];
/** 6 arms x 30 steps of own rows and 200 subagent rows over several workflows. */
function syntheticRun(): Record<string, unknown> {
  const steps: StepRow[] = [];
  for (const arm of arms) {
    for (let i = 0; i < 30; i++) {
      steps.push({
        workflow: `wf-${arm}`, step: `step-${i}`, round: 1, arm, input_tokens: 100 + i, output_tokens: 10, cache_read_tokens: 5, cache_write_tokens: 1, complete: i % 2 === 0,
      });
    }
  }
  const subagents: SubagentEntry[] = [];
  for (let i = 0; i < 200; i++) {
    subagents.push({
      workflow: `wf-${arms[i % arms.length]}`, step: `step-${i % 30}`, arm: arms[i % arms.length]!, persona: `persona-${i}`,
      provider: "anthropic", model: "claude-x", effort: "high", count: 1, input_tokens: 10 + i, output_tokens: 1, complete: true,
    });
  }
  return file(subagents, steps);
}

interface Row {
  workflow: string;
  step: string;
  round?: number;
  arm: string;
  persona?: string;
  count?: number;
  input_tokens?: number;
  complete: boolean;
}
const rowsOf = (o: Record<string, unknown>, k: "steps" | "subagents"): Row[] => o[k] as Row[];

function assertFits(path: string, input: Record<string, unknown>): void {
  assert.ok(statSync(path).size <= MAX_USAGE_FILE_BYTES, `size ${statSync(path).size}`);
  const got = JSON.parse(readFileSync(path, "utf8")) as Record<string, unknown>;
  for (const k of ["steps", "subagents"] as const) {
    const rows = rowsOf(got, k);
    assert.ok(rows.length <= MAX_USAGE_ROWS, `${k}: ${rows.length} rows`);
    const other = rows.filter((r) => r.step === "other" || r.workflow === "other");
    assert.ok(other.length > 0, `${k}: has other rows`);
    assert.ok(other.every((r) => !r.complete), "other rows are incomplete");
    // folding loses no tokens: the sums of all rows equal the sums of the input rows
    const total = (rs: { input_tokens?: number }[]): number => rs.reduce((t, r) => t + (r.input_tokens ?? 0), 0);
    assert.equal(total(rows), total(rowsOf(input, k)), `${k}: token sum`);
    assert.equal(new Set(rows.map((r) => JSON.stringify([r.workflow, r.step, r.round, r.arm, r.persona]))).size, rows.length, `${k}: unique keys`);
  }
  const sc = (o: Record<string, unknown>): number => rowsOf(o, "subagents").reduce((t, r) => t + (r.count ?? 0), 0);
  assert.equal(sc(got), sc(input), "folding keeps the subagent count");
}

test("a multi-arm run written twice stays within the size ceiling and the row bound; other rows sum the folded rows", () => {
  const path = join(tmp(), "usage.json");
  const run = syntheticRun();
  writeUsageFileAtomic(path, run);
  assertFits(path, run);
  writeUsageFileAtomic(path, run);
  const twice = { ...run, subagents: [...(run.subagents as unknown[]), ...(run.subagents as unknown[])] , steps: [...(run.steps as unknown[]), ...(run.steps as unknown[])] };
  assertFits(path, twice);
  assert.deepEqual(readdirSync(join(path, "..")), ["usage.json"]);
});

test("worst-case 128-byte strings still fit by halving the row bound", () => {
  const path = join(tmp(), "usage.json");
  const long = (c: string): string => c.repeat(128);
  const subagents: SubagentEntry[] = [];
  for (let i = 0; i < 300; i++) {
    const tag = String(i).padStart(3, "0");
    subagents.push({
      workflow: `${i % 2}${long("w")}`.slice(0, 128), step: `${tag}${long("s")}`.slice(0, 128), arm: `${tag}${long("a")}`.slice(0, 128),
      persona: `${tag}${long("p")}`.slice(0, 128), provider: long("v"), model: long("m"), effort: long("e"), count: 1, input_tokens: 1, complete: true,
    });
  }
  const steps: StepRow[] = subagents.map((e) => ({ workflow: e.workflow, step: e.step, arm: e.arm, input_tokens: 1, complete: true }));
  const run = file(subagents, steps);
  assert.ok(Buffer.byteLength(JSON.stringify({ ...run, subagents: subagents.slice(0, MAX_USAGE_ROWS), steps: steps.slice(0, MAX_USAGE_ROWS) })) > MAX_USAGE_FILE_BYTES, "fixture honesty: 80 rows do not fit");
  writeUsageFileAtomic(path, run);
  const got = JSON.parse(readFileSync(path, "utf8")) as Record<string, unknown>;
  assert.ok(statSync(path).size <= MAX_USAGE_FILE_BYTES);
  assert.ok(rowsOf(got, "subagents").length < MAX_USAGE_ROWS);
  assert.ok(rowsOf(got, "subagents").length >= 1);
  assert.equal(rowsOf(got, "subagents").reduce((t, r) => t + (r.count ?? 0), 0), 300);
});

test("an existing oversized or unparsable file is replaced by the new object alone", () => {
  const dir = tmp();
  const path = join(dir, "usage.json");
  writeFileSync(path, "x".repeat(MAX_USAGE_FILE_BYTES + 1));
  writeUsageFileAtomic(path, file([sub("a", { input_tokens: 1 })], []));
  assert.deepEqual(rowsOf(JSON.parse(readFileSync(path, "utf8")), "subagents").map((r) => r.input_tokens), [1]);
  writeFileSync(path, "not json");
  writeUsageFileAtomic(path, file([sub("a", { input_tokens: 2 })], []));
  assert.deepEqual(rowsOf(JSON.parse(readFileSync(path, "utf8")), "subagents").map((r) => r.input_tokens), [2]);
});
