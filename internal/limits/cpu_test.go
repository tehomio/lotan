package limits

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func rangeInts(lo, hi int) []int {
	out := make([]int, 0, hi-lo)
	for i := lo; i < hi; i++ {
		out = append(out, i)
	}
	return out
}

func TestCpuPoolReservesTheLowCpus(t *testing.T) {
	pool, effective := CpuPool(rangeInts(0, 32), 2)

	if !slices.Equal(pool, rangeInts(2, 32)) {
		t.Errorf("pool = %v, want 2..31", pool)
	}
	if effective != 2 {
		t.Errorf("effective = %d, want 2", effective)
	}
}

// TestCpuPoolClampsAReserveThatWouldEmptyTheMask
//
// The clamp is what keeps at least one CPU in the pool. An empty mask is EINVAL
// from the kernel — proven for real, under both uids, by
// TestSetAffinityRefusesAnEmptyMaskUnderAnyUID in seams_linux_test.go — so
// without the clamp a reserve set too high kills every spawn on a small
// machine.
func TestCpuPoolClampsAReserveThatWouldEmptyTheMask(t *testing.T) {
	pool, effective := CpuPool([]int{0, 1}, 5)

	if len(pool) != 1 {
		t.Errorf("pool = %v, want exactly one CPU", pool)
	}
	if effective != 1 {
		t.Errorf("effective = %d, want 1", effective)
	}
}

func TestCpuPoolEdgeSizes(t *testing.T) {
	for _, tc := range []struct {
		available []int
		reserve   int
		wantPool  []int
		wantEff   int
	}{
		{[]int{0}, 0, []int{0}, 0},
		{[]int{0}, 1, []int{0}, 0},
		{[]int{}, 2, nil, 0},
		{nil, 0, nil, 0},
		// A NEGATIVE reserve must clamp UP to 0, not index backwards:
		// dropping the floor would panic here rather than misbehave quietly.
		{[]int{0, 1, 2}, -3, []int{0, 1, 2}, 0},
	} {
		pool, effective := CpuPool(tc.available, tc.reserve)
		if !slices.Equal(pool, tc.wantPool) {
			t.Errorf("CpuPool(%v, %d) pool = %v, want %v", tc.available, tc.reserve, pool, tc.wantPool)
		}
		if effective != tc.wantEff {
			t.Errorf("CpuPool(%v, %d) effective = %d, want %d", tc.available, tc.reserve, effective, tc.wantEff)
		}
	}
}

// TestCpuPoolSortsAndDedupes pins the sorted(set(...)) half directly: an
// unsorted, duplicated input is what sched_getaffinity's own result looks like
// once a caller has merged sets, and every downstream number (the pool, the
// clamp, the "N of M" count) is wrong if it survives.
func TestCpuPoolSortsAndDedupes(t *testing.T) {
	pool, effective := CpuPool([]int{5, 1, 5, 0, 1}, 1)

	if !slices.Equal(pool, []int{1, 5}) {
		t.Errorf("pool = %v, want [1 5]", pool)
	}
	if effective != 1 {
		t.Errorf("effective = %d, want 1", effective)
	}
}

// TestCpuPoolDoesNotMutateItsInput pins that the caller's slice survives the
// sort. Platform.OnlineCPUs hands back a slice a caller may well keep, and an
// implementation that sorts in place would silently reorder its caller's data.
func TestCpuPoolDoesNotMutateItsInput(t *testing.T) {
	available := []int{5, 1, 0}

	CpuPool(available, 1)

	if !slices.Equal(available, []int{5, 1, 0}) {
		t.Fatalf("CpuPool sorted its caller's slice in place: %v", available)
	}
}

func TestDescribeCpusRendersCompactRanges(t *testing.T) {
	for _, tc := range []struct {
		cpus []int
		want string
	}{
		{rangeInts(4, 32), "4-31"},
		{[]int{0, 2, 4}, "0,2,4"},
		{[]int{6}, "6"},
		{nil, ""},
		// A two-wide run is a range, not a pair — the boundary between the
		// two renderings.
		{[]int{0, 1}, "0-1"},
		{[]int{0, 1, 2, 5, 7, 8}, "0-2,5,7-8"},
	} {
		if got := DescribeCpus(tc.cpus); got != tc.want {
			t.Errorf("DescribeCpus(%v) = %q, want %q", tc.cpus, got, tc.want)
		}
	}
}

