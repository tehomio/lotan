package limits

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/testutil"
)

// confirmReq is one requested key/value pair, kept as an ordered slice rather
// than a Go map because Plan.Requested's ITERATION ORDER is what the journal
// shows.
type confirmReq struct{ key, value string }

// planRequesting builds a hand-built Plan carrying only a unit and the requested
// keys, which is exactly the shape a downstream caller assembling a Plan by hand
// produces.
func planRequesting(unit string, requested ...confirmReq) Plan {
	m := make([]RequestedLimit, 0, len(requested))
	for _, r := range requested {
		m = append(m, RequestedLimit{Key: r.key, Value: r.value})
	}
	return Plan{Requested: m, Unit: unit}
}

// assertNoEntries fails unless entries is empty. Both a nil slice and a
// non-nil empty one pass: the two spellings of "empty" are not observable through
// Plan.JournalFields, which copies through toList.
func assertNoEntries(t *testing.T, name string, entries []string) {
	t.Helper()
	if len(entries) != 0 {
		t.Errorf("%s = %v, want empty", name, entries)
	}
}

// --- isOwnScope ---------------------------------------------------------

// TestIsOwnScope pins the predicate from BOTH sides: wide enough to accept a
// leaf the no-internal-processes rule pushed below the scope, and narrow
// enough to reject the four lookalikes — an unrelated ancestor scope, a
// prefix-colliding sibling, a .service of the same name, and the unit name
// inside a larger component.
func TestIsOwnScope(t *testing.T) {
	for _, tc := range []struct {
		name, cgroupPath, unit string
		want                   bool
	}{
		{
			name:       "the exact scope",
			cgroupPath: "/user.slice/x/tevel-worker-x.scope",
			unit:       "tevel-worker-x",
			want:       true,
		},

		// cgroup v2's no-internal-processes rule can push a process into a leaf
		// cgroup one level below its own scope — an agent that itself runs
		// `systemd-run --scope` nests one deeper the moment it enables
		// subtree_control. A strict last-component-only match would never accept
		// this: the full ConfirmAttempts budget would burn every single time.
		{
			name:       "a leaf nested one level below its own scope",
			cgroupPath: "/user.slice/x/tevel-worker-x.scope/leaf",
			unit:       "tevel-worker-x",
			want:       true,
		},
		{
			name:       "a leaf nested two levels below its own scope",
			cgroupPath: "/user.slice/x/tevel-worker-x.scope/leaf/deeper",
			unit:       "tevel-worker-x",
			want:       true,
		},

		// An ancestor that is itself a `.scope` (session-2.scope) but not this
		// unit must stay rejected even after widening to accept descendants.
		{
			name:       "an unrelated ancestor that is itself a scope",
			cgroupPath: "/user.slice/user-1000.slice/session-2.scope",
			unit:       "tevel-worker-x",
			want:       false,
		},

		// An implementation that returned true for an empty unit would treat
		// every single read as a match before any real unit is even known.
		{
			name:       "an empty unit, against a path that would otherwise match",
			cgroupPath: "/user.slice/x/tevel-worker-x.scope",
			unit:       "",
			want:       false,
		},

		// The real teeth. ScopeUnit sanitizes/truncates independently
		// generated run-id/token pairs, and this codebase genuinely produces
		// prefix-colliding results (tevel-worker-a1-tok versus
		// tevel-worker-a1-tok2). A HasPrefix predicate would match the
		// sibling; only exact-component equality correctly rejects it.
		{
			name:       "a prefix-colliding sibling unit",
			cgroupPath: "/user.slice/x/tevel-worker-a1-tok2.scope",
			unit:       "tevel-worker-a1-tok",
			want:       false,
		},
		{
			name:       "that same sibling, matched against its own unit",
			cgroupPath: "/user.slice/x/tevel-worker-a1-tok2.scope",
			unit:       "tevel-worker-a1-tok2",
			want:       true,
		},

		// `<unit>.service` is a different unit TYPE and must not match
		// `<unit>.scope`, even though the two strings differ only in suffix.
		{
			name:       "a .service lookalike",
			cgroupPath: "/user.slice/x/tevel-worker-x.service",
			unit:       "tevel-worker-x",
			want:       false,
		},

		// The unit name appearing only as PART of a larger path component
		// (not as a whole component) must not match; a substring check would
		// let prefix-tevel-worker-x.scope-suffix slip through.
		{
			name:       "the unit name as a mere substring of one component",
			cgroupPath: "/user.slice/x/prefix-tevel-worker-x.scope-suffix",
			unit:       "tevel-worker-x",
			want:       false,
		},

		// A trailing slash must not defeat the match; the unit still has to
		// be found as a genuine path component, not just the (now-empty) last
		// one.
		{
			name:       "a trailing slash after the scope",
			cgroupPath: "/user.slice/x/tevel-worker-x.scope/",
			unit:       "tevel-worker-x",
			want:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOwnScope(tc.cgroupPath, tc.unit); got != tc.want {
				t.Fatalf("isOwnScope(%q, %q) = %v, want %v", tc.cgroupPath, tc.unit, got, tc.want)
			}
		})
	}
}

