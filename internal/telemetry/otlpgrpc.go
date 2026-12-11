package telemetry

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/netutil"
)

// errOTLPGRPCEndpoint names the gRPC endpoint rule a rejected endpoint
// breaks. It never carries the endpoint, which may hold user info.
var errOTLPGRPCEndpoint = errors.New(`otlp grpc endpoint must be http:// or https:// host[:port] with an empty or "/" path and no user info, query or fragment`)

// errOTLPGRPCCA reports a custom CA bundle that did not load; the path stays
// out of the message as it does for every other OTLP error.
var errOTLPGRPCCA = errors.New("otlp grpc: a configured CA bundle could not be loaded")

// otlpGRPCTransport checks that endpoint is scheme://host[:port] with an
// empty or "/" path and returns the transport credentials its scheme selects:
// https is TLS built from the OTLP TLS environment variables for signal (the
// material otlpEnvTLS reads for http/protobuf), or the system roots (merged with custom CA bundles) when they
// configure none; http is plaintext.
//
// The credentials are always explicit. Left to themselves the gRPC exporters
// prefer env-derived TLS over the scheme's plaintext, so an http endpoint
// would dial TLS whenever OTEL_EXPORTER_OTLP_*CERTIFICATE is set.
func otlpGRPCTransport(endpoint, signal string) (credentials.TransportCredentials, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errOTLPGRPCEndpoint
	}
	switch u.Scheme {
	case "https":
		roots, err := netutil.RootCAs()
		if err != nil {
			return nil, errOTLPGRPCCA
		}
		return credentials.NewTLS(otlpTLSConfig(roots, signal)), nil
	case "http":
		return insecure.NewCredentials(), nil
	default:
		return nil, errOTLPGRPCEndpoint
	}
}

// newOTLPGRPCSpanExporter builds the OTLP/gRPC trace exporter for endpoint
// under pol: pol's timeout bounds each export and its retry flag keeps or
// disables the exporter's default retry. headers, when non-nil, are sent as
// gRPC metadata in place of OTEL_EXPORTER_OTLP_[TRACES_]HEADERS, which the
// exporter reads itself when headers is nil. Errors the exporter returns are
// redacted by redactOTLPGRPCError.
func newOTLPGRPCSpanExporter(ctx context.Context, pol exportPolicy, endpoint string, headers map[string]string) (sdktrace.SpanExporter, error) {
	creds, err := otlpGRPCTransport(endpoint, otlpSignalTraces)
	if err != nil {
		return nil, err
	}
	o := []otlptracegrpc.Option{
		otlptracegrpc.WithEndpointURL(endpoint),
		otlptracegrpc.WithTLSCredentials(creds),
		otlptracegrpc.WithTimeout(pol.timeout),
	}
	if !pol.retry {
		o = append(o, otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{Enabled: false}))
	}
	if headers != nil {
		o = append(o, otlptracegrpc.WithHeaders(headers))
	}
	exp, err := otlptracegrpc.New(ctx, o...)
	if err != nil {
		return nil, redactOTLPGRPCError(otlpSignalTraces, "exporter setup", err)
	}
	return otlpGRPCSpanExporter{exp}, nil
}

// newOTLPGRPCMetricExporter is newOTLPGRPCSpanExporter for metrics, with
// OTEL_EXPORTER_OTLP_[METRICS_]HEADERS and the METRICS TLS variables.
func newOTLPGRPCMetricExporter(ctx context.Context, pol exportPolicy, endpoint string, headers map[string]string) (sdkmetric.Exporter, error) {
	creds, err := otlpGRPCTransport(endpoint, otlpSignalMetrics)
	if err != nil {
		return nil, err
	}
	o := []otlpmetricgrpc.Option{
		otlpmetricgrpc.WithEndpointURL(endpoint),
		otlpmetricgrpc.WithTLSCredentials(creds),
		otlpmetricgrpc.WithTimeout(pol.timeout),
	}
	if !pol.retry {
		o = append(o, otlpmetricgrpc.WithRetry(otlpmetricgrpc.RetryConfig{Enabled: false}))
	}
	if headers != nil {
		o = append(o, otlpmetricgrpc.WithHeaders(headers))
	}
	exp, err := otlpmetricgrpc.New(ctx, o...)
	if err != nil {
		return nil, redactOTLPGRPCError(otlpSignalMetrics, "exporter setup", err)
	}
	return otlpGRPCMetricExporter{exp}, nil
}

