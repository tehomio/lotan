package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// scopeName is the instrumentation scope of every tracer, meter and logger.
const scopeName = "github.com/tehomio/lotan"

// stderr receives telemetry's at-most-one-line diagnostics. A test seam.
var stderr io.Writer = os.Stderr

// processHostname and processPID are test seams for processInstanceID.
var (
	processHostname = os.Hostname
	processPID      = os.Getpid
)

// Mode selects the lifetime profile of a process: its export timeouts,
// metric interval, retry policy and Shutdown budget.
type Mode int

const (
	// ShortLived is a CLI invocation: 1.5s export timeout, no retry, 2s
	// Shutdown budget.
	ShortLived Mode = iota
	// LongLived is the scheduler daemon: 10s export timeout, 15s metric
	// interval, 5s Shutdown budget.
	LongLived
)

// Options configures Install and NewProviders.
type Options struct {
	Mode Mode
	// ServiceName is the default service.name (OTEL_SERVICE_NAME and a
	// service.name in OTEL_RESOURCE_ATTRIBUTES win over it). Empty selects
	// the namespace's: "shachar" under tevel, "lotan" under lotan.
	ServiceName string
	Version     string
	// Namespace selects the telemetry naming scheme: NamespaceTevel (the
	// default; "" reads as it) keeps service.namespace "tevel",
	// tevel.shachar.version and every tevel.* metric and attribute;
	// NamespaceLotan emits service.namespace "lotan", lotan.version and
	// lotan.* names. gen_ai.*, service.* and outcome never change. It is the
	// effective repository [telemetry] namespace.
	Namespace string
	// Disabled makes Install return Disabled providers at once, before it
	// reads any OTLP file or opens any socket. The effective repository
	// [telemetry] enabled = false sets it.
	Disabled bool
	// OTLPFileOverride, when non-empty, is the OTLP config file Install reads
	// in place of the user file OTLPFilePath names, under the same checks. It
	// is the repository's private otlp.env.
	OTLPFileOverride string
}

// Pipeline is the in-process half of the providers. A nil field leaves that
// signal on its no-op provider.
type Pipeline struct {
	SpanProcessor sdktrace.SpanProcessor
	MetricReader  sdkmetric.Reader
	LogProcessor  sdklog.Processor

	// ResourceAttributes overrides base and ResourceAttributesAdd values after
	// signal-specific resource transformations.
	ResourceAttributes map[string]string
	// ResourceAttributesAdd supplies keys absent from the transformed base,
	// before ResourceAttributes overrides are applied.
	ResourceAttributesAdd map[string]string
}