// TestIsCollectedScopeIsNotWidenedByStrippingTheMarker pins the pair isOwnScope
// and isCollectedScope form: the SAME path is rejected by the first and
// recognised by the second. That is the whole reason " (deleted)" is not
// stripped before the component comparison — stripping it there makes both
// predicates answer true for one path, which is what the first two assertions
// below catch. What such a version would then do to a verdict is pinned
// separately, by TestACollectedScopeIsNeverReportedAsADroppedLimit.
func TestIsCollectedScopeIsNotWidenedByStrippingTheMarker(t *testing.T) {
	const collected = "/user.slice/tevel-worker-x.scope (deleted)"

	if isOwnScope(collected, "tevel-worker-x") {
		t.Error("isOwnScope matched a collected scope — the marker must not be stripped before comparing")
	}
	if !isCollectedScope(collected, "tevel-worker-x") {
		t.Error("isCollectedScope did not recognise a collected scope")
	}
	// Live scope: own, but not collected.
	if isCollectedScope("/user.slice/tevel-worker-x.scope", "tevel-worker-x") {
		t.Error("isCollectedScope matched a live scope")
	}
	// Someone else's collected scope is neither.
	if isCollectedScope("/user.slice/session-2.scope (deleted)", "tevel-worker-x") {
		t.Error("isCollectedScope matched another unit's collected scope")
	}
	// No unit: nothing can be this spawn's own, collected or otherwise.
	if isCollectedScope(collected, "") {
		t.Error("isCollectedScope matched with an empty unit")
	}
	// The marker is a SUFFIX check (strings.HasSuffix), not a substring
	// one. Both rows below carry the marker mid-path and must be rejected; the
	// kernel only ever appends it terminally, so the verdict is unknown either
	// way and only the wording is at stake.
	//
	// ONLY THE SECOND ROW DISCRIMINATES, and the difference is worth stating
	// because the obvious fixture does not. A substring check does not just
	// widen the test — it then chops the last 10 bytes off a path that does not
	// end in them. On the first row that chop lands inside "…-x.scope (del",
	// destroying the very component isOwnScope then looks for, so a substring
	// version answers false there too and the row proves nothing. The second
	// row keeps 10 bytes of leaf AFTER the scope component, so the chop eats
	// the leaf instead and leaves "tevel-worker-x.scope" intact — measured:
	// substring answers true, suffix answers false.
	for _, path := range []string{
		"/user.slice/tevel-worker-x.scope (deleted)/leaf",
		"/user.slice/session-2.scope (deleted)/tevel-worker-x.scope/leaf-abcdef",
	} {
		if isCollectedScope(path, "tevel-worker-x") {
			t.Errorf("isCollectedScope matched the mid-path marker in %q — the check must be a suffix, not a substring", path)
		}
	}
}

// --- Confirm (the read-back) --------------------------------------------

func TestConfirmMarksMatchingControlFilesApplied(t *testing.T) {
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{
			"cgroup":          "/user.slice/x/tevel-worker-x.scope",
			"memory.high":     "8589934592",
			"memory.swap.max": "0",
		}
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"}, confirmReq{"memory.swap.max", "0"})

	result := Confirm(plan, 123, &platform)

	if len(result.Applied) != 2 {
		t.Errorf("Applied = %v, want 2 entries", result.Applied)
	}
	assertNoEntries(t, "Dropped", result.Dropped)
	assertNoEntries(t, "Unknown", result.Unknown)
}

// TestConfirmHeadlineUndelegatedScopeHasNoControlFiles: a real scope with no
// control files — the empirical undelegated-host failure.
func TestConfirmHeadlineUndelegatedScopeHasNoControlFiles(t *testing.T) {
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{"cgroup": "/user.slice/x/tevel-worker-x.scope"}
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertAny(t, result.Dropped, "memory.high")
	assertAny(t, result.Dropped, "delegat")
	assertNone(t, result.Applied, "memory.high")
	assertNoEntries(t, "Unknown", result.Unknown)
}

// TestTheHeadlineFailureEndToEndProbePassesThenTheScopeIsEmpty: the measured
// failure, composed — `systemd-run` exits 0 and limits nothing. The test above
// proves the CLASSIFIER given a canned read; every existing Apply(Cgroup: true,
// …) whose probe exits 0 then feeds Confirm a read that already contains
// memory.high — the applied case. So both halves of the undelegated-host failure
// were covered and the JOIN was not, which is the only shape the failure
// actually occurs in: an unpatched host runs `systemd-run`, gets exit 0 and
// "Running as unit: …", and creates a scope with no memory.max file in it
// whatsoever because the controller was never delegated to the user session.
//
// So nothing here is hand-built: Apply produces the Plan (unit, prefix and
// Requested all its own), and that same Plan goes into Confirm against a cgroup
// read that matches the scope and carries no memory keys.
func TestTheHeadlineFailureEndToEndProbePassesThenTheScopeIsEmpty(t *testing.T) {
	applyPlatform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)

	plan := Apply(ApplyOptions{
		Cgroup:     true,
		MemoryHigh: "8G",
		MemoryMax:  "12G",
		RunID:      "tevel-a1",
		Token:      "ab12",
	}, &applyPlatform)

	// The probe passed, so the pane really would have been wrapped.
	if len(plan.ArgvPrefix) == 0 {
		t.Fatal("Apply produced no argv prefix — the probe did not pass, so the join under test is not reachable")
	}
	assertNoEntries(t, "Apply's Dropped", plan.Dropped)
	if got, want := plan.Requested, []RequestedLimit{{"memory.high", "8G"}, {"memory.max", "12G"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Apply's Requested = %v, want %v", got, want)
	}

	confirmPlatform, _ := fakePlatform()
	confirmPlatform.ReadCgroup = func(pid int, unit string) map[string]string {
		// The spawn's own scope — matched, trustworthy — and empty.
		return map[string]string{"cgroup": "/user.slice/x/" + plan.Unit + ".scope"}
	}

	result := Confirm(plan, 123, &confirmPlatform)

	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Unknown", result.Unknown)
	if len(result.Dropped) != 2 {
		t.Fatalf("Dropped = %v, want 2 entries", result.Dropped)
	}
	for _, entry := range result.Dropped {
		if !strings.Contains(entry, "delegat") {
			t.Errorf("dropped entry %q does not name delegation", entry)
		}
	}
	assertAny(t, result.Dropped, "memory.high:")
	assertAny(t, result.Dropped, "memory.max:")
}

