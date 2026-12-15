// The user OTLP config file (shachar/observability R13, design D1): the adapter's mirror of
// internal/telemetry/otlpfile.go and userfile.go. Both sides run the shared vectors
// files internal/telemetry/testdata/otlp-config-vectors.json and
// user-config-vectors.json, so a divergence is a test failure on whichever side drifted.
//
// The file holds at most the eleven keys of contract user-file-format: today's
// OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_PROTOCOL and OTEL_EXPORTER_OTLP_HEADERS, the three
// per-signal endpoints, and the file-only SHACHAR_TELEMETRY_DISABLED (the disabled marker),
// SHACHAR_TELEMETRY_SIGNALS_OFF, SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES(_ADD) and
// SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES. It is read once per register() and NEVER written into
// process.env: several child sessions can share one runner process, and every child process would
// inherit the token (design D2/D3). The SHACHAR_TELEMETRY_* keys are honoured from the file only,
// never from the environment. resolveOTLP is pure; readOTLPFile touches the filesystem only
// through the injectable OTLPFs seam.
//
// Refusal rules, checked in this order and reported by name only (never a value): not-regular,
// symlink, owner, mode, size, grammar, duplicate-key, headers, cleartext-endpoint, then the
// user-file rules (marker, signals, cap, attributes), each named "<KEY>: <rule>" as in Go.
// "unreadable" (an I/O error other than ENOENT/ELOOP) mirrors the Go-only rule so both sides
// refuse the same files.
import * as fs from "node:fs";
import { homedir as osHomedir } from "node:os";
import * as path from "node:path";
import { sdkDisabled } from "./env.ts";
import type { Env } from "./env.ts";

/**
 * Names an absolute otlp.env (the repository's private one) that replaces the user-global file.
 * LOTAN_OTLP_CONFIG_FILE_ENV is read first; the pre-Lotan OTLP_CONFIG_FILE_ENV when it is unset.
 */
export const LOTAN_OTLP_CONFIG_FILE_ENV = "LOTAN_OTLP_CONFIG_FILE";
export const OTLP_CONFIG_FILE_ENV = "SHACHAR_OTLP_CONFIG_FILE";
export const OTLP_ENDPOINT = "OTEL_EXPORTER_OTLP_ENDPOINT";
export const OTLP_PROTOCOL = "OTEL_EXPORTER_OTLP_PROTOCOL";
export const OTLP_HEADERS = "OTEL_EXPORTER_OTLP_HEADERS";
export const OTLP_TRACES_ENDPOINT = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT";
export const OTLP_METRICS_ENDPOINT = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT";
export const OTLP_LOGS_ENDPOINT = "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT";
export const DISABLED_KEY = "SHACHAR_TELEMETRY_DISABLED";
export const SIGNALS_OFF_KEY = "SHACHAR_TELEMETRY_SIGNALS_OFF";
export const ATTRIBUTES_KEY = "SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES";
export const ATTRIBUTES_ADD_KEY = "SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES_ADD";
export const LOCAL_LOG_CAP_KEY = "SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES";
/**
 * The file-only keys' two spellings (Go userfile.go): the reader accepts either per key (both for one
 * key is a duplicate-key refusal) and keeps the value under the SHACHAR_TELEMETRY_* spelling above.
 */
