// Hook wiring for the harness telemetry adapter: register() snapshots the environment into one
// Session (session.ts) and routes each harness event to its hook module — startup.ts
// (session_start), chat-hooks.ts (before_agent_start, message_start, message_end), tool-hooks.ts
// (tool_execution_start, tool_call, tool_execution_end) and shutdown.ts (session_shutdown).
//
// HOOK ORDER (assumption 1d; pi-agent-core 1.0.4 dist/agent-loop.js:376-437 sequential and
// :408-460 parallel, :485-530 prepareToolCall, :640-648 emitToolExecutionEnd; pi-coding-agent
// dist/core/agent-session.js:321-345 _beforeToolCall, :932-960 event forwarding): for each tool
// call `tool_execution_start` fires first, then the extension `tool_call` hook (beforeToolCall),
// then the tool executes, then `tool_result` (afterToolCall), then `tool_execution_end`. So the
// execute_tool span started at tool_execution_start EXISTS when tool_call builds the subagent
// binding. Every extension event is awaited inline by the agent loop (agent.js processEvents,
// runner.js:813-840 emit), so handlers never interleave. A throwing tool_call handler BLOCKS the
// tool (agent-session.js:338-343), so every handler here is try/catch-wrapped and returns
// undefined.
//
// BINDING SNAPSHOT RULE (assumption 1a): the pi-subagents runner applies the child-only binding as
// PI_SUBAGENT_EXTENSION_BINDINGS in process.env under a per-process load lock that lasts only until
// session_start (pi-subagents src/runs/shared/child-session.js:116, :393 applyProcessEnv), then the
// next child in the same process overwrites it. The binding is therefore read ONCE, in the factory
// (register), and never re-read.
//
// AMBIGUITY 2 — ABORT DETECTION: settled in tool-hooks.ts (see its header).
//
// AMBIGUITY 1 — HARNESS VERSION: settled in index.ts (see its header); register() receives it as
// deps.harnessVersion and never looks it up itself.
//
// USER OTLP CONFIG FILE (design D3, otlpfile.ts): register() reads the file ONCE, through
// deps.readOTLPFile, after the OTEL_SDK_DISABLED check (read from the environment only), and
// resolves it against deps.env key by key — process.env is never assigned, because several child
// sessions share one runner process and every child process would inherit the token. Then, as Go
// Install does:
//   - an accepted file carrying SHACHAR_TELEMETRY_DISABLED beats every OTEL_* variable: nothing is
//     exported and no socket is opened. With the local-log cap at 0 (or no absolute home) the
//     adapter registers nothing, as with no endpoint; otherwise it registers with all three signals
//     on and every exporter replaced by the local log (locallog.ts) under the state directory;
//   - otherwise exportplan.ts selects the exporters per signal (protocol, per-signal endpoints,
//     SHACHAR_TELEMETRY_SIGNALS_OFF, cleartext and endpoint rules); a refusal is one stderr line.
// The configured resource attributes travel on in Session.otlp to startup.ts. Session.env stays
// deps.env itself: manual mode exports TEVEL_TELEMETRY_POSITION_FILE into it (startup.ts).
//
// NAMESPACE: LOTAN_TELEMETRY_NAMESPACE from the environment (Go WorkerPolicyEnv exports it), else
// the user file's LOTAN_TELEMETRY_NAMESPACE, else tevel (attrs.ts resolveNamespace). Under lotan the
// inherited lotan.* resource attributes are read under their canonical keys and every signal is
// renamed on export (otel.ts).
import { tmpdir as osTmpdir } from "node:os";
import * as A from "./attrs.ts";
import { beforeAgentStart, messageEnd, messageStart } from "./chat-hooks.ts";
import { parseResourceAttributes, readBinding, resolveMode } from "./env.ts";
import type { Binding } from "./env.ts";
import { resolveEndpoints } from "./telemetry-config.ts";
import { localLogErrorLine, onceReporter } from "./locallog.ts";
import type { LocalLogReporter } from "./locallog.ts";
import { defaultRunner } from "./lookups.ts";
import type { Runner } from "./lookups.ts";
import type { Providers, TestExporters } from "./otel.ts";
import { otlpFilePath, readOTLPFile } from "./otlpfile.ts";
import type { OTLPFile } from "./otlpfile.ts";
import { createSession } from "./session.ts";
import type { Session } from "./session.ts";
import { shutdown } from "./shutdown.ts";
import { sessionStart } from "./startup.ts";
import { toolCall, toolEnd, toolStart } from "./tool-hooks.ts";
import { isOwnSinkPath } from "./usage-io.ts";

export interface HarnessContext {
  signal?: AbortSignal;
  thinkingLevel?: string;
  cwd?: string;
  sessionManager?: {
    getSessionId?: () => string | null | undefined;
  };
}

