// OpenTelemetry providers, instruments and context helpers for the harness adapter.
//
// NO GLOBALS: nothing here registers a global tracer/meter/logger provider, a context manager or a
// diag logger. Several child sessions can share one runner process (pi-subagents
// child-session.js:116-128), so providers are per extension instance and parents are passed
// explicitly as Contexts.
//
// USER OTLP CONFIG FILE (design D3): the export plan (exportplan.ts, Go PlanExport's mirror) says per
// signal whether it exports, the explicit `url` and the decoded file `headers`. Under http/protobuf
// an exporter receives a url and headers ONLY for values that came from the user config file;
// environment-sourced values are left to the SDK's own environment reading, so a process configured
// only by environment builds exactly the exporters it did before.
//
// WIRE FORMAT: under http/protobuf the exporters are the *-otlp-proto ones (OTLP/HTTP protobuf);
// under grpc the *-otlp-grpc ones, given the url always and the file headers as gRPC metadata. An
// http:// url means plaintext and https:// TLS from the same OTEL_EXPORTER_OTLP_*CERTIFICATE /
// CLIENT_* variables, read by the gRPC exporter itself. Both protocols share one timeout, retry and
// flush policy.
//
// LOCAL LOG (contract local-log): with a LocalLog the processors and reader are the exporting ones,
// all three signals on, and only the network exporters are replaced by the local-log exporters.
//
// CONFIGURED RESOURCE ATTRIBUTES (contract resource-attributes): mergeConfiguredAttributes runs on
// the final trace/log and metric resources; with neither file key the resources are unchanged.
//
// NAMESPACE (Go internal/telemetry/namespace.go): every caller spells keys and metric names the
// canonical tevel way (attrs.ts). Under "tevel" nothing is touched. Under "lotan" the resources are
// renamed (service.name "lotan", service.namespace "lotan", lotan.version, lotan.*) before the
// configured attributes merge, and every exporter (network, local log or test) is wrapped so span,
// event, link and log attribute keys and metric names and point attributes reach it renamed.
import {
  ROOT_CONTEXT,
  TraceFlags,
  trace,
  ValueType,
  type Attributes,
  type Context,
  type Meter,
  type Span,
  type Tracer,
  type Counter,
  type Histogram,
  type ObservableGauge,
} from "@opentelemetry/api";
import type { Logger } from "@opentelemetry/api-logs";
import { resourceFromAttributes } from "@opentelemetry/resources";
import {
  BatchSpanProcessor,
  BasicTracerProvider,
  SimpleSpanProcessor,
  type IdGenerator,
  type SpanExporter,
  type SpanProcessor,
} from "@opentelemetry/sdk-trace-base";
import {
  AggregationTemporality,
  InstrumentType,
  MeterProvider,
  PeriodicExportingMetricReader,
  type PushMetricExporter,
  type ResourceMetrics,
} from "@opentelemetry/sdk-metrics";
import {
  BatchLogRecordProcessor,
  LoggerProvider,
  SimpleLogRecordProcessor,
  type LogRecordExporter,
  type LogRecordProcessor,
} from "@opentelemetry/sdk-logs";
import { OTLPTraceExporter } from "@opentelemetry/exporter-trace-otlp-proto";
import { OTLPMetricExporter } from "@opentelemetry/exporter-metrics-otlp-proto";
import { OTLPLogExporter } from "@opentelemetry/exporter-logs-otlp-proto";
import { OTLPTraceExporter as OTLPTraceExporterGRPC } from "@opentelemetry/exporter-trace-otlp-grpc";
import { OTLPMetricExporter as OTLPMetricExporterGRPC } from "@opentelemetry/exporter-metrics-otlp-grpc";
import { OTLPLogExporter as OTLPLogExporterGRPC } from "@opentelemetry/exporter-logs-otlp-grpc";
import type { ExportResult } from "@opentelemetry/core";
import type { ReadableSpan } from "@opentelemetry/sdk-trace-base";
import type { ReadableLogRecord } from "@opentelemetry/sdk-logs";
import { Metadata } from "@grpc/grpc-js";
import * as A from "./attrs.ts";
import { PROTOCOL_GRPC } from "./exportplan.ts";
import type { ExportPlan, SignalExport } from "./exportplan.ts";
import { localLogLogExporter, localLogMetricExporter, localLogSpanExporter } from "./locallog.ts";
import type { LocalLog } from "./locallog.ts";