export const LEGACY_FILE_KEY_PREFIX = "SHACHAR_TELEMETRY_";
export const LOTAN_FILE_KEY_PREFIX = "LOTAN_TELEMETRY_";
/** The file-only telemetry namespace a lotan-namespace file carries (tevel or lotan). */
export const NAMESPACE_FILE_KEY = "LOTAN_TELEMETRY_NAMESPACE";
/** The OTEL routing keys the file may carry; each resolves environment-before-file. */
export const OTLP_KEYS = [
  OTLP_ENDPOINT,
  OTLP_PROTOCOL,
  OTLP_HEADERS,
  OTLP_TRACES_ENDPOINT,
  OTLP_METRICS_ENDPOINT,
  OTLP_LOGS_ENDPOINT,
] as const;
export type OTLPKey = (typeof OTLP_KEYS)[number];
/** Every key the file may carry, in Go's (and the renderer's) order. */
export const USER_FILE_KEYS = [
  ...OTLP_KEYS,
  DISABLED_KEY,
  SIGNALS_OFF_KEY,
  ATTRIBUTES_KEY,
  ATTRIBUTES_ADD_KEY,
  LOCAL_LOG_CAP_KEY,
] as const;
/** The file-only keys under their legacy spelling. */
const FILE_ONLY_KEYS = [DISABLED_KEY, SIGNALS_OFF_KEY, ATTRIBUTES_KEY, ATTRIBUTES_ADD_KEY, LOCAL_LOG_CAP_KEY] as const;
/** The LOTAN_TELEMETRY_* spelling of a file-only key. */
export function lotanFileKey(k: string): string {
  return LOTAN_FILE_KEY_PREFIX + k.slice(LEGACY_FILE_KEY_PREFIX.length);
}
/** Every key the file grammar accepts: USER_FILE_KEYS, the lotan spellings and the namespace key. */
const ACCEPTED_FILE_KEYS: readonly string[] = [...USER_FILE_KEYS, ...FILE_ONLY_KEYS.map(lotanFileKey), NAMESPACE_FILE_KEY];
/** The endpoint keys, in general, traces, metrics, logs order. */
export const ENDPOINT_KEYS = [OTLP_ENDPOINT, OTLP_TRACES_ENDPOINT, OTLP_METRICS_ENDPOINT, OTLP_LOGS_ENDPOINT] as const;
/** The local log's cap when SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES is absent: 100 MiB. */
export const DEFAULT_LOCAL_LOG_MAX_BYTES = 104857600;
/** The signals, in traces, metrics, logs order (SHACHAR_TELEMETRY_SIGNALS_OFF and OTLP/HTTP paths). */
export const SIGNALS = ["traces", "metrics", "logs"] as const;

export const RULE_NOT_REGULAR = "not-regular";
export const RULE_SYMLINK = "symlink";
export const RULE_OWNER = "owner";
export const RULE_MODE = "mode";
export const RULE_SIZE = "size";
export const RULE_GRAMMAR = "grammar";
export const RULE_DUPLICATE_KEY = "duplicate-key";
export const RULE_HEADERS = "headers";
export const RULE_CLEARTEXT_ENDPOINT = "cleartext-endpoint";
export const RULE_UNREADABLE = "unreadable";

export const MAX_OTLP_FILE_SIZE = 16384;

/** Why the file was ignored. Never carries a file value. */
export interface OTLPProblem {
  path: string;
  rule: string;
}

/** The outcome of reading the file: values when accepted, problem when refused, neither when absent. */
export interface OTLPFile {
  path: string;
  values?: Record<string, string>;
  problem?: OTLPProblem;
}

export type OTLPSource = "env" | "file";

/** One effective setting; source is undefined (and value "") when neither side set it. */
export interface OTLPValue {
  value: string;
  source?: OTLPSource;
}

export interface OTLPSettings {
  endpoint: OTLPValue;
  protocol: OTLPValue;
  headers: OTLPValue;
  tracesEndpoint: OTLPValue;
  metricsEndpoint: OTLPValue;
  logsEndpoint: OTLPValue;
  /** The accepted file carries SHACHAR_TELEMETRY_DISABLED: every routing value above is empty. */
  disabled: boolean;
  /** OTEL_SDK_DISABLED=true in the environment: no SDK and no local log. */
  sdkDisabled: boolean;
  /** File only: these signals stay off even when the environment names an endpoint for them. */
  signalsOff: Signal[];
  /** File only: local-class attributes, set over the base resource. */
  resourceAttributes: Record<string, string>;
  /** File only: committed-class attributes, added where the base resource has no such key. */
  resourceAttributesAdd: Record<string, string>;
  /** File only: the local log's cap (DEFAULT_LOCAL_LOG_MAX_BYTES when absent; 0 writes nothing). */
  localLogMaxBytes: number;
  /** File only: LOTAN_TELEMETRY_NAMESPACE ("tevel" or "lotan"), undefined when absent. */
  namespace?: string;
  problem?: OTLPProblem;
}

