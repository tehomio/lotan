package harness

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Selection is the harness a run launches: the listed harness name, its
// Adapter and its agent argvs.
type Selection struct {
	Harness  string
	Adapter  Adapter
	Commands config.WorkerProfile
}

// Select picks the first harness in w's ordered list that can serve provider
// and, when required is non-empty, is one of the required harnesses
// (case-insensitive). An empty provider matches any harness. required is the
// bead's harness requirement list: callers pass
// hubdispatch.RequirementsOf(labels).Harnesses (internal/harness does not
// import hubdispatch). It returns an error naming the provider, the
// configured harnesses and the required set when none matches.
func Select(w config.Worker, provider string, required []string) (Selection, error) {
	ctx := context.Background()
	harnesses := w.HarnessList()
	reason := "provider_headroom"
	if len(required) > 0 {
		reason = "required_harness"
	}
	for i, h := range harnesses {
		if provider != "" && !config.ProviderHarnessCompatible(provider, h) {
			continue
		}
		if len(required) > 0 && !slices.ContainsFunc(required, func(r string) bool { return strings.EqualFold(r, h) }) {
			continue
		}
		a, err := For(h)
		if err != nil {
			telemetry.RecordHarnessSelection(ctx, telemetry.Current().Meter(), telemetry.HarnessSelectionEvent{
				Harness:  h,
				Provider: provider,
				Outcome:  "failed",
				Reason:   "config",
			})
			audit.Record(ctx, audit.Event{
				Category: audit.CategoryHarness,
				Action:   "harness.select",
				Outcome:  audit.OutcomeFailed,
				Harness:  h,
				Provider: provider,
				Reason:   "config",
				Detail:   err.Error(),
			})
			return Selection{}, err
		}
		telemetry.RecordHarnessSelection(ctx, telemetry.Current().Meter(), telemetry.HarnessSelectionEvent{
			Harness:  h,
			Provider: provider,
			Outcome:  "selected",
			Reason:   reason,
		})
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryHarness,
			Action:   "harness.select",
			Outcome:  audit.OutcomeOK,
			Harness:  h,
			Provider: provider,
			Reason:   reason,
		})
		if i > 0 && len(harnesses) > 0 {
			telemetry.RecordHarnessFailover(ctx, telemetry.Current().Meter(), telemetry.HarnessFailoverEvent{
				FromHarness: harnesses[0],
				ToHarness:   h,
				Provider:    provider,
				Reason:      reason,
			})
			audit.Record(ctx, audit.Event{
				Category: audit.CategoryHarness,
				Action:   "harness.failover",
				Outcome:  audit.OutcomeOK,
				Harness:  h,
				Provider: provider,
				Reason:   reason,
				Fields: map[string]any{
					"from_harness": harnesses[0],
					"to_harness":   h,
				},
			})
		}
		return Selection{Harness: h, Adapter: a, Commands: w.CommandsFor(h)}, nil
	}
	telemetry.RecordHarnessSelection(ctx, telemetry.Current().Meter(), telemetry.HarnessSelectionEvent{
		Harness:  "none",
		Provider: provider,
		Outcome:  "failed",
		Reason:   "no_compatible_harness",
	})
	audit.Record(ctx, audit.Event{
		Category: audit.CategoryHarness,
		Action:   "harness.select",
		Outcome:  audit.OutcomeDenied,
		Provider: provider,
		Reason:   "no_compatible_harness",
		Fields: map[string]any{
			"configured_harnesses": harnesses,
			"required_harnesses":   required,
		},
	})
	return Selection{}, fmt.Errorf("harness: no configured harness serves provider %q (configured harnesses %v, required harnesses %v)", provider, harnesses, required)
}
