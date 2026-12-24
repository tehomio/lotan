// Telemetry-independent N-provider cross-family reviewer routing for Pi sessions, overlay persona
// runtime registration (`lotan-ovl-<name>`), and the google-ai-ultra -> agy fallback subagent swap.
// On session_start it resolves the session's rendered root from $LOTAN_RENDERED_ROOT or
// `lotan --repo <cwd> --json config --paths` (falling back to ~/.lotan/user-assets/rendered on
// lookup failure, with no overlay personas registered). It reads `subagents.reviewerBindings`
// (`{<review-persona>: {<provider>: {model, thinking?}}}`, written by `lotan activate`) and each
// review persona's rendered agent file, registering one native Pi runtime agent
// `shachar-review-<provider>-<persona>` per bound provider through pi-subagents'
// runtime-agent-register event. Overlay personas (`<rendered>/.agents/agents/*.md` whose name is
// not a core persona) are registered as `lotan-ovl-<name>` (no aliases) with model/thinking from
// `<rendered>/.pi/settings.json` `subagents.agentOverrides.<name>`, skipping any name already
// configured anywhere pi-subagents scans so no call can throw.
// When `.lotan/scripts/antigravity_delegate/launch.mjs` is found (cwd, $LOTAN_ASSETS_ROOT,
// $LOTAN_REPO, ~/.lotan/user-assets, ~/.lotan), it also registers `lotan-agy-<persona>`
// external-cli agents: canonical personas via `~/.gemini/config/plugins/lotan/agents/`,
// `~/.gemini/config/agents/` or workspace `.agents/agents.json`; overlay personas via
// `~/.gemini/config/plugins/lotan/agents/agy-ovl-<h8>-<name>.md` where `h8` is the first 8 hex
// chars of sha256(owner_repo_key || repo_key), passing `ovl-<h8>-<name>` as launch.mjs's 4th arg;
// a canonical persona an overlay appends to or overrides likewise uses its `agy-ovl-<h8>-<name>.md`
// when the installer wrote one (overlay personas allowed, as for the overlay personas).
// On a `subagent` tool_call: review personas route cross-family (or to agy during fallback),
// delegable builders route to agy on latched google-ai-ultra panes, and remaining calls to a
// registered overlay persona rewrite to `lotan-ovl-<name>`. The fallback latch is read at every
// launch: during it a reviewer named directly or by its google-ai-ultra runtime agent goes to the
// pane's own family or agy (pinned to its own-family model when no such agent registered, and a
// google-ai-ultra model pin on a reviewer is replaced with its routed provider's binding), a
// subagent result reporting a google-ai-ultra 429 is recorded and gains a retry note once latched,
// and a google-ai-ultra session hit by a 429 under the latch moves to its Claude binding before
// Pi's automatic retry. Never throws.
import { createHash } from "node:crypto";
import { accessSync, closeSync, constants as fsConstants, fstatSync, openSync, readdirSync, readFileSync, readSync, realpathSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { basename, dirname, isAbsolute, join, resolve, sep } from "node:path";
import type { HarnessApi, HarnessContext } from "./adapter.ts";
import { classify429, PROVIDER_GOOGLE_AI_ULTRA, readAgyFallback, recordAgyFallback429 } from "./agy-fallback.ts";
import type { AgyFallbackView } from "./agy-fallback.ts";
import * as A from "./attrs.ts";
import { parseTraceparent } from "./contract.ts";
import { readBinding } from "./env.ts";
import { defaultRunner, gitTopLevel, lotanPaths } from "./lookups.ts";
import type { LotanPaths, Runner } from "./lookups.ts";
import { readSnapshot, SNAPSHOT_ABSENT } from "./read-snapshot.ts";
import { providerHeadroom } from "./snapshot.ts";
import type { Snapshot } from "./snapshot.ts";

export const REVIEW_AGENT_PREFIX = "shachar-review-";
export const OVERLAY_AGENT_PREFIX = "lotan-ovl-";
export const RUNTIME_AGENT_REGISTER_EVENT = "pi-subagents:runtime-agent-register:v1";
export const REVIEW_PERSONAS = [
  "plan-architect",
  "qa-breaker",
  "review-senior-engineer",
  "sdet",
  "test-verifier",
] as const;
const REVIEW_SET: ReadonlySet<string> = new Set(REVIEW_PERSONAS);
/** Canonical non-orchestrator build/design/docs/triage personas delegable to agy during fallback. */
export const DELEGABLE_BUILD_PERSONAS = [
  "architect",
  "principal-architect",
  "junior-engineer",
  "mid-engineer",
  "senior-engineer",
  "technical-writer",
  "failure-triager",
  "workflow-mechanic",
  "release-mechanic",
  "architecture-documenter",
  "ux-designer",
  "video-producer",
] as const;
const BUILD_SET: ReadonlySet<string> = new Set(DELEGABLE_BUILD_PERSONAS);
// Personas never delegated, whatever an overlay declares.
const NON_DELEGABLE: ReadonlySet<string> = new Set(["build-orchestrator", "lotan-research"]);
const CORE_PERSONAS: ReadonlySet<string> = new Set([...REVIEW_PERSONAS, ...DELEGABLE_BUILD_PERSONAS, ...NON_DELEGABLE]);
const PERSONA_NAME = /^[a-z0-9][a-z0-9-]*$/;
// Upper bound for agents.json and scanned agent markdown reads.
const SMALL_FILE_MAX_BYTES = 64 * 1024;
const MAX_SCAN_FILES = 4096;

export const AGY_AGENT_PREFIX = "lotan-agy-";
export const AGY_TASK_PREFIX = "LOTAN_AGY_TASK_V2:";
// pi-subagents MAX_ARGS_BYTES for workflow args and structured tasks/chain input.
export const WORKFLOW_INPUT_MAX_BYTES = 16 * 1024;
const PLACEHOLDER_PATTERN = /\{(?:task|previous|outputs\.[A-Za-z_][A-Za-z0-9_]*)\}/;
// The delegation bridge, newest layout first (`.shachar` is the legacy root).
const ASSET_ROOTS = [".lotan", ".shachar"] as const;

export const PROVIDER_ANTHROPIC = "anthropic";
const ANTHROPIC_ACCOUNT = /^anthropic-account-\d+$/;

const LAUNCH_PATH = join("scripts", "antigravity_delegate", "launch.mjs");

// Journal scan bounds: 64 KiB per line (sources.ts JournalTail), read backward in 1 MiB chunks,
// never more than 64 MiB from the end.
const JOURNAL_CHUNK = 1024 * 1024;
const JOURNAL_MAX_LINE = 65536;
const JOURNAL_MAX_SCAN_BYTES = 64 * JOURNAL_CHUNK;
const NL = 0x0a;

type RuntimeRegistration = { dispose: () => void };
type RuntimeRegistrationRequest = {
  version: 1;
  name: string;
  definition: Record<string, unknown>;
  result?: { ok?: boolean; registration?: RuntimeRegistration; error?: unknown };
};

export interface ReviewerRoutingDeps {
  read?: (now: number) => Promise<Snapshot | null | typeof SNAPSHOT_ABSENT>;
  readFallback?: (now: number) => Promise<AgyFallbackView>;
  now?: () => number;
  env?: Record<string, string | undefined>;
  /** The user's home directory (default os.homedir); tests point it at a temp dir. */
  home?: () => string;
  /** Subprocess runner for lotanPaths / gitTopLevel (default execFile). */
  run?: Runner;
  /** Override for lotanPaths(cwd); tests may inject stubbed paths directly. */
  lookupPaths?: (cwd: string) => Promise<LotanPaths | undefined>;
  /** Warning sink (default process.stderr.write). */
  warn?: (line: string) => void;
  /** Resolves once the agy-fallback latch writer has finished its queued work (registerAgyFallback().settled). */
  fallbackSettled?: () => Promise<void>;
  /** Records one google-ai-ultra HTTP 429 a subagent result reported (default recordAgyFallback429). */
  record429?: (now: number, quotaExhausted: boolean) => Promise<unknown>;
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function nonEmpty(v: unknown): string | undefined {
  return typeof v === "string" && v.trim() !== "" ? v.trim() : undefined;
}

/** The subscription family of a Pi provider id: anthropic-account-N folds into anthropic. */
export function normalizeProvider(provider: string): string {
  return ANTHROPIC_ACCOUNT.test(provider) ? PROVIDER_ANTHROPIC : provider;
}

export function reviewAgentName(provider: string, persona: string): string {
  return `${REVIEW_AGENT_PREFIX}${provider}-${persona}`;
}

/** A pane's journaled spawn: its logical provider and whether it launched as an agy fallback pane. */
export interface PaneRoute {
  provider: string;
  agyFallback: boolean;
}

function spawnRoute(line: Buffer, spawn: string | undefined): PaneRoute | undefined {
  let e: unknown;
  try {
    e = JSON.parse(line.toString("utf8"));
  } catch {
    return undefined;
  }
  if (!isPlainObject(e) || (e.event !== "run.spawned" && e.event !== "run.revived")) return undefined;
  const data = isPlainObject(e.data) ? e.data : {};
  if (spawn !== undefined && data.spawn !== spawn) return undefined;
  const provider = nonEmpty(data.provider);
  return { provider: provider === undefined ? PROVIDER_ANTHROPIC : normalizeProvider(provider), agyFallback: data.agy_fallback === true };
}

/**
 * The pane's journaled spawn from the run.spawned/run.revived events. With a spawn token, only the
 * latest event whose data.spawn matches it counts; without one, the latest event counts. Undefined
 * when no such event is (yet) journaled or the journal is unreadable.
 */
export function detectPaneRoute(journal: string | undefined, spawn?: string): PaneRoute | undefined {
  const token = typeof spawn === "string" && spawn.trim() !== "" ? spawn : undefined;
  if (typeof journal !== "string" || journal.trim() === "") return undefined;
  let fd: number | null = null;
  try {
    fd = openSync(journal, "r");
    const size = fstatSync(fd).size;
    const floor = Math.max(0, size - JOURNAL_MAX_SCAN_BYTES);
    // Bytes of a line whose start lies before the region read so far; null while dropping an over-long line.
    let carry: Buffer | null = Buffer.alloc(0);
    let end = size;
    while (end > floor) {
      const start = Math.max(floor, end - JOURNAL_CHUNK);
      const chunk = Buffer.alloc(end - start);
      let got = 0;
      while (got < chunk.length) {
        const n = readSync(fd, chunk, got, chunk.length - got, start + got);
        if (n <= 0) return undefined;
        got += n;
      }
      end = start;
      let buf: Buffer;
      let hi: number;
      if (carry === null) {
        const nl = chunk.lastIndexOf(NL);
        if (nl < 0) continue;
        buf = chunk;
        hi = nl;
      } else {
        buf = carry.length === 0 ? chunk : Buffer.concat([chunk, carry]);
        hi = buf.length;
      }
      while (hi > 0) {
        const nl = buf.lastIndexOf(NL, hi - 1);
        if (nl < 0) break;
        const line = buf.subarray(nl + 1, hi);
        const found = line.length <= JOURNAL_MAX_LINE ? spawnRoute(line, token) : undefined;
        if (found !== undefined) return found;
        hi = nl;
      }
      const head = buf.subarray(0, hi);
      if (start === 0) return head.length <= JOURNAL_MAX_LINE ? spawnRoute(head, token) : undefined;
      carry = head.length > JOURNAL_MAX_LINE ? null : Buffer.from(head);
    }
  } catch {
    // unreadable journal: manual pane, or a spawn not journaled yet
  } finally {
    if (fd !== null) {
      try {
        closeSync(fd);
      } catch {
        // ignore
      }
    }
  }
  return undefined;
}

/**
 * The pane provider from the journal's run.spawned/run.revived events. With a spawn token, only the
 * latest event whose data.spawn matches it counts and undefined means not journaled yet; without
 * one, the latest event counts and "anthropic" is the default.
 */
export function detectPaneProvider(journal: string | undefined, spawn?: string): string | undefined {
  const token = typeof spawn === "string" && spawn.trim() !== "" ? spawn : undefined;
  return detectPaneRoute(journal, token)?.provider ?? (token === undefined ? PROVIDER_ANTHROPIC : undefined);
}

type Binding = { model: string; thinking?: string };

type Env = Record<string, string | undefined>;

/** Pi's user-scope agent dir: an absolute $PI_CODING_AGENT_DIR, else ~/.pi/agent. */
function piAgentDir(env: Env, home: string): string | undefined {
  const dir = nonEmpty(env.PI_CODING_AGENT_DIR);
  if (dir !== undefined && isAbsolute(dir)) return dir;
  return home === "" ? undefined : join(home, ".pi", "agent");
}

function defined(paths: (string | undefined)[]): string[] {
  return paths.filter((p): p is string => p !== undefined);
}

/** A regular file of at most `max` bytes, read without following a final symlink; undefined otherwise. */
function readSmallFile(path: string, max = SMALL_FILE_MAX_BYTES): string | undefined {
  let fd: number | null = null;
  try {
    fd = openSync(path, fsConstants.O_RDONLY | fsConstants.O_NOFOLLOW | fsConstants.O_NONBLOCK);
    const st = fstatSync(fd);
    if (!st.isFile() || st.size > max) return undefined;
    const buf = Buffer.alloc(st.size);
    let got = 0;
    while (got < buf.length) {
      const n = readSync(fd, buf, got, buf.length - got, got);
      if (n <= 0) break;
      got += n;
    }
    return buf.subarray(0, got).toString("utf8");
  } catch {
    return undefined;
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

function readSettingsJson(path: string): Record<string, unknown> | undefined {
  try {
    const doc: unknown = JSON.parse(readFileSync(path, "utf8"));
    return isPlainObject(doc) ? doc : undefined;
  } catch {
    return undefined;
  }
}

/** Review persona -> provider -> binding from one settings file; malformed entries are skipped. */
function parseReviewerBindings(path: string, reviewSet: ReadonlySet<string>): Map<string, Map<string, Binding>> {
  const out = new Map<string, Map<string, Binding>>();
  const doc = readSettingsJson(path);
  const subagents = doc && isPlainObject(doc.subagents) ? doc.subagents : undefined;
  const bindings = subagents && isPlainObject(subagents.reviewerBindings) ? subagents.reviewerBindings : undefined;
  if (bindings === undefined) return out;
  for (const [persona, byProvider] of Object.entries(bindings)) {
    if (!reviewSet.has(persona) || !isPlainObject(byProvider)) continue;
    const providers = new Map<string, Binding>();
    for (const [provider, entry] of Object.entries(byProvider)) {
      if (nonEmpty(provider) === undefined || !isPlainObject(entry)) continue;
      const model = nonEmpty(entry.model);
      if (model === undefined) continue;
      const thinking = nonEmpty(entry.thinking);
      providers.set(provider, thinking === undefined ? { model } : { model, thinking });
    }
    if (providers.size > 0) out.set(persona, providers);
  }
  return out;
}

type AgentOverride = { model?: string; thinking?: string };

/** Overlay persona -> {model?, thinking?} from `<rendered>/.pi/settings.json` `subagents.agentOverrides`. */
function parseAgentOverrides(path: string): Map<string, AgentOverride> {
  const out = new Map<string, AgentOverride>();
  const doc = readSettingsJson(path);
  const subagents = doc && isPlainObject(doc.subagents) ? doc.subagents : undefined;
  const overrides = subagents && isPlainObject(subagents.agentOverrides) ? subagents.agentOverrides : undefined;
  if (overrides === undefined) return out;
  for (const [persona, entry] of Object.entries(overrides)) {
    if (!isPlainObject(entry)) continue;
    const model = nonEmpty(entry.model);
    const thinking = nonEmpty(entry.thinking);
    if (model !== undefined || thinking !== undefined) {
      out.set(persona, { ...(model === undefined ? {} : { model }), ...(thinking === undefined ? {} : { thinking }) });
    }
  }
  return out;
}

/**
 * Reviewer bindings from the first of the rendered root, workspace (non-consumer) and user-scope
 * Pi settings that carries any valid binding for a persona in `reviewSet`.
 */
function readReviewerBindings(
  cwd: string,
  rendered: string | undefined,
  consumer: boolean,
  env: Env,
  home: string,
  reviewSet: ReadonlySet<string>,
): Map<string, Map<string, Binding>> {
  const user = piAgentDir(env, home);
  for (const path of defined([
    rendered === undefined ? undefined : join(rendered, ".pi", "settings.json"),
    consumer ? undefined : join(cwd, ".pi", "settings.json"),
    user === undefined ? undefined : join(user, "settings.json"),
  ])) {
    const out = parseReviewerBindings(path, reviewSet);
    if (out.size > 0) return out;
  }
  return new Map();
}

function frontmatterValue(raw: string): string {
  const v = raw.trim();
  if (v.startsWith('"')) {
    try {
      const parsed: unknown = JSON.parse(v);
      if (typeof parsed === "string") return parsed;
    } catch {
      // fall through to the raw scalar
    }
  }
  if (v.length >= 2 && v.startsWith("'") && v.endsWith("'")) return v.slice(1, -1).replaceAll("''", "'");
  return v;
}

function list(v: string): string[] {
  return v.split(",").map((s) => s.trim()).filter((s) => s !== "");
}

type ParsedPersona = {
  definition: Record<string, unknown>;
  model?: string;
  thinking?: string;
};

/** Parses one rendered agent markdown file into a runtime agent definition (without aliases). */
function parsePersonaFile(path: string, fallbackDescription: string): ParsedPersona | undefined {
  let text: string;
  try {
    text = readFileSync(path, "utf8");
  } catch {
    return undefined;
  }
  const match = /^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/.exec(text);
  if (match === null) return undefined;
  const meta = new Map<string, string>();
  for (const line of match[1]!.split(/\r?\n/)) {
    const kv = /^([A-Za-z][A-Za-z0-9_]*):(.*)$/.exec(line);
    if (kv !== null) meta.set(kv[1]!, frontmatterValue(kv[2]!));
  }
  const systemPrompt = match[2]!.trim();
  if (systemPrompt === "") return undefined;
  const definition: Record<string, unknown> = {
    description: nonEmpty(meta.get("description")) ?? fallbackDescription,
    systemPrompt,
  };
  for (const key of ["tools", "excludeTools"]) {
    const v = meta.get(key);
    if (v !== undefined && list(v).length > 0) definition[key] = list(v);
  }
  const mode = meta.get("systemPromptMode");
  if (mode === "append" || mode === "replace") definition.systemPromptMode = mode;
  for (const key of ["inheritProjectContext", "inheritGlobalContext", "inheritSkills"]) {
    const v = meta.get(key);
    if (v === "true" || v === "false") definition[key] = v === "true";
  }
  const model = nonEmpty(meta.get("model"));
  const thinking = nonEmpty(meta.get("thinking"));
  return {
    definition,
    ...(model === undefined ? {} : { model }),
    ...(thinking === undefined ? {} : { thinking }),
  };
}

/**
 * The runtime definition (minus model and thinking) taken from the first rendered persona agent
 * file: rendered root, workspace `.agents/agents` / `.pi/agents` (non-consumer), user scope.
 */
function readPersonaDefinition(
  cwd: string,
  persona: string,
  rendered: string | undefined,
  consumer: boolean,
  env: Env,
  home: string,
): Record<string, unknown> | undefined {
  const user = piAgentDir(env, home);
  const dirs = defined([
    rendered === undefined ? undefined : join(rendered, ".agents", "agents"),
    consumer ? undefined : join(cwd, ".agents", "agents"),
    consumer ? undefined : join(cwd, ".pi", "agents"),
    user === undefined ? undefined : join(user, "agents", "lotan"),
  ]);
  for (const dir of dirs) {
    const parsed = parsePersonaFile(join(dir, `${persona}.md`), `Cross-family ${persona} reviewer`);
    if (parsed !== undefined) return parsed.definition;
  }
  return undefined;
}

/** Sorted overlay persona names from `<rendered>/.agents/agents/*.md` excluding core personas. */
function discoverOverlayPersonas(rendered: string): string[] {
  const dir = join(rendered, ".agents", "agents");
  let entries;
  try {
    entries = readdirSync(dir, { withFileTypes: true });
  } catch {
    return [];
  }
  const names: string[] = [];
  for (const entry of entries) {
    if (!entry.name.endsWith(".md")) continue;
    const name = entry.name.slice(0, -3);
    if (!PERSONA_NAME.test(name) || CORE_PERSONAS.has(name)) continue;
    if (isRegularFile(join(dir, entry.name))) names.push(name);
  }
  return names.sort();
}

function isDirectory(path: string): boolean {
  try {
    return statSync(path).isDirectory();
  } catch {
    return false;
  }
}

/** Nearest ancestor of `cwd` holding `.pi` or `.agents`, stopping before `homeDir`. */
function nearestProjectRoot(cwd: string, homeDir: string): string | undefined {
  const stop = homeDir !== "" ? resolve(homeDir) : "";
  for (let dir = resolve(cwd); ; dir = dirname(dir)) {
    if (stop !== "" && dir === stop) return undefined;
    if (isDirectory(join(dir, ".pi")) || isDirectory(join(dir, ".agents"))) return dir;
    if (dirname(dir) === dir) return undefined;
  }
}

function readSubagentsSettings(path: string): Record<string, unknown> | undefined {
  const doc = readSettingsJson(path);
  return doc && isPlainObject(doc.subagents) ? doc.subagents : undefined;
}

function expandScanDir(raw: string, baseDir: string, homeDir: string): string | undefined {
  const trimmed = raw.trim();
  if (trimmed === "") return undefined;
  if (trimmed === "~") return homeDir !== "" ? homeDir : undefined;
  if (trimmed.startsWith("~/")) return homeDir !== "" ? join(homeDir, trimmed.slice(2)) : undefined;
  return isAbsolute(trimmed) ? trimmed : resolve(baseDir, trimmed);
}

function collectAgentScanDirs(settingsPath: string, baseDir: string, homeDir: string, out: string[]): void {
  const subagents = readSubagentsSettings(settingsPath);
  const dirs = subagents && Array.isArray(subagents.agentScanDirs) ? subagents.agentScanDirs : undefined;
  if (dirs === undefined) return;
  for (const entry of dirs) {
    if (typeof entry !== "string") continue;
    const resolved = expandScanDir(entry, baseDir, homeDir);
    if (resolved !== undefined) out.push(resolved);
  }
}

/** Extracts filename stem, frontmatter `name`, and frontmatter `aliases` from an agent `.md` file. */
function collectAgentNamesFromFile(path: string, out: Set<string>): void {
  const stem = basename(path, ".md");
  if (stem !== "") out.add(stem);
  const text = readSmallFile(path);
  if (text === undefined) return;
  const match = /^---\r?\n([\s\S]*?)\r?\n---/.exec(text);
  if (match === null) return;
  let inAliasesList = false;
  for (const rawLine of match[1]!.split(/\r?\n/)) {
    if (inAliasesList) {
      const item = /^\s+-\s*(.+)$/.exec(rawLine);
      if (item !== null) {
        const val = frontmatterValue(item[1]!);
        if (val !== "") out.add(val);
        continue;
      }
      if (rawLine.trim() !== "") inAliasesList = false;
    }
    const kv = /^([A-Za-z][A-Za-z0-9_]*):(.*)$/.exec(rawLine);
    if (kv === null) continue;
    const key = kv[1]!;
    const rawVal = kv[2]!.trim();
    if (key === "name") {
      const val = frontmatterValue(rawVal);
      if (val !== "") out.add(val);
    } else if (key === "aliases") {
      if (rawVal === "") {
        inAliasesList = true;
      } else if (rawVal.startsWith("[") && rawVal.endsWith("]")) {
        for (const item of rawVal.slice(1, -1).split(",")) {
          const val = frontmatterValue(item);
          if (val !== "") out.add(val);
        }
      } else {
        for (const item of list(rawVal)) {
          const val = frontmatterValue(item);
          if (val !== "") out.add(val);
        }
      }
    }
  }
}

function scanAgentDirRecursive(
  root: string,
  out: Set<string>,
  visitedDirs: Set<string>,
  budget: { files: number },
): void {
  let real: string;
  try {
    real = realpathSync(root);
  } catch {
    return;
  }
  if (visitedDirs.has(real)) return;
  visitedDirs.add(real);
  let entries;
  try {
    entries = readdirSync(real, { withFileTypes: true });
  } catch {
    return;
  }
  for (const entry of entries) {
    if (budget.files <= 0) return;
    const full = join(real, entry.name);
    if (entry.isDirectory()) {
      scanAgentDirRecursive(full, out, visitedDirs, budget);
    } else if (entry.isFile() && entry.name.endsWith(".md")) {
      budget.files--;
      collectAgentNamesFromFile(full, out);
    } else if (entry.isSymbolicLink()) {
      try {
        const st = statSync(full);
        if (st.isDirectory()) scanAgentDirRecursive(full, out, visitedDirs, budget);
        else if (st.isFile() && entry.name.endsWith(".md")) {
          budget.files--;
          collectAgentNamesFromFile(full, out);
        }
      } catch {
        // broken symlink
      }
    }
  }
}

/**
 * Every configured agent name pi-subagents would see for `cwd`: nearest project root's
 * `.pi/agents/**` and `.agents/**` (or git toplevel under `projectRootResolution = "git-root"`),
 * `$PI_CODING_AGENT_DIR/agents/**`, and every `subagents.agentScanDirs` root from user and
 * project settings. Never throws.
 */
async function findConfiguredAgentNames(
  cwd: string,
  env: Env,
  homeDir: string,
  run: Runner,
): Promise<Set<string>> {
  const names = new Set<string>();
  const userDir = piAgentDir(env, homeDir);
  const nearest = nearestProjectRoot(cwd, homeDir);
  const nearestSub = nearest === undefined ? undefined : readSubagentsSettings(join(nearest, ".pi", "settings.json"));
  const userSub = userDir === undefined ? undefined : readSubagentsSettings(join(userDir, "settings.json"));
  const resolution = nonEmpty(nearestSub?.projectRootResolution) ?? nonEmpty(userSub?.projectRootResolution);
  let projectRoot = nearest;
  if (resolution === "git-root") {
    const top = await gitTopLevel(cwd, env, run);
    if (top !== undefined) projectRoot = resolve(top);
  }

  const scanRoots: string[] = [];
  if (projectRoot !== undefined) {
    scanRoots.push(join(projectRoot, ".pi", "agents"), join(projectRoot, ".agents"));
    collectAgentScanDirs(join(projectRoot, ".pi", "settings.json"), projectRoot, homeDir, scanRoots);
  }
  if (userDir !== undefined) {
    scanRoots.push(join(userDir, "agents"));
    collectAgentScanDirs(join(userDir, "settings.json"), homeDir !== "" ? homeDir : userDir, homeDir, scanRoots);
  }

  const visitedDirs = new Set<string>();
  const budget = { files: MAX_SCAN_FILES };
  for (const root of scanRoots) {
    if (budget.files <= 0) break;
    scanAgentDirRecursive(root, names, visitedDirs, budget);
  }
  return names;
}

function isUnset(v: unknown): boolean {
  return v === undefined || v === null || v === "null";
}

function readOption(input: Record<string, unknown>, key: string): unknown {
  if (Object.hasOwn(input, key) && !isUnset(input[key])) return input[key];
  const opts = isPlainObject(input.options) ? input.options : undefined;
  if (opts && Object.hasOwn(opts, key) && !isUnset(opts[key])) return opts[key];
  return undefined;
}

function isParallelWorkflow(workflow: unknown): boolean {
  return typeof workflow === "string" && workflow.trim() === "parallel";
}

// An explicit per-call model is the caller's choice and is never re-routed.
function pinsModel(source: Record<string, unknown>): boolean {
  return Object.hasOwn(source, "model") && !isUnset(source.model);
}

function isSubagentDispatch(input: Record<string, unknown>): boolean {
  const action = readOption(input, "action");
  if (action !== undefined && (typeof action !== "string" || action.trim() !== "")) return false;
  if (Object.hasOwn(input, "workflowScript")) return false;
  const workflow = readOption(input, "workflow");
  if (workflow !== undefined && workflow !== "false" && !isParallelWorkflow(workflow)) return false;
  if (isPlainObject(input.options) && Object.hasOwn(input.options, "script") && !isUnset(input.options.script)) return false;
  return true;
}

function isCallEligible(input: Record<string, unknown>): boolean {
  return isSubagentDispatch(input) && readOption(input, "model") === undefined;
}

/** An override pi-subagents' external-cli runner cannot honour (the call or item stays on Pi). */
function hasIncompatibleOverride(source: Record<string, unknown>, checkOptions: boolean): boolean {
  const get = (key: string): unknown => {
    if (checkOptions) return readOption(source, key);
    return Object.hasOwn(source, key) && !isUnset(source[key]) ? source[key] : undefined;
  };
  if (get("model") !== undefined) return true;
  const fast = get("fast");
  if (fast === true || fast === "true") return true;
  if (get("thinking") !== undefined) return true;
  const outputSchema = get("outputSchema");
  if (outputSchema !== undefined && outputSchema !== false && outputSchema !== "false") return true;
  for (const key of ["acceptance", "gate", "agentContract", "toolBudget"]) if (get(key) !== undefined) return true;
  if (get("context") === "fork") return true;
  const skill = get("skill");
  return (
    skill !== undefined &&
    skill !== false &&
    skill !== "false" &&
    !(Array.isArray(skill) && skill.length === 0) &&
    !(typeof skill === "string" && skill.trim() === "")
  );
}

function isAgyCallEligible(input: Record<string, unknown>): boolean {
  const foregroundOnly = readOption(input, "foregroundOnly");
  if (foregroundOnly === true || foregroundOnly === "true") return false;
  const clarify = readOption(input, "clarify");
  if (clarify === true || clarify === "true") return false;
  return !hasIncompatibleOverride(input, true);
}

function isBlocking(input: Record<string, unknown>): boolean {
  const asyncVal = readOption(input, "async");
  return asyncVal === false || asyncVal === "false";
}

/** Whether the structured workflow/tasks/chain input pi-subagents bounds fits its cap. */
function fitsWorkflowInput(input: Record<string, unknown>): boolean {
  let payload: unknown;
  if (isParallelWorkflow(readOption(input, "workflow"))) payload = input.args;
  else if (input.tasks !== undefined) payload = { tasks: input.tasks, task: input.task };
  else if (input.chain !== undefined) payload = { chain: input.chain, task: input.task };
  else return true;
  return Buffer.byteLength(JSON.stringify(payload) ?? "", "utf8") <= WORKFLOW_INPUT_MAX_BYTES;
}

function encodeAgyTask(task: string): string {
  return `${AGY_TASK_PREFIX}${Buffer.from(task, "utf8").toString("base64url")}`;
}

type RewriteTarget = { item: Record<string, unknown>; persona: string; structured: boolean };

function collectTargets(
  input: Record<string, unknown>,
  routable: (persona: string) => boolean,
  skipPinnedModel: boolean | ((item: Record<string, unknown>) => boolean) = true,
  alias: (agent: string) => string = (agent) => agent,
): RewriteTarget[] {
  const skipPinned = (item: Record<string, unknown>): boolean =>
    typeof skipPinnedModel === "function" ? skipPinnedModel(item) : skipPinnedModel && pinsModel(item);
  const out: RewriteTarget[] = [];
  const seen = new Set<Record<string, unknown>>();
  const maybeAdd = (item: Record<string, unknown>, nested: boolean) => {
    if (seen.has(item) || typeof item.agent !== "string") return;
    const persona = alias(item.agent.trim());
    if (!routable(persona) || (nested && skipPinned(item))) return;
    seen.add(item);
    out.push({ item, persona, structured: nested });
  };
  if (isParallelWorkflow(readOption(input, "workflow"))) {
    const tasks = isPlainObject(input.args) ? input.args.tasks : undefined;
    for (const item of Array.isArray(tasks) ? tasks : []) {
      if (isPlainObject(item)) maybeAdd(item, true);
    }
    return out;
  }
  const hasTasks = Array.isArray(input.tasks) && input.tasks.length > 0;
  const hasChain = Array.isArray(input.chain) && input.chain.length > 0;
  if (hasTasks || hasChain) {
    if (hasTasks) {
      for (const item of input.tasks as unknown[]) {
        if (isPlainObject(item)) maybeAdd(item, true);
      }
    }
    if (hasChain) {
      for (const step of input.chain as unknown[]) {
        if (!isPlainObject(step)) continue;
        if (Array.isArray(step.parallel)) {
          for (const item of step.parallel) {
            if (isPlainObject(item)) maybeAdd(item, true);
          }
        } else if (!isPlainObject(step.parallel)) {
          maybeAdd(step, true);
        }
      }
    }
    return out;
  }
  maybeAdd(input, false);
  return out;
}

function contextProvider(ctx: unknown): string | undefined {
  const model = isPlainObject(ctx) && isPlainObject(ctx.model) ? ctx.model : undefined;
  const provider = nonEmpty(model?.provider);
  return provider === undefined ? undefined : normalizeProvider(provider);
}

function isRegularFile(path: string): boolean {
  try {
    return statSync(path).isFile();
  } catch {
    return false;
  }
}

/** The delegation bridge: workspace, $LOTAN_ASSETS_ROOT, $LOTAN_REPO, ~/.lotan/user-assets, then ~/.lotan. */
function findLaunchPath(cwd: string, env: Env, home: string): string | undefined {
  const assets = nonEmpty(env.LOTAN_ASSETS_ROOT);
  const repo = nonEmpty(env.LOTAN_REPO);
  const candidates = defined([
    ...ASSET_ROOTS.map((dot) => join(cwd, dot, LAUNCH_PATH)),
    assets === undefined ? undefined : join(assets, ".lotan", LAUNCH_PATH),
    ...(repo === undefined ? [] : ASSET_ROOTS.map((dot) => join(repo, dot, LAUNCH_PATH))),
    home === "" ? undefined : join(home, ".lotan", "user-assets", ".lotan", LAUNCH_PATH),
    home === "" ? undefined : join(home, ".lotan", LAUNCH_PATH),
  ]);
  return candidates.find(isRegularFile);
}

function isReadableFile(path: string): boolean {
  try {
    if (!statSync(path).isFile()) return false;
    accessSync(path, fsConstants.R_OK);
    return true;
  } catch {
    return false;
  }
}

function isWithin(root: string, path: string): boolean {
  return path === root || path.startsWith(root.endsWith(sep) ? root : root + sep);
}

/**
 * The workspace agy agent directories `<cwd>/.agents/agents.json` lists, as realpaths strictly
 * inside realpath(cwd) (agy's own workspace containment check); escaping or unreadable entries drop.
 */
function workspaceAgyDirs(cwd: string): { realCwd: string; dirs: string[] } | undefined {
  const text = readSmallFile(join(cwd, ".agents", "agents.json"));
  if (text === undefined) return undefined;
  let doc: unknown;
  let realCwd: string;
  try {
    doc = JSON.parse(text);
    realCwd = realpathSync(cwd);
  } catch {
    return undefined;
  }
  const entries = isPlainObject(doc) && Array.isArray(doc.entries) ? doc.entries : [];
  const dirs: string[] = [];
  for (const entry of entries) {
    const rel = isPlainObject(entry) ? nonEmpty(entry.path) : undefined;
    if (rel === undefined) continue;
    try {
      const realDir = realpathSync(resolve(cwd, rel));
      if (isWithin(realCwd, realDir) && statSync(realDir).isDirectory()) dirs.push(realDir);
    } catch {
      // missing or unreadable entry
    }
  }
  return { realCwd, dirs };
}

/**
 * The `candidates` whose `agy-<persona>.md` agy would load from `cwd`: the user-scope Gemini plugin
 * and agent dirs, then workspace `.agents/agents.json` directories (file realpath inside the
 * workspace too). Fail closed: anything unreadable counts as absent.
 */
export function discoverAgyPersonas(cwd: string, candidates: readonly string[], home: string): string[] {
  const homeDirs = home === "" ? [] : [join(home, ".gemini", "config", "plugins", "lotan", "agents"), join(home, ".gemini", "config", "agents")];
  const workspace = workspaceAgyDirs(cwd);
  return candidates.filter((p) => {
    const file = `agy-${p}.md`;
    if (homeDirs.some((dir) => isReadableFile(join(dir, file)))) return true;
    if (workspace === undefined) return false;
    return workspace.dirs.some((dir) => {
      try {
        const real = realpathSync(join(dir, file));
        return isWithin(workspace.realCwd, real) && isReadableFile(real);
      } catch {
        return false;
      }
    });
  });
}

function resolveTraceparent(env: Record<string, string | undefined>): { bound: boolean; traceparent: string } {
  const binding = readBinding(env);
  if (binding !== undefined) return { bound: true, traceparent: binding.traceparent ?? "" };
  const direct = env.TRACEPARENT;
  if (typeof direct === "string" && parseTraceparent(direct) !== null) return { bound: false, traceparent: direct };
  return { bound: false, traceparent: "" };
}

/** Where one subagent target goes: agy, a native reviewer on `provider`, or nowhere (unchanged). */
type Decision = { kind: "agy" } | { kind: "native"; provider: string } | { kind: "pin"; model: string } | undefined;

const GEMINI_REVIEW_PREFIX = `${REVIEW_AGENT_PREFIX}${PROVIDER_GOOGLE_AI_ULTRA}-`;

/** The pi-subagents `model` value for a binding: `provider/id`, with `:<thinking>` when set. */
function pinnedModel(binding: Binding): string {
  return binding.thinking === undefined ? binding.model : `${binding.model}:${binding.thinking}`;
}

/** The text of a tool result's content blocks. */
function resultText(content: unknown): string {
  if (!Array.isArray(content)) return "";
  return content
    .map((block) => (isPlainObject(block) && block.type === "text" && typeof block.text === "string" ? block.text : ""))
    .filter((t) => t !== "")
    .join("\n");
}

/** Whether a `model` value pins native google-ai-ultra. */
function isGeminiModel(model: unknown): boolean {
  return typeof model === "string" && model.trim().startsWith(`${PROVIDER_GOOGLE_AI_ULTRA}/`);
}

/** During the fallback a nested item's own model pin is the caller's choice unless it pins google-ai-ultra. */
function skipNonGeminiPin(item: Record<string, unknown>): boolean {
  return pinsModel(item) && !isGeminiModel(item.model);
}

/** Every nested item of a structured call (tasks, chain steps and their parallel items, parallel workflow args). */
function nestedItems(input: Record<string, unknown>): Record<string, unknown>[] {
  return collectTargets(input, () => true, false).filter((t) => t.structured).map((t) => t.item);
}

/** Whether an item (or the call's options) targets native google-ai-ultra. */
function targetsGemini(item: Record<string, unknown>): boolean {
  const agent = typeof item.agent === "string" ? item.agent.trim() : "";
  const model = readOption(item, "model");
  return agent.startsWith(GEMINI_REVIEW_PREFIX) || (typeof model === "string" && model.trim().startsWith(`${PROVIDER_GOOGLE_AI_ULTRA}/`));
}

export const FALLBACK_RETRY_NOTE =
  "Lotan: google-ai-ultra answered HTTP 429 and the Gemini fallback is latched (~/.lotan/agy-fallback.json). " +
  "Retry the failed subagent launch now, unchanged, without asking anyone: while the latch holds Lotan routes " +
  "every reviewer to this session's own provider or the lotan-agy delegate, never to google-ai-ultra.";

export function registerReviewerRouting(pi: HarnessApi, deps: ReviewerRoutingDeps = {}): void {
  const read = deps.read ?? readSnapshot;
  const readFallback = deps.readFallback ?? ((now: number) => readAgyFallback(now));
  const now = deps.now ?? Date.now;
  const env = deps.env ?? process.env;
  const homeFn = deps.home ?? homedir;
  const run = deps.run ?? defaultRunner;
  const localPathsCache = deps.run !== undefined ? new Map<string, Promise<LotanPaths | undefined>>() : undefined;
  const lookup =
    deps.lookupPaths ??
    (localPathsCache !== undefined
      ? (c: string) => lotanPaths(c, env, run, localPathsCache)
      : (c: string) => lotanPaths(c, env, run));
  const warnSink = deps.warn ?? ((line: string) => process.stderr.write(line));
  const warn = (line: string): void => {
    try {
      warnSink(line);
    } catch {
      // never throw on stderr write
    }
  };
  const home = (): string => {
    try {
      const h = homeFn();
      return typeof h === "string" && isAbsolute(h) ? h : "";
    } catch {
      return "";
    }
  };
  // Snapshot at extension load so a sibling in-process child overwriting PI_SUBAGENT_EXTENSION_BINDINGS cannot leak.
  const initialTrace = resolveTraceparent(env);
  const spawnToken = nonEmpty(env.LOTAN_SPAWN);

  let sessionGen = 0;
  let registrations: RuntimeRegistration[] = [];
  // Persona -> providers with a registered shachar-review agent, in bindings order.
  const routable = new Map<string, string[]>();
  // Persona -> registered lotan-agy agent.
  const agyAgents = new Map<string, string>();
  // Overlay persona -> registered lotan-ovl-<name> runtime agent.
  const overlayAgents = new Map<string, string>();
  // The pane's journaled spawn; re-read until found while a spawn token is set.
  let route: PaneRoute | undefined;
  let routeResolved = false;
  // This session's review and build personas: canonical plus rendered overlay personas.
  let reviewSet: ReadonlySet<string> = REVIEW_SET;
  let buildSet: ReadonlySet<string> = BUILD_SET;
  // Review persona -> provider -> binding as read at session start, registered or not: during the
  // fallback a reviewer with no registered same-family agent is pinned to its own-family model.
  const reviewBindings = new Map<string, Map<string, Binding>>();
  // tool_call ids of subagent calls that sent a target to google-ai-ultra, for their tool_result.
  const geminiCalls = new Set<string>();
  // The persona this session runs as when it is a bound subagent child (snapshot at load).
  const selfPersona = nonEmpty(readBinding(env)?.persona);
  const fallbackSettled = deps.fallbackSettled ?? (async () => {});
  const record429 = deps.record429 ?? ((at: number, quota: boolean) => recordAgyFallback429(at, quota));

  function journalRoute(): PaneRoute | undefined {
    if (!routeResolved) {
      route = detectPaneRoute(env.LOTAN_JOURNAL, spawnToken);
      routeResolved = route !== undefined || spawnToken === undefined;
    }
    return route;
  }

  function paneProvider(ctx: unknown): string {
    return contextProvider(ctx) ?? journalRoute()?.provider ?? PROVIDER_ANTHROPIC;
  }

  function register(name: string, definition: Record<string, unknown>): boolean {
    const request: RuntimeRegistrationRequest = { version: 1, name, definition };
    try {
      pi.events?.emit(RUNTIME_AGENT_REGISTER_EVENT, request);
    } catch {
      return false;
    }
    if (request.result?.ok !== true || typeof request.result.registration?.dispose !== "function") return false;
    registrations.push(request.result.registration);
    return true;
  }

  function dispose(): void {
    const active = registrations;
    registrations = [];
    routable.clear();
    agyAgents.clear();
    overlayAgents.clear();
    reviewBindings.clear();
    geminiCalls.clear();
    route = undefined;
    routeResolved = false;
    reviewSet = REVIEW_SET;
    buildSet = BUILD_SET;
    for (const registration of active) {
      try {
        registration.dispose();
      } catch {
        // never break harness shutdown
      }
    }
  }

  function registerAgyAgents(
    cwd: string,
    ctx: HarnessContext,
    homeDir: string,
    overlayNames: readonly string[],
    h8: string | undefined,
    overlaysAllowed: boolean,
  ): void {
    const launchPath = findLaunchPath(cwd, env, homeDir);
    if (launchPath === undefined) return;
    let sessionId = "";
    try {
      const id = ctx.sessionManager?.getSessionId?.();
      if (typeof id === "string") sessionId = id;
    } catch {
      sessionId = "";
    }
    const traceparent = initialTrace.bound || initialTrace.traceparent !== "" ? initialTrace.traceparent : resolveTraceparent(env).traceparent;

    // The installer (internal/adapters/user_agents.go) writes agy-ovl-<h8>-<name>.md for this
    // repository's add-mode overlay personas and for the core personas an overlay appends to or
    // overrides; whenever that file exists it is the agent to run, core persona or not.
    const pluginDir = overlaysAllowed && h8 !== undefined && homeDir !== "" ? join(homeDir, ".gemini", "config", "plugins", "lotan", "agents") : undefined;
    const overlayAgyName = (persona: string): string | undefined => {
      if (pluginDir === undefined) return undefined;
      const agyName = `ovl-${h8}-${persona}`;
      return isReadableFile(join(pluginDir, `agy-${agyName}.md`)) ? agyName : undefined;
    };
    const registerAgy = (persona: string, agyName: string | undefined): void => {
      const name = `${AGY_AGENT_PREFIX}${persona}`;
      const ok = register(name, {
        description: `Antigravity CLI delegation for ${persona}`,
        systemPrompt: "Follow the task using the selected Antigravity agent.",
        runner: {
          type: "external-cli",
          command: process.execPath,
          args: agyName === undefined ? [launchPath, persona, sessionId, traceparent] : [launchPath, persona, sessionId, traceparent, agyName],
          promptDelivery: "stdin",
        },
        defaultAsync: true,
      });
      if (ok) agyAgents.set(persona, name);
    };

    const canonicalCandidates = [...REVIEW_PERSONAS, ...DELEGABLE_BUILD_PERSONAS].filter((p) => !NON_DELEGABLE.has(p));
    const canonical = new Set(discoverAgyPersonas(cwd, canonicalCandidates, homeDir));
    for (const persona of canonicalCandidates) {
      const agyName = overlayAgyName(persona);
      if (agyName !== undefined || canonical.has(persona)) registerAgy(persona, agyName);
    }
    for (const persona of overlayNames) {
      if (NON_DELEGABLE.has(persona)) continue;
      const agyName = overlayAgyName(persona);
      if (agyName !== undefined) registerAgy(persona, agyName);
    }
  }

  pi.on("session_start", async (_event, ctx: HarnessContext) => {
    const gen = ++sessionGen;
    dispose();
    try {
      const cwd = typeof ctx?.cwd === "string" && ctx.cwd.trim() !== "" ? ctx.cwd : undefined;
      if (cwd === undefined || typeof pi.events?.emit !== "function") return;
      const homeDir = home();
      const envRendered = nonEmpty(env.LOTAN_RENDERED_ROOT);
      const paths = await lookup(cwd).catch(() => undefined);
      if (gen !== sessionGen) return;

      const userRendered = homeDir !== "" ? join(homeDir, ".lotan", "user-assets", "rendered") : undefined;
      let rendered: string | undefined;
      let allowOverlayPersonas = false;
      if (envRendered !== undefined) {
        rendered = envRendered;
        allowOverlayPersonas = true;
      } else if (paths !== undefined) {
        if (paths.scope === "source") {
          rendered = paths.rendered_root;
          allowOverlayPersonas = false;
        } else {
          rendered = paths.rendered_root ?? userRendered;
          allowOverlayPersonas = rendered !== undefined;
        }
      } else {
        // Failed lookup degrades to the user rendered root and registers no overlay persona.
        rendered = userRendered;
        allowOverlayPersonas = false;
      }

      const consumer = paths?.scope === "consumer" || envRendered !== undefined;
      const overlayNames = allowOverlayPersonas && rendered !== undefined ? discoverOverlayPersonas(rendered) : [];

      const reviewCandidates = new Set<string>([...REVIEW_SET, ...overlayNames]);
      for (const [persona, providers] of readReviewerBindings(cwd, rendered, consumer, env, homeDir, reviewCandidates)) {
        reviewBindings.set(persona, providers);
        const base = readPersonaDefinition(cwd, persona, rendered, consumer, env, homeDir);
        if (base === undefined) continue;
        const registered = [...providers].filter(([provider, binding]) =>
          register(reviewAgentName(provider, persona), { ...base, model: binding.model, ...(binding.thinking === undefined ? {} : { thinking: binding.thinking }) }),
        );
        if (registered.length > 0) routable.set(persona, registered.map(([provider]) => provider));
      }

      reviewSet = new Set([...REVIEW_SET, ...[...routable.keys()].filter((p) => !BUILD_SET.has(p))]);
      buildSet = new Set([...BUILD_SET, ...overlayNames.filter((p) => !reviewSet.has(p))]);

      if (overlayNames.length > 0 && rendered !== undefined) {
        const overrides = parseAgentOverrides(join(rendered, ".pi", "settings.json"));
        const configured = await findConfiguredAgentNames(cwd, env, homeDir, run);
        if (gen !== sessionGen) return;
        for (const name of overlayNames) {
          const runtimeName = `${OVERLAY_AGENT_PREFIX}${name}`;
          if (configured.has(runtimeName)) {
            warn(`lotan: skipping overlay persona ${name}: ${runtimeName} is already configured\n`);
            continue;
          }
          const parsed = parsePersonaFile(join(rendered, ".agents", "agents", `${name}.md`), `Overlay persona ${name}`);
          if (parsed === undefined) continue;
          const override = overrides.get(name);
          const model = override !== undefined ? override.model : parsed.model;
          const thinking = override !== undefined ? override.thinking : parsed.thinking;
          const def: Record<string, unknown> = {
            ...parsed.definition,
            ...(model === undefined ? {} : { model }),
            ...(thinking === undefined ? {} : { thinking }),
          };
          if (register(runtimeName, def)) overlayAgents.set(name, runtimeName);
        }
      }

      const repoKey = nonEmpty(paths?.owner_repo_key) ?? nonEmpty(paths?.repo_key);
      const h8 = repoKey === undefined ? undefined : createHash("sha256").update(repoKey, "utf8").digest("hex").slice(0, 8);
      registerAgyAgents(cwd, ctx, homeDir, overlayNames, h8, allowOverlayPersonas && rendered !== undefined);
    } catch {
      // never throw from session_start
    }
  });

  /** The healthiest available non-self native reviewer, else the pane's own provider. */
  function nativeRoute(targets: RewriteTarget[], self: string, snapshot: Snapshot | null | typeof SNAPSHOT_ABSENT): void {
    const weigh = memoHeadroom(snapshot);
    for (const target of targets) {
      const providers = routable.get(target.persona) ?? [];
      let chosen: string | undefined;
      let best = Infinity;
      for (const p of providers) {
        if (p === self) continue;
        const h = weigh(p);
        if (h.available && h.usedPercent < best) {
          chosen = p;
          best = h.usedPercent;
        }
      }
      chosen ??= providers.includes(self) ? self : undefined;
      if (chosen !== undefined) target.item.agent = reviewAgentName(chosen, target.persona);
    }
  }

  /** The agy-fallback routing matrix; mutates `input` in place. */
  function fallbackRoute(
    input: Record<string, unknown>,
    targets: RewriteTarget[],
    self: string,
    snapshot: Snapshot | null | typeof SNAPSHOT_ABSENT,
    view: AgyFallbackView,
    alias: (agent: string) => string,
  ): void {
    const weigh = memoHeadroom(snapshot);
    const agyHeadroom = weigh(PROVIDER_GOOGLE_AI_ULTRA);
    // Without a usage snapshot a manual latch still trusts agy's quota.
    const agyQuota = agyHeadroom.available || (snapshot === SNAPSHOT_ABSENT && view.state?.source === "manual");
    const callAgy = agyAgents.size > 0 && agyQuota && isAgyCallEligible(input);
    const blockingSingle = targets.length === 1 && targets[0]!.item === input && isBlocking(input);

    const agyEligible = (t: RewriteTarget): boolean => {
      if (!callAgy || !agyAgents.has(t.persona)) return false;
      const task = t.item.task;
      if (typeof task !== "string" || task.trim() === "") return false;
      if (t.structured && (PLACEHOLDER_PATTERN.test(task) || hasIncompatibleOverride(t.item, false))) return false;
      return !(blockingSingle && Object.hasOwn(input, "tasks"));
    };

    const decide = (t: RewriteTarget, allowAgy: boolean): Decision => {
      const useAgy = allowAgy && agyEligible(t);
      if (buildSet.has(t.persona)) return self === PROVIDER_GOOGLE_AI_ULTRA && useAgy ? { kind: "agy" } : undefined;
      const providers = routable.get(t.persona) ?? [];
      const order = providers.includes(PROVIDER_GOOGLE_AI_ULTRA) ? providers : [...providers, PROVIDER_GOOGLE_AI_ULTRA];
      let chosen: string | undefined;
      let best = Infinity;
      let agyUnweighed = false;
      for (const p of order) {
        if (p === self) continue;
        if (p === PROVIDER_GOOGLE_AI_ULTRA) {
          // Native google-ai-ultra is the exhausted surface; its quota slot is served by agy.
          if (!useAgy) continue;
          if (!agyHeadroom.available) {
            agyUnweighed = true;
            continue;
          }
        }
        const h = p === PROVIDER_GOOGLE_AI_ULTRA ? agyHeadroom : weigh(p);
        if (h.available && h.usedPercent < best) {
          chosen = p;
          best = h.usedPercent;
        }
      }
      if (chosen === undefined && agyUnweighed) chosen = PROVIDER_GOOGLE_AI_ULTRA;
      if (chosen === PROVIDER_GOOGLE_AI_ULTRA) return { kind: "agy" };
      const home = self === PROVIDER_GOOGLE_AI_ULTRA ? PROVIDER_ANTHROPIC : self;
      if (chosen === undefined) chosen = providers.includes(home) ? home : undefined;
      if (chosen !== undefined) return { kind: "native", provider: chosen };
      // No registered own-family agent: pin the own-family model so pi-subagents never falls back to
      // the rendered agentOverridesByProvider table (which binds this reviewer to google-ai-ultra).
      const binding = reviewBindings.get(t.persona)?.get(home);
      return binding === undefined ? undefined : { kind: "pin", model: pinnedModel(binding) };
    };

    // While the latch holds a reviewer is never launched on a google-ai-ultra model pin: the pin is
    // replaced with the binding of the provider the reviewer is routed to (dropped for agy or when
    // none is bound). A call-level pin first moves onto each nested item, so non-reviewers keep it.
    const homeProvider = self === PROVIDER_GOOGLE_AI_ULTRA ? PROVIDER_ANTHROPIC : self;
    const unpin = (t: RewriteTarget, d: Decision): void => {
      const opts = t.item === input && isPlainObject(input.options) ? input.options : undefined;
      if (!reviewSet.has(t.persona) || !(isGeminiModel(t.item.model) || isGeminiModel(opts?.model))) return;
      if (isGeminiModel(opts?.model)) delete opts!.model;
      const provider = d?.kind === "native" ? d.provider : d === undefined ? homeProvider : undefined;
      const binding = provider === undefined ? undefined : reviewBindings.get(t.persona)?.get(provider);
      const model = d?.kind === "pin" ? d.model : binding === undefined ? undefined : pinnedModel(binding);
      if (model === undefined) delete t.item.model;
      else t.item.model = model;
    };

    const apply = (allowAgy: boolean) => {
      let blockingAgy = false;
      const callPin = readOption(input, "model");
      const nested = nestedItems(input);
      if (isGeminiModel(callPin) && nested.length > 0) {
        for (const item of nested) if (!pinsModel(item)) item.model = callPin;
        delete input.model;
        if (isPlainObject(input.options)) delete input.options.model;
      }
      for (const t of targets) {
        const d = decide(t, allowAgy);
        if (d?.kind === "agy") {
          t.item.task = encodeAgyTask(t.item.task as string);
          t.item.agent = agyAgents.get(t.persona);
          blockingAgy ||= blockingSingle;
        } else if (d?.kind === "native") {
          t.item.agent = reviewAgentName(d.provider, t.persona);
        } else if (d?.kind === "pin") {
          t.item.agent = t.persona;
          t.item.model = d.model;
        }
        unpin(t, d);
      }
      if (blockingAgy) {
        input.tasks = [{ agent: input.agent, task: input.task }];
        delete input.agent;
        delete input.task;
      }
    };

    const before = structuredClone(input);
    const restore = (): void => {
      for (const key of Object.keys(input)) delete input[key];
      Object.assign(input, structuredClone(before));
    };
    apply(true);
    // An encoded task that overflows pi-subagents' workflow input cap stays on Pi.
    if (!fitsWorkflowInput(input)) {
      restore();
      // The restored input holds fresh item objects: re-collect the targets against them.
      const fresh = collectTargets(input, (p) => targets.some((t) => t.persona === p), skipNonGeminiPin, alias);
      targets.splice(0, targets.length, ...fresh);
      apply(false);
    }
  }

  pi.on("tool_call", async (ev: unknown, ctx: HarnessContext) => {
    try {
      if (
        (routable.size === 0 && agyAgents.size === 0 && overlayAgents.size === 0 && reviewBindings.size === 0) ||
        !isPlainObject(ev) ||
        ev.toolName !== A.SUBAGENT_TOOL
      )
        return undefined;
      const input = isPlainObject(ev.input) ? ev.input : undefined;
      if (input === undefined || !isSubagentDispatch(input)) return undefined;

      // A call pinning google-ai-ultra is the caller's choice, except while the fallback is latched.
      const eligible = isCallEligible(input);
      if ((eligible || isGeminiModel(readOption(input, "model"))) && (routable.size > 0 || agyAgents.size > 0 || reviewBindings.size > 0)) {
        const known = (p: string): boolean => routable.has(p) || agyAgents.has(p) || reviewBindings.has(p);
        // During the fallback a reviewer named by its google-ai-ultra runtime agent is that reviewer.
        const alias = (agent: string): string => {
          const persona = agent.startsWith(GEMINI_REVIEW_PREFIX) ? agent.slice(GEMINI_REVIEW_PREFIX.length) : "";
          return persona !== "" && reviewSet.has(persona) && reviewBindings.has(persona) ? persona : agent;
        };
        const fallbackCandidates = collectTargets(input, known, skipNonGeminiPin, alias);
        if (fallbackCandidates.length > 0) {
          const at = now();
          const pane = journalRoute();
          // Read at every launch: the latch decides per call, never the rendered settings.
          const view = await readFallback(at).catch(() => ({ active: false, state: null }) as AgyFallbackView);
          if (pane?.agyFallback === true || view.active) {
            // Journal first: a latched google-ai-ultra pane runs Claude as its live model.
            const self = pane?.provider ?? contextProvider(ctx) ?? PROVIDER_ANTHROPIC;
            fallbackRoute(input, fallbackCandidates, self, await read(at).catch(() => null), view, alias);
          } else if (eligible) {
            const candidates = collectTargets(input, (p) => routable.has(p));
            if (candidates.length > 0) nativeRoute(candidates, paneProvider(ctx), await read(at).catch(() => null));
          }
        }
      }

      const toolCallId = typeof ev.toolCallId === "string" ? ev.toolCallId : undefined;
      if (toolCallId !== undefined && (targetsGemini(input) || collectTargets(input, () => true, false).some((t) => targetsGemini(t.item)))) {
        if (geminiCalls.size >= 256) geminiCalls.clear();
        geminiCalls.add(toolCallId);
      }

      if (overlayAgents.size > 0) {
        for (const target of collectTargets(input, (p) => overlayAgents.has(p), false)) {
          target.item.agent = overlayAgents.get(target.persona);
        }
      }
    } catch {
      // routing must never block or break a subagent call
    }
    return undefined;
  });

  // A subagent launch that came back with a google-ai-ultra HTTP 429: record it (a foreground child
  // loads no Lotan extension, so nothing else saw it) and, once the fallback is latched, tell the
  // caller to retry at once. The retry routes through tool_call above, so it lands on Claude or agy.
  pi.on("tool_result", async (ev: unknown) => {
    try {
      if (!isPlainObject(ev) || ev.toolName !== A.SUBAGENT_TOOL) return undefined;
      const toolCallId = typeof ev.toolCallId === "string" ? ev.toolCallId : undefined;
      const sentToGemini = toolCallId !== undefined && geminiCalls.delete(toolCallId);
      // A successful result may well discuss 429s and Gemini; only a failed launch counts.
      if (ev.isError !== true) return undefined;
      const text = resultText(ev.content);
      const [is429, quota] = classify429({ errorMessage: text });
      if (!is429 || !(sentToGemini || /google-ai-ultra|gemini/i.test(text))) return undefined;
      const at = now();
      await record429(at, quota).catch(() => false);
      const view = await readFallback(at).catch(() => ({ active: false, state: null }) as AgyFallbackView);
      if (!view.active && journalRoute()?.agyFallback !== true) return undefined;
      const content = Array.isArray(ev.content) ? ev.content : [];
      return { content: [...content, { type: "text", text: FALLBACK_RETRY_NOTE }] };
    } catch {
      return undefined;
    }
  });

  /**
   * The Claude model a google-ai-ultra session moves to: its own persona's anthropic binding when it
   * runs as a bound reviewer, else the anthropic binding of the first reviewer bound to the same
   * google-ai-ultra model.
   */
  function claudeCounterpart(geminiModel: string): Binding | undefined {
    const own = selfPersona === undefined ? undefined : reviewBindings.get(selfPersona)?.get(PROVIDER_ANTHROPIC);
    if (own !== undefined) return own;
    for (const providers of reviewBindings.values()) {
      const gemini = providers.get(PROVIDER_GOOGLE_AI_ULTRA)?.model;
      const claude = providers.get(PROVIDER_ANTHROPIC);
      if (claude !== undefined && gemini !== undefined && (gemini === geminiModel || gemini === `${PROVIDER_GOOGLE_AI_ULTRA}/${geminiModel}`)) return claude;
    }
    return undefined;
  }

  // A session (a background subagent child or a pane) running on google-ai-ultra that gets an HTTP
  // 429 while the fallback is latched moves to Claude before Pi's automatic retry, so the retry runs
  // on Claude and nobody is asked.
  // Every other message returns at once (undefined, never a promise): only a failed turn waits.
  pi.on("message_end", (ev: unknown, ctx: HarnessContext) => {
    try {
      const msg = isPlainObject(ev) && isPlainObject(ev.message) ? ev.message : undefined;
      if (msg === undefined || msg.role !== "assistant" || msg.provider !== PROVIDER_GOOGLE_AI_ULTRA || msg.stopReason !== "error") return undefined;
      if (!classify429(msg)[0] || typeof pi.setModel !== "function") return undefined;
      return moveToClaude(msg, ctx);
    } catch {
      return undefined;
    }
  });

  async function moveToClaude(msg: Record<string, unknown>, ctx: HarnessContext): Promise<undefined> {
    try {
      await fallbackSettled().catch(() => {});
      const view = await readFallback(now()).catch(() => ({ active: false, state: null }) as AgyFallbackView);
      if (!view.active) return undefined;
      const current = isPlainObject(ctx) && isPlainObject((ctx as Record<string, unknown>).model) ? ((ctx as Record<string, unknown>).model as Record<string, unknown>) : undefined;
      const geminiModel = nonEmpty(msg.model) ?? nonEmpty(current?.id) ?? "";
      const target = claudeCounterpart(geminiModel);
      if (target === undefined) return undefined;
      const slash = target.model.indexOf("/");
      if (slash <= 0) return undefined;
      const model = ctx.modelRegistry?.find?.(target.model.slice(0, slash), target.model.slice(slash + 1));
      if (model === undefined || model === null) return undefined;
      if ((await pi.setModel!(model)) && target.thinking !== undefined) pi.setThinkingLevel?.(target.thinking);
    } catch {
      // the latch must never break a turn
    }
    return undefined;
  }

  pi.on("session_shutdown", () => {
    sessionGen++;
    dispose();
  });
}

function memoHeadroom(snapshot: Snapshot | null | typeof SNAPSHOT_ABSENT): (provider: string) => ReturnType<typeof providerHeadroom> {
  const memo = new Map<string, ReturnType<typeof providerHeadroom>>();
  return (p) => {
    let h = memo.get(p);
    if (h === undefined) {
      h = providerHeadroom(snapshot, p);
      memo.set(p, h);
    }
    return h;
  };
}