// sdkProvider is the flush/shutdown surface shared by the three SDK
// providers.
type sdkProvider interface {
	ForceFlush(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// Providers holds one process's tracer, meter and logger.
type Providers struct {
	enabled bool
	tracer  trace.Tracer
	meter   metric.Meter
	logger  log.Logger

	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	loggerProvider *sdklog.LoggerProvider

	budget       time.Duration
	res          *resource.Resource
	meterRes     *resource.Resource
	shutdownOnce sync.Once
	shutdownErr  error
}

// Tracer returns the process tracer.
func (p *Providers) Tracer() trace.Tracer { return p.tracer }

// Meter returns the process meter. Every point it records carries
// tevel.shachar.version (lotan.version under the lotan namespace).
func (p *Providers) Meter() metric.Meter { return p.meter }

// Logger returns the process logger.
func (p *Providers) Logger() log.Logger { return p.logger }

// MeterResource returns the resource every metric export carries: the
// trace/log resource without tevel.bead.id and tevel.run.id and with this
// process's service.instance.id ("<hostname>:<pid>"). Configured resource
// attributes are then applied and may override those transformations. The metric
// SDK itself always folds OTEL_RESOURCE_ATTRIBUTES back into the resource it reports, so Install's
// exporter (and telemetrytest's Recorder.Collect) substitute this one.
func (p *Providers) MeterResource() *resource.Resource {
	if p.meterRes == nil {
		return resource.Empty()
	}
	return p.meterRes
}

// Enabled reports whether any signal exports.
func (p *Providers) Enabled() bool { return p.enabled }

// TracesEnabled reports whether spans are submitted to a trace processor.
func (p *Providers) TracesEnabled() bool { return p != nil && p.tracerProvider != nil }

// Shutdown flushes and shuts down every enabled signal concurrently, bounded
// by the mode's budget (2s ShortLived, 5s LongLived) under ctx. It stops
// waiting at the deadline even when an SDK call has not returned, and joins
// the context error with whatever was collected. Later calls return the first
// call's result. It never panics.
func (p *Providers) Shutdown(ctx context.Context) error {
	if p == nil || !p.enabled {
		return nil
	}
	p.shutdownOnce.Do(func() {
		p.shutdownErr = p.shutdown(ctx)
	})
	return p.shutdownErr
}

// ForceFlush exports everything every enabled signal has batched, without
// shutting anything down: the providers stay installed and usable, so a
// record emitted afterwards is exported by a later flush or Shutdown. It is
// bounded by the mode's budget exactly as Shutdown is, joins the context
// error with whatever was collected, never panics, and is a no-op on nil or
// disabled Providers. cmd/shachar runs it (as ForceFlushWithMetricResult)
// right before a reload's exec, which may fail and leave the process running
// on.
func (p *Providers) ForceFlush(ctx context.Context) error {
	err, _ := p.ForceFlushWithMetricResult(ctx)
	return err
}

// ForceFlushWithMetricResult is ForceFlush that also returns the meter
// provider's own flush result: nil when it flushed cleanly or metrics are not
// enabled, its error when it failed, and the context error when it had not
// returned by the budget. err is exactly ForceFlush's joined result, so a
// trace or log failure shows in err without touching metricErr.
func (p *Providers) ForceFlushWithMetricResult(ctx context.Context) (err, metricErr error) {
	if p == nil || !p.enabled {
		return nil, nil
	}
	results, err := p.eachSDK(ctx, "flush", p.sdks(), func(c context.Context, s sdkProvider) error {
		return s.ForceFlush(c)
	})
	if p.meterProvider != nil {
		metricErr = results[p.meterProvider]
	}
	return err, metricErr
}

// ForceFlushMetrics exports whatever the meter provider holds and nothing
// else, under the same budget and guarantees as ForceFlush. It is a no-op on
// nil or disabled Providers and when metrics are not enabled.
func (p *Providers) ForceFlushMetrics(ctx context.Context) error {
	if p == nil || !p.enabled || p.meterProvider == nil {
		return nil
	}
	_, err := p.eachSDK(ctx, "flush", []sdkProvider{p.meterProvider}, func(c context.Context, s sdkProvider) error {
		return s.ForceFlush(c)
	})
	return err
}

func (p *Providers) shutdown(ctx context.Context) error {
	_, err := p.eachSDK(ctx, "shutdown", p.sdks(), func(c context.Context, s sdkProvider) error {
		flushErr := s.ForceFlush(c)
		return errors.Join(flushErr, s.Shutdown(c))
	})
	return err
}

// sdks returns the non-nil SDK providers.
func (p *Providers) sdks() []sdkProvider {
	var sdks []sdkProvider
	if p.tracerProvider != nil {
		sdks = append(sdks, p.tracerProvider)
	}
	if p.meterProvider != nil {
		sdks = append(sdks, p.meterProvider)
	}
	if p.loggerProvider != nil {
		sdks = append(sdks, p.loggerProvider)
	}
	return sdks
}

// eachSDK runs op on every provider in sdks concurrently under the mode
// budget, recovering a panicking op into an error and returning at the
// deadline even when an op has not. It returns each provider's own result
// and the joined result; a provider that had not returned by the deadline
// maps to the context error.
func (p *Providers) eachSDK(ctx context.Context, what string, sdks []sdkProvider, op func(context.Context, sdkProvider) error) (map[sdkProvider]error, error) {
	c, cancel := context.WithTimeout(ctx, p.budget)
	defer cancel()
	type result struct {
		s   sdkProvider
		err error
	}
	results := make(chan result, len(sdks))
	for _, s := range sdks {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					results <- result{s, fmt.Errorf("telemetry %s panicked: %v", what, r)}
				}
			}()
			results <- result{s, op(c, s)}
		}()
	}
	per := make(map[sdkProvider]error, len(sdks))
	var errs []error
	for range sdks {
		select {
		case r := <-results:
			per[r.s] = r.err
			errs = append(errs, r.err)
		case <-c.Done():
			fillMissing(per, sdks, c.Err())
			return per, errors.Join(append(errs, c.Err())...)
		}
	}
	return per, errors.Join(errs...)
}