// newOTLPGRPCLogExporter is newOTLPGRPCSpanExporter for logs, with
// OTEL_EXPORTER_OTLP_[LOGS_]HEADERS and the LOGS TLS variables.
func newOTLPGRPCLogExporter(ctx context.Context, pol exportPolicy, endpoint string, headers map[string]string) (sdklog.Exporter, error) {
	creds, err := otlpGRPCTransport(endpoint, otlpSignalLogs)
	if err != nil {
		return nil, err
	}
	o := []otlploggrpc.Option{
		otlploggrpc.WithEndpointURL(endpoint),
		otlploggrpc.WithTLSCredentials(creds),
		otlploggrpc.WithTimeout(pol.timeout),
	}
	if !pol.retry {
		o = append(o, otlploggrpc.WithRetry(otlploggrpc.RetryConfig{Enabled: false}))
	}
	if headers != nil {
		o = append(o, otlploggrpc.WithHeaders(headers))
	}
	exp, err := otlploggrpc.New(ctx, o...)
	if err != nil {
		return nil, redactOTLPGRPCError(otlpSignalLogs, "exporter setup", err)
	}
	return otlpGRPCLogExporter{exp}, nil
}

// otlpGRPCSpanExporter redacts the errors of the trace exporter it wraps.
type otlpGRPCSpanExporter struct {
	sdktrace.SpanExporter
}

func (e otlpGRPCSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	return redactOTLPGRPCError(otlpSignalTraces, "export", e.SpanExporter.ExportSpans(ctx, spans))
}

func (e otlpGRPCSpanExporter) Shutdown(ctx context.Context) error {
	return redactOTLPGRPCError(otlpSignalTraces, "shutdown", e.SpanExporter.Shutdown(ctx))
}

// otlpGRPCMetricExporter redacts the errors of the metric exporter it wraps.
type otlpGRPCMetricExporter struct {
	sdkmetric.Exporter
}

func (e otlpGRPCMetricExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	return redactOTLPGRPCError(otlpSignalMetrics, "export", e.Exporter.Export(ctx, rm))
}

func (e otlpGRPCMetricExporter) ForceFlush(ctx context.Context) error {
	return redactOTLPGRPCError(otlpSignalMetrics, "flush", e.Exporter.ForceFlush(ctx))
}

func (e otlpGRPCMetricExporter) Shutdown(ctx context.Context) error {
	return redactOTLPGRPCError(otlpSignalMetrics, "shutdown", e.Exporter.Shutdown(ctx))
}

// otlpGRPCLogExporter redacts the errors of the log exporter it wraps.
type otlpGRPCLogExporter struct {
	sdklog.Exporter
}

func (e otlpGRPCLogExporter) Export(ctx context.Context, records []sdklog.Record) error {
	return redactOTLPGRPCError(otlpSignalLogs, "export", e.Exporter.Export(ctx, records))
}

func (e otlpGRPCLogExporter) ForceFlush(ctx context.Context) error {
	return redactOTLPGRPCError(otlpSignalLogs, "flush", e.Exporter.ForceFlush(ctx))
}

func (e otlpGRPCLogExporter) Shutdown(ctx context.Context) error {
	return redactOTLPGRPCError(otlpSignalLogs, "shutdown", e.Exporter.Shutdown(ctx))
}

// redactOTLPGRPCError replaces err, raised by op on signal's gRPC exporter,
// with an error that keeps only what is safe to print: the gRPC status code,
// that the collector reported a partial success, and a context cancellation
// or deadline (which it wraps, so errors.Is still matches them). The status
// message, the partial-success message and every other text are dropped:
// the collector controls them and may echo a header or credential back. It
// returns nil for nil.
func redactOTLPGRPCError(signal, op string, err error) error {
	if err == nil {
		return nil
	}
	msg := "otlp grpc " + strings.ToLower(signal) + " " + op + " failed"
	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) && gs.GRPCStatus() != nil {
		msg += ": code " + gs.GRPCStatus().Code().String()
	}
	if strings.Contains(err.Error(), "OTLP partial success") {
		msg += ": OTLP partial success"
	}
	for _, sentinel := range []error{context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, sentinel) {
			return &redactedError{msg: msg, cause: sentinel}
		}
	}
	return &redactedError{msg: msg}
}

// redactedError is an error whose text was reduced to a safe msg; cause, when
// set, is a context sentinel it unwraps to.
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string {
	if e.cause != nil {
		return e.msg + ": " + e.cause.Error()
	}
	return e.msg
}

func (e *redactedError) Unwrap() error { return e.cause }
