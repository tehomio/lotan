package telemetry

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var (
	errorHandlerOnce sync.Once
	exportErrorOnce  sync.Once
	// building counts the Install calls building exporters. The OTLP log
	// exporter hands every environment value it fails to parse, raw, to the
	// error handler, so errors raised while it is non-zero are dropped.
	building atomic.Int32
)

// installErrorHandler routes the OTel SDK's internal errors (failed exports)
// to at most one stderr line per process. Errors raised while Install builds
// exporters are dropped: they echo raw environment values, which may hold
// credentials.
func installErrorHandler() {
	errorHandlerOnce.Do(func() {
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			if building.Load() > 0 {
				return
			}
			exportErrorOnce.Do(func() {
				_, _ = fmt.Fprintf(stderr, "shachar: telemetry export failed: %s\n", trimExportError(err))
			})
		}))
	})
}

// maxExportErrorLen caps the export error text printed on stderr, in bytes.
const maxExportErrorLen = 200

// collectorTextCut is one place the OTLP/HTTP exporters put
// collector-controlled bytes into an error's text: everything from sep on is
// dropped and replaced by keep.
type collectorTextCut struct {
	sep, keep string
}

// collectorTextCuts are the separators before collector-controlled bytes in
// the three OTLP/HTTP exporters' errors: the response body of a non-retryable
// error status ("failed to send [metrics|logs] to URL: 400 Bad Request
// (body: ...)"), of a retryable one ("retry-able request failure: body: ...",
// for 429, 502, 503 and 504), and a 2xx partial-success message
// ("OTLP partial success: ...").
var collectorTextCuts = []collectorTextCut{
	{sep: " (body: "},
	{sep: ": body: "},
	{sep: "OTLP partial success: ", keep: "OTLP partial success"},
}

// trimExportError returns err's text reduced to what is safe to print: the
// first line, cut before every collectorTextCuts separator (collector-controlled
// bytes follow each), and capped at maxExportErrorLen bytes. What remains is
// the target URL and the status, or the kind of failure.
func trimExportError(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	for _, c := range collectorTextCuts {
		if before, _, found := strings.Cut(s, c.sep); found {
			s = before + c.keep
		}
	}
	if len(s) > maxExportErrorLen {
		s = strings.ToValidUTF8(s[:maxExportErrorLen], "") + "…"
	}
	return s
}

// zeroArg returns the zero value of f's parameter type. It names otel's
// logr.Logger without importing go-logr/logr, which would turn that module
// from an indirect into a direct requirement in go.mod.
func zeroArg[T any](func(T)) (zero T) { return zero }

// silenceOtelLogger replaces otel's global logger, by default a stderr logger
// that prints the raw input of every environment value it fails to parse
// (OTEL_EXPORTER_OTLP_*HEADERS, endpoint URLs with their userinfo), with the
// zero logr.Logger, which discards everything.
func silenceOtelLogger() { otel.SetLogger(zeroArg(otel.SetLogger)) }

// env returns the trimmed value of an environment variable.
func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

// disable records the disabled state as current and returns it.
func disable() *Providers {
	SetCurrent(Disabled())
	return Disabled()
}

// exportPolicy is the per-mode export policy Install applies to the OTLP
// exporters and the metric reader.
type exportPolicy struct {
	// timeout bounds each export call.
	timeout time.Duration
	// retry leaves the exporters' default retry on; false disables it.
	retry bool
	// interval is the periodic metric reader's interval; zero keeps the
	// SDK default.
	interval time.Duration
}

// exportPolicyFor returns the export policy of mode: ShortLived exports with
// a 1.5s timeout, no retry and the default metric interval; LongLived with a
// 10s timeout, the default retry and a 15s metric interval.
func exportPolicyFor(mode Mode) exportPolicy {
	if mode == LongLived {
		return exportPolicy{timeout: 10 * time.Second, retry: true, interval: 15 * time.Second}
	}
	return exportPolicy{timeout: 1500 * time.Millisecond}
}

// checkURL returns an error naming name when v is not a URL with a scheme
// and a host, or has surrounding whitespace. It checks the raw value, the one
// the exporters read: the log exporter does not trim it, so a value with
// surrounding whitespace is rejected rather than validated in a trimmed form
// the exporter never sees. The error never carries the value, which may hold
// credentials.
func checkURL(name, v string) error {
	if v == "" {
		return nil
	}
	if v != strings.TrimSpace(v) {
		return fmt.Errorf("%s has leading or trailing whitespace", name)
	}
	if u, err := url.Parse(v); err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s is not a valid URL with a scheme and host", name)
	}
	return nil
}

