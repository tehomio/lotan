// The user OTLP config file contract (design D1): every case of the shared Go/TypeScript vectors
// file, plus the reader rules the vectors cannot express portably (symlink, not-regular, owner,
// unreadable). The extended user-file keys run user-config-vectors.json in uservectors.test.ts and
// the exporter selection runs in exportplan.test.ts.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, symlinkSync, writeFileSync } from "node:fs";
import type { Stats } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  nodeOTLPFs,
  otlpEndpointProtected,
  otlpFilePath,
  otlpSignalURL,
  parseHeaders,
  problemLine,
  readOTLPFile,
  resolveOTLP,
  resolvePrefix,
  RULE_CLEARTEXT_ENDPOINT,
} from "../src/otlpfile.ts";
import type { OTLPFs, OTLPSettings } from "../src/otlpfile.ts";
import { loadOTLPVectors } from "./fixtures.ts";
import type { OTLPVectorCase } from "./fixtures.ts";

const vectors = loadOTLPVectors();

for (const p of vectors.paths) {
  test(`path vector ${p.name}`, () => {
    assert.equal(otlpFilePath(p.env), p.path);
  });
}

/** One vector, run exactly as the vectors file's runner rules say. */
function runCase(c: OTLPVectorCase): void {
  const t = mkdtempSync(join(tmpdir(), "otlp-vec-"));
  const env: Record<string, string | undefined> = { ...c.env, XDG_CONFIG_HOME: t };
  const path = otlpFilePath(env);
  assert.equal(path, join(t, "lotan", "otlp.env"));
  if (c.file !== null) {
    mkdirSync(join(t, "lotan"), { mode: 0o700 });
    writeFileSync(path, c.file.content.repeat(c.file.content_repeat ?? 1));
    chmodSync(path, Number.parseInt(c.file.mode, 8));
  }
  const s = resolveOTLP(env, readOTLPFile(path));
  assert.equal(s.problem?.rule ?? null, c.expect.refusal, "refusal");
  if (s.problem !== undefined) assert.equal(s.problem.path, path);
  const effective: Record<string, { value: string; source: string }> = {};
  const keyed: [string, OTLPSettings["endpoint"]][] = [
    ["OTEL_EXPORTER_OTLP_ENDPOINT", s.endpoint],
    ["OTEL_EXPORTER_OTLP_PROTOCOL", s.protocol],
    ["OTEL_EXPORTER_OTLP_HEADERS", s.headers],
  ];
  for (const [k, v] of keyed) if (v.source !== undefined) effective[k] = { value: v.value, source: v.source };
  assert.deepEqual(effective, c.expect.effective, "effective");
  const traces = s.endpoint.value === "" ? undefined : otlpSignalURL(s.endpoint.value, "traces");
  assert.equal(traces ?? null, c.expect.traces_url, "traces_url");
  const headers = s.headers.value === "" ? null : (parseHeaders(s.headers.value) ?? "malformed");
  assert.deepEqual(headers, c.expect.headers, "headers");
}

for (const c of vectors.cases) {
  test(`otlp vector ${c.name}`, () => runCase(c));
}

for (const c of vectors.endpoint_cases) {
  test(`otlp endpoint vector ${c.name}`, () => {
    assert.ok(!/[\n\r]/.test(c.endpoint), "endpoint_cases endpoint must not contain a line break");
    const t = mkdtempSync(join(tmpdir(), "otlp-ep-"));
    const path = otlpFilePath({ XDG_CONFIG_HOME: t });
    mkdirSync(join(t, "lotan"), { mode: 0o700 });
    writeFileSync(
      path,
      `OTEL_EXPORTER_OTLP_ENDPOINT=${c.endpoint}\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n`,
    );
    chmodSync(path, 0o600);
    assert.equal(readOTLPFile(path).problem?.rule ?? null, c.allowed ? null : RULE_CLEARTEXT_ENDPOINT);
    assert.equal(otlpEndpointProtected(c.endpoint), c.allowed);
  });
}

function tmpConfig(): { dir: string; path: string } {
  const dir = mkdtempSync(join(tmpdir(), "otlp-read-"));
  mkdirSync(join(dir, "lotan"), { mode: 0o700 });
  return { dir, path: join(dir, "lotan", "otlp.env") };
}

const GOOD = "OTEL_EXPORTER_OTLP_ENDPOINT=https://h:4318\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20sekrit\n";

test("a symbolic link to a 0600 file is refused by the symlink rule", () => {
  const { dir, path } = tmpConfig();
  const target = join(dir, "real.env");
  writeFileSync(target, GOOD, { mode: 0o600 });
  symlinkSync(target, path);
  assert.deepEqual(readOTLPFile(path), { path, problem: { path, rule: "symlink" } });
});

