import { sdkDisabled, type EndpointState, type Env } from "./env.ts";
import { planExport } from "./exportplan.ts";
import { LocalLog, localLogDir, type LocalLogReporter } from "./locallog.ts";
import { problemLine, resolveOTLP, type OTLPFile, type OTLPSettings } from "./otlpfile.ts";
import type { Sink } from "./session.ts";

type ExportDeps = {
  env: Env;
  readOTLPFile(env: Env): OTLPFile;
  localLogReport: LocalLogReporter;
  stderr(text: string): void;
  now(): number;
  uid?: number;
};

const ALL_SIGNALS: EndpointState = { enabled: true, signals: { traces: true, metrics: true, logs: true } };

/**
 * The effective OTLP configuration and where the signals go, or undefined when the adapter must
 * stay off. Reads the user config file once, writes its refusal line, then applies Go Install's
 * order: SDK disabled, the disabled marker (local log), then the export plan. Every message names
 * a variable, a key or a path, never a value.
 */
export function resolveEndpoints(deps: ExportDeps): { es: EndpointState; otlp: OTLPSettings; sink: Sink } | undefined {
  if (sdkDisabled(deps.env)) return undefined;
  const file = deps.readOTLPFile(deps.env);
  const otlp = resolveOTLP(deps.env, file);
  if (otlp.problem !== undefined) deps.stderr(problemLine(otlp.problem));
  if (otlp.disabled) {
    if (otlp.localLogMaxBytes <= 0) return undefined;
    const dir = localLogDir(deps.env);
    if (dir === "") return undefined;
    const localLog = new LocalLog(dir, otlp.localLogMaxBytes, { uid: deps.uid, report: deps.localLogReport, now: deps.now });
    return { es: ALL_SIGNALS, otlp, sink: { localLog } };
  }
  const { plan, problem } = planExport(otlp, deps.env, file.path);
  if (problem !== undefined) {
    deps.stderr(`tevel-telemetry: ${problem}; telemetry disabled\n`);
    return undefined;
  }
  if (plan === undefined) return undefined;
  const signals = { traces: plan.traces.on, metrics: plan.metrics.on, logs: plan.logs.on };
  return { es: { enabled: true, signals }, otlp, sink: { plan } };
}
