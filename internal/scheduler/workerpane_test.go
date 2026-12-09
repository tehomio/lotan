package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
)

func TestIsWorkerPane(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cases := []struct {
		name string
		pane multiplexer.PaneInfo
		want bool
	}{
		{"worker tab", multiplexer.PaneInfo{TabName: "Agentic-slaves", IsWorkerCandidate: true}, true},
		{"numbered worker tab", multiplexer.PaneInfo{TabName: "Agentic-slaves-2", IsWorkerCandidate: true}, true},
		{"attention marker ignored", multiplexer.PaneInfo{
			TabName: "Agentic-slaves" + MarkersOf(cfg).NeedsInput, IsWorkerCandidate: true}, true},
		{"another fleet's worker tab", multiplexer.PaneInfo{TabName: "Rust-slaves", IsWorkerCandidate: true}, true},
		{"home tab", multiplexer.PaneInfo{TabName: "Agentic", IsWorkerCandidate: true}, false},
		{"no tab", multiplexer.PaneInfo{TabName: "", IsWorkerCandidate: true}, false},
		{"non-candidate in worker tab", multiplexer.PaneInfo{TabName: "Agentic-slaves"}, false},
		{"leading-zero tab number", multiplexer.PaneInfo{TabName: "Agentic-slaves-01", IsWorkerCandidate: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsWorkerPane(cfg, tc.pane); got != tc.want {
				t.Errorf("IsWorkerPane(%+v) = %v, want %v", tc.pane, got, tc.want)
			}
		})
	}
}

func TestIsOwnWorkerPane(t *testing.T) {
	own := []multiplexer.TabInfo{{TabID: "901"}}
	cases := []struct {
		name string
		tabs []multiplexer.TabInfo
		pane multiplexer.PaneInfo
		want bool
	}{
		{"candidate in a listed tab", own,
			multiplexer.PaneInfo{TabID: "901", TabName: "Agentic-slaves", IsWorkerCandidate: true}, true},
		{"candidate in another fleet's worker tab", own,
			multiplexer.PaneInfo{TabID: "903", TabName: "Rust-slaves", IsWorkerCandidate: true}, false},
		{"non-candidate in a listed tab", own,
			multiplexer.PaneInfo{TabID: "901", TabName: "Agentic-slaves"}, false},
		{"nil tabs", nil,
			multiplexer.PaneInfo{TabID: "901", TabName: "Agentic-slaves", IsWorkerCandidate: true}, false},
		{"empty pane tab id never matches", []multiplexer.TabInfo{{TabID: ""}},
			multiplexer.PaneInfo{TabID: "", TabName: "Agentic-slaves", IsWorkerCandidate: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOwnWorkerPane(tc.tabs, tc.pane); got != tc.want {
				t.Errorf("isOwnWorkerPane(%+v, %+v) = %v, want %v", tc.tabs, tc.pane, got, tc.want)
			}
		})
	}
}
