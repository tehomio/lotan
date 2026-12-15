// In-memory exporters for adapter tests.
import { InMemorySpanExporter, type ReadableSpan } from "@opentelemetry/sdk-trace-base";
import {
  AggregationTemporality,
  DataPointType,
  InMemoryMetricExporter,
  type ResourceMetrics,
} from "@opentelemetry/sdk-metrics";
import { InMemoryLogRecordExporter, type ReadableLogRecord } from "@opentelemetry/sdk-logs";
import type { Attributes } from "@opentelemetry/api";
import type { Providers, TestExporters } from "../src/otel.ts";

export interface MemoryExporters {
  exporters: TestExporters;
  spans(): ReadableSpan[];
  logs(): ReadableLogRecord[];
  collectMetrics(providers: Providers): Promise<ResourceMetrics[]>;
}

export function createMemoryExporters(): MemoryExporters {
  const spanExporter = new InMemorySpanExporter();
  const metricExporter = new InMemoryMetricExporter(AggregationTemporality.CUMULATIVE);
  const logExporter = new InMemoryLogRecordExporter();
  return {
    exporters: { spanExporter, metricExporter, logExporter },
    spans: () => spanExporter.getFinishedSpans(),
    logs: () => logExporter.getFinishedLogRecords(),
    async collectMetrics(providers: Providers): Promise<ResourceMetrics[]> {
      metricExporter.reset();
      await providers.collect?.();
      return metricExporter.getMetrics();
    },
  };
}

export function points(
  rms: ResourceMetrics[],
  name: string,
): { attributes: Attributes; value: number }[] {
  const out: { attributes: Attributes; value: number }[] = [];
  for (const rm of rms) {
    for (const sm of rm.scopeMetrics) {
      for (const m of sm.metrics) {
        if (m.descriptor.name !== name) continue;
        for (const dp of m.dataPoints) {
          const v = dp.value;
          const value =
            m.dataPointType === DataPointType.HISTOGRAM ||
            m.dataPointType === DataPointType.EXPONENTIAL_HISTOGRAM
              ? ((v as { sum?: number }).sum ?? 0)
              : (v as number);
          out.push({ attributes: dp.attributes, value });
        }
      }
    }
  }
  return out;
}
