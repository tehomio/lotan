// Telemetry-independent bidirectional Antigravity persona delegation for Pi sessions.
// Registers `shachar-agy-<persona>` external-cli agents for every delegable persona on
// session_start when the workspace carries launch.mjs and all agy-<persona>.md agent manifests,
// and reads the pane's provider from TEVEL_SCHEDULER_JOURNAL: the run.spawned/run.revived event
// whose data.spawn matches TEVEL_SCHEDULER_SPAWN, or the latest such event when no spawn token is
// set (absent, unreadable, or manual reads as "anthropic"). The scheduler journals the spawn event
// only after the pane launches, so an unmatched token stays unlatched and is re-checked on each
// tool_call (that call routes as "anthropic") until the matching event lands.
// On an anthropic pane, eligible review calls rewrite to Antigravity Gemini when
// ~/.shachar/usage.json reports fresh Gemini quota above 5% remaining; builders stay on Pi.
// On an antigravity-gemini pane, eligible builder calls rewrite to Gemini under the same quota
// rule, and review calls stay on native Pi Opus unless Anthropic is exhausted, when they fall
// back to Gemini. pi-subagents refuses `async: false` for a direct external-cli call but awaits
// external-cli workflow children, so a blocking single call becomes a one-task
// `workflow: "parallel"` call and the parent still blocks for the result.
import { closeSync, fstatSync, openSync, readSync, statSync } from "node:fs";
import { join } from "node:path";
import type { HarnessApi, HarnessContext } from "./adapter.ts";
import * as A from "./attrs.ts";
import { parseTraceparent } from "./contract.ts";
import { readBinding } from "./env.ts";
import { readSnapshot, SNAPSHOT_ABSENT } from "./read-snapshot.ts";
import { isAgyGeminiAvailable, isAnthropicAvailable } from "./snapshot.ts";
import type { Snapshot } from "./snapshot.ts";

export const AGY_AGENT_PREFIX = "shachar-agy-";
export const AGY_TASK_PREFIX = "SHACHAR_AGY_TASK_V2:";
export const RUNTIME_AGENT_REGISTER_EVENT = "pi-subagents:runtime-agent-register:v1";
export const REVIEW_PERSONAS = [
  "plan-architect",
  "review-senior-engineer",
  "sdet",
  "test-verifier",
] as const;
export const AUTHOR_PERSONAS = [
  "architect",
  "principal-architect",
  "senior-engineer",
  "mid-engineer",
  "junior-engineer",
  "infra-devops-engineer",
  "failure-triager",
  "technical-writer",
  "workflow-mechanic",
  "release-mechanic",
] as const;
export const DELEGABLE_PERSONAS = [...REVIEW_PERSONAS, ...AUTHOR_PERSONAS] as const;
const REVIEW_SET: ReadonlySet<string> = new Set(REVIEW_PERSONAS);

export const PROVIDER_ANTHROPIC = "anthropic";
export const PROVIDER_ANTIGRAVITY_GEMINI = "antigravity-gemini";
export type PaneProvider = typeof PROVIDER_ANTHROPIC | typeof PROVIDER_ANTIGRAVITY_GEMINI;

// Journal scan bounds: 64 KiB per line (sources.ts JournalTail), read backward in 1 MiB chunks,
// never more than 64 MiB from the end.
const JOURNAL_CHUNK = 1024 * 1024;
const JOURNAL_MAX_LINE = 65536;
const JOURNAL_MAX_SCAN_BYTES = 64 * JOURNAL_CHUNK;
const NL = 0x0a;

const PLACEHOLDER_PATTERN = /\{(?:task|previous|outputs\.[A-Za-z_][A-Za-z0-9_]*)\}/;
// pi-subagents MAX_ARGS_BYTES for workflow args and structured tasks/chain input.
const WORKFLOW_INPUT_MAX_BYTES = 16 * 1024;

type RuntimeRegistration = { dispose: () => void };
type RuntimeRegistrationRequest = {
  version: 1;
  name: string;
  definition: Record<string, unknown>;
  result?: { ok?: boolean; registration?: RuntimeRegistration; error?: unknown };
};

