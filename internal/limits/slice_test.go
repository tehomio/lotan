package limits

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// --- slice_cgroup_dir ---------------------------------------------------

func TestSliceCgroupDirResolvesViaSystemctlShow(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", "tevel-fleet.slice"},
		"/user.slice/user-1000.slice/tevel.slice/tevel-fleet.slice\n",
		0,
	)
	root := t.TempDir()

	dir, ok := SliceCgroupDir("tevel-fleet", platform, root)

	if !ok {
		t.Fatal("SliceCgroupDir reported not-found for a successful resolve")
	}
	want := filepath.Join(root, "sys/fs/cgroup/user.slice/user-1000.slice/tevel.slice/tevel-fleet.slice")
	if dir != want {
		t.Fatalf("SliceCgroupDir = %q, want %q", dir, want)
	}
}

// TestSliceCgroupDirCannotDistinguishItsFailureModes pins the shared
// not-found answer.
//
// All three collapse to the same (path, false): a failed command, a
// succeeding command with an empty answer (a unit that does not exist yet —
// must not be mistaken for the repo root), and a Run seam that returns an
// error. EnsureSlice's contract is that the caller cannot tell these apart,
// and the return shape enforces that by construction — there is no third
// value to carry a distinguishing reason.
func TestSliceCgroupDirCannotDistinguishItsFailureModes(t *testing.T) {
	prefix := []string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", "tevel-fleet.slice"}

	t.Run("failed command", func(t *testing.T) {
		platform, runner := fakePlatform()
		runner.Register(prefix, "", 1)
		if dir, ok := SliceCgroupDir("tevel-fleet", platform, t.TempDir()); ok || dir != "" {
			t.Fatalf("SliceCgroupDir = (%q, %v), want (\"\", false)", dir, ok)
		}
	})

	t.Run("empty answer", func(t *testing.T) {
		platform, runner := fakePlatform()
		runner.Register(prefix, "\n", 0)
		if dir, ok := SliceCgroupDir("tevel-fleet", platform, t.TempDir()); ok || dir != "" {
			t.Fatalf("SliceCgroupDir = (%q, %v), want (\"\", false)", dir, ok)
		}
	})

	t.Run("injected seam raising", func(t *testing.T) {
		platform, _ := fakePlatform()
		platform.Run = failingRunner{}
		if dir, ok := SliceCgroupDir("tevel-fleet", platform, t.TempDir()); ok || dir != "" {
			t.Fatalf("SliceCgroupDir = (%q, %v), want (\"\", false)", dir, ok)
		}
	})
}

// TestClassifySliceEmitsInRequestedSliceOrder pins that classifySlice's
// strings follow Requested's slice order, which here is NOT sorted
// (memory.swap.max before memory.high), with no control files present.
func TestClassifySliceEmitsInRequestedSliceOrder(t *testing.T) {
	requested := []RequestedLimit{{"memory.swap.max", "0"}, {"memory.high", "12G"}}
	plan := classifySlice("tevel-fleet.slice", requested, t.TempDir())

	if len(plan.Unknown) != 2 ||
		!strings.Contains(plan.Unknown[0], "memory.swap.max") ||
		!strings.Contains(plan.Unknown[1], "memory.high") {
		t.Fatalf("plan.Unknown = %v, want memory.swap.max then memory.high", plan.Unknown)
	}
}

// --- ensure_slice ---------------------------------------------------------

func registerSetProperty(runner *process.RecordingRunner, unit string, returncode int) {
	runner.Register([]string{"systemctl", "--user", "set-property", "--runtime", unit}, "", returncode)
}

func registerShow(runner *process.RecordingRunner, unit, controlGroup string) {
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", unit},
		controlGroup+"\n",
		0,
	)
}