export interface Signals {
  traces: boolean;
  metrics: boolean;
  logs: boolean;
}

export interface TestExporters {
  spanExporter: SpanExporter;
  metricExporter: PushMetricExporter;
  logExporter: LogRecordExporter;
}

export interface Providers {
  tracer: Tracer;
  meter: Meter;
  logger: Logger;
  forceFlush(budgetMs: number): Promise<void>;
  shutdown(budgetMs: number): Promise<void>;
  /** Test mode: forceFlush of the metric reader. */
  collect?(): Promise<void>;
}

const NAME = "tevel-telemetry";
const EXPORT_TIMEOUT_MS = 1500;
const METRIC_INTERVAL_MS = 15000;
const TEST_METRIC_INTERVAL_MS = 3_600_000;
/** Race `p` against an unref'd timer; never rejects. */
export function withBudget(p: Promise<unknown>, ms: number): Promise<void> {
  return new Promise<void>((resolve) => {
    const timer = setTimeout(resolve, ms);
    timer.unref();
    p.then(
      () => {
        clearTimeout(timer);
        resolve();
      },
      () => {
        clearTimeout(timer);
        resolve();
      },
    );
  });
}

/**
 * Delegating exporter selecting DELTA for observable gauges (OTLP gauges carry no temporality, and
 * DELTA makes an unobserved series disappear) and CUMULATIVE for everything else. renamed hands
 * inner the metrics renamed under lotan (renameMetrics).
 */
export function wrapMetricExporter(inner: PushMetricExporter, delta = false, renamed = false): PushMetricExporter {
  return {
    export(metrics: ResourceMetrics, resultCallback: (result: ExportResult) => void): void {
      inner.export(renamed ? renameMetrics(metrics) : metrics, resultCallback);
    },
    forceFlush(): Promise<void> {
      return inner.forceFlush();
    },
    shutdown(): Promise<void> {
      return inner.shutdown();
    },
    selectAggregationTemporality(t: InstrumentType): AggregationTemporality {
      return delta || t === InstrumentType.OBSERVABLE_GAUGE
        ? AggregationTemporality.DELTA
        : AggregationTemporality.CUMULATIVE;
    },
  };
}

export interface ProviderOptions {
  traceResource: Attributes;
  metricResource: Attributes;
  signals: Signals;
  /** The export plan; absent (with no localLog) builds the environment-configured http/protobuf exporters. */
  plan?: ExportPlan;
  /** The local log replacing every network exporter (the disabled marker). */
  localLog?: LocalLog;
  /** File-only configured attributes: added where absent, then set (contract resource-attributes). */
  resourceAttributesAdd?: Record<string, string>;
  resourceAttributes?: Record<string, string>;
  test?: TestExporters;
  idGenerator?: IdGenerator;
  /** A separate, one-shot meter per command hook must not publish cumulative counters. */
  deltaMetrics?: boolean;
  /** The telemetry namespace (default tevel): see NAMESPACE in the header. */
  namespace?: A.Namespace;
}

/** One signal's exporter options: the timeout plus the plan's explicit url and file headers, if any. */
export function otlpExporterConfig(
  se: SignalExport | undefined,
): { timeoutMillis: number; url?: string; headers?: Record<string, string> } {
  const o: { timeoutMillis: number; url?: string; headers?: Record<string, string> } = { timeoutMillis: EXPORT_TIMEOUT_MS };
  if (se?.url !== undefined) o.url = se.url;
  if (se?.headers !== undefined) o.headers = se.headers;
  return o;
}

