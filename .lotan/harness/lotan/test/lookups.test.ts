// Tests for src/lookups.ts: injected fake Runner for bd chain, one real-process test for lotan.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, chmodSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { clearLotanPathsCache, findOnPath, lotanPaths, lotanVersion, resolveEpics } from "../src/lookups.ts";
import type { Runner } from "../src/lookups.ts";

type Call = { file: string; args: string[]; timeoutMs: number };

function stubDir(files: Record<string, string>): string {
  const dir = mkdtempSync(join(tmpdir(), "tevel-lookups-"));
  for (const [name, body] of Object.entries(files)) {
    const p = join(dir, name);
    writeFileSync(p, body);
    chmodSync(p, 0o755);
  }
  return dir;
}

function fakeBd(issues: Record<string, unknown>, calls: Call[], failOn?: string): Runner {
  return async (file, args, opts) => {
    calls.push({ file, args, timeoutMs: opts.timeoutMs });
    const id = args[1] as string;
    if (id === failOn) return { code: 1, stdout: "" };
    const issue = issues[id];
    if (issue === undefined) return { code: 1, stdout: "" };
    return { code: 0, stdout: JSON.stringify([issue]) };
  };
}

const chain = (...types: string[]) => {
  const issues: Record<string, unknown> = {};
  types.forEach((t, i) => {
    issues[`n${i}`] = { id: `n${i}`, issue_type: t, ...(i + 1 < types.length ? { parent: `n${i + 1}` } : {}) };
  });
  return issues;
};

test("resolveEpics: 3-level chain with two epics -> nearest and root", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const calls: Call[] = [];
  const issues = { n0: { id: "n0", issue_type: "task", parent: "e1" }, e1: { id: "e1", issue_type: "epic", parent: "e2" }, e2: { id: "e2", issue_type: "epic" } };
  const r = await resolveEpics("n0", { PATH: dir }, fakeBd(issues, calls));
  rmSync(dir, { recursive: true });
  assert.deepEqual(r, { epic: "e1", epicRoot: "e2" });
  assert.deepEqual(calls.map((c) => c.args), [["show", "n0", "--json"], ["show", "e1", "--json"], ["show", "e2", "--json"]]);
  assert.ok(calls.every((c) => c.file === join(dir, "bd") && c.timeoutMs > 0 && c.timeoutMs <= 5000));
});

test("resolveEpics: bead's own epic type is not recorded; no epics -> {}", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const r = await resolveEpics("n0", { PATH: dir }, fakeBd({ n0: { id: "n0", issue_type: "epic" } }, []));
  const r2 = await resolveEpics("n0", { PATH: dir }, fakeBd(chain("task", "task"), []));
  rmSync(dir, { recursive: true });
  assert.deepEqual(r, {});
  assert.deepEqual(r2, {});
});

test("resolveEpics: failure mid-chain -> {}", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const issues = { n0: { id: "n0", issue_type: "task", parent: "e1" }, e1: { id: "e1", issue_type: "epic", parent: "e2" } };
  const r = await resolveEpics("n0", { PATH: dir }, fakeBd(issues, []));
  rmSync(dir, { recursive: true });
  assert.deepEqual(r, {});
});

test("resolveEpics: timeout (null code) -> {}", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const r = await resolveEpics("n0", { PATH: dir }, async () => ({ code: null, stdout: "" }));
  rmSync(dir, { recursive: true });
  assert.deepEqual(r, {});
});

test("resolveEpics: exhausted deadline -> {} without running", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  let t = 0;
  const calls: Call[] = [];
  const issues = { n0: { id: "n0", issue_type: "task", parent: "e1" }, e1: { id: "e1", issue_type: "epic" } };
  const run = fakeBd(issues, calls);
  const r = await resolveEpics("n0", { PATH: dir }, run, () => { const v = t; t += 3000; return v; });
  rmSync(dir, { recursive: true });
  assert.deepEqual(r, {});
  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.timeoutMs, 2000);
});

test("resolveEpics: 16 calls succeed, 17-level chain -> {}", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const ok = await resolveEpics("n0", { PATH: dir }, fakeBd(chain("task", ...Array(15).fill("epic")), []));
  const calls: Call[] = [];
  const long = await resolveEpics("n0", { PATH: dir }, fakeBd(chain("task", ...Array(16).fill("epic")), calls));
  rmSync(dir, { recursive: true });
  assert.equal(ok.epic, "n1");
  assert.equal(ok.epicRoot, "n15");
  assert.deepEqual(long, {});
  assert.equal(calls.length, 16);
});

test("resolveEpics: unsafe ids, cycles, bad JSON, missing bd -> {}", async () => {
  const dir = stubDir({ bd: "#!/bin/sh\n" });
  const calls: Call[] = [];
  assert.deepEqual(await resolveEpics("Bad Id;rm", { PATH: dir }, fakeBd({}, calls)), {});
  assert.equal(calls.length, 0);
  const cyc = { n0: { id: "n0", issue_type: "task", parent: "e1" }, e1: { id: "e1", issue_type: "epic", parent: "n0" } };
  assert.deepEqual(await resolveEpics("n0", { PATH: dir }, fakeBd(cyc, [])), {});
  const badParent = { n0: { id: "n0", issue_type: "task", parent: "UP PER" } };
  assert.deepEqual(await resolveEpics("n0", { PATH: dir }, fakeBd(badParent, [])), {});
  const badEpicId = { n0: { id: "n0", issue_type: "task", parent: "e1" }, e1: { id: "E 1", issue_type: "epic" } };
  assert.deepEqual(await resolveEpics("n0", { PATH: dir }, fakeBd(badEpicId, [])), {});
  assert.deepEqual(await resolveEpics("n0", { PATH: dir }, async () => ({ code: 0, stdout: "nope" })), {});
  assert.deepEqual(await resolveEpics("n0", { PATH: dir }, async () => ({ code: 0, stdout: "[]" })), {});
  rmSync(dir, { recursive: true });
  assert.deepEqual(await resolveEpics("n0", { PATH: "/nonexistent-dir" }, fakeBd({}, calls)), {});
  assert.equal(calls.length, 0);
});