export interface ReviewerRoutingDeps {
  read?: (now: number) => Promise<Snapshot | null | typeof SNAPSHOT_ABSENT>;
  now?: () => number;
  env?: Record<string, string | undefined>;
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function isRegularFile(path: string): boolean {
  try {
    return statSync(path).isFile();
  } catch {
    return false;
  }
}

function hasDelegationAssets(cwd: string): string | undefined {
  const launchPath = join(cwd, ".shachar", "scripts", "antigravity_delegate", "launch.mjs");
  if (!isRegularFile(launchPath)) return undefined;
  for (const persona of DELEGABLE_PERSONAS) {
    if (!isRegularFile(join(cwd, ".shachar", "agy-agents", `agy-${persona}.md`))) return undefined;
  }
  return launchPath;
}

function spawnProvider(line: Buffer, spawn: string | undefined): PaneProvider | undefined {
  let e: unknown;
  try {
    e = JSON.parse(line.toString("utf8"));
  } catch {
    return undefined;
  }
  if (!isPlainObject(e) || (e.event !== "run.spawned" && e.event !== "run.revived")) return undefined;
  const data = isPlainObject(e.data) ? e.data : {};
  if (spawn !== undefined && data.spawn !== spawn) return undefined;
  return data.provider === PROVIDER_ANTIGRAVITY_GEMINI ? PROVIDER_ANTIGRAVITY_GEMINI : PROVIDER_ANTHROPIC;
}

/**
 * The pane provider from the journal's run.spawned/run.revived events. With a spawn token, only the
 * latest event whose data.spawn matches it counts and undefined means not journaled yet; without
 * one, the latest event counts and "anthropic" is the default.
 */
export function detectPaneProvider(journal: string | undefined, spawn?: string): PaneProvider | undefined {
  const token = typeof spawn === "string" && spawn.trim() !== "" ? spawn : undefined;
  const missing = token === undefined ? PROVIDER_ANTHROPIC : undefined;
  if (typeof journal !== "string" || journal.trim() === "") return missing;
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
        if (n <= 0) return missing;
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
        const found = line.length <= JOURNAL_MAX_LINE ? spawnProvider(line, token) : undefined;
        if (found !== undefined) return found;
        hi = nl;
      }
      const head = buf.subarray(0, hi);
      if (start === 0) return (head.length <= JOURNAL_MAX_LINE ? spawnProvider(head, token) : undefined) ?? missing;
      carry = head.length > JOURNAL_MAX_LINE ? null : Buffer.from(head);
    }
  } catch {
    // unreadable journal: manual anthropic pane, or a spawn not journaled yet
  } finally {
    if (fd !== null) {
      try {
        closeSync(fd);
      } catch {
        // ignore
      }
    }
  }
  return missing;
}

function resolveTraceparent(env: Record<string, string | undefined>): { bound: boolean; traceparent: string } {
  const binding = readBinding(env);
  if (binding !== undefined) return { bound: true, traceparent: binding.traceparent ?? "" };
  const direct = env.TRACEPARENT;
  if (typeof direct === "string" && parseTraceparent(direct) !== null) return { bound: false, traceparent: direct };
  return { bound: false, traceparent: "" };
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
  if (get("acceptance") !== undefined) return true;
  if (get("gate") !== undefined) return true;
  if (get("agentContract") !== undefined) return true;
  if (get("toolBudget") !== undefined) return true;
  if (get("context") === "fork") return true;
  const skill = get("skill");
  if (
    skill !== undefined &&
    skill !== false &&
    skill !== "false" &&
    !(Array.isArray(skill) && skill.length === 0) &&
    !(typeof skill === "string" && skill.trim() === "")
  ) {
    return true;
  }
  return false;
}

function isParallelWorkflow(workflow: unknown): boolean {
  return typeof workflow === "string" && workflow.trim() === "parallel";
}

function isBlocking(input: Record<string, unknown>): boolean {
  const asyncVal = readOption(input, "async");
  return asyncVal === false || asyncVal === "false";
}

function isCallEligible(input: Record<string, unknown>): boolean {
  const action = readOption(input, "action");
  if (action !== undefined && (typeof action !== "string" || action.trim() !== "")) return false;
  if (Object.hasOwn(input, "workflowScript")) return false;
  const workflow = readOption(input, "workflow");
  if (workflow !== undefined && workflow !== "false" && !isParallelWorkflow(workflow)) return false;
  if (isPlainObject(input.options) && Object.hasOwn(input.options, "script") && !isUnset(input.options.script)) return false;
  const foregroundOnly = readOption(input, "foregroundOnly");
  if (foregroundOnly === true || foregroundOnly === "true") return false;
  const clarify = readOption(input, "clarify");
  if (clarify === true || clarify === "true") return false;
  return !hasIncompatibleOverride(input, true);
}

type RewriteTarget = { item: Record<string, unknown>; persona: string; agent: string; task: string };

