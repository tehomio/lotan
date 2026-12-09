package herdrcore

import (
	"strings"

	"github.com/tehomio/lotan/internal/term"
)

// stripMarkers is a copy of naming.StripMarkers (internal/naming/naming.go):
// name with surrounding space trimmed and every trailing marker of markers,
// in its term.ScrubName spelling, removed until none is left. It is copied,
// not imported, so this adapter does not depend on the scheduler's naming
// package; TestStripMarkersCopyMatchesNaming keeps the two identical.
func stripMarkers(name string, markers []string) string {
	known := make([]string, 0, len(markers))
	for _, marker := range markers {
		if scrubbed := term.ScrubName(marker); scrubbed != "" {
			known = append(known, scrubbed)
		}
	}
	stripped := strings.TrimSpace(name)
	if len(known) == 0 {
		return stripped
	}
	changed := true
	for changed {
		changed = false
		for _, marker := range known {
			if strings.HasSuffix(stripped, marker) {
				stripped = strings.TrimSpace(stripped[:len(stripped)-len(marker)])
				changed = true
			}
		}
	}
	return stripped
}
