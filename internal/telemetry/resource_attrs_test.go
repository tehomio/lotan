package telemetry_test

import (
	"context"
	"os"
	"strconv"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func exportedResources(t *testing.T, add, set map[string]string) (*resource.Resource, *resource.Resource, *resource.Resource) {
	t.Helper()
	ctx := context.Background()
	spans := tracetest.NewInMemoryExporter()
	logs := &telemetrytest.LogRecorder{}
	reader := sdkmetric.NewManualReader()
	p, err := telemetry.NewProviders(ctx, telemetry.Options{Version: "test"}, telemetry.Pipeline{
		SpanProcessor: sdktrace.NewSimpleSpanProcessor(spans), MetricReader: reader,
		LogProcessor: sdklog.NewSimpleProcessor(logs), ResourceAttributesAdd: add, ResourceAttributes: set,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(ctx) })
	_, span := p.Tracer().Start(ctx, "test")
	span.End()
	var record log.Record
	record.SetBody(attribute.StringValue("test"))
	p.Logger().Emit(ctx, record)
	counter, err := p.Meter().Int64Counter("test.counter")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(ctx, 1)
	var metrics metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &metrics); err != nil {
		t.Fatal(err)
	}
	if len(spans.GetSpans()) != 1 || len(logs.Records()) != 1 {
		t.Fatal("missing exported span or log")
	}
	return spans.GetSpans()[0].Resource, logs.Records()[0].Resource(), metrics.Resource
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Configured resource attribute precedence (R13)
func TestResourceAttributesExportPrecedence(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "base.key=base,keep.key=base,lotan.bead.id=old,lotan.run.id=old")
	add := map[string]string{"base.key": "ignored", "keep.key": "ignored", "add.key": "added", "both.key": "add", "service.instance.id": "add-instance", "lotan.bead.id": "configured-bead"}
	set := map[string]string{"base.key": "set", "both.key": "set", "service.instance.id": "set-instance", "lotan.run.id": "configured-run"}
	traceRes, logRes, metricRes := exportedResources(t, add, set)
	for name, res := range map[string]*resource.Resource{"trace": traceRes, "log": logRes, "metric": metricRes} {
		for k, want := range map[string]string{"base.key": "set", "keep.key": "base", "add.key": "added", "both.key": "set", "service.instance.id": "set-instance", "lotan.run.id": "configured-run"} {
			got, ok := res.Set().Value(attribute.Key(k))
			if !ok || got.AsString() != want {
				t.Errorf("%s %s = %v (%v), want %s", name, k, got, ok, want)
			}
		}
		wantBead := "old"
		if name == "metric" {
			wantBead = "configured-bead"
		}
		got, ok := res.Set().Value("lotan.bead.id")
		if !ok || got.AsString() != wantBead {
			t.Errorf("%s bead = %v (%v), want %s", name, got, ok, wantBead)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Configured resource attributes (R13)
func TestResourceAttributesNoConfigMatchesBaseline(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "base.key=base")
	traceBase, logBase, meterBase := exportedResources(t, nil, nil)
	traceEmpty, logEmpty, meterEmpty := exportedResources(t, map[string]string{}, map[string]string{})
	// The pre-configuration resource consists of env and code attributes.
	env, err := resource.New(context.Background(), resource.WithFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	base, err := resource.Merge(env, resource.NewSchemaless(
		telemetry.AttrServiceName.String("lotan"), telemetry.AttrServiceVersion.String("test"),
		telemetry.AttrLotanVersion.String("test"), telemetry.AttrServiceNamespace.String("lotan"),
		telemetry.AttrComponent.String(telemetry.ComponentCLI),
	))
	if err != nil {
		t.Fatal(err)
	}
	if !base.Equal(traceBase) || base.SchemaURL() != traceBase.SchemaURL() || !base.Equal(logBase) || base.SchemaURL() != logBase.SchemaURL() {
		t.Errorf("unconfigured trace/log resource differs from legacy base")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	meterLegacy := resource.NewSchemaless(
		attribute.String("base.key", "base"),
		telemetry.AttrServiceName.String("lotan"), telemetry.AttrServiceVersion.String("test"),
		telemetry.AttrLotanVersion.String("test"), telemetry.AttrServiceNamespace.String("lotan"),
		telemetry.AttrComponent.String(telemetry.ComponentCLI),
		telemetry.AttrServiceInstanceID.String(host+":"+strconv.Itoa(os.Getpid())),
	)
	for name, got := range map[string]*resource.Resource{"nil": meterBase, "empty": meterEmpty} {
		if !meterLegacy.Equal(got) || meterLegacy.SchemaURL() != got.SchemaURL() {
			t.Errorf("%s config metric resource differs from legacy baseline", name)
		}
	}
	for name, pair := range map[string][2]*resource.Resource{"trace": {traceBase, traceEmpty}, "log": {logBase, logEmpty}, "metric": {meterBase, meterEmpty}} {
		if !pair[0].Equal(pair[1]) || pair[0].SchemaURL() != pair[1].SchemaURL() {
			t.Errorf("%s empty config changed resource: %v vs %v", name, pair[0], pair[1])
		}
	}
	if _, ok := traceBase.Set().Value("service.instance.id"); ok {
		t.Error("trace unexpectedly has instance ID")
	}
	if _, ok := logBase.Set().Value("service.instance.id"); ok {
		t.Error("log unexpectedly has instance ID")
	}
	if _, ok := meterBase.Set().Value("service.instance.id"); !ok {
		t.Error("metric missing instance ID")
	}
}

func TestResourceAttributesAddAfterInstanceID(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "base.key=base")
	trace, logs, metrics := exportedResources(t, map[string]string{"base.key": "replacement", "service.instance.id": "configured"}, nil)
	for name, res := range map[string]*resource.Resource{"trace": trace, "log": logs, "metric": metrics} {
		v, _ := res.Set().Value("base.key")
		if v.AsString() != "base" {
			t.Errorf("%s base key replaced: %v", name, v)
		}
		id, ok := res.Set().Value("service.instance.id")
		if !ok || (name != "metric" && id.AsString() != "configured") || (name == "metric" && id.AsString() == "configured") {
			t.Errorf("%s instance id = %v (%v)", name, id, ok)
		}
	}
}
