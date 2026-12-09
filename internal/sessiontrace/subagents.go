package sessiontrace

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
)

// subagentMaxSeries caps the distinct tevel.run.step.subagents series one
// process holds; a point naming a new series once the cap is reached is dropped.
// It sits one under the OpenTelemetry SDK's default per-instrument cardinality
// limit (2000): the SDK diverts a new attribute set into a single unlabelled
// otel.metric.overflow=true series once len >= limit-1, so only 1999 real
// series fit and a cap of 2000 would silently merge the last one.
const subagentMaxSeries = 1999

type subagentSeries struct {
	attrs    attribute.Set
	total    int64
	observed bool // reported at least once (its 0 baseline)
}

// subagentCounter is the process-wide tevel.run.step.subagents instrument of
// one Providers: an Int64ObservableCounter whose every series reports 0 at the
// first collection after it is created and its running total from the next
// collection on, so a series the Final fold creates at its final value still
// starts at 0 and increase() counts it.
type subagentCounter struct {
	mu     sync.Mutex
	series map[attribute.Distinct]*subagentSeries
	order  []attribute.Distinct // creation order; observation order
}

func newSubagentCounter(m metric.Meter) *subagentCounter {
	c := &subagentCounter{series: map[attribute.Distinct]*subagentSeries{}}
	// Telemetry is never fatal: a registration error is swallowed.
	_, _ = m.Int64ObservableCounter(telemetry.MetricRunStepSubagents,
		metric.WithUnit("{call}"),
		metric.WithDescription("Subagent calls made by a workflow step"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			c.observe(o)
			return nil
		}))
	return c
}

// add folds n calls into the series named by attrs; negative n is ignored.
func (c *subagentCounter) add(n int64, attrs []attribute.KeyValue) {
	if n < 0 {
		return
	}
	set := attribute.NewSet(attrs...)
	key := set.Equivalent()
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.series[key]; ok {
		s.total += n
		return
	}
	if len(c.order) >= subagentMaxSeries {
		return
	}
	c.series[key] = &subagentSeries{attrs: set, total: n}
	c.order = append(c.order, key)
}

func (c *subagentCounter) observe(o metric.Int64Observer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range c.order {
		s := c.series[key]
		v := s.total
		if !s.observed {
			v = 0
			s.observed = true
		}
		o.Observe(v, metric.WithAttributeSet(s.attrs))
	}
}

var subagentCounters struct {
	mu          sync.Mutex
	byProviders map[*telemetry.Providers]*subagentCounter
}

// subagentCounterFor returns p's counter, built once per Providers (precedent:
// scheduler.SharedLive, internal/scheduler/live.go). Keyed by Providers so tests
// installing fresh in-memory providers get a fresh counter and an old one is
// never registered twice.
func subagentCounterFor(p *telemetry.Providers) *subagentCounter {
	subagentCounters.mu.Lock()
	defer subagentCounters.mu.Unlock()
	if subagentCounters.byProviders == nil {
		subagentCounters.byProviders = map[*telemetry.Providers]*subagentCounter{}
	}
	c, ok := subagentCounters.byProviders[p]
	if !ok {
		c = newSubagentCounter(p.Meter())
		subagentCounters.byProviders[p] = c
	}
	return c
}
