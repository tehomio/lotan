// session_start for the harness telemetry adapter: resolves the shachar version, creates this
// instance's OTel providers and instruments (never global), starts the stuck-tool watchdog and
// the subagent bridge, then the mode's position source:
//   scheduler -> tail TEVEL_SCHEDULER_JOURNAL
//   manual    -> create the per-session position file and the manual workflow/step traces
//   subagent  -> start this agent's invoke_agent span under the binding's traceparent
// Idempotent: a second session_start does nothing.
import type { Attributes } from "@opentelemetry/api";
import { randomBytes } from "node:crypto";
import * as A from "./attrs.ts";
import { parseTraceparent } from "./contract.ts";
import { stuckSeconds } from "./env.ts";
import type { Binding } from "./env.ts";
import { resolveEpics, shacharVersion } from "./lookups.ts";
import { ManualJournal } from "./manual-journal.ts";
import { ManualTraces } from "./manual.ts";
import { createInstruments, createProviders, remoteParentContext } from "./otel.ts";
import type { Instruments, Providers } from "./otel.ts";
import { agentName, short, str } from "./session.ts";
import type { CallData, Session } from "./session.ts";
import { createPositionFile, JournalTail, PositionFileReader } from "./sources.ts";
import { SubagentBridge } from "./subagents.ts";
import { onLongRunning } from "./tool-hooks.ts";
import { sinkDir } from "./usage-io.ts";
import { Watchdog } from "./watchdog.ts";

async function resolveShacharVersion(s: Session): Promise<string | undefined> {
  const fromResource = short(s.ra[A.SHACHAR_VERSION]) ?? s.binding?.shachar_version;
  if (fromResource !== undefined) return fromResource;
  return s.mode.kind === "manual" ? shacharVersion(s.env, s.deps.run) : undefined;
}

// Bead and run ids are trace-resource only: they would explode metric cardinality.
function resources(s: Session): { traceResource: Attributes; metricResource: Attributes } {
  const traceResource: Attributes = {
    ...s.ra,
    [A.SERVICE_NAME_KEY]: A.SERVICE_NAME,
    [A.COMPONENT]: A.COMPONENT_AGENT,
    [A.HARNESS_NAME_KEY]: A.HARNESS_NAME,
  };
  if (s.harnessVersion !== undefined) traceResource[A.HARNESS_VERSION] = s.harnessVersion;
  if (s.shacharVer !== undefined) traceResource[A.SHACHAR_VERSION] = s.shacharVer;
  const metricResource: Attributes = { ...traceResource };
  delete metricResource[A.BEAD_ID];
  delete metricResource[A.RUN_ID];
  return { traceResource, metricResource };
}

function startWatchdog(s: Session, ins: Instruments): void {
  const wd = new Watchdog<CallData>({
    thresholdSeconds: stuckSeconds(s.env),
    now: s.now,
    onLongRunning: (call, elapsed) => onLongRunning(s, call, elapsed),
    setInterval: s.deps.setInterval,
    clearInterval: s.deps.clearInterval,
  });
  s.watchdog = wd;
  ins.inFlight.addCallback((obs) => {
    try {
      for (const g of wd.longestByAgentTool()) {
        obs.observe(g.elapsedSeconds, {
          [A.GENAI_AGENT]: g.agent,
          [A.GENAI_TOOL_NAME]: g.tool,
          ...g.call.data.snap.metricAttrs,
        });
      }
    } catch {
      // never fail a collection
    }
  });
  wd.start();
}

function startBridge(s: Session, p: Providers, ins: Instruments): void {
  s.bridge = new SubagentBridge({
    tracer: p.tracer,
    instruments: ins,
    rollup: s.rollup,
    stateDir: str(s.env.TEVEL_SCHEDULER_STATE_DIR),
    tmpdir: s.deps.tmpdir,
    uid: s.deps.uid,
    now: s.now,
    randomHex: (n) => randomBytes(n).toString("hex"),
    namespace: s.namespace,
  });
}

function startManual(s: Session, p: Providers, ins: Instruments): void {
  try {
    const path = createPositionFile(s.deps.tmpdir, s.deps.uid);
    s.positionPath = path;
    // The ONLY environment write the adapter makes (tool subprocesses inherit it); its matching
    // delete is at shutdown (shutdown.ts removeOwnPositionFile), only while it still names this file.
    s.env.TEVEL_TELEMETRY_POSITION_FILE = path;
    s.reader = new PositionFileReader(path);
    s.manual = new ManualTraces({
      tracer: p.tracer,
      instruments: ins,
      identity: {
        harnessName: A.HARNESS_NAME,
        harnessVersion: s.harnessVersion,
        shacharVersion: s.shacharVer,
        resolveEpics: (b) => resolveEpics(b, s.env, s.deps.run),
      },
    });
    if (s.deps.recordManualRun !== false) {
      const dir = sinkDir(undefined, s.deps.tmpdir, s.deps.uid);
      if (dir !== null) {
        s.manualJournal = new ManualJournal({
          now: s.now,
          randomHex: (n) => randomBytes(n).toString("hex"),
          sinkDir: dir,
          run: s.deps.run,
          env: s.env,
          localLogReport: s.deps.localLogReport,
          shacharVersion: s.shacharVer,
          harnessName: A.HARNESS_NAME,
          harnessVersion: s.harnessVersion,
          humanQuestionTools: s.deps.humanQuestionTools,
          persona: () => agentName(s),
          rollup: s.rollup,
        });
      }
    }
  } catch {
    // Manual telemetry is best effort; metrics continue.
  }
}

function startInvokeSpan(s: Session, p: Providers, b: Binding): void {
  const tp = parseTraceparent(b.traceparent);
  if (tp === null) return;
  s.invokeSpan = p.tracer.startSpan(
    `invoke_agent ${agentName(s)}`,
    { startTime: s.sessionStart },
    remoteParentContext(tp.traceId, tp.spanId),
  );
}

function startPositionSource(s: Session, p: Providers, ins: Instruments): void {
  if (s.mode.kind === "scheduler") {
    const j = str(s.env.TEVEL_SCHEDULER_JOURNAL);
    if (j !== undefined) s.journal = new JournalTail(j);
  } else if (s.mode.kind === "manual") {
    startManual(s, p, ins);
  } else {
    startInvokeSpan(s, p, s.mode.binding);
  }
}

export async function sessionStart(s: Session): Promise<void> {
  if (s.started) return;
  s.started = true;
  s.sessionStart = s.now();
  s.shacharVer = await resolveShacharVersion(s);
  const p = createProviders({
    ...resources(s),
    signals: s.endpoints.signals,
    ...s.sink,
    resourceAttributesAdd: s.otlp.resourceAttributesAdd,
    resourceAttributes: s.otlp.resourceAttributes,
    test: s.deps.test,
    namespace: s.namespace,
  });
  s.providers = p;
  const ins = createInstruments(p.meter);
  s.instruments = ins;
  startWatchdog(s, ins);
  startBridge(s, p, ins);
  startPositionSource(s, p, ins);
  s.deps.onProviders?.(p);
}
