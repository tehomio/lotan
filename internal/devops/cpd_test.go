package devops_test

import (
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/devops"
)

func sha(i int) string { return fmt.Sprintf("%040x", i+1) }

// series builds a commit-ordered series where value(i) is the level plus a
// deterministic ±1.8s jitter.
func series(kind string, level func(i int) float64, n int) devops.Series {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := devops.Series{Repo: "tehomio/lotan", Kind: kind, Subject: "ci"}
	for i := range n {
		jitter := float64((i*7919)%13-6) * 300
		s.Samples = append(s.Samples, devops.Sample{
			CommitSHA: sha(i),
			RunID:     fmt.Sprintf("run-%d", i),
			Timestamp: t0.Add(time.Duration(i) * time.Hour),
			Value:     level(i) + jitter,
		})
	}
	return s
}

func step(at int, before, after float64) func(int) float64 {
	return func(i int) float64 {
		if i < at {
			return before
		}
		return after
	}
}

func TestStudentTTwoTailedPMatchesReferenceDistribution(t *testing.T) {
	t.Parallel()
	// Exact closed forms: df=1 is Cauchy, df=2 has p = 1 - |t|/sqrt(2+t²).
	for _, tv := range []float64{0.1, 1, 3.3, 25} {
		if got, want := devops.StudentTTwoTailedP(tv, 1), 1-2/math.Pi*math.Atan(tv); math.Abs(got-want) > 1e-12 {
			t.Errorf("df=1 t=%g: p = %.15f, want %.15f", tv, got, want)
		}
		if got, want := devops.StudentTTwoTailedP(tv, 2), 1-tv/math.Sqrt(2+tv*tv); math.Abs(got-want) > 1e-12 {
			t.Errorf("df=2 t=%g: p = %.15f, want %.15f", tv, got, want)
		}
	}
	// Published two-tailed critical values.
	for _, ref := range []struct{ t, df, p float64 }{
		{12.706, 1, 0.05}, {4.303, 2, 0.05}, {4.032, 5, 0.01}, {2.228, 10, 0.05},
		{2.750, 30, 0.01}, {3.646, 17, 0.002}, {1.960, 1e6, 0.05},
	} {
		if got := devops.StudentTTwoTailedP(ref.t, ref.df); math.Abs(got-ref.p) > 2e-4 {
			t.Errorf("t=%g df=%g: p = %.6f, want %.4f", ref.t, ref.df, got, ref.p)
		}
	}
}

