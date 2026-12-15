// The local telemetry log (contract local-log): the adapter's mirror of Go's rolling OTLP
// JSON-lines writer (internal/telemetry/locallog.go). It is active exactly when the
// accepted user file carries SHACHAR_TELEMETRY_DISABLED and the cap is not 0; the adapter then
// builds the providers of an exporting process with all three signals on and replaces only the
// network exporters with the local-log exporters below, so scrubbing, redaction and bounds run
// unchanged, nothing opens a socket and no header or credential exists to write.
//
// Directory: $XDG_STATE_HOME/lotan/telemetry when XDG_STATE_HOME is absolute, else
// ~/.local/state/lotan/telemetry (home prefix symlink-resolved, as the user file's path is); each
// under shachar/ while only that legacy tree exists (localLogDir).
// Missing components are created 0700, files 0600. Every component is checked without following a
// link, and a directory or active file that is a symlink, not owned by the user or grants any
// permission to group or others is never written to.
//
// Files: active traces.jsonl, metrics.jsonl and logs.jsonl; rotated
// <signal>-<UTC yyyymmddThhmmssZ>-<8 lowercase hex>.jsonl. Each line is one OTLP export request in
// the OTLP JSON encoding (the SDK's own JSON serializers), appended by a single O_APPEND write.
//
// Rotation and cap: segment limit S = min(4194304, cap/8), at least 1. Before an append that would
// take the active file past S it is renamed to a rotated name (a rename lost to another process is
// ignored); then rotated files are deleted oldest first (timestamp in the name, then name) until
// every *.jsonl in the directory plus the pending line is at most the cap. A line longer than S,
// or one that still does not fit once no rotated file is left, is dropped. An active file is never
// deleted and files that vanish are tolerated.
//
// DECIDED: node has no flock, so unlike the Go writers this one does not take the directory's
// advisory lock; its appends are synchronous (one at a time per process), and a concurrent Go or
// adapter writer can at worst overshoot the cap by its own pending line until the next append.
//
// A failure never fails the process: the line is dropped and the error goes to the reporter,
// which writes the first one of the process as one stderr line naming the directory and the rule,
// never content.
import * as fs from "node:fs";
import { randomBytes } from "node:crypto";
import * as path from "node:path";
import type { ExportResult } from "@opentelemetry/core";
import { ExportResultCode } from "@opentelemetry/core";
import { JsonLogsSerializer, JsonMetricsSerializer, JsonTraceSerializer } from "@opentelemetry/otlp-transformer";
import type { ReadableLogRecord, LogRecordExporter } from "@opentelemetry/sdk-logs";
import type { PushMetricExporter, ResourceMetrics } from "@opentelemetry/sdk-metrics";
import type { ReadableSpan, SpanExporter } from "@opentelemetry/sdk-trace-base";
import type { Env } from "./env.ts";
import { nodeOTLPFs, resolvePrefix, SIGNALS, xdgAppPath } from "./otlpfile.ts";
import type { OTLPFs, Signal } from "./otlpfile.ts";

/** The largest segment limit, 4 MiB. */
export const LOCAL_LOG_MAX_SEGMENT = 4194304;

export const LOCAL_LOG_RULE_SYMLINK = "symlink";
export const LOCAL_LOG_RULE_NOT_DIRECTORY = "not-directory";
export const LOCAL_LOG_RULE_NOT_REGULAR = "not-regular";
export const LOCAL_LOG_RULE_OWNER = "owner";
export const LOCAL_LOG_RULE_MODE = "mode";
export const LOCAL_LOG_RULE_UNWRITABLE = "unwritable";
export const LOCAL_LOG_RULE_SEGMENT = "segment-limit";
export const LOCAL_LOG_RULE_CAP = "cap";
export const LOCAL_LOG_RULE_WRITE = "write";
export const LOCAL_LOG_RULE_ENCODE = "encode";
export const LOCAL_LOG_RULE_INVALID = "invalid";

/** Why a line was not written. Never carries content: the directory, a rule and an errno code. */
export interface LocalLogError {
  path: string;
  rule: string;
  code?: string;
}

/** The one stderr line for a local-log failure: directory, rule and errno code, never content. */
export function localLogErrorLine(e: LocalLogError): string {
  const code = e.code === undefined ? "" : `: ${e.code}`;
  return `tevel-telemetry: telemetry local log: ${e.path}: ${e.rule}${code}\n`;
}

/** Receives every failure; onceReporter writes only the first. */
export type LocalLogReporter = (e: LocalLogError) => void;

