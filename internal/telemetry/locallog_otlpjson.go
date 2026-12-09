package telemetry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// The local-log exporters are the SDK's own OTLP/HTTP exporters, so the SDK's transform from
// spans, metric data and log records to OTLP is the one an exporting process uses. Each sends
// through an http.Client whose RoundTripper never opens a socket: it decodes the http/protobuf
// export request, re-encodes it in the OTLP JSON encoding and appends it to the LocalLog as one
// line. (The WithHTTPClient gotcha, which loses the environment's TLS and proxy settings, does
// not apply: nothing leaves the process.)

// localLogEndpointHost is the host of the URL the local-log exporters post to. The RoundTripper
// answers every request itself; the reserved .invalid domain only makes sure that a request that
// somehow reached a real transport could never resolve.
const localLogEndpointHost = "shachar-local-log.invalid"

// localLogContentType is the only request encoding the RoundTripper accepts.
const localLogContentType = "application/x-protobuf"

// localLogOTLPIDKeys are the OTLP JSON fields that carry trace and span ids, which the OTLP JSON
// encoding writes as lowercase hex where protobuf JSON writes base64.
var localLogOTLPIDKeys = map[string]bool{"traceId": true, "spanId": true, "parentSpanId": true}

// NewLocalLogSpanExporter returns a trace exporter that appends every export request to l's
// traces.jsonl instead of sending it. timeout bounds each export, as it does for the network
// exporter of the process's mode. Retry and compression are off and no header is set, whatever
// the OTEL_EXPORTER_OTLP_* environment holds.
func NewLocalLogSpanExporter(ctx context.Context, l *LocalLog, timeout time.Duration) (sdktrace.SpanExporter, error) {
	return otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(localLogURL(LocalLogTraces)),
		otlptracehttp.WithHTTPClient(localLogHTTPClient(l, LocalLogTraces, timeout)),
		otlptracehttp.WithTimeout(timeout),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
		otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithHeaders(map[string]string{}),
	)
}

// NewLocalLogMetricExporter returns a metric exporter that appends every export request to l's
// metrics.jsonl instead of sending it, on the terms of NewLocalLogSpanExporter. Temporality and
// aggregation stay the SDK's defaults, as for the network exporter.
func NewLocalLogMetricExporter(ctx context.Context, l *LocalLog, timeout time.Duration) (sdkmetric.Exporter, error) {
	return otlpmetrichttp.New(ctx,
		otlpmetrichttp.WithEndpointURL(localLogURL(LocalLogMetrics)),
		otlpmetrichttp.WithHTTPClient(localLogHTTPClient(l, LocalLogMetrics, timeout)),
		otlpmetrichttp.WithTimeout(timeout),
		otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig{Enabled: false}),
		otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression),
		otlpmetrichttp.WithHeaders(map[string]string{}),
	)
}

// NewLocalLogLogExporter returns a log exporter that appends every export request to l's
// logs.jsonl instead of sending it, on the terms of NewLocalLogSpanExporter.
func NewLocalLogLogExporter(ctx context.Context, l *LocalLog, timeout time.Duration) (sdklog.Exporter, error) {
	return otlploghttp.New(ctx,
		otlploghttp.WithEndpointURL(localLogURL(LocalLogLogs)),
		otlploghttp.WithHTTPClient(localLogHTTPClient(l, LocalLogLogs, timeout)),
		otlploghttp.WithTimeout(timeout),
		otlploghttp.WithRetry(otlploghttp.RetryConfig{Enabled: false}),
		otlploghttp.WithCompression(otlploghttp.NoCompression),
		otlploghttp.WithHeaders(map[string]string{}),
	)
}

// localLogURL is the URL a local-log exporter posts signal's requests to.
func localLogURL(signal string) string {
	return "http://" + localLogEndpointHost + "/v1/" + signal
}

// localLogHTTPClient returns a client that hands every request to a localLogTransport for signal.
// It follows no redirect (its transport never answers with one).
func localLogHTTPClient(l *LocalLog, signal string, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     localLogTransport{log: l, signal: signal},
		Timeout:       timeout,
		CheckRedirect: refuseOTLPRedirect,
	}
}

// localLogTransport is the in-process http.RoundTripper under the local-log exporters.
type localLogTransport struct {
	log    *LocalLog
	signal string
}

// RoundTrip appends the request's export request to the local log and always answers 200 with an
// empty body: a local-log failure is reported once by the LocalLog itself, never through the
// exporter's error path, and never fails the export.
func (t localLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		// Closing a read-only handle is best-effort; it cannot change the completed operation.
		defer func() { _ = req.Body.Close() }()
	}
	if err := t.write(req); err != nil {
		reportLocalLog(req.Context(), err)
	}
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

// write decodes req's body as signal's export request and appends its OTLP JSON. Errors from
// Append are returned as they are (Append has already reported them); decode errors are
// returned for RoundTrip to report.
func (t localLogTransport) write(req *http.Request) error {
	fail := func() error { return &LocalLogError{Path: t.log.Dir(), Rule: LocalLogRuleEncode} }
	if t.log == nil || t.log.maxBytes <= 0 {
		return nil
	}
	if req.Body == nil || req.Header.Get("Content-Type") != localLogContentType || req.Header.Get("Content-Encoding") != "" {
		return fail()
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return fail()
	}
	msg := localLogRequest(t.signal)
	if msg == nil || proto.Unmarshal(body, msg) != nil {
		return fail()
	}
	line, err := LocalLogOTLPJSON(msg)
	if err != nil {
		return fail()
	}
	if line == nil {
		return nil
	}
	_ = t.log.Append(req.Context(), t.signal, line)
	return nil
}

// localLogRequest returns an empty export request message for signal.
func localLogRequest(signal string) proto.Message {
	switch signal {
	case LocalLogTraces:
		return &coltracepb.ExportTraceServiceRequest{}
	case LocalLogMetrics:
		return &colmetricspb.ExportMetricsServiceRequest{}
	case LocalLogLogs:
		return &collogspb.ExportLogsServiceRequest{}
	}
	return nil
}

// LocalLogOTLPJSON encodes an OTLP export request (ExportTraceServiceRequest,
// ExportMetricsServiceRequest or ExportLogsServiceRequest) in the OTLP JSON encoding, on one line
// without a trailing newline: the protobuf JSON mapping with lowerCamelCase field names, enums as
// integers and 64-bit integers as decimal strings, except that traceId, spanId and parentSpanId
// are lowercase hex rather than base64. The top-level field is resourceSpans, resourceMetrics or
// resourceLogs. An empty request yields nil.
func LocalLogOTLPJSON(msg proto.Message) ([]byte, error) {
	raw, err := protojson.MarshalOptions{UseEnumNumbers: true}.Marshal(msg)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if len(v) == 0 {
		return nil, nil
	}
	localLogHexIDs(v)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// localLogHexIDs rewrites, in place, every id field of v from base64 to lowercase hex.
func localLogHexIDs(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok && localLogOTLPIDKeys[k] {
				if b, err := base64.StdEncoding.DecodeString(s); err == nil {
					x[k] = hex.EncodeToString(b)
				}
				continue
			}
			localLogHexIDs(val)
		}
	case []any:
		for _, e := range x {
			localLogHexIDs(e)
		}
	}
}
