package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// singleTabPlacer is a placer over the one worker tab id ("" for none), for
// the rows that drive a phase directly on the single-tab layout.
func singleTabPlacer(s *Scheduler, id multiplexer.TabID) *placer {
	p := &placer{s: s, layout: s.Mux.Layout(), counts: map[multiplexer.TabID]int{}}
	if id != "" {
		p.tabs = []multiplexer.TabInfo{{TabID: id}}
	}
	return p
}

// tabSet is the worker-tab slice a phase takes: nil for "", else one tab.
func tabSet(id multiplexer.TabID) []multiplexer.TabInfo {
	if id == "" {
		return nil
	}
	return []multiplexer.TabInfo{{TabID: id}}
}

func TestWorkerTabNumber(t *testing.T) {
	known := []string{"⛔", "❓"}
	cases := []struct {
		name string
		want int
		ok   bool
	}{
		{"Agentic-slaves-1", 1, true},
		{"Agentic-slaves-12", 12, true},
		{"Agentic-slaves-3 ⛔", 3, true},
		{"Agentic-slaves-0", 0, false},
		{"Agentic-slaves-01", 0, false},
		{"Agentic-slaves-x", 0, false},
		{"Agentic-slaves-", 0, false},
		{"Agentic-slaves", 0, false},
		{"Other-slaves-1", 0, false},
		{"Agentic-slaves-1x", 0, false},
	}
	for _, tc := range cases {
		got, ok := workerTabNumber(tc.name, "Agentic-slaves ⛔", known)
		if got != tc.want || ok != tc.ok {
			t.Errorf("workerTabNumber(%q) = %d, %v; want %d, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestInWorkerTab(t *testing.T) {
	tabs := []multiplexer.TabInfo{{TabID: "a"}, {TabID: "b"}}
	if !inWorkerTab(tabs, "b") || inWorkerTab(tabs, "c") || inWorkerTab(tabs, "") {
		t.Errorf("inWorkerTab misreports membership")
	}
	if inWorkerTab([]multiplexer.TabInfo{{TabID: ""}}, "") {
		t.Errorf("the empty id is never in a tab set")
	}
}
