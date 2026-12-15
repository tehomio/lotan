// The per-signal export selection (contract export-selection): the adapter's mirror of Go
// PlanExport (internal/telemetry/otlpselect.go), so the extension and the Go processes
// select exporters identically from the resolved settings (otlpfile.ts resolveOTLP).
//
// A signal exports when the general endpoint or its own endpoint resolves non-empty and it is not
// listed in SHACHAR_TELEMETRY_SIGNALS_OFF (even when the environment names an endpoint for it).
// With the disabled marker or OTEL_SDK_DISABLED=true nothing exports. When no signal exports the
// plan is empty and no check runs (today's silent no-op). Otherwise, in order:
//   - the protocol must be unset, http/protobuf or grpc; another environment value is named, a
//     file-sourced one is reported by the file's path only;
//   - when the headers come from the file, every endpoint key the file sets must pass today's
//     cleartext rule under both protocols (the reader already refuses such a file);
//   - every set endpoint key, in general, traces, metrics, logs order, must be an http(s) URL with
//     a host and no surrounding whitespace (today's adapter rule);
//   - under grpc every set endpoint key must also be http:// or https:// host[:port] with an empty
//     or "/" path and no user info, query or fragment; https means TLS and http plaintext.
// Every problem names the key and the rule, never an endpoint or header value.
//
// Under http/protobuf a signal's own endpoint is used verbatim and the general one gets
// /v1/<signal> appended; an explicit url is passed only for a file-sourced endpoint (the SDK reads
// the environment itself, exactly as before the file existed). Under grpc the url is always
// explicit. File headers go to every exporting signal whose own OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS
// variable is unset; environment headers are left to the exporters, which read them themselves.
import type { Env } from "./env.ts";
import {
  OTLP_ENDPOINT,
  OTLP_HEADERS,
  OTLP_LOGS_ENDPOINT,
  OTLP_METRICS_ENDPOINT,
  OTLP_PROTOCOL,
  OTLP_TRACES_ENDPOINT,
  RULE_CLEARTEXT_ENDPOINT,
  RULE_HEADERS,
  otlpEndpointProtected,
  otlpSignalURL,
  parseHeaders,
} from "./otlpfile.ts";
import type { OTLPKey, OTLPSettings, OTLPValue, Signal } from "./otlpfile.ts";

export const PROTOCOL_HTTP_PROTOBUF = "http/protobuf";
export const PROTOCOL_GRPC = "grpc";
export type Protocol = typeof PROTOCOL_HTTP_PROTOBUF | typeof PROTOCOL_GRPC;

/** One signal's part of an ExportPlan. */
export interface SignalExport {
  on: boolean;
  /** The url option to give the exporter; absent leaves the exporter to its environment. */
  url?: string;
  /** Decoded user-file headers to give the exporter (HTTP headers or gRPC metadata). */
  headers?: Record<string, string>;
}

export interface ExportPlan {
  protocol: Protocol;
  traces: SignalExport;
  metrics: SignalExport;
  logs: SignalExport;
}

/** A plan when some signal exports, a problem (one stderr line's reason) when it is refused. */
export interface PlanResult {
  plan?: ExportPlan;
  problem?: string;
}

interface PlanSignal {
  name: Signal;
  key: OTLPKey;
  endpoint: OTLPValue;
}

function isSet(v: string): boolean {
  return v !== "";
}

