// The generated bundle matches a fresh build (design D4): build.mjs rebuilds it to a temporary
// file and the bytes must equal .lotan/harness/pi/extensions/lotan/index.js, which
// `mise run harness-telemetry:bundle` writes and git ignores. The comparison is compareBundles, the
// same helper `node build.mjs --check` (mise run harness-telemetry:bundle:check) uses.
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { builtinModules } from "node:module";
import { copyFileSync, existsSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { BUNDLE_PATH, REBUILD_COMMAND, SOURCE_DIR, build, check, compareBundles } from "../build.mjs";

test("the generated bundle is byte-identical to a fresh build, and a flipped byte is caught", async () => {
  const dir = mkdtempSync(join(tmpdir(), "bundle-test-"));
  try {
    const built = readFileSync(await build(join(dir, "index.js")));
    const generated = readFileSync(BUNDLE_PATH);
    assert.equal(compareBundles(built, generated), undefined, compareBundles(built, generated));

    // Negative control: the same comparison fails on a copy with one byte flipped.
    const flipped = Buffer.from(generated);
    const at = Math.floor(flipped.length / 2);
    flipped[at] = flipped[at]! ^ 0x01;
    const problem = compareBundles(built, flipped);
    assert.ok(problem !== undefined, "a flipped byte passed the comparison");
    assert.ok(problem.includes(`${BUNDLE_PATH} differs from a fresh build`), problem);
    assert.ok(problem.includes(`byte ${at}`), problem);
    assert.ok(problem.includes(`fresh build ${built.length} bytes`), problem);
    assert.ok(problem.includes(`file ${flipped.length}`), problem);
    assert.ok(problem.includes(REBUILD_COMMAND), problem);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("check (the --check path) passes on the generated bundle and fails on a differing or missing one", async () => {
  assert.equal(await check(), undefined);
  const dir = mkdtempSync(join(tmpdir(), "bundle-check-"));
  try {
    const differing = join(dir, "index.js");
    copyFileSync(BUNDLE_PATH, differing);
    const bytes = readFileSync(differing);
    bytes[100] = bytes[100]! ^ 0x01;
    writeFileSync(differing, bytes);
    const problem = await check(differing);
    assert.ok(problem?.includes(`${differing} differs from a fresh build`), problem);
    assert.ok(problem?.includes("first difference at byte 100"), problem);
    assert.ok(problem?.includes(REBUILD_COMMAND), problem);
    const absent = join(dir, "absent.js");
    const missing = await check(absent);
    assert.ok(missing?.includes(`${absent} is missing`), missing);
    assert.ok(missing?.includes(REBUILD_COMMAND), missing);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("build.mjs --check runs through a symlinked path instead of silently doing nothing", () => {
  const dir = mkdtempSync(join(tmpdir(), "bundle-link-"));
  try {
    const link = join(dir, "src-link");
    symlinkSync(SOURCE_DIR, link);
    const r = spawnSync(process.execPath, [join(link, "build.mjs"), "--check"], { encoding: "utf8" });
    assert.equal(r.status, 0, r.stderr);
    assert.ok(r.stdout.includes(BUNDLE_PATH), r.stdout);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("two builds into separate fresh directories are byte-identical and embed no absolute path", async () => {
  const a = mkdtempSync(join(tmpdir(), "bundle-det-a-"));
  const b = mkdtempSync(join(tmpdir(), "bundle-det-b-"));
  try {
    const first = readFileSync(await build(join(a, "index.js")));
    const second = readFileSync(await build(join(b, "index.js")));
    assert.equal(Buffer.compare(first, second), 0, "the two builds differ");
    for (const needle of [a, b, SOURCE_DIR]) {
      assert.ok(!first.includes(needle), `the bundle embeds ${needle}`);
    }
  } finally {
    rmSync(a, { recursive: true, force: true });
    rmSync(b, { recursive: true, force: true });
  }
});

test("build creates a not-yet-existing nested output directory", async () => {
  const dir = mkdtempSync(join(tmpdir(), "bundle-nested-"));
  try {
    const outfile = join(dir, "one", "two", "index.js");
    assert.ok(!existsSync(join(dir, "one")), "fixture honesty: the directory does not exist yet");
    assert.equal(await build(outfile), outfile);
    assert.ok(readFileSync(outfile).length > 0);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness adapter installation (R3)
// @spec-ref: openspec/specs/lotan/observability/harness-extension/spec.md#Harness extension exports over gRPC from its bundle
test("the gRPC exporters and @grpc/grpc-js are inlined: the bundle imports and requires node built-ins only", () => {
  const js = readFileSync(BUNDLE_PATH, "utf8");
  assert.ok(js.includes("OTLPTraceExporter") && js.includes("TraceService/Export"), "fixture honesty: the grpc exporter is in the bundle");
  assert.ok(js.includes("node_modules/@grpc/grpc-js/"), "fixture honesty: @grpc/grpc-js is inlined");
  const builtins = new Set([...builtinModules, ...builtinModules.map((m) => `node:${m}`)]);
  const required = [...js.matchAll(/__require\("([^"]+)"\)/g)].map((m) => m[1]!);
  assert.ok(required.includes("http2"), "fixture honesty: grpc-js requires http2 at run time");
  assert.deepEqual(required.filter((m) => !builtins.has(m)), [], "a package is required at run time instead of inlined");
  const imported = [...js.matchAll(/^import .* from "([^"]+)";$/gm)].map((m) => m[1]!);
  assert.deepEqual(imported.filter((m) => !builtins.has(m)), [], "a package is imported instead of inlined");
});