// Install configures the process's providers from the standard OTEL_*
// environment merged with the user OTLP config file (OTLPFilePath, or
// Options.OTLPFileOverride when set) and makes
// them Current. The file is read once per call and resolved by ResolveOTLP:
// for every OTEL_EXPORTER_OTLP_* key a non-empty environment value wins over
// the file's, and the SHACHAR_TELEMETRY_* keys are honoured from the file
// only. File-sourced values are passed to the exporters as explicit options
// and never written to the process environment, so child processes do not
// inherit them. A refused file is treated as absent after one stderr line,
// "shachar: telemetry config file ignored: <path>: <rule>", and is never a
// configuration error. Install never fails its caller: the returned Providers
// is always non-nil, and on a configuration error it is Disabled, one line has
// been written to stderr, and the error is returned.
//
// Precedence, first match wins:
//
//   - Options.Disabled: Disabled, silently, before any file is read or socket
//     opened (the effective repository [telemetry] enabled = false).
//   - OTEL_SDK_DISABLED=true (read from the environment only, before the file
//     is touched): Disabled, silently; no SDK and no local log.
//   - An accepted file carrying SHACHAR_TELEMETRY_DISABLED=true: nothing is
//     exported, whatever OTEL_* the environment holds. With the local-log cap
//     (SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES, LocalLogDefaultMaxBytes when
//     absent) at 0, or no absolute home to put the log under, Install returns
//     Disabled. Otherwise it builds the providers an exporting process builds,
//     with all three signals on and the same processors, sampling, bounds,
//     scrubbing and resource, and only the network exporters replaced by the
//     local-log exporters (NewLocalLogSpanExporter and its siblings) writing
//     to LocalLogDir: no header or credential exists and nothing opens a
//     socket.
//   - Otherwise PlanExport selects the exporters: a signal exports when the
//     general endpoint or its own endpoint resolves non-blank and it is not in
//     SHACHAR_TELEMETRY_SIGNALS_OFF, over OTLP/HTTP (http/protobuf, the
//     default) or OTLP/gRPC. With no signal exporting Install silently returns
//     Disabled; a plan error (an unsupported protocol, an endpoint that is not
//     a URL with a scheme and host or not a valid gRPC endpoint) is a
//     configuration error, reported by key and rule, never by value.
//
// Configured resource attributes (SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES and
// SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES_ADD) reach traces, metrics and logs
// in both the exporting and the local-log case. With today's environment and
// today's three-key file the signals, URLs, headers, stderr lines, errors and
// resource are the ones Install produced before these keys existed.
//
// Every call first replaces otel's global logger with one that discards
// everything, so the exporters never echo a malformed header or endpoint
// value (which may hold credentials) to stderr. Before building any exporter
// Install also installs, once per process, the global error handler: it
// drops the errors raised while exporters are built, which echo raw
// environment values, and reports the first later one (a failed export) as
// one stderr line.
func Install(ctx context.Context, opts Options) (*Providers, error) {
	version := opts.Version
	buildVersion.Store(&version)
	namespace := opts.Namespace
	activeNamespace.Store(&namespace)
	silenceOtelLogger()
	if opts.Disabled || strings.EqualFold(env("OTEL_SDK_DISABLED"), "true") {
		return disable(), nil
	}
	path := opts.OTLPFileOverride
	if path == "" {
		path = OTLPFilePath(os.Getenv)
	}
	file := ReadOTLPFile(path)
	eff := ResolveOTLP(os.Getenv, file)
	if eff.Problem != nil {
		_, _ = fmt.Fprintf(stderr, "shachar: %s\n", eff.Problem.Error())
	}
	var ex exporters
	if eff.Disabled {
		if eff.LocalLogMaxBytes <= 0 {
			return disable(), nil
		}
		dir := LocalLogDir(os.Getenv)
		if dir == "" {
			return disable(), nil
		}
		ex = localLogExporters(NewLocalLog(dir, eff.LocalLogMaxBytes))
	} else {
		plan, err := PlanExport(eff, os.Getenv, file.Path)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "shachar: telemetry disabled: %v\n", err)
			return disable(), err
		}
		if !plan.Exporting() {
			return disable(), nil
		}
		ex = planExporters(plan)
	}

	installErrorHandler()
	p, pipe, built, err := build(ctx, opts, ex, eff)
	if err != nil {
		discard(built, pipe)
		_, _ = fmt.Fprintf(stderr, "shachar: telemetry disabled: %v\n", err)
		return disable(), err
	}

	SetCurrent(p)
	return p, nil
}