/** Today's adapter endpoint rule: no surrounding whitespace, an http(s) URL with a host. */
function validEndpoint(value: string): boolean {
  if (value !== value.trim()) return false;
  let u: URL;
  try {
    u = new URL(value);
  } catch {
    return false;
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") return false;
  return u.hostname !== "";
}

const GRPC_ENDPOINT = /^(https?):\/\/([^/?#]*)\/?$/i;

/**
 * The endpoint with its scheme lowercased when it is http:// or https:// host[:port] with an
 * empty or "/" path and no user info, query or fragment (Go grpcEndpointShape), else undefined.
 * The lowercased scheme is what the gRPC exporter derives plaintext (http://) or TLS (https://) from.
 */
export function grpcEndpoint(endpoint: string): string | undefined {
  const m = GRPC_ENDPOINT.exec(endpoint);
  if (m === null) return undefined;
  const authority = m[2]!;
  if (authority === "" || authority.includes("@")) return undefined;
  let u: URL;
  try {
    u = new URL(endpoint);
  } catch {
    return undefined;
  }
  if (u.hostname === "") return undefined;
  return `${m[1]!.toLowerCase()}${endpoint.slice(m[1]!.length)}`;
}

function planProtocol(proto: OTLPValue, path: string): Protocol | { problem: string } {
  const v = proto.value.trim();
  if (v === "" || v === PROTOCOL_HTTP_PROTOBUF) return PROTOCOL_HTTP_PROTOBUF;
  if (v === PROTOCOL_GRPC) return PROTOCOL_GRPC;
  const only = `(only ${PROTOCOL_HTTP_PROTOBUF} or ${PROTOCOL_GRPC})`;
  if (proto.source === "file") return { problem: `${OTLP_PROTOCOL} from ${path} is not supported ${only}` };
  return { problem: `${OTLP_PROTOCOL}=${v} is not supported ${only}` };
}

/** The decoded file headers after the cleartext check (none when not file-sourced), or a problem. */
function planFileHeaders(
  h: OTLPValue,
  endpoints: [OTLPKey, OTLPValue][],
  path: string,
): { headers?: Record<string, string> } | { problem: string } {
  if (h.source !== "file" || h.value === "") return {};
  for (const [key, v] of endpoints) {
    if (v.source === "file" && v.value !== "" && !otlpEndpointProtected(v.value)) {
      return { problem: `${key} from ${path}: ${RULE_CLEARTEXT_ENDPOINT}` };
    }
  }
  const parsed = parseHeaders(h.value);
  if (parsed === undefined) return { problem: `${OTLP_HEADERS} from ${path}: ${RULE_HEADERS}` };
  return { headers: parsed };
}

function checkEndpoints(proto: Protocol, endpoints: [OTLPKey, OTLPValue][], path: string): string | undefined {
  for (const [key, v] of endpoints) {
    if (isSet(v.value) && !validEndpoint(v.value)) {
      const from = v.source === "file" ? ` from ${path}` : "";
      return `${key}${from} is not a valid OTLP endpoint`;
    }
  }
  if (proto !== PROTOCOL_GRPC) return undefined;
  for (const [key, v] of endpoints) {
    if (isSet(v.value) && grpcEndpoint(v.value) === undefined) {
      return `${key} is not a valid grpc endpoint (http:// or https:// host[:port] with an empty or "/" path)`;
    }
  }
  return undefined;
}

function planSignalExport(
  proto: Protocol,
  general: OTLPValue,
  sig: PlanSignal,
  headers: Record<string, string> | undefined,
  env: Env,
): SignalExport {
  const se: SignalExport = { on: true };
  if (isSet(sig.endpoint.value)) {
    if (proto === PROTOCOL_GRPC) se.url = grpcEndpoint(sig.endpoint.value);
    else if (sig.endpoint.source === "file") se.url = sig.endpoint.value;
  } else if (proto === PROTOCOL_GRPC) {
    se.url = grpcEndpoint(general.value);
  } else if (general.source === "file") {
    se.url = otlpSignalURL(general.value, sig.name);
  }
  if (se.url === undefined) delete se.url;
  const own = env[`OTEL_EXPORTER_OTLP_${sig.name.toUpperCase()}_HEADERS`] ?? "";
  if (headers !== undefined && own.trim() === "") se.headers = headers;
  return se;
}

/** The per-signal export plan for the resolved settings s; env holds the per-signal header variables. */
export function planExport(s: OTLPSettings, env: Env, path: string): PlanResult {
  if (s.disabled || s.sdkDisabled) return {};
  const sigs: PlanSignal[] = [
    { name: "traces", key: OTLP_TRACES_ENDPOINT, endpoint: s.tracesEndpoint },
    { name: "metrics", key: OTLP_METRICS_ENDPOINT, endpoint: s.metricsEndpoint },
    { name: "logs", key: OTLP_LOGS_ENDPOINT, endpoint: s.logsEndpoint },
  ];
  const general = isSet(s.endpoint.value);
  const on = sigs.map((sig) => (general || isSet(sig.endpoint.value)) && !s.signalsOff.includes(sig.name));
  if (!on.some((x) => x)) return {};
  const proto = planProtocol(s.protocol, path);
  if (typeof proto !== "string") return proto;
  const endpoints: [OTLPKey, OTLPValue][] = [[OTLP_ENDPOINT, s.endpoint], ...sigs.map((sig): [OTLPKey, OTLPValue] => [sig.key, sig.endpoint])];
  const fileHeaders = planFileHeaders(s.headers, endpoints, path);
  if ("problem" in fileHeaders) return fileHeaders;
  const headers = fileHeaders.headers;
  const bad = checkEndpoints(proto, endpoints, path);
  if (bad !== undefined) return { problem: bad };
  const off: SignalExport = { on: false };
  const [traces, metrics, logs] = sigs.map((sig, i) =>
    on[i] ? planSignalExport(proto, s.endpoint, sig, headers, env) : { ...off },
  );
  return { plan: { protocol: proto, traces: traces!, metrics: metrics!, logs: logs! } };
}