func TestApplyCPUCallsSetAffinityAndSetNiceAndNamesBoth(t *testing.T) {
	var affinityCalls [][]int
	var niceCalls []int

	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 8), nil }
	platform.SetAffinity = func(cpus []int) error {
		affinityCalls = append(affinityCalls, slices.Clone(cpus))
		return nil
	}
	platform.SetNice = func(n int) (int, error) {
		niceCalls = append(niceCalls, n)
		return n, nil // a fresh process's first call: nice returns the increment itself
	}

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 2, Nice: 5}, &platform)

	if !reflect.DeepEqual(affinityCalls, [][]int{{2, 3, 4, 5, 6, 7}}) {
		t.Errorf("affinity calls = %v, want [[2 3 4 5 6 7]]", affinityCalls)
	}
	if !slices.Equal(niceCalls, []int{5}) {
		t.Errorf("nice calls = %v, want [5]", niceCalls)
	}
	assertAny(t, plan.Applied, "cpu.affinity")
	assertAny(t, plan.Applied, "cpu.nice=5")
}

// TestApplyCPUJournalsTheAffinityCountsAgainstTheOnlineSet pins the "(N of M)"
// half of the applied line: N counts the POOL and M the ONLINE set, so a
// transcription that used one for both would read as "6 of 6" for a machine
// that gave up two cores to the reserve.
func TestApplyCPUJournalsTheAffinityCountsAgainstTheOnlineSet(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 8), nil }

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 2}, &platform)

	if want := "cpu.affinity=2-7 (6 of 8)"; !slices.Contains(plan.Applied, want) {
		t.Fatalf("applied = %v, want an entry %q", plan.Applied, want)
	}
}

// TestApplyCPUNiceIsAnIncrementAndCompounds is acceptance criterion 5's first
// half at the Apply level: two consecutive apply calls with the SAME increment
// must journal two DIFFERENT absolute values.
//
// The seam here models the real one — it accumulates — so an implementation that journals
// the increment argument instead of the return value reads "cpu.nice=5" twice
// and fails on the second assertion. Nothing about this test needs privilege:
// the accumulation lives in the fake.
func TestApplyCPUNiceIsAnIncrementAndCompounds(t *testing.T) {
	current := 0
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	platform.SetNice = func(increment int) (int, error) {
		current += increment
		return current, nil
	}

	first := Apply(ApplyOptions{CPU: true, Nice: 5}, &platform)
	second := Apply(ApplyOptions{CPU: true, Nice: 5}, &platform)

	assertAny(t, first.Applied, "cpu.nice=5")
	assertAny(t, second.Applied, "cpu.nice=10")
	assertNone(t, second.Applied, "cpu.nice=5")
}

// TestApplyCPUSkipsTheNiceSeamEntirelyForAZeroIncrement pins the
// `nice != 0` guard. Calling the seam with 0 would be harmless on the fake
// and a real (if idempotent) syscall in production, but it would also put a
// "cpu.nice=0" line in the journal for a caller that never asked for one.
func TestApplyCPUSkipsTheNiceSeamEntirelyForAZeroIncrement(t *testing.T) {
	called := false
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	platform.SetNice = func(int) (int, error) { called = true; return 0, nil }

	plan := Apply(ApplyOptions{CPU: true, Nice: 0}, &platform)

	if called {
		t.Error("SetNice was called for a zero increment")
	}
	assertNone(t, plan.Applied, "cpu.nice")
}

func TestApplyCPUSurvivesAFailingSetAffinity(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	platform.SetAffinity = func([]int) error { return errors.New("nope") }

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 1}, &platform)

	assertAny(t, plan.Dropped, "affinity")
	if len(plan.ArgvPrefix) != 0 {
		t.Errorf("argv prefix = %v, want empty", plan.ArgvPrefix)
	}
	// A failed affinity is DROPPED, never applied and never unknown: the seam
	// observed the refusal. Folding it into unknown is the defect this whole
	// package's trichotomy exists to prevent.
	assertNone(t, plan.Applied, "cpu.affinity")
	if len(plan.Unknown) != 0 {
		t.Errorf("unknown = %v, want empty", plan.Unknown)
	}
}

// TestApplyCPUStillNicesAfterAFailedAffinity pins that the two Layer-1 knobs are
// independent: an affinity failure falls THROUGH to the nice block. An
// implementation that returned early would silently stop nicing on any machine
// where affinity is unavailable.
func TestApplyCPUStillNicesAfterAFailedAffinity(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	platform.SetAffinity = func([]int) error { return errors.New("nope") }
	platform.SetNice = func(n int) (int, error) { return n, nil }

	plan := Apply(ApplyOptions{CPU: true, Nice: 5}, &platform)

	assertAny(t, plan.Dropped, "cpu.affinity")
	assertAny(t, plan.Applied, "cpu.nice=5")
}

