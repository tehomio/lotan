// Usage sink and usage-file I/O: subagent sink lines (read incrementally, appended by children),
// the sink directory, and the atomic R6 usage-file write that merges with a previous file.
//
// Go counterpart of the usage-file schema: internal/telemetry/usage.go. The pure
// shapes and parsers live in usage.ts.
//
// Only node:fs/path/crypto. No function here throws: every fs failure degrades (empty read,
// null directory, skipped write).
import { closeSync, constants, existsSync, mkdirSync, openSync, readFileSync, readSync, renameSync, statSync, unlinkSync, writeFileSync, writeSync } from "node:fs";
import { basename, dirname, join } from "node:path";
import { randomBytes } from "node:crypto";
import { MAX_USAGE_ROWS, boundRows, isRecord, mergeRow, nonNegInt, parseSinkLine, parseSteps, parseSubagents, stepKey, subagentKey } from "./usage.ts";
import type { SinkLine } from "./usage.ts";
import { ensurePrivateDir, userTempDir } from "./userdir.ts";

const MAX_SINK_LINE_BYTES = 65536;
/** At most this many sink bytes per read; the rest is read on the next drain. */
const MAX_SINK_READ_BYTES = 1024 * 1024;
/** A sink file name as the spawner generates it: an execute_tool span id (or 8 random bytes), hex. */
const SINK_NAME = /^[0-9a-f]{16}\.jsonl$/;
/** Append-only, created 0600, and never through a symlink planted at the sink path. */
const SINK_APPEND_FLAGS = constants.O_WRONLY | constants.O_APPEND | constants.O_CREAT | constants.O_NOFOLLOW;
/** The Go worker refuses a usage file larger than this (usageFileMaxSize in internal/worker/worker.go). */
export const MAX_USAGE_FILE_BYTES = 64 * 1024;
const NL = 0x0a;

/** Up to `length` bytes of fd from `position` (fewer when the file is shorter). */
function readAll(fd: number, length: number, position: number): Buffer {
  const buf = Buffer.alloc(length);
  let got = 0;
  while (got < length) {
    const r = readSync(fd, buf, got, length - got, position + got);
    if (r <= 0) break;
    got += r;
  }
  return buf.subarray(0, got);
}

/** Up to MAX_SINK_READ_BYTES of `path` from `offset`; empty when nothing new, null on error. */
function readFrom(path: string, offset: number): Buffer | null {
  try {
    const fd = openSync(path, "r");
    try {
      const size = statSync(path).size;
      return size <= offset ? Buffer.alloc(0) : readAll(fd, Math.min(size - offset, MAX_SINK_READ_BYTES), offset);
    } finally {
      closeSync(fd);
    }
  } catch {
    return null;
  }
}

export interface SinkRead {
  lines: SinkLine[];
  offset: number;
  /** True while inside an over-long line: the next read drops everything up to its newline. */
  skipping: boolean;
}

/**
 * Complete sink lines appended since `offset`, reading at most MAX_SINK_READ_BYTES. A partial last
 * line is left for the next read unless it is already over MAX_SINK_LINE_BYTES: then the offset
 * moves past it and `skipping` tells the next read to drop the rest of that line.
 */
export function readSinkSince(path: string, offset: number, skipping = false): SinkRead {
  const lines: SinkLine[] = [];
  const buf = readFrom(path, offset);
  if (buf === null || buf.length === 0) return { lines, offset, skipping };
  let pos = 0;
  if (skipping) {
    const nl = buf.indexOf(NL);
    if (nl < 0) return { lines, offset: offset + buf.length, skipping: true };
    pos = nl + 1;
  }
  for (let nl = buf.indexOf(NL, pos); nl >= 0; nl = buf.indexOf(NL, pos)) {
    const parsed = nl - pos <= MAX_SINK_LINE_BYTES ? parseSinkLine(buf.toString("utf8", pos, nl)) : null;
    if (parsed) lines.push(parsed);
    pos = nl + 1;
  }
  if (buf.length - pos > MAX_SINK_LINE_BYTES) return { lines, offset: offset + buf.length, skipping: true };
  return { lines, offset: offset + pos, skipping: false };
}

/** Appends one line to a sink; never follows a symlink at `path`, never throws. */
export function appendSinkLine(path: string, line: SinkLine): void {
  try {
    const fd = openSync(path, SINK_APPEND_FLAGS, 0o600);
    try {
      writeSync(fd, JSON.stringify(line) + "\n");
    } finally {
      closeSync(fd);
    }
  } catch {
    // best effort
  }
}

/**
 * The sink directory: `<stateDir>/telemetry/usage` under a scheduler (the scheduler's own state
 * directory), else `usage` inside the per-user private temp directory, where both levels get the
 * symlink/owner check of userdir.ts (the temp dir is shared). Null on any failure.
 */
