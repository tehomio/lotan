package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

var (
	localLogTestTraceID = []byte{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}
	localLogTestSpanID  = []byte{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7}
	localLogTestParent  = []byte{0x53, 0x99, 0x5c, 0x3f, 0x42, 0xcd, 0x8a, 0xd8}
)

// localLogDecode parses one OTLP JSON line, failing on a line that is not a single JSON object.
func localLogDecode(t *testing.T, line []byte) map[string]any {
	t.Helper()
	if bytes.ContainsAny(line, "\r\n") {
		t.Fatalf("line %q spans more than one line", line)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("line %q is not a JSON object: %v", line, err)
	}
	return v
}

// localLogPath walks v along keys (string keys index objects, int keys arrays).
func localLogPath(t *testing.T, v any, keys ...any) any {
	t.Helper()
	for _, k := range keys {
		switch k := k.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("at %q: %T is not an object", k, v)
			}
			if v, ok = m[k]; !ok {
				t.Fatalf("missing field %q in %v", k, m)
			}
		case int:
			a, ok := v.([]any)
			if !ok || k >= len(a) {
				t.Fatalf("at [%d]: %v is not an array that long", k, v)
			}
			v = a[k]
		}
	}
	return v
}

func localLogEncode(t *testing.T, msg proto.Message) (map[string]any, string) {
	t.Helper()
	line, err := LocalLogOTLPJSON(msg)
	if err != nil {
		t.Fatalf("LocalLogOTLPJSON: %v", err)
	}
	return localLogDecode(t, line), string(line)
}

func TestLocalLogOTLPJSONEncodesTraces(t *testing.T) {
	req := &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: "s"},
			Spans: []*tracepb.Span{{
				TraceId:           localLogTestTraceID,
				SpanId:            localLogTestSpanID,
				ParentSpanId:      localLogTestParent,
				Name:              "tick <&>",
				Kind:              tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: 1700000000000000001,
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
				Links:             []*tracepb.Span_Link{{TraceId: localLogTestTraceID, SpanId: localLogTestParent}},
			}},
		}},
	}}}
	v, raw := localLogEncode(t, req)
	if len(v) != 1 || v["resourceSpans"] == nil {
		t.Fatalf("top level = %v, want only resourceSpans", v)
	}
	span := localLogPath(t, v, "resourceSpans", 0, "scopeSpans", 0, "spans", 0)
	want := map[string]any{
		"traceId":           "4bf92f3577b34da6a3ce929d0e0e4736",
		"spanId":            "00f067aa0ba902b7",
		"parentSpanId":      "53995c3f42cd8ad8",
		"name":              "tick <&>",
		"kind":              json.Number("2"),
		"startTimeUnixNano": "1700000000000000001",
	}
	for k, w := range want {
		if got := localLogPath(t, span, k); got != w {
			t.Errorf("span.%s = %#v, want %#v", k, got, w)
		}
	}
	if got := localLogPath(t, span, "status", "code"); got != json.Number("2") {
		t.Errorf("status.code = %#v, want the integer 2", got)
	}
	if got := localLogPath(t, span, "links", 0, "traceId"); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("links[0].traceId = %#v, want hex", got)
	}
	if strings.Contains(raw, "_") {
		t.Errorf("line %s has a snake_case field, want lowerCamelCase", raw)
	}
}