test("a directory and a dangling symlink are refused by the not-regular rule", () => {
  const { dir, path } = tmpConfig();
  mkdirSync(path);
  assert.equal(readOTLPFile(path).problem?.rule, "not-regular");
  const dangling = join(dir, "dangling.env");
  symlinkSync(join(dir, "nowhere"), dangling);
  assert.equal(readOTLPFile(dangling).problem?.rule, "not-regular");
});

test("an absent file and an empty path contribute nothing and no problem", () => {
  const { path } = tmpConfig();
  assert.deepEqual(readOTLPFile(path), { path });
  assert.deepEqual(readOTLPFile(""), { path: "" });
});

test("a file owned by another uid is refused by the owner rule, before the mode rule", () => {
  const { path } = tmpConfig();
  writeFileSync(path, GOOD, { mode: 0o644 });
  const fsOther: OTLPFs = { ...nodeOTLPFs, getuid: () => (process.getuid?.() ?? 0) + 1 };
  assert.equal(readOTLPFile(path, fsOther).problem?.rule, "owner");
  const fsNoUid: OTLPFs = { ...nodeOTLPFs, getuid: () => undefined };
  assert.equal(readOTLPFile(path, fsNoUid).problem?.rule, "owner");
});

test("an I/O failure other than ENOENT/ELOOP is refused as unreadable", () => {
  const { path } = tmpConfig();
  writeFileSync(path, GOOD, { mode: 0o600 });
  const eacces = Object.assign(new Error("denied"), { code: "EACCES" });
  const openFails: OTLPFs = { ...nodeOTLPFs, open: () => { throw eacces; } };
  assert.equal(readOTLPFile(path, openFails).problem?.rule, "unreadable");
  const readFails: OTLPFs = { ...nodeOTLPFs, read: () => { throw eacces; } };
  assert.equal(readOTLPFile(path, readFails).problem?.rule, "unreadable");
  const lstatFails: OTLPFs = { ...nodeOTLPFs, lstat: () => { throw eacces; } };
  assert.equal(readOTLPFile(path, lstatFails).problem?.rule, "unreadable");
});

test("invalid UTF-8 is a grammar refusal", () => {
  const { path } = tmpConfig();
  writeFileSync(path, Buffer.from([0x4f, 0x3d, 0xff, 0x0a]), { mode: 0o600 });
  assert.equal(readOTLPFile(path).problem?.rule, "grammar");
});

test("the refusal line names the path and the rule and never a file value", () => {
  const { path } = tmpConfig();
  writeFileSync(path, GOOD, { mode: 0o640 });
  chmodSync(path, 0o640);
  const f = readOTLPFile(path);
  assert.equal(f.values, undefined);
  const line = problemLine(f.problem!);
  assert.equal(line, `tevel-telemetry: telemetry config file ignored: ${path}: mode\n`);
  assert.doesNotMatch(line, /sekrit|h:4318/);
});

test("a cleartext endpoint with headers is refused by rule only, never printing a value", () => {
  const { path } = tmpConfig();
  writeFileSync(
    path,
    "OTEL_EXPORTER_OTLP_ENDPOINT=http://gw.example:4318\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20sekrit\n",
    { mode: 0o600 },
  );
  chmodSync(path, 0o600);
  const f = readOTLPFile(path);
  assert.equal(f.values, undefined);
  assert.deepEqual(f.problem, { path, rule: "cleartext-endpoint" });
  const line = problemLine(f.problem!);
  assert.equal(line, `tevel-telemetry: telemetry config file ignored: ${path}: cleartext-endpoint\n`);
  assert.doesNotMatch(line, /sekrit|gw\.example/);
});

test("a HOME-derived path resolves the existing prefix's symlinks and keeps the missing tail", () => {
  const base = mkdtempSync(join(tmpdir(), "otlp-home-"));
  const realHome = join(base, "real-home");
  mkdirSync(realHome);
  symlinkSync(realHome, join(base, "link-home"));
  const want = join(nodeOTLPFs.realpath(realHome), ".config", "lotan", "otlp.env");
  assert.equal(otlpFilePath({ HOME: join(base, "link-home") }), want);
  assert.equal(resolvePrefix(join(base, "link-home", "a", "b")), join(nodeOTLPFs.realpath(realHome), "a", "b"));
  symlinkSync(join(base, "nowhere"), join(base, "dangling"));
  assert.equal(otlpFilePath({ HOME: join(base, "dangling") }), "");
});