// TestConfirmReportsAppliedForALimitEnforcedOneLevelAboveTheLeaf: end to end,
// through the production readCgroup body. An agent that itself runs `systemd-run
// --scope` nests one cgroup deeper, which is the exact case isOwnScope was
// widened to accept. Before this fix Confirm accepted that read and then
// classified the LEAF's control files, reporting dropped — "still the kernel
// default 'max'" — and pointing whoever read the journal at a delegation problem
// that is not there.
//
// Root-proof: the whole host is a tmpdir tree, so nothing here depends on uid.
func TestConfirmReportsAppliedForALimitEnforcedOneLevelAboveTheLeaf(t *testing.T) {
	root := t.TempDir()
	nestedLeafHost(t, root)

	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return readCgroup(pid, unit, root)
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertNoEntries(t, "Dropped", result.Dropped)
	assertNoEntries(t, "Unknown", result.Unknown)
	assertAny(t, result.Applied, "memory.high=8G")
	assertAny(t, result.Applied, "8589934592")
}

// TestConfirmDoesNotEarlyExitOnAnAncestorScopeThatIsNotThisUnit is the headline
// bug. A bare ".scope" substring test matches ANY scope, and a pane's own parent
// is routinely a .scope too (session-2.scope, an app-*.scope). A read that lands
// there first must not stop the poll: if it did, and the ancestor happens to
// carry its own memory.max, the result is a false applied — a pane reported as
// limited that never was.
func TestConfirmDoesNotEarlyExitOnAnAncestorScopeThatIsNotThisUnit(t *testing.T) {
	responses := []map[string]string{
		// An ancestor slice: IS a .scope, and — the dangerous part — happens
		// to carry its own memory.max, coincidentally satisfying the key.
		{"cgroup": "/user.slice/user-1000.slice/session-2.scope", "memory.max": "2147483648"},
		// The real, undelegated target scope, one poll later.
		{"cgroup": "/user.slice/x/tevel-worker-x.scope"},
	}
	calls := 0

	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		value := responses[min(calls, len(responses)-1)]
		calls++
		return value
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.max", "2G"})

	result := Confirm(plan, 123, &platform)

	// The correct outcome: the real (undelegated) scope has no memory.max, so
	// this is a drop. A false applied from the ancestor would mean the
	// early-exit guard broke on the wrong cgroup.
	assertNone(t, result.Applied, "memory.max")
	assertAny(t, result.Dropped, "memory.max")
	assertNoEntries(t, "Unknown", result.Unknown)
	if calls < 2 {
		t.Fatalf("ReadCgroup was called %d time(s) — the poll stopped at the ancestor", calls)
	}
}

// TestConfirmNeverClassifiesAgainstACgroupThatIsNotThisSpawnsOwn: the other half
// of the ancestor bug — the target scope NEVER appears. The test above proves
// the poll does not stop early on an ancestor. This proves what happens when the
// poll runs out: isOwnScope was only ever the break condition, so exhausting the
// budget fell through and classified against whatever the last read returned. An
// ancestor slice carrying its own memory.high then produced applied — the pane
// reported as capped by a limit belonging to something above it, which is the
// failure this module exists to prevent wearing the opposite mask.
//
// unknown, not dropped: we never observed the limit missing, we failed to
// observe at all, and over-reporting dropped is its own defect.
//
// This is the run's false-applied acceptance row. It fails outright if
// awaitOwnCgroup is reduced back to a break condition, because the ancestor's
// memory.high=1G is exactly what such a version would classify.
func TestConfirmNeverClassifiesAgainstACgroupThatIsNotThisSpawnsOwn(t *testing.T) {
	ancestor := map[string]string{
		"cgroup":      "/user.slice/user-1000.slice/session-2.scope",
		"memory.high": "1073741824",
	}
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string { return ancestor }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Dropped", result.Dropped)
	if len(result.Unknown) != 1 {
		t.Fatalf("Unknown = %v, want exactly 1 entry", result.Unknown)
	}
	if got := result.Unknown[0]; len(got) < len("memory.high: ") || got[:len("memory.high: ")] != "memory.high: " {
		t.Errorf("Unknown[0] = %q, want it to start with %q", got, "memory.high: ")
	}
	// The reason names BOTH the scope we wanted and the cgroup we actually
	// got, because "unknown" with no cgroup in it is unactionable for whoever
	// has to decide whether their host needs delegation or just ran the read
	// too early.
	assertAny(t, result.Unknown, "tevel-worker-x.scope")
	assertAny(t, result.Unknown, "session-2.scope")
	// And it must not have been classified: 1G would have rendered here.
	assertNone(t, result.Unknown, "1073741824")
}