/** A reporter writing the first failure it receives, as one line, and ignoring the rest. */
export function onceReporter(write: (s: string) => void): LocalLogReporter {
  let done = false;
  return (e) => {
    if (done) return;
    done = true;
    try {
      write(localLogErrorLine(e));
    } catch {
      // nothing to do
    }
  };
}

/**
 * $XDG_STATE_HOME/lotan/telemetry when XDG_STATE_HOME is absolute (verbatim), else
 * <home>/.local/state/lotan/telemetry with home from HOME (or the user database) and its
 * existing prefix symlink-resolved; each under shachar/ in place of lotan/ while only that legacy
 * tree exists (xdgAppPath). "" when no absolute home exists (Go LocalLogDir).
 */
export function localLogDir(env: Env, f: OTLPFs = nodeOTLPFs): string {
  const xdg = env.XDG_STATE_HOME ?? "";
  if (path.isAbsolute(xdg)) return xdgAppPath(xdg, "telemetry", f);
  let home = env.HOME ?? "";
  if (home === "") home = f.homedir() ?? "";
  if (!path.isAbsolute(home)) return "";
  const resolved = resolvePrefix(home, f);
  return resolved === undefined ? "" : xdgAppPath(path.join(resolved, ".local", "state"), "telemetry", f);
}

/** The segment limit for a cap: min(4194304, cap/8), at least 1. */
export function localLogSegmentLimit(maxBytes: number): number {
  return Math.max(1, Math.min(LOCAL_LOG_MAX_SEGMENT, Math.floor(maxBytes / 8)));
}

const ROTATED = /^(traces|metrics|logs)-([0-9]{8}T[0-9]{6}Z)-[0-9a-f]{8}\.jsonl$/;
/** Fresh rotated names tried before a rotation gives up. */
const ROTATE_ATTEMPTS = 8;
/** Random bytes in a rotated name's suffix (8 lowercase hex digits). */
const ROTATE_SUFFIX_BYTES = 4;
const LF = 0x0a;
const CR = 0x0d;

type Opened = { fd: number; size: number };
type RotatedFile = { name: string; stamp: string; size: number };

function errCode(e: unknown): string | undefined {
  return typeof e === "object" && e !== null && "code" in e ? String((e as { code: unknown }).code) : undefined;
}

/** UTC yyyymmddThhmmssZ. */
function stamp(ms: number): string {
  return new Date(ms).toISOString().replace(/[-:]/g, "").replace(/\.\d{3}Z$/, "Z");
}

class Refusal {
  readonly rule: string;
  readonly code: string | undefined;
  constructor(rule: string, code?: string) {
    this.rule = rule;
    this.code = code;
  }
}

export interface LocalLogOptions {
  /** The uid the directory and active files must belong to (process.getuid()). */
  uid: number | undefined;
  report: LocalLogReporter;
  now?: () => number;
  randomHex?: (bytes: number) => string;
}

/** A rolling OTLP JSON-lines writer over one directory; holds no descriptor between appends. */
export class LocalLog {
  readonly dir: string;
  readonly maxBytes: number;
  readonly segment: number;
  private readonly o: LocalLogOptions;

  constructor(dir: string, maxBytes: number, o: LocalLogOptions) {
    this.dir = path.normalize(dir);
    this.maxBytes = maxBytes;
    this.segment = localLogSegmentLimit(maxBytes);
    this.o = o;
  }

  /**
   * Appends record and a newline as one line of signal's active file, rotating and deleting the
   * oldest rotated files first. Returns the failure (already reported) or undefined. Never throws.
   * An undefined record (an export request that could not be encoded) is the encode failure.
   */
  append(signal: Signal, record: Uint8Array | undefined): LocalLogError | undefined {
    if (this.maxBytes <= 0) return undefined;
    let r: Refusal | undefined;
    try {
      r = record === undefined ? new Refusal(LOCAL_LOG_RULE_ENCODE) : this.appendLine(signal, record);
    } catch (e) {
      r = new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
    }
    if (r === undefined) return undefined;
    const err: LocalLogError = { path: this.dir, rule: r.rule };
    if (r.code !== undefined) err.code = r.code;
    this.o.report(err);
    return err;
  }

  /** A record is writable when the directory is absolute, the signal known and it holds no line break. */
  private validLine(signal: Signal, record: Uint8Array): boolean {
    return path.isAbsolute(this.dir) && (SIGNALS as readonly string[]).includes(signal) && !record.includes(LF) && !record.includes(CR);
  }

