// Tests for paneprovider.go.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

const codex = "openai-codex"

func anyRoutable(string) bool { return true }

func po(provider string, pct float64, cap int) ProviderOrders {
	return ProviderOrders{Provider: provider, Pct: pct, Cap: cap, Discovered: true}
}

func TestLiveByProviderCountsAndExcludes(t *testing.T) {
	runs := []model.RunState{
		{RunID: "a"}, {RunID: "b", Provider: codex}, {RunID: "c", Provider: codex}, {RunID: "d", Provider: events.ProviderAnthropic},
	}
	got := liveByProvider(runs, "c")
	if got[events.ProviderAnthropic] != 2 || got[codex] != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestPaneProviderNilOrdersIsAnthropic(t *testing.T) {
	if got := choosePaneProvider(nil, nil, anyRoutable); got != events.ProviderAnthropic {
		t.Fatal(got)
	}
	if got := choosePaneProvider(&ThrottleOrders{}, nil, anyRoutable); got != events.ProviderAnthropic {
		t.Fatal(got)
	}
}

func TestPaneProviderLowestPctUnderCap(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 50, 3), po(codex, 20, 3)}}
	if got := choosePaneProvider(o, map[string]int{}, anyRoutable); got != codex {
		t.Fatal(got)
	}
}

func TestPaneProviderTieAnthropicWins(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(codex, 10, 3), po(events.ProviderAnthropic, 10, 3)}}
	if got := choosePaneProvider(o, map[string]int{}, anyRoutable); got != events.ProviderAnthropic {
		t.Fatal(got)
	}
}

func TestPaneProviderTieEarliestAmongOthers(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po("x", 10, 3), po("y", 10, 3)}}
	if got := choosePaneProvider(o, map[string]int{}, anyRoutable); got != "x" {
		t.Fatal(got)
	}
}

func TestPaneProviderSkipsCappedHaltedUnroutable(t *testing.T) {
	halted := po(codex, 1, 3)
	halted.Halted = true
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 90, 1), halted, po("z", 5, 3)}}
	if got := choosePaneProvider(o, map[string]int{"z": 0}, func(p string) bool { return p != "z" }); got != events.ProviderAnthropic {
		t.Fatal(got)
	}
	// anthropic at cap, z routable
	if got := choosePaneProvider(o, map[string]int{events.ProviderAnthropic: 1}, anyRoutable); got != "z" {
		t.Fatal(got)
	}
}

func TestPaneProviderPass2IgnoresCap(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 60, 1), po(codex, 30, 1)}}
	live := map[string]int{events.ProviderAnthropic: 1, codex: 1}
	if got := choosePaneProvider(o, live, anyRoutable); got != codex {
		t.Fatal(got)
	}
}

func TestPaneProviderPass3Anthropic(t *testing.T) {
	und := po(codex, 0, 3)
	und.Discovered = false
	o := &ThrottleOrders{Providers: []ProviderOrders{und}}
	if got := choosePaneProvider(o, nil, anyRoutable); got != events.ProviderAnthropic {
		t.Fatal(got)
	}
}

func TestCrossFamily(t *testing.T) {
	gemini := events.ProviderAntigravityGemini
	for _, p := range []string{events.ProviderAnthropic, gemini} {
		if crossFamily(nil, p) {
			t.Fatalf("%s: nil orders must fail closed (false)", p)
		}
	}
	bothHealthy := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 0, 1), po(codex, 0, 1)}}
	if crossFamily(bothHealthy, events.ProviderAnthropic) {
		t.Fatal("AgyCrossFamily=false must evaluate to false regardless of provider health")
	}
	if !crossFamily(&ThrottleOrders{AgyCrossFamily: true}, events.ProviderAnthropic) {
		t.Fatal("AgyCrossFamily=true must evaluate to true")
	}
	// An antigravity-gemini pane's other family is anthropic.
	if !crossFamily(bothHealthy, gemini) {
		t.Fatal("antigravity-gemini with anthropic discovered and un-halted must be cross-family")
	}
	halted := po(events.ProviderAnthropic, 0, 0)
	halted.Halted = true
	if crossFamily(&ThrottleOrders{AgyCrossFamily: true, Providers: []ProviderOrders{halted, po(gemini, 0, 1)}}, gemini) {
		t.Fatal("antigravity-gemini with anthropic halted must not be cross-family")
	}
}

func TestPaneProviderRouteJournalInto(t *testing.T) {
	d := map[string]any{}
	paneRoute{Provider: codex, CrossFamily: true}.journalInto(d)
	if d[events.RunSpawnedProviderKey] != codex || d[events.RunSpawnedCrossFamilyKey] != true {
		t.Fatal(d)
	}
}