test("an empty HOME falls back to the user database; a relative home yields no path", () => {
  const withHome = (h: string | undefined): OTLPFs => ({ ...nodeOTLPFs, homedir: () => h, realpath: (p) => p });
  assert.equal(otlpFilePath({ HOME: "" }, withHome("/db/home")), "/db/home/.config/lotan/otlp.env");
  assert.equal(otlpFilePath({}, withHome("relative")), "");
  assert.equal(otlpFilePath({}, withHome(undefined)), "");
});

test("parseHeaders mirrors Go url.PathUnescape: '+' is literal, a lone '%' is malformed", () => {
  assert.deepEqual(parseHeaders("k=a+b"), { k: "a+b" });
  assert.deepEqual(parseHeaders(" k%20x = v "), { "k x": "v" });
  assert.equal(parseHeaders("k=%"), undefined);
  assert.equal(parseHeaders("k=%4"), undefined);
  assert.equal(parseHeaders("=v"), undefined);
  assert.deepEqual(parseHeaders(""), {});
});

test("fixture honesty: the stats seam reads real files", () => {
  const { path } = tmpConfig();
  writeFileSync(path, GOOD, { mode: 0o600 });
  const st: Stats = nodeOTLPFs.lstat(path);
  assert.ok(st.isFile());
  assert.deepEqual(readOTLPFile(path).values, {
    OTEL_EXPORTER_OTLP_ENDPOINT: "https://h:4318",
    OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer%20sekrit",
  });
});

test("a leading UTF-8 BOM is a grammar refusal, as in Go", () => {
  const { path } = tmpConfig();
  writeFileSync(path, Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), Buffer.from(GOOD)]), { mode: 0o600 });
  assert.equal(readOTLPFile(path).problem?.rule, "grammar");
});

test("header trimming uses Go's whitespace set: U+0085 trims, U+FEFF does not", () => {
  assert.equal(parseHeaders("%C2%85=v"), undefined);
  assert.deepEqual(parseHeaders("%EF%BB%BF=v"), { "\uFEFF": "v" });
  assert.deepEqual(parseHeaders("k=%EF%BB%BF"), { k: "\uFEFF" });
  assert.deepEqual(parseHeaders("k=%C2%A0v%C2%A0"), { k: "v" });
});

test("SHACHAR_OTLP_CONFIG_FILE replaces the user-global file when absolute and is ignored when relative", () => {
  const { dir } = tmpConfig();
  const repoFile = join(dir, "repo-otlp.env");
  const env = { XDG_CONFIG_HOME: dir, SHACHAR_OTLP_CONFIG_FILE: repoFile };
  assert.equal(otlpFilePath(env), repoFile);
  assert.equal(otlpFilePath({ ...env, SHACHAR_OTLP_CONFIG_FILE: "relative.env" }), join(dir, "lotan", "otlp.env"));
  assert.equal(otlpFilePath({ ...env, SHACHAR_OTLP_CONFIG_FILE: "" }), join(dir, "lotan", "otlp.env"));
});

test("LOTAN_OTLP_CONFIG_FILE wins over SHACHAR_OTLP_CONFIG_FILE; a legacy shachar/otlp.env is read while lotan/ has none", () => {
  const dir = mkdtempSync(join(tmpdir(), "otlp-dual-"));
  assert.equal(otlpFilePath({ XDG_CONFIG_HOME: dir, LOTAN_OTLP_CONFIG_FILE: "/l.env", SHACHAR_OTLP_CONFIG_FILE: "/s.env" }), "/l.env");
  assert.equal(otlpFilePath({ XDG_CONFIG_HOME: dir, LOTAN_OTLP_CONFIG_FILE: "rel", SHACHAR_OTLP_CONFIG_FILE: "/s.env" }), "/s.env");
  mkdirSync(join(dir, "shachar"), { mode: 0o700 });
  writeFileSync(join(dir, "shachar", "otlp.env"), "LOTAN_TELEMETRY_NAMESPACE=lotan\n", { mode: 0o600 });
  const legacy = otlpFilePath({ XDG_CONFIG_HOME: dir });
  assert.equal(legacy, join(dir, "shachar", "otlp.env"));
  assert.equal(resolveOTLP({}, readOTLPFile(legacy)).namespace, "lotan");
  mkdirSync(join(dir, "lotan"), { mode: 0o700 });
  writeFileSync(join(dir, "lotan", "otlp.env"), "", { mode: 0o600 });
  assert.equal(otlpFilePath({ XDG_CONFIG_HOME: dir }), join(dir, "lotan", "otlp.env"));
});