// TestConfirmSaysTheScopeWasCollectedRatherThanNeverEntered: a short-lived
// agent's scope is GC'd, and the reason must not lie about it. `--collect` reaps
// the transient scope the instant the agent exits, and the kernel then appends "
// (deleted)" to the /proc/<pid>/cgroup line. 100% reproducible for any
// crash-on-start /build, bad [worker] command, or wrong worktree path.
//
// The verdict is unknown either way — the cgroup is gone, so nothing
// trustworthy can be read from it — so what this pins is the WORDING: without
// it the journal says the process "never appeared in" the very scope it then
// names, sending whoever reads it after a delegation problem that is not there.
func TestConfirmSaysTheScopeWasCollectedRatherThanNeverEntered(t *testing.T) {
	collected := map[string]string{"cgroup": "/user.slice/tevel-worker-x.scope (deleted)"}
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string { return collected }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Dropped", result.Dropped)
	if len(result.Unknown) != 1 {
		t.Fatalf("Unknown = %v, want exactly 1 entry", result.Unknown)
	}
	assertAny(t, result.Unknown, "already collected")
	assertNone(t, result.Unknown, "never appeared")
}

// TestACollectedScopeIsNeverReportedAsADroppedLimit: guards the tempting WRONG
// fix for the test above. Stripping " (deleted)" before isOwnScope compares
// makes the match succeed, which marks the read trustworthy and falls through to
// the classifier — where memory.high is missing because the DIRECTORY is gone,
// not because the controller was undelegated. That reports a false dropped on
// every short-lived agent: the cries-wolf failure, reintroduced by the obvious
// one-line fix.
func TestACollectedScopeIsNeverReportedAsADroppedLimit(t *testing.T) {
	collected := map[string]string{"cgroup": "/user.slice/tevel-worker-x.scope (deleted)"}
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string { return collected }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertNoEntries(t, "Dropped", result.Dropped)
	assertNone(t, result.Unknown, "delegat")
}

// TestConfirmEarlyExitsWhenTheProcessIsInALeafBelowItsScope: at the Confirm
// layer — a read landing in a leaf nested below the spawn's own scope must break
// the poll on the FIRST read, not burn the full ConfirmAttempts budget (1.95s)
// before classifying from whatever was last read anyway.
func TestConfirmEarlyExitsWhenTheProcessIsInALeafBelowItsScope(t *testing.T) {
	var sleeps []time.Duration
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope/leaf",
			"memory.high": "8589934592",
		}
	}
	platform.Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	if len(sleeps) != 0 {
		t.Errorf("slept %v — the poll must break on the first read", sleeps)
	}
	assertAny(t, result.Applied, "memory.high")
	assertNoEntries(t, "Dropped", result.Dropped)
	assertNoEntries(t, "Unknown", result.Unknown)
}

// TestConfirmOnAPlanWithNoUnitFailsClosedToUnknownImmediately: a hand-built Plan
// can carry Requested without Unit, exactly what any downstream caller
// assembling a Plan by hand produces by simple omission. There is nothing to
// match isOwnScope against, so polling would burn the full budget and then
// classify from data never proven to belong to this spawn. Assert it returns
// unknown on the FIRST check — ReadCgroup must never even be called.
func TestConfirmOnAPlanWithNoUnitFailsClosedToUnknownImmediately(t *testing.T) {
	calls := 0
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		calls++
		return map[string]string{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "8589934592",
		}
	}
	plan := planRequesting("", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	if calls != 0 {
		t.Errorf("ReadCgroup was called %d time(s) — a unit-less Plan must fail closed without polling", calls)
	}
	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Dropped", result.Dropped)
	assertAny(t, result.Unknown, "memory.high")
	assertAny(t, result.Unknown, "no scope unit on this Plan to confirm against")
}

// TestConfirmOnAPlanWithNoUnitDoesNotNeedAPlatformAtAll pins that a nil
// platform is SAFE on both guard paths: neither a unit-less Plan nor an empty
// one panics, and each still returns what it should.
//
// It does NOT pin where the nil platform is resolved, and no test can.
// DefaultPlatform() has no observable side effect, so hoisting its assignment
// above the guards is unfalsifiable by construction — Confirm's own comment
// resolves it after both early returns, and that placement is not something
// asserted here.
func TestConfirmOnAPlanWithNoUnitDoesNotNeedAPlatformAtAll(t *testing.T) {
	result := Confirm(planRequesting("", confirmReq{"memory.high", "8G"}), 123, nil)

	assertAny(t, result.Unknown, "no scope unit on this Plan to confirm against")
	assertNoEntries(t, "Dropped", result.Dropped)
	assertNoEntries(t, "Applied", result.Applied)

	empty := Confirm(Plan{}, 123, nil)
	if !reflect.DeepEqual(empty, Plan{}) {
		t.Errorf("Confirm(Plan{}, …, nil) = %+v, want the plan back unchanged", empty)
	}
}

func TestConfirmDropsAControlFileStillAtKernelDefaultMax(t *testing.T) {
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "max",
		}
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertAny(t, result.Dropped, "memory.high")
	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Unknown", result.Unknown)
}

