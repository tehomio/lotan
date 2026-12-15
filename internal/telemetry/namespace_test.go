package telemetry_test

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// The namespace decides the custom names on every signal and the service
// identity on the resource; gen_ai.* and outcome are never renamed.
func TestNamespaceNamesEverySignal(t *testing.T) {
	for _, tc := range []struct {
		namespace, prefix, service, version string
	}{
		{"", "tevel.", "shachar", "tevel.shachar.version"},
		{telemetry.NamespaceTevel, "tevel.", "shachar", "tevel.shachar.version"},
		{telemetry.NamespaceLotan, "lotan.", "lotan", "lotan.version"},
	} {
		t.Run("ns="+tc.namespace, func(t *testing.T) {
			t.Setenv("OTEL_SERVICE_NAME", "")
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			ns := tc.namespace
			if ns == "" {
				ns = telemetry.NamespaceTevel
			}
			rec := telemetrytest.InstallWith(t, telemetry.Options{Mode: telemetry.ShortLived, Version: "v1", Namespace: tc.namespace})
			p := rec.Providers
			ctx := context.Background()

			_, span := p.Tracer().Start(ctx, "s", trace.WithAttributes(
				telemetry.AttrWorkflow.String("build"), telemetry.AttrGenAIAgentName.String("a")))
			span.AddEvent("e", trace.WithAttributes(telemetry.AttrRunResult.String("ok")))
			span.End()

			var r log.Record
			r.SetBody(attribute.StringValue("b"))
			r.AddAttributes(telemetry.AttrJournalEvent.String("run.claimed"), telemetry.AttrOutcome.String("ok"))
			p.Logger().Emit(ctx, r)

			c, err := p.Meter().Int64Counter(telemetry.MetricRunRecords)
			if err != nil {
				t.Fatal(err)
			}
			c.Add(ctx, 1, metric.WithAttributes(telemetry.AttrWorkflow.String("build"), telemetry.AttrOutcome.String("ok")))
			h, err := p.Meter().Int64Histogram(telemetry.MetricGenAIClientTokenUsage)
			if err != nil {
				t.Fatal(err)
			}
			h.Record(ctx, 3, metric.WithAttributes(telemetry.AttrGenAITokenType.String("input")))

			s := rec.Spans.GetSpans()[0]
			assertAttrs(t, "span", attribute.NewSet(s.Attributes...), map[string]string{tc.prefix + "workflow": "build", "gen_ai.agent.name": "a"})
			assertAttrs(t, "event", attribute.NewSet(s.Events[0].Attributes...), map[string]string{tc.prefix + "run.result": "ok"})
			assertAttrs(t, "resource", *s.Resource.Set(), map[string]string{
				"service.name": tc.service, "service.namespace": ns, tc.version: "v1", tc.prefix + "component": "cli",
			})

			logs := rec.Logs.Records()
			var logAttrs []attribute.KeyValue
			logs[0].WalkAttributes(func(kv attribute.KeyValue) bool { logAttrs = append(logAttrs, kv); return true })
			assertAttrs(t, "log", attribute.NewSet(logAttrs...), map[string]string{tc.prefix + "journal.event": "run.claimed", "outcome": "ok"})

			got := map[string]attribute.Set{}
			for _, sm := range rec.Collect(t).ScopeMetrics {
				for _, m := range sm.Metrics {
					switch d := m.Data.(type) {
					case metricdata.Sum[int64]:
						got[m.Name] = d.DataPoints[0].Attributes
					case metricdata.Histogram[int64]:
						got[m.Name] = d.DataPoints[0].Attributes
					}
				}
			}
			records, ok := got[tc.prefix+"run.records"]
			if !ok {
				t.Fatalf("metrics = %v, want %srun.records", got, tc.prefix)
			}
			assertAttrs(t, "run.records", records, map[string]string{tc.prefix + "workflow": "build", "outcome": "ok", tc.version: "v1"})
			usage, ok := got["gen_ai.client.token.usage"]
			if !ok {
				t.Fatalf("metrics = %v, want gen_ai.client.token.usage", got)
			}
			assertAttrs(t, "token.usage", usage, map[string]string{"gen_ai.token.type": "input", tc.version: "v1"})
		})
	}
}

// assertAttrs fails unless set holds exactly want's keys and string values,
// apart from keys of the other namespace being absent too.
func assertAttrs(t *testing.T, what string, set attribute.Set, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got, ok := set.Value(attribute.Key(k)); !ok || got.String() != v {
			t.Errorf("%s %s = %q (present %v), want %q; all %v", what, k, got.String(), ok, v, set.ToSlice())
		}
	}
	for _, kv := range set.ToSlice() {
		if _, ok := want[string(kv.Key)]; !ok && (strings.HasPrefix(string(kv.Key), "tevel.") || strings.HasPrefix(string(kv.Key), "lotan.")) {
			t.Errorf("%s carries unexpected %s", what, kv.Key)
		}
	}
}
