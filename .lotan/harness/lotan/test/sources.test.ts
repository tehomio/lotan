import assert from "node:assert/strict";
import {
  appendFileSync,
  chmodSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  rmSync,
  statSync,
  symlinkSync,
  truncateSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";

import {
  createPositionFile,
  JournalTail,
  PositionFileReader,
  removePositionFile,
} from "../src/sources.ts";

const roots: string[] = [];
function tmp(): string {
  const d = mkdtempSync(join(tmpdir(), "sources-test-"));
  roots.push(d);
  return d;
}
after(() => {
  for (const r of roots) rmSync(r, { recursive: true, force: true });
});

function ev(event: string, seq: number, data: unknown, ts = "2026-01-01T00:00:00Z"): string {
  return JSON.stringify({ actor: "w", data, event, run: "r", seq, ts }) + "\n";
}
function phase(seq: number, p: string, detail?: string, ts?: string): string {
  return ev("worker.phase", seq, detail === undefined ? { phase: p } : { phase: p, detail }, ts);
}

test("journal: missing file yields nothing", () => {
  const t = new JournalTail(join(tmp(), "nope.jsonl"));
  assert.deepEqual(t.poll(1), { reset: false, reports: [] });
});

test("journal: appends across polls and cached no-op when unchanged", () => {
  const f = join(tmp(), "j.jsonl");
  writeFileSync(f, phase(1, "build.intake", "step=a", "2026-01-01T00:00:01Z"));
  const t = new JournalTail(f);
  const a = t.poll(5);
  assert.equal(a.reset, false);
  assert.deepEqual(a.reports, [
    { seq: 1, time: Date.parse("2026-01-01T00:00:01Z"), phase: "build.intake", detail: "step=a" },
  ]);
  assert.deepEqual(t.poll(6), { reset: false, reports: [] });
  appendFileSync(f, phase(2, "build.verify"));
  const b = t.poll(7);
  assert.equal(b.reports.length, 1);
  assert.equal(b.reports[0]!.seq, 2);
  assert.equal(b.reports[0]!.detail, "");
});

test("journal: bad ts falls back to now; non-phase/odd events ignored", () => {
  const f = join(tmp(), "j.jsonl");
  writeFileSync(
    f,
    phase(1, "a.b", "x", "garbage") +
      ev("other.event", 2, { phase: "a.b" }) +
      ev("worker.phase", 3, { detail: "nophase" }) +
      ev("worker.phase", 1.5, { phase: "a.b" }) +
      ev("worker.phase", 4, null),
  );
  const r = new JournalTail(f).poll(99);
  assert.equal(r.reports.length, 1);
  assert.equal(r.reports[0]!.time, 99);
});

test("journal: worker.started resets and drops earlier reports of the poll", () => {
  const f = join(tmp(), "j.jsonl");
  writeFileSync(f, phase(1, "a.b") + ev("worker.started", 2, {}) + phase(3, "c.d"));
  const r = new JournalTail(f).poll(1);
  assert.equal(r.reset, true);
  assert.deepEqual(r.reports.map((x) => x.seq), [3]);
});

test("journal: truncation resets and rereads from start", () => {
  const f = join(tmp(), "j.jsonl");
  writeFileSync(f, phase(1, "a.b") + phase(2, "a.c"));
  const t = new JournalTail(f);
  assert.equal(t.poll(1).reports.length, 2);
  writeFileSync(f, phase(9, "z.y"));
  truncateSync(f, statSync(f).size);
  const r = t.poll(2);
  assert.equal(r.reset, true);
  assert.deepEqual(r.reports.map((x) => x.seq), [9]);
});

test("journal: invalid lines skipped, partial line completed on next poll", () => {
  const f = join(tmp(), "j.jsonl");
  const line = phase(5, "a.b", "k=v");
  const cut = Math.floor(line.length / 2);
  writeFileSync(f, "not json\n\n[1]\n" + line.slice(0, cut));
  const t = new JournalTail(f);
  assert.deepEqual(t.poll(1).reports, []);
  appendFileSync(f, line.slice(cut));
  const r = t.poll(2);
  assert.equal(r.reset, false);
  assert.deepEqual(r.reports.map((x) => x.seq), [5]);
});

test("journal: a line straddling the 1 MiB chunk boundary still parses", () => {
  const f = join(tmp(), "j.jsonl");
  // 60 KiB lines (under the 64 KiB line cap): line 18 spans bytes ~1.03-1.09 MB, across the boundary.
  let body = "";
  for (let seq = 1; seq <= 20; seq++) body += phase(seq, "a.b", "x".repeat(60 * 1024));
  const firstLine = Buffer.byteLength(phase(1, "a.b", "x".repeat(60 * 1024)));
  assert.notEqual((1024 * 1024) % firstLine, 0, "fixture honesty: a line really straddles the chunk boundary");
  writeFileSync(f, body);
  const r = new JournalTail(f).poll(1);
  assert.deepEqual(r.reports.map((x) => x.seq), Array.from({ length: 20 }, (_, i) => i + 1));
});

test("journal: a line over the 64 KiB cap is skipped and never buffered beyond the cap", () => {
  const f = join(tmp(), "j.jsonl");
  const long = phase(1, "a.b", "x".repeat(100 * 1024)); // a VALID phase line, only too long
  // first half lands with no newline: the tail must not keep it
  writeFileSync(f, long.slice(0, 80 * 1024));
  const t = new JournalTail(f);
  assert.deepEqual(t.poll(1).reports, []);
  const pending = (t as unknown as { pending: Buffer }).pending;
  assert.ok(pending.length <= 64 * 1024, `pending holds ${pending.length} bytes`);
  appendFileSync(f, long.slice(80 * 1024) + phase(2, "a.c"));
  assert.deepEqual(t.poll(2).reports.map((x) => x.seq), [2]);
  // and a complete over-long line within one read is skipped too
  appendFileSync(f, long + phase(3, "a.d"));
  assert.deepEqual(t.poll(3).reports.map((x) => x.seq), [3]);
});

test("journal: one poll reads at most 4 MiB; the backlog is delivered in order by the next polls", () => {
  const f = join(tmp(), "j.jsonl");
  const n = 6 * 1024; // ~1 KiB lines -> ~6 MiB
  let body = "";
  for (let seq = 1; seq <= n; seq++) body += phase(seq, "a.b", "y".repeat(900));
  writeFileSync(f, body);
  const t = new JournalTail(f);
  const first = t.poll(1).reports.map((x) => x.seq);
  assert.ok(first.length > 0 && first.length < n, `first poll delivered ${first.length} of ${n}`);
  assert.ok(first.length * 900 <= 4 * 1024 * 1024);
  const all = [...first];
  for (let i = 0; i < 4 && all.length < n; i++) all.push(...t.poll(1).reports.map((x) => x.seq));
  assert.deepEqual(all, Array.from({ length: n }, (_, i) => i + 1), "no report lost or repeated");
  assert.deepEqual(t.poll(1).reports, [], "caught up: nothing more");
});

test("position file: 0600 file in a 0700 dir", () => {
  const root = tmp();
  const f = createPositionFile(root, process.getuid?.());
  assert.equal(statSync(f).mode & 0o777, 0o600);
  assert.equal(statSync(join(f, "..")).mode & 0o777, 0o700);
  assert.match(f, /position-\d+-[0-9a-f]{12}$/);
  removePositionFile(f);
  assert.equal(existsSync(f), false);
  removePositionFile(f);
});

test("position file: pre-existing 0755 dir is chmodded to 0700", () => {
  const root = tmp();
  const uid = process.getuid?.();
  const dir = join(root, `tevel-telemetry-${uid ?? "user"}`);
  mkdirSync(dir, { mode: 0o755 });
  chmodSync(dir, 0o755);
  createPositionFile(root, uid);
  assert.equal(statSync(dir).mode & 0o777, 0o700);
});

test("position file: symlinked dir throws", () => {
  const root = tmp();
  const uid = process.getuid?.();
  const target = join(root, "target");
  mkdirSync(target);
  symlinkSync(target, join(root, `tevel-telemetry-${uid ?? "user"}`));
  assert.throws(() => createPositionFile(root, uid));
});

test("position file: dir owned by someone else throws", () => {
  const root = tmp();
  const uid = process.getuid?.();
  if (uid === undefined) return;
  assert.throws(() => createPositionFile(root, uid + 1), /not owned|EACCES|EEXIST|ENOT/);
});

test("reader: missing file is empty", () => {
  assert.deepEqual(new PositionFileReader(join(tmp(), "none")).read(1), []);
});

test("live position reads retain their observation clock with old and timestamped lines", () => {
  const f = join(tmp(), "p");
  writeFileSync(f, "build.intake step=a\nWarmup x\nbuild.verify\nbuild.re");
  const r = new PositionFileReader(f);
  assert.deepEqual(r.read(42), [
    { phase: "build.intake", detail: "step=a", time: 42 },
    { phase: "build.verify", detail: "", time: 42 },
  ]);
  assert.deepEqual(r.read(43), []);
  appendFileSync(f, "view round=2 ts_ms=1767225600000\n");
  assert.deepEqual(r.read(44), [{ phase: "build.review", detail: "round=2", time: 44 }]);
});

test("reader: 513-byte line ignored, 512 accepted", () => {
  const f = join(tmp(), "p");
  const ok = "a.b " + "x".repeat(512 - 4);
  const bad = "a.b " + "x".repeat(513 - 4);
  assert.equal(ok.length, 512);
  writeFileSync(f, bad + "\n" + ok + "\n");
  const out = new PositionFileReader(f).read(1);
  assert.equal(out.length, 1);
  assert.equal(out[0]!.detail.length, 508);
});

test("reader: oversize partial without newline is skipped to the next newline", () => {
  const f = join(tmp(), "p");
  writeFileSync(f, "a.b " + "x".repeat(600));
  const r = new PositionFileReader(f);
  assert.deepEqual(r.read(1), []);
  appendFileSync(f, "yyyy\nc.d ok\n");
  assert.deepEqual(r.read(2), [{ phase: "c.d", detail: "ok", time: 2 }]);
});

test("reader: at most 64 KiB per read, two reads for 70 KiB", () => {
  const f = join(tmp(), "p");
  const line = "a.b " + "y".repeat(96) + "\n"; // 101 bytes
  const n = Math.ceil((70 * 1024) / line.length);
  writeFileSync(f, line.repeat(n));
  const r = new PositionFileReader(f);
  const first = r.read(1);
  const second = r.read(2);
  assert.ok(first.length > 0 && first.length * line.length <= 65536);
  assert.ok(second.length > 0);
  assert.equal(first.length + second.length, n);
  assert.deepEqual(r.read(3), []);
});
