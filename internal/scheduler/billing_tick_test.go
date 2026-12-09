package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestBillingTickReportsTheConfiguredMode(t *testing.T) {
	for _, row := range []struct {
		name   string
		adjust func(*config.Config)
		want   string
	}{
		{"api", func(c *config.Config) { c.Usage.Mode = config.UsageModeAPI }, config.UsageModeAPI},
		{"default", func(*config.Config) {}, config.UsageModeSubscription},
		{"zero usage", func(c *config.Config) { c.Usage = config.Usage{} }, config.UsageModeSubscription},
	} {
		t.Run(row.name, func(t *testing.T) {
			report := newWorld(t, worldConfig(row.adjust)).tick()
			if report.BillingMode != row.want {
				t.Fatalf("BillingMode = %q, want %q", report.BillingMode, row.want)
			}
			if got := decodeDocument(t, report)["billing_mode"]; got != row.want {
				t.Fatalf("document billing_mode = %v, want %q", got, row.want)
			}
		})
	}
}
