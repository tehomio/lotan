package limits

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// containsAdjacent reports whether first is immediately followed by second —
// which is how a `-p VALUE` PAIR is
// asserted rather than merely both strings being present somewhere.
func containsAdjacent(seq []string, first, second string) bool {
	for i := 0; i+1 < len(seq); i++ {
		if seq[i] == first && seq[i+1] == second {
			return true
		}
	}
	return false
}

func TestApplyCgroupBuildsTheSystemdRunPrefix(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)

	plan := Apply(ApplyOptions{
		Cgroup:        true,
		MemoryHigh:    "8G",
		MemorySwapMax: "0",
		RunID:         "tevel-a1",
		Token:         "ab12",
	}, &platform)

	prefix := plan.ArgvPrefix
	if !slices.Equal(prefix[:3], []string{systemdRun, "--user", "--scope"}) {
		t.Errorf("prefix starts %v, want [%s --user --scope]", prefix[:3], systemdRun)
	}
	if !containsAdjacent(prefix, "-p", "MemoryHigh=8G") {
		t.Errorf("prefix %v is missing -p MemoryHigh=8G", prefix)
	}
	if !containsAdjacent(prefix, "-p", "MemorySwapMax=0") {
		t.Errorf("prefix %v is missing -p MemorySwapMax=0", prefix)
	}
	for _, item := range prefix {
		if strings.HasPrefix(item, "MemoryMax=") {
			t.Errorf("prefix %v carries a MemoryMax nobody asked for", prefix)
		}
	}
	if prefix[len(prefix)-1] != "--" {
		t.Errorf("prefix %v does not end at --", prefix)
	}
}

// TestApplyCgroupNamesTheUnitItBuilt pins that Plan.Unit and the --unit= flag
// are the SAME name. The read-back matches its /proc read against Plan.Unit, so
// two independently-built names would make every read-back on a working host
// report unknown.
func TestApplyCgroupNamesTheUnitItBuilt(t *testing.T) {
	platform, _ := fakePlatform()

	plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "8G", RunID: "tevel-a1", Token: "ab12"}, &platform)

	if plan.Unit != "lotan-worker-tevel-a1-ab12" {
		t.Fatalf("unit = %q, want %q", plan.Unit, "lotan-worker-tevel-a1-ab12")
	}
	if !slices.Contains(plan.ArgvPrefix, "--unit="+plan.Unit) {
		t.Fatalf("prefix %v does not carry --unit=%s", plan.ArgvPrefix, plan.Unit)
	}
}

// TestApplyCgroupTranslatesMaxToInfinityInBothTheProbeAndThePrefix: end-to-end
// through apply, the probe itself must be run with infinity, not max — a probe
// run with max would fail on a real host for the wrong reason (an invalid
// property, not "systemd-run is unusable"), which is exactly what threading
// _to_property_value through scope_properties prevents.
func TestApplyCgroupTranslatesMaxToInfinityInBothTheProbeAndThePrefix(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)

	plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "max", RunID: "tevel-a1", Token: "ab12"}, &platform)

	if !containsAdjacent(plan.ArgvPrefix, "-p", "MemoryHigh=infinity") {
		t.Errorf("prefix %v is missing -p MemoryHigh=infinity", plan.ArgvPrefix)
	}
	for _, item := range plan.ArgvPrefix {
		if strings.Contains(item, "MemoryHigh=max") {
			t.Errorf("prefix %v still carries the control-file spelling", plan.ArgvPrefix)
		}
	}
	if len(runner.Calls) != 1 {
		t.Fatalf("runner saw %d calls, want 1", len(runner.Calls))
	}
	if !slices.Contains(runner.Calls[0], "MemoryHigh=infinity") {
		t.Errorf("probe %v was run with the wrong vocabulary", runner.Calls[0])
	}
	// Requested (what the read-back judges against) keeps the CALLER's own
	// spelling — only the wire argv is translated. Translating on the
	// read-back side too would be comparing the wrong vocabulary to itself,
	// and it is what makes the classifier's "max" branch of the unlimited
	// short-circuit reachable at all.
	if got, ok := requestedValue(plan.Requested, "memory.high"); !ok || got != "max" {
		t.Fatalf("Requested[memory.high] = %q (present=%v), want %q", got, ok, "max")
	}
}

