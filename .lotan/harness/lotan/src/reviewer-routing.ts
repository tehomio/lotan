// Telemetry-independent N-provider cross-family reviewer routing for Pi sessions, plus the
// google-ai-ultra -> agy fallback subagent swap.
// On session_start it reads the workspace `.pi/settings.json` `subagents.reviewerBindings`
// (`{<review-persona>: {<provider>: {model, thinking?}}}`, written by `lotan activate`) and each
// review persona's rendered agent file, and registers one native Pi runtime agent
// `shachar-review-<provider>-<persona>` per bound provider through pi-subagents'
// runtime-agent-register event, carrying that binding's model and thinking. When the workspace (or
// $LOTAN_REPO) carries `.lotan/scripts/antigravity_delegate/launch.mjs`, it also registers one
// `lotan-agy-<persona>` external-cli agent per delegable review/build persona that has a rendered
// `.agents/agy-agents/agy-<persona>.md` (launch.mjs runs `agy --agent agy-<persona>`).
// On a `subagent` tool_call that targets a review persona, the pane provider is the live session
// model provider (anthropic-account-N reads as anthropic), else the run journal's spawn provider.
// Every other bound provider is weighed by its ~/.lotan/usage.json headroom: the available one
// with the lowest used percentage wins (ties keep bindings order). When none is available, or the
// snapshot is absent or stale, the call goes explicitly to the pane's own provider.
// While the agy fallback is active (the pane's spawn journaled `agy_fallback: true`, or an active
// ~/.lotan/agy-fallback.json) the pane's logical provider is the journal's first (a latched
// google-ai-ultra pane runs Claude), native google-ai-ultra reviewers are never chosen, and:
//   - anthropic pane: builders stay on Pi; a review picks agy (google-ai-ultra headroom) when it is
//     the healthiest non-self provider, else a native reviewer, else same-family Claude;
//   - google-ai-ultra pane: delegable builders go to agy while its Gemini quota is available;
//     reviews go to native Claude (or the healthiest other non-google provider).
// An agy rewrite encodes the task as `LOTAN_AGY_TASK_V2:<base64url>` and honours pi-subagents'
// external-cli limits: no model/thinking/fast/outputSchema/acceptance/gate/agentContract/
// toolBudget/fork/skill overrides, no unresolved {task}/{previous}/{outputs.*} placeholders, and
// workflow/tasks/chain input within 16 KiB. pi-subagents refuses `async: false` on a direct
// external-cli call (and refuses `workflow`/`args` in 0.91.0) but awaits external-cli `tasks`
// children, so a blocking single call becomes a one-task `tasks` call. Anything ineligible stays on Pi/Claude.
import { closeSync, fstatSync, openSync, readFileSync, readSync, statSync } from "node:fs";
import { join } from "node:path";
import type { HarnessApi, HarnessContext } from "./adapter.ts";
import { PROVIDER_GOOGLE_AI_ULTRA, readAgyFallback } from "./agy-fallback.ts";
import type { AgyFallbackView } from "./agy-fallback.ts";
import * as A from "./attrs.ts";
import { parseTraceparent } from "./contract.ts";
import { readBinding } from "./env.ts";
import { readSnapshot, SNAPSHOT_ABSENT } from "./read-snapshot.ts";
import { providerHeadroom } from "./snapshot.ts";
import type { Snapshot } from "./snapshot.ts";

export const REVIEW_AGENT_PREFIX = "shachar-review-";
export const RUNTIME_AGENT_REGISTER_EVENT = "pi-subagents:runtime-agent-register:v1";
export const REVIEW_PERSONAS = [
  "plan-architect",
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
] as const;
const BUILD_SET: ReadonlySet<string> = new Set(DELEGABLE_BUILD_PERSONAS);

export const AGY_AGENT_PREFIX = "lotan-agy-";
export const AGY_TASK_PREFIX = "LOTAN_AGY_TASK_V2:";
// pi-subagents MAX_ARGS_BYTES for workflow args and structured tasks/chain input.
export const WORKFLOW_INPUT_MAX_BYTES = 16 * 1024;
const PLACEHOLDER_PATTERN = /\{(?:task|previous|outputs\.[A-Za-z_][A-Za-z0-9_]*)\}/;
// The delegation bridge, newest layout first (`.shachar` is the legacy root).
const ASSET_ROOTS = [".lotan", ".shachar"] as const;

export const PROVIDER_ANTHROPIC = "anthropic";
const ANTHROPIC_ACCOUNT = /^anthropic-account-\d+$/;

// Rendered persona agent files, newest location first (`.pi/agents` is the legacy slot).
const PERSONA_DIRS = [join(".agents", "agents"), join(".pi", "agents")] as const;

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