test("findOnPath: skips empty entries, directories and non-executables", () => {
  const a = stubDir({ tool: "x" });
  const b = stubDir({});
  writeFileSync(join(b, "tool"), "x");
  chmodSync(join(b, "tool"), 0o644);
  assert.equal(findOnPath("tool", { PATH: `::${b}:${a}` }), join(a, "tool"));
  assert.equal(findOnPath("tool", { PATH: b }), undefined);
  assert.equal(findOnPath("tool", {}), undefined);
  rmSync(a, { recursive: true });
  rmSync(b, { recursive: true });
});

// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan harness extension private paths and CLI lookups
test("lotanVersion: fake runner contract (argv, budget, validation)", async () => {
  const dir = stubDir({ lotan: "#!/bin/sh\n" });
  const calls: Call[] = [];
  const mk = (code: number | null, stdout: string): Runner => async (file, args, opts) => {
    calls.push({ file, args, timeoutMs: opts.timeoutMs });
    return { code, stdout };
  };
  assert.equal(await lotanVersion({ PATH: dir }, mk(0, "lotan 9\nmore\n")), "lotan 9");
  assert.deepEqual(calls[0], { file: join(dir, "lotan"), args: ["--version"], timeoutMs: 2000 });
  assert.equal(await lotanVersion({ PATH: dir }, mk(1, "lotan 9\n")), undefined);
  assert.equal(await lotanVersion({ PATH: dir }, mk(null, "")), undefined);
  assert.equal(await lotanVersion({ PATH: dir }, mk(0, "\n")), undefined);
  assert.equal(await lotanVersion({ PATH: dir }, mk(0, "v".repeat(129))), undefined);
  assert.equal(await lotanVersion({ PATH: "/nonexistent-dir" }, mk(0, "x")), undefined);
  rmSync(dir, { recursive: true });
});

test("real process: defaultRunner + findOnPath return the first stdout line", async () => {
  const dir = stubDir({ lotan: "#!/bin/sh\nprintf 'lotan 1.2.3\\nextra\\n'\n" });
  try {
    assert.equal(await lotanVersion({ PATH: dir }), "lotan 1.2.3");
  } finally {
    rmSync(dir, { recursive: true });
  }
});

test("real process: a stub that sleeps 5 is cut off by the 2s budget", async () => {
  const dir = stubDir({ lotan: "#!/bin/sh\nsleep 5\nprintf 'late\\n'\n" });
  const t0 = Date.now();
  try {
    assert.equal(await lotanVersion({ PATH: dir }), undefined);
  } finally {
    rmSync(dir, { recursive: true });
  }
  assert.ok(Date.now() - t0 < 3500, `took ${Date.now() - t0}ms`);
});

test("lotanPaths: argv, 2000ms budget, caching per cwd, validation and never-throw degradation", async () => {
  const dir = stubDir({ lotan: "#!/bin/sh\n" });
  const calls: Call[] = [];
  const run: Runner = async (file, args, opts) => {
    calls.push({ file, args, timeoutMs: opts.timeoutMs });
    return {
      code: 0,
      stdout: JSON.stringify({
        scope: "consumer",
        rendered_root: "/home/u/.lotan/repos/abc/rendered",
        owner_repo_key: "tehomio/tevel",
        repo_key: "abc123",
      }),
    };
  };
  try {
    clearLotanPathsCache();
    const first = await lotanPaths("/tmp/repo-a", { PATH: dir }, run);
    const second = await lotanPaths("/tmp/repo-a/.", { PATH: dir }, run);
    assert.deepEqual(first, {
      scope: "consumer",
      rendered_root: "/home/u/.lotan/repos/abc/rendered",
      owner_repo_key: "tehomio/tevel",
      repo_key: "abc123",
    });
    assert.deepEqual(second, first);
    assert.equal(calls.length, 1);
    assert.deepEqual(calls[0], {
      file: join(dir, "lotan"),
      args: ["--repo", "/tmp/repo-a", "--json", "config", "--paths"],
      timeoutMs: 2000,
    });

    // Missing scope (older lotan binary), non-zero exit, invalid JSON, timeout, missing binary all degrade to undefined.
    const bads: Runner[] = [
      async () => ({ code: 0, stdout: JSON.stringify({ repo_key: "abc" }) }),
      async () => ({ code: 0, stdout: JSON.stringify({ scope: "bogus" }) }),
      async () => ({ code: 1, stdout: "{}" }),
      async () => ({ code: 0, stdout: "not json" }),
      async () => ({ code: null, stdout: "" }),
      async () => { throw new Error("boom"); },
    ];
    for (const bad of bads) {
      assert.equal(await lotanPaths("/tmp/repo-bad", { PATH: dir }, bad, new Map()), undefined);
    }
    assert.equal(await lotanPaths("/tmp/repo-missing", { PATH: "/nonexistent-dir" }, run, new Map()), undefined);
    assert.equal(await lotanPaths("", { PATH: dir }, run, new Map()), undefined);
  } finally {
    clearLotanPathsCache();
    rmSync(dir, { recursive: true });
  }
});
