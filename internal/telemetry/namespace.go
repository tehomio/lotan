// Telemetry naming namespace: tevel (default) or lotan.

package telemetry

import (
	"context"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// The telemetry naming namespaces Options.Namespace accepts.
const (
	// NamespaceTevel keeps today's names: service.name "shachar",
	// service.namespace "tevel", tevel.shachar.version and tevel.* custom
	// metrics and attributes. It is the default (an empty Namespace).
	NamespaceTevel = "tevel"
	// NamespaceLotan emits service.name "lotan", service.namespace "lotan",
	// lotan.version and lotan.* custom metrics and attributes.
	NamespaceLotan = "lotan"
)

// NamespaceEnv names the variable a worker inherits carrying the active
// telemetry namespace, so the Lotan harness extension and any child names its
// telemetry the way its parent does.
const NamespaceEnv = "LOTAN_TELEMETRY_NAMESPACE"

// lotanVersionKey is the lotan spelling of AttrShacharVersion.
const lotanVersionKey attribute.Key = "lotan.version"

// Schema resolves the canonical (tevel-spelled) attribute keys and metric
// names that this package and its callers use to the spelling of one
// namespace. The zero value is the tevel schema, under which every name is
// returned unchanged. Standard semantic conventions (service.*, gen_ai.*) and
// outcome never change.
type Schema struct {
	lotan bool
}

// NewSchema returns the schema of ns: lotan for NamespaceLotan, tevel for
// anything else (including "").
func NewSchema(ns string) Schema {
	return Schema{lotan: ns == NamespaceLotan}
}

// Namespace returns the schema's namespace name.
func (s Schema) Namespace() string {
	if s.lotan {
		return NamespaceLotan
	}
	return NamespaceTevel
}

// Renames reports whether the schema renames anything (lotan).
func (s Schema) Renames() bool { return s.lotan }

// ServiceName returns the default service.name: "shachar" (tevel) or "lotan".
func (s Schema) ServiceName() string {
	if s.lotan {
		return "lotan"
	}
	return "shachar"
}

// ServiceNamespace returns the service.namespace value: the namespace itself.
func (s Schema) ServiceNamespace() string { return s.Namespace() }

// Key returns k in the schema's spelling: under lotan tevel.shachar.version
// becomes lotan.version and every other tevel.<suffix> becomes
// lotan.<suffix>; any other key is returned unchanged.
func (s Schema) Key(k attribute.Key) attribute.Key {
	if !s.lotan {
		return k
	}
	if k == AttrShacharVersion {
		return lotanVersionKey
	}
	if rest, ok := strings.CutPrefix(string(k), "tevel."); ok {
		return attribute.Key("lotan." + rest)
	}
	return k
}

// Metric returns the metric name in the schema's spelling (tevel.<name> to
// lotan.<name> under lotan; gen_ai.* unchanged).
func (s Schema) Metric(name string) string {
	if !s.lotan {
		return name
	}
	if rest, ok := strings.CutPrefix(name, "tevel."); ok {
		return "lotan." + rest
	}
	return name
}

// canonicalMetric maps a lotan.<name> metric back to its tevel.<name>
// spelling, the one the package's own tables (zeroBaselineMetrics) use.
func canonicalMetric(name string) string {
	if rest, ok := strings.CutPrefix(name, "lotan."); ok {
		return "tevel." + rest
	}
	return name
}

// KeyValues returns kvs with every key in the schema's spelling. Under tevel
// it returns kvs itself.
func (s Schema) KeyValues(kvs []attribute.KeyValue) []attribute.KeyValue {
	if !s.lotan || len(kvs) == 0 {
		return kvs
	}
	out := make([]attribute.KeyValue, len(kvs))
	for i, kv := range kvs {
		out[i] = attribute.KeyValue{Key: s.Key(kv.Key), Value: kv.Value}
	}
	return out
}

// Set returns set with every key in the schema's spelling.
func (s Schema) Set(set attribute.Set) attribute.Set {
	if !s.lotan || set.Len() == 0 {
		return set
	}
	return attribute.NewSet(s.KeyValues(set.ToSlice())...)
}

// activeNamespace is the Options.Namespace of the last Install call.
var activeNamespace atomic.Pointer[string]

// ActiveNamespace returns the namespace of the process's last Install call
// (NamespaceTevel when Install never ran or was given an empty Namespace).
// WorkerPolicyEnv exports it to workers.
func ActiveNamespace() string {
	if ns := activeNamespace.Load(); ns != nil {
		return NewSchema(*ns).Namespace()
	}
	return NamespaceTevel
}

// renamingSpanProcessor returns inner unchanged under tevel; under lotan it
// hands inner every ended span with its attribute, event and link attribute
// keys renamed (Schema.Key), so whatever exporter sits under inner (OTLP or
// the local log) sees the lotan names.
func renamingSpanProcessor(schema Schema, inner sdktrace.SpanProcessor) sdktrace.SpanProcessor {
	if !schema.Renames() {
		return inner
	}
	return renameSpanProcessor{SpanProcessor: inner, schema: schema}
}

type renameSpanProcessor struct {
	sdktrace.SpanProcessor
	schema Schema
}

func (p renameSpanProcessor) OnEnd(s sdktrace.ReadOnlySpan) {
	p.SpanProcessor.OnEnd(renamedSpan{ReadOnlySpan: s, schema: p.schema})
}

// renamedSpan is a ReadOnlySpan whose attribute keys are renamed under
// schema.
type renamedSpan struct {
	sdktrace.ReadOnlySpan
	schema Schema
}

func (s renamedSpan) Attributes() []attribute.KeyValue {
	return s.schema.KeyValues(s.ReadOnlySpan.Attributes())
}

func (s renamedSpan) Events() []sdktrace.Event {
	events := s.ReadOnlySpan.Events()
	out := make([]sdktrace.Event, len(events))
	for i, e := range events {
		e.Attributes = s.schema.KeyValues(e.Attributes)
		out[i] = e
	}
	return out
}

func (s renamedSpan) Links() []sdktrace.Link {
	links := s.ReadOnlySpan.Links()
	out := make([]sdktrace.Link, len(links))
	for i, l := range links {
		l.Attributes = s.schema.KeyValues(l.Attributes)
		out[i] = l
	}
	return out
}

// renamingLogProcessor returns inner unchanged under tevel; under lotan it
// renames every emitted record's attribute keys (Schema.Key) before inner
// sees the record.
func renamingLogProcessor(schema Schema, inner sdklog.Processor) sdklog.Processor {
	if !schema.Renames() {
		return inner
	}
	return renameLogProcessor{Processor: inner, schema: schema}
}

type renameLogProcessor struct {
	sdklog.Processor
	schema Schema
}

func (p renameLogProcessor) OnEmit(ctx context.Context, r *sdklog.Record) error {
	if r != nil && r.AttributesLen() > 0 {
		attrs := make([]attribute.KeyValue, 0, r.AttributesLen())
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			kv.Key = p.schema.Key(kv.Key)
			attrs = append(attrs, kv)
			return true
		})
		r.SetAttributes(attrs...)
	}
	return p.Processor.OnEmit(ctx, r)
}
