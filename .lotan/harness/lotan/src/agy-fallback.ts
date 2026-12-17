// The google-ai-ultra -> agy fallback latch, Pi side: one user-wide file (~/.lotan/agy-fallback.json)
// shared with the Go scheduler, conductor and CLI (internal/usage/fallback.go owns the schema).
//
// registerAgyFallback(pi) is telemetry-independent: on each google-ai-ultra assistant message_end it
// records an HTTP 429 (latching at once on monthly/quota exhaustion, else on the second 429 inside
// five minutes) or, after a clean turn while the latch is off, clears the recent-429 window.
//
// Every read-modify-write runs under an exclusive flock on the sibling ~/.lotan/agy-fallback.lock, the
// same advisory lock the Go writers take. Node has no flock, so the lock is taken by util-linux
// `flock -w 2 3` on an inherited descriptor: a flock belongs to the open file description, which
// this process keeps after the helper exits, so the lock is held until this side closes it. When
// the lock cannot be taken (busy, helper missing) nothing is written. The file is replaced atomically
// (0600 temp, fsync, rename, directory fsync) inside a same-user 0700 ~/.lotan. Readers fail closed:
// a missing, unsafe, oversized or corrupt file reads as inactive. Nothing here throws.
import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import { constants } from "node:fs";
import { mkdir, open, rename, unlink } from "node:fs/promises";
import type { FileHandle } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";

export const AGY_FALLBACK_VERSION = 1;
/** A larger file is refused, never truncated (Go MaxFallbackBytes). */
export const MAX_FALLBACK_BYTES = 16384;
/** Sliding window in which consecutive 429s latch (Go FallbackWindow). */
export const FALLBACK_WINDOW_MS = 5 * 60 * 1000;
export const FALLBACK_CONSECUTIVE_429S = 2;
export const MAX_RECENT_429 = 8;
export const PROVIDER_GOOGLE_AI_ULTRA = "google-ai-ultra";

const PRIVATE_ROOT = ".lotan";
const FILE_NAME = "agy-fallback.json";
const LOCK_NAME = "agy-fallback.lock";
const LOCK_WAIT_SECONDS = "2";

const HTTP_429 = /\b429\b|too many requests|resource_exhausted|rate.?limit/i;
const QUOTA_EXHAUSTED = /monthly|quota|billing|resource_exhausted|limit\s+exceeded|exhausted/i;

export interface AgyFallbackState {
  version: number;
  active: boolean;
  /** "auto", "manual" or "" when inactive. */
  source: string;
  /** "quota-exhausted", "consecutive-429", "manual" or "" when inactive. */
  reason: string;
  latchedAtMs: number;
  /** Auto latch: 00:00 UTC on the 1st of the next month. 0 for a manual latch and when inactive. */
  expiresAtMs: number;
  recent429Ms: number[];
  note: string;
}

export interface AgyFallbackView {
  /** Whether the latch is in force at the read time (an expired auto latch is not). */
  active: boolean;
  /** The decoded file; null when missing, unsafe or invalid. */
  state: AgyFallbackState | null;
}

const INACTIVE: AgyFallbackView = { active: false, state: null };

function emptyState(): AgyFallbackState {
  return { version: AGY_FALLBACK_VERSION, active: false, source: "", reason: "", latchedAtMs: 0, expiresAtMs: 0, recent429Ms: [], note: "" };
}

/** 00:00:00 UTC on the 1st of the month after nowMs's (December rolls into January). */
export function nextMonthResetUTC(nowMs: number): number {
  const d = new Date(nowMs);
  return Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1, 0, 0, 0, 0);
}

/** Go AgyFallbackState.IsActive: active, and not an auto latch past its expiry. */
export function isFallbackActive(s: AgyFallbackState | null, nowMs: number): boolean {
  return s !== null && s.active && (s.source !== "auto" || s.expiresAtMs === 0 || nowMs < s.expiresAtMs);
}

function isObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** The file's state, or null when it is not a version-1 latch Go would decode. */
export function decodeAgyFallback(raw: Buffer): AgyFallbackState | null {
  if (raw.length > MAX_FALLBACK_BYTES) return null;
  let doc: unknown;
  try {
    doc = JSON.parse(raw.toString("utf8"));
  } catch {
    return null;
  }
  if (!isObject(doc) || doc.version !== AGY_FALLBACK_VERSION) return null;
  const s = emptyState();
  const int = (v: unknown): v is number => typeof v === "number" && Number.isSafeInteger(v);
  for (const [key, check] of [
    ["active", (v: unknown) => typeof v === "boolean"],
    ["source", (v: unknown) => typeof v === "string"],
    ["reason", (v: unknown) => typeof v === "string"],
    ["note", (v: unknown) => typeof v === "string"],
    ["latchedAtMs", int],
    ["expiresAtMs", int],
  ] as const) {
    const v = doc[key];
    if (v === undefined || v === null) continue;
    if (!check(v)) return null;
    (s as unknown as Record<string, unknown>)[key] = v;
  }
  const recent = doc.recent429Ms;
  if (recent !== undefined && recent !== null) {
    if (!Array.isArray(recent) || !recent.every(int)) return null;
    s.recent429Ms = recent.slice(-MAX_RECENT_429);
  }
  return s;
}

