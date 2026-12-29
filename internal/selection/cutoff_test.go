package selection

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

func ptr[T any](v T) *T { return &v }

func cutoffConfig(level int) config.Selection {
	return defaultSelection(func(c *config.Selection) {
		c.RequireDomain = true
		c.MaxPriority = level
	})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A fleet may carry its own priority cutoff
func TestFocusWaivesTheFleetCutoff(t *testing.T) {
	batch := []beads.Record{bead("tevel-f1", withPriority(3), withDomain("infra"), withParent("tevel-e1"))}
	opts := Options{Domain: "infra", MaxPriority: ptr(0), Focuses: focusOn(scope([]string{"tevel-f1"}))}
	got := Select(batch, cutoffConfig(4), opts)
	if ids := candidateIDs(got.Candidates); len(ids) != 1 || ids[0] != "tevel-f1" {
		t.Fatalf("focused got %+v, want tevel-f1", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A fleet may carry its own priority cutoff
func TestEffectiveCutoffPrefersAFleetsOwnLevel(t *testing.T) {
	global := GlobalCutoff(cutoffConfig(3))
	tests := []struct {
		name   string
		domain string
		own    *int
		want   Cutoff
		isOwn  bool
	}{
		{"no own level is the global cutoff", "infra", nil, Cutoff{Level: 3}, false},
		{"own level names the fleet", "infra", ptr(0), Cutoff{Level: 0, Domain: "infra"}, true},
		{"own level looser than global still wins", "infra", ptr(4), Cutoff{Level: 4, Domain: "infra"}, true},
		{"own level without a domain keeps the global wording", "", ptr(1), Cutoff{Level: 1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EffectiveCutoff(global, tt.domain, tt.own)
			if got != tt.want || got.Own() != tt.isOwn {
				t.Fatalf("EffectiveCutoff = %+v (own %v), want %+v (own %v)", got, got.Own(), tt.want, tt.isOwn)
			}
		})
	}
}