// TestConfirmWithNoReadableCgroupReportsUnknownNotDropped
//
// The sleep count is asserted EXACTLY rather than as an upper bound: the loop
// sleeps between attempts and not after the last one, so 40 reads mean 39
// sleeps, and an off-by-one that sleeps a fortieth time is a real (if small)
// added latency on every dead spawn.
func TestConfirmWithNoReadableCgroupReportsUnknownNotDropped(t *testing.T) {
	var sleeps []time.Duration
	reads := 0
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		reads++
		return map[string]string{}
	}
	platform.Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	result := Confirm(plan, 123, &platform)

	assertNoEntries(t, "Dropped", result.Dropped)
	assertNoEntries(t, "Applied", result.Applied)
	assertAny(t, result.Unknown, "memory.high")
	assertAny(t, result.Unknown, "the process was gone before its cgroup could be read")
	if reads != ConfirmAttempts {
		t.Errorf("ReadCgroup called %d times, want %d", reads, ConfirmAttempts)
	}
	if len(sleeps) != ConfirmAttempts-1 {
		t.Errorf("slept %d times, want %d (between attempts, never after the last)", len(sleeps), ConfirmAttempts-1)
	}
	for _, d := range sleeps {
		if d != ConfirmInterval {
			t.Fatalf("slept %v, want %v", d, ConfirmInterval)
		}
	}
}

// TestConfirmPollBudgetIsBoundedInAbsoluteTime: a relative assertion (`sleeps <=
// ConfirmAttempts - 1`) moves in lockstep with the constant itself and can't
// catch a budget blowout; ConfirmAttempts = 4000 (200s per spawn) would still
// satisfy it. Pin the actual wall-clock budget the constants imply.
//
// Equality rather than an upper bound: 2 seconds is the number
// ConfirmInterval's own doc comment states, so a change to either constant that
// keeps the product under two seconds would silently make that comment wrong.
func TestConfirmPollBudgetIsBoundedInAbsoluteTime(t *testing.T) {
	if got := ConfirmAttempts * ConfirmInterval; got != 2*time.Second {
		t.Fatalf("ConfirmAttempts * ConfirmInterval = %v, want %v", got, 2*time.Second)
	}
}

// TestConfirmTreatsAnExplicitUnlimitedRequestAsAlwaysApplied: an explicitly
// unlimited request must be reported applied — never dropped —
// case-insensitively, and regardless of whether the kernel's own control file
// exists at all (an undelegated host has none).
func TestConfirmTreatsAnExplicitUnlimitedRequestAsAlwaysApplied(t *testing.T) {
	for _, requestedValue := range []string{"max", "MAX", "infinity", "Infinity"} {
		t.Run(requestedValue, func(t *testing.T) {
			platform, _ := fakePlatform()
			platform.ReadCgroup = func(pid int, unit string) map[string]string {
				return map[string]string{"cgroup": "/user.slice/x/tevel-worker-x.scope"}
			}
			plan := planRequesting("tevel-worker-x", confirmReq{"memory.max", requestedValue})

			result := Confirm(plan, 123, &platform)

			assertNoEntries(t, "Dropped", result.Dropped)
			assertNoEntries(t, "Unknown", result.Unknown)
			assertAny(t, result.Applied, "memory.max")
			// The kernel wrote nothing, so the journal says so — without that
			// changing the verdict.
			assertAny(t, result.Applied, "kernel: unset")
		})
	}
}

func TestConfirmExitsAsSoonAsTheScopeHasControlFiles(t *testing.T) {
	responses := []map[string]string{
		{},
		{},
		{"cgroup": "/user.slice/x/tevel-worker-x.scope", "memory.high": "8589934592"},
	}
	calls := 0
	var sleeps []time.Duration

	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		// Indexed, never clamped: a fourth read is a poll that did not stop.
		if calls >= len(responses) {
			t.Fatalf("ReadCgroup called %d times — the poll did not stop at the matching read", calls+1)
		}
		value := responses[calls]
		calls++
		return value
	}
	platform.Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	Confirm(plan, 123, &platform)

	if len(sleeps) != 2 {
		t.Fatalf("slept %d times, want 2 (one after each non-matching read)", len(sleeps))
	}
}

// TestConfirmTellsReadCgroupWhichUnitToReadAgainst: readCgroup
// cannot find the directory that owns the limit without the unit name, so a
// Confirm that forwarded "" (or dropped the argument) would silently reinstate
// the leaf read on every nested host while every fake in this suite still
// passed.
func TestConfirmTellsReadCgroupWhichUnitToReadAgainst(t *testing.T) {
	var units []string
	var pids []int
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		units = append(units, unit)
		pids = append(pids, pid)
		return map[string]string{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "8589934592",
		}
	}
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	Confirm(plan, 123, &platform)

	if want := []string{"tevel-worker-x"}; !reflect.DeepEqual(units, want) {
		t.Errorf("ReadCgroup saw units %v, want %v", units, want)
	}
	if want := []int{123}; !reflect.DeepEqual(pids, want) {
		t.Errorf("ReadCgroup saw pids %v, want %v", pids, want)
	}
}

// TestConfirmWithNothingRequestedIsANoOp
//
// The second case carries a UNIT, which is what makes the empty-Requested
// guard load-bearing rather than shadowed: an entirely empty Plan takes the
// no-unit guard instead and would still come back unchanged (all-unknown over
// zero keys is a no-op), so only a Plan with a unit distinguishes the two.
func TestConfirmWithNothingRequestedIsANoOp(t *testing.T) {
	for _, plan := range []Plan{
		{},
		{
			ArgvPrefix: []string{systemdRun, "--user", "--scope"},
			Applied:    []string{"cpu.affinity=0-3"},
			Unit:       "tevel-worker-x",
		},
	} {
		platform, _ := fakePlatform()
		platform.ReadCgroup = func(pid int, unit string) map[string]string {
			t.Fatalf("ReadCgroup was called for a Plan with nothing requested (unit %q)", plan.Unit)
			return nil
		}

		result := Confirm(plan, 123, &platform)

		if !reflect.DeepEqual(result, plan) {
			t.Fatalf("Confirm returned %+v, want the plan back unchanged (%+v)", result, plan)
		}
	}
}