/** The one stderr line for a refused file: path and rule, never a value. */
export function problemLine(p: OTLPProblem): string {
  return `tevel-telemetry: telemetry config file ignored: ${p.path}: ${p.rule}\n`;
}

/** Filesystem seam of the path lookup and the reader (tests inject failures). */
export interface OTLPFs {
  lstat(p: string): fs.Stats;
  stat(p: string): fs.Stats;
  realpath(p: string): string;
  open(p: string, flags: number): number;
  fstat(fd: number): fs.Stats;
  read(fd: number, buf: Buffer, offset: number, length: number): number;
  close(fd: number): void;
  getuid(): number | undefined;
  homedir(): string | undefined;
}

export const nodeOTLPFs: OTLPFs = {
  lstat: (p) => fs.lstatSync(p),
  stat: (p) => fs.statSync(p),
  realpath: (p) => fs.realpathSync.native(p),
  open: (p, flags) => fs.openSync(p, flags),
  fstat: (fd) => fs.fstatSync(fd),
  read: (fd, buf, offset, length) => fs.readSync(fd, buf, offset, length, null),
  close: (fd) => fs.closeSync(fd),
  getuid: () => process.getuid?.(),
  homedir: () => {
    try {
      return osHomedir();
    } catch {
      return undefined;
    }
  },
};

function errCode(e: unknown): string | undefined {
  return typeof e === "object" && e !== null && "code" in e ? String((e as { code: unknown }).code) : undefined;
}

/**
 * The absolute path with its longest existing prefix symlink-resolved and the missing tail
 * re-appended, or undefined on a dangling symlink or a non-ENOENT failure (Go fspath.ResolvePrefix).
 */
export function resolvePrefix(p: string, f: OTLPFs = nodeOTLPFs): string | undefined {
  let existing = path.resolve(p);
  const tail: string[] = [];
  for (;;) {
    try {
      return path.join(f.realpath(existing), ...tail);
    } catch (e) {
      if (errCode(e) !== "ENOENT") return undefined;
    }
    try {
      f.lstat(existing);
      return undefined; // it exists but does not resolve: a dangling symlink
    } catch {
      // absent: walk up
    }
    const parent = path.dirname(existing);
    if (parent === existing) return undefined;
    tail.unshift(path.basename(existing));
    existing = parent;
  }
}

/** XDG application directories: XDG_APP_DIR preferred, LEGACY_XDG_APP_DIR while only it exists. */
export const XDG_APP_DIR = "lotan";
export const LEGACY_XDG_APP_DIR = "shachar";

/**
 * base/<app>/leaf, the application directory chosen as Go xdgAppDirFor does: lotan when
 * base/lotan/leaf exists, else shachar when base/shachar/leaf exists, else lotan when base/lotan
 * exists, else shachar when base/shachar exists, else lotan. Existence is an lstat that does not
 * fail with ENOENT, so a planted link at the lotan path still selects it (and is then refused).
 */
export function xdgAppPath(base: string, leaf: string, f: OTLPFs = nodeOTLPFs): string {
  const exists = (p: string): boolean => {
    try {
      f.lstat(p);
      return true;
    } catch (e) {
      return errCode(e) !== "ENOENT";
    }
  };
  for (const candidate of [
    path.join(XDG_APP_DIR, leaf),
    path.join(LEGACY_XDG_APP_DIR, leaf),
    XDG_APP_DIR,
    LEGACY_XDG_APP_DIR,
  ]) {
    if (exists(path.join(base, candidate))) return path.join(base, candidate.split(path.sep)[0]!, leaf);
  }
  return path.join(base, XDG_APP_DIR, leaf);
}

/**
 * LOTAN_OTLP_CONFIG_FILE, else SHACHAR_OTLP_CONFIG_FILE, when it is an absolute path (the
 * repository's private otlp.env, read under the same symlink/owner/0600 checks as the user file; a
 * relative value is ignored), else <config>/lotan/otlp.env — <config>/shachar/otlp.env while only
 * the legacy one exists (xdgAppPath) — where <config> is $XDG_CONFIG_HOME when absolute (used
 * verbatim), else <home>/.config with home from HOME (or the user database) and its existing prefix
 * symlink-resolved, as the install scope resolves it. "" when no absolute home exists.
 */
