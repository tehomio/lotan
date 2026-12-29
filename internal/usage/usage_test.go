package usage

import (
	"math"
	"testing"
	"time"
)

func TestEffective(t *testing.T) {
	r5 := time.Date(2026, 1, 1, 5, 0, 0, 0, time.UTC)
	r7 := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		s      Sample
		pct    float64
		reset  time.Time
		wantOK bool
	}{
		{"7d binds", Sample{FiveHour: Window{0, r5, true, false}, SevenDay: Window{95, r7, true, false}}, 95, r7, true},
		{"5d binds", Sample{FiveHour: Window{95, r5, true, false}, SevenDay: Window{15, r7, true, false}}, 95, r5, true},
		{"tie later reset", Sample{FiveHour: Window{50, r5, true, false}, SevenDay: Window{50, r7, true, false}}, 50, r7, true},
		{"tie later reset reversed", Sample{FiveHour: Window{50, r7, true, false}, SevenDay: Window{50, r5, true, false}}, 50, r7, true},
		{"absent window ignored", Sample{FiveHour: Window{99, r5, false, false}, SevenDay: Window{10, r7, true, false}}, 10, r7, true},
		{"none", Sample{}, 0, time.Time{}, false},
	}
	for _, c := range cases {
		pct, reset, ok := c.s.Effective()
		if pct != c.pct || !reset.Equal(c.reset) || ok != c.wantOK {
			t.Errorf("%s: got (%v,%v,%v) want (%v,%v,%v)", c.name, pct, reset, ok, c.pct, c.reset, c.wantOK)
		}
	}
}