  private appendLine(signal: Signal, record: Uint8Array): Refusal | undefined {
    if (!this.validLine(signal, record)) return new Refusal(LOCAL_LOG_RULE_INVALID);
    const line = Buffer.concat([record, Buffer.from("\n")]);
    if (line.length > this.segment) return new Refusal(LOCAL_LOG_RULE_SEGMENT);
    const dirProblem = this.checkDir();
    if (dirProblem !== undefined) return dirProblem;
    const opened = this.rotateIfNeeded(signal, path.join(this.dir, `${signal}.jsonl`), line);
    if (opened instanceof Refusal) return opened;
    try {
      return this.enforceCap(line.length) ?? writeLine(opened.fd, line);
    } finally {
      try {
        fs.closeSync(opened.fd);
      } catch {
        // nothing to do
      }
    }
  }

  /** Opens the active file, rotating it first (and reopening) when line would take it past S. */
  private rotateIfNeeded(signal: Signal, active: string, line: Buffer): Opened | Refusal {
    const opened = this.openActive(active);
    if (opened instanceof Refusal || opened.size + line.length <= this.segment) return opened;
    fs.closeSync(opened.fd);
    return this.rotate(signal, active) ?? this.openActive(active);
  }

  /** Walks the directory from "/" without following a link, creating missing components 0700. */
  private checkDir(): Refusal | undefined {
    let cur = path.parse(this.dir).root;
    let st: fs.Stats | undefined;
    for (const el of this.dir.slice(cur.length).split(path.sep)) {
      if (el === "") continue;
      cur = path.join(cur, el);
      const got = lstatOrCreate(cur);
      if (got instanceof Refusal) return got;
      st = got;
      if (st.isSymbolicLink()) return new Refusal(LOCAL_LOG_RULE_SYMLINK);
      if (!st.isDirectory()) return new Refusal(LOCAL_LOG_RULE_NOT_DIRECTORY);
    }
    if (st === undefined) return new Refusal(LOCAL_LOG_RULE_INVALID);
    return this.ownerRule(st);
  }

  private ownerRule(st: fs.Stats): Refusal | undefined {
    if (this.o.uid === undefined || st.uid !== this.o.uid) return new Refusal(LOCAL_LOG_RULE_OWNER);
    if ((st.mode & 0o077) !== 0) return new Refusal(LOCAL_LOG_RULE_MODE);
    return undefined;
  }

  /** Opens (creating 0600) the active file for appending without following a link. */
  private openActive(p: string): Opened | Refusal {
    const c = fs.constants;
    let fd: number;
    try {
      fd = fs.openSync(p, c.O_WRONLY | c.O_APPEND | c.O_CREAT | c.O_NOFOLLOW | c.O_NONBLOCK, 0o600);
    } catch (e) {
      return new Refusal(errCode(e) === "ELOOP" ? LOCAL_LOG_RULE_SYMLINK : LOCAL_LOG_RULE_UNWRITABLE, errCode(e) === "ELOOP" ? undefined : errCode(e));
    }
    let st: fs.Stats;
    try {
      st = fs.fstatSync(fd);
    } catch (e) {
      fs.closeSync(fd);
      return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
    }
    const rule = st.isFile() ? this.ownerRule(st) : new Refusal(LOCAL_LOG_RULE_NOT_REGULAR);
    if (rule !== undefined) {
      fs.closeSync(fd);
      return rule;
    }
    return { fd, size: st.size };
  }

  /** Renames the active file to a fresh rotated name; a file another process renamed is no error. */
  private rotate(signal: Signal, active: string): Refusal | undefined {
    const now = this.o.now ?? Date.now;
    const randomHex = this.o.randomHex ?? ((n: number) => randomBytes(n).toString("hex"));
    for (let i = 0; i < ROTATE_ATTEMPTS; i++) {
      const name = path.join(this.dir, `${signal}-${stamp(now())}-${randomHex(ROTATE_SUFFIX_BYTES)}.jsonl`);
      // Reserve the name first, so a suffix collision never overwrites an older segment.
      let fd: number;
      try {
        fd = fs.openSync(name, fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL, 0o600);
      } catch (e) {
        if (errCode(e) === "EEXIST") continue;
        return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
      }
      fs.closeSync(fd);
      try {
        fs.renameSync(active, name);
      } catch (e) {
        try {
          fs.unlinkSync(name);
        } catch {
          // nothing to do
        }
        if (errCode(e) !== "ENOENT") return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
      }
      return undefined;
    }
    return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, "EEXIST");
  }

  /** Deletes rotated files oldest first until every *.jsonl plus pending fits the cap. */
  private enforceCap(pending: number): Refusal | undefined {
    const scanned = this.scanJsonl();
    if (scanned instanceof Refusal) return scanned;
    const total = this.deleteOldest(scanned.rotated, scanned.total, pending);
    return total + pending > this.maxBytes ? new Refusal(LOCAL_LOG_RULE_CAP) : undefined;
  }

  /** The size of every regular *.jsonl in the directory and its rotated files, oldest first. */
  private scanJsonl(): { total: number; rotated: RotatedFile[] } | Refusal {
    let names: string[];
    try {
      names = fs.readdirSync(this.dir);
    } catch (e) {
      return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
    }
    let total = 0;
    const rotated: RotatedFile[] = [];
    for (const name of names) {
      const st = name.endsWith(".jsonl") ? lstatQuiet(path.join(this.dir, name)) : undefined;
      if (st === undefined || !st.isFile()) continue;
      total += st.size;
      const m = ROTATED.exec(name);
      if (m !== null) rotated.push({ name, stamp: m[2]!, size: st.size });
    }
    const cmp = (a: string, b: string): number => (a < b ? -1 : a > b ? 1 : 0);
    rotated.sort((a, b) => cmp(a.stamp, b.stamp) || cmp(a.name, b.name));
    return { total, rotated };
  }

  /** Deletes rotated (oldest first) until total plus pending fits the cap; returns the new total. */
  private deleteOldest(rotated: readonly RotatedFile[], total: number, pending: number): number {
    for (const f of rotated) {
      if (total + pending <= this.maxBytes) break;
      try {
        fs.unlinkSync(path.join(this.dir, f.name));
        total -= f.size;
      } catch (e) {
        if (errCode(e) === "ENOENT") total -= f.size;
      }
    }
    return total;
  }
}