export function otlpFilePath(env: Env, f: OTLPFs = nodeOTLPFs): string {
  for (const key of [LOTAN_OTLP_CONFIG_FILE_ENV, OTLP_CONFIG_FILE_ENV]) {
    const override = env[key] ?? "";
    if (path.isAbsolute(override)) return override;
  }
  const xdg = env.XDG_CONFIG_HOME ?? "";
  if (path.isAbsolute(xdg)) return xdgAppPath(xdg, "otlp.env", f);
  let home = env.HOME ?? "";
  if (home === "") home = f.homedir() ?? "";
  if (!path.isAbsolute(home)) return "";
  const resolved = resolvePrefix(home, f);
  return resolved === undefined ? "" : xdgAppPath(path.join(resolved, ".config"), "otlp.env", f);
}

/** Lexical and post-lstat checks before opening; "missing" for an absent file. */
function preOpenRule(p: string, f: OTLPFs): string | "missing" | undefined {
  let li: fs.Stats;
  try {
    li = f.lstat(p);
  } catch (e) {
    return errCode(e) === "ENOENT" ? "missing" : RULE_UNREADABLE;
  }
  let regular = false;
  try {
    regular = f.stat(p).isFile();
  } catch {
    regular = false;
  }
  if (!regular) return RULE_NOT_REGULAR;
  if (li.isSymbolicLink()) return RULE_SYMLINK;
  return undefined;
}

/** The post-open fstat checks, in order: not-regular, owner, mode, size. */
function fileInfoRule(st: fs.Stats, uid: number | undefined): string | undefined {
  if (!st.isFile()) return RULE_NOT_REGULAR;
  if (uid === undefined || st.uid !== uid) return RULE_OWNER;
  if ((st.mode & 0o077) !== 0) return RULE_MODE;
  if (st.size > MAX_OTLP_FILE_SIZE) return RULE_SIZE;
  return undefined;
}

function refused(p: string, rule: string): OTLPFile {
  return { path: p, problem: { path: p, rule } };
}

/** Reads at most limit bytes from fd. */
function readUpTo(fd: number, limit: number, f: OTLPFs): Buffer {
  const buf = Buffer.alloc(limit);
  let n = 0;
  while (n < limit) {
    const got = f.read(fd, buf, n, limit - n);
    if (got === 0) break;
    n += got;
  }
  return buf.subarray(0, n);
}

/** Reads the file under the strict grammar. An absent file (or path "") is not a problem. */
export function readOTLPFile(p: string, f: OTLPFs = nodeOTLPFs): OTLPFile {
  if (p === "") return { path: "" };
  const pre = preOpenRule(p, f);
  if (pre === "missing") return { path: p };
  if (pre !== undefined) return refused(p, pre);
  let fd: number;
  try {
    const c = fs.constants;
    fd = f.open(p, c.O_RDONLY | c.O_NOFOLLOW | c.O_NONBLOCK);
  } catch (e) {
    return refused(p, errCode(e) === "ELOOP" ? RULE_SYMLINK : RULE_UNREADABLE);
  }
  try {
    let data: Buffer;
    try {
      const rule = fileInfoRule(f.fstat(fd), f.getuid());
      if (rule !== undefined) return refused(p, rule);
      data = readUpTo(fd, MAX_OTLP_FILE_SIZE + 1, f);
    } catch {
      return refused(p, RULE_UNREADABLE);
    }
    if (data.length > MAX_OTLP_FILE_SIZE) return refused(p, RULE_SIZE);
    const parsed = parseOTLPFile(data);
    return typeof parsed === "string" ? refused(p, parsed) : { path: p, values: parsed };
  } finally {
    try {
      f.close(fd);
    } catch {
      // nothing to do
    }
  }
}

// ignoreBOM: a leading U+FEFF stays in the text (and then fails the grammar), as in Go.
const UTF8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

const SKIP = "skip";

/** One line's grammar (Go parseOTLPLine): a KEY/VALUE pair, SKIP for a blank or comment line, undefined on a violation. */
function parseOTLPLine(line: string): [string, string] | typeof SKIP | undefined {
  if (line.endsWith("\r")) return undefined;
  const t = line.replace(/^[ \t]+/, "");
  if (t === "" || t.startsWith("#")) return SKIP;
  const eq = line.indexOf("=");
  const k = eq < 0 ? "" : line.slice(0, eq);
  if (!ACCEPTED_FILE_KEYS.includes(k)) return undefined;
  return [k, line.slice(eq + 1)];
}