// TestConfirmPreservesCPUEntriesAlreadyOnThePlan
//
// The read-back appends; it never rebuilds the Applied list. Layer 1's entries
// were put there by Apply and describe side effects that really did happen, so
// losing them would make the journal claim a pane ran unpinned.
func TestConfirmPreservesCPUEntriesAlreadyOnThePlan(t *testing.T) {
	applyPlatform, runner := fakePlatform()
	runner.Register([]string{systemdRun}, "", 0)
	applyPlatform.OnlineCPUs = func() ([]int, error) { return []int{0, 1, 2, 3}, nil }

	plan := Apply(ApplyOptions{
		CPU:        true,
		Cgroup:     true,
		MemoryHigh: "8G",
		RunID:      "a1",
		Token:      "ab12",
	}, &applyPlatform)

	confirmPlatform, _ := fakePlatform()
	confirmPlatform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{
			"cgroup":      "/user.slice/x/" + plan.Unit + ".scope",
			"memory.high": "8589934592",
		}
	}

	confirmed := Confirm(plan, 123, &confirmPlatform)

	assertAny(t, confirmed.Applied, "cpu.affinity")
	assertAny(t, confirmed.Applied, "memory.high")
}

// TestConfirmAppendsToEveryListItAlreadyCarries is the general form of the test
// above, across all three lists at once and in both classifying directions.
//
// Apply can leave entries in Dropped (a failed probe) and a caller can carry
// Unknown from an earlier phase; the read-back must add to those, not replace
// them. Asserting Dropped AND Unknown together is what makes a fold in EITHER
// direction — dropped-as-unknown or unknown-as-dropped — a failure rather than
// a wash.
func TestConfirmAppendsToEveryListItAlreadyCarries(t *testing.T) {
	base := planRequesting(
		"tevel-worker-x",
		confirmReq{"memory.high", "8G"},
		confirmReq{"memory.max", "12G"},
	)
	base.Applied = []string{"cpu.affinity=0-3"}
	base.Dropped = []string{"cpu.nice: seam failed"}
	base.Unknown = []string{"an earlier unknown"}

	t.Run("classified", func(t *testing.T) {
		platform, _ := fakePlatform()
		platform.ReadCgroup = func(pid int, unit string) map[string]string {
			return map[string]string{
				"cgroup":      "/user.slice/x/tevel-worker-x.scope",
				"memory.high": "8589934592",
			}
		}

		result := Confirm(base, 123, &platform)

		if want := []string{"cpu.affinity=0-3", "memory.high=8G (kernel: 8589934592)"}; !reflect.DeepEqual(result.Applied, want) {
			t.Errorf("Applied = %v, want %v", result.Applied, want)
		}
		if len(result.Dropped) != 2 || result.Dropped[0] != "cpu.nice: seam failed" {
			t.Errorf("Dropped = %v, want the pre-existing entry first then memory.max", result.Dropped)
		}
		assertAny(t, result.Dropped, "memory.max: no memory.max in the scope's cgroup")
		if want := []string{"an earlier unknown"}; !reflect.DeepEqual(result.Unknown, want) {
			t.Errorf("Unknown = %v, want %v — a proven cgroup produces no unknowns", result.Unknown, want)
		}
	})

	t.Run("unconfirmed", func(t *testing.T) {
		platform, _ := fakePlatform()
		platform.ReadCgroup = func(pid int, unit string) map[string]string { return map[string]string{} }

		result := Confirm(base, 123, &platform)

		if want := []string{"cpu.affinity=0-3"}; !reflect.DeepEqual(result.Applied, want) {
			t.Errorf("Applied = %v, want %v untouched", result.Applied, want)
		}
		if want := []string{"cpu.nice: seam failed"}; !reflect.DeepEqual(result.Dropped, want) {
			t.Errorf("Dropped = %v, want %v untouched — a failure to observe is never a drop", result.Dropped, want)
		}
		if len(result.Unknown) != 3 || result.Unknown[0] != "an earlier unknown" {
			t.Fatalf("Unknown = %v, want the pre-existing entry plus one per requested key", result.Unknown)
		}
	})

	// The input Plan must be unchanged by either call: Confirm takes a Plan by
	// value, and appending into a shared backing array would corrupt the
	// caller's own copy.
	if want := []string{"cpu.affinity=0-3"}; !reflect.DeepEqual(base.Applied, want) {
		t.Errorf("the input plan's Applied became %v, want %v", base.Applied, want)
	}
	if want := []string{"an earlier unknown"}; !reflect.DeepEqual(base.Unknown, want) {
		t.Errorf("the input plan's Unknown became %v, want %v", base.Unknown, want)
	}
}

