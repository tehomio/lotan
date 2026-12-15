package telemetry

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// versionMeter wraps a metric.Meter so every measurement it records carries
// tevel.shachar.version (lotan.version under the lotan schema). The version
// option is appended LAST to the caller's options, so a caller-supplied
// version never wins. Under the lotan schema it also renames every instrument
// (tevel.<name> to lotan.<name>) and every measurement attribute key
// (Schema.Key); under tevel names and options pass through untouched.
type versionMeter struct {
	metric.Meter
	opt stamp
}

// stamp is the version option plus the schema its measurements are renamed
// under.
type stamp struct {
	version metric.MeasurementOption
	schema  Schema
}

// newVersionMeter wraps inner so every point is stamped with version, named
// under schema.
func newVersionMeter(inner metric.Meter, version string, schema Schema) metric.Meter {
	return versionMeter{
		Meter: inner,
		opt: stamp{
			version: metric.WithAttributeSet(attribute.NewSet(schema.Key(AttrShacharVersion).String(version))),
			schema:  schema,
		},
	}
}

// withVersion returns a fresh slice of opts followed by last. It never
// appends into the caller's backing array.
func withVersion[O any](opts []O, last O) []O {
	out := make([]O, 0, len(opts)+1)
	out = append(out, opts...)
	return append(out, last)
}

// add returns options stamped with the version and, under a renaming schema,
// with their attributes renamed.
func (s stamp) add(options []metric.AddOption) []metric.AddOption {
	if !s.schema.Renames() {
		return withVersion[metric.AddOption](options, s.version)
	}
	set := metric.NewAddConfig(options).Attributes()
	return []metric.AddOption{metric.WithAttributeSet(s.schema.Set(set)), s.version}
}

// record is add for RecordOption.
func (s stamp) record(options []metric.RecordOption) []metric.RecordOption {
	if !s.schema.Renames() {
		return withVersion[metric.RecordOption](options, s.version)
	}
	set := metric.NewRecordConfig(options).Attributes()
	return []metric.RecordOption{metric.WithAttributeSet(s.schema.Set(set)), s.version}
}

// observe is add for ObserveOption.
func (s stamp) observe(options []metric.ObserveOption) []metric.ObserveOption {
	if !s.schema.Renames() {
		return withVersion[metric.ObserveOption](options, s.version)
	}
	set := metric.NewObserveConfig(options).Attributes()
	return []metric.ObserveOption{metric.WithAttributeSet(s.schema.Set(set)), s.version}
}

// Synchronous instruments.

