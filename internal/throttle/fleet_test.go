package throttle

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var fleetNow = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

func fleetObs(pct float64) func() PooledObservation {
	return func() PooledObservation {
		return PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: pct, AnyPct: pct,
			FreshReset: fleetNow.Add(5 * time.Hour), AnyReset: fleetNow.Add(5 * time.Hour), At: fleetNow}
	}
}

func fleetUp() bool { return true }

func newFleet(t *testing.T, anth, codex func() PooledObservation, codexUp func() bool) (*FleetController, *Ledger) {
	t.Helper()
	l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
	return NewFleetController(l, []FleetProvider{
		{Key: "anthropic", Weight: 2, Observe: anth},
		{Key: "openai-codex", Weight: 1, Observe: codex, Discovered: codexUp},
	}, func() time.Time { return fleetNow }, nil), l
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The fleet width is shared by provider weight
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Each provider is capped within its share
func TestFleetControllerSplitsFullWidth(t *testing.T) {
	c, _ := newFleet(t, fleetObs(60), fleetObs(30), fleetUp)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	a, x := d.Providers[0], d.Providers[1]
	if a.Share != 4 || a.Cap != 4 || x.Share != 2 || x.Cap != 2 || d.Cap != 6 || d.Halted {
		t.Fatalf("%+v", d)
	}
	if a.Pct != 60 || x.Pct != 30 || !a.Discovered || !x.Discovered {
		t.Fatalf("pct %+v", d.Providers)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Each provider is capped within its share
func TestFleetControllerRedistributesWithheldWidthOnlyToFullSpeed(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		codexPct             float64
		wantCodex, wantFleet int
	}{
		{"full-speed provider takes the withheld slot", 27, 5, 6},
		{"throttled provider keeps its own cap", 76, 3, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
			c := NewFleetController(l, []FleetProvider{
				{Key: "anthropic", Weight: 1, Observe: fleetObs(83)},
				{Key: "openai-codex", Weight: 2, Observe: fleetObs(tc.codexPct), Discovered: fleetUp},
			}, nil, nil)
			d, err := c.Advance(6)
			if err != nil {
				t.Fatal(err)
			}
			a, x := d.Providers[0], d.Providers[1]
			if d.Halted || a.Share != 2 || a.Cap != 1 || x.Share != 4 || x.Cap != tc.wantCodex || d.Cap != tc.wantFleet {
				t.Fatalf("anthropic=%+v codex=%+v fleet cap=%d halted=%v; want caps 1/%d/%d without halt",
					a, x, d.Cap, d.Halted, tc.wantCodex, tc.wantFleet)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The fleet width is shared by provider weight
func TestFleetControllerHaltedProviderYieldsShare(t *testing.T) {
	c, _ := newFleet(t, fleetObs(10), fleetObs(95), fleetUp)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	a, x := d.Providers[0], d.Providers[1]
	if !x.Halted || x.Share != 0 || x.Cap != 0 || a.Share != 6 || a.Cap != 6 || d.Halted {
		t.Fatalf("%+v", d)
	}
	if x.ForceCap == nil || *x.ForceCap != 0 || a.ForceCap != nil {
		t.Fatalf("force caps %+v", d.Providers)
	}
	if d.Level != LevelHalted || d.Pct != 95 {
		t.Fatalf("fleet level %v pct %v", d.Level, d.Pct)
	}
}

func TestFleetControllerBothHalted(t *testing.T) {
	c, _ := newFleet(t, fleetObs(96), fleetObs(95), fleetUp)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Halted || d.Cap != 0 || !d.Hardening {
		t.Fatalf("%+v", d)
	}
}

func TestFleetControllerUndiscoveredAppendsNothing(t *testing.T) {
	c, l := newFleet(t, fleetObs(10), func() PooledObservation { t.Fatal("observed"); return PooledObservation{} },
		func() bool { return false })
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	x := d.Providers[1]
	if x.Discovered || x.Level != LevelFull || x.Share != 0 || x.Cap != 0 || d.Providers[0].Share != 6 || d.Halted {
		t.Fatalf("%+v", d)
	}
	cs, _ := l.For("openai-codex", "anthropic").Load()
	if cs.Detected {
		t.Fatalf("codex wrote %+v", cs)
	}
}

func TestFleetControllerUndiscoveredIgnoredForHalt(t *testing.T) {
	c, _ := newFleet(t, fleetObs(97), fleetObs(10), func() bool { return false })
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Halted || d.Cap != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestFleetControllerPrimaryNeverAsksDiscovered(t *testing.T) {
	l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
	for _, disc := range []func() bool{nil, func() bool { t.Fatal("called"); return false }} {
		c := NewFleetController(l, []FleetProvider{{Key: "anthropic", Weight: 1, Observe: fleetObs(10), Discovered: disc}}, nil, nil)
		d, err := c.Advance(6)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Providers[0].Discovered || d.Providers[0].Share != 6 || d.Providers[0].Cap != 6 {
			t.Fatalf("%+v", d)
		}
	}
}

func TestFleetControllerPrimaryUnavailableMatchesPooled(t *testing.T) {
	obs := func() PooledObservation { return PooledObservation{Known: true, At: fleetNow} }
	c, _ := newFleet(t, obs, fleetObs(10), fleetUp)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	pl := NewLedger(filepath.Join(t.TempDir(), "p.jsonl"), func() time.Time { return fleetNow })
	want, err := NewPooledController(pl, obs, func() time.Time { return fleetNow }, nil).Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	a := d.Providers[0]
	if a.Level != want.Level || a.Detected != want.Detected || a.Halted != want.Halted || a.Pct != want.Pct {
		t.Fatalf("fleet %+v pooled %+v", a, want)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Hardening and the forced handoff act per provider
func TestFleetControllerHardeningForceCapPerProvider(t *testing.T) {
	c, _ := newFleet(t, fleetObs(10), fleetObs(90), fleetUp)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	x := d.Providers[1]
	want, _ := ForceCapFor(Level90, x.Share)
	if x.ForceCap == nil || *x.ForceCap != want || d.Providers[0].ForceCap != nil || d.ForceCap != nil || !d.Hardening {
		t.Fatalf("%+v want %d", d.Providers, want)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Hardening and the forced handoff act per provider
func TestFleetControllerLegacyLedgerFoldsIntoPrimary(t *testing.T) {
	l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
	if _, _, recs := AdvancePooled(State{}, fleetObs(85)(), 6, fleetNow); true {
		if err := l.Append(recs...); err != nil {
			t.Fatal(err)
		}
	}
	c := NewFleetController(l, []FleetProvider{
		{Key: "anthropic", Weight: 2, Observe: fleetObs(85)},
		{Key: "openai-codex", Weight: 1, Observe: fleetObs(10), Discovered: fleetUp},
	}, func() time.Time { return fleetNow }, nil)
	d, err := c.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].Level != Level80 || d.Providers[1].Level != LevelFull {
		t.Fatalf("%+v", d.Providers)
	}
	st, err := c.State()
	if err != nil || st.Level != Level80 {
		t.Fatalf("state %+v %v", st, err)
	}
	if !reflect.DeepEqual(c.Ledger(), l) {
		t.Fatal("ledger")
	}
}

func TestFleetControllerNotifiesPrefixed(t *testing.T) {
	var got []string
	l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
	c := NewFleetController(l, []FleetProvider{{Key: "anthropic", Weight: 1, Observe: fleetObs(85)}},
		nil, func(s string) { got = append(got, s) })
	d, err := c.Advance(6)
	if err != nil || len(got) == 0 || len(got) != len(d.Transitions) || got[0] != d.Transitions[0] {
		t.Fatalf("%v %v", got, err)
	}
}

func TestFleetControllerUnwritableLedgerErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewLedger(filepath.Join(dir, "f", "l.jsonl"), nil)
	c := NewFleetController(l, []FleetProvider{{Key: "anthropic", Weight: 1, Observe: fleetObs(85)}}, nil, nil)
	if _, err := c.Advance(6); err == nil {
		t.Fatal("want error")
	}
}

func TestFleetControllerJournalsPerProviderShareCapAndHardening(t *testing.T) {
	l := NewLedger(filepath.Join(t.TempDir(), "l.jsonl"), func() time.Time { return fleetNow })
	c := NewFleetController(l, []FleetProvider{
		{Key: "anthropic", Weight: 1, Observe: fleetObs(80)},
		{Key: "google-ai-ultra", Weight: 1, Observe: fleetObs(12), Discovered: fleetUp},
	}, func() time.Time { return fleetNow }, nil)
	d, err := c.Advance(8)
	if err != nil {
		t.Fatal(err)
	}
	a := d.Providers[0]
	if a.Share != 4 || a.Cap != 2 || a.ForceCap == nil || *a.ForceCap != 3 {
		t.Fatalf("anthropic decision = %+v, want share 4 cap 2 force_cap 3", a)
	}
	wantLine := "anthropic: usage throttle: level 80% (80% used) cap 2 of 4, hardening to 3"
	foundLine := false
	for _, line := range d.Transitions {
		if strings.Contains(line, wantLine) {
			foundLine = true
		}
	}
	if !foundLine {
		t.Fatalf("transitions = %q, want %q (not total fleet width 8)", d.Transitions, wantLine)
	}
}