/**
 * Grammar, duplicate-key, headers, cleartext-endpoint and user-file passes over the whole file, in
 * that order (Go parseOTLPFile). A rule on refusal.
 */
export function parseOTLPFile(data: Uint8Array): Record<string, string> | string {
  let text: string;
  try {
    text = UTF8.decode(data);
  } catch {
    return RULE_GRAMMAR;
  }
  const pairs: [string, string][] = [];
  for (const line of text.split("\n")) {
    const p = parseOTLPLine(line);
    if (p === undefined) return RULE_GRAMMAR;
    if (p !== SKIP) pairs.push(p);
  }
  const values: Record<string, string> = {};
  for (const [k, v] of pairs) {
    if (Object.hasOwn(values, k)) return RULE_DUPLICATE_KEY;
    values[k] = v;
  }
  const lotan = foldFileKeys(values);
  if (lotan === undefined) return RULE_DUPLICATE_KEY;
  const h = values[OTLP_HEADERS];
  if (h !== undefined && h !== "") {
    if (parseHeaders(h) === undefined) return RULE_HEADERS;
    for (const key of ENDPOINT_KEYS) {
      const e = values[key];
      if (e !== undefined && e !== "" && !otlpEndpointProtected(e)) return RULE_CLEARTEXT_ENDPOINT;
    }
  }
  const rule = validateUserFile(values);
  if (rule === undefined) return values;
  return lotan ? rule.replaceAll(LEGACY_FILE_KEY_PREFIX, LOTAN_FILE_KEY_PREFIX) : rule;
}

/**
 * Rewrites every LOTAN_TELEMETRY_* file-only key in values to its SHACHAR_TELEMETRY_* spelling, in
 * place (Go foldFileKeys). undefined when one key is present under both spellings; otherwise whether
 * any lotan spelling (or the namespace key) was seen.
 */
function foldFileKeys(values: Record<string, string>): boolean | undefined {
  let lotan = false;
  for (const k of FILE_ONLY_KEYS) {
    const lk = lotanFileKey(k);
    if (!Object.hasOwn(values, lk)) continue;
    if (Object.hasOwn(values, k)) return undefined;
    values[k] = values[lk]!;
    delete values[lk];
    lotan = true;
  }
  return lotan || Object.hasOwn(values, NAMESPACE_FILE_KEY);
}

const MAX_INT64 = 9223372036854775807n;

/** The cap's value, or the rule it breaks (Go parseLocalLogCap). */
function parseLocalLogCap(s: string): number | string {
  if (!/^[0-9]+$/.test(s)) return `${LOCAL_LOG_CAP_KEY}: decimal integer`;
  if (BigInt(s) > MAX_INT64) return `${LOCAL_LOG_CAP_KEY}: integer range`;
  return Number(s);
}

/** The disabled marker's rules: exactly "true", and no routing key beside it. */
function markerRule(values: Record<string, string>): string | undefined {
  const marker = values[DISABLED_KEY];
  if (marker === undefined) return undefined;
  if (marker !== "true") return `${DISABLED_KEY}: marker`;
  const routing = USER_FILE_KEYS.some(
    (k) => (k.startsWith("OTEL_EXPORTER_OTLP_") || k === SIGNALS_OFF_KEY) && Object.hasOwn(values, k),
  );
  return routing ? `${DISABLED_KEY}: routing` : undefined;
}

/** SHACHAR_TELEMETRY_SIGNALS_OFF names known signals, each at most once. */
function signalsOffRule(values: Record<string, string>): string | undefined {
  const off = values[SIGNALS_OFF_KEY];
  if (off === undefined) return undefined;
  const seen = new Set<string>();
  for (const signal of off.split(",")) {
    if (!(SIGNALS as readonly string[]).includes(signal) || seen.has(signal)) return `${SIGNALS_OFF_KEY}: signals`;
    seen.add(signal);
  }
  return undefined;
}