func TestWelchTTestMatchesTextbookExample(t *testing.T) {
	t.Parallel()
	// Wikipedia's Welch's t-test example 1: t ≈ 2.46, p ≈ 0.021, with the
	// Welch–Satterthwaite ν = 24.9885 computed independently.
	a := []float64{27.5, 21.0, 19.0, 23.6, 17.0, 17.9, 16.9, 20.1, 21.9, 22.6, 23.1, 19.6, 19.0, 21.7, 21.4}
	b := []float64{27.1, 22.0, 20.8, 23.4, 23.4, 23.5, 25.8, 22.0, 24.8, 20.2, 21.9, 22.1, 22.9, 20.5, 24.4}
	tv, df, p, err := devops.WelchTTest(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(tv-2.4554) > 1e-4 || math.Abs(df-24.9885) > 1e-4 || math.Abs(p-0.021) > 0.001 {
		t.Fatalf("WelchTTest() = t %.4f, df %.4f, p %.5f; want 2.4554, 24.9885, 0.021", tv, df, p)
	}
	if _, _, _, err := devops.WelchTTest(a[:1], b); err == nil {
		t.Fatal("WelchTTest(1 sample) error = nil, want error")
	}
}

func TestDetectRegressionsAttributesStepToFirstBadCommit(t *testing.T) {
	t.Parallel()
	s := series(devops.KindCILatency, step(30, 60_000, 90_000), 50)
	cps, err := devops.DetectRegressions(s, devops.DefaultCPDOptions(devops.KindCILatency))
	if err != nil {
		t.Fatal(err)
	}
	if len(cps) != 1 {
		t.Fatalf("DetectRegressions() = %d change points, want 1: %+v", len(cps), cps)
	}
	cp := cps[0]
	if cp.Index != 30 || cp.FirstBadSHA != sha(30) || cp.LastGoodSHA != sha(29) || cp.FirstBadRunID != "run-30" {
		t.Fatalf("attribution = index %d first_bad %s last_good %s run %s; want 30, %s, %s, run-30",
			cp.Index, cp.FirstBadSHA, cp.LastGoodSHA, cp.FirstBadRunID, sha(30), sha(29))
	}
	if cp.Direction != devops.DirectionIncrease || cp.PValue > 0.005 || cp.DeltaPct < 45 || cp.DeltaPct > 55 {
		t.Fatalf("change point = %+v, want ~+50%% increase with p <= 0.005", cp)
	}
	if cp.Severity != devops.SeverityCritical {
		t.Fatalf("Severity = %q, want critical for a 50%% shift", cp.Severity)
	}
	if want := devops.Fingerprint("tehomio/lotan", devops.KindCILatency, "ci", sha(30)); cp.Fingerprint != want || len(want) != 16 {
		t.Fatalf("Fingerprint = %q, want %q (16 hex chars)", cp.Fingerprint, want)
	}
	again, _ := devops.DetectRegressions(s, devops.DefaultCPDOptions(devops.KindCILatency))
	if !reflect.DeepEqual(again, cps) {
		t.Fatal("DetectRegressions() is not deterministic across calls")
	}
}

func TestDetectRegressionsIgnoresJitterSpikesAndSmallShifts(t *testing.T) {
	t.Parallel()
	opts := devops.DefaultCPDOptions(devops.KindCILatency)
	cases := map[string]devops.Series{
		"steady jitter": series(devops.KindCILatency, step(0, 60_000, 60_000), 50),
		"single spike": series(devops.KindCILatency, func(i int) float64 {
			if i == 25 {
				return 600_000
			}
			return 60_000
		}, 50),
		"below relative delta": series(devops.KindCILatency, step(25, 60_000, 66_000), 50),
		"below absolute delta": series(devops.KindCILatency, step(25, 20_000, 24_000), 50),
		"too few samples":      series(devops.KindCILatency, step(5, 60_000, 120_000), 9),
		"too few after shift":  series(devops.KindCILatency, step(46, 60_000, 120_000), 50),
	}
	for name, s := range cases {
		cps, err := devops.DetectRegressions(s, opts)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(cps) != 0 {
			t.Errorf("%s: DetectRegressions() = %+v, want none", name, cps)
		}
	}
}

func TestDetectChangePointsAttributesRepeatedCommitToPreviousDistinctSHA(t *testing.T) {
	t.Parallel()
	s := series(devops.KindCILatency, step(20, 60_000, 120_000), 40)
	for i := 20; i < 23; i++ { // the first bad commit ran three times
		s.Samples[i].CommitSHA = sha(20)
	}
	s.Samples[19].CommitSHA = sha(20) // and once, fast, just before
	cps, err := devops.DetectRegressions(s, devops.DefaultCPDOptions(devops.KindCILatency))
	if err != nil || len(cps) != 1 {
		t.Fatalf("DetectRegressions() = %+v, %v; want one change point", cps, err)
	}
	if cps[0].FirstBadSHA != sha(20) || cps[0].LastGoodSHA != sha(18) {
		t.Fatalf("attribution = %s..%s, want %s..%s", cps[0].LastGoodSHA, cps[0].FirstBadSHA, sha(18), sha(20))
	}
}

func TestDetectChangePointsFindsCacheHitCollapseAsDecrease(t *testing.T) {
	t.Parallel()
	s := devops.Series{Kind: devops.KindCacheHit, Subject: "ci"}
	for i := range 30 {
		v := 0.9 + float64(i%3)*0.02
		if i >= 15 {
			v = 0.4 + float64(i%3)*0.02
		}
		s.Samples = append(s.Samples, devops.Sample{CommitSHA: sha(i), Value: v})
	}
	cps, err := devops.DetectRegressions(s, devops.DefaultCPDOptions(devops.KindCacheHit))
	if err != nil || len(cps) != 1 || cps[0].Index != 15 || cps[0].Direction != devops.DirectionDecrease {
		t.Fatalf("DetectRegressions() = %+v, %v; want a decrease at 15", cps, err)
	}
}

func TestDetectChangePointsZeroVarianceStepIsConfirmed(t *testing.T) {
	t.Parallel()
	s := devops.Series{Kind: devops.KindCILatency}
	for i := range 20 {
		v := 60_000.0
		if i >= 10 {
			v = 80_000
		}
		s.Samples = append(s.Samples, devops.Sample{CommitSHA: sha(i), Value: v})
	}
	cps, err := devops.DetectRegressions(s, devops.DefaultCPDOptions(devops.KindCILatency))
	if err != nil || len(cps) != 1 || cps[0].Index != 10 || cps[0].PValue != 0 {
		t.Fatalf("DetectRegressions() = %+v, %v; want index 10 with p 0", cps, err)
	}
}

func TestDetectChangePointsHonoursWindow(t *testing.T) {
	t.Parallel()
	// The step at 10 is older than the 50-sample window ending at 99.
	s := series(devops.KindCILatency, step(10, 60_000, 120_000), 100)
	cps, err := devops.DetectChangePoints(s, devops.DefaultCPDOptions(devops.KindCILatency))
	if err != nil || len(cps) != 0 {
		t.Fatalf("DetectChangePoints() = %+v, %v; want none inside the window", cps, err)
	}
}

func TestIsRecoveredAfterDownwardShiftOrHealthyTail(t *testing.T) {
	t.Parallel()
	opts := devops.DefaultCPDOptions(devops.KindCILatency)
	updown := series(devops.KindCILatency, func(i int) float64 {
		if i >= 15 && i < 30 {
			return 90_000
		}
		return 61_000
	}, 45)
	cps, err := devops.DetectChangePoints(updown, opts)
	if err != nil || len(cps) != 2 || !cps[0].Regression || cps[1].Regression {
		t.Fatalf("DetectChangePoints() = %+v, %v; want a regression then a recovery", cps, err)
	}
	// Percentiles come from the adjacent segments, so both sides of the
	// 90s regime report ~90s rather than a value diluted by the 61s regimes.
	for name, p50 := range map[string]float64{"cps[0].AfterP50": cps[0].AfterP50, "cps[1].BeforeP50": cps[1].BeforeP50} {
		if math.Abs(p50-90_000) > 2_000 {
			t.Errorf("%s = %v, want ~90000", name, p50)
		}
	}
	if math.Abs(cps[0].BeforeP50-61_000) > 2_000 || math.Abs(cps[1].AfterP50-61_000) > 2_000 {
		t.Errorf("outer P50s = %v, %v; want ~61000", cps[0].BeforeP50, cps[1].AfterP50)
	}
	open := devops.OpenRegression{FirstBadSHA: cps[0].FirstBadSHA, BeforeValue: cps[0].BeforeMean}
	if ok, err := devops.IsRecovered(open, updown, opts, 0); err != nil || !ok {
		t.Fatalf("IsRecovered(after downward shift) = %v, %v; want true", ok, err)
	}

	still := series(devops.KindCILatency, step(15, 60_000, 90_000), 40)
	open = devops.OpenRegression{FirstBadSHA: sha(15), BeforeValue: 60_000}
	if ok, _ := devops.IsRecovered(open, still, opts, 0); ok {
		t.Fatal("IsRecovered(still regressed) = true, want false")
	}

	// A healthy tail resolves even without a confirmed downward split.
	tail := series(devops.KindCILatency, step(15, 60_000, 90_000), 40)
	for i, v := range []float64{66_500, 67_500, 67_000, 68_000, 66_000} {
		tail.Samples[35+i].Value = v // better than 69s, not within 10% of 60s
	}
	if ok, _ := devops.IsRecovered(open, tail, opts, 70_000); !ok {
		t.Fatal("IsRecovered(healthy tail within SLO) = false, want true")
	}
	if ok, _ := devops.IsRecovered(open, tail, opts, 61_000); ok {
		t.Fatal("IsRecovered(tail above SLO) = true, want false")
	}
}

func TestCPDOptionsValidateRejectsOutOfBounds(t *testing.T) {
	t.Parallel()
	bad := []devops.CPDOptions{
		{WindowSize: 5},
		{WindowSize: 201},
		{MinSegmentSize: 4},
		{MaxPValue: 0.5},
		{MinRelativeDelta: 3},
		{MinAbsoluteDelta: -1},
		{Direction: "sideways"},
		{MaxDepth: 11},
	}
	for _, o := range bad {
		if err := o.Validate(); err == nil {
			t.Errorf("Validate(%+v) = nil, want error", o)
		}
		if _, err := devops.DetectChangePoints(devops.Series{}, o); err == nil {
			t.Errorf("DetectChangePoints(%+v) error = nil, want error", o)
		}
	}
	if err := (devops.CPDOptions{}).Validate(); err != nil {
		t.Errorf("Validate(zero) = %v, want defaults to validate", err)
	}
}