/** The gRPC exporter options: the http/protobuf ones with the headers carried as gRPC metadata. */
export function otlpGRPCExporterConfig(
  se: SignalExport | undefined,
): { timeoutMillis: number; url?: string; metadata?: Metadata } {
  const { headers, ...o } = otlpExporterConfig(se);
  if (headers === undefined) return o;
  const metadata = new Metadata();
  for (const [k, v] of Object.entries(headers)) metadata.set(k, v);
  return { ...o, metadata };
}

/**
 * The configured attributes merged onto a resource's attributes (Go mergeResourceAttributes): each
 * ADD key is added only where base has no such key, then each set key replaces any earlier value.
 * With neither map holding a key base itself is returned, unchanged.
 */
export function mergeConfiguredAttributes(
  base: Attributes,
  add: Record<string, string> = {},
  set: Record<string, string> = {},
): Attributes {
  if (Object.keys(add).length === 0 && Object.keys(set).length === 0) return base;
  const out: Attributes = { ...base };
  for (const [k, v] of Object.entries(add)) if (!Object.hasOwn(base, k)) out[k] = v;
  for (const [k, v] of Object.entries(set)) out[k] = v;
  return out;
}

const grpc = (o: ProviderOptions): boolean => o.plan?.protocol === PROTOCOL_GRPC;

function spanExporterFor(o: ProviderOptions): SpanExporter {
  if (o.localLog) return localLogSpanExporter(o.localLog);
  if (grpc(o)) return new OTLPTraceExporterGRPC(otlpGRPCExporterConfig(o.plan?.traces));
  return new OTLPTraceExporter(otlpExporterConfig(o.plan?.traces));
}

function metricExporterFor(o: ProviderOptions): PushMetricExporter {
  if (o.localLog) return localLogMetricExporter(o.localLog);
  if (grpc(o)) return new OTLPMetricExporterGRPC(otlpGRPCExporterConfig(o.plan?.metrics));
  return new OTLPMetricExporter(otlpExporterConfig(o.plan?.metrics));
}

function logExporterFor(o: ProviderOptions): LogRecordExporter {
  if (o.localLog) return localLogLogExporter(o.localLog);
  if (grpc(o)) return new OTLPLogExporterGRPC(otlpGRPCExporterConfig(o.plan?.logs));
  return new OTLPLogExporter(otlpExporterConfig(o.plan?.logs));
}

const lotan = (o: ProviderOptions): boolean => o.namespace === A.NAMESPACE_LOTAN;

/** The span exporter handing inner every span with its keys renamed under lotan. */
export function renamingSpanExporter(inner: SpanExporter): SpanExporter {
  const ns = A.NAMESPACE_LOTAN;
  const rename = (s: ReadableSpan): ReadableSpan => ({
    name: s.name,
    kind: s.kind,
    spanContext: () => s.spanContext(),
    parentSpanContext: s.parentSpanContext,
    startTime: s.startTime,
    endTime: s.endTime,
    status: s.status,
    attributes: A.renameAttributes(ns, s.attributes),
    links: s.links.map((l) => (l.attributes ? { ...l, attributes: A.renameAttributes(ns, l.attributes) } : l)),
    events: s.events.map((e) => (e.attributes ? { ...e, attributes: A.renameAttributes(ns, e.attributes) } : e)),
    duration: s.duration,
    ended: s.ended,
    resource: s.resource,
    instrumentationScope: s.instrumentationScope,
    droppedAttributesCount: s.droppedAttributesCount,
    droppedEventsCount: s.droppedEventsCount,
    droppedLinksCount: s.droppedLinksCount,
  });
  return {
    export: (spans, cb) => inner.export(spans.map(rename), cb),
    shutdown: () => inner.shutdown(),
    ...(inner.forceFlush && { forceFlush: () => inner.forceFlush!() }),
  };
}

