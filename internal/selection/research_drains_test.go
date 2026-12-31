package selection

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research eligibility needs only a registered fleet
func TestResearchSingleFleet(t *testing.T) {
	cfg := config.DefaultSelection()
	good := Candidate{BeadID: "task", Status: "open", Labels: []string{"needs-spec"}}
	for _, tt := range []struct {
		name                  string
		c                     Candidate
		registered            bool
		taken, pending, roots map[string]struct{}
		want                  string
	}{
		{name: "registered without domain", c: good, registered: true},
		{name: "unregistered", c: good, want: "no fleet is registered"},
		{name: "status", c: Candidate{Status: "closed"}, want: researchNotOpenOrBlockedFormat},
		{name: "label", c: Candidate{Status: "open"}, want: researchNoNeedsSpec},
		{name: "molecule", c: Candidate{BeadID: "tevel-mol-abc", Status: "open", Labels: []string{"needs-spec"}}, want: researchMolecule},
		{name: "taken", c: good, taken: set("task"), want: researchHasRun},
		{name: "pending", c: good, pending: set("task"), want: researchPending},
		{name: "root", c: good, roots: set("task"), want: researchHasRoot},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.want
			if tt.name == "status" {
				want = ResearchVeto(tt.c, cfg, nil, nil, nil, nil)
			}
			for _, registered := range []bool{tt.registered, !tt.registered} {
				if tt.name == "registered without domain" || tt.name == "unregistered" {
					registered = tt.registered
				}
				if got := ResearchVetoSingleFleet(tt.c, cfg, registered, tt.taken, tt.pending, tt.roots); got != want {
					t.Fatalf("registered=%v got %q want %q", registered, got, want)
				}
			}
		})
	}
}
