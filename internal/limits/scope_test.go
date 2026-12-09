package limits

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// TestScopePropertiesEmitsOnlyNonEmptyValuesInOrder pins both halves of the
// comprehension: the empty ones are skipped, and the surviving ones keep the
// MemoryHigh, MemoryMax, MemorySwapMax order. The order is not cosmetic —
// MemoryHigh throttles via reclaim while MemoryMax SIGKILLs, so a transposed
// pair silently inverts which consequence a pane gets.
func TestScopePropertiesEmitsOnlyNonEmptyValuesInOrder(t *testing.T) {
	got := ScopeProperties("8G", "16G", "0")

	want := []string{"MemoryHigh=8G", "MemoryMax=16G", "MemorySwapMax=0"}
	if !slices.Equal(got, want) {
		t.Errorf("ScopeProperties = %v, want %v", got, want)
	}
	if got := ScopeProperties("", "", ""); len(got) != 0 {
		t.Errorf("ScopeProperties(all empty) = %v, want none", got)
	}
	if got := ScopeProperties("", "16G", ""); !slices.Equal(got, []string{"MemoryMax=16G"}) {
		t.Errorf("ScopeProperties = %v, want [MemoryMax=16G]", got)
	}
}

// TestScopeArgvBuildsTheFullInvocation pins the flag set exactly. Every flag
// carries a stated reason (--scope over --service, --collect, --quiet), so a
// dropped one is a behaviour change, not a formatting one.
func TestScopeArgvBuildsTheFullInvocation(t *testing.T) {
	got := ScopeArgv("u", []string{"MemoryHigh=8G"}, []string{"agent", "--flag"}, "/usr/bin/systemd-run", "")

	want := []string{
		"/usr/bin/systemd-run", "--user", "--scope", "--quiet", "--collect", "--unit=u",
		"-p", "MemoryHigh=8G", "--", "agent", "--flag",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScopeArgv = %v, want %v", got, want)
	}
}

func TestScopeArgvAppendsTheSliceFlagBeforeTheSeparator(t *testing.T) {
	argv := ScopeArgv("u", nil, []string{"true"}, "/usr/bin/systemd-run", "tevel-fleet")

	sliceIndex := slices.Index(argv, "--slice=tevel-fleet.slice")
	if sliceIndex < 0 {
		t.Fatalf("argv %v is missing --slice=tevel-fleet.slice", argv)
	}
	if separator := slices.Index(argv, "--"); sliceIndex >= separator {
		t.Fatalf("--slice at %d is not before -- at %d in %v", sliceIndex, separator, argv)
	}
}

// TestScopeArgvDoesNotAliasItsCaller pins that the returned slice cannot be
// grown into the caller's argv backing array. ScopeArgv appends to a slice it
// built itself, so this is only a hazard if someone rewrites it to append onto
// a parameter — a bug whose symptom would be one pane's argv appearing in
// another's.
func TestScopeArgvDoesNotAliasItsCaller(t *testing.T) {
	argv := make([]string, 1, 8)
	argv[0] = "agent"

	built := ScopeArgv("u", nil, argv, "/usr/bin/systemd-run", "")
	built[len(built)-1] = "clobbered"

	if argv[0] != "agent" {
		t.Fatalf("ScopeArgv aliased its caller's argv: %v", argv)
	}
}

// TestProbeScopeFailureNeverCarriesAnExecutable is the mirror: every failure
// arm must blank the executable, so a caller that reads Executable without
// checking Reason cannot spawn a binary the probe just rejected.
func TestProbeScopeFailureNeverCarriesAnExecutable(t *testing.T) {
	whichFails, _ := fakePlatform()
	whichFails.Which = func(string) (string, error) { return "", errors.New("boom") }

	notOnPath, _ := fakePlatform()
	notOnPath.Which = func(string) (string, error) { return "", nil }

	runFails, _ := fakePlatform()
	runFails.Run = failingRunner{}

	exitsNonZero, nonZeroRunner := fakePlatform()
	nonZeroRunner.Register([]string{systemdRun}, "", 1)

	for name, platform := range map[string]Platform{
		"which errors":       whichFails,
		"not on PATH":        notOnPath,
		"the run seam fails": runFails,
		"the probe exits 1":  exitsNonZero,
	} {
		t.Run(name, func(t *testing.T) {
			probe := ProbeScope([]string{"MemoryHigh=8G"}, platform, "")
			if probe.Reason == "" {
				t.Fatal("probe succeeded, want a reason")
			}
			if probe.Executable != "" {
				t.Fatalf("a failed probe carries executable %q", probe.Executable)
			}
		})
	}
}

