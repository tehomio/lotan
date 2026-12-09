package herdrcore

import (
	"testing"

	"github.com/tehomio/lotan/internal/naming"
)

func TestStripMarkersCopyMatchesNaming(t *testing.T) {
	cases := []struct {
		in      string
		markers []string
	}{
		{"  Rust  ", nil},
		{"Rust [BLOCKED]", []string{"", ""}},
		{"Rust [BLOCKED]", []string{"[BLOCKED]\x1b"}},
		{"Rust [BLOCKED] [NEEDS INPUT]", []string{"[BLOCKED]", "[NEEDS INPUT]"}},
		{"Rust [NEEDS INPUT][BLOCKED]", []string{"[BLOCKED]", "[NEEDS INPUT]"}},
		{"Rust [BLOCKED] x", []string{"[BLOCKED]"}},
		{"rust [blocked]", []string{"[BLOCKED]"}},
		{"  Rust [BLOCKED]  ", []string{"[BLOCKED]"}},
		{"", []string{"[BLOCKED]"}},
		{"[BLOCKED]", []string{"[BLOCKED]"}},
		{"alpha <m> <m>", []string{"<m>"}},
	}
	for _, c := range cases {
		if got, want := stripMarkers(c.in, c.markers), naming.StripMarkers(c.in, c.markers); got != want {
			t.Errorf("stripMarkers(%q, %q) = %q, naming.StripMarkers = %q", c.in, c.markers, got, want)
		}
	}
}