// TestTheProbeAndTheSpawnUseTheAbsolutePathWhichResolved: validating one binary
// and executing another is the bug this closes. which searches the PARENT's
// PATH; the spawn resolves argv[0] against the SUPPLIED env's PATH, and the
// worker env may set it. So a bare "systemd-run" in the argv is a binary nothing
// checked — the probe's whole verdict is about some other file. Both the probe's
// own invocation and the prefix it hands back must therefore be the absolute
// path.
//
// Deliberately NOT /usr/bin/systemd-run: a path no plausible PATH search would
// land on means the assertions cannot pass by coincidence, and a reverted fix
// shows up as the literal "systemd-run" rather than a string that happens to
// match.
func TestTheProbeAndTheSpawnUseTheAbsolutePathWhichResolved(t *testing.T) {
	const resolved = "/opt/toolbox/bin/systemd-run"
	platform, runner := fakePlatform()
	platform.Which = func(string) (string, error) { return resolved, nil }
	runner.Register([]string{resolved}, "", 0)

	plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "8G", RunID: "tevel-a1", Token: "ab12"}, &platform)

	if plan.ArgvPrefix[0] != resolved {
		t.Errorf("prefix argv[0] = %q, want %q", plan.ArgvPrefix[0], resolved)
	}
	if len(runner.Calls) != 1 {
		t.Fatalf("runner saw %d calls, want 1", len(runner.Calls))
	}
	if runner.Calls[0][0] != resolved {
		t.Errorf("probe argv[0] = %q, want %q", runner.Calls[0][0], resolved)
	}
}

// TestAWhichThatAnswersWithARelativePathStillYieldsAnAbsoluteArgv0: which does
// not always answer with an absolute path. A resolver that joins the matched
// PATH directory with the name means a PATH carrying an EMPTY entry — a leading
// or trailing colon, an ordinary operator misconfiguration — matches against the
// CWD and hands back the bare "systemd-run"; a relative entry (".", "bin") hands
// back a relative path.
//
// Either reopens exactly what threading the resolved path closed: an argv[0]
// containing no "/" sends the exec back to a PATH search against the env it was
// handed, so the binary exec'd is once again not the binary the probe tested.
// The worker's CWD is the run's git worktree, which the agent itself writes
// into. Both the probe's own invocation and the returned prefix must therefore
// be absolute whatever the resolver said — and the SAME absolute path, or the
// probe is still testing a different file.
func TestAWhichThatAnswersWithARelativePathStillYieldsAnAbsoluteArgv0(t *testing.T) {
	for _, answer := range []string{"systemd-run", "./systemd-run", "bin/systemd-run"} {
		t.Run(answer, func(t *testing.T) {
			platform, runner := fakePlatform()
			platform.Which = func(string) (string, error) { return answer, nil }

			plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "8G", RunID: "tevel-a1", Token: "ab12"}, &platform)

			argv0 := plan.ArgvPrefix[0]
			if !filepath.IsAbs(argv0) {
				t.Fatalf("prefix argv[0] = %q, want an absolute path", argv0)
			}
			if !strings.HasSuffix(argv0, "systemd-run") {
				t.Fatalf("prefix argv[0] = %q, want it to name systemd-run", argv0)
			}
			if len(runner.Calls) != 1 {
				t.Fatalf("runner saw %d calls, want 1", len(runner.Calls))
			}
			if runner.Calls[0][0] != argv0 {
				t.Fatalf("probe ran %q but the prefix spawns %q — still two different files", runner.Calls[0][0], argv0)
			}
		})
	}
}