/** Review persona -> provider -> binding, in settings order; malformed entries are skipped. */
function readReviewerBindings(cwd: string): Map<string, Map<string, Binding>> {
  const out = new Map<string, Map<string, Binding>>();
  let doc: unknown;
  try {
    doc = JSON.parse(readFileSync(join(cwd, ".pi", "settings.json"), "utf8"));
  } catch {
    return out;
  }
  const subagents = isPlainObject(doc) && isPlainObject(doc.subagents) ? doc.subagents : undefined;
  const bindings = subagents && isPlainObject(subagents.reviewerBindings) ? subagents.reviewerBindings : undefined;
  if (bindings === undefined) return out;
  for (const [persona, byProvider] of Object.entries(bindings)) {
    if (!REVIEW_SET.has(persona) || !isPlainObject(byProvider)) continue;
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

/** The runtime definition (minus model and thinking) taken from a rendered persona agent file. */
function readPersonaDefinition(cwd: string, persona: string): Record<string, unknown> | undefined {
  for (const dir of PERSONA_DIRS) {
    let text: string;
    try {
      text = readFileSync(join(cwd, dir, `${persona}.md`), "utf8");
    } catch {
      continue;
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
      description: nonEmpty(meta.get("description")) ?? `Cross-family ${persona} reviewer`,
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
    return definition;
  }
  return undefined;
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

function isCallEligible(input: Record<string, unknown>): boolean {
  const action = readOption(input, "action");
  if (action !== undefined && (typeof action !== "string" || action.trim() !== "")) return false;
  if (Object.hasOwn(input, "workflowScript")) return false;
  const workflow = readOption(input, "workflow");
  if (workflow !== undefined && workflow !== "false" && !isParallelWorkflow(workflow)) return false;
  if (isPlainObject(input.options) && Object.hasOwn(input.options, "script") && !isUnset(input.options.script)) return false;
  return readOption(input, "model") === undefined;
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

function collectTargets(input: Record<string, unknown>, routable: (persona: string) => boolean): RewriteTarget[] {
  const out: RewriteTarget[] = [];
  const seen = new Set<Record<string, unknown>>();
  const maybeAdd = (item: Record<string, unknown>, nested: boolean) => {
    if (seen.has(item) || typeof item.agent !== "string") return;
    const persona = item.agent.trim();
    if (!routable(persona) || (nested && pinsModel(item))) return;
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

/** launch.mjs and the persona -> agy agent file map, from the workspace or $LOTAN_REPO. */
function findDelegationAssets(cwd: string, env: Record<string, string | undefined>): { launchPath: string; personas: string[] } | undefined {
  const roots = [cwd, nonEmpty(env.LOTAN_REPO)].filter((r): r is string => r !== undefined);
  for (const root of roots) {
    for (const dot of ASSET_ROOTS) {
      const launchPath = join(root, dot, "scripts", "antigravity_delegate", "launch.mjs");
      if (!isRegularFile(launchPath)) continue;
      // Repo-scope agy agents live under .agents/agy-agents; <dot>/agy-agents is the legacy fallback.
      const personas = [...REVIEW_PERSONAS, ...DELEGABLE_BUILD_PERSONAS].filter(
        (p) => isRegularFile(join(root, ".agents", "agy-agents", `agy-${p}.md`)) || isRegularFile(join(root, dot, "agy-agents", `agy-${p}.md`)),
      );
      return { launchPath, personas };
    }
  }
  return undefined;
}

function resolveTraceparent(env: Record<string, string | undefined>): { bound: boolean; traceparent: string } {
  const binding = readBinding(env);
  if (binding !== undefined) return { bound: true, traceparent: binding.traceparent ?? "" };
  const direct = env.TRACEPARENT;
  if (typeof direct === "string" && parseTraceparent(direct) !== null) return { bound: false, traceparent: direct };
  return { bound: false, traceparent: "" };
}

/** Where one subagent target goes: agy, a native reviewer on `provider`, or nowhere (unchanged). */
type Decision = { kind: "agy" } | { kind: "native"; provider: string } | undefined;

export function registerReviewerRouting(pi: HarnessApi, deps: ReviewerRoutingDeps = {}): void {
  const read = deps.read ?? readSnapshot;
  const readFallback = deps.readFallback ?? ((now: number) => readAgyFallback(now));
  const now = deps.now ?? Date.now;
  const env = deps.env ?? process.env;
  // Snapshot at extension load so a sibling in-process child overwriting PI_SUBAGENT_EXTENSION_BINDINGS cannot leak.
  const initialTrace = resolveTraceparent(env);
  const spawnToken = nonEmpty(env.LOTAN_SPAWN);

  let registrations: RuntimeRegistration[] = [];
  // Persona -> providers with a registered shachar-review agent, in bindings order.
  const routable = new Map<string, string[]>();
  // Persona -> registered lotan-agy agent.
  const agyAgents = new Map<string, string>();
  // The pane's journaled spawn; re-read until found while a spawn token is set.
  let route: PaneRoute | undefined;
  let routeResolved = false;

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
    route = undefined;
    routeResolved = false;
    for (const registration of active) {
      try {
        registration.dispose();
      } catch {
        // never break harness shutdown
      }
    }
  }

  function registerAgyAgents(cwd: string, ctx: HarnessContext): void {
    const assets = findDelegationAssets(cwd, env);
    if (assets === undefined) return;
    let sessionId = "";
    try {
      const id = ctx.sessionManager?.getSessionId?.();
      if (typeof id === "string") sessionId = id;
    } catch {
      sessionId = "";
    }
    const traceparent = initialTrace.bound || initialTrace.traceparent !== "" ? initialTrace.traceparent : resolveTraceparent(env).traceparent;
    for (const persona of assets.personas) {
      const name = `${AGY_AGENT_PREFIX}${persona}`;
      const ok = register(name, {
        description: `Antigravity CLI delegation for ${persona}`,
        systemPrompt: "Follow the task using the selected Antigravity agent.",
        runner: { type: "external-cli", command: process.execPath, args: [assets.launchPath, persona, sessionId, traceparent], promptDelivery: "stdin" },
        defaultAsync: true,
      });
      if (ok) agyAgents.set(persona, name);
    }
  }

  pi.on("session_start", (_event, ctx: HarnessContext) => {
    dispose();
    const cwd = typeof ctx?.cwd === "string" && ctx.cwd.trim() !== "" ? ctx.cwd : undefined;
    if (cwd === undefined || typeof pi.events?.emit !== "function") return;
    for (const [persona, providers] of readReviewerBindings(cwd)) {
      const base = readPersonaDefinition(cwd, persona);
      if (base === undefined) continue;
      const registered = [...providers].filter(([provider, binding]) =>
        register(reviewAgentName(provider, persona), { ...base, model: binding.model, ...(binding.thinking === undefined ? {} : { thinking: binding.thinking }) }),
      );
      if (registered.length > 0) routable.set(persona, registered.map(([provider]) => provider));
    }
    registerAgyAgents(cwd, ctx);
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
  function fallbackRoute(input: Record<string, unknown>, targets: RewriteTarget[], self: string, snapshot: Snapshot | null | typeof SNAPSHOT_ABSENT, view: AgyFallbackView): void {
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
      if (BUILD_SET.has(t.persona)) return self === PROVIDER_GOOGLE_AI_ULTRA && useAgy ? { kind: "agy" } : undefined;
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
      if (chosen === undefined) {
        const home = self === PROVIDER_GOOGLE_AI_ULTRA ? PROVIDER_ANTHROPIC : self;
        chosen = providers.includes(home) ? home : undefined;
      }
      return chosen === undefined ? undefined : { kind: "native", provider: chosen };
    };

    const apply = (allowAgy: boolean) => {
      let blockingAgy = false;
      for (const t of targets) {
        const d = decide(t, allowAgy);
        if (d?.kind === "agy") {
          t.item.task = encodeAgyTask(t.item.task as string);
          t.item.agent = agyAgents.get(t.persona);
          blockingAgy ||= blockingSingle;
        } else if (d?.kind === "native") {
          t.item.agent = reviewAgentName(d.provider, t.persona);
        }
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
      const fresh = collectTargets(input, (p) => targets.some((t) => t.persona === p));
      targets.splice(0, targets.length, ...fresh);
      apply(false);
    }
  }

  pi.on("tool_call", async (ev: unknown, ctx: HarnessContext) => {
    try {
      if ((routable.size === 0 && agyAgents.size === 0) || !isPlainObject(ev) || ev.toolName !== A.SUBAGENT_TOOL) return undefined;
      const input = isPlainObject(ev.input) ? ev.input : undefined;
      if (input === undefined || !isCallEligible(input)) return undefined;
      const candidates = collectTargets(input, (p) => routable.has(p) || agyAgents.has(p));
      if (candidates.length === 0) return undefined;

      const at = now();
      const pane = journalRoute();
      const view = await readFallback(at).catch(() => ({ active: false, state: null }) as AgyFallbackView);
      const snapshot = await read(at).catch(() => null);
      if (pane?.agyFallback === true || view.active) {
        // Journal first: a latched google-ai-ultra pane runs Claude as its live model.
        const self = pane?.provider ?? contextProvider(ctx) ?? PROVIDER_ANTHROPIC;
        fallbackRoute(input, candidates, self, snapshot, view);
        return undefined;
      }
      nativeRoute(
        candidates.filter((t) => routable.has(t.persona)),
        paneProvider(ctx),
        snapshot,
      );
    } catch {
      // routing must never block or break a subagent call
    }
    return undefined;
  });

  pi.on("session_shutdown", () => {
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