// buildSliceDir creates root/sys/fs/cgroup/<controlGroup> and returns it.
func buildSliceDir(t *testing.T, root, controlGroup string) string {
	t.Helper()
	dir := filepath.Join(root, "sys", "fs", "cgroup", strings.TrimLeft(controlGroup, "/"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	return dir
}

func TestEnsureSliceWithNothingRequestedIsAnEmptyPlanAndNeverCallsTheRunner(t *testing.T) {
	platform, runner := fakePlatform()

	plan := EnsureSlice("tevel-fleet", SliceOptions{}, platform, "/")

	if !reflect.DeepEqual(plan, Plan{}) {
		t.Fatalf("EnsureSlice = %+v, want the zero Plan", plan)
	}
	if len(runner.Calls) != 0 {
		t.Fatalf("runner recorded %d calls, want 0: %v", len(runner.Calls), runner.Calls)
	}
}

func TestEnsureSliceCallsSetPropertyWithOnlyTheNonEmptyValues(t *testing.T) {
	root := t.TempDir()
	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", "/user.slice/tevel-fleet.slice")

	EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	calls := runner.CallsMatching("systemctl", "--user", "set-property")
	if len(calls) != 1 {
		t.Fatalf("got %d set-property calls, want 1: %v", len(calls), calls)
	}
	call := calls[0]
	if !containsElement(call, "MemoryHigh=12G") {
		t.Fatalf("set-property call %v does not contain MemoryHigh=12G", call)
	}
	for _, item := range call {
		if strings.HasPrefix(item, "MemorySwapMax=") {
			t.Fatalf("set-property call %v unexpectedly carries a MemorySwapMax", call)
		}
	}
}

func containsElement(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

// TestEnsureSliceTranslatesUnlimitedSpellingsToInfinityForSetProperty
//
// The other call site: `systemctl --user set-property … MemoryHigh=max` exits
// 1 on a real host identically to `systemd-run -p MemoryHigh=max`. Both
// spellings are legal input; only `infinity` may reach the argv.
func TestEnsureSliceTranslatesUnlimitedSpellingsToInfinityForSetProperty(t *testing.T) {
	for _, spelling := range []string{"max", "MAX", "infinity", "Infinity"} {
		t.Run(spelling, func(t *testing.T) {
			root := t.TempDir()
			controlGroup := "/user.slice/tevel-fleet.slice"
			dir := buildSliceDir(t, root, controlGroup)
			writeFile(t, filepath.Join(dir, "memory.high"), []byte("max"))

			platform, runner := fakePlatform()
			registerSetProperty(runner, "tevel-fleet.slice", 0)
			registerShow(runner, "tevel-fleet.slice", controlGroup)

			plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: spelling}, platform, root)

			calls := runner.CallsMatching("systemctl", "--user", "set-property")
			if len(calls) != 1 {
				t.Fatalf("got %d set-property calls, want 1", len(calls))
			}
			if !containsElement(calls[0], "MemoryHigh=infinity") {
				t.Fatalf("set-property call %v does not contain MemoryHigh=infinity", calls[0])
			}
			for _, item := range calls[0] {
				if strings.Contains(item, "MemoryHigh=max") {
					t.Fatalf("set-property call %v leaked the caller's own max spelling", calls[0])
				}
			}
			// requested keeps the caller's own spelling and short-circuits to
			// applied via classifySlice's unlimited branch, regardless of the
			// control file — proven separately below.
			got, ok := requestedValue(plan.Requested, "memory.high")
			if !ok || got != spelling {
				t.Fatalf("plan.Requested[memory.high] = %q, %v, want %q, true", got, ok, spelling)
			}
		})
	}
}

func TestEnsureSliceAppliedWhenTheControlFilesReadBackFinite(t *testing.T) {
	root := t.TempDir()
	controlGroup := "/user.slice/user-1000.slice/tevel.slice/tevel-fleet.slice"
	dir := buildSliceDir(t, root, controlGroup)
	writeFile(t, filepath.Join(dir, "memory.high"), []byte("12884901888"))
	writeFile(t, filepath.Join(dir, "memory.swap.max"), []byte("0"))

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G", MemorySwapMax: "0"}, platform, root)

	if plan.Unit != "tevel-fleet.slice" {
		t.Fatalf("plan.Unit = %q, want tevel-fleet.slice", plan.Unit)
	}
	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("plan.Unknown = %v, want empty", plan.Unknown)
	}
	assertAny(t, plan.Applied, "memory.high=12G")
	assertAny(t, plan.Applied, "12884901888")
	assertAny(t, plan.Applied, "memory.swap.max=0")
}