/** The metrics with their names and point attributes renamed under lotan. */
export function renameMetrics(rm: ResourceMetrics): ResourceMetrics {
  const ns = A.NAMESPACE_LOTAN;
  return {
    ...rm,
    scopeMetrics: rm.scopeMetrics.map((sm) => ({
      ...sm,
      metrics: sm.metrics.map((m) => ({
        ...m,
        descriptor: { ...m.descriptor, name: A.renameMetric(ns, m.descriptor.name) },
        dataPoints: m.dataPoints.map((dp) => ({ ...dp, attributes: A.renameAttributes(ns, dp.attributes) })),
      })) as typeof sm.metrics,
    })),
  };
}

/** The log exporter handing inner every record with its attribute keys renamed under lotan. */
export function renamingLogExporter(inner: LogRecordExporter): LogRecordExporter {
  const ns = A.NAMESPACE_LOTAN;
  const rename = (r: ReadableLogRecord): ReadableLogRecord => ({
    hrTime: r.hrTime,
    hrTimeObserved: r.hrTimeObserved,
    spanContext: r.spanContext,
    severityText: r.severityText,
    severityNumber: r.severityNumber,
    body: r.body,
    eventName: r.eventName,
    resource: r.resource,
    instrumentationScope: r.instrumentationScope,
    attributes: A.renameAttributes(ns, r.attributes),
    droppedAttributesCount: r.droppedAttributesCount,
  });
  return {
    export: (logs, cb) => inner.export(logs.map(rename), cb),
    shutdown: () => inner.shutdown(),
    ...(inner.forceFlush && { forceFlush: () => inner.forceFlush!() }),
  };
}

/** A resource's attributes in the namespace's spelling, with its service identity under lotan. */
export function namespacedResource(ns: A.Namespace | undefined, attrs: Attributes): Attributes {
  if (ns !== A.NAMESPACE_LOTAN) return attrs;
  return {
    ...A.renameAttributes(ns, attrs),
    [A.SERVICE_NAME_KEY]: A.serviceName(ns),
    [A.SERVICE_NAMESPACE_KEY]: ns,
  };
}

// Test mode swaps every exporter for the injected in-memory one and uses simple processors.
function spanProcessorsFor(o: ProviderOptions): SpanProcessor[] {
  if (!o.signals.traces) return [];
  let exporter = o.test ? o.test.spanExporter : spanExporterFor(o);
  if (lotan(o)) exporter = renamingSpanExporter(exporter);
  return [o.test ? new SimpleSpanProcessor(exporter) : new BatchSpanProcessor(exporter)];
}

function metricReaderFor(o: ProviderOptions): PeriodicExportingMetricReader | undefined {
  if (!o.signals.metrics) return undefined;
  return new PeriodicExportingMetricReader({
    exporter: wrapMetricExporter(o.test ? o.test.metricExporter : metricExporterFor(o), o.deltaMetrics, lotan(o)),
    exportIntervalMillis: o.test ? TEST_METRIC_INTERVAL_MS : METRIC_INTERVAL_MS,
    exportTimeoutMillis: EXPORT_TIMEOUT_MS,
  });
}

function logProcessorsFor(o: ProviderOptions): LogRecordProcessor[] {
  if (!o.signals.logs) return [];
  let exporter = o.test ? o.test.logExporter : logExporterFor(o);
  if (lotan(o)) exporter = renamingLogExporter(exporter);
  return [o.test ? new SimpleLogRecordProcessor({ exporter }) : new BatchLogRecordProcessor({ exporter })];
}

