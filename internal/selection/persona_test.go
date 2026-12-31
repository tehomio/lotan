package selection

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

func TestPersonaFromLabels(t *testing.T) {
	tests := []struct {
		name       string
		labels     []string
		wantName   string
		wantStatus PersonaStatus
	}{
		{name: "nil labels", labels: nil, wantName: "", wantStatus: PersonaNone},
		{name: "no persona label", labels: []string{"auto", "domain:rust"}, wantName: "", wantStatus: PersonaNone},
		{name: "bare persona is not a persona label", labels: []string{"persona"}, wantName: "", wantStatus: PersonaNone},
		// The U+001C stays in the dimension after TrimSpace, so this is NOT a
		// persona label. It is refused as control-bearing instead (see
		// TestPersonaLabelControlBearing).
		{name: "control in dimension is not a persona label", labels: []string{"persona\x1c:mid"}, wantName: "", wantStatus: PersonaNone},
		{name: "one valid persona label", labels: []string{"auto", "persona:mid-engineer"}, wantName: "mid-engineer", wantStatus: PersonaOK},
		{name: "whitespace-padded name", labels: []string{"persona:  junior-engineer \t"}, wantName: "junior-engineer", wantStatus: PersonaOK},
		{name: "dimension is case-insensitive", labels: []string{" PERSONA:mid-engineer "}, wantName: "mid-engineer", wantStatus: PersonaOK},
		{name: "two persona labels", labels: []string{"persona:junior-engineer", "persona:senior-engineer"}, wantName: "", wantStatus: PersonaMultiple},
		{name: "duplicate plus invalid is multiple", labels: []string{"persona:mid-engineer", "persona:Bad Name"}, wantName: "", wantStatus: PersonaMultiple},
		{name: "uppercase name", labels: []string{"persona:Mid-Engineer"}, wantName: "", wantStatus: PersonaInvalid},
		{name: "leading hyphen", labels: []string{"persona:-lead"}, wantName: "", wantStatus: PersonaInvalid},
		{name: "empty name", labels: []string{"persona:"}, wantName: "", wantStatus: PersonaInvalid},
		{name: "path in name", labels: []string{"persona:../mid"}, wantName: "", wantStatus: PersonaInvalid},
		{name: "control in value", labels: []string{"persona:mid\x1c"}, wantName: "", wantStatus: PersonaInvalid},
		// U+0085 is White_Space, so TrimSpace strips it from the dimension and
		// this IS a persona label; it is control-bearing.
		{name: "U+0085 in dimension is control-bearing persona", labels: []string{"persona\u0085:mid"}, wantName: "", wantStatus: PersonaInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotStatus := PersonaFromLabels(tt.labels)
			if gotName != tt.wantName || gotStatus != tt.wantStatus {
				t.Fatalf("PersonaFromLabels(%q) = (%q, %q), want (%q, %q)",
					tt.labels, gotName, gotStatus, tt.wantName, tt.wantStatus)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Persona labels are data labels
func TestPersonaLabelIsData(t *testing.T) {
	t.Run("tokens", func(t *testing.T) {
		for _, l := range []string{
			"persona:mid-engineer", "persona:auto", "persona:no-auto",
			"persona:needs-spec", "persona:secrets", "persona:deploy", " Persona : x ",
		} {
			if got := LabelTokens(l); len(got) != 0 {
				t.Errorf("LabelTokens(%q) = %v, want empty", l, got)
			}
		}
		if got, want := LabelTokens("persona"), (map[string]struct{}{"persona": {}}); !reflect.DeepEqual(got, want) {
			t.Errorf("LabelTokens(%q) = %v, want %v", "persona", got, want)
		}
		if got, want := LabelTokens("mode:degraded"), set("mode:degraded", "mode", "degraded"); !reflect.DeepEqual(got, want) {
			t.Errorf("LabelTokens(%q) = %v, want %v", "mode:degraded", got, want)
		}
		// Pinned on purpose: not a persona label, so its tokens are unchanged.
		if got, want := LabelTokens("persona\x1c:mid"), set("persona\x1c:mid", "persona\x1c", "mid"); !reflect.DeepEqual(got, want) {
			t.Errorf("LabelTokens(%q) = %v, want %v", "persona\x1c:mid", got, want)
		}
	})

	t.Run("focused admission", func(t *testing.T) {
		f := scope([]string{"tevel-a1"})
		for _, p := range []string{"persona:mid-engineer", "persona:no-auto", "persona:blocked", "persona:needs-spec"} {
			if got := FocusVeto(ParseBead(bead("tevel-a1", withLabels(p))), f); got != "" {
				t.Errorf("%s: %s", p, got)
			}
		}
	})

	t.Run("ranking", func(t *testing.T) {
		batch := func(aLabels, cLabels []string) []Candidate {
			return parseBeads([]beads.Record{
				bead("tevel-a", withLabels(aLabels...), withPriority(2), withCreatedAt("2026-01-01")),
				bead("tevel-b", withPriority(1), withCreatedAt("2026-02-01")),
				bead("tevel-c", withLabels(cLabels...), withPriority(1), withCreatedAt("2026-01-01")),
			})
		}
		a := selectFocused(batch([]string{"auto"}, []string{"auto"}), focusOn(scope([]string{"tevel-a", "tevel-b", "tevel-c"})), set(), set())
		b := selectFocused(batch([]string{"auto", "persona:junior-engineer"}, []string{"auto", "persona:senior-engineer"}),
			focusOn(scope([]string{"tevel-a", "tevel-b", "tevel-c"})), set(), set())
		wantIDs := []string{"tevel-c", "tevel-b", "tevel-a"}
		if got := beadIDs(a.Candidates); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("batch A ids = %v, want %v", got, wantIDs)
		}
		if got := beadIDs(b.Candidates); !reflect.DeepEqual(got, wantIDs) {
			t.Errorf("batch B ids = %v, want %v", got, wantIDs)
		}
		if !reflect.DeepEqual(a.Rejections, b.Rejections) {
			t.Errorf("rejections differ: A=%v B=%v", a.Rejections, b.Rejections)
		}
	})

	t.Run("consent", func(t *testing.T) {
		f := FocusScope{Epic: "e", Members: set("x")}
		if f.NeedsConsent(ParseBead(bead("x", withLabels("persona:no-auto")))) {
			t.Errorf("persona:no-auto needs consent, want none")
		}
		if !f.NeedsConsent(ParseBead(bead("x", withLabels("no-auto")))) {
			t.Errorf("no-auto does not need consent, want it to (control case)")
		}
	})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Persona labels are data labels
func TestPersonaLabelControlBearing(t *testing.T) {
	for _, l := range []string{"persona:mid\x1c", "persona\u0085:mid", "persona\x1c:mid"} {
		t.Run(fmt.Sprintf("%q", l), func(t *testing.T) {
			if got, want := ControlBearingLabels([]string{"auto", l}), []string{l}; !reflect.DeepEqual(got, want) {
				t.Errorf("ControlBearingLabels = %q, want %q", got, want)
			}
		})
	}
}
