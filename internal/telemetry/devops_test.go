package telemetry_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestDevOpsComponentServerOption(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	p, err := telemetry.NewProviders(context.Background(), telemetry.Options{
		Mode:        telemetry.LongLived,
		ServiceName: "lotan-server",
		Component:   telemetry.ComponentServer,
	}, telemetry.Pipeline{
		MetricReader: reader,
	})
	if err != nil {
		t.Fatalf("NewProviders: %v", err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	gotComp, ok := rm.Resource.Set().Value(telemetry.AttrComponent)
	if !ok || gotComp.AsString() != telemetry.ComponentServer {
		t.Fatalf("lotan.component = %q (ok=%v), want %q", gotComp.AsString(), ok, telemetry.ComponentServer)
	}
}

func TestDevOpsInstrumentsAndUnits(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	meter := mp.Meter("test")
	limiter := telemetry.NewDevOpsLabelLimiter()

	telemetry.RecordDevOpsEvent(context.Background(), meter, telemetry.DevOpsEvent{
		Repo:               "owner/repo",
		Workflow:           "ci",
		Suite:              "unit",
		Outcome:            "success",
		Signal:             "ci_latency",
		CIRunDurationSec:   12.5,
		CIQueueDurationSec: 1.5,
		CIRuns:             1,
		CIReruns:           1,
		TestSuiteDurSec:    8.0,
		RegressionsDetect:  1,
		SelfHealWakes:      1,
	}, limiter)

	f := 0.75
	i := int64(2)
	telemetry.RecordDevOpsSnapshot(context.Background(), meter, telemetry.DevOpsSnapshot{
		Repo:                    "owner/repo",
		Workflow:                "ci",
		Suite:                   "unit",
		SLOKind:                 "ci_wall",
		CICacheHitRatio:         &f,
		TestFlakeRate:           &f,
		FlakeWasteMin:           &f,
		SLOComplianceRatio:      &f,
		SLOErrorBudgetRemaining: &f,
		SLOTargetSec:            &f,
		RegressionsOpen:         &i,
		SelfHealOpenBeads:       &i,
		FactoryCIMergeWaitP90:   &f,
		FactoryBuildWallP90:     &f,
		FactoryRetryWasteRatio:  &f,
	}, limiter)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	type wantSpec struct {
		unit      string
		kind      string
		monotonic bool
	}
	want := map[string]wantSpec{
		telemetry.MetricDevOpsCIRunDuration:           {unit: "s", kind: "histogram"},
		telemetry.MetricDevOpsCIQueueDuration:         {unit: "s", kind: "histogram"},
		telemetry.MetricDevOpsCIRuns:                  {unit: "{run}", kind: "sum", monotonic: true},
		telemetry.MetricDevOpsCIReruns:                {unit: "{run}", kind: "sum", monotonic: true},
		telemetry.MetricDevOpsCICacheHitRatio:         {unit: "1", kind: "gauge"},
		telemetry.MetricDevOpsTestSuiteDuration:       {unit: "s", kind: "histogram"},
		telemetry.MetricDevOpsTestFlakeRate:           {unit: "1", kind: "gauge"},
		telemetry.MetricDevOpsFlakeWaste:              {unit: "min", kind: "gauge"},
		telemetry.MetricDevOpsSLOComplianceRatio:      {unit: "1", kind: "gauge"},
		telemetry.MetricDevOpsSLOErrorBudgetRemaining: {unit: "1", kind: "gauge"},
		telemetry.MetricDevOpsSLOTarget:               {unit: "s", kind: "gauge"},
		telemetry.MetricDevOpsRegressionsOpen:         {unit: "{regression}", kind: "gauge"},
		telemetry.MetricDevOpsRegressionsDetected:     {unit: "{regression}", kind: "sum", monotonic: true},
		telemetry.MetricDevOpsSelfHealWakes:           {unit: "{wake}", kind: "sum", monotonic: true},
		telemetry.MetricDevOpsSelfHealOpenBeads:       {unit: "{bead}", kind: "gauge"},
		telemetry.MetricDevOpsFactoryCIMergeWaitP90:   {unit: "s", kind: "gauge"},
		telemetry.MetricDevOpsFactoryBuildWallP90:     {unit: "s", kind: "gauge"},
		telemetry.MetricDevOpsFactoryRetryWasteRatio:  {unit: "1", kind: "gauge"},
	}

	allowedAttrs := map[attribute.Key]bool{
		telemetry.AttrDevOpsRepo:     true,
		telemetry.AttrDevOpsWorkflow: true,
		telemetry.AttrDevOpsSuite:    true,
		telemetry.AttrDevOpsOutcome:  true,
		telemetry.AttrDevOpsSignal:   true,
		telemetry.AttrDevOpsSLOKind:  true,
	}
	sloGauges := map[string]bool{
		telemetry.MetricDevOpsSLOComplianceRatio:      true,
		telemetry.MetricDevOpsSLOErrorBudgetRemaining: true,
		telemetry.MetricDevOpsSLOTarget:               true,
	}

	got := make(map[string]wantSpec)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			kind, monotonic, attrSets := inspectAggregation(t, m.Name, m.Data)
			got[m.Name] = wantSpec{unit: m.Unit, kind: kind, monotonic: monotonic}
			for _, set := range attrSets {
				for _, kv := range set.ToSlice() {
					if !allowedAttrs[kv.Key] {
						t.Errorf("%s carries disallowed attribute %q", m.Name, kv.Key)
					}
				}
				kind, ok := set.Value(telemetry.AttrDevOpsSLOKind)
				if sloGauges[m.Name] != ok || (ok && kind.AsString() != "ci_wall") {
					t.Errorf("%s slo_kind = %q (present %v), want ci_wall exactly on the slo.* gauges", m.Name, kind.AsString(), ok)
				}
			}
		}
	}

	if len(got) != len(want) {
		t.Fatalf("recorded %d instruments, want %d: got=%v", len(got), len(want), got)
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("missing instrument %q", name)
			continue
		}
		if g != w {
			t.Errorf("instrument %q = %+v, want %+v", name, g, w)
		}
	}
}

