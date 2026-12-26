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

func TestIncidentInstrumentsAndAllowedAttrs(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	rec := telemetry.NewIncidentRecorder(mp.Meter("test"), nil)
	ctx := context.Background()

	rec.RecordCheck(ctx, "owner/repo", "http-health", "ok", 0.25)
	rec.SetOpenIncidents(ctx, "owner/repo", "sev1", "open", 2)
	rec.RecordRemediation(ctx, "owner/repo", "restart-pod", "succeeded")
	rec.RecordNotification(ctx, "owner/repo", "slack-ops", "sent")
	rec.SetRunnersConnected(ctx, 3)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	type wantSpec struct {
		unit      string
		kind      string
		monotonic bool
	}
	want := map[string]wantSpec{
		telemetry.MetricIncidentChecks:           {unit: "{check}", kind: "sum", monotonic: true},
		telemetry.MetricIncidentCheckDuration:    {unit: "s", kind: "histogram"},
		telemetry.MetricIncidentOpen:             {unit: "{incident}", kind: "gauge"},
		telemetry.MetricIncidentRemediations:     {unit: "{remediation}", kind: "sum", monotonic: true},
		telemetry.MetricIncidentNotifications:    {unit: "{notification}", kind: "sum", monotonic: true},
		telemetry.MetricIncidentRunnersConnected: {unit: "{runner}", kind: "gauge"},
	}

	allowedAttrs := map[attribute.Key]bool{
		telemetry.AttrIncidentRepo:     true,
		telemetry.AttrIncidentCheck:    true,
		telemetry.AttrIncidentPlaybook: true,
		telemetry.AttrIncidentNotifier: true,
		telemetry.AttrIncidentSeverity: true,
		telemetry.AttrIncidentOutcome:  true,
		telemetry.AttrIncidentState:    true,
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
			t.Errorf("%s = %+v, want %+v", name, g, w)
		}
	}
}

func TestIncidentRecorderNilSafe(t *testing.T) {
	var rec *telemetry.IncidentRecorder
	ctx := context.Background()
	rec.RecordCheck(ctx, "owner/repo", "c", "ok", 0.1)
	rec.SetOpenIncidents(ctx, "owner/repo", "sev2", "open", 1)
	rec.RecordRemediation(ctx, "owner/repo", "pb", "ok")
	rec.RecordNotification(ctx, "owner/repo", "n", "ok")
	rec.SetRunnersConnected(ctx, 1)

	if got := telemetry.NewIncidentRecorder(nil, nil); got != nil {
		t.Fatalf("NewIncidentRecorder(nil, nil) = %v, want nil", got)
	}
}

func TestIncidentLabelLimiterOverflowAndPerRepoIsolation(t *testing.T) {
	limiter := telemetry.NewIncidentLabelLimiter()

	// Checks cap: 32 per repo.
	for i := 0; i < telemetry.MaxIncidentChecksPerRepo; i++ {
		name := fmt.Sprintf("check-%02d", i)
		if got := limiter.BoundCheck("owner/repo-a", name); got != name {
			t.Fatalf("check %d: got %q, want %q", i, got, name)
		}
	}
	if got := limiter.BoundCheck("owner/repo-a", "check-overflow"); got != telemetry.IncidentOverflowLabel {
		t.Fatalf("check overflow: got %q, want %q", got, telemetry.IncidentOverflowLabel)
	}
	// Already-seen check remains unbucketed.
	if got := limiter.BoundCheck("owner/repo-a", "check-00"); got != "check-00" {
		t.Fatalf("seen check: got %q, want %q", got, "check-00")
	}
	// Different repo has an independent cap.
	if got := limiter.BoundCheck("owner/repo-b", "check-overflow"); got != "check-overflow" {
		t.Fatalf("repo-b check: got %q, want %q", got, "check-overflow")
	}

	// Notifiers cap: 16 per repo.
	for i := 0; i < telemetry.MaxIncidentNotifiersPerRepo; i++ {
		name := fmt.Sprintf("notifier-%02d", i)
		if got := limiter.BoundNotifier("owner/repo-a", name); got != name {
			t.Fatalf("notifier %d: got %q, want %q", i, got, name)
		}
	}
	if got := limiter.BoundNotifier("owner/repo-a", "notifier-overflow"); got != telemetry.IncidentOverflowLabel {
		t.Fatalf("notifier overflow: got %q, want %q", got, telemetry.IncidentOverflowLabel)
	}
	if got := limiter.BoundNotifier("owner/repo-b", "notifier-overflow"); got != "notifier-overflow" {
		t.Fatalf("repo-b notifier: got %q, want %q", got, "notifier-overflow")
	}
}