/** The local-log cap is a decimal integer within int64. */
function capRule(values: Record<string, string>): string | undefined {
  const cap = values[LOCAL_LOG_CAP_KEY];
  if (cap === undefined) return undefined;
  const parsed = parseLocalLogCap(cap);
  return typeof parsed === "string" ? parsed : undefined;
}

/** Both attribute classes decode, and their union keeps the resource-attribute bounds. */
function attributeRules(values: Record<string, string>): string | undefined {
  const local = parseResourceAttributePairs(values[ATTRIBUTES_KEY] ?? "");
  if (typeof local === "string") return `${ATTRIBUTES_KEY}: ${local}`;
  const add = parseResourceAttributePairs(values[ATTRIBUTES_ADD_KEY] ?? "");
  if (typeof add === "string") return `${ATTRIBUTES_ADD_KEY}: ${add}`;
  const bounds = resourceAttributesProblem(local, add);
  return bounds === undefined ? undefined : `${ATTRIBUTES_KEY}/${ATTRIBUTES_ADD_KEY}: ${bounds}`;
}

/** The marker, signals-off, cap and attribute rules (Go validateUserFile), or undefined. */
function validateUserFile(values: Record<string, string>): string | undefined {
  const ns = values[NAMESPACE_FILE_KEY];
  if (ns !== undefined && ns !== "tevel" && ns !== "lotan") return `${NAMESPACE_FILE_KEY}: namespace`;
  return markerRule(values) ?? signalsOffRule(values) ?? capRule(values) ?? attributeRules(values);
}

const ATTRIBUTE_KEY = /^[A-Za-z][A-Za-z0-9._-]{0,127}$/;
// Go unicode.IsControl (Cc), unicode.Cf, U+2028 and U+2029.
const ATTRIBUTE_VALUE_FORBIDDEN = /[\p{Cc}\p{Cf}\u2028\u2029]/u;
// In a /u pattern a surrogate range matches only an unpaired surrogate: not valid UTF-8 in Go.
const LONE_SURROGATE = /[\uD800-\uDFFF]/u;
const MAX_ATTRIBUTES = 16;
const MAX_ATTRIBUTE_VALUE_BYTES = 128;

/**
 * Why the union of both attribute classes breaks contract resource-attributes' bounds, or
 * undefined (Go ValidateResourceAttributes): at most 16 distinct keys, each matching
 * ^[A-Za-z][A-Za-z0-9._-]{0,127}$, each value 1..128 UTF-8 bytes without a control, format,
 * line-separator or paragraph-separator code point. The reason names a key at most, never a value.
 */
export function resourceAttributesProblem(
  local: Record<string, string>,
  add: Record<string, string>,
): string | undefined {
  const keys = new Set<string>();
  for (const attrs of [local, add]) {
    const names = Object.keys(attrs).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
    for (const k of names) {
      const v = attrs[k]!;
      keys.add(k);
      if (!ATTRIBUTE_KEY.test(k)) return "resource attributes: invalid key";
      const n = Buffer.byteLength(v, "utf8");
      if (n < 1 || n > MAX_ATTRIBUTE_VALUE_BYTES || LONE_SURROGATE.test(v) || ATTRIBUTE_VALUE_FORBIDDEN.test(v)) {
        return `resource attributes: ${k}: value bounds`;
      }
    }
  }
  if (keys.size > MAX_ATTRIBUTES) return "resource attributes: key count";
  return undefined;
}

/** Go url.PathUnescape to raw bytes: %XX decoded, any other "%" an error; "+" kept. */
function pathUnescapeBytes(s: string): Buffer | undefined {
  const raw = Buffer.from(s, "utf8");
  if (!raw.includes(0x25)) return raw;
  const bytes: number[] = [];
  for (let i = 0; i < raw.length; i++) {
    const b = raw[i]!;
    if (b !== 0x25) {
      bytes.push(b);
      continue;
    }
    const hex = raw.subarray(i + 1, i + 3).toString("latin1");
    if (!HEX.test(hex)) return undefined;
    bytes.push(Number.parseInt(hex, 16));
    i += 2;
  }
  return Buffer.from(bytes);
}