/** lstat, or undefined when the entry cannot be read (it vanished). */
function lstatQuiet(p: string): fs.Stats | undefined {
  try {
    return fs.lstatSync(p);
  } catch {
    return undefined;
  }
}

/** lstat of one directory component, creating it 0700 when missing. */
function lstatOrCreate(cur: string): fs.Stats | Refusal {
  try {
    return fs.lstatSync(cur);
  } catch (e) {
    if (errCode(e) !== "ENOENT") return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
  }
  try {
    fs.mkdirSync(cur, { mode: 0o700 });
  } catch (e) {
    if (errCode(e) !== "EEXIST") return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
  }
  try {
    return fs.lstatSync(cur);
  } catch (e) {
    return new Refusal(LOCAL_LOG_RULE_UNWRITABLE, errCode(e));
  }
}

/** One write of line; a short or failed write is the write failure. */
function writeLine(fd: number, line: Buffer): Refusal | undefined {
  let w: number;
  try {
    w = fs.writeSync(fd, line);
  } catch (e) {
    return new Refusal(LOCAL_LOG_RULE_WRITE, errCode(e));
  }
  return w === line.length ? undefined : new Refusal(LOCAL_LOG_RULE_WRITE);
}

/** Encodes one export request as OTLP JSON and appends it; undefined when the encoder fails. */
function appendRequest(log: LocalLog, signal: Signal, encode: () => Uint8Array | undefined): ExportResult {
  let bytes: Uint8Array | undefined;
  try {
    bytes = encode();
  } catch {
    bytes = undefined;
  }
  const err = log.append(signal, bytes);
  if (err === undefined) return { code: ExportResultCode.SUCCESS };
  return { code: ExportResultCode.FAILED, error: new Error(`telemetry local log: ${err.rule}`) };
}

/** Appends every span export request to traces.jsonl instead of sending it. */
export function localLogSpanExporter(log: LocalLog): SpanExporter {
  return {
    export(spans: ReadableSpan[], resultCallback: (result: ExportResult) => void): void {
      resultCallback(appendRequest(log, "traces", () => JsonTraceSerializer.serializeRequest(spans)));
    },
    shutdown: () => Promise.resolve(),
    forceFlush: () => Promise.resolve(),
  };
}

/** Appends every metric export request to metrics.jsonl instead of sending it. */
export function localLogMetricExporter(log: LocalLog): PushMetricExporter {
  return {
    export(metrics: ResourceMetrics, resultCallback: (result: ExportResult) => void): void {
      resultCallback(appendRequest(log, "metrics", () => JsonMetricsSerializer.serializeRequest(metrics)));
    },
    shutdown: () => Promise.resolve(),
    forceFlush: () => Promise.resolve(),
  };
}

/** Appends every log export request to logs.jsonl instead of sending it. */
export function localLogLogExporter(log: LocalLog): LogRecordExporter {
  return {
    export(logs: ReadableLogRecord[], resultCallback: (result: ExportResult) => void): void {
      resultCallback(appendRequest(log, "logs", () => JsonLogsSerializer.serializeRequest(logs)));
    },
    shutdown: () => Promise.resolve(),
    forceFlush: () => Promise.resolve(),
  };
}