function collectTargets(input: Record<string, unknown>, registered: ReadonlyMap<string, string>): RewriteTarget[] {
  const out: RewriteTarget[] = [];
  const seen = new Set<Record<string, unknown>>();
  const maybeAdd = (item: Record<string, unknown>, structured: boolean) => {
    if (seen.has(item)) return;
    if (typeof item.agent !== "string" || typeof item.task !== "string") return;
    const persona = item.agent.trim();
    const targetAgent = registered.get(persona);
    if (targetAgent === undefined) return;
    if (item.task.trim() === "") return;
    if (structured) {
      if (PLACEHOLDER_PATTERN.test(item.task) || hasIncompatibleOverride(item, false)) return;
    }
    seen.add(item);
    out.push({ item, persona, agent: targetAgent, task: item.task });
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

export function registerReviewerRouting(pi: HarnessApi, deps: ReviewerRoutingDeps = {}): void {
  const read = deps.read ?? readSnapshot;
  const now = deps.now ?? Date.now;
  const env = deps.env ?? process.env;
  // Snapshot at extension load so a sibling in-process child overwriting PI_SUBAGENT_EXTENSION_BINDINGS cannot leak.
  const initialTrace = resolveTraceparent(env);

  let registrations: RuntimeRegistration[] = [];
  // Persona -> registered shachar-agy agent; the pane provider narrows which ones route per call.
  const registeredAgents = new Map<string, string>();
  // Undefined until the current spawn's journal event is found.
  let paneProvider: PaneProvider | undefined;

  function resolvePaneProvider(): PaneProvider {
    paneProvider ??= detectPaneProvider(env.TEVEL_SCHEDULER_JOURNAL, env.TEVEL_SCHEDULER_SPAWN);
    return paneProvider ?? PROVIDER_ANTHROPIC;
  }

  function dispose(): void {
    const active = registrations;
    registrations = [];
    registeredAgents.clear();
    paneProvider = undefined;
    for (const registration of active) {
      try {
        registration.dispose();
      } catch {
        // never break harness shutdown
      }
    }
  }

  pi.on("session_start", (_event, ctx: HarnessContext) => {
    dispose();
    const cwd = typeof ctx?.cwd === "string" && ctx.cwd.trim() !== "" ? ctx.cwd : undefined;
    if (cwd === undefined || typeof pi.events?.emit !== "function") return;
    const launchPath = hasDelegationAssets(cwd);
    if (launchPath === undefined) return;

    let sessionId = "";
    try {
      const id = ctx.sessionManager?.getSessionId?.();
      if (typeof id === "string") sessionId = id;
    } catch {
      sessionId = "";
    }
    const traceparent = initialTrace.bound || initialTrace.traceparent !== "" ? initialTrace.traceparent : resolveTraceparent(env).traceparent;

    const routable = new Map<string, string>();
    for (const persona of DELEGABLE_PERSONAS) {
      const name = `${AGY_AGENT_PREFIX}${persona}`;
      const request: RuntimeRegistrationRequest = {
        version: 1,
        name,
        definition: {
          description: `Antigravity delegation for ${persona}`,
          systemPrompt: "Follow the task using the selected Antigravity agent.",
          runner: {
            type: "external-cli",
            command: process.execPath,
            args: [launchPath, persona, sessionId, traceparent],
            promptDelivery: "stdin",
          },
          defaultAsync: true,
        },
      };
      try {
        pi.events.emit(RUNTIME_AGENT_REGISTER_EVENT, request);
      } catch {
        dispose();
        return;
      }
      if (request.result?.ok !== true || typeof request.result.registration?.dispose !== "function") {
        dispose();
        return;
      }
      registrations.push(request.result.registration);
      routable.set(persona, name);
    }
    resolvePaneProvider();
    for (const [persona, name] of routable) registeredAgents.set(persona, name);
  });

  pi.on("tool_call", async (ev: unknown) => {
    try {
      if (registeredAgents.size === 0 || !isPlainObject(ev) || ev.toolName !== A.SUBAGENT_TOOL) return undefined;
      const input = isPlainObject(ev.input) ? ev.input : undefined;
      if (input === undefined || !isCallEligible(input)) return undefined;
      const provider = resolvePaneProvider();
      // Builders route only from an antigravity-gemini pane; filtering precedes any snapshot read.
      let targets = collectTargets(input, registeredAgents).filter(
        (t) => provider === PROVIDER_ANTIGRAVITY_GEMINI || REVIEW_SET.has(t.persona),
      );
      if (targets.length === 0) return undefined;
      const blockingSingle = targets[0]?.item === input && isBlocking(input);
      if (blockingSingle && Object.hasOwn(input, "args")) return undefined;

      const snapshot = await read(now()).catch(() => null);
      if (!isAgyGeminiAvailable(snapshot)) return undefined;
      // An antigravity-gemini pane keeps cross-family Opus reviewers while Anthropic has quota.
      if (provider === PROVIDER_ANTIGRAVITY_GEMINI && isAnthropicAvailable(snapshot)) {
        targets = targets.filter((t) => !REVIEW_SET.has(t.persona));
        if (targets.length === 0) return undefined;
      }

      const before = structuredClone(input);
      for (const target of targets) {
        target.item.agent = target.agent;
        target.item.task = encodeAgyTask(target.task);
      }
      if (blockingSingle) {
        input.workflow = "parallel";
        input.args = { tasks: [{ agent: input.agent, task: input.task }] };
        delete input.agent;
        delete input.task;
      }
      // An encoded task that overflows pi-subagents' workflow input cap stays on same-family Pi.
      if (!fitsWorkflowInput(input)) {
        for (const key of Object.keys(input)) delete input[key];
        Object.assign(input, before);
      }
    } catch {
      // routing must never block or break a subagent call
    }
    return undefined;
  });

  pi.on("session_shutdown", () => {
    dispose();
  });
}