// TestProbeScopeDistinguishesNotOnPathFromASeamFailure is the trichotomy's
// first appearance: "not found" and an exception from the seam
// produce DIFFERENT dropped reasons. Folding them — the tempting Go shape,
// where exec.LookPath's not-found IS an error — loses the one distinction an
// operator acts on ("install systemd" versus "your Which seam is broken").
func TestProbeScopeDistinguishesNotOnPathFromASeamFailure(t *testing.T) {
	notOnPath, _ := fakePlatform()
	notOnPath.Which = func(string) (string, error) { return "", nil }
	if got := ProbeScope(nil, notOnPath, "").Reason; got != "systemd-run is not on PATH" {
		t.Errorf("reason = %q, want %q", got, "systemd-run is not on PATH")
	}

	seamFails, _ := fakePlatform()
	seamFails.Which = func(string) (string, error) { return "", errors.New("boom") }
	if got := ProbeScope(nil, seamFails, "").Reason; got != "systemd-run failed: boom" {
		t.Errorf("reason = %q, want %q", got, "systemd-run failed: boom")
	}
}

// TestProbeScopeRunsTrueWithATransientProbeUnit pins what the probe actually
// executes: a `true` under a unit name of its own, with the caller's properties
// and the timeout, and NoCheck so a non-zero exit comes back as a result rather
// than an error.
func TestProbeScopeRunsTrueWithATransientProbeUnit(t *testing.T) {
	platform, runner := fakePlatform()

	ProbeScope([]string{"MemoryHigh=8G"}, platform, "tevel-fleet")

	if len(runner.Calls) != 1 {
		t.Fatalf("runner saw %d calls, want 1", len(runner.Calls))
	}
	call := runner.Calls[0]
	if call[len(call)-1] != "true" {
		t.Errorf("probe ran %v, want it to end in `true`", call)
	}
	if !slices.Contains(call, "-p") || !slices.Contains(call, "MemoryHigh=8G") {
		t.Errorf("probe %v did not carry the caller's properties", call)
	}
	if !slices.Contains(call, "--slice=tevel-fleet.slice") {
		t.Errorf("probe %v did not carry the slice name", call)
	}
	unitFlag := ""
	for _, item := range call {
		if strings.HasPrefix(item, "--unit=") {
			unitFlag = item
		}
	}
	if !strings.HasPrefix(unitFlag, "--unit=tevel-worker-probe-") {
		t.Errorf("probe unit flag = %q, want a tevel-worker-probe- name", unitFlag)
	}
}

// TestProbeScopeRunsWithNoCheckAndTheSystemdTimeout pins the Options the probe
// passes. NoCheck is load-bearing: without it a non-zero probe comes back as an
// ERROR from the runner, which lands in the "systemd-run failed" arm instead of
// the "systemd-run --user --scope failed" one, changing the journal text for
// the single most common real failure (no systemd user session).
func TestProbeScopeRunsWithNoCheckAndTheSystemdTimeout(t *testing.T) {
	platform, runner := fakePlatform()
	recorder := &optionsRecorder{RecordingRunner: runner}
	platform.Run = recorder

	ProbeScope(nil, platform, "")

	if len(recorder.Options) != 1 {
		t.Fatalf("recorded %d option sets, want 1", len(recorder.Options))
	}
	if !recorder.Options[0].NoCheck {
		t.Error("probe ran with NoCheck false")
	}
	if recorder.Options[0].Timeout != SystemdTimeout {
		t.Errorf("probe timeout = %v, want %v", recorder.Options[0].Timeout, SystemdTimeout)
	}
}

