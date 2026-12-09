package baseline

import (
	"math"
	"testing"
)

func TestStatsQuantile(t *testing.T) {
	x := []float64{4, 1, 3, 2, 5}
	if Median(x) != 3 || P90(x) != 5 || x[0] != 4 {
		t.Fatal(x)
	}
	if !math.IsNaN(Quantile(nil, .5)) {
		t.Fatal("empty quantile")
	}
}
func TestStatsBootstrap(t *testing.T) {
	a := []float64{1, 2, 3, 4, 5}
	b := []float64{3, 4, 5, 6, 7}
	for _, stat := range []func([]float64) float64{Median, P90} {
		l, h := BootstrapCI(a, stat, 2000, 42)
		l2, h2 := BootstrapCI(a, stat, 2000, 42)
		if l != l2 || h != h2 || l > h {
			t.Fatal(l, h, l2, h2)
		}
		l, h = BootstrapDiffCI(a, b, stat, 2000, 42)
		l2, h2 = BootstrapDiffCI(a, b, stat, 2000, 42)
		if l != l2 || h != h2 || l > h {
			t.Fatal(l, h, l2, h2)
		}
		l, h = BootstrapDiffCI([]float64{1, 1}, []float64{3, 3}, stat, 0, 0)
		if l != 2 || h != 2 {
			t.Fatal(l, h)
		}
	}
}
func TestStatsIntervals(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.0001 }
	l, h := Wilson(0, 20)
	if !near(l, 0) || !near(h, .1611) {
		t.Fatal(l, h)
	}
	l, h = Wilson(10, 20)
	if !near(l, .2993) || !near(h, .7007) {
		t.Fatal(l, h)
	}
	if l, h = Wilson(1, 0); !math.IsNaN(l) || !math.IsNaN(h) {
		t.Fatal(l, h)
	}
	d, l, h, e := NewcombeDiff(0, 20, 0, 20)
	if e != nil || d != 0 || !near(l, -.1611) || !near(h, .1611) {
		t.Fatal(d, l, h, e)
	}
	_, l2, h2, e := NewcombeDiff(0, 100, 0, 100)
	if e != nil || h2-l2 >= h-l {
		t.Fatal(l2, h2, e)
	}
	d, l, h, e = NewcombeDiff(20, 20, 0, 20)
	if e != nil || d != -1 || !near(l, -1) || !near(h, -.7722) {
		t.Fatal(d, l, h, e)
	}
	if _, _, _, e = NewcombeDiff(21, 20, 0, 20); e == nil {
		t.Fatal("invalid counts")
	}
}
func TestStatsVerdict(t *testing.T) {
	if NonInferior(0, .05, .05) != VerdictNonInferior || NonInferior(.06, .1, .05) != VerdictInferior || NonInferior(0, .1, .05) != VerdictInconclusive {
		t.Fatal("verdict")
	}
}