const missing = (error: unknown): boolean => isObject(error) && error.code === "ENOENT";

function privateOwner(st: { uid: number }): boolean {
  return typeof process.getuid === "function" && st.uid === process.getuid();
}

/** The opened ~/.lotan when it is a same-user 0700 real directory; created when `create`. */
async function openPrivateRoot(home: string, create: boolean): Promise<FileHandle | null | "absent"> {
  if (process.platform !== "linux" || typeof process.getuid !== "function") return null;
  const path = join(home, PRIVATE_ROOT);
  if (create) {
    try {
      await mkdir(path, { mode: 0o700 });
    } catch {
      // exists already, or unusable: the open below decides
    }
  }
  let dir: FileHandle;
  try {
    dir = await open(path, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
  } catch (error) {
    return missing(error) ? "absent" : null;
  }
  try {
    const st = await dir.stat();
    if (st.isDirectory() && privateOwner(st) && (st.mode & 0o077) === 0) return dir;
  } catch {
    // fall through to close
  }
  await dir.close().catch(() => {});
  return null;
}

/** The state at `${anchor}/agy-fallback.json`; null when unsafe or invalid, undefined when missing. */
async function readAt(anchor: string): Promise<AgyFallbackState | null | undefined> {
  let file: FileHandle | undefined;
  try {
    try {
      file = await open(`${anchor}/${FILE_NAME}`, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    } catch (error) {
      return missing(error) ? undefined : null;
    }
    const st = await file.stat();
    if (!st.isFile() || !privateOwner(st) || (st.mode & 0o077) !== 0 || st.size > MAX_FALLBACK_BYTES) return null;
    const buf = Buffer.alloc(MAX_FALLBACK_BYTES + 1);
    let length = 0;
    while (length < buf.length) {
      const { bytesRead } = await file.read(buf, length, buf.length - length, length);
      if (!bytesRead) break;
      length += bytesRead;
    }
    return decodeAgyFallback(buf.subarray(0, length));
  } catch {
    return null;
  } finally {
    await file?.close().catch(() => {});
  }
}

/**
 * Read ~/.lotan/agy-fallback.json without creating or repairing anything. A missing, unsafe or
 * invalid file reads as inactive.
 */
export async function readAgyFallback(nowMs: number, home: string = homedir()): Promise<AgyFallbackView> {
  const dir = await openPrivateRoot(home, false);
  if (dir === null || dir === "absent") return INACTIVE;
  try {
    const state = (await readAt(`/proc/self/fd/${dir.fd}`)) ?? null;
    return { active: isFallbackActive(state, nowMs), state };
  } catch {
    return INACTIVE;
  } finally {
    await dir.close().catch(() => {});
  }
}

/** Takes the exclusive flock on `lock` through util-linux flock(1); false when it is not taken in time. */
function lockDescriptor(lock: FileHandle): Promise<boolean> {
  return new Promise((resolve) => {
    try {
      const child = spawn("flock", ["-x", "-w", LOCK_WAIT_SECONDS, "3"], { stdio: ["ignore", "ignore", "ignore", lock.fd] });
      child.once("error", () => resolve(false));
      child.once("exit", (code) => resolve(code === 0));
    } catch {
      resolve(false);
    }
  });
}

/**
 * The locked read-modify-write: `update` receives the current state (empty when missing or invalid)
 * and returns the replacement, or null to leave the file alone. Returns whether a write landed.
 */
export async function updateAgyFallback(update: (cur: AgyFallbackState) => AgyFallbackState | null, home: string = homedir()): Promise<boolean> {
  const dir = await openPrivateRoot(home, true);
  if (dir === null || dir === "absent") return false;
  const anchor = `/proc/self/fd/${dir.fd}`;
  let lock: FileHandle | undefined;
  let tmp: string | undefined;
  try {
    lock = await open(`${anchor}/${LOCK_NAME}`, constants.O_RDWR | constants.O_CREAT | constants.O_NOFOLLOW | constants.O_NONBLOCK, 0o600);
    const lst = await lock.stat();
    if (!lst.isFile() || !privateOwner(lst) || (lst.mode & 0o077) !== 0) return false;
    if (!(await lockDescriptor(lock))) return false;

    const next = update((await readAt(anchor)) ?? emptyState());
    if (next === null) return false;
    const out: AgyFallbackState = { ...next, version: AGY_FALLBACK_VERSION, recent429Ms: next.recent429Ms ?? [] };
    const text = JSON.stringify({
      version: out.version,
      active: out.active,
      source: out.source,
      reason: out.reason,
      latchedAtMs: out.latchedAtMs,
      expiresAtMs: out.expiresAtMs,
      recent429Ms: out.recent429Ms,
      note: out.note,
    });
    if (Buffer.byteLength(text, "utf8") > MAX_FALLBACK_BYTES) return false;

    tmp = `${anchor}/${FILE_NAME}.tmp-${process.pid}-${randomBytes(4).toString("hex")}`;
    const fh = await open(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    try {
      await fh.writeFile(text);
      await fh.sync();
    } finally {
      await fh.close();
    }
    await rename(tmp, `${anchor}/${FILE_NAME}`);
    tmp = undefined;
    await dir.sync().catch(() => {});
    return true;
  } catch {
    return false;
  } finally {
    if (tmp !== undefined) await unlink(tmp).catch(() => {});
    // Closing the only remaining descriptor of the lock's open file description releases the flock.
    await lock?.close().catch(() => {});
    await dir.close().catch(() => {});
  }
}

/**
 * Go RecordAgyFallback429: record one google-ai-ultra 429 at nowMs and latch when the rule is met.
 * An active latch (auto or manual) is left untouched.
 */
export function recordAgyFallback429(nowMs: number, quotaExhausted: boolean, home?: string): Promise<boolean> {
  return updateAgyFallback((cur) => {
    if (isFallbackActive(cur, nowMs)) return null;
    const recent = cur.recent429Ms.filter((ts) => nowMs - ts >= 0 && nowMs - ts <= FALLBACK_WINDOW_MS);
    recent.push(nowMs);
    const next = { ...emptyState(), recent429Ms: recent.slice(-MAX_RECENT_429) };
    const reason = quotaExhausted ? "quota-exhausted" : next.recent429Ms.length >= FALLBACK_CONSECUTIVE_429S ? "consecutive-429" : "";
    if (reason !== "") Object.assign(next, { active: true, source: "auto", reason, latchedAtMs: nowMs, expiresAtMs: nextMonthResetUTC(nowMs) });
    return next;
  }, home);
}

/** A clean google-ai-ultra turn breaks the consecutive-429 run; an active latch is never cleared. */
function clearRecent429(nowMs: number, home?: string): Promise<boolean> {
  return updateAgyFallback((cur) => (isFallbackActive(cur, nowMs) || cur.recent429Ms.length === 0 ? null : { ...cur, recent429Ms: [] }), home);
}

/** [is an HTTP 429, is a monthly/quota exhaustion] for an assistant error message. */
export function classify429(msg: Record<string, unknown>): [boolean, boolean] {
  const text = typeof msg.errorMessage === "string" ? msg.errorMessage : "";
  const status = [msg.status, msg.statusCode, msg.httpStatus].some((v) => v === 429);
  const is429 = status || HTTP_429.test(text);
  return [is429, is429 && QUOTA_EXHAUSTED.test(text)];
}

type Api = { on: (event: string, handler: (event: any, ctx: any) => unknown) => unknown };

export interface AgyFallbackDeps {
  now?: () => number;
  home?: string;
}

/**
 * Observe google-ai-ultra assistant message_end events and keep the latch file current. The work
 * runs off the turn (queued, one at a time); `settled()` resolves once everything queued so far is
 * done.
 */
export function registerAgyFallback(pi: Api, deps: AgyFallbackDeps = {}): { settled: () => Promise<void> } {
  const now = deps.now ?? Date.now;
  let queue: Promise<unknown> = Promise.resolve();
  const enqueue = (work: () => Promise<unknown>) => {
    queue = queue.then(work).catch(() => {});
  };
  pi.on("message_end", (ev: unknown) => {
    try {
      const msg = isObject(ev) && isObject(ev.message) ? ev.message : undefined;
      if (msg === undefined || msg.role !== "assistant" || msg.provider !== PROVIDER_GOOGLE_AI_ULTRA) return undefined;
      const at = now();
      if (msg.stopReason === "error") {
        const [is429, quota] = classify429(msg);
        if (is429) enqueue(() => recordAgyFallback429(at, quota, deps.home));
        return undefined;
      }
      enqueue(async () => {
        // A plain read first: the common clean turn never takes the lock.
        const view = await readAgyFallback(at, deps.home);
        if (!view.active && (view.state?.recent429Ms.length ?? 0) > 0) await clearRecent429(at, deps.home);
      });
    } catch {
      // the latch must never break a turn
    }
    return undefined;
  });
  return { settled: () => queue.then(() => {}) };
}