func TestIncidentRecorderEmitsOverflowBucket(t *testing.T) {
	cases := []struct {
		name     string
		prefix   string
		capLimit int
		attrKey  attribute.Key
		metrics  []string
		record   func(rec *telemetry.IncidentRecorder, ctx context.Context, repo, item string)
	}{
		{
			name:     "checks",
			prefix:   "check",
			capLimit: telemetry.MaxIncidentChecksPerRepo,
			attrKey:  telemetry.AttrIncidentCheck,
			metrics:  []string{telemetry.MetricIncidentChecks, telemetry.MetricIncidentCheckDuration},
			record: func(rec *telemetry.IncidentRecorder, ctx context.Context, repo, item string) {
				rec.RecordCheck(ctx, repo, item, "ok", 0.1)
			},
		},
		{
			name:     "playbooks",
			prefix:   "playbook",
			capLimit: telemetry.MaxIncidentPlaybooksPerRepo,
			attrKey:  telemetry.AttrIncidentPlaybook,
			metrics:  []string{telemetry.MetricIncidentRemediations},
			record: func(rec *telemetry.IncidentRecorder, ctx context.Context, repo, item string) {
				rec.RecordRemediation(ctx, repo, item, "succeeded")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer func() { _ = mp.Shutdown(context.Background()) }()

			rec := telemetry.NewIncidentRecorder(mp.Meter("test"), nil)
			ctx := context.Background()

			for i := 0; i <= tc.capLimit; i++ {
				tc.record(rec, ctx, "owner/repo-a", fmt.Sprintf("%s-%02d", tc.prefix, i))
			}
			overflowName := fmt.Sprintf("%s-%02d", tc.prefix, tc.capLimit)
			tc.record(rec, ctx, "owner/repo-b", overflowName)

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &rm); err != nil {
				t.Fatalf("Collect: %v", err)
			}

			byMetric := make(map[string][]attribute.Set)
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					_, _, attrSets := inspectAggregation(t, m.Name, m.Data)
					byMetric[m.Name] = attrSets
				}
			}

			for _, metricName := range tc.metrics {
				attrSets, ok := byMetric[metricName]
				if !ok {
					t.Fatalf("missing metric %q", metricName)
				}
				repoA := make(map[string]bool)
				repoB := make(map[string]bool)
				for _, set := range attrSets {
					repoVal, _ := set.Value(telemetry.AttrIncidentRepo)
					itemVal, _ := set.Value(tc.attrKey)
					switch repoVal.AsString() {
					case "owner/repo-a":
						repoA[itemVal.AsString()] = true
					case "owner/repo-b":
						repoB[itemVal.AsString()] = true
					}
				}

				if repoA[overflowName] {
					t.Errorf("%s repo-a emitted unbucketed overflow name %q", metricName, overflowName)
				}
				if !repoA[telemetry.IncidentOverflowLabel] {
					t.Errorf("%s repo-a missing overflow label %q", metricName, telemetry.IncidentOverflowLabel)
				}
				for i := 0; i < tc.capLimit; i++ {
					wantName := fmt.Sprintf("%s-%02d", tc.prefix, i)
					if !repoA[wantName] {
						t.Errorf("%s repo-a missing %q", metricName, wantName)
					}
				}
				if len(repoA) != tc.capLimit+1 {
					t.Errorf("%s repo-a emitted %d distinct %s values, want %d", metricName, len(repoA), tc.attrKey, tc.capLimit+1)
				}
				if !repoB[overflowName] || len(repoB) != 1 {
					t.Errorf("%s repo-b emitted %v, want only %q", metricName, repoB, overflowName)
				}
			}
		})
	}
}