// TestConfirmClassifiesInTheRequestedOrderNotAMapOrder pins that the journal
// strings come out in Plan.Requested's own slice order, on both the
// classify and the all-unknown path. These strings are read by a person off a
// journal line, so their order is output.
//
// What the three keys discriminate is SORTING: they are inserted so that
// insertion order and sorted order disagree (sorting would move memory.high to
// the front), so a classifier that sorted plan.Requested fails here. Plan.Requested is a slice, so a Go-map
// iteration order is not representable.
func TestConfirmClassifiesInTheRequestedOrderNotAMapOrder(t *testing.T) {
	plan := planRequesting(
		"tevel-worker-x",
		confirmReq{"memory.swap.max", "0"},
		confirmReq{"memory.max", "12G"},
		confirmReq{"memory.high", "8G"},
	)
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		return map[string]string{
			"cgroup":          "/user.slice/x/tevel-worker-x.scope",
			"memory.swap.max": "0",
			"memory.max":      "12884901888",
			"memory.high":     "8589934592",
		}
	}

	result := Confirm(plan, 123, &platform)

	want := []string{
		"memory.swap.max=0 (kernel: 0)",
		"memory.max=12G (kernel: 12884901888)",
		"memory.high=8G (kernel: 8589934592)",
	}
	if !reflect.DeepEqual(result.Applied, want) {
		t.Fatalf("Applied = %v, want %v", result.Applied, want)
	}

	// Same order on the unknown path, which walks Requested too.
	gone, _ := fakePlatform()
	gone.ReadCgroup = func(pid int, unit string) map[string]string { return nil }
	unconfirmed := Confirm(plan, 123, &gone)
	keys := make([]string, 0, len(unconfirmed.Unknown))
	for _, entry := range unconfirmed.Unknown {
		keys = append(keys, entry[:len(entry)-len(": the process was gone before its cgroup could be read")])
	}
	if wantKeys := []string{"memory.swap.max", "memory.max", "memory.high"}; !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("unknown keys = %v, want %v", keys, wantKeys)
	}
}

// TestConfirmWithARealPlatformIsBoundedAndFailsClosed is the only test that
// reaches the nil-platform default, and it does so end to end: a pid that
// cannot exist means DefaultPlatform's readCgroup collapses to an empty map on
// every attempt, and DefaultPlatform's Sleep is the real time.Sleep.
//
// The wall-clock assertion is a loose BRACKET, not a measurement — it fails
// only if the poll did not really sleep (under half the budget) or blew out
// past four times it, because a loaded box oversleeps and this is a
// did-it-run check. The exact budget is pinned from the constants by
// TestConfirmPollBudgetIsBoundedInAbsoluteTime instead.
//
// Root-proof: /proc/-1 does not exist for any uid.
func TestConfirmWithARealPlatformIsBoundedAndFailsClosed(t *testing.T) {
	plan := planRequesting("tevel-worker-x", confirmReq{"memory.high", "8G"})

	start := time.Now()
	result := Confirm(plan, -1, nil)
	elapsed := time.Since(start)

	assertNoEntries(t, "Applied", result.Applied)
	assertNoEntries(t, "Dropped", result.Dropped)
	assertAny(t, result.Unknown, "the process was gone before its cgroup could be read")

	budget := ConfirmAttempts * ConfirmInterval
	if elapsed < budget/2 {
		t.Errorf("Confirm returned after %v, well under the %v budget — the poll did not run", elapsed, budget)
	}
	// Generous upper bound: a loaded CI box oversleeps, and this is a
	// blowout check, not a stopwatch.
	if elapsed > 4*budget {
		t.Errorf("Confirm took %v, far past the %v budget", elapsed, budget)
	}
}

// --- the reason strings, pinned per corpus row ---

// confirmScenario is one row of that corpus, in a JSON-friendly shape
// decodes. Requested is a list of pairs rather than an object because its ORDER
// is part of what is being compared.
type confirmScenario struct {
	Name      string              `json:"-"`
	Unit      string              `json:"unit"`
	Requested [][2]string         `json:"requested"`
	Applied   []string            `json:"applied"`
	Dropped   []string            `json:"dropped"`
	Unknown   []string            `json:"unknown"`
	Reads     []map[string]string `json:"reads"`
}

// confirmOutcome is what Confirm reports for one scenario.
type confirmOutcome struct {
	Applied []string `json:"applied"`
	Dropped []string `json:"dropped"`
	Unknown []string `json:"unknown"`
	Reads   int      `json:"reads"`
}