/** Bytes as UTF-8, or undefined when they are not valid UTF-8. */
function strictUTF8(b: Buffer): string | undefined {
  try {
    return UTF8.decode(b);
  } catch {
    return undefined;
  }
}

/**
 * Decodes a SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES(_ADD) value (Go parseResourceAttributes): the
 * header encoding without trimming, each pair bounded as it is read (so a pair a later duplicate
 * shadows is still checked). A rule (naming a key at most) on refusal.
 */
export function parseResourceAttributePairs(s: string): Record<string, string> | string {
  const m: Record<string, string> = {};
  if (s === "") return m;
  for (const pair of s.split(",")) {
    const eq = pair.indexOf("=");
    if (eq < 0) return "resource attributes: grammar";
    const kb = pathUnescapeBytes(pair.slice(0, eq));
    const vb = pathUnescapeBytes(pair.slice(eq + 1));
    if (kb === undefined || vb === undefined) return "resource attributes: encoding";
    // Invalid UTF-8 cannot match the key pattern nor pass the value bound: refuse it as Go does.
    const k = strictUTF8(kb) ?? "\uFFFD";
    const v = strictUTF8(vb);
    if (!ATTRIBUTE_KEY.test(k)) return "resource attributes: invalid key";
    if (v === undefined) return `resource attributes: ${k}: value bounds`;
    const problem = resourceAttributesProblem({ [k]: v }, {});
    if (problem !== undefined) return problem;
    m[k] = v;
  }
  return m;
}

