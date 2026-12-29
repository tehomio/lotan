import test from "node:test";
import assert from "node:assert/strict";
import { appendFileSync, chmodSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { MAX_USAGE_ROWS, RollUp, boundRows, degradedChildren, mergeRow, normalizeUsage, parseSinkLine, parseSubagents, reportedTokenFields } from "../src/usage.ts";
import { appendSinkLine, isOwnSinkPath, readSinkSince, sinkDir, writeUsageFileAtomic } from "../src/usage-io.ts";
import type { SinkLine, SpawnKey, StepRow, SubagentEntry, TokenUsage } from "../src/usage.ts";

const tmp = (): string => mkdtempSync(join(tmpdir(), "usage-test-"));
const spawn: SpawnKey = { workflow: "w", step: "s", arm: "" };
const tok = (input: number, output: number): TokenUsage => ({ input, output, cacheRead: 0, cacheWrite: 0, reasoning: 0 });

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Token semantics (R4)
test("normalizeUsage: provider-shaped pi-ai usages for the same usage are identical", () => {
  // pi-ai reports input as non-cached tokens for every provider.
  const anthropic = { input: 100, output: 20, cacheRead: 300, cacheWrite: 40, totalTokens: 460, cost: { total: 1 } };
  const openai = { input: 100, output: 20, cacheRead: 300, cacheWrite: 40, reasoning: undefined, totalTokens: 460 };
  assert.deepEqual(normalizeUsage(anthropic), normalizeUsage(openai));
  assert.deepEqual(normalizeUsage(anthropic), { input: 100, output: 20, cacheRead: 300, cacheWrite: 40, reasoning: 0 });
});

test("normalizeUsage clamps negative, NaN, infinite, non-number and truncates floats", () => {
  const n = normalizeUsage({ input: -5, output: NaN, cacheRead: 7.9, cacheWrite: "3", reasoning: Infinity });
  assert.deepEqual(n, { input: 0, output: 0, cacheRead: 7, cacheWrite: 0, reasoning: 0 });
  assert.deepEqual(normalizeUsage(null), tok(0, 0));
  assert.deepEqual(normalizeUsage(undefined), tok(0, 0));
});

test("RollUp: two children each with one grandchild sum to all five agents", () => {
  const own = [10, 20, 30, 40, 50];
  const mk = (i: number): RollUp => {
    const r = new RollUp();
    r.addChat(tok(own[i]!, own[i]! * 2), { provider: "p" });
    return r;
  };
  const root = mk(0);
  const lines: SinkLine[] = [];
  for (const [c, g] of [[1, 3], [2, 4]] as const) {
    const child = mk(c);
    child.addChild(mk(g).toSinkLine("grand"), spawn);
    lines.push(child.toSinkLine("child"));
  }
  for (const l of lines) root.addChild(l, spawn);
  const sum = own.reduce((a, b) => a + b, 0);
  assert.equal(root.totalInput(), sum);
  assert.equal(root.totalOutput(), sum * 2);
  assert.equal(root.subagentCalls, 2);
  assert.equal(root.own().input, 10);
  const subs = root.subagents();
  assert.equal(subs.find((e) => e.persona === "child")?.count, 2);
  assert.equal(subs.find((e) => e.persona === "grand")?.count, 2);
});

test("RollUp: addChat keeps last defined info; addDegraded and addToolCall", () => {
  const r = new RollUp();
  r.addChat(tok(1, 1), { provider: "a", requestModel: "m1", effort: "high" });
  r.addChat(tok(1, 1), { responseModel: "m2" });
  r.addToolCall();
  r.addDegraded({ agent: "x", usage: tok(5, 6), turns: 1, toolCalls: 0, outcome: "ok" }, { ...spawn, round: 2 });
  const sl = r.toSinkLine("me");
  assert.equal(sl.provider, "a");
  assert.equal(sl.request_model, "m1");
  assert.equal(sl.response_model, "m2");
  assert.equal(sl.effort, "high");
  assert.equal(sl.chat_calls, 2);
  assert.equal(sl.tool_calls, 1);
  assert.equal(sl.total_input, 7);
  assert.equal(sl.total_output, 8);
  assert.deepEqual(sl.subagents, [
    {
      workflow: "w", step: "s", round: 2, arm: "", persona: "x", count: 1,
      input_tokens: 5, output_tokens: 6, cache_read_tokens: 0, cache_write_tokens: 0, complete: false,
    },
  ]);
});

test("sink: append, partial trailing line, over-long line, invalid lines, missing file", () => {
  const dir = tmp();
  const path = join(dir, "sink.jsonl");
  assert.deepEqual(readSinkSince(path, 0), { lines: [], offset: 0, skipping: false });
  const a = new RollUp();
  a.addChat(tok(3, 4), {});
  appendSinkLine(path, a.toSinkLine("a"));
  appendFileSync(path, "x".repeat(70000) + "\n");
  appendFileSync(path, "not json\n");
  appendFileSync(path, JSON.stringify(a.toSinkLine("b")).slice(0, 20));
  const r1 = readSinkSince(path, 0);
  assert.deepEqual(r1.lines.map((l) => l.persona), ["a"]);
  const partialStart = readFileSync(path).length - 20;
  assert.equal(r1.offset, partialStart);
  appendFileSync(path, JSON.stringify(a.toSinkLine("b")).slice(20) + "\n");
  const r2 = readSinkSince(path, r1.offset);
  assert.deepEqual(r2.lines.map((l) => l.persona), ["b"]);
  assert.equal(r2.offset, readFileSync(path).length);
  assert.deepEqual(readSinkSince(path, r2.offset).lines, []);
});

test("sink: an over-long partial line is skipped (offset advances) and its rest dropped on the next read", () => {
  const path = join(tmp(), "sink.jsonl");
  const a = new RollUp();
  a.addChat(tok(3, 4), {});
  const valid = JSON.stringify(a.toSinkLine("ok")) + "\n";
  // a VALID sink line padded past the 64 KiB line cap, arriving in two writes
  const long = JSON.stringify({ ...a.toSinkLine("long"), pad: "p".repeat(100 * 1024) }) + "\n";
  writeFileSync(path, long.slice(0, 80 * 1024));
  const r1 = readSinkSince(path, 0);
  assert.deepEqual(r1.lines, []);
  assert.equal(r1.offset, 80 * 1024, "the over-long partial is not re-read on every drain");
  assert.equal(r1.skipping, true);
  appendFileSync(path, long.slice(80 * 1024) + valid);
  const r2 = readSinkSince(path, r1.offset, r1.skipping);
  assert.deepEqual(r2.lines.map((l) => l.persona), ["ok"]);
  assert.equal(r2.offset, readFileSync(path).length);
  assert.equal(r2.skipping, false);
});

test("sink: one read takes at most 1 MiB; the rest arrives on the next reads, nothing lost", () => {
  const path = join(tmp(), "sink.jsonl");
  const a = new RollUp();
  a.addChat(tok(1, 1), {});
  const line = JSON.stringify({ ...a.toSinkLine("x"), pad: "q".repeat(1000) }) + "\n";
  const n = 3000; // ~3.3 MB
  writeFileSync(path, line.repeat(n));
  let st = readSinkSince(path, 0);
  assert.ok(st.offset <= 1024 * 1024, `first read consumed ${st.offset} bytes`);
  let got = st.lines.length;
  for (let i = 0; i < 5 && st.offset < readFileSync(path).length; i++) {
    st = readSinkSince(path, st.offset, st.skipping);
    got += st.lines.length;
  }
  assert.equal(got, n);
});

test("sink: appendSinkLine never follows a symlink planted at the sink path; creates 0600", () => {
  const dir = tmp();
  const victim = join(dir, "VICTIM");
  writeFileSync(victim, "precious\n");
  const link = join(dir, "0123456789abcdef.jsonl");
  symlinkSync(victim, link);
  appendSinkLine(link, new RollUp().toSinkLine("evil"));
  assert.equal(readFileSync(victim, "utf8"), "precious\n");
  const fresh = join(dir, "fedcba9876543210.jsonl");
  appendSinkLine(fresh, new RollUp().toSinkLine("a"));
  appendSinkLine(fresh, new RollUp().toSinkLine("b"));
  assert.equal(statSync(fresh).mode & 0o777, 0o600);
  assert.deepEqual(readSinkSince(fresh, 0).lines.map((l) => l.persona), ["a", "b"]);
});

test("isOwnSinkPath accepts only a generated name directly inside the computed sink directory", () => {
  const state = "/s/state";
  const own = join(state, "telemetry", "usage", "0123456789abcdef.jsonl");
  assert.equal(isOwnSinkPath(own, state, "/tmp", 1), true);
  const tmpOwn = join("/tmp", "lotan-telemetry-1", "usage", "0123456789abcdef.jsonl");
  assert.equal(isOwnSinkPath(tmpOwn, undefined, "/tmp", 1), true);
  for (const bad of [
    "/tmp/secprobe/VICTIM",
    join(state, "telemetry", "usage", "VICTIM"),
    join(state, "telemetry", "usage", "0123456789ABCDEF.jsonl"),
    join(state, "telemetry", "usage", "0123456789abcde.jsonl"),
    join(state, "telemetry", "usage", "0123456789abcdef.jsonl.x"),
    join(state, "telemetry", "usage", "sub", "0123456789abcdef.jsonl"),
    `${state}/telemetry/usage/../../../../tmp/0123456789abcdef.jsonl`,
    tmpOwn, // the temp layout while a state dir is in force
  ]) {
    assert.equal(isOwnSinkPath(bad, state, "/tmp", 1), false, bad);
  }
  assert.equal(isOwnSinkPath(join("/tmp", "lotan-telemetry-2", "usage", "0123456789abcdef.jsonl"), undefined, "/tmp", 1), false);
});

test("parseSinkLine sanitizes", () => {
  assert.equal(parseSinkLine("[1]"), null);
  assert.equal(parseSinkLine("nope"), null);
  const l = parseSinkLine(
    JSON.stringify({
      persona: "p".repeat(129),
      input: -1,
      output: 2.5,
      total_input: 9,
      subagents: [
        { workflow: "w", step: "s", arm: "", persona: "q", count: 2, round: 1 },
        { workflow: "w", step: "s", arm: "", persona: "q", count: 0 },
        { workflow: "w", step: "s", arm: "", persona: "q", count: 1, round: 0 },
        { workflow: 1, step: "s", arm: "", persona: "q", count: 1 },
      ],
    }),
  );
  assert.equal(l?.persona, "");
  assert.equal(l?.input, 0);
  assert.equal(l?.output, 0);
  assert.equal(l?.total_input, 9);
  assert.deepEqual(l?.subagents, [{ workflow: "w", step: "s", round: 1, arm: "", persona: "q", count: 2, complete: false }]);
  assert.deepEqual(parseSinkLine(JSON.stringify({ subagents: "x" }))?.subagents, []);
});

test("sinkDir builds the stateDir or tmpdir layout and returns null on failure", () => {
  const dir = tmp();
  assert.equal(sinkDir(dir, "/unused", 1), join(dir, "telemetry", "usage"));
  // the temp-dir layout is owner-checked, so it is exercised with the real uid (see the test below)
  const uid = process.getuid?.();
  assert.equal(sinkDir(undefined, dir, uid), join(dir, `lotan-telemetry-${uid ?? "user"}`, "usage"));
  assert.equal(sinkDir(undefined, dir, undefined), join(dir, "lotan-telemetry-user", "usage"));
  const file = join(dir, "file");
  writeFileSync(file, "");
  assert.equal(sinkDir(join(file, "sub"), dir, 1), null);
});

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Worker usage summary fields (R6)
test("usage file has exactly the R6 key set and omits undefined optionals", () => {
  const r = new RollUp();
  r.addChat(tok(1, 2), { provider: "p", requestModel: "rm", responseModel: "sm", effort: "low" });
  const full = r.toUsageFile("per", "pi", "1.2.3");
  assert.deepEqual(Object.keys(full).sort(), [
    "cache_read_tokens", "cache_write_tokens", "chat_calls", "effort", "harness", "harness_name", "harness_version",
    "input_tokens", "output_tokens", "persona", "provider", "reasoning_tokens", "request_model",
    "response_model", "steps", "subagent_calls", "subagents", "tool_calls", "total_input_tokens", "total_output_tokens",
  ]);
  assert.equal("spawn" in full, false);
  const bare = new RollUp().toUsageFile("per", "pi");
  assert.deepEqual(Object.keys(bare).sort(), [
    "cache_read_tokens", "cache_write_tokens", "chat_calls", "harness", "harness_name", "input_tokens", "output_tokens",
    "persona", "reasoning_tokens", "steps", "subagent_calls", "subagents", "tool_calls", "total_input_tokens",
    "total_output_tokens",
  ]);
});

test("writeUsageFileAtomic leaves no temp file and merges with an existing file", () => {
  const dir = tmp();
  const path = join(dir, "usage.json");
  const mk = (i: number): Record<string, unknown> => {
    const r = new RollUp();
    r.addChat(tok(i, i * 2), { provider: i === 1 ? "first" : undefined });
    r.addDegraded({ agent: "x", usage: tok(i, 0), turns: 0, toolCalls: 0, outcome: "ok" }, spawn);
    return r.toUsageFile("per", "pi", "v");
  };
  writeUsageFileAtomic(path, mk(1));
  assert.deepEqual(readdirSync(dir), ["usage.json"]);
  writeUsageFileAtomic(path, mk(3));
  assert.deepEqual(readdirSync(dir), ["usage.json"]);
  const got = JSON.parse(readFileSync(path, "utf8"));
  assert.equal(got.input_tokens, 4);
  assert.equal(got.output_tokens, 8);
  assert.equal(got.total_input_tokens, 8);
  assert.equal(got.chat_calls, 2);
  assert.equal(got.subagent_calls, 2);
  assert.equal(got.provider, "first");
  assert.deepEqual(got.subagents, [
    {
      workflow: "w", step: "s", arm: "", persona: "x", count: 2,
      input_tokens: 4, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, complete: false,
    },
  ]);
});

test("writeUsageFileAtomic overwrites a corrupt file and swallows errors", () => {
  const dir = tmp();
  const path = join(dir, "usage.json");
  writeFileSync(path, "garbage");
  writeUsageFileAtomic(path, new RollUp().toUsageFile("p", "pi"));
  assert.equal(JSON.parse(readFileSync(path, "utf8")).persona, "p");
  writeUsageFileAtomic(join(dir, "missing", "u.json"), { a: 1 });
  assert.deepEqual(readdirSync(dir), ["usage.json"]);
});

test("degradedChildren: foreground-shaped details", () => {
  const details = {
    results: [
      { agent: "worker", exitCode: 0, model: "m", requestedModel: "rm", thinking: "high",
        usage: { input: 10, output: 5, cacheRead: 2, cacheWrite: 1, cost: 0.1, turns: 3 }, toolCalls: [{}, {}] },
      { agent: "a".repeat(200), exitCode: 1, usage: {} },
      { agent: "scout", exitCode: 0, interrupted: true },
      { exitCode: 0 },
      "junk",
    ],
  };
  const got = degradedChildren(details);
  assert.equal(got.length, 3);
  assert.deepEqual(got[0], {
    agent: "worker", usage: { input: 10, output: 5, cacheRead: 2, cacheWrite: 1, reasoning: 0 }, turns: 3,
    model: "m", requestedModel: "rm", thinking: "high", toolCalls: 2, outcome: "ok",
  });
  assert.equal(got[1]!.agent, "subagent");
  assert.equal(got[1]!.outcome, "error");
  assert.equal(got[1]!.turns, 0);
  assert.equal(got[2]!.outcome, "interrupted");
});

test("degradedChildren: background launch and non-objects yield none", () => {
  assert.deepEqual(degradedChildren({ asyncId: "x", results: [] }), []);
  assert.deepEqual(degradedChildren(null), []);
  assert.deepEqual(degradedChildren({ results: "no" }), []);
});

test("sinkDir under the temp dir refuses a symlinked or foreign-owned per-user dir and tightens a loose one", () => {
  const uid = process.getuid?.();
  if (uid === undefined) return;
  // symlinked per-user dir (pre-planted in the shared temp dir)
  const a = tmp();
  const target = join(a, "target");
  mkdirSync(target);
  symlinkSync(target, join(a, `lotan-telemetry-${uid}`));
  assert.equal(sinkDir(undefined, a, uid), null);
  assert.deepEqual(readdirSync(target), [], "nothing is created through the symlink");
  // symlinked usage dir inside a genuine per-user dir
  const b = tmp();
  mkdirSync(join(b, `lotan-telemetry-${uid}`), { mode: 0o700 });
  symlinkSync(target, join(b, `lotan-telemetry-${uid}`, "usage"));
  assert.equal(sinkDir(undefined, b, uid), null);
  // a directory owned by someone else (here: a uid that is not ours)
  assert.equal(sinkDir(undefined, tmp(), uid + 1), null);
  // a pre-existing 0755 per-user dir is chmodded to 0700
  const c = tmp();
  const user = join(c, `lotan-telemetry-${uid}`);
  mkdirSync(user, { mode: 0o755 });
  chmodSync(user, 0o755);
  assert.equal(sinkDir(undefined, c, uid), join(user, "usage"));
  assert.equal(statSync(user).mode & 0o777, 0o700);
  assert.equal(statSync(join(user, "usage")).mode & 0o777, 0o700);
});

// ---- per-position own usage, per-subagent tokens, merge, bound, segments ----

const full = (input: number, output: number, reasoning = 1): TokenUsage => ({ input, output, cacheRead: 2, cacheWrite: 3, reasoning });
const ALL_FIELDS = new Set(["input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens"] as const);
const NO_REASONING = new Set(["input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"] as const);
const impl = { workflow: "build", step: "impl", round: 1, arm: "a" };
const verify = { workflow: "build", step: "verify", round: 1 };

test("reportedTokenFields: only finite non-negative numbers under the keys normalizeUsage reads", () => {
  assert.deepEqual([...reportedTokenFields({ input: 0, output: 1, cacheRead: 2, cacheWrite: 3, reasoning: 4 })].sort(), [...ALL_FIELDS].sort());
  assert.deepEqual(
    [...reportedTokenFields({ input: -1, output: NaN, cacheRead: "3", cacheWrite: Infinity, reasoning: undefined })],
    [],
  );
  assert.deepEqual([...reportedTokenFields({ input: 5 })], ["input_tokens"]);
  assert.deepEqual([...reportedTokenFields(null)], []);
});

test("steps: own turns group per position; a turn without a position lands on the empty key", () => {
  const r = new RollUp();
  r.addChat(full(10, 1), {}, impl, ALL_FIELDS);
  r.addChat(full(20, 2), {}, impl, ALL_FIELDS);
  r.addChat(full(5, 5), {}, verify, ALL_FIELDS);
  r.addChat(full(7, 7), {});
  const steps = r.steps();
  assert.deepEqual(steps[0], {
    workflow: "build", step: "impl", round: 1, arm: "a",
    input_tokens: 30, output_tokens: 3, cache_read_tokens: 4, cache_write_tokens: 6, reasoning_tokens: 2, complete: true,
  });
  assert.deepEqual(steps[1], {
    workflow: "build", step: "verify", round: 1, arm: "",
    input_tokens: 5, output_tokens: 5, cache_read_tokens: 2, cache_write_tokens: 3, reasoning_tokens: 1, complete: true,
  });
  assert.deepEqual(steps[2], {
    workflow: "", step: "", arm: "",
    input_tokens: 7, output_tokens: 7, cache_read_tokens: 2, cache_write_tokens: 3, reasoning_tokens: 1, complete: true,
  });
  assert.equal(steps.length, 3);
  assert.equal(r.own().input, 42, "session totals are unchanged");
  assert.equal(r.chatCalls, 4);
});

test("steps: a turn lacking reasoning makes the row incomplete; reasoning sums only over reporting turns; an unreported field stays absent", () => {
  const r = new RollUp();
  r.addChat(full(10, 1, 4), {}, impl, ALL_FIELDS);
  r.addChat(full(20, 2, 0), {}, impl, NO_REASONING);
  r.addChat(full(5, 5, 0), {}, verify, new Set(["input_tokens", "output_tokens"] as const));
  const [a, b] = r.steps() as [StepRow, StepRow];
  assert.equal(a.complete, false);
  assert.equal(a.reasoning_tokens, 4, "the non-reporting turn adds nothing");
  assert.equal(a.input_tokens, 30);
  assert.equal(b.complete, false);
  assert.equal(b.input_tokens, 5);
  assert.equal("cache_read_tokens" in b, false, "a field no turn reported stays absent");
  assert.equal("reasoning_tokens" in b, false);
  assert.equal(r.toSinkLine("p").complete, false);
  const ok = new RollUp();
  ok.addChat(full(1, 1), {});
  assert.equal(ok.toSinkLine("p").complete, true, "no reported set: every field counts as reported");
});

test("subagents group by provider, model and effort as well as persona", () => {
  const r = new RollUp();
  const kid = (model: string, effort: string, provider = "p"): SinkLine => ({
    ...new RollUp().toSinkLine("kid"), provider, response_model: model, request_model: "req", effort, input: 1, output: 1, complete: true,
  });
  r.addChild(kid("m1", "low"), spawn);
  r.addChild(kid("m1", "low"), spawn);
  r.addChild(kid("m2", "low"), spawn);
  r.addChild(kid("m1", "high"), spawn);
  r.addChild(kid("m1", "low", "q"), spawn);
  r.addChild({ ...kid("", ""), response_model: "" }, spawn);
  const subs = r.subagents();
  assert.equal(subs.length, 5);
  assert.equal(subs[0]!.count, 2);
  assert.equal(subs[0]!.input_tokens, 2);
  assert.equal(subs[0]!.model, "m1");
  assert.deepEqual(subs.map((e) => [e.provider, e.model, e.effort]), [["p", "m1", "low"], ["p", "m2", "low"], ["p", "m1", "high"], ["q", "m1", "low"], ["p", "req", undefined]]);
  assert.equal(subs.at(-1)!.model, "req", "the request model stands in for a missing response model");
  assert.equal("effort" in subs.at(-1)!, false, "an empty string is an omitted field");
});

test("mergeRow sums counts and tokens, ANDs complete; absent stays absent only when absent on both", () => {
  const base = { workflow: "w", step: "s", arm: "", persona: "p" };
  const a: SubagentEntry = { ...base, count: 1, input_tokens: 5, reasoning_tokens: 0, complete: true };
  const b: SubagentEntry = { ...base, count: 2, input_tokens: 7, output_tokens: 3, complete: true };
  assert.deepEqual(mergeRow(a, b), { ...base, count: 3, input_tokens: 12, output_tokens: 3, reasoning_tokens: 0, complete: true });
  assert.deepEqual(mergeRow(a, { ...b, complete: false }).complete, false);
  const m = mergeRow<StepRow>({ workflow: "w", step: "s", arm: "", complete: true }, { workflow: "w", step: "s", arm: "", complete: true });
  assert.deepEqual(m, { workflow: "w", step: "s", arm: "", complete: true });
  assert.equal("input_tokens" in m, false);
  assert.equal(mergeRow({ ...m, input_tokens: 0 }, m).input_tokens, 0, "zero reported is not absent");
});

test("parseSubagents: an old-format entry still parses, as incomplete; wrong-typed fields are dropped and mark it incomplete", () => {
  const old = { workflow: "w", step: "s", round: 1, arm: "", persona: "q", count: 2 };
  assert.deepEqual(parseSubagents([old]), [{ ...old, complete: false }]);
  const good = { ...old, provider: "p", model: "m", effort: "", input_tokens: 4, complete: true };
  assert.deepEqual(parseSubagents([good]), [{ workflow: "w", step: "s", round: 1, arm: "", persona: "q", provider: "p", model: "m", count: 2, input_tokens: 4, complete: true }]);
  const bad = parseSubagents([{ ...good, provider: 5, model: "m".repeat(129), input_tokens: 1.5, output_tokens: -1, reasoning_tokens: "2", cache_read_tokens: 3 }])[0]!;
  assert.deepEqual(bad, { workflow: "w", step: "s", round: 1, arm: "", persona: "q", count: 2, cache_read_tokens: 3, complete: false });
  assert.equal(parseSubagents([{ ...old, complete: "yes" }])[0]!.complete, false);
  assert.equal(parseSinkLine(JSON.stringify({ complete: true }))?.complete, true);
  assert.equal(parseSinkLine(JSON.stringify({ complete: "true" }))?.complete, false);
  assert.equal(parseSinkLine("{}")?.complete, false);
});

test("toUsageFile carries a harness object with an optional version", () => {
  assert.deepEqual(new RollUp().toUsageFile("p", "pi", "1.0").harness, { name: "pi", version: "1.0" });
  assert.deepEqual(new RollUp().toUsageFile("p", "pi").harness, { name: "pi" });
});

test("segments: a segment sees only what was added while it was open; several may be open; an unknown id is undefined", () => {
  const r = new RollUp();
  r.addChat(full(1, 1), {}, impl, ALL_FIELDS);
  r.openSegment("one");
  r.addChat(full(10, 1), {}, impl, ALL_FIELDS);
  r.openSegment("two");
  r.openSegment("one"); // already open: a no-op, nothing is reset
  r.addToolCall();
  r.addDegraded({ agent: "x", usage: tok(4, 4), turns: 1, toolCalls: 0, outcome: "ok" }, spawn);
  r.addChild({ ...new RollUp().toSinkLine("kid"), input: 6, total_input: 6 }, spawn);
  const two = r.closeSegment("two", "per", "pi", "v")!;
  assert.equal(two.chat_calls, 0);
  assert.equal(two.tool_calls, 1);
  assert.equal(two.subagent_calls, 2);
  assert.equal(two.total_input_tokens, 10);
  assert.deepEqual(two.steps, []);
  r.addChat(full(100, 1), {}, verify, ALL_FIELDS);
  const one = r.closeSegment("one", "per", "pi")!;
  assert.equal(one.persona, "per");
  assert.equal(one.chat_calls, 2);
  assert.equal(one.input_tokens, 110);
  assert.equal(one.total_input_tokens, 120);
  assert.deepEqual((one.steps as StepRow[]).map((s) => [s.step, s.input_tokens]), [["impl", 10], ["verify", 100]]);
  assert.deepEqual(one.harness, { name: "pi" });
  assert.equal(r.closeSegment("one", "per", "pi"), undefined, "a closed segment is dropped");
  assert.equal(r.closeSegment("nope", "per", "pi"), undefined);
  assert.equal(r.own().input, 111, "the session roll-up is unaffected");
});

const row = (workflow: string, step: string, input: number, extra: Partial<StepRow> = {}): StepRow => ({
  workflow, step, arm: "", input_tokens: input, complete: true, ...extra,
});

test("boundRows: under the bound is unchanged; over it keeps the first k and folds the rest into one other row per workflow", () => {
  const few = [row("a", "1", 1), row("b", "2", 2)];
  assert.deepEqual(boundRows(few, 2), few);
  // five rows over workflows a, b, a, c, b with max 4: k=1 (1 + 3 distinct workflows in the rest) keeps a/1;
  // k=2 would need 2 + 3 = 5. The rest folds per workflow in first-seen order: b, a, c.
  const rows = [row("a", "1", 1), row("b", "2", 2), row("a", "3", 4, { round: 2, arm: "x" }), row("c", "4", 8), row("b", "5", 16, { complete: false })];
  const got = boundRows(rows, 6);
  assert.equal(got.length, 5, "5 <= 6");
  const bounded = boundRows(rows, 4);
  assert.deepEqual(bounded.map((r) => [r.workflow, r.step]), [["a", "1"], ["b", "other"], ["a", "other"], ["c", "other"]]);
  assert.deepEqual(bounded[1], { workflow: "b", step: "other", arm: "", input_tokens: 18, complete: false });
  assert.deepEqual(bounded[2], { workflow: "a", step: "other", arm: "", input_tokens: 4, complete: false });
  const total = (rs: StepRow[]): number => rs.reduce((t, r) => t + (r.input_tokens ?? 0), 0);
  assert.equal(total(bounded), total(rows), "the fold loses no tokens");
});

test("boundRows: a subagent fold omits persona, round, provider, model and effort and sums counts and tokens", () => {
  const e = (workflow: string, persona: string, n: number, extra: Partial<SubagentEntry> = {}): SubagentEntry => ({
    workflow, step: "s", round: 3, arm: "z", persona, provider: "p", model: "m", effort: "e", count: n, output_tokens: n, complete: true, ...extra,
  });
  const rows = [e("a", "p1", 1), e("a", "p2", 2), e("a", "p3", 4), e("b", "p4", 8, { output_tokens: undefined })];
  const got = boundRows(rows, 3);
  assert.deepEqual(got[0], rows[0]);
  assert.deepEqual(got[1], { workflow: "a", step: "other", arm: "", persona: "other", count: 6, output_tokens: 6, complete: false });
  assert.deepEqual(got[2], { workflow: "b", step: "other", arm: "", persona: "other", count: 8, complete: false });
  assert.equal(got.length, 3);
});

test("boundRows: more workflows than the bound fold the surplus into one row of workflow other", () => {
  const rows = ["a", "b", "c", "d", "e"].map((w, i) => row(w, "s", 1 << i));
  const got = boundRows(rows, 3);
  assert.deepEqual(got.map((r) => [r.workflow, r.step, r.input_tokens, r.complete]), [
    ["a", "other", 1, false], ["b", "other", 2, false], ["other", "other", 28, false],
  ]);
  assert.deepEqual(boundRows(rows, 1).map((r) => [r.workflow, r.input_tokens]), [["other", 31]]);
});

test("boundRows: a fold lands on an already kept other row instead of duplicating its key", () => {
  const kept = row("a", "other", 10, { complete: false });
  const got = boundRows([kept, row("a", "x", 1), row("a", "y", 2), row("a", "z", 4)], 2);
  assert.deepEqual(got, [{ ...kept, input_tokens: 17 }]);
});

// The scripted session behind test/testdata/worker-usage.json. The Go lanes read that file in place.
export function scriptedSession(): Record<string, unknown> {
  const r = new RollUp();
  const info = { provider: "anthropic", requestModel: "claude-x", responseModel: "claude-x-20260101", effort: "high" };
  r.addChat({ input: 100, output: 10, cacheRead: 40, cacheWrite: 30, reasoning: 5 }, info, { workflow: "build", step: "implement", round: 1, arm: "a1" }, ALL_FIELDS);
  r.addChat({ input: 200, output: 20, cacheRead: 80, cacheWrite: 60, reasoning: 6 }, info, { workflow: "build", step: "implement", round: 1, arm: "a1" }, ALL_FIELDS);
  r.addChat({ input: 50, output: 5, cacheRead: 10, cacheWrite: 0, reasoning: 0 }, info, { workflow: "build", step: "verify", round: 1 }, NO_REASONING);
  r.addToolCall();
  const at: SpawnKey = { workflow: "build", step: "implement", round: 1, arm: "a1" };
  r.addDegraded(
    { agent: "reviewer", usage: { input: 11, output: 7, cacheRead: 3, cacheWrite: 2, reasoning: 0 }, turns: 1, model: "openai/gpt-x", thinking: "medium", toolCalls: 2, outcome: "ok" },
    at,
  );
  const grandchild: SubagentEntry = {
    workflow: "build", step: "implement", round: 1, arm: "a1", persona: "scout", provider: "anthropic", model: "claude-s", effort: "low", count: 1,
    input_tokens: 30, output_tokens: 3, cache_read_tokens: 9, cache_write_tokens: 8, reasoning_tokens: 7, complete: true,
  };
  r.addChild(
    {
      ...new RollUp().toSinkLine("worker"), provider: "anthropic", response_model: "claude-w", effort: "high", input: 40, output: 4,
      cache_read: 6, cache_write: 5, reasoning: 4, total_input: 70, total_output: 7, chat_calls: 2, subagent_calls: 1, subagents: [grandchild], complete: true,
    },
    at,
  );
  r.addDegraded({ agent: "linter", usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0, reasoning: 0 }, turns: 1, toolCalls: 0, outcome: "ok" }, at);
  r.addDegraded({ agent: "formatter", usage: { input: 2, output: 2, cacheRead: 0, cacheWrite: 0, reasoning: 0 }, turns: 1, toolCalls: 0, outcome: "ok" }, at);
  return r.toUsageFile("senior-engineer", "pi", "1.7.0", 4);
}

/** Row-for-row key order and JSON value types of two usage files. */
function shapeOf(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(shapeOf);
  if (v !== null && typeof v === "object") return Object.entries(v).map(([k, x]) => [k, shapeOf(x)]);
  return v === null ? "null" : typeof v;
}

test("the scripted session's usage file has the fixture's keys and value types, row for row", () => {
  const got = JSON.parse(JSON.stringify(scriptedSession()));
  const fixture = JSON.parse(readFileSync(new URL("./testdata/worker-usage.json", import.meta.url), "utf8"));
  assert.deepEqual(shapeOf(got), shapeOf(fixture));
  assert.deepEqual(got.harness, { name: "pi", version: "1.7.0" });
  const subs = got.subagents as SubagentEntry[];
  assert.ok(subs.length <= 4 && subs.length < MAX_USAGE_ROWS);
  assert.equal(subs.at(-1)!.persona, "other", "the fold row");
  assert.equal(subs.some((e) => !e.complete && !("reasoning_tokens" in e) && e.persona !== "other"), true, "an incomplete row with an absent field");
});
