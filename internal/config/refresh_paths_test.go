package config

import (
	"reflect"
	"testing"
)

// [refresh] paths names the pathspecs eligible for a worker's targeted sync:
// the built-in watch list applies until a layer replaces it, and a replacement
// is the whole list (never merged with the defaults).
//
// @spec-ref: openspec/specs/lotan/configuration/spec.md#`[refresh] paths` scopes targeted worker skill sync
func TestRefreshPathsDefaultToTheAgentFacingFilesAndAreReplacedByALayer(t *testing.T) {
	want := []string{".lotan", ".beads/formulas", "AGENTS.md"}
	if got := mustLoad(t, "").Refresh.Paths; !reflect.DeepEqual([]string(got), want) {
		t.Errorf("default paths = %q, want %q", got, want)
	}

	got := mustLoad(t, "[refresh]\npaths = [\"docs\", \"AGENTS.md\"]\n").Refresh.Paths
	if !reflect.DeepEqual([]string(got), []string{"docs", "AGENTS.md"}) {
		t.Errorf("paths = %q, want the layer's list alone, without the defaults merged in", got)
	}
}