func TestEnsureSliceSetPropertyFailingDropsEveryRequestedKeyWithoutRaising(t *testing.T) {
	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 1)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G", MemorySwapMax: "0"}, platform, "/")

	if len(plan.ArgvPrefix) != 0 {
		t.Fatalf("plan.ArgvPrefix = %v, want empty", plan.ArgvPrefix)
	}
	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("plan.Unknown = %v, want empty", plan.Unknown)
	}
	if len(plan.Dropped) != 2 {
		t.Fatalf("plan.Dropped = %v, want 2 entries", plan.Dropped)
	}
	keys := map[string]bool{}
	for _, entry := range plan.Dropped {
		keys[strings.SplitN(entry, "=", 2)[0]] = true
	}
	want := map[string]bool{"memory.high": true, "memory.swap.max": true}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("dropped keys = %v, want %v", keys, want)
	}
}

// TestEnsureSliceSetPropertyRaisingDropsWithoutRaising: the same
// contract as Apply: an injected seam raising must never propagate.
func TestEnsureSliceSetPropertyRaisingDropsWithoutRaising(t *testing.T) {
	platform, _ := fakePlatform()
	platform.Run = failingRunner{}

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, "/")

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("plan.Unknown = %v, want empty", plan.Unknown)
	}
	if len(plan.Dropped) == 0 {
		t.Fatal("plan.Dropped is empty, want at least one entry naming the failure")
	}
	assertAny(t, plan.Dropped, "the runner itself broke")
}

func TestEnsureSliceUnresolvableControlGroupIsUnknownNotDropped(t *testing.T) {
	root := t.TempDir()
	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup", "--value", "tevel-fleet.slice"},
		"\n",
		0,
	)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 1 || !strings.HasPrefix(plan.Unknown[0], "memory.high: ") {
		t.Fatalf("plan.Unknown = %v, want one entry starting with \"memory.high: \"", plan.Unknown)
	}
}

// TestEnsureSliceMissingControlFileIsUnknownNotDropped: the
// headline undelegated-host shape for the slice: the directory resolves, but
// the memory.* file was never created at all. ensure_slice has no poll behind
// this read to prove the directory is trustworthy the way confirm does, so
// this must not be reported as a confirmed drop.
func TestEnsureSliceMissingControlFileIsUnknownNotDropped(t *testing.T) {
	root := t.TempDir()
	controlGroup := "/user.slice/tevel-fleet.slice"
	buildSliceDir(t, root, controlGroup) // no control files inside

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 1 {
		t.Fatalf("plan.Unknown = %v, want 1 entry", plan.Unknown)
	}
	if !strings.Contains(plan.Unknown[0], "memory.high") || !strings.Contains(plan.Unknown[0], "failed to observe") {
		t.Fatalf("plan.Unknown[0] = %q, want it to name memory.high and \"failed to observe\"", plan.Unknown[0])
	}
}

// TestEnsureSliceControlFileStillMaxIsDropped: the one true dropped
// case: the file exists and is readable, and it is still the kernel default.
func TestEnsureSliceControlFileStillMaxIsDropped(t *testing.T) {
	root := t.TempDir()
	controlGroup := "/user.slice/tevel-fleet.slice"
	dir := buildSliceDir(t, root, controlGroup)
	writeFile(t, filepath.Join(dir, "memory.high"), []byte("max"))

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("plan.Unknown = %v, want empty", plan.Unknown)
	}
	if len(plan.Dropped) != 1 || !strings.Contains(plan.Dropped[0], "memory.high") || !strings.Contains(plan.Dropped[0], "max") {
		t.Fatalf("plan.Dropped = %v, want one entry naming memory.high and max", plan.Dropped)
	}
}

// TestEnsureSliceTreatsAnExplicitUnlimitedRequestAsAlwaysApplied pins the
// unlimited-value short-circuit: without it a slice DELIBERATELY set to max —
// applied successfully, read back exactly as requested — would be reported
// dropped with a delegation-failure message. An explicitly unlimited request
// must be applied, case-insensitively, regardless of what the kernel's own
// control file says — including when it genuinely reads back "max".
func TestEnsureSliceTreatsAnExplicitUnlimitedRequestAsAlwaysApplied(t *testing.T) {
	for _, requested := range []string{"max", "MAX", "infinity", "Infinity"} {
		t.Run(requested, func(t *testing.T) {
			root := t.TempDir()
			controlGroup := "/user.slice/tevel-fleet.slice"
			dir := buildSliceDir(t, root, controlGroup)
			writeFile(t, filepath.Join(dir, "memory.high"), []byte("max"))

			platform, runner := fakePlatform()
			registerSetProperty(runner, "tevel-fleet.slice", 0)
			registerShow(runner, "tevel-fleet.slice", controlGroup)

			plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: requested}, platform, root)

			if len(plan.Dropped) != 0 {
				t.Fatalf("[%s] plan.Dropped = %v, want empty", requested, plan.Dropped)
			}
			if len(plan.Unknown) != 0 {
				t.Fatalf("[%s] plan.Unknown = %v, want empty", requested, plan.Unknown)
			}
			assertAny(t, plan.Applied, "memory.high")
		})
	}
}