func inspectAggregation(t *testing.T, name string, data metricdata.Aggregation) (kind string, monotonic bool, attrSets []attribute.Set) {
	t.Helper()
	switch d := data.(type) {
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			attrSets = append(attrSets, dp.Attributes)
		}
		return "sum", d.IsMonotonic, attrSets
	case metricdata.Sum[float64]:
		for _, dp := range d.DataPoints {
			attrSets = append(attrSets, dp.Attributes)
		}
		return "sum", d.IsMonotonic, attrSets
	case metricdata.Gauge[int64]:
		for _, dp := range d.DataPoints {
			attrSets = append(attrSets, dp.Attributes)
		}
		return "gauge", false, attrSets
	case metricdata.Gauge[float64]:
		for _, dp := range d.DataPoints {
			attrSets = append(attrSets, dp.Attributes)
		}
		return "gauge", false, attrSets
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			attrSets = append(attrSets, dp.Attributes)
		}
		return "histogram", false, attrSets
	default:
		t.Fatalf("unexpected aggregation type %T for %s", data, name)
		return "", false, nil
	}
}

func TestDevOpsLabelLimiterOverflow(t *testing.T) {
	l := telemetry.NewDevOpsLabelLimiter()
	for i := range 32 {
		wf := fmt.Sprintf("wf-%d", i)
		if got := l.BoundWorkflow("owner/repo", wf); got != wf {
			t.Fatalf("BoundWorkflow(%q) = %q, want %q", wf, got, wf)
		}
	}
	if got := l.BoundWorkflow("owner/repo", "wf-overflow"); got != telemetry.DevOpsOverflowLabel {
		t.Fatalf("overflow BoundWorkflow = %q, want %q", got, telemetry.DevOpsOverflowLabel)
	}
	// Already-seen label still passes.
	if got := l.BoundWorkflow("owner/repo", "wf-0"); got != "wf-0" {
		t.Fatalf("existing BoundWorkflow = %q, want wf-0", got)
	}
	// Different repo has its own budget.
	if got := l.BoundWorkflow("owner/other", "wf-overflow"); got != "wf-overflow" {
		t.Fatalf("other repo BoundWorkflow = %q, want wf-overflow", got)
	}
	// Suite budget is independent of workflow budget.
	for i := range 32 {
		suite := fmt.Sprintf("suite-%d", i)
		if got := l.BoundSuite("owner/repo", suite); got != suite {
			t.Fatalf("BoundSuite(%q) = %q, want %q", suite, got, suite)
		}
	}
	if got := l.BoundSuite("owner/repo", "suite-overflow"); got != telemetry.DevOpsOverflowLabel {
		t.Fatalf("overflow BoundSuite = %q, want %q", got, telemetry.DevOpsOverflowLabel)
	}
}

func TestDevOpsNeverFatalOnNilMeter(t *testing.T) {
	// Nil meter must not panic.
	telemetry.RecordDevOpsEvent(context.Background(), nil, telemetry.DevOpsEvent{Repo: "owner/repo", CIRuns: 1}, nil)
	target := 300.0
	telemetry.RecordDevOpsSnapshot(context.Background(), nil, telemetry.DevOpsSnapshot{
		Repo:         "owner/repo",
		SLOTargetSec: &target,
	}, nil)
}