// fillMissing maps every provider in sdks with no result in per to err.
func fillMissing(per map[sdkProvider]error, sdks []sdkProvider, err error) {
	for _, s := range sdks {
		if _, ok := per[s]; !ok {
			per[s] = err
		}
	}
}

// disabled is the singleton returned by Disabled.
var disabled = &Providers{
	tracer: tracenoop.NewTracerProvider().Tracer(scopeName),
	meter:  metricnoop.NewMeterProvider().Meter(scopeName),
	logger: lognoop.NewLoggerProvider().Logger(scopeName),
}

// Disabled returns the shared no-op Providers: Enabled is false and Shutdown
// returns nil immediately.
func Disabled() *Providers { return disabled }

var current atomic.Pointer[Providers]

// buildVersion is the Options.Version of the last Install call.
var buildVersion atomic.Pointer[string]

// BuildVersion returns the Options.Version the process's last Install call was
// given, whether or not that call ended with exporting enabled. It is empty
// when Install never ran.
func BuildVersion() string {
	if v := buildVersion.Load(); v != nil {
		return *v
	}
	return ""
}

// SetCurrent makes p the process's current Providers. nil resets it to
// Disabled.
func SetCurrent(p *Providers) { current.Store(p) }

// Current returns the process's current Providers, or Disabled when none is
// set.
func Current() *Providers {
	if p := current.Load(); p != nil {
		return p
	}
	return Disabled()
}

// NewProviders builds Providers over pipe with the resource Install uses.
// Signals whose Pipeline field is nil use the no-op provider.
func NewProviders(ctx context.Context, opts Options, pipe Pipeline) (*Providers, error) {
	v := versionOrUnknown(opts.Version)
	schema := NewSchema(opts.Namespace)
	res, err := newResource(ctx, opts, v, schema)
	if err != nil {
		return nil, err
	}
	meterRes := withInstanceID(withoutSessionIDs(res), processInstanceID())
	res = mergeResourceAttributes(res, pipe.ResourceAttributesAdd, pipe.ResourceAttributes)
	meterRes = mergeResourceAttributes(meterRes, pipe.ResourceAttributesAdd, pipe.ResourceAttributes)
	p := &Providers{
		res:      res,
		meterRes: meterRes,
		budget:   2 * time.Second,
	}
	if opts.Mode == LongLived {
		p.budget = 5 * time.Second
	}

	if pipe.SpanProcessor != nil {
		p.tracerProvider = sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithIDGenerator(ctxIDGenerator{}),
			sdktrace.WithSpanProcessor(renamingSpanProcessor(schema, pipe.SpanProcessor)),
		)
		p.tracer = p.tracerProvider.Tracer(scopeName, trace.WithInstrumentationVersion(v))
	} else {
		p.tracer = tracenoop.NewTracerProvider().Tracer(scopeName)
	}

	if pipe.MetricReader != nil {
		p.meterProvider = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(p.meterRes),
			sdkmetric.WithReader(pipe.MetricReader),
		)
		p.meter = newVersionMeter(p.meterProvider.Meter(scopeName, metric.WithInstrumentationVersion(v)), v, schema)
	} else {
		p.meter = metricnoop.NewMeterProvider().Meter(scopeName)
	}

	if pipe.LogProcessor != nil {
		p.loggerProvider = sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithProcessor(renamingLogProcessor(schema, pipe.LogProcessor)),
		)
		p.logger = p.loggerProvider.Logger(scopeName, log.WithInstrumentationVersion(v))
	} else {
		p.logger = lognoop.NewLoggerProvider().Logger(scopeName)
	}

	p.enabled = p.tracerProvider != nil || p.meterProvider != nil || p.loggerProvider != nil
	return p, nil
}