// build builds the pipeline and providers while the error handler drops what
// they raise, carrying eff's configured resource attributes into the
// providers. The drop is released by a defer, so a panic in the SDK cannot
// leave the handler silencing every later error.
func build(ctx context.Context, opts Options, ex exporters, eff OTLPSettings) (*Providers, Pipeline, []shutdownFunc, error) {
	building.Add(1)
	defer building.Add(-1)
	pipe, built, err := buildPipeline(ctx, exportPolicyFor(opts.Mode), ex)
	if err != nil {
		return nil, pipe, built, err
	}
	pipe.ResourceAttributes = eff.ResourceAttributes
	pipe.ResourceAttributesAdd = eff.ResourceAttributesAdd
	p, err := NewProviders(ctx, opts, pipe)
	return p, pipe, built, err
}

// shutdownFunc shuts down one built exporter.
type shutdownFunc = func(context.Context) error

// exporters holds, per signal, the constructor of the exporter Install puts
// under that signal's processor or reader; a nil constructor leaves the
// signal off.
type exporters struct {
	traces  func(context.Context, exportPolicy) (sdktrace.SpanExporter, error)
	metrics func(context.Context, exportPolicy) (sdkmetric.Exporter, error)
	logs    func(context.Context, exportPolicy) (sdklog.Exporter, error)
}

// planExporters returns the network exporters plan selects: OTLP/gRPC under
// ProtocolGRPC, else OTLP/HTTP, for every signal the plan exports.
func planExporters(plan ExportPlan) exporters {
	var ex exporters
	grpc := plan.Protocol == ProtocolGRPC
	if se := plan.Traces; se.On {
		ex.traces = func(ctx context.Context, pol exportPolicy) (sdktrace.SpanExporter, error) {
			if grpc {
				return newOTLPGRPCSpanExporter(ctx, pol, se.URL, se.Headers)
			}
			return newHTTPSpanExporter(ctx, pol, se)
		}
	}
	if se := plan.Metrics; se.On {
		ex.metrics = func(ctx context.Context, pol exportPolicy) (sdkmetric.Exporter, error) {
			if grpc {
				return newOTLPGRPCMetricExporter(ctx, pol, se.URL, se.Headers)
			}
			return newHTTPMetricExporter(ctx, pol, se)
		}
	}
	if se := plan.Logs; se.On {
		ex.logs = func(ctx context.Context, pol exportPolicy) (sdklog.Exporter, error) {
			if grpc {
				return newOTLPGRPCLogExporter(ctx, pol, se.URL, se.Headers)
			}
			return newHTTPLogExporter(ctx, pol, se)
		}
	}
	return ex
}

// localLogExporters returns the local-log exporters over l for all three
// signals, each bounded by the mode's export timeout.
func localLogExporters(l *LocalLog) exporters {
	return exporters{
		traces: func(ctx context.Context, pol exportPolicy) (sdktrace.SpanExporter, error) {
			return NewLocalLogSpanExporter(ctx, l, pol.timeout)
		},
		metrics: func(ctx context.Context, pol exportPolicy) (sdkmetric.Exporter, error) {
			return NewLocalLogMetricExporter(ctx, l, pol.timeout)
		},
		logs: func(ctx context.Context, pol exportPolicy) (sdklog.Exporter, error) {
			return NewLocalLogLogExporter(ctx, l, pol.timeout)
		},
	}
}

// buildPipeline builds the exporter and pipeline piece of every signal ex
// turns on under pol, stopping at the first error: a batch span processor, a
// periodic metric reader over metricExporterChain and a batch log processor,
// whichever exporter sits under them. It returns whatever was built so far,
// together with the exporters' shutdowns, so the caller can discard them on
// error.
func buildPipeline(ctx context.Context, pol exportPolicy, ex exporters) (Pipeline, []shutdownFunc, error) {
	var (
		pipe  Pipeline
		built []shutdownFunc
	)
	if ex.traces != nil {
		exp, err := ex.traces(ctx, pol)
		if err != nil {
			return pipe, built, err
		}
		built = append(built, exp.Shutdown)
		pipe.SpanProcessor = sdktrace.NewBatchSpanProcessor(exp, sdktrace.WithExportTimeout(pol.timeout))
	}
	if ex.metrics != nil {
		exp, err := ex.metrics(ctx, pol)
		if err != nil {
			return pipe, built, err
		}
		built = append(built, exp.Shutdown)
		pipe.MetricReader = newMetricReader(pol, exp)
	}
	if ex.logs != nil {
		exp, err := ex.logs(ctx, pol)
		if err != nil {
			return pipe, built, err
		}
		built = append(built, exp.Shutdown)
		pipe.LogProcessor = sdklog.NewBatchProcessor(exp, sdklog.WithExportTimeout(pol.timeout))
	}
	return pipe, built, nil
}