export function sinkDir(stateDir: string | undefined, tmpdir: string, uid: number | undefined): string | null {
  try {
    const base = sinkDirPath(stateDir, tmpdir, uid);
    if (stateDir) {
      mkdirSync(base, { recursive: true, mode: 0o700 });
      return base;
    }
    ensurePrivateDir(userTempDir(tmpdir, uid), uid);
    ensurePrivateDir(base, uid);
    return base;
  } catch {
    return null;
  }
}

/** The path sinkDir creates, computed without touching the filesystem. */
function sinkDirPath(stateDir: string | undefined, tmpdir: string, uid: number | undefined): string {
  return stateDir ? join(stateDir, "telemetry", "usage") : join(userTempDir(tmpdir, uid), "usage");
}

/**
 * True only for a sink path this adapter itself would hand a child: directly inside the sink
 * directory computed from the same stateDir/tmpdir/uid, named like the spawner names sinks. A child
 * accepts no other `usage_sink`, so a binding cannot aim its append at an arbitrary file.
 */
export function isOwnSinkPath(path: string, stateDir: string | undefined, tmpdir: string, uid: number | undefined): boolean {
  return dirname(path) === sinkDirPath(stateDir, tmpdir, uid) && SINK_NAME.test(basename(path));
}

const SUMMED_KEYS = [
  "input_tokens",
  "output_tokens",
  "cache_read_tokens",
  "cache_write_tokens",
  "reasoning_tokens",
  "total_input_tokens",
  "total_output_tokens",
  "chat_calls",
  "tool_calls",
  "subagent_calls",
] as const;

/** Rows of the same key merged through mergeRow, first-seen order. */
function mergeRows<T extends { complete: boolean }>(rows: readonly T[], keyOf: (r: T) => string, merge: (a: T, b: T) => T): T[] {
  const merged = new Map<string, T>();
  for (const r of rows) {
    const k = keyOf(r);
    const cur = merged.get(k);
    merged.set(k, cur ? merge(cur, r) : { ...r });
  }
  return [...merged.values()];
}

export function mergeUsageFiles(prev: Record<string, unknown>, obj: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = { ...prev, ...obj };
  for (const k of SUMMED_KEYS) {
    out[k] = nonNegInt(prev[k]) + nonNegInt(obj[k]);
  }
  out.subagents = boundRows(mergeRows([...parseSubagents(prev.subagents), ...parseSubagents(obj.subagents)], subagentKey, mergeRow), MAX_USAGE_ROWS);
  out.steps = boundRows(mergeRows([...parseSteps(prev.steps), ...parseSteps(obj.steps)], stepKey, mergeRow), MAX_USAGE_ROWS);
  return out;
}

/** obj merged into a readable, parsable, bounded existing file at `path`; obj alone otherwise. */
function mergedWithExisting(path: string, obj: Record<string, unknown>): Record<string, unknown> {
  try {
    if (!existsSync(path) || statSync(path).size > MAX_USAGE_FILE_BYTES) return obj;
    const prev: unknown = JSON.parse(readFileSync(path, "utf8"));
    return isRecord(prev) ? mergeUsageFiles(prev, obj) : obj;
  } catch {
    // unreadable or unparsable existing file: overwrite with the fresh object
    return obj;
  }
}

/** obj with its `steps` and `subagents` lists, where present, bounded to `max` rows each. */
function withRowsBounded(obj: Record<string, unknown>, max: number): Record<string, unknown> {
  const out = { ...obj };
  if (Array.isArray(obj.steps)) out.steps = boundRows(parseSteps(obj.steps), max);
  if (Array.isArray(obj.subagents)) out.subagents = boundRows(parseSubagents(obj.subagents), max);
  return out;
}

/**
 * The serialized usage file, within MAX_USAGE_FILE_BYTES: the row lists are re-bounded with a
 * halved maximum until it fits. Null when even one row per list is too large.
 */
function serializedWithinCeiling(obj: Record<string, unknown>): string | null {
  for (let max = MAX_USAGE_ROWS; max >= 1; max = Math.floor(max / 2)) {
    const text = JSON.stringify(withRowsBounded(obj, max));
    if (Buffer.byteLength(text, "utf8") <= MAX_USAGE_FILE_BYTES) return text;
  }
  return null;
}

export function writeUsageFileAtomic(path: string, obj: Record<string, unknown>): void {
  const tmp = `${path}.tmp-${process.pid}-${randomBytes(4).toString("hex")}`;
  try {
    const text = serializedWithinCeiling(mergedWithExisting(path, obj));
    if (text === null) return;
    writeFileSync(tmp, text, { mode: 0o600 });
    renameSync(tmp, path);
  } catch {
    try {
      unlinkSync(tmp);
    } catch {
      // nothing to clean
    }
  }
}