// TestApplySurvivesArbitraryFailuresFromEveryInjectedCPUSeam pins that
// Apply never fails, even when a downstream-injected Platform returns an error
// of any kind. OnlineCPUs, SetAffinity and SetNice are exercised here; the
// probe's Which guard is proven separately (see scope_test.go). The
// "arbitrary" half is carried by the type system rather than by the test:
// every seam returns error, so there is no other shape to fail with.
func TestApplySurvivesArbitraryFailuresFromEveryInjectedCPUSeam(t *testing.T) {
	onlineFails, _ := fakePlatform()
	onlineFails.OnlineCPUs = func() ([]int, error) { return nil, errors.New("boom") }
	assertAny(t, Apply(ApplyOptions{CPU: true, ReserveCores: 1}, &onlineFails).Dropped, "cpu.affinity")

	affinityFails, _ := fakePlatform()
	affinityFails.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	affinityFails.SetAffinity = func([]int) error { return errors.New("no room") }
	assertAny(t, Apply(ApplyOptions{CPU: true, ReserveCores: 1}, &affinityFails).Dropped, "cpu.affinity")

	niceFails, _ := fakePlatform()
	niceFails.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 4), nil }
	niceFails.SetNice = func(int) (int, error) { return 0, errors.New("boom") }
	nicePlan := Apply(ApplyOptions{CPU: true, Nice: 5}, &niceFails)
	assertAny(t, nicePlan.Dropped, "cpu.nice")
	// A failed nice is a measurement that never happened: it must not also
	// land a cpu.nice= line in applied, which is the false-quiet mirror of
	// journalling the increment.
	assertNone(t, nicePlan.Applied, "cpu.nice=")
}

func TestApplyCPUReportsTheClampWhenItFires(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return []int{0, 1}, nil }

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 5}, &platform)

	assertAny(t, plan.Applied, "clamped from 5 to 1")
}

// TestApplyCPUDoesNotReportAClampThatDidNotFire is the other side of the same
// branch — `effective != reserveCores` — because a test that only
// ever asserts the line is PRESENT waves through an implementation that emits
// it unconditionally, and "cpu.reserve clamped from 2 to 2" in the journal is
// a false alarm an operator would act on.
func TestApplyCPUDoesNotReportAClampThatDidNotFire(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return rangeInts(0, 8), nil }

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 2}, &platform)

	assertNone(t, plan.Applied, "clamped")
}

func TestApplyCPUWithNoUsableCpusDropsWithoutCallingAffinity(t *testing.T) {
	called := false
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return nil, nil }
	platform.SetAffinity = func([]int) error { called = true; return nil }

	plan := Apply(ApplyOptions{CPU: true, ReserveCores: 1}, &platform)

	if called {
		t.Error("SetAffinity was called with an empty pool — the exact EINVAL the guard exists to avoid")
	}
	assertAny(t, plan.Dropped, "no usable CPUs")
}

// assertAny fails unless some entry contains needle.
func assertAny(t *testing.T, entries []string, needle string) {
	t.Helper()
	for _, entry := range entries {
		if strings.Contains(entry, needle) {
			return
		}
	}
	t.Errorf("no entry in %v contains %q", entries, needle)
}

// assertNone fails if any entry contains needle.
func assertNone(t *testing.T, entries []string, needle string) {
	t.Helper()
	for _, entry := range entries {
		if strings.Contains(entry, needle) {
			t.Errorf("entry %q contains %q, want none in %v", entry, needle, entries)
		}
	}
}

// TestApplyCPUStillNicesWhenAffinityIsUnavailable pins the macOS shape: the
// online-CPU read itself fails (no affinity API), which is recorded as a drop
// without losing the nice that does work.
func TestApplyCPUStillNicesWhenAffinityIsUnavailable(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return nil, errors.New("cpu-affinity is not available") }
	platform.SetNice = func(n int) (int, error) { return n, nil }

	plan := Apply(ApplyOptions{CPU: true, Nice: 5}, &platform)

	assertAny(t, plan.Dropped, "cpu.affinity")
	assertAny(t, plan.Applied, "cpu.nice=5")
}