// newMetricReader returns the periodic reader under pol over exp that exports
// the session-id-free meter resource, which also carries the process's
// service.instance.id, and zero-baselines the Final-fold aggregates
// (zerobaseline.go).
func newMetricReader(pol exportPolicy, exp sdkmetric.Exporter) sdkmetric.Reader {
	ro := []sdkmetric.PeriodicReaderOption{sdkmetric.WithTimeout(pol.timeout)}
	if pol.interval > 0 {
		ro = append(ro, sdkmetric.WithInterval(pol.interval))
	}
	return sdkmetric.NewPeriodicReader(metricExporterChain(exp), ro...)
}

// newHTTPSpanExporter builds the OTLP/HTTP trace exporter for se under pol.
// se's URL is passed as an option only when ExplicitURL (else the exporter
// reads the environment itself). When the headers come from the user OTLP
// file, the exporter sends them through otlpHTTPClient, which follows no
// redirect.
func newHTTPSpanExporter(ctx context.Context, pol exportPolicy, se SignalExport) (sdktrace.SpanExporter, error) {
	o := []otlptracehttp.Option{otlptracehttp.WithTimeout(pol.timeout)}
	if !pol.retry {
		o = append(o, otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}))
	}
	if se.ExplicitURL {
		o = append(o, otlptracehttp.WithEndpointURL(se.URL))
	}
	if se.Headers != nil {
		o = append(o, otlptracehttp.WithHeaders(se.Headers))
		o = append(o, otlptracehttp.WithHTTPClient(otlpHTTPClient(otlpSignalTraces, pol.timeout)))
	}
	return otlptracehttp.New(ctx, o...)
}

// newHTTPMetricExporter is newHTTPSpanExporter for metrics.
func newHTTPMetricExporter(ctx context.Context, pol exportPolicy, se SignalExport) (sdkmetric.Exporter, error) {
	o := []otlpmetrichttp.Option{otlpmetrichttp.WithTimeout(pol.timeout)}
	if !pol.retry {
		o = append(o, otlpmetrichttp.WithRetry(otlpmetrichttp.RetryConfig{Enabled: false}))
	}
	if se.ExplicitURL {
		o = append(o, otlpmetrichttp.WithEndpointURL(se.URL))
	}
	if se.Headers != nil {
		o = append(o, otlpmetrichttp.WithHeaders(se.Headers))
		o = append(o, otlpmetrichttp.WithHTTPClient(otlpHTTPClient(otlpSignalMetrics, pol.timeout)))
	}
	return otlpmetrichttp.New(ctx, o...)
}

// newHTTPLogExporter is newHTTPSpanExporter for logs.
func newHTTPLogExporter(ctx context.Context, pol exportPolicy, se SignalExport) (sdklog.Exporter, error) {
	o := []otlploghttp.Option{otlploghttp.WithTimeout(pol.timeout)}
	if !pol.retry {
		o = append(o, otlploghttp.WithRetry(otlploghttp.RetryConfig{Enabled: false}))
	}
	if se.ExplicitURL {
		o = append(o, otlploghttp.WithEndpointURL(se.URL))
	}
	if se.Headers != nil {
		o = append(o, otlploghttp.WithHeaders(se.Headers))
		o = append(o, otlploghttp.WithHTTPClient(otlpHTTPClient(otlpSignalLogs, pol.timeout)))
	}
	return otlploghttp.New(ctx, o...)
}

// discard tears down exporters and pipeline pieces built before a
// construction error, bounded at 100ms.
func discard(built []shutdownFunc, pipe Pipeline) {
	c, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// The batch processors and the periodic reader each started a goroutine
	// at construction; shutting them down stops it (and shuts down their
	// exporter, which the loop below then repeats harmlessly).
	if pipe.SpanProcessor != nil {
		_ = pipe.SpanProcessor.Shutdown(c)
	}
	if pipe.MetricReader != nil {
		_ = pipe.MetricReader.Shutdown(c)
	}
	if pipe.LogProcessor != nil {
		_ = pipe.LogProcessor.Shutdown(c)
	}
	for _, shut := range built {
		_ = shut(c)
	}
}

// metricExporterChain is the exporter newMetricReader puts under its periodic reader:
// the session ids stripped from the resource (meterResourceExporter) and the Final-fold
// aggregates zero-baselined (zeroBaselineExporter).
func metricExporterChain(exp sdkmetric.Exporter) sdkmetric.Exporter {
	return meterResourceExporter{newZeroBaselineExporter(exp)}
}

// meterResourceExporter strips the session ids the metric SDK re-merges from
// OTEL_RESOURCE_ATTRIBUTES before each export. The resource it forwards still
// carries the process's service.instance.id from the meter resource, which
// the SDK merges over the environment's.
type meterResourceExporter struct {
	sdkmetric.Exporter
}

func (e meterResourceExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if rm == nil {
		return e.Exporter.Export(ctx, rm)
	}
	out := *rm
	out.Resource = withoutSessionIDs(rm.Resource)
	return e.Exporter.Export(ctx, &out)
}