// TestEnsureSliceUnlimitedRequestIsAppliedEvenWithNoControlFileAtAll is the
// other half of the unlimited-value short-circuit: applied regardless of
// whether the control file exists at all.
func TestEnsureSliceUnlimitedRequestIsAppliedEvenWithNoControlFileAtAll(t *testing.T) {
	root := t.TempDir()
	controlGroup := "/user.slice/tevel-fleet.slice"
	buildSliceDir(t, root, controlGroup) // no control files inside

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "max"}, platform, root)

	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 0 {
		t.Fatalf("plan.Unknown = %v, want empty", plan.Unknown)
	}
	assertAny(t, plan.Applied, "memory.high=max")
	assertAny(t, plan.Applied, "unset")
}

// TestEnsureSliceSurvivesANonUTF8ControlFile: os.ReadFile is happy with the
// bytes, so classification needs an explicit utf8.Valid check to take the
// unknown branch.
func TestEnsureSliceSurvivesANonUTF8ControlFile(t *testing.T) {
	root := t.TempDir()
	controlGroup := "/user.slice/tevel-fleet.slice"
	dir := buildSliceDir(t, root, controlGroup)
	writeFile(t, filepath.Join(dir, "memory.high"), []byte("\xff\xfe bad"))

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 1 {
		t.Fatalf("plan.Unknown = %v, want 1 entry", plan.Unknown)
	}
}

// TestEnsureSliceReadErrorIsUnknownUnderAnyUID is the root-proof companion the
// package spec calls for: CI runs `go test -count=1 ./...` as uid 0 with no -v, so a
// chmod-based unreadable-control-file test would silently vanish there. A
// path component longer than 255 bytes returns ENAMETOOLONG identically for
// uid 0 and uid 1000 (measured, and re-measured under `unshare -r`), which
// reaches classifySlice's read-error branch — not the missing-file branch —
// without depending on privilege at all.
//
// The distinction matters: a stat failure other than "does not exist",
// including ENAMETOOLONG, is turned into "failed to observe — <err>" rather
// than "no <key> file at <path>". This proves the read-error branch is taken
// rather than folding both into a generic "missing".
func TestEnsureSliceReadErrorIsUnknownUnderAnyUID(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("a", 300))
	controlGroup := "/user.slice/tevel-fleet.slice"

	platform, runner := fakePlatform()
	registerSetProperty(runner, "tevel-fleet.slice", 0)
	registerShow(runner, "tevel-fleet.slice", controlGroup)

	plan := EnsureSlice("tevel-fleet", SliceOptions{MemoryHigh: "12G"}, platform, root)

	if len(plan.Applied) != 0 {
		t.Fatalf("plan.Applied = %v, want empty", plan.Applied)
	}
	if len(plan.Dropped) != 0 {
		t.Fatalf("plan.Dropped = %v, want empty", plan.Dropped)
	}
	if len(plan.Unknown) != 1 {
		t.Fatalf("plan.Unknown = %v, want 1 entry", plan.Unknown)
	}
	if strings.Contains(plan.Unknown[0], "no memory.high file at") {
		t.Fatalf("plan.Unknown[0] = %q, took the missing-file branch instead of the read-error branch", plan.Unknown[0])
	}
	// Prove the fixture actually provokes the kernel refusal rather than an
	// ordinary ENOENT that would pass for the wrong reason.
	controlFile := filepath.Join(root, "sys/fs/cgroup/user.slice/tevel-fleet.slice/memory.high")
	if _, err := os.Stat(controlFile); err == nil || !strings.Contains(err.Error(), "file name too long") {
		t.Fatalf("fixture did not produce ENAMETOOLONG: %v", err)
	}
}
