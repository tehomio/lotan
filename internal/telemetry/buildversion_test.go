package telemetry

import (
	"context"
	"testing"
)

func TestBuildVersionIsTheVersionInstallWasGiven(t *testing.T) {
	const want = "v9.8.7"
	cases := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"telemetry disabled by the SDK switch", func(t *testing.T) { t.Setenv("OTEL_SDK_DISABLED", "true") }},
		{"telemetry disabled by a missing endpoint", func(*testing.T) {}},
		{"telemetry disabled by a configuration error", func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "not a url")
		}},
		{"telemetry exporting", func(t *testing.T) { t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			prev := buildVersion.Load()
			t.Cleanup(func() { buildVersion.Store(prev) })
			buildVersion.Store(nil)
			if got := BuildVersion(); got != "" {
				t.Fatalf("BuildVersion() before Install = %q, want empty", got)
			}
			tc.setup(t)
			p, _ := Install(context.Background(), Options{Mode: ShortLived, Version: want})
			t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
			if got := BuildVersion(); got != want {
				t.Fatalf("BuildVersion() = %q, want %q", got, want)
			}
		})
	}
}
