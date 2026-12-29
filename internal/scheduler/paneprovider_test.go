// Tests for paneprovider.go.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"slices"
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

const ultra = events.ProviderGoogleAIUltra

func halt(p ProviderOrders) ProviderOrders {
	p.Halted = true
	return p
}

func TestPaneProviderNoOrdersFallsBackToFirstRoutableAuthKey(t *testing.T) {
	keys := []string{ultra, events.ProviderAnthropic, codex}
	notUltra := func(p string) bool { return p != ultra }
	for name, tc := range map[string]struct {
		orders   *ThrottleOrders
		keys     []string
		routable func(string) bool
		want     string
	}{
		"nil orders, first key routable":   {nil, keys, anyRoutable, ultra},
		"nil orders, first key unroutable": {nil, keys, notUltra, events.ProviderAnthropic},
		"no providers":                     {&ThrottleOrders{}, keys, notUltra, events.ProviderAnthropic},
		"none routable":                    {nil, keys, func(string) bool { return false }, ultra},
		"no keys":                          {nil, nil, anyRoutable, events.ProviderAnthropic},
		"every provider halted": {&ThrottleOrders{Providers: []ProviderOrders{
			halt(po(ultra, 1, 3)), halt(po(events.ProviderAnthropic, 1, 3)), halt(po(codex, 1, 3)),
		}}, keys, notUltra, events.ProviderAnthropic},
	} {
		if got := choosePaneProvider(tc.orders, map[string]int{}, tc.routable, tc.keys).Provider; got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build pane provider is chosen by headroom
func TestPaneProviderLowestPctUnderCap(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 50, 3), po(codex, 20, 3)}}
	if got := choosePaneProvider(o, map[string]int{}, anyRoutable, nil).Provider; got != codex {
		t.Fatal(got)
	}
}

// Ties go to the earliest provider in auth_keys (orders.Providers) order,
// with no provider favoured by name.
func TestPaneProviderTieBreaksInAuthKeysOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		providers []ProviderOrders
		want      string
	}{
		"codex first ties anthropic": {
			[]ProviderOrders{po(codex, 10, 3), po(events.ProviderAnthropic, 10, 3), po(ultra, 10, 3)}, codex,
		},
		"three-way tie, first at cap": {
			[]ProviderOrders{po(ultra, 10, 0), po(codex, 10, 3), po(events.ProviderAnthropic, 10, 3)}, codex,
		},
	} {
		o := &ThrottleOrders{Providers: tc.providers}
		if got := choosePaneProvider(o, map[string]int{}, anyRoutable, nil).Provider; got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestPaneProviderSkipsCappedHaltedUnroutable(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 90, 1), halt(po(codex, 1, 3)), po("z", 5, 3)}}
	if got := choosePaneProvider(o, map[string]int{"z": 0}, func(p string) bool { return p != "z" }, nil).Provider; got != events.ProviderAnthropic {
		t.Fatal(got)
	}
	// anthropic at cap, z routable
	if got := choosePaneProvider(o, map[string]int{events.ProviderAnthropic: 1}, anyRoutable, nil).Provider; got != "z" {
		t.Fatal(got)
	}
}

func TestPaneProviderPass2IgnoresCap(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 60, 1), po(codex, 30, 1)}}
	live := map[string]int{events.ProviderAnthropic: 1, codex: 1}
	if got := choosePaneProvider(o, live, anyRoutable, nil).Provider; got != codex {
		t.Fatal(got)
	}
}

func TestCrossFamilyAnyOtherProviderUp(t *testing.T) {
	undiscovered := po(ultra, 0, 1)
	undiscovered.Discovered = false
	for name, tc := range map[string]struct {
		orders   *ThrottleOrders
		provider string
		want     bool
	}{
		"nil orders":   {nil, events.ProviderAnthropic, false},
		"no providers": {&ThrottleOrders{AgyCrossFamily: true}, events.ProviderAnthropic, false},
		"single provider": {&ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 0, 1)}},
			events.ProviderAnthropic, false},
		"one other halted, another up": {&ThrottleOrders{Providers: []ProviderOrders{
			po(events.ProviderAnthropic, 0, 1), halt(po(codex, 0, 1)), po(ultra, 0, 1),
		}}, events.ProviderAnthropic, true},
		"every other provider halted": {&ThrottleOrders{Providers: []ProviderOrders{
			halt(po(events.ProviderAnthropic, 0, 1)), halt(po(codex, 0, 1)), po(ultra, 0, 1),
		}}, ultra, false},
		"other halted, another undiscovered": {&ThrottleOrders{Providers: []ProviderOrders{
			po(events.ProviderAnthropic, 0, 1), halt(po(codex, 0, 1)), undiscovered,
		}}, events.ProviderAnthropic, false},
		"pane on a halted provider, other up": {&ThrottleOrders{Providers: []ProviderOrders{
			halt(po(events.ProviderAnthropic, 0, 1)), po(codex, 0, 1),
		}}, events.ProviderAnthropic, true},
	} {
		if got := crossFamily(tc.orders, tc.provider, nil); got != tc.want {
			t.Errorf("%s: crossFamily(%s) = %v, want %v", name, tc.provider, got, tc.want)
		}
	}
}

// An unroutable sibling with spare cap is reported, and keeps pass 2 from
// pushing a routable provider past its cap: the choice is deferred. With no
// unroutable spare cap, pass 2 still ignores the cap.
func TestPaneProviderUnroutableSiblingDefersInsteadOfExceedingCap(t *testing.T) {
	notUltra := func(p string) bool { return p != ultra }
	for name, tc := range map[string]struct {
		live     map[string]int
		want     paneChoice
		ultraCap int
	}{
		"routable under cap still wins": {
			live: map[string]int{}, ultraCap: 3,
			want: paneChoice{Provider: events.ProviderAnthropic, Unroutable: []string{ultra}},
		},
		"routable at cap, unroutable spare cap defers": {
			live: map[string]int{events.ProviderAnthropic: 1}, ultraCap: 3,
			want: paneChoice{Unroutable: []string{ultra}, Deferred: true},
		},
		"unroutable at cap too, pass 2 runs": {
			live: map[string]int{events.ProviderAnthropic: 1, ultra: 3}, ultraCap: 3,
			want: paneChoice{Provider: events.ProviderAnthropic, Unroutable: []string{ultra}},
		},
	} {
		o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 60, 1), po(ultra, 5, tc.ultraCap)}}
		got := choosePaneProvider(o, tc.live, notUltra, nil)
		if got.Provider != tc.want.Provider || got.Deferred != tc.want.Deferred || !slices.Equal(got.Unroutable, tc.want.Unroutable) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

// cross_family counts only another provider the binding can route.
func TestCrossFamilyRequiresRoutableSibling(t *testing.T) {
	o := &ThrottleOrders{Providers: []ProviderOrders{po(events.ProviderAnthropic, 0, 1), po(ultra, 0, 1)}}
	if crossFamily(o, events.ProviderAnthropic, func(p string) bool { return p != ultra }) {
		t.Error("crossFamily = true with the only sibling unroutable")
	}
	if !crossFamily(o, events.ProviderAnthropic, anyRoutable) {
		t.Error("crossFamily = false with a routable sibling up")
	}
}

func TestPaneProviderRouteJournalInto(t *testing.T) {
	d := map[string]any{}
	paneRoute{Provider: codex, CrossFamily: true}.journalInto(d)
	if d[events.RunSpawnedProviderKey] != codex || d[events.RunSpawnedCrossFamilyKey] != true {
		t.Fatal(d)
	}
}
