// Telemetry-independent N-provider cross-family reviewer routing for Pi sessions.
// On session_start it reads the workspace `.pi/settings.json` `subagents.reviewerBindings`
// (`{<review-persona>: {<provider>: {model, thinking?}}}`, written by `shachar activate`) and each
// review persona's rendered agent file, and registers one native Pi runtime agent
// `shachar-review-<provider>-<persona>` per bound provider through pi-subagents'
// runtime-agent-register event, carrying that binding's model and thinking.
// On a `subagent` tool_call that targets a review persona, the pane provider is the live session
// model provider (anthropic-account-N reads as anthropic), else the run journal's spawn provider.
// Every other bound provider is weighed by its ~/.shachar/usage.json headroom: the available one
// with the lowest used percentage wins (ties keep bindings order). When none is available, or the
// snapshot is absent or stale, the call goes explicitly to the pane's own provider.
import { closeSync, fstatSync, openSync, readFileSync, readSync } from "node:fs";
import { join } from "node:path";
import type { HarnessApi, HarnessContext } from "./adapter.ts";
import * as A from "./attrs.ts";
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

function spawnProvider(line: Buffer, spawn: string | undefined): string | undefined {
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
  return provider === undefined ? PROVIDER_ANTHROPIC : normalizeProvider(provider);
}

/**
 * The pane provider from the journal's run.spawned/run.revived events. With a spawn token, only the
 * latest event whose data.spawn matches it counts and undefined means not journaled yet; without
 * one, the latest event counts and "anthropic" is the default.
 */
export function detectPaneProvider(journal: string | undefined, spawn?: string): string | undefined {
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

type RewriteTarget = { item: Record<string, unknown>; persona: string };

function collectTargets(input: Record<string, unknown>, routable: ReadonlyMap<string, unknown>): RewriteTarget[] {
  const out: RewriteTarget[] = [];
  const seen = new Set<Record<string, unknown>>();
  const maybeAdd = (item: Record<string, unknown>, nested: boolean) => {
    if (seen.has(item) || typeof item.agent !== "string") return;
    const persona = item.agent.trim();
    if (!routable.has(persona) || (nested && pinsModel(item))) return;
    seen.add(item);
    out.push({ item, persona });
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

export function registerReviewerRouting(pi: HarnessApi, deps: ReviewerRoutingDeps = {}): void {
  const read = deps.read ?? readSnapshot;
  const now = deps.now ?? Date.now;
  const env = deps.env ?? process.env;

  let registrations: RuntimeRegistration[] = [];
  // Persona -> providers with a registered shachar-review agent, in bindings order.
  const routable = new Map<string, string[]>();
  // Undefined until the current spawn's journal event is found.
  let journalProvider: string | undefined;

  function paneProvider(ctx: unknown): string {
    const live = contextProvider(ctx);
    if (live !== undefined) return live;
    journalProvider ??= detectPaneProvider(env.TEVEL_SCHEDULER_JOURNAL, env.TEVEL_SCHEDULER_SPAWN);
    return journalProvider ?? PROVIDER_ANTHROPIC;
  }

  function dispose(): void {
    const active = registrations;
    registrations = [];
    routable.clear();
    journalProvider = undefined;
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
    for (const [persona, providers] of readReviewerBindings(cwd)) {
      const base = readPersonaDefinition(cwd, persona);
      if (base === undefined) continue;
      const registered: string[] = [];
      for (const [provider, binding] of providers) {
        const request: RuntimeRegistrationRequest = {
          version: 1,
          name: reviewAgentName(provider, persona),
          definition: { ...base, model: binding.model, ...(binding.thinking === undefined ? {} : { thinking: binding.thinking }) },
        };
        try {
          pi.events.emit(RUNTIME_AGENT_REGISTER_EVENT, request);
        } catch {
          continue;
        }
        if (request.result?.ok !== true || typeof request.result.registration?.dispose !== "function") continue;
        registrations.push(request.result.registration);
        registered.push(provider);
      }
      if (registered.length > 0) routable.set(persona, registered);
    }
  });

  pi.on("tool_call", async (ev: unknown, ctx: HarnessContext) => {
    try {
      if (routable.size === 0 || !isPlainObject(ev) || ev.toolName !== A.SUBAGENT_TOOL) return undefined;
      const input = isPlainObject(ev.input) ? ev.input : undefined;
      if (input === undefined || !isCallEligible(input)) return undefined;
      const targets = collectTargets(input, routable);
      if (targets.length === 0) return undefined;

      const self = paneProvider(ctx);
      const snapshot = await read(now()).catch(() => null);
      const headroom = new Map<string, ReturnType<typeof providerHeadroom>>();
      const weigh = (p: string) => {
        let h = headroom.get(p);
        if (h === undefined) {
          h = providerHeadroom(snapshot, p);
          headroom.set(p, h);
        }
        return h;
      };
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
    } catch {
      // routing must never block or break a subagent call
    }
    return undefined;
  });

  pi.on("session_shutdown", () => {
    dispose();
  });
}
