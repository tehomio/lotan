// Tests that the handoff notice and ledger request use the crossing
// provider's level, not the fleet-wide one.
package scheduler

import (
	"reflect"
	"testing"
)

func providerOrders() ThrottleOrders {
	return ThrottleOrders{Level: "full", Pct: 10, GraceSeconds: 120,
		Providers: []ProviderOrders{
			{Provider: "anthropic", Level: "full", Pct: 10},
			{Provider: "openai-codex", Level: "halted", Pct: 95},
		}}
}

func TestThrottleProviderLevelForFallsBackToFleet(t *testing.T) {
	o := providerOrders()
	for _, prov := range []string{"", "unknown"} {
		if pct, lvl := o.levelFor(prov); pct != 10 || lvl != "full" {
			t.Errorf("levelFor(%q) = %v %q, want fleet 10 full", prov, pct, lvl)
		}
	}
	if pct, lvl := o.levelFor("openai-codex"); pct != 95 || lvl != "halted" {
		t.Errorf("levelFor(codex) = %v %q", pct, lvl)
	}
	empty := ThrottleOrders{Level: "80%", Pct: 83}
	if pct, lvl := empty.levelFor("openai-codex"); pct != 83 || lvl != "80%" {
		t.Errorf("empty Providers levelFor = %v %q", pct, lvl)
	}
}

func TestThrottleProviderTargetUsesItsProviderLevel(t *testing.T) {
	w, led, pane := throttledWorld(t)
	o := providerOrders()
	o.RequestHandoff = []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead, Provider: "openai-codex"}}

	w.tickAs(throttleCtx(o), nil)

	want := HandoffNotice(95, "halted", headlessBead, 120)
	var got []string
	for _, wr := range w.Zellij.Written {
		if wr[0] == pane {
			got = append(got, wr[1])
		}
	}
	if !reflect.DeepEqual(got, []string{want}) {
		t.Fatalf("typed = %q, want [%q]", got, want)
	}
	if !reflect.DeepEqual(led.requestProv, []string{"openai-codex"}) || !reflect.DeepEqual(led.requestPct, []float64{95}) {
		t.Errorf("ledger provider=%v pct=%v", led.requestProv, led.requestPct)
	}
}

func TestThrottleProviderEmptyTargetUsesFleetLevel(t *testing.T) {
	w, led, pane := throttledWorld(t)
	o := providerOrders()
	o.RequestHandoff = []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}

	w.tickAs(throttleCtx(o), nil)

	want := HandoffNotice(10, "full", headlessBead, 120)
	var got []string
	for _, wr := range w.Zellij.Written {
		if wr[0] == pane {
			got = append(got, wr[1])
		}
	}
	if !reflect.DeepEqual(got, []string{want}) {
		t.Fatalf("typed = %q, want [%q]", got, want)
	}
	if !reflect.DeepEqual(led.requestProv, []string{""}) {
		t.Errorf("provider = %v", led.requestProv)
	}
}