// TestProbeScopeUnitsAreUnique pins the random suffix. Two concurrent probes
// sharing a unit name would have one of them fail for a reason that has nothing
// to do with the host.
func TestProbeScopeUnitsAreUnique(t *testing.T) {
	platform, runner := fakePlatform()

	ProbeScope(nil, platform, "")
	ProbeScope(nil, platform, "")

	if len(runner.Calls) != 2 {
		t.Fatalf("runner saw %d calls, want 2", len(runner.Calls))
	}
	first, second := unitOf(runner.Calls[0]), unitOf(runner.Calls[1])
	if first == "" || first == second {
		t.Fatalf("two probes used unit %q and %q, want distinct non-empty names", first, second)
	}
}

func unitOf(call []string) string {
	for _, item := range call {
		if strings.HasPrefix(item, "--unit=") {
			return item
		}
	}
	return ""
}

// TestProbeScopeReasonCarriesTheFailedCommandsDescription pins that the
// non-zero arm renders the result rather than a bare "it failed": the whole
// point of the reason string is that an operator reads it out of a journal line
// and knows what systemd said.
func TestProbeScopeReasonCarriesTheFailedCommandsDescription(t *testing.T) {
	platform, runner := fakePlatform()
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: []string{systemdRun},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "Failed to connect to bus"},
	})

	probe := ProbeScope(nil, platform, "")

	if !strings.HasPrefix(probe.Reason, "systemd-run --user --scope failed: ") {
		t.Fatalf("reason = %q", probe.Reason)
	}
	if !strings.Contains(probe.Reason, "Failed to connect to bus") {
		t.Fatalf("reason %q does not carry what systemd said", probe.Reason)
	}
}

// TestLookPathTreatsAMissingBinaryAsNotFoundNotAnError pins the production
// Which's mapping of exec.LookPath's two outcomes.
func TestLookPathTreatsAMissingBinaryAsNotFoundNotAnError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	got, err := lookPath("definitely-not-a-real-binary-9f3a")

	if err != nil {
		t.Fatalf("lookPath returned an error for a missing binary: %v", err)
	}
	if got != "" {
		t.Fatalf("lookPath = %q, want the empty string", got)
	}
}

// TestLookPathTreatsARelativeResolutionAsFound pins the ErrDot handling.
//
// Go's exec.LookPath returns a path ALONGSIDE exec.ErrDot when the name
// resolved through a relative PATH entry (the empty entry below means "."),
// and honouring ErrDot as an error would turn an ordinary operator PATH
// misconfiguration into "systemd-run failed"; it is found, and ProbeScope then
// makes it absolute.
//
// Root-proof: it only depends on PATH and the cwd.
func TestLookPathTreatsARelativeResolutionAsFound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fake-systemd-run"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	t.Chdir(dir)
	// An EMPTY PATH entry is the operator misconfiguration in question:
	// PATH=":..." resolves against the CWD.
	t.Setenv("PATH", ":"+dir)

	got, err := lookPath("fake-systemd-run")

	if err != nil {
		t.Fatalf("lookPath returned an error for a relative resolution: %v", err)
	}
	if got == "" {
		t.Fatal("lookPath treated a relative resolution as not found")
	}
	// ProbeScope makes it absolute next; what matters here is that the name
	// came back at all.
	absolute, err := filepath.Abs(got)
	if err != nil || !filepath.IsAbs(absolute) {
		t.Fatalf("filepath.Abs(%q) = %q, %v", got, absolute, err)
	}
}

// failingRunner is a Runner whose every call fails at the seam level, standing
// in for a broken Run seam.
type failingRunner struct{}

func (failingRunner) Run([]string, process.Options) (process.CommandResult, error) {
	return process.CommandResult{}, errors.New("the runner itself broke")
}

// optionsRecorder wraps a RecordingRunner and additionally records the Options
// each call was made with — RecordingRunner keeps only the argv.
type optionsRecorder struct {
	*process.RecordingRunner
	Options []process.Options
}

func (r *optionsRecorder) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.Options = append(r.Options, opts)
	return r.RecordingRunner.Run(argv, opts)
}