// mergeResourceAttributes applies add-only attributes, then overrides, without
// changing the resource's schema URL. Empty configuration preserves the resource.
func mergeResourceAttributes(res *resource.Resource, add, set map[string]string) *resource.Resource {
	if len(add) == 0 && len(set) == 0 {
		return res
	}
	attrs := res.Attributes()
	for k, v := range add {
		if _, exists := res.Set().Value(attribute.Key(k)); !exists {
			attrs = append(attrs, attribute.String(k, v))
		}
	}
	for k, v := range set {
		attrs = append(attrs, attribute.String(k, v))
	}
	return resource.NewWithAttributes(res.SchemaURL(), attrs...)
}

// versionOrUnknown returns v, or "unknown" when v is empty.
func versionOrUnknown(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

// newResource builds the trace/log resource for opts and version v: the
// OTEL_RESOURCE_ATTRIBUTES/OTEL_SERVICE_NAME environment merged with the
// version, namespace and component attributes, named under schema.
// service.name falls back to opts.ServiceName, then the schema's ("shachar"
// or "lotan"), when the environment does not set it.
func newResource(ctx context.Context, opts Options, v string, schema Schema) (*resource.Resource, error) {
	component := ComponentCLI
	if opts.Mode == LongLived {
		component = ComponentScheduler
	}
	envRes, err := resource.New(ctx, resource.WithFromEnv())
	if err != nil {
		return nil, fmt.Errorf("telemetry resource from environment: %w", err)
	}
	code := []attribute.KeyValue{
		AttrServiceVersion.String(v),
		schema.Key(AttrShacharVersion).String(v),
		AttrServiceNamespace.String(schema.ServiceNamespace()),
		schema.Key(AttrComponent).String(component),
	}
	if name, ok := envRes.Set().Value(AttrServiceName); !ok || name.AsString() == "" {
		code = append(code, AttrServiceName.String(serviceNameOrDefault(opts.ServiceName, schema)))
	}
	res, err := resource.Merge(envRes, resource.NewSchemaless(code...))
	if err != nil {
		return nil, fmt.Errorf("telemetry resource merge: %w", err)
	}
	return res, nil
}

// serviceNameOrDefault returns name, or the schema's default service name
// ("shachar" or "lotan") when name is empty.
func serviceNameOrDefault(name string, schema Schema) string {
	if name == "" {
		return schema.ServiceName()
	}
	return name
}

// lotanSchema spells the session-id keys withoutSessionIDs also strips.
var lotanSchema = NewSchema(NamespaceLotan)

// withoutSessionIDs returns res without the bead and run ids, in either
// spelling (tevel.bead.id, tevel.run.id, lotan.bead.id, lotan.run.id).
func withoutSessionIDs(res *resource.Resource) *resource.Resource {
	var attrs []attribute.KeyValue
	for _, kv := range res.Attributes() {
		switch kv.Key {
		case AttrBeadID, AttrRunID, lotanSchema.Key(AttrBeadID), lotanSchema.Key(AttrRunID):
			continue
		}
		attrs = append(attrs, kv)
	}
	return resource.NewSchemaless(attrs...)
}

// processInstanceID returns this process's metric service.instance.id,
// "<hostname>:<pid>". The hostname is "unknown" when os.Hostname fails or
// returns "". The PID survives a reload's exec, so a reloading loop keeps
// its series. A new process (a CLI, a restarted or promoted loop) gets
// its own.
func processInstanceID() string {
	h, err := processHostname()
	if err != nil || h == "" {
		h = "unknown"
	}
	return h + ":" + strconv.Itoa(processPID())
}

// withInstanceID returns res with service.instance.id set to id, replacing
// any value res carries (e.g. from OTEL_RESOURCE_ATTRIBUTES): an inherited
// id shared by several processes would merge their cumulative series.
func withInstanceID(res *resource.Resource, id string) *resource.Resource {
	var attrs []attribute.KeyValue
	for _, kv := range res.Attributes() {
		if kv.Key == AttrServiceInstanceID {
			continue
		}
		attrs = append(attrs, kv)
	}
	attrs = append(attrs, AttrServiceInstanceID.String(id))
	return resource.NewSchemaless(attrs...)
}