// TestEveryApplySideFailureDropsOncePerRequestedKeyAndNeverUnknown is
// acceptance criterion 4 — where the drop/unknown trichotomy starts.
//
// EVERY apply-side failure produces one DROPPED entry per REQUESTED key, each
// naming both the key and the reason, and NEVER an applied entry, and NEVER an
// unknown one. `dropped` is observed-missing; `unknown` is failed-to-observe,
// and the apply side never has the second kind of ignorance — it either imposed
// the limit or watched something refuse to. A single undifferentiated "cgroup
// failed" line, or a fold into unknown, is a defect here even with every other
// test green.
func TestEveryApplySideFailureDropsOncePerRequestedKeyAndNeverUnknown(t *testing.T) {
	notOnPath := func() Platform {
		p, _ := fakePlatform()
		p.Which = func(string) (string, error) { return "", nil }
		return p
	}
	whichErrors := func() Platform {
		p, _ := fakePlatform()
		p.Which = func(string) (string, error) { return "", errors.New("boom") }
		return p
	}
	probeExitsNonZero := func() Platform {
		p, runner := fakePlatform()
		runner.Register([]string{systemdRun}, "", 1)
		return p
	}
	runnerErrors := func() Platform {
		p, _ := fakePlatform()
		p.Run = failingRunner{}
		return p
	}

	for name, build := range map[string]func() Platform{
		"no systemd-run on PATH": notOnPath,
		"a Which that errors":    whichErrors,
		"a probe that exits 1":   probeExitsNonZero,
		"a Run seam that fails":  runnerErrors,
	} {
		for _, sliceName := range []string{"", "tevel-fleet"} {
			t.Run(name+"/slice="+sliceName, func(t *testing.T) {
				platform := build()

				plan := Apply(ApplyOptions{
					Cgroup:        true,
					MemoryHigh:    "8G",
					MemoryMax:     "16G",
					MemorySwapMax: "0",
					RunID:         "tevel-a1",
					Token:         "ab12",
					SliceName:     sliceName,
				}, &platform)

				if len(plan.Dropped) != 3 {
					t.Fatalf("dropped %d entries, want one per requested key: %v", len(plan.Dropped), plan.Dropped)
				}
				for i, key := range []string{"memory.high", "memory.max", "memory.swap.max"} {
					if !strings.HasPrefix(plan.Dropped[i], key+"=") {
						t.Errorf("dropped[%d] = %q, want it to lead with %q", i, plan.Dropped[i], key)
					}
					if !strings.Contains(plan.Dropped[i], ": cgroup: ") {
						t.Errorf("dropped[%d] = %q, want it to name the reason too", i, plan.Dropped[i])
					}
				}
				if len(plan.Applied) != 0 {
					t.Errorf("applied = %v, want none", plan.Applied)
				}
				if len(plan.Unknown) != 0 {
					t.Errorf("unknown = %v — an apply-side failure is DROPPED, never unknown", plan.Unknown)
				}
				if len(plan.ArgvPrefix) != 0 {
					t.Errorf("argv prefix = %v, want empty", plan.ArgvPrefix)
				}
				if len(plan.Requested) != 0 {
					t.Errorf("requested = %v, want empty for a failed apply", plan.Requested)
				}
			})
		}
	}
}

// TestApplyCgroupDroppedEntriesCarryTheCallersOwnSpelling pins that the dropped
// line quotes what the caller ASKED for, not the translated wire value: an
// operator reading "memory.high=max: cgroup: …" has to be able to match it
// against their config, which says max.
func TestApplyCgroupDroppedEntriesCarryTheCallersOwnSpelling(t *testing.T) {
	platform, _ := fakePlatform()
	platform.Which = func(string) (string, error) { return "", nil }

	plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "max"}, &platform)

	if len(plan.Dropped) != 1 {
		t.Fatalf("dropped = %v, want one entry", plan.Dropped)
	}
	if !strings.HasPrefix(plan.Dropped[0], "memory.high=max: cgroup: ") {
		t.Fatalf("dropped[0] = %q, want the caller's own spelling", plan.Dropped[0])
	}
}

// TestApplyCgroupOnlyRequestsTheNonEmptyMemoryValues
//
// An empty memory_max must never enter requested; if it did, the read-back
// would report a spurious drop for a limit nobody asked for. (The read-back
// half of that belongs to the Confirm tests.)
func TestApplyCgroupOnlyRequestsTheNonEmptyMemoryValues(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)

	plan := Apply(ApplyOptions{Cgroup: true, MemoryHigh: "8G", MemoryMax: ""}, &platform)

	if !slices.Equal(plan.Requested, []RequestedLimit{{"memory.high", "8G"}}) {
		t.Fatalf("requested = %v, want [memory.high=8G]", plan.Requested)
	}
	if got, _ := requestedValue(plan.Requested, "memory.high"); got != "8G" {
		t.Fatalf("requested[memory.high] = %q, want 8G", got)
	}
}

func TestApplyWithNothingRequestedIsAnEmptyPlan(t *testing.T) {
	platform, runner := fakePlatform()

	plan := Apply(ApplyOptions{}, &platform)

	if len(plan.ArgvPrefix) != 0 || len(plan.Applied) != 0 || len(plan.Dropped) != 0 ||
		len(plan.Unknown) != 0 || len(plan.Requested) != 0 || plan.Unit != "" {
		t.Fatalf("plan = %+v, want entirely empty", plan)
	}
	if len(runner.Calls) != 0 {
		t.Fatalf("runner saw %v, want no calls at all", runner.Calls)
	}
}

