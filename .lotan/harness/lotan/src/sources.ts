// Position feeds for the telemetry adapter.
//
// 1. JournalTail: tails the scheduler run journal (JSONL, one
//    internal/events.Event per line: {actor, data, event, run, seq, ts};
//    see events/*.go:21-28). `worker.phase` carries data.phase / data.detail,
//    `worker.started` marks a fresh worker whose earlier phases no longer apply.
//    Bounds: 64 KiB per line (longer lines are skipped), 4 MiB read per poll.
// 2. Manual position file (design D10): a per-user 0700 directory under the OS temp
//    dir holding an append-only 0600 file of `<phase> <detail> [ts_ms=<epoch-ms>]\n`
//    lines written by report_position.py. Bounds: 512 bytes per line, 64 KiB per read.
//
// Only node:fs/os/path/crypto. No function throws except createPositionFile.
import { randomBytes } from "node:crypto";
import { closeSync, openSync, readSync, statSync, unlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { parsePositionLine } from "./contract.ts";
import { ensurePrivateDir, userTempDir } from "./userdir.ts";

const JOURNAL_CHUNK = 1024 * 1024;
/** One poll reads at most this much journal; a longer backlog is read on by the next polls. */
const JOURNAL_MAX_POLL_BYTES = 4 * JOURNAL_CHUNK;
/** A journal line longer than this is skipped, and never buffered beyond it. */
const JOURNAL_MAX_LINE = 65536;
const POSITION_MAX_READ = 65536;
const POSITION_MAX_LINE = 512;
const NL = 0x0a;

export interface JournalReport {
  seq: number;
  time: number;
  phase: string;
  detail: string;
}

function readRange(path: string, start: number, length: number): Buffer | null {
  let fd: number | null = null;
  try {
    fd = openSync(path, "r");
    const buf = Buffer.alloc(length);
    let got = 0;
    while (got < length) {
      const n = readSync(fd, buf, got, length - got, start + got);
      if (n <= 0) break;
      got += n;
    }
    return buf.subarray(0, got);
  } catch {
    return null;
  } finally {
    if (fd !== null) {
      try {
        closeSync(fd);
      } catch {
        // ignore
      }
    }
  }
}

function asRecord(v: unknown): Record<string, unknown> | null {
  return typeof v === "object" && v !== null ? (v as Record<string, unknown>) : null;
}

function parseJsonObject(line: string): Record<string, unknown> | null {
  if (line.trim() === "") return null;
  try {
    return asRecord(JSON.parse(line));
  } catch {
    return null;
  }
}

/** The report of a well-formed `worker.phase` event, else null. A missing/invalid `ts` stamps `now`. */
function phaseReport(e: Record<string, unknown>, now: number): JournalReport | null {
  const data = asRecord(e.data);
  if (data === null || !Number.isInteger(e.seq) || typeof data.phase !== "string") return null;
  const parsed = typeof e.ts === "string" ? Date.parse(e.ts) : NaN;
  return {
    seq: e.seq as number,
    time: Number.isFinite(parsed) ? parsed : now,
    phase: data.phase,
    detail: typeof data.detail === "string" ? data.detail : "",
  };
}

/** One journal line: "reset" for `worker.started`, a `worker.phase` report, else null. */
function parseJournalLine(line: string, now: number): JournalReport | "reset" | null {
  const e = parseJsonObject(line);
  if (e === null) return null;
  if (e.event === "worker.started") return "reset";
  return e.event === "worker.phase" ? phaseReport(e, now) : null;
}

type PollResult = { reset: boolean; reports: JournalReport[] };

export class JournalTail {
  private readonly path: string;
  private offset = 0;
  private cachedSize = -1;
  private cachedMtime = -1;
  /** The unterminated tail of the last chunk, never more than JOURNAL_MAX_LINE bytes. */
  private pending: Buffer = Buffer.alloc(0);
  /** True while dropping an over-long line up to its newline. */
  private skipping = false;

  constructor(path: string) {
    this.path = path;
  }

  /** Whether the last poll reached its observed EOF (a fresh poll can hit its read bound). */
  get caughtUp(): boolean { return this.offset === this.cachedSize; }

  /**
   * The resets and phase reports appended since the last poll. One poll reads at most
   * JOURNAL_MAX_POLL_BYTES, so its report list is bounded too; a longer backlog (a first poll of a
   * long journal) is read on by the following polls, in order — the tracker needs every report
   * since the last `worker.started`, so the backlog is delayed, never dropped.
   */
  poll(now: number = Date.now()): PollResult {
    const result: PollResult = { reset: false, reports: [] };
    try {
      let st;
      try {
        st = statSync(this.path);
      } catch {
        return result;
      }
      if (st.size === this.cachedSize && st.mtimeMs === this.cachedMtime) return result;
      if (st.size < this.offset) this.restart(result);
      this.readBudget(st.size, now, result);
      // Only a fully caught-up read may short-circuit the next poll.
      if (this.offset >= st.size) {
        this.cachedSize = st.size;
        this.cachedMtime = st.mtimeMs;
      }
    } catch {
      // never throw
    }
    return result;
  }

  private restart(result: PollResult): void {
    result.reset = true;
    this.offset = 0;
    this.pending = Buffer.alloc(0);
    this.skipping = false;
  }

  private readBudget(size: number, now: number, result: PollResult): void {
    const stop = Math.min(size, this.offset + JOURNAL_MAX_POLL_BYTES);
    while (this.offset < stop) {
      const chunk = readRange(this.path, this.offset, Math.min(JOURNAL_CHUNK, stop - this.offset));
      if (chunk === null || chunk.length === 0) break;
      this.offset += chunk.length;
      this.consume(chunk, now, result);
    }
  }

  private consume(chunk: Buffer, now: number, result: PollResult): void {
    let data = chunk;
    if (this.skipping) {
      const nl = data.indexOf(NL);
      if (nl < 0) return;
      this.skipping = false;
      data = data.subarray(nl + 1);
    }
    if (this.pending.length > 0) data = Buffer.concat([this.pending, data]);
    let nl = data.indexOf(NL);
    while (nl >= 0) {
      if (nl <= JOURNAL_MAX_LINE) this.handleLine(data.subarray(0, nl).toString("utf8"), now, result);
      data = data.subarray(nl + 1);
      nl = data.indexOf(NL);
    }
    // An unterminated tail over the line cap is dropped now, and the rest of its line on later reads.
    this.skipping = data.length > JOURNAL_MAX_LINE;
    this.pending = this.skipping ? Buffer.alloc(0) : Buffer.from(data);
  }

  private handleLine(line: string, now: number, result: PollResult): void {
    const parsed = parseJournalLine(line, now);
    if (parsed === "reset") {
      result.reset = true;
      result.reports = [];
    } else if (parsed !== null) {
      result.reports.push(parsed);
    }
  }
}

export function createPositionFile(
  dirRoot: string = tmpdir(),
  uid: number | undefined = process.getuid?.(),
): string {
  const dir = userTempDir(dirRoot, uid);
  ensurePrivateDir(dir, uid);
  const file = join(dir, `position-${process.pid}-${randomBytes(6).toString("hex")}`);
  closeSync(openSync(file, "wx", 0o600));
  return file;
}

interface PositionLine {
  phase: string;
  detail: string;
  time?: number;
}

/** Parses complete lines; returns the offset after the last newline. */
function parseLines(buf: Buffer, pos: number, out: PositionLine[]): number {
  let at = pos;
  for (let nl = buf.indexOf(NL, at); nl >= 0; nl = buf.indexOf(NL, at)) {
    if (nl - at <= POSITION_MAX_LINE) {
      const line = buf.toString("utf8", at, nl);
      const timestamp = / ts_ms=([1-9][0-9]{0,14})$/.exec(line);
      const parsed = parsePositionLine(timestamp === null ? line : line.slice(0, timestamp.index));
      if (parsed !== null) out.push({ phase: parsed.phase, detail: parsed.detail,
        time: timestamp === null ? undefined : Number(timestamp[1]) });
    }
    at = nl + 1;
  }
  return at;
}

export class PositionFileReader {
  private readonly path: string;
  private offset = 0;
  private skipping: boolean;
  private limited = false;

  constructor(path: string, offset = 0, skipping = false) {
    this.path = path;
    this.offset = offset;
    this.skipping = skipping;
  }

  get bytesRead(): number { return this.offset; }
  get skippingLine(): boolean { return this.skipping; }
  get hitLimit(): boolean { return this.limited; }

  /** Pi observes position live, using the same clock as its in-process hooks. */
  read(now: number = Date.now()): { phase: string; detail: string; time: number }[] {
    return this.readRecorded().map(line => ({ ...line, time: now }));
  }

  /** Native replay may be much later: absent source timestamps stay absent. */
  readRecorded(): PositionLine[] {
    const out: PositionLine[] = [];
    this.limited = false;
    try {
      const buf = readRange(this.path, this.offset, POSITION_MAX_READ);
      if (buf === null || buf.length === 0) return out;
      this.limited = buf.length === POSITION_MAX_READ;
      const start = this.skipOverlong(buf);
      if (start < 0) return out;
      let pos = parseLines(buf, start, out);
      if (buf.length - pos > POSITION_MAX_LINE) {
        this.skipping = true;
        pos = buf.length;
      }
      this.offset += pos;
    } catch {
      // never throw
    }
    return out;
  }

  // While skipping an over-long line: the offset just past its newline, or -1 (offset advanced
  // past the whole buffer) when the newline is not in this read. 0 when not skipping.
  private skipOverlong(buf: Buffer): number {
    if (!this.skipping) return 0;
    const nl = buf.indexOf(NL);
    if (nl < 0) {
      this.offset += buf.length;
      return -1;
    }
    this.skipping = false;
    return nl + 1;
  }
}

export function removePositionFile(path: string): void {
  try {
    unlinkSync(path);
  } catch {
    // swallow
  }
}