func TestLocalLogOTLPJSONEncodesMetrics(t *testing.T) {
	req := &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		ScopeMetrics: []*metricspb.ScopeMetrics{{
			Metrics: []*metricspb.Metric{{
				Name: "lotan.ticks",
				Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
					AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
					IsMonotonic:            true,
					DataPoints: []*metricspb.NumberDataPoint{{
						Value:     &metricspb.NumberDataPoint_AsInt{AsInt: 3},
						Exemplars: []*metricspb.Exemplar{{TraceId: localLogTestTraceID, SpanId: localLogTestSpanID}},
					}},
				}},
			}},
		}},
	}}}
	v, _ := localLogEncode(t, req)
	if len(v) != 1 || v["resourceMetrics"] == nil {
		t.Fatalf("top level = %v, want only resourceMetrics", v)
	}
	sum := localLogPath(t, v, "resourceMetrics", 0, "scopeMetrics", 0, "metrics", 0, "sum")
	if got := localLogPath(t, sum, "aggregationTemporality"); got != json.Number("2") {
		t.Errorf("aggregationTemporality = %#v, want the integer 2", got)
	}
	ex := localLogPath(t, sum, "dataPoints", 0, "exemplars", 0)
	if got := localLogPath(t, ex, "traceId"); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("exemplar traceId = %#v, want hex", got)
	}
	if got := localLogPath(t, ex, "spanId"); got != "00f067aa0ba902b7" {
		t.Errorf("exemplar spanId = %#v, want hex", got)
	}
}

func TestLocalLogOTLPJSONEncodesLogs(t *testing.T) {
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		ScopeLogs: []*logspb.ScopeLogs{{
			LogRecords: []*logspb.LogRecord{{
				SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_WARN,
				Body:           &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: []byte{1, 2}}},
				TraceId:        localLogTestTraceID,
				SpanId:         localLogTestSpanID,
			}},
		}},
	}}}
	v, _ := localLogEncode(t, req)
	if len(v) != 1 || v["resourceLogs"] == nil {
		t.Fatalf("top level = %v, want only resourceLogs", v)
	}
	rec := localLogPath(t, v, "resourceLogs", 0, "scopeLogs", 0, "logRecords", 0)
	if got := localLogPath(t, rec, "severityNumber"); got != json.Number("13") {
		t.Errorf("severityNumber = %#v, want the integer 13", got)
	}
	if got := localLogPath(t, rec, "traceId"); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("traceId = %#v, want hex", got)
	}
	if got := localLogPath(t, rec, "body", "bytesValue"); got != "AQI=" {
		t.Errorf("body.bytesValue = %#v, want base64 (only ids are hex)", got)
	}
}

func TestLocalLogOTLPJSONEmptyRequestYieldsNoLine(t *testing.T) {
	line, err := LocalLogOTLPJSON(&coltracepb.ExportTraceServiceRequest{})
	if err != nil || line != nil {
		t.Fatalf("LocalLogOTLPJSON(empty) = %q, %v; want nil, nil", line, err)
	}
}

// localLogNoNetwork points every OTLP environment variable at a server that counts requests, asks
// for gzip, JSON and a credential header, and returns the counter: the local-log exporters must
// ignore all of it.
func localLogNoNetwork(t *testing.T) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20s3cr3t")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "gzip")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
	return &hits
}

// localLogOnlyLine returns the single line of dir/name.
func localLogOnlyLine(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	if bytes.Count(b, []byte("\n")) != 1 || !bytes.HasSuffix(b, []byte("\n")) {
		t.Fatalf("%s = %q, want exactly one newline-terminated line", name, b)
	}
	if bytes.Contains(b, []byte("s3cr3t")) {
		t.Fatalf("%s carries a header value", name)
	}
	return bytes.TrimSuffix(b, []byte("\n"))
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log format (R13)
func TestLocalLogSpanExporterWritesOneRequestPerLine(t *testing.T) {
	buf := localLogStderr(t)
	hits := localLogNoNetwork(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx := context.Background()
	exp, err := NewLocalLogSpanExporter(ctx, NewLocalLog(dir, LocalLogDefaultMaxBytes), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))
	var ids []trace.SpanContext
	for _, name := range []string{"a", "b", "c"} {
		_, span := tp.Tracer("t").Start(ctx, name)
		ids = append(ids, span.SpanContext())
		span.End()
	}
	if err := tp.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	v := localLogDecode(t, localLogOnlyLine(t, dir, "traces.jsonl"))
	spans, _ := localLogPath(t, v, "resourceSpans", 0, "scopeSpans", 0, "spans").([]any)
	if len(spans) != 3 {
		t.Fatalf("one line holds %d spans, want the batch of 3", len(spans))
	}
	if got := localLogPath(t, spans[0], "traceId"); got != ids[0].TraceID().String() {
		t.Errorf("traceId = %v, want %s", got, ids[0].TraceID())
	}
	if got := localLogPath(t, spans[0], "spanId"); got != ids[0].SpanID().String() {
		t.Errorf("spanId = %v, want %s", got, ids[0].SpanID())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the OTLP server received %d requests, want none", n)
	}
	if buf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", buf)
	}
}