func TestApplyCgroupWithNothingConfiguredNeverCallsTheRunner(t *testing.T) {
	platform, runner := fakePlatform()

	plan := Apply(ApplyOptions{Cgroup: true}, &platform)

	if len(plan.ArgvPrefix) != 0 {
		t.Errorf("argv prefix = %v, want empty", plan.ArgvPrefix)
	}
	if len(plan.Dropped) != 1 {
		t.Fatalf("dropped = %v, want exactly one entry", plan.Dropped)
	}
	if !strings.Contains(plan.Dropped[0], "nothing to apply") {
		t.Errorf("dropped[0] = %q, want the nothing-to-apply reason", plan.Dropped[0])
	}
	if len(runner.Calls) != 0 {
		t.Fatalf("runner saw %v, want no calls at all — probing costs a systemd round trip nobody asked for", runner.Calls)
	}
}

// TestApplyThreadsSliceNameIntoBothTheProbeAndThePrefix: the probe must be run
// WITH --slice included, so a host that rejects it (an old systemd, a session
// without permission to nest under the slice) drops cleanly instead of failing
// at the real spawn.
func TestApplyThreadsSliceNameIntoBothTheProbeAndThePrefix(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)

	plan := Apply(ApplyOptions{
		Cgroup: true, MemoryHigh: "8G", RunID: "tevel-a1", Token: "ab12", SliceName: "tevel-fleet",
	}, &platform)

	if !slices.Contains(plan.ArgvPrefix, "--slice=tevel-fleet.slice") {
		t.Errorf("prefix %v is missing the slice flag", plan.ArgvPrefix)
	}
	if len(runner.Calls) != 1 {
		t.Fatalf("runner saw %d calls, want 1", len(runner.Calls))
	}
	if !slices.Contains(runner.Calls[0], "--slice=tevel-fleet.slice") {
		t.Errorf("probe %v is missing the slice flag", runner.Calls[0])
	}
}

// TestApplyAppliesTheCPULayerBeforeTheCgroupLayer pins the order. Layer 1
// mutates THIS process and is inherited by the child; Layer 2 only builds a
// prefix the caller spawns later. Running them the other way round would leave
// a spawn unniced whenever the cgroup layer's probe hung to its timeout, and
// the applied/dropped lines would read in an order that does not match what
// happened.
func TestApplyAppliesTheCPULayerBeforeTheCgroupLayer(t *testing.T) {
	var order []string
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { order = append(order, "cpu"); return []int{0, 1}, nil }
	platform.Which = func(string) (string, error) { order = append(order, "cgroup"); return systemdRun, nil }

	Apply(ApplyOptions{CPU: true, Cgroup: true, MemoryHigh: "8G"}, &platform)

	if !slices.Equal(order, []string{"cpu", "cgroup"}) {
		t.Fatalf("layer order = %v, want [cpu cgroup]", order)
	}
}

// TestApplyMergesBothLayersDroppedEntries pins that the two layers append to
// ONE dropped list rather than the cgroup layer replacing the CPU layer's
// entries — a plausible implementation mistake,
// and one that would silently lose the CPU failure from the journal.
func TestApplyMergesBothLayersDroppedEntries(t *testing.T) {
	platform, _ := fakePlatform()
	platform.OnlineCPUs = func() ([]int, error) { return nil, errors.New("no cpus for you") }
	platform.Which = func(string) (string, error) { return "", nil }

	plan := Apply(ApplyOptions{CPU: true, Cgroup: true, MemoryHigh: "8G"}, &platform)

	assertAny(t, plan.Dropped, "cpu.affinity")
	assertAny(t, plan.Dropped, "memory.high")
}

// TestApplyWithANilPlatformReachesTheRealCPUSeams is the other half: a nil
// platform must actually wire the production seams, not leave them nil.
// Reserving zero cores means the pool is the whole online set, so this narrows
// nothing and needs no privilege; the increment is zero for the reason
// seams_linux_test.go spells out, so the test binary is never renamed to a
// niceness it cannot undo.
func TestApplyWithANilPlatformReachesTheRealCPUSeams(t *testing.T) {
	plan := Apply(ApplyOptions{CPU: true}, nil)

	if len(plan.Applied)+len(plan.Dropped) == 0 {
		t.Fatal("a real CPU layer reported neither an applied nor a dropped entry")
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("unknown = %v — the apply side never produces unknown", plan.Unknown)
	}
}