/** Structural subset of pi's ExtensionAPI; no import of pi types. */
export interface HarnessApi {
  on(event: string, handler: (event: any, ctx: HarnessContext) => unknown): unknown;
  events?: {
    emit(channel: string, data?: unknown): unknown;
  };
}

export interface AdapterDeps {
  env: Record<string, string | undefined>;
  /** Reads the user OTLP config file for this environment; called at most once per register(). */
  readOTLPFile: (env: Record<string, string | undefined>) => OTLPFile;
  harnessVersion?: string;
  /** Receives local failures; the default deduplicates local-log (not manual-journal) failures. */
  localLogReport: LocalLogReporter;
  recordManualRun?: boolean;
  humanQuestionTools?: readonly string[];
  now: () => number;
  tmpdir: string;
  uid?: number;
  run: Runner;
  test?: TestExporters;
  setInterval?: (fn: () => void, ms: number) => unknown;
  clearInterval?: (h: unknown) => void;
  stderr: (s: string) => void;
  flushBudgetMs: number;
  /** Test hook: receives this instance's providers once created at session_start. */
  onProviders?: (p: Providers) => void;
}

const EVENTS = [
  "session_start",
  "before_agent_start",
  "message_start",
  "message_end",
  "tool_execution_start",
  "tool_call",
  "tool_execution_end",
  "session_shutdown",
] as const;

type EventName = (typeof EVENTS)[number];
type Hook = (s: Session, ev: unknown, ctx: HarnessContext | undefined) => unknown;

const HOOKS: Record<EventName, Hook> = {
  session_start: (s) => sessionStart(s),
  before_agent_start: (s, ev) => beforeAgentStart(s, ev),
  message_start: (s, ev) => messageStart(s, ev),
  message_end: (s, ev, ctx) => messageEnd(s, ev, ctx),
  tool_execution_start: (s, ev) => toolStart(s, ev),
  tool_call: (s, ev) => toolCall(s, ev),
  tool_execution_end: (s, ev, ctx) => toolEnd(s, ev, ctx),
  session_shutdown: (s) => shutdown(s),
};

/** Events that run before session_start completes (or after shutdown) are ignored, except these. */
function runsOutsideSession(name: EventName): boolean {
  return name === "session_start" || name === "before_agent_start";
}

/** The process's local-log reporter: at most one stderr line per process, without content. */
const PROCESS_LOCAL_LOG_REPORT = onceReporter((s) => process.stderr.write(s));

function defaults(): AdapterDeps {
  return {
    env: process.env,
    readOTLPFile: (env) => readOTLPFile(otlpFilePath(env)),
    localLogReport: (e) => {
      if (e.rule.startsWith("manual-journal: ")) process.stderr.write(localLogErrorLine(e));
      else PROCESS_LOCAL_LOG_REPORT(e);
    },
    now: Date.now,
    tmpdir: osTmpdir(),
    uid: process.getuid?.(),
    run: defaultRunner,
    stderr: (s) => {
      try {
        process.stderr.write(s);
      } catch {
        // nothing to do
      }
    },
    flushBudgetMs: 2000,
  };
}

/**
 * The binding with its usage_sink dropped unless it is a sink this adapter would itself have handed
 * out (same sink directory, generated name): the child appends to that path at shutdown, so any
 * other path would be an append into an arbitrary file (security round 1, M1).
 */
function withOwnSinkOnly(b: Binding | undefined, deps: AdapterDeps): Binding | undefined {
  if (b?.usage_sink === undefined) return b;
  const stateDir = deps.env.TEVEL_SCHEDULER_STATE_DIR || undefined;
  if (!isOwnSinkPath(b.usage_sink, stateDir, deps.tmpdir, deps.uid)) delete b.usage_sink;
  return b;
}

export default async function register(pi: HarnessApi, partial?: Partial<AdapterDeps>): Promise<void> {
  const deps: AdapterDeps = { ...defaults(), ...(partial ?? {}) };
  const resolved = resolveEndpoints(deps);
  if (resolved === undefined) return;
  const { es, otlp, sink } = resolved;
  const namespace = A.resolveNamespace(deps.env, otlp.namespace);

  // Snapshot NOW: the runner overwrites the variable for the next child (header).
  const binding = withOwnSinkOnly(readBinding(deps.env), deps);
  const mode = resolveMode(deps.env, binding);
  const ra = A.canonicalAttributes(namespace, parseResourceAttributes(deps.env.OTEL_RESOURCE_ATTRIBUTES));
  const s = createSession(deps, es, otlp, sink, binding, mode, ra, namespace);

  for (const name of EVENTS) {
    const hook = HOOKS[name];
    pi.on(name, async (ev: unknown, ctx: HarnessContext) => {
      try {
        if (!runsOutsideSession(name) && (!s.started || s.stopped)) return undefined;
        await hook(s, ev, ctx);
      } catch {
        // telemetry must never break the session
      }
      return undefined;
    });
  }
}