func TestLocalLogMetricExporterWritesOneRequestPerLine(t *testing.T) {
	localLogStderr(t)
	hits := localLogNoNetwork(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx := context.Background()
	exp, err := NewLocalLogMetricExporter(ctx, NewLocalLog(dir, LocalLogDefaultMaxBytes), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Hour))))
	c, err := mp.Meter("m").Int64Counter("lotan.test.count")
	if err != nil {
		t.Fatal(err)
	}
	c.Add(ctx, 5)
	if err := mp.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	v := localLogDecode(t, localLogOnlyLine(t, dir, "metrics.jsonl"))
	m := localLogPath(t, v, "resourceMetrics", 0, "scopeMetrics", 0, "metrics", 0)
	if got := localLogPath(t, m, "name"); got != "lotan.test.count" {
		t.Fatalf("metric name = %v", got)
	}
	if got := localLogPath(t, m, "sum", "dataPoints", 0, "asInt"); got != "5" {
		t.Fatalf("asInt = %#v, want \"5\"", got)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the OTLP server received %d requests, want none", n)
	}
	_ = mp.Shutdown(ctx)
}

func TestLocalLogLogExporterWritesOneRequestPerLine(t *testing.T) {
	localLogStderr(t)
	hits := localLogNoNetwork(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx := context.Background()
	exp, err := NewLocalLogLogExporter(ctx, NewLocalLog(dir, LocalLogDefaultMaxBytes), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)))
	for _, body := range []string{"one", "two"} {
		var r log.Record
		r.SetSeverity(log.SeverityWarn)
		r.SetBody(attribute.StringValue(body))
		lp.Logger("l").Emit(ctx, r)
	}
	if err := lp.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	v := localLogDecode(t, localLogOnlyLine(t, dir, "logs.jsonl"))
	recs, _ := localLogPath(t, v, "resourceLogs", 0, "scopeLogs", 0, "logRecords").([]any)
	if len(recs) != 2 {
		t.Fatalf("one line holds %d records, want the batch of 2", len(recs))
	}
	if got := localLogPath(t, recs[0], "severityNumber"); got != json.Number("13") {
		t.Fatalf("severityNumber = %#v, want the integer 13", got)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the OTLP server received %d requests, want none", n)
	}
	_ = lp.Shutdown(ctx)
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log failures are contained (R13)
func TestLocalLogExporterFailureIsReportedOnceAndNeverFailsTheExport(t *testing.T) {
	buf := localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	exp, err := NewLocalLogSpanExporter(ctx, NewLocalLog(dir, LocalLogDefaultMaxBytes), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	for range 3 {
		_, span := tp.Tracer("t").Start(ctx, "s3cr3t-span")
		span.End()
	}
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v, want a local-log failure never to fail the export", err)
	}
	s := buf.String()
	if strings.Count(s, "\n") != 1 || !strings.Contains(s, dir) || !strings.Contains(s, LocalLogRuleMode) || strings.Contains(s, "s3cr3t") {
		t.Fatalf("stderr = %q, want one line naming the directory and rule, without content", s)
	}
	if names := localLogNames(t, dir); len(names) != 0 {
		t.Fatalf("a refused directory gained %v", names)
	}
}

func TestLocalLogExporterWithCapZeroWritesNothing(t *testing.T) {
	buf := localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx := context.Background()
	exp, err := NewLocalLogSpanExporter(ctx, NewLocalLog(dir, 0), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	_, span := tp.Tracer("t").Start(ctx, "s")
	span.End()
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("cap 0 created %s", dir)
	}
	if buf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", buf)
	}
}
