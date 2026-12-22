package telemetry_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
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

	telemetry.RecordDevOpsEvent(context.Background(), p.Meter(), telemetry.DevOpsEvent{
		Repo:   "owner/repo",
		CIRuns: 1,
	}, nil)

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
		FlakeWasteMin:      2.5,
		RegressionsDetect:  1,
		SelfHealWakes:      1,
	}, limiter)

	f := 0.75
	i := int64(2)
	telemetry.RecordDevOpsSnapshot(context.Background(), meter, telemetry.DevOpsSnapshot{
		Repo:                    "owner/repo",
		Workflow:                "ci",
		Suite:                   "unit",
		CICacheHitRatio:         &f,
		TestFlakeRate:           &f,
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

	wantUnits := map[string]string{
		telemetry.MetricDevOpsCIRunDuration:           "s",
		telemetry.MetricDevOpsCIQueueDuration:         "s",
		telemetry.MetricDevOpsCIRuns:                  "{run}",
		telemetry.MetricDevOpsCIReruns:                "{run}",
		telemetry.MetricDevOpsCICacheHitRatio:         "1",
		telemetry.MetricDevOpsTestSuiteDuration:       "s",
		telemetry.MetricDevOpsTestFlakeRate:           "1",
		telemetry.MetricDevOpsFlakeWaste:              "min",
		telemetry.MetricDevOpsSLOComplianceRatio:      "1",
		telemetry.MetricDevOpsSLOErrorBudgetRemaining: "1",
		telemetry.MetricDevOpsSLOTarget:               "s",
		telemetry.MetricDevOpsRegressionsOpen:         "{regression}",
		telemetry.MetricDevOpsRegressionsDetected:     "{regression}",
		telemetry.MetricDevOpsSelfHealWakes:           "{wake}",
		telemetry.MetricDevOpsSelfHealOpenBeads:       "{bead}",
		telemetry.MetricDevOpsFactoryCIMergeWaitP90:   "s",
		telemetry.MetricDevOpsFactoryBuildWallP90:     "s",
		telemetry.MetricDevOpsFactoryRetryWasteRatio:  "1",
	}

	forbidden := map[string]bool{
		"head_sha":  true,
		"run_id":    true,
		"pr_number": true,
		"bead_id":   true,
		"test_name": true,
	}

	gotUnits := make(map[string]string)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			gotUnits[m.Name] = m.Unit
			checkNoForbiddenAttrs(t, m.Name, m.Data, forbidden)
		}
	}

	if len(gotUnits) != len(wantUnits) {
		t.Fatalf("recorded %d instruments, want %d: got=%v", len(gotUnits), len(wantUnits), gotUnits)
	}
	for name, wantUnit := range wantUnits {
		if got, ok := gotUnits[name]; !ok {
			t.Errorf("missing instrument %q", name)
		} else if got != wantUnit {
			t.Errorf("instrument %q unit = %q, want %q", name, got, wantUnit)
		}
	}
}

func checkNoForbiddenAttrs(t *testing.T, name string, data metricdata.Aggregation, forbidden map[string]bool) {
	t.Helper()
	switch d := data.(type) {
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			for _, kv := range dp.Attributes.ToSlice() {
				if forbidden[string(kv.Key)] {
					t.Errorf("%s carries forbidden attribute %q", name, kv.Key)
				}
			}
		}
	case metricdata.Sum[float64]:
		for _, dp := range d.DataPoints {
			for _, kv := range dp.Attributes.ToSlice() {
				if forbidden[string(kv.Key)] {
					t.Errorf("%s carries forbidden attribute %q", name, kv.Key)
				}
			}
		}
	case metricdata.Gauge[int64]:
		for _, dp := range d.DataPoints {
			for _, kv := range dp.Attributes.ToSlice() {
				if forbidden[string(kv.Key)] {
					t.Errorf("%s carries forbidden attribute %q", name, kv.Key)
				}
			}
		}
	case metricdata.Gauge[float64]:
		for _, dp := range d.DataPoints {
			for _, kv := range dp.Attributes.ToSlice() {
				if forbidden[string(kv.Key)] {
					t.Errorf("%s carries forbidden attribute %q", name, kv.Key)
				}
			}
		}
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			for _, kv := range dp.Attributes.ToSlice() {
				if forbidden[string(kv.Key)] {
					t.Errorf("%s carries forbidden attribute %q", name, kv.Key)
				}
			}
		}
	}
}

func TestDevOpsLabelLimiterOverflow(t *testing.T) {
	l := telemetry.NewDevOpsLabelLimiter()
	for i := range telemetry.MaxDevOpsLabelsPerRepo {
		wf := fmt.Sprintf("wf-%d", i)
		if got := l.Bound("owner/repo", wf); got != wf {
			t.Fatalf("Bound(%q) = %q, want %q", wf, got, wf)
		}
	}
	if got := l.Bound("owner/repo", "wf-overflow"); got != telemetry.DevOpsOverflowLabel {
		t.Fatalf("overflow Bound = %q, want %q", got, telemetry.DevOpsOverflowLabel)
	}
	// Already-seen label still passes.
	if got := l.Bound("owner/repo", "wf-0"); got != "wf-0" {
		t.Fatalf("existing Bound = %q, want wf-0", got)
	}
	// Different repo has its own budget.
	if got := l.Bound("owner/other", "wf-overflow"); got != "wf-overflow" {
		t.Fatalf("other repo Bound = %q, want wf-overflow", got)
	}
}

func TestDevOpsNeverFatalOnNilOrDisabled(t *testing.T) {
	// Nil meter must not panic.
	telemetry.RecordDevOpsEvent(context.Background(), nil, telemetry.DevOpsEvent{Repo: "owner/repo", CIRuns: 1}, nil)
	telemetry.RecordDevOpsSnapshot(context.Background(), nil, telemetry.DevOpsSnapshot{Repo: "owner/repo"}, nil)

	// Disabled providers must not panic.
	p := telemetry.Disabled()
	telemetry.RecordDevOpsEvent(context.Background(), p.Meter(), telemetry.DevOpsEvent{Repo: "owner/repo", CIRuns: 1}, nil)
	telemetry.RecordDevOpsSnapshot(context.Background(), p.Meter(), telemetry.DevOpsSnapshot{Repo: "owner/repo"}, nil)
}
