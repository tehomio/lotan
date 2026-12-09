// Selector tests exercise the arm grammar against runs projected by Builder.

package baseline

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

func TestSelectorParseErrors(t *testing.T) {
	for _, tc := range []struct{ input, diagnostic string }{
		{"", "valid keys:"}, {"persona=", "valid keys:"}, {"typo=a", "valid keys:"},
		{"persona=builder,", "valid keys:"}, {"all,origin=manual", "valid keys:"},
		{"origin=ci", "scheduler or manual"}, {"controlled=yes", "true or false"}, {"derived=1", "true or false"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			_, err := ParseSelector(tc.input)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("ParseSelector(%q): got %v, want %q diagnostic", tc.input, err, tc.diagnostic)
			}
		})
	}
}

func TestSelectorFiltersProjectedFingerprint(t *testing.T) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	a := comparisonRecord("a", now)
	a.Fingerprint = runrecord.ComputeFingerprint(runrecord.Components{
		ShacharVersion: comparePtr("v1.2.3"), Harness: &runrecord.Harness{Name: "pi", Version: "1.0"},
		Personas: []runrecord.PersonaRow{
			{Persona: "builder", Provider: "codex", Model: "gpt", Effort: "high", Tier: "capable"},
			{Persona: "reviewer", Provider: "anthropic", Model: "opus", Effort: "low", Tier: "frontier"},
		},
	})
	b := comparisonRecord("b", now)
	b.Origin, b.Controlled, b.Derived = "manual", false, true
	store := comparisonStore(t, a, b)
	for _, tc := range []struct {
		selector string
		want     int
	}{
		{"all", 2}, {"fingerprint=" + a.Fingerprint.Composite12, 1}, {"fingerprint=" + a.Fingerprint.Composite, 1},
		{"shachar_version=v1.2.3,harness=pi,origin=scheduler,controlled=true,derived=false", 1},
		{"origin=manual,controlled=false,derived=true", 1}, {"harness=other", 0},
		{"persona=reviewer,provider=anthropic,model=opus,effort=low,tier=frontier", 1},
		{"persona=builder,model=opus", 0}, {"origin=scheduler,derived=true", 0},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			r := compareFixture(t, store, tc.selector, "all", time.Time{}, time.Time{}, CompareOptions{Now: now, Resamples: 8})
			if r.NA != tc.want || r.NB != 2 {
				t.Errorf("arm counts = %d, %d; want %d, 2", r.NA, r.NB, tc.want)
			}
		})
	}
}
