package tracker

import (
	"strings"
	"testing"
)

func TestTransportOutput(t *testing.T) {
	for _, marker := range transportMarkers {
		text := "fatal: " + strings.ToUpper(marker) + " while committing"
		if !TransportOutput(text) {
			t.Errorf("TransportOutput(%q) = false, want true for marker %q", text, marker)
		}
	}
	for _, text := range []string{"already claimed by bob", ""} {
		if TransportOutput(text) {
			t.Errorf("TransportOutput(%q) = true, want false", text)
		}
	}
}