const LOOPBACK_IPV4 = /^127(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$/;

// Lowercases only A-Z: toLowerCase() would also fold non-ASCII letters, which Go's asciiLower does not.
function asciiLower(s: string): string {
  return s.replace(/[A-Z]/g, (c) => c.toLowerCase());
}

/**
 * Whether headers may travel to endpoint: https, or http to exactly localhost, a canonical
 * 127.x.x.x address or [::1]. Accepting localhost by name trusts the local resolver to map it to a
 * loopback address; the 127.x.x.x and [::1] literals do not depend on it. Lexical and fail-closed (no URL parser: Go net/url and WHATWG URL
 * disagree on odd inputs). Mirrors Go otlpEndpointProtected.
 */
export function otlpEndpointProtected(endpoint: string): boolean {
  if (endpoint.length >= 8 && asciiLower(endpoint.slice(0, 8)) === "https://") return true;
  if (endpoint.length < 7 || asciiLower(endpoint.slice(0, 7)) !== "http://") return false;
  let authority = endpoint.slice(7);
  const cut = authority.search(/[/?#]/);
  if (cut >= 0) authority = authority.slice(0, cut);
  if (authority.includes("@")) return false;
  if (authority.startsWith("[::1]")) {
    const rest = authority.slice(5);
    return rest === "" || rest.startsWith(":");
  }
  const colon = authority.indexOf(":");
  const host = colon < 0 ? authority : authority.slice(0, colon);
  return asciiLower(host) === "localhost" || LOOPBACK_IPV4.test(host);
}

/**
 * The per-key merge (Go ResolveOTLP): for each OTEL routing key a non-empty environment value wins,
 * else a non-empty file value. An accepted file carrying the marker suppresses every routing value,
 * whatever the environment holds. SHACHAR_TELEMETRY_* settings come from the file only. A refused
 * file contributes nothing (no marker either) and its problem is kept for the one stderr line.
 */
export function resolveOTLP(env: Env, file: OTLPFile): OTLPSettings {
  const values = file.problem === undefined ? file.values : undefined;
  const none: OTLPValue = { value: "" };
  const pick = (key: OTLPKey): OTLPValue => {
    const ev = env[key];
    if (ev !== undefined && ev !== "") return { value: ev, source: "env" };
    const fv = values?.[key];
    if (fv !== undefined && fv !== "") return { value: fv, source: "file" };
    return { value: "" };
  };
  const disabled = values?.[DISABLED_KEY] === "true";
  const routed = (key: OTLPKey): OTLPValue => (disabled ? { ...none } : pick(key));
  const off = values?.[SIGNALS_OFF_KEY] ?? "";
  const cap = values?.[LOCAL_LOG_CAP_KEY];
  const parsedCap = cap === undefined ? DEFAULT_LOCAL_LOG_MAX_BYTES : parseLocalLogCap(cap);
  const attrs = (key: string): Record<string, string> => {
    const parsed = parseResourceAttributePairs(values?.[key] ?? "");
    return typeof parsed === "string" ? {} : parsed;
  };
  const s: OTLPSettings = {
    endpoint: routed(OTLP_ENDPOINT),
    protocol: routed(OTLP_PROTOCOL),
    headers: routed(OTLP_HEADERS),
    tracesEndpoint: routed(OTLP_TRACES_ENDPOINT),
    metricsEndpoint: routed(OTLP_METRICS_ENDPOINT),
    logsEndpoint: routed(OTLP_LOGS_ENDPOINT),
    disabled,
    sdkDisabled: sdkDisabled(env),
    signalsOff: off === "" ? [] : (off.split(",") as Signal[]),
    resourceAttributes: attrs(ATTRIBUTES_KEY),
    resourceAttributesAdd: attrs(ATTRIBUTES_ADD_KEY),
    localLogMaxBytes: typeof parsedCap === "number" ? parsedCap : DEFAULT_LOCAL_LOG_MAX_BYTES,
  };
  const ns = values?.[NAMESPACE_FILE_KEY];
  if (ns !== undefined) s.namespace = ns;
  if (file.problem !== undefined) s.problem = file.problem;
  return s;
}

const HEX = /^[0-9A-Fa-f]{2}$/;

// Go strings.TrimSpace: unicode.IsSpace, which (unlike String.prototype.trim) includes U+0085 and
// excludes U+FEFF.
const GO_SPACE = "[\\t\\n\\v\\f\\r \\u0085\\u00A0\\u1680\\u2000-\\u200A\\u2028\\u2029\\u202F\\u205F\\u3000]";
const GO_TRIM = new RegExp(`^${GO_SPACE}+|${GO_SPACE}+$`, "gu");

function goTrimSpace(s: string): string {
  return s.replace(GO_TRIM, "");
}

/** Go url.PathUnescape: %XX decoded to bytes, any other "%" an error; "+" kept. */
function pathUnescape(s: string): string | undefined {
  if (!s.includes("%")) return s;
  const bytes: number[] = [];
  const raw = Buffer.from(s, "utf8");
  for (let i = 0; i < raw.length; i++) {
    const b = raw[i]!;
    if (b !== 0x25) {
      bytes.push(b);
      continue;
    }
    const hex = raw.subarray(i + 1, i + 3).toString("latin1");
    if (!HEX.test(hex)) return undefined;
    bytes.push(Number.parseInt(hex, 16));
    i += 2;
  }
  return Buffer.from(bytes).toString("utf8");
}

/**
 * Decodes an OTEL_EXPORTER_OTLP_HEADERS value (comma-separated, percent-encoded key=value pairs),
 * or undefined when malformed. Mirrors Go ParseHeaders: split on ",", cut at the first "=",
 * unescape both sides, trim (Go's whitespace set), refuse an empty key.
 */
export function parseHeaders(s: string): Record<string, string> | undefined {
  const m: Record<string, string> = {};
  if (s === "") return m;
  for (const el of s.split(",")) {
    const eq = el.indexOf("=");
    if (eq < 0) return undefined;
    const key = pathUnescape(el.slice(0, eq));
    const val = pathUnescape(el.slice(eq + 1));
    if (key === undefined || val === undefined) return undefined;
    const k = goTrimSpace(key);
    if (k === "") return undefined;
    m[k] = goTrimSpace(val);
  }
  return m;
}

/**
 * The OTLP/HTTP signal URL: endpoint with "v1/<signal>" path-joined onto its path (query kept), or
 * undefined when the endpoint is not a URL with a scheme and a host. Mirrors Go url.JoinPath.
 */
export function otlpSignalURL(endpoint: string, signal: string): string | undefined {
  let u: URL;
  try {
    u = new URL(endpoint);
  } catch {
    return undefined;
  }
  if (u.host === "") return undefined;
  u.pathname = path.posix.join(u.pathname === "" ? "/" : u.pathname, "v1", signal);
  return u.toString();
}

export type Signal = "traces" | "metrics" | "logs";
