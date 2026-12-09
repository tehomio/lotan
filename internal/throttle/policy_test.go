package throttle

import "testing"

func TestLevelOfBoundaries(t *testing.T) {
	cases := []struct {
		pct  float64
		want Level
	}{
		{0, LevelFull}, {74.9, LevelFull}, {75, Level75}, {79.9, Level75}, {80, Level80},
		{89.9, Level80}, {90, Level90}, {94.9, Level90}, {95, LevelHalted}, {100, LevelHalted},
	}
	for _, c := range cases {
		if got := LevelOf(c.pct); got != c.want {
			t.Errorf("LevelOf(%v)=%v want %v", c.pct, got, c.want)
		}
	}
}

// TestNormativeTables reproduces the owner's tables exactly, per usage point.
func TestNormativeTables(t *testing.T) {
	usages := []float64{0, 74.9, 75, 79.9, 80, 89.9, 90, 94.9, 95, 100}
	// per max: caps at levels full,75,80,90,halted
	tables := map[int][5]int{
		6: {6, 4, 3, 2, 0}, 4: {4, 3, 2, 1, 0}, 2: {2, 2, 1, 1, 0}, 1: {1, 1, 1, 1, 0}, 3: {3, 2, 2, 1, 0}, 5: {5, 4, 3, 2, 0}, 7: {7, 5, 4, 2, 0}, 12: {12, 8, 6, 3, 0},
	}
	for max, row := range tables {
		for _, u := range usages {
			want := row[LevelOf(u)]
			if got := Cap(LevelOf(u), max); got != want {
				t.Errorf("max=%d usage=%v: cap %d want %d", max, u, got, want)
			}
		}
	}
	// vacuity guard: the 75% column of max=4 is distinct from floor division.
	if Cap(Level75, 4) != 3 {
		t.Fatal("max=4@75 must be 3")
	}
}

func TestCapDegenerate(t *testing.T) {
	for _, l := range []Level{LevelFull, Level75, Level80, Level90, LevelHalted} {
		if Cap(l, 0) != 0 || Cap(l, -3) != 0 {
			t.Errorf("level %v: max<=0 must cap 0", l)
		}
	}
}

func TestForceCapFor(t *testing.T) {
	cases := []struct {
		l    Level
		max  int
		want int
		has  bool
	}{
		{Level75, 6, 0, false}, {Level80, 6, 4, true}, {Level90, 6, 3, true}, {LevelHalted, 6, 0, true},
		{Level80, 4, 3, true}, {Level90, 4, 2, true}, {LevelFull, 6, 0, false},
	}
	for _, c := range cases {
		got, has := ForceCapFor(c.l, c.max)
		if got != c.want || has != c.has {
			t.Errorf("ForceCapFor(%v,%d)=(%d,%v) want (%d,%v)", c.l, c.max, got, has, c.want, c.has)
		}
	}
}

func TestBindingThreshold(t *testing.T) {
	for _, c := range []struct{ pct, want float64 }{
		{0, ThrottlePct}, {75, ThrottlePct}, {94.9, ThrottlePct}, {95, HaltPct}, {100, HaltPct},
	} {
		if got := BindingThreshold(c.pct); got != c.want {
			t.Errorf("BindingThreshold(%v)=%v want %v", c.pct, got, c.want)
		}
	}
}