func (m versionMeter) Int64Counter(name string, options ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	i, err := m.Meter.Int64Counter(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionInt64Counter{i, m.opt}, nil
}

func (m versionMeter) Int64UpDownCounter(name string, options ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	i, err := m.Meter.Int64UpDownCounter(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionInt64UpDownCounter{i, m.opt}, nil
}

func (m versionMeter) Int64Histogram(name string, options ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	i, err := m.Meter.Int64Histogram(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionInt64Histogram{i, m.opt}, nil
}

func (m versionMeter) Int64Gauge(name string, options ...metric.Int64GaugeOption) (metric.Int64Gauge, error) {
	i, err := m.Meter.Int64Gauge(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionInt64Gauge{i, m.opt}, nil
}

func (m versionMeter) Float64Counter(name string, options ...metric.Float64CounterOption) (metric.Float64Counter, error) {
	i, err := m.Meter.Float64Counter(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionFloat64Counter{i, m.opt}, nil
}

func (m versionMeter) Float64UpDownCounter(name string, options ...metric.Float64UpDownCounterOption) (metric.Float64UpDownCounter, error) {
	i, err := m.Meter.Float64UpDownCounter(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionFloat64UpDownCounter{i, m.opt}, nil
}

func (m versionMeter) Float64Histogram(name string, options ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	i, err := m.Meter.Float64Histogram(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionFloat64Histogram{i, m.opt}, nil
}

func (m versionMeter) Float64Gauge(name string, options ...metric.Float64GaugeOption) (metric.Float64Gauge, error) {
	i, err := m.Meter.Float64Gauge(m.opt.schema.Metric(name), options...)
	if err != nil {
		return i, err
	}
	return versionFloat64Gauge{i, m.opt}, nil
}

type versionInt64Counter struct {
	metric.Int64Counter
	opt stamp
}

func (c versionInt64Counter) Add(ctx context.Context, incr int64, options ...metric.AddOption) {
	c.Int64Counter.Add(ctx, incr, c.opt.add(options)...)
}

type versionInt64UpDownCounter struct {
	metric.Int64UpDownCounter
	opt stamp
}

func (c versionInt64UpDownCounter) Add(ctx context.Context, incr int64, options ...metric.AddOption) {
	c.Int64UpDownCounter.Add(ctx, incr, c.opt.add(options)...)
}

type versionInt64Histogram struct {
	metric.Int64Histogram
	opt stamp
}

func (h versionInt64Histogram) Record(ctx context.Context, v int64, options ...metric.RecordOption) {
	h.Int64Histogram.Record(ctx, v, h.opt.record(options)...)
}

type versionInt64Gauge struct {
	metric.Int64Gauge
	opt stamp
}

func (g versionInt64Gauge) Record(ctx context.Context, v int64, options ...metric.RecordOption) {
	g.Int64Gauge.Record(ctx, v, g.opt.record(options)...)
}

type versionFloat64Counter struct {
	metric.Float64Counter
	opt stamp
}

func (c versionFloat64Counter) Add(ctx context.Context, incr float64, options ...metric.AddOption) {
	c.Float64Counter.Add(ctx, incr, c.opt.add(options)...)
}

type versionFloat64UpDownCounter struct {
	metric.Float64UpDownCounter
	opt stamp
}

func (c versionFloat64UpDownCounter) Add(ctx context.Context, incr float64, options ...metric.AddOption) {
	c.Float64UpDownCounter.Add(ctx, incr, c.opt.add(options)...)
}

type versionFloat64Histogram struct {
	metric.Float64Histogram
	opt stamp
}

func (h versionFloat64Histogram) Record(ctx context.Context, v float64, options ...metric.RecordOption) {
	h.Float64Histogram.Record(ctx, v, h.opt.record(options)...)
}

type versionFloat64Gauge struct {
	metric.Float64Gauge
	opt stamp
}

func (g versionFloat64Gauge) Record(ctx context.Context, v float64, options ...metric.RecordOption) {
	g.Float64Gauge.Record(ctx, v, g.opt.record(options)...)
}

// Observable instruments. The returned instrument is the inner one,
// unwrapped, so it stays valid for the SDK's RegisterCallback; only the
// callbacks are wrapped.

func (m versionMeter) int64Callbacks(cbs []metric.Int64Callback) []metric.Int64Callback {
	out := make([]metric.Int64Callback, 0, len(cbs))
	for _, cb := range cbs {
		out = append(out, func(ctx context.Context, o metric.Int64Observer) error {
			return cb(ctx, versionInt64Observer{o, m.opt})
		})
	}
	return out
}

func (m versionMeter) float64Callbacks(cbs []metric.Float64Callback) []metric.Float64Callback {
	out := make([]metric.Float64Callback, 0, len(cbs))
	for _, cb := range cbs {
		out = append(out, func(ctx context.Context, o metric.Float64Observer) error {
			return cb(ctx, versionFloat64Observer{o, m.opt})
		})
	}
	return out
}

// int64ObservableOptions rebuilds description, unit and wrapped callbacks.
func (m versionMeter) int64ObservableOptions(desc, unit string, cbs []metric.Int64Callback) []metric.Int64ObservableOption {
	opts := []metric.Int64ObservableOption{metric.WithDescription(desc), metric.WithUnit(unit)}
	for _, cb := range m.int64Callbacks(cbs) {
		opts = append(opts, metric.WithInt64Callback(cb))
	}
	return opts
}

func (m versionMeter) float64ObservableOptions(desc, unit string, cbs []metric.Float64Callback) []metric.Float64ObservableOption {
	opts := []metric.Float64ObservableOption{metric.WithDescription(desc), metric.WithUnit(unit)}
	for _, cb := range m.float64Callbacks(cbs) {
		opts = append(opts, metric.WithFloat64Callback(cb))
	}
	return opts
}

func (m versionMeter) Int64ObservableCounter(name string, options ...metric.Int64ObservableCounterOption) (metric.Int64ObservableCounter, error) {
	cfg := metric.NewInt64ObservableCounterConfig(options...)
	var opts []metric.Int64ObservableCounterOption
	for _, o := range m.int64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Int64ObservableCounter(m.opt.schema.Metric(name), opts...)
}

func (m versionMeter) Int64ObservableUpDownCounter(name string, options ...metric.Int64ObservableUpDownCounterOption) (metric.Int64ObservableUpDownCounter, error) {
	cfg := metric.NewInt64ObservableUpDownCounterConfig(options...)
	var opts []metric.Int64ObservableUpDownCounterOption
	for _, o := range m.int64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Int64ObservableUpDownCounter(m.opt.schema.Metric(name), opts...)
}

func (m versionMeter) Int64ObservableGauge(name string, options ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	cfg := metric.NewInt64ObservableGaugeConfig(options...)
	var opts []metric.Int64ObservableGaugeOption
	for _, o := range m.int64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Int64ObservableGauge(m.opt.schema.Metric(name), opts...)
}

func (m versionMeter) Float64ObservableCounter(name string, options ...metric.Float64ObservableCounterOption) (metric.Float64ObservableCounter, error) {
	cfg := metric.NewFloat64ObservableCounterConfig(options...)
	var opts []metric.Float64ObservableCounterOption
	for _, o := range m.float64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Float64ObservableCounter(m.opt.schema.Metric(name), opts...)
}

func (m versionMeter) Float64ObservableUpDownCounter(name string, options ...metric.Float64ObservableUpDownCounterOption) (metric.Float64ObservableUpDownCounter, error) {
	cfg := metric.NewFloat64ObservableUpDownCounterConfig(options...)
	var opts []metric.Float64ObservableUpDownCounterOption
	for _, o := range m.float64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Float64ObservableUpDownCounter(m.opt.schema.Metric(name), opts...)
}

func (m versionMeter) Float64ObservableGauge(name string, options ...metric.Float64ObservableGaugeOption) (metric.Float64ObservableGauge, error) {
	cfg := metric.NewFloat64ObservableGaugeConfig(options...)
	var opts []metric.Float64ObservableGaugeOption
	for _, o := range m.float64ObservableOptions(cfg.Description(), cfg.Unit(), cfg.Callbacks()) {
		opts = append(opts, o)
	}
	return m.Meter.Float64ObservableGauge(m.opt.schema.Metric(name), opts...)
}

// RegisterCallback registers f with an Observer that stamps the version on
// every observation.
func (m versionMeter) RegisterCallback(f metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	return m.Meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		return f(ctx, versionObserver{o, m.opt})
	}, instruments...)
}

type versionInt64Observer struct {
	metric.Int64Observer
	opt stamp
}

func (o versionInt64Observer) Observe(v int64, options ...metric.ObserveOption) {
	o.Int64Observer.Observe(v, o.opt.observe(options)...)
}

type versionFloat64Observer struct {
	metric.Float64Observer
	opt stamp
}

func (o versionFloat64Observer) Observe(v float64, options ...metric.ObserveOption) {
	o.Float64Observer.Observe(v, o.opt.observe(options)...)
}

type versionObserver struct {
	metric.Observer
	opt stamp
}

func (o versionObserver) ObserveInt64(obsrv metric.Int64Observable, v int64, options ...metric.ObserveOption) {
	o.Observer.ObserveInt64(obsrv, v, o.opt.observe(options)...)
}

func (o versionObserver) ObserveFloat64(obsrv metric.Float64Observable, v float64, options ...metric.ObserveOption) {
	o.Observer.ObserveFloat64(obsrv, v, o.opt.observe(options)...)
}
