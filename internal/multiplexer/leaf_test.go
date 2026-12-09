package multiplexer_test

import (
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
)

func TestStripMarkersMatchesNaming(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		markers []string
	}{
		{"nil markers", "  Rust  ", nil},
		{"empty markers", "Rust [BLOCKED]", []string{"", ""}},
		{"scrub-only match", "Rust [BLOCKED]", []string{"[BLOCKED]\x1b"}},
		{"stacked", "Rust [BLOCKED] [NEEDS INPUT]", []string{"[BLOCKED]", "[NEEDS INPUT]"}},
		{"middle", "Rust [BLOCKED] x", []string{"[BLOCKED]"}},
		{"case", "rust [blocked]", []string{"[BLOCKED]"}},
		{"whitespace", "  Rust [BLOCKED]  ", []string{"[BLOCKED]"}},
		{"empty name", "", []string{"[BLOCKED]"}},
		{"only marker", "[BLOCKED]", []string{"[BLOCKED]"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := multiplexer.StripMarkersForTest(c.in, c.markers)
			want := naming.StripMarkers(c.in, c.markers)
			if got != want {
				t.Errorf("stripMarkers = %q, naming.StripMarkers = %q", got, want)
			}
		})
	}
}