// confirmCorpus is the corpus. Every arm of the trichotomy is here, and
// so is every distinct reason string, because the reasons are what a human acts
// on and the one part of this function no unit test can spell without copying
// the implementation.
var confirmCorpus = []confirmScenario{
	{
		Name:      "applied, two keys, in requested order",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}, {"memory.swap.max", "0"}},
		Reads: []map[string]string{{
			"cgroup":          "/user.slice/x/tevel-worker-x.scope",
			"memory.high":     "8589934592",
			"memory.swap.max": "0",
		}},
	},
	{
		Name:      "the headline undelegated scope: matched, empty, dropped",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}, {"memory.max", "12G"}},
		Reads:     []map[string]string{{"cgroup": "/user.slice/x/tevel-worker-x.scope"}},
	},
	{
		Name:      "an ancestor scope that never matches: unknown, naming both scopes",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads: []map[string]string{{
			"cgroup":      "/user.slice/user-1000.slice/session-2.scope",
			"memory.high": "1073741824",
		}},
	},
	{
		Name:      "a collected scope: unknown, with the collected wording",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads:     []map[string]string{{"cgroup": "/user.slice/tevel-worker-x.scope (deleted)"}},
	},
	{
		Name:      "no readable cgroup at all: unknown, the process was gone",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads:     []map[string]string{{}},
	},
	{
		Name:      "no unit: unknown without polling",
		Unit:      "",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads: []map[string]string{{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "8589934592",
		}},
	},
	{
		Name:      "a control file still at the kernel default",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads: []map[string]string{{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "max",
		}},
	},
	{
		Name: "explicitly unlimited requests against a scope with no control files",
		Unit: "tevel-worker-x",
		Requested: [][2]string{
			{"memory.high", "max"},
			{"memory.max", "MAX"},
			{"memory.swap.max", "Infinity"},
		},
		Reads: []map[string]string{{"cgroup": "/user.slice/x/tevel-worker-x.scope"}},
	},
	{
		Name:      "entries already on the plan survive a classification",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Applied:   []string{"cpu.affinity=0-3 (4 cpus)"},
		Dropped:   []string{"already dropped"},
		Unknown:   []string{"already unknown"},
		Reads: []map[string]string{{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope",
			"memory.high": "8589934592",
		}},
	},
	{
		// A path containing a single quote is rendered with %q (double
		// quoted, apostrophe unescaped).
		Name:      "a last-read path containing a single quote",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Applied:   []string{"cpu.nice=5"},
		Dropped:   []string{"already dropped"},
		Unknown:   []string{"already unknown"},
		Reads:     []map[string]string{{"cgroup": "/user.slice/x/it's-not-ours.scope"}},
	},
	{
		// Both quote characters present: %q backslash-escapes the interior
		// double quotes.
		Name:      "a last-read path containing both quote characters",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads:     []map[string]string{{"cgroup": `/user.slice/x/it's-"weird".scope`}},
	},
	{
		// U+0130 (LATIN CAPITAL LETTER I WITH DOT ABOVE) lowers under Go's
		// simple case mapping to a bare "i", so this value spells "infinity"
		// and is unlimited. Written as a \u escape so the byte sequence is
		// legible in the source rather than only in a renderer.
		Name:      "a requested value with a dotted capital I spelling infinity",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "INF\u0130NITY"}},
		Reads:     []map[string]string{{"cgroup": "/user.slice/x/tevel-worker-x.scope"}},
	},
	{
		Name:      "a leaf nested below the scope is this spawn's own",
		Unit:      "tevel-worker-x",
		Requested: [][2]string{{"memory.high", "8G"}},
		Reads: []map[string]string{{
			"cgroup":      "/user.slice/x/tevel-worker-x.scope/leaf",
			"memory.high": "8589934592",
		}},
	},
	{
		// Three reads: an unreadable one, then a dangerous ancestor carrying
		// the very key requested, then the real scope. Pins the poll count as
		// well as the mixed applied/dropped verdict.
		Name: "a poll that walks past an unreadable read and a false-applied ancestor",
		Unit: "tevel-worker-x",
		Requested: [][2]string{
			{"memory.high", "8G"},
			{"memory.max", "12G"},
			{"memory.swap.max", "0"},
		},
		Reads: []map[string]string{
			{},
			{"cgroup": "/user.slice/user-1000.slice/session-2.scope", "memory.max": "2147483648"},
			{"cgroup": "/user.slice/x/tevel-worker-x.scope", "memory.max": "12884901888"},
		},
	},
}

// TestConfirmPinsTheJournalStrings runs the corpus through Confirm and pins
// each row's outcome (applied / dropped / unknown lists and the poll count) in
// its own golden.
//
// These strings are the whole product of this function: Plan's own doc comment
// states that Applied/Dropped/Unknown are human-readable, not machine-matched
// codes, so the wording IS the output. And they carry an em dash, quoted values,
// and an apostrophe inside a message that is itself sometimes quoted.
// Transcribing them by eye is exactly the kind of thing that is right until it
// isn't, so they are pinned by golden rather than asserted against a copy.
// Regenerate with SHACHAR_UPDATE_GOLDEN=1.
func TestConfirmPinsTheJournalStrings(t *testing.T) {
	for i, scenario := range confirmCorpus {
		t.Run(scenario.Name, func(t *testing.T) {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err := enc.Encode(runConfirmScenario(scenario)); err != nil {
				t.Fatalf("encode the outcome: %v", err)
			}
			name := fmt.Sprintf("%02d-%s", i, goldenSlug.ReplaceAllString(scenario.Name, "-"))
			testutil.Golden(t, filepath.Join("testdata", "golden", "TestConfirmPinsTheJournalStrings", name+".golden"), buf.Bytes())
		})
	}
}

// goldenSlug maps a corpus row's name to a file-name-safe form.
var goldenSlug = regexp.MustCompile(`[^A-Za-z0-9]+`)

// runConfirmScenario is the Go half of the corpus: the canned-response
// walk through Confirm.
func runConfirmScenario(scenario confirmScenario) confirmOutcome {
	var requested []RequestedLimit
	for _, pair := range scenario.Requested {
		requested = append(requested, RequestedLimit{Key: pair[0], Value: pair[1]})
	}
	plan := Plan{
		Applied:   scenario.Applied,
		Dropped:   scenario.Dropped,
		Unknown:   scenario.Unknown,
		Requested: requested,
		Unit:      scenario.Unit,
	}

	reads := 0
	platform, _ := fakePlatform()
	platform.ReadCgroup = func(pid int, unit string) map[string]string {
		value := scenario.Reads[min(reads, len(scenario.Reads)-1)]
		reads++
		return value
	}

	result := Confirm(plan, 123, &platform)
	return confirmOutcome{
		Applied: toList(result.Applied),
		Dropped: toList(result.Dropped),
		Unknown: toList(result.Unknown),
		Reads:   reads,
	}
}