func TestClampPct(t *testing.T) {
	for in, want := range map[float64]float64{-5: 0, 0: 0, 50: 50, 100: 100, 250: 100, math.NaN(): 0, math.Inf(1): 0, math.Inf(-1): 0} {
		if got := clampPct(in); got != want {
			t.Errorf("clampPct(%v)=%v want %v", in, got, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The pooled binding reset is the earliest account release
func TestBindingWindowReset(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 5, 0, 0, 0, time.UTC)
	t2 := t1.Add(48 * time.Hour)
	w := func(pct float64, at time.Time) Window { return Window{Utilization: pct, ResetsAt: at, Present: true} }
	cases := []struct {
		name   string
		s      Sample
		want   time.Time
		wantOK bool
	}{
		// The halt binds on BOTH windows: the later reset wins even though
		// the earlier-resetting window has the higher percentage.
		{"both bind, max pct resets first", Sample{FiveHour: w(97, t1), SevenDay: w(95, t2)}, t2, true},
		{"both bind, max pct resets last", Sample{FiveHour: w(95, t2), SevenDay: w(99, t1)}, t2, true},
		// A window below the threshold does not bind, however late it resets.
		{"one binds", Sample{FiveHour: w(96, t1), SevenDay: w(94.9, t2)}, t1, true},
		// No window binds: fall back to the max-percentage window's reset.
		{"none binds", Sample{FiveHour: w(80, t2), SevenDay: w(90, t1)}, t1, true},
		// An absent window never binds, whatever its fields say.
		{"absent window ignored", Sample{FiveHour: w(97, t1), SevenDay: Window{Utilization: 100, ResetsAt: t2}}, t1, true},
		{"none present", Sample{}, time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bw, ok := tc.s.BindingWindow(95)
			got := bw.ResetsAt
			if ok != tc.wantOK || !got.Equal(tc.want) {
				t.Fatalf("BindingWindow reset = %v,%v want %v,%v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// BindingWindow's NominalReset bit follows the binding choice.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The pooled binding reset is the earliest account release
func TestBindingWindowCarriesNominalReset(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 5, 0, 0, 0, time.UTC)
	t2 := t1.Add(48 * time.Hour)
	five := Window{Utilization: 97, ResetsAt: t1, Present: true}
	seven := Window{Utilization: 96, ResetsAt: t2, Present: true, NominalReset: true}
	if w, ok := (Sample{FiveHour: five, SevenDay: seven}).BindingWindow(95); !ok || !w.NominalReset || !w.ResetsAt.Equal(t2) {
		t.Fatalf("both bind: %+v,%v want the nominal 7d window", w, ok)
	}
	seven.Utilization = 10
	if w, ok := (Sample{FiveHour: five, SevenDay: seven}).BindingWindow(95); !ok || w.NominalReset || !w.ResetsAt.Equal(t1) {
		t.Fatalf("5h binds: %+v,%v want the stamped 5h window", w, ok)
	}
	five.Utilization = 5
	if w, ok := (Sample{FiveHour: five, SevenDay: seven}).BindingWindow(95); !ok || !w.NominalReset {
		t.Fatalf("none binds: %+v,%v want the effective (nominal 7d) window", w, ok)
	}
}

func TestSampleCarriedAt(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	observed := now.Add(-2 * time.Hour)
	nominal := now.Add(24 * time.Hour)

	t.Run("present window past reset counts 0", func(t *testing.T) {
		s := Sample{FiveHour: Window{Utilization: 80, ResetsAt: past, Present: true}, ObservedAt: observed}
		got := s.CarriedAt(now)
		if got.FiveHour.Utilization != 0 {
			t.Fatalf("FiveHour.Utilization=%v want 0", got.FiveHour.Utilization)
		}
	})
	t.Run("resets_at equal to now counts 0", func(t *testing.T) {
		s := Sample{SevenDay: Window{Utilization: 60, ResetsAt: now, Present: true}}
		if got := s.CarriedAt(now).SevenDay.Utilization; got != 0 {
			t.Fatalf("SevenDay.Utilization=%v want 0", got)
		}
	})
	t.Run("resets_at after now unchanged", func(t *testing.T) {
		s := Sample{FiveHour: Window{Utilization: 70, ResetsAt: future, Present: true}}
		if got := s.CarriedAt(now).FiveHour.Utilization; got != 70 {
			t.Fatalf("FiveHour.Utilization=%v want 70", got)
		}
	})
	t.Run("zero resets_at unchanged", func(t *testing.T) {
		s := Sample{FiveHour: Window{Utilization: 45, Present: true}}
		if got := s.CarriedAt(now).FiveHour.Utilization; got != 45 {
			t.Fatalf("FiveHour.Utilization=%v want 45", got)
		}
	})
	t.Run("absent window past reset keeps utilization", func(t *testing.T) {
		s := Sample{SevenDay: Window{Utilization: 33, ResetsAt: past, Present: false}}
		if got := s.CarriedAt(now).SevenDay.Utilization; got != 33 {
			t.Fatalf("SevenDay.Utilization=%v want 33", got)
		}
	})
	t.Run("other fields preserved", func(t *testing.T) {
		s := Sample{
			FiveHour:   Window{Utilization: 80, ResetsAt: past, Present: true, NominalReset: true},
			SevenDay:   Window{Utilization: 20, ResetsAt: nominal, Present: true},
			ObservedAt: observed,
		}
		got := s.CarriedAt(now)
		if got.FiveHour.ResetsAt != past || !got.FiveHour.Present || !got.FiveHour.NominalReset {
			t.Errorf("FiveHour fields changed: %+v", got.FiveHour)
		}
		if got.SevenDay.Utilization != 20 || got.SevenDay.ResetsAt != nominal || !got.SevenDay.Present || got.SevenDay.NominalReset {
			t.Errorf("SevenDay fields changed: %+v", got.SevenDay)
		}
		if !got.ObservedAt.Equal(observed) {
			t.Errorf("ObservedAt=%v want %v", got.ObservedAt, observed)
		}
	})
	t.Run("receiver not mutated", func(t *testing.T) {
		s := Sample{FiveHour: Window{Utilization: 80, ResetsAt: past, Present: true}}
		_ = s.CarriedAt(now)
		if s.FiveHour.Utilization != 80 {
			t.Fatalf("receiver mutated: Utilization=%v want 80", s.FiveHour.Utilization)
		}
	})
}