export function createProviders(o: ProviderOptions): Providers {
  const add = o.resourceAttributesAdd;
  const set = o.resourceAttributes;
  const traceResource = resourceFromAttributes(mergeConfiguredAttributes(namespacedResource(o.namespace, o.traceResource), add, set));
  const metricResource = resourceFromAttributes(mergeConfiguredAttributes(namespacedResource(o.namespace, o.metricResource), add, set));
  const test = o.test;
  // forceFlushTimeoutMillis bounds the SDK's own per-processor flush timer. It defaults to 30s and the
  // timer is NOT unref'd, so a hung exporter kept the process (and every `node --test` file that
  // exercises one) alive for 30s after withBudget had already given up on it.
  const tracerProvider = new BasicTracerProvider({
    resource: traceResource,
    spanProcessors: spanProcessorsFor(o),
    ...(o.idGenerator && { idGenerator: o.idGenerator }),
    forceFlushTimeoutMillis: EXPORT_TIMEOUT_MS,
  });
  const reader = metricReaderFor(o);
  const meterProvider = new MeterProvider({
    resource: metricResource,
    readers: reader ? [reader] : [],
  });
  const loggerProvider = new LoggerProvider({ resource: traceResource, processors: logProcessorsFor(o) });

  const providers: Providers = {
    tracer: tracerProvider.getTracer(NAME),
    meter: meterProvider.getMeter(NAME),
    logger: loggerProvider.getLogger(NAME),
    async forceFlush(budgetMs: number): Promise<void> {
      await withBudget(
        Promise.allSettled([
          tracerProvider.forceFlush({ timeoutMillis: budgetMs }),
          meterProvider.forceFlush({ timeoutMillis: budgetMs }),
          loggerProvider.forceFlush({ timeoutMillis: budgetMs }),
        ]),
        budgetMs,
      );
    },
    async shutdown(budgetMs: number): Promise<void> {
      await withBudget(
        Promise.allSettled([
          tracerProvider.shutdown(),
          meterProvider.shutdown({ timeoutMillis: budgetMs }),
          loggerProvider.shutdown(),
        ]),
        budgetMs,
      );
    },
  };
  if (test && reader) {
    const r = reader;
    providers.collect = () => r.forceFlush();
  }
  return providers;
}

export interface Instruments {
  tokenUsage: Histogram;
  operationDuration: Histogram;
  toolCalls: Counter;
  toolDuration: Histogram;
  subagentCalls: Counter;
  invocations: Counter;
  inFlight: ObservableGauge;
  workflowDuration: Histogram;
  stepDuration: Histogram;
  stepRounds: Histogram;
}

export function createInstruments(meter: Meter): Instruments {
  return {
    tokenUsage: meter.createHistogram(A.M_TOKEN_USAGE, { unit: "{token}", valueType: ValueType.INT }),
    operationDuration: meter.createHistogram(A.M_OPERATION_DURATION, { unit: "s" }),
    toolCalls: meter.createCounter(A.M_TOOL_CALLS, { unit: "{call}" }),
    toolDuration: meter.createHistogram(A.M_TOOL_DURATION, { unit: "s" }),
    subagentCalls: meter.createCounter(A.M_SUBAGENT_CALLS, { unit: "{call}" }),
    invocations: meter.createCounter(A.M_INVOCATIONS, { unit: "{invocation}" }),
    inFlight: meter.createObservableGauge(A.M_TOOL_IN_FLIGHT, { unit: "s" }),
    workflowDuration: meter.createHistogram(A.M_WORKFLOW_DURATION, { unit: "s" }),
    stepDuration: meter.createHistogram(A.M_STEP_DURATION, { unit: "s" }),
    stepRounds: meter.createHistogram(A.M_STEP_ROUNDS, { unit: "{round}", valueType: ValueType.INT }),
  };
}

export function remoteParentContext(traceId: string, spanId: string): Context {
  return trace.setSpanContext(ROOT_CONTEXT, {
    traceId,
    spanId,
    traceFlags: TraceFlags.SAMPLED,
    isRemote: true,
  });
}

export function spanContextOf(span: Span): Context {
  return trace.setSpan(ROOT_CONTEXT, span);
}
