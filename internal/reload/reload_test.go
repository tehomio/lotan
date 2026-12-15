package reload

// These tests cover SourceWatch, Preflight, RestartArgv, Restart and
// ReloadIfChanged at the unit level, plus a direct test of AnnounceStart.
// Driving the whole loop through the CLI is not this package's to do: the
// conductor's use of the watch is proven in internal/conductor/reload_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// workingCandidate is a scratch "binary": a shell script that answers both
// --help and the `config` preflight probe successfully. It ignores argv and
// exits 0 for every invocation.
const workingCandidate = "#!/bin/sh\necho ok\nexit 0\n"

// configFailingCandidate answers --help with exit 0 but fails the `config`
// preflight probe with a non-zero exit and stderr message.
const configFailingCandidate = "#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then\n\techo ok\n\texit 0\nfi\necho 'shachar: invalid configuration' 1>&2\nexit 2\n"

// brokenCandidate answers --help with a non-zero exit and a one-line
// stderr message, standing in for a half-saved file: the thing a
// preflight must catch before ever exec-ing into it.
const brokenCandidate = "#!/bin/sh\necho boom: broken 1>&2\nexit 3\n"

// newConfig is a Config over a fresh temp repo, with the environment
// override LayerPaths reads cleared so a developer's own
// TEVEL_SCHEDULER_CONFIG never leaks into these tests.
//
// HOME is a private temporary directory, so the home layout the layer paths
// resolve through never touches the developer's ~/.shachar, and the state
// directory is a deliberate non-legacy path beside the repository rather than
// the checkout-local .scheduler the legacy guard refuses once it holds
// anything.
func newConfig(t *testing.T) config.Config {
	t.Helper()
	t.Setenv(config.ConfigPathEnv, "")
	t.Setenv(config.LegacyConfigPathEnv, "")
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil { // a home others can write is refused
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	return config.Config{RepoRoot: repo, StateDir: repo + "-state"}
}

// newCandidate writes body as an executable scratch file and returns its
// path.
func newCandidate(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "candidate")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write candidate: %v", err)
	}
	return path
}

// withCandidate substitutes the exePath seam for the duration of the
// calling test, so WatchedPaths, Preflight and RestartArgv all treat path
// as "the running executable" without this test binary needing to be a
// valid restart target itself.
func withCandidate(t *testing.T, path string) {
	t.Helper()
	prev := exePath
	exePath = func() (string, error) { return path, nil }
	t.Cleanup(func() { exePath = prev })
}

func newWatch(t *testing.T, cfg config.Config) *SourceWatch {
	t.Helper()
	w, err := New(cfg, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return w
}

func writeCandidate(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// discardRestartNotice swaps restartNotice for io.Discard so a test that
// exercises the restart-succeeded path does not leak "scheduler source
// changed — restarting into it" onto the real, shared stdout — which in CI
// is one process's stdout for the whole `go test` run.
func discardRestartNotice(t *testing.T) {
	t.Helper()
	prev := restartNotice
	restartNotice = io.Discard
	t.Cleanup(func() { restartNotice = prev })
}

func eventNames(es []events.Event) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Event
	}
	return out
}

// -- the watch ---------------------------------------------------------

func TestAnUntouchedTreeAsksForNothing(t *testing.T) {
	cfg := newConfig(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	w := newWatch(t, cfg)

	if got := w.Poll(); got != (Decision{}) {
		t.Errorf("Poll() = %+v, want a zero Decision", got)
	}
}

func TestAnEditAsksForARestart(t *testing.T) {
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	writeCandidate(t, candidate, workingCandidate+"# edited\n")

	if got := w.Poll(); !got.Restart {
		t.Errorf("Poll() = %+v, want Restart after an edit", got)
	}
}

func TestARewriteWithIdenticalBytesDoesNotRestart(t *testing.T) {
	// A formatter or a checkout that restores identical bytes must not cost
	// every scheduler a restart.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	writeCandidate(t, candidate, workingCandidate)

	if got := w.Poll(); got.Restart {
		t.Errorf("Poll() = %+v, want no restart for an identical rewrite", got)
	}
}

func TestAConfigEditAsksForARestart(t *testing.T) {
	// Also covers a config layer that did not exist at construction time
	// starting to exist — the Go analogue of a new module appearing, since
	// the watched set here is the executable plus whichever config layers
	// are present, not a directory of many source files.
	cfg := newConfig(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	w := newWatch(t, cfg)

	layer := filepath.Join(cfg.RepoRoot, config.NeutralConfigRelPath)
	if err := os.WriteFile(layer, []byte("poll_interval_seconds = 5\n"), 0o644); err != nil {
		t.Fatalf("write config layer: %v", err)
	}

	if got := w.Poll(); !got.Restart {
		t.Errorf("Poll() = %+v, want Restart after a config edit", got)
	}
}

// -- WatchFor, the entry point a loop caller actually uses -----------------

func TestWatchForReturnsNilWhenDisabled(t *testing.T) {
	// enabled=false must short-circuit before ever touching New/WatchedPaths
	// — no candidate needs to exist at all for this branch.
	cfg := newConfig(t)

	got, err := WatchFor(cfg, false, "")
	if err != nil {
		t.Fatalf("WatchFor(disabled) error = %v, want nil", err)
	}
	if got != nil {
		t.Errorf("WatchFor(disabled) = %v, want nil", got)
	}
}

func TestWatchForBuildsAWatchWhenEnabled(t *testing.T) {
	// enabled=true delegates to New: same baseline, and it behaves like any
	// other SourceWatch afterward (an untouched tree still asks for
	// nothing).
	cfg := newConfig(t)
	withCandidate(t, newCandidate(t, workingCandidate))

	got, err := WatchFor(cfg, true, "")
	if err != nil {
		t.Fatalf("WatchFor(enabled) error = %v, want nil", err)
	}
	if got == nil {
		t.Fatal("WatchFor(enabled) = nil, want a *SourceWatch")
	}

	paths, err := WatchedPaths(cfg, "")
	if err != nil {
		t.Fatalf("WatchedPaths: %v", err)
	}
	if want := Fingerprint(paths); got.Baseline() != want {
		t.Errorf("WatchFor(enabled).Baseline() = %q, want %q (matching New)", got.Baseline(), want)
	}
	if decision := got.Poll(); decision != (Decision{}) {
		t.Errorf("WatchFor(enabled).Poll() = %+v, want a zero Decision for an untouched tree", decision)
	}
}

// -- the preflight -------------------------------------------------------

func TestABrokenCandidateIsRefusedNotStarted(t *testing.T) {
	// The whole point: one broken save must not take down every scheduler.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	writeCandidate(t, candidate, brokenCandidate)

	got := w.Poll()
	if got.Restart {
		t.Fatalf("Poll() = %+v, want no restart for a broken candidate", got)
	}
	if !strings.Contains(got.Refused, "does not start") {
		t.Errorf("Refused = %q, want it to contain %q", got.Refused, "does not start")
	}
}

func TestARefusalIsReportedOnceNotEveryPoll(t *testing.T) {
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	writeCandidate(t, candidate, brokenCandidate)

	if got := w.Poll(); got.Refused == "" {
		t.Fatal("first Poll() after a break did not refuse")
	}
	if got := w.Poll(); got.Refused != "" {
		t.Errorf("second Poll() on the SAME broken version refused again: %q", got.Refused)
	}
}

func TestSuccessResetsTheRefusedBookkeeping(t *testing.T) {
	// Regression against a mutant that drops `w.refused = ""` on the
	// success path. Without the reset, refusing the SAME broken content a
	// second time — after a successful poll in between — would be silently
	// swallowed by the refused-once gate, since that gate is keyed only on
	// the fingerprint of the current content, and this broken content
	// hashes to the exact same fingerprint both times.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	writeCandidate(t, candidate, brokenCandidate)
	if got := w.Poll(); got.Refused == "" {
		t.Fatal("first break did not refuse")
	}

	writeCandidate(t, candidate, workingCandidate+"# fixed\n")
	if got := w.Poll(); !got.Restart {
		t.Fatalf("Poll() after fixing = %+v, want Restart", got)
	}

	writeCandidate(t, candidate, brokenCandidate) // the SAME broken content as before
	if got := w.Poll(); got.Refused == "" {
		t.Error("Poll() after a success in between did not re-refuse the SAME broken content; w.refused was not reset")
	}
}

func TestAConfigThatNoLongerLoadsIsRefused(t *testing.T) {
	cfg := newConfig(t)
	withCandidate(t, newCandidate(t, configFailingCandidate))
	w := newWatch(t, cfg)

	layer := filepath.Join(cfg.RepoRoot, config.NeutralConfigRelPath)
	if err := os.WriteFile(layer, []byte("[zellij\n"), 0o644); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}

	got := w.Poll()
	if got.Restart {
		t.Fatalf("Poll() = %+v, want no restart", got)
	}
	if !strings.Contains(got.Refused, "configuration no longer loads") {
		t.Errorf("Refused = %q, want it to contain %q", got.Refused, "configuration no longer loads")
	}
}

func TestPreflightValidatesConfigWithTheCandidateBinary(t *testing.T) {
	t.Run("accepts config rejected by the old in-process loader", func(t *testing.T) {
		cfg := newConfig(t)
		explicit := filepath.Join(t.TempDir(), "override.toml")
		if err := os.WriteFile(explicit, []byte("[worker]\nharness = \"future-harness\"\n"), 0o644); err != nil {
			t.Fatalf("write explicit config: %v", err)
		}
		if _, err := config.Load(cfg.RepoRoot, explicit); err == nil {
			t.Fatal("in-process config.Load unexpectedly accepted future-harness; fixture does not exercise candidate validation")
		}

		// Candidate accepts --help and verifies the exact global-flags-before-subcommand
		// argv for `config`.
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ] && [ "$#" -eq 1 ]; then
	echo "usage: shachar"
	exit 0
fi
if [ "$1" = "--repo" ] && [ "$2" = %q ] && [ "$3" = "--config" ] && [ "$4" = %q ] && [ "$5" = "config" ] && [ "$#" -eq 5 ]; then
	echo '{}'
	exit 0
fi
echo "unexpected argv: $*" 1>&2
exit 9
`, cfg.RepoRoot, explicit)
		candidate := newCandidate(t, script)

		if got := Preflight(candidate, cfg, explicit); got != "" {
			t.Errorf("Preflight() = %q, want empty when candidate accepts config", got)
		}
	})

	t.Run("refuses with scrubbed last stderr line when candidate rejects config", func(t *testing.T) {
		cfg := newConfig(t)
		script := "#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then\n\texit 0\nfi\nprintf 'early\\n\\033[2Jshachar: unknown key \"future_key\"\\n' 1>&2\nexit 2\n"
		candidate := newCandidate(t, script)

		got := Preflight(candidate, cfg, "")
		want := `configuration no longer loads: [2Jshachar: unknown key "future_key"`
		if got != want {
			t.Errorf("Preflight() = %q, want %q", got, want)
		}
	})
}

func TestADeletedCandidateIsRefused(t *testing.T) {
	// Deleting the candidate is not a syntax error anywhere; the spawn
	// failure still catches it. There is
	// only one file to lose here.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)

	if err := os.Remove(candidate); err != nil {
		t.Fatalf("remove candidate: %v", err)
	}

	got := w.Poll()
	if got.Restart {
		t.Fatalf("Poll() = %+v, want no restart for a deleted candidate", got)
	}
	if !strings.Contains(got.Refused, "could not be started for checking") {
		t.Errorf("Refused = %q, want it to contain %q", got.Refused, "could not be started for checking")
	}
}

// TestUnresolvableWatchedSetIsRefusedOnceThenRecovers exercises Poll's OTHER
// refusal path — WatchedPaths itself failing, e.g. because the running
// executable was deleted out from under the process — which has no
// fingerprint to key a refused-once gate on, so it is keyed on the error
// text via watchedSetErr instead. Without that guard this refuses (and
// journals scheduler.reload_refused, via ReloadIfChanged) every single
// poll, forever, for as long as the executable stays unresolvable.
func TestUnresolvableWatchedSetIsRefusedOnceThenRecovers(t *testing.T) {
	cfg := newConfig(t)
	boom := errors.New("boom: cannot resolve")
	prev := exePath
	exePath = func() (string, error) { return "", boom }
	t.Cleanup(func() { exePath = prev })

	// Built directly rather than via New/WatchFor, which would fail for the
	// same reason being tested here.
	w := &SourceWatch{cfg: cfg}

	if got := w.Poll(); got.Refused == "" {
		t.Fatal("first Poll() with an unresolvable executable did not refuse")
	}
	if got := w.Poll(); got.Refused != "" {
		t.Errorf("second Poll() with the SAME unresolvable executable refused again: %q", got.Refused)
	}

	// Recovery: once WatchedPaths can succeed again, a LATER recurrence of
	// the same failure must be reported again rather than staying silenced
	// forever.
	candidate := newCandidate(t, workingCandidate)
	exePath = func() (string, error) { return candidate, nil }
	if got := w.Poll(); got.Refused != "" {
		t.Errorf("Poll() after recovery unexpectedly refused: %q", got.Refused)
	}

	exePath = func() (string, error) { return "", boom }
	if got := w.Poll(); got.Refused == "" {
		t.Error("Poll() after a recovered success did not re-refuse the same unresolvable executable")
	}
}

// -- Fingerprint, directly --------------------------------------------------

func TestFingerprintIncludesThePathNotJustContent(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("same content"), 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.WriteFile(b, []byte("same content"), 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}

	if Fingerprint([]string{a}) == Fingerprint([]string{b}) {
		t.Error("Fingerprint ignored the path: two different paths with identical content hashed the same")
	}
}

func TestFingerprintIsOrderIndependent(t *testing.T) {
	// The watched set is sorted before hashing, so a caller's slice order
	// (e.g. WatchedPaths' fixed exe-then-layers order versus any other
	// composition) never changes the value.
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("a-content"), 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.WriteFile(b, []byte("b-content"), 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}

	forward := Fingerprint([]string{a, b})
	reverse := Fingerprint([]string{b, a})
	if forward != reverse {
		t.Errorf("Fingerprint([a, b]) = %q, Fingerprint([b, a]) = %q, want the same value regardless of input order",
			forward, reverse)
	}
}

// -- the import probe, directly --------------------------------------------

func TestProbeStartCatchesANonZeroExit(t *testing.T) {
	candidate := newCandidate(t, brokenCandidate)
	got := probeStart(candidate)
	if !strings.Contains(got, "does not start") {
		t.Errorf("probeStart(broken) = %q, want it to contain %q", got, "does not start")
	}
	if !strings.Contains(got, "boom: broken") {
		t.Errorf("probeStart(broken) = %q, want the last stderr line %q", got, "boom: broken")
	}
}

// A lone "\r", NEL or U+2028 ends the reported line as "\n" does, and an
// escape in what is left is scrubbed before it can reach the operator's
// terminal (tevel-m9zu6.178).
func TestProbeStartReportsOnlyTheScrubbedLastLineAcrossEveryLineBreak(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nprintf 'early\\r\\302\\205mid\\342\\200\\250\\033[2Jboom: broken' 1>&2\nexit 3\n")
	if got, want := probeStart(candidate), "does not start: [2Jboom: broken"; got != want {
		t.Errorf("probeStart = %q, want %q", got, want)
	}
}

// TestProbeStartTimesOutOnAHangingCandidate genuinely exercises the timeout
// branch — PreflightTimeout is shrunk to 100ms for the duration of this
// test rather than the real 30s, so the wait is real but short. "exec sleep"
// (not a bare "sleep" the shell would fork) so killing the timed-out process
// kills the actual sleeper instead of orphaning it.
func TestProbeStartTimesOutOnAHangingCandidate(t *testing.T) {
	hang := newCandidate(t, "#!/bin/sh\nexec sleep 60\n")

	prevTimeout := PreflightTimeout
	PreflightTimeout = 100 * time.Millisecond
	t.Cleanup(func() { PreflightTimeout = prevTimeout })

	got := probeStart(hang)
	if !strings.Contains(got, "could not be started for checking") {
		t.Errorf("probeStart(hang) = %q, want it to contain %q", got, "could not be started for checking")
	}
	if !strings.Contains(got, "timed out") {
		t.Errorf("probeStart(hang) = %q, want it to mention a timeout", got)
	}
}

// TestProbeStartDoesNotWaitForAnOrphanedGrandchild is a regression test for
// a real bug: a candidate that exits 0 immediately but
// backgrounds a child before doing so leaves that grandchild holding
// stdout/stderr's pipe open. Without probeWaitDelay, probeStart tracked the
// GRANDCHILD's lifetime exactly rather than any timeout this package
// controls, and — because the deadline had long since passed by the time
// Run() unblocked — reported a candidate that had actually succeeded as a
// false timeout refusal. Both consequences are asserted here: bounded wall
// time, and a true ("") result.
//
// The grandchild (`sleep 5`) is deliberately left running past the end of
// this test — that is the scenario, not a leak this test can avoid — and is
// reparented to init once its shell parent exits; it finishes on its own
// and harms nothing.
func TestProbeStartDoesNotWaitForAnOrphanedGrandchild(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nsleep 5 &\nexit 0\n")

	prevTimeout := PreflightTimeout
	prevWaitDelay := probeWaitDelay
	PreflightTimeout = 3 * time.Second
	probeWaitDelay = 100 * time.Millisecond
	t.Cleanup(func() {
		PreflightTimeout = prevTimeout
		probeWaitDelay = prevWaitDelay
	})

	start := time.Now()
	got := probeStart(candidate)
	elapsed := time.Since(start)

	if got != "" {
		t.Errorf("probeStart(grandchild-holding-pipe) = %q, want empty — the candidate itself exited 0", got)
	}
	if elapsed > 2*time.Second {
		t.Errorf("probeStart took %s, want it bounded by probeWaitDelay (100ms), not the grandchild's 5s sleep", elapsed)
	}
}

// TestProbeStartTreatsACleanExitAsSuccessEvenAfterTheContextExpires is a
// second regression row for the SAME bug as the test above, needed because
// that one cannot observe the fix's check ORDER: there, probeWaitDelay
// (100ms) is far shorter than PreflightTimeout (3s), so Run() always
// returns well before ctx could expire, and ctx.Err() is nil either way —
// checking it before or after the exit-0 result makes no difference.
//
// Here PreflightTimeout is shorter than probeWaitDelay, so by the time
// Run() actually returns (bounded by probeWaitDelay, since the direct
// child — and hence WaitDelay's own timer — starts almost immediately,
// well before PreflightTimeout elapses), ctx has ALREADY independently
// expired: ctx.Err() reports context.DeadlineExceeded even though nothing
// was ever killed. A candidate that checked ctx.Err() before the exit-0
// result would misreport this exact case as a timeout — the original
// defect, reproduced deliberately rather than by accident.
func TestProbeStartTreatsACleanExitAsSuccessEvenAfterTheContextExpires(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nsleep 1 &\nexit 0\n")

	prevTimeout := PreflightTimeout
	prevWaitDelay := probeWaitDelay
	PreflightTimeout = 50 * time.Millisecond
	probeWaitDelay = 300 * time.Millisecond
	t.Cleanup(func() {
		PreflightTimeout = prevTimeout
		probeWaitDelay = prevWaitDelay
	})

	if got := probeStart(candidate); got != "" {
		t.Errorf("probeStart(...) = %q, want empty — the candidate exited 0 even though "+
			"PreflightTimeout (50ms) had already elapsed by the time Run() returned (~300ms)", got)
	}
}

// An endless writer is killed at the output cap and refused, well inside
// PreflightTimeout, rather than captured until the timeout (tevel-zngke: an
// uncapped buffer accumulated 686 MiB inside a 3s probe). "exec yes" so the
// kill reaches the writer itself.
func TestProbeStartRefusesACandidateThatNeverStopsWriting(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nexec yes\n")

	prevTimeout := PreflightTimeout
	PreflightTimeout = 10 * time.Second
	t.Cleanup(func() { PreflightTimeout = prevTimeout })

	start := time.Now()
	got := probeStart(candidate)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("probeStart took %s, want the cap to kill the candidate long before PreflightTimeout", elapsed)
	}
	want := fmt.Sprintf("does not start: wrote more than %d bytes to stdout answering --help", maxProbeOutputBytes)
	if got != want {
		t.Errorf("probeStart(endless writer) = %q, want %q", got, want)
	}
}

// What probeCommand keeps of an over-cap stream is bounded by the cap.
func TestProbeCommandKeepsNoMoreThanTheCap(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nexec yes\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result := probeCommand(ctx, candidate, "--help")
	if result.overflowed != "stdout" {
		t.Errorf("overflowed = %q, want %q", result.overflowed, "stdout")
	}
	if len(result.stdout) != maxProbeOutputBytes {
		t.Errorf("kept %d bytes of stdout, want exactly the cap %d", len(result.stdout), maxProbeOutputBytes)
	}
}

// A candidate that exits 0 having written past the cap is still refused: the
// probe kept only part of what it said, so it never observed the candidate.
// The cap is shrunk so the candidate can finish before the kill lands.
func TestProbeStartRefusesAnOverCapCandidateEvenWhenItExitsZero(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nprintf '0123456789abcdef' 1>&2\nexit 0\n")

	prevCap := maxProbeOutputBytes
	maxProbeOutputBytes = 8
	t.Cleanup(func() { maxProbeOutputBytes = prevCap })

	if got, want := probeStart(candidate), "does not start: wrote more than 8 bytes to stderr answering --help"; got != want {
		t.Errorf("probeStart = %q, want %q", got, want)
	}
}

// One unterminated multi-megabyte stderr line once became a 57 MB refusal
// reason; it is now refused by the cap with a short reason of its own.
func TestProbeStartAnUnterminatedHugeLineYieldsAShortReason(t *testing.T) {
	candidate := newCandidate(t, "#!/bin/sh\nhead -c 3000000 /dev/zero | tr '\\0' x 1>&2\nexit 3\n")

	got := probeStart(candidate)
	if len(got) > 200 || !strings.Contains(got, "stderr") {
		t.Errorf("probeStart(huge line) = %d bytes %.120q, want a short refusal naming stderr", len(got), got)
	}
}

func TestCapReasonLeavesAShortReasonAlone(t *testing.T) {
	reason := "the package does not start: boom"
	if got := capReason(reason); got != reason {
		t.Errorf("capReason(%q) = %q, want it unchanged", reason, got)
	}
	exact := strings.Repeat("é", maxReasonRunes)
	if got := capReason(exact); got != exact {
		t.Errorf("capReason(exactly maxReasonRunes code points) changed it")
	}
}

func TestCapReasonCutsALongReasonOnACodePointAndSaysSo(t *testing.T) {
	reason := strings.Repeat("é", maxReasonRunes+10)
	got := capReason(reason)
	want := fmt.Sprintf("%s… [truncated from %d bytes]", strings.Repeat("é", maxReasonRunes), len(reason))
	if got != want {
		t.Errorf("capReason(long) = %d bytes, want %d bytes", len(got), len(want))
	}
	if !utf8.ValidString(got) {
		t.Error("capReason(long) is not valid UTF-8: the cut landed mid-encoding")
	}
}

// refusingPoller is an inert Poller that only ever refuses (never Restart,
// per Poller's own constraint on fakes).
type refusingPoller struct{ reason string }

func (p refusingPoller) Poll() Decision { return Decision{Refused: p.reason} }

// Whatever Poller produced it, the reason reaching notify and the journal is
// capped (tevel-zngke).
func TestReloadIfChangedCapsTheJournalledReason(t *testing.T) {
	cfg := newConfig(t)
	huge := strings.Repeat("x", 5<<20)

	st := store.New(cfg, nil)
	var notified []string
	ReloadIfChanged(refusingPoller{reason: huge}, st, func(msg string) { notified = append(notified, msg) })

	want := capReason(huge)
	if len(want) >= len(huge) {
		t.Fatal("the fixture is not over the cap")
	}
	if len(notified) != 1 || !strings.HasSuffix(notified[0], want) {
		t.Errorf("notify was not given the capped reason")
	}
	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if len(got) != 1 || got[0].Event != events.SchedulerReloadRefused {
		t.Fatalf("journal events = %v, want exactly [%s]", eventNames(got), events.SchedulerReloadRefused)
	}
	if reason, _ := got[0].Data["reason"].(string); reason != want {
		t.Errorf("journalled reason is %d bytes, want the capped %d", len(reason), len(want))
	}
}

// -- the exec --------------------------------------------------------------

func TestRestartArgvGoesThroughTheResolvedExecutable(t *testing.T) {
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		resolved = candidate
	}

	got := RestartArgv([]string{"loop", "--interval", "5"})
	want := []string{resolved, "loop", "--interval", "5"}
	if len(got) != len(want) {
		t.Fatalf("RestartArgv(...) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("RestartArgv(...) = %v, want %v", got, want)
		}
	}

	t.Run("nil argv falls back to this process' own args", func(t *testing.T) {
		got := RestartArgv(nil)
		if len(got) == 0 || got[0] != resolved {
			t.Fatalf("RestartArgv(nil)[0] = %v, want %q", got, resolved)
		}
		if len(got)-1 != len(os.Args[1:]) {
			t.Errorf("RestartArgv(nil) carried %d args, want %d (len(os.Args[1:]))",
				len(got)-1, len(os.Args[1:]))
		}
	})
}

func TestRestartArgvFallsBackToOsArgsZeroWhenUnresolvable(t *testing.T) {
	prev := exePath
	exePath = func() (string, error) { return "", errors.New("boom: cannot resolve") }
	t.Cleanup(func() { exePath = prev })

	got := RestartArgv([]string{"loop"})
	if len(got) != 2 || got[0] != os.Args[0] || got[1] != "loop" {
		t.Fatalf("RestartArgv([loop]) = %v, want [%q loop]", got, os.Args[0])
	}
}

// TestExecReallyReplacesTheProcess proves the mechanism itself, not a mock
// of it, by exercising the REAL Restart function — never mocked — inside a
// disposable subprocess.
//
// WHAT IS GENUINELY EXERCISED HERE, and what is not: this test spawns a
// subprocess of the compiled test binary itself (the standard way to give a
// process-image-replacing code path somewhere disposable to run, without
// taking the whole `go test` run down with it — running Restart in THIS
// process would replace the process every other test in this package runs
// in). That subprocess calls the real Restart, with only restartArgvFunc
// substituted so the re-exec target is itself rather than a synthesized
// argv0. What that proves: syscall.Exec really replaces the process image
// in place (same pid, "first process" and "second process" below never both
// return) rather than forking one. What it does NOT prove: that
// ReloadIfChanged's own call to Restart (via doRestart) is reached in the
// production wiring — that thread is proven separately, with doRestart
// swapped for a panic, by TestReloadIfChangedJournalsAReloadBeforeItExecs
// below; a real re-exec and a real journal write cannot both be observed
// from one process without ending it before the assertions run.
func TestExecReallyReplacesTheProcess(t *testing.T) {
	const helperEnv = "SHACHAR_RELOAD_REEXEC_HELPER"
	const restartedEnv = "SHACHAR_RELOAD_ALREADY_RESTARTED"

	if os.Getenv(helperEnv) != "" {
		reexecHelperMain(restartedEnv)
		return
	}

	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(testBin, "-test.run=^TestExecReallyReplacesTheProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper subprocess failed: %v\n%s", err, out)
	}

	got := string(out)
	if !strings.Contains(got, "first process") {
		t.Errorf("missing %q in helper output:\n%s", "first process", got)
	}
	if !strings.Contains(got, "second process") {
		t.Errorf("missing %q in helper output:\n%s", "second process", got)
	}
	if strings.Contains(got, "UNREACHABLE") {
		t.Errorf("Restart returned instead of replacing the process:\n%s", got)
	}
}

// reexecHelperMain runs only inside the subprocess TestExecReallyReplacesTheProcess
// spawns of itself.
func reexecHelperMain(restartedEnv string) {
	if os.Getenv(restartedEnv) != "" {
		fmt.Println("second process", os.Getpid())
		return
	}
	if err := os.Setenv(restartedEnv, "1"); err != nil {
		fmt.Println("could not set env:", err)
		return
	}
	fmt.Println("first process", os.Getpid())

	self, err := os.Executable()
	if err != nil {
		fmt.Println("could not resolve self:", err)
		return
	}
	restartArgvFunc = func([]string) []string {
		return []string{self, "-test.run=^TestExecReallyReplacesTheProcess$"}
	}

	if err := Restart(nil); err != nil {
		fmt.Println("Restart failed:", err)
		return
	}
	fmt.Println("UNREACHABLE")
}

// -- the loop's use of it ---------------------------------------------------

func TestReloadIfChangedJournalsAReloadBeforeItExecs(t *testing.T) {
	// The handover has to be in the journal before the exec: the process
	// after it is a new one, and cannot write what the old one did not.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)
	writeCandidate(t, candidate, workingCandidate+"# edited\n")

	discardRestartNotice(t)

	type execed struct{}
	prev := doRestart
	doRestart = func([]string) error { panic(execed{}) }
	t.Cleanup(func() { doRestart = prev })

	st := store.New(cfg, nil)

	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("ReloadIfChanged returned instead of (simulated) exec-ing")
			}
			if _, ok := r.(execed); !ok {
				panic(r)
			}
		}()
		ReloadIfChanged(w, st, nil)
	}()

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if names := eventNames(got); len(names) != 1 || names[0] != events.SchedulerReloaded {
		t.Fatalf("journal events = %v, want exactly [%s]", names, events.SchedulerReloaded)
	}
}

func TestReloadIfChangedJournalsARefusalAndKeepsRunning(t *testing.T) {
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)
	writeCandidate(t, candidate, brokenCandidate)

	prev := doRestart
	doRestart = func([]string) error {
		t.Fatal("must not exec into broken code")
		return nil
	}
	t.Cleanup(func() { doRestart = prev })

	st := store.New(cfg, nil)
	var notified []string
	ReloadIfChanged(w, st, func(msg string) { notified = append(notified, msg) })

	if len(notified) != 1 || !strings.Contains(notified[0], "will not start") {
		t.Errorf("notify calls = %v, want one containing %q", notified, "will not start")
	}

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if names := eventNames(got); len(names) != 1 || names[0] != events.SchedulerReloadRefused {
		t.Fatalf("journal events = %v, want exactly [%s]", names, events.SchedulerReloadRefused)
	}
}

func TestNoWatchMeansNoJournalAndNoExec(t *testing.T) {
	cfg := newConfig(t)

	prev := doRestart
	doRestart = func([]string) error {
		t.Fatal("reload was disabled; must not exec")
		return nil
	}
	t.Cleanup(func() { doRestart = prev })

	st := store.New(cfg, nil)
	ReloadIfChanged(nil, st, func(string) { t.Fatal("must not notify with no watch") })

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("journal events = %v, want none", eventNames(got))
	}
}

// TestANilSourceWatchInAPollerIsStillDisabled covers the shape WatchFor
// hands a caller that stores its watch as a [Poller]: WatchFor answers a NIL
// *SourceWatch for "reloading is switched off", and assigning that into an
// interface field produces a NON-nil Poller carrying a nil pointer. The plain
// `watch == nil` guard cannot see it, and Poll on a nil receiver dereferences
// nil — so switching reloading off would panic in the caller's loop rather
// than doing nothing.
func TestANilSourceWatchInAPollerIsStillDisabled(t *testing.T) {
	cfg := newConfig(t)

	prev := doRestart
	doRestart = func([]string) error {
		t.Fatal("reload was disabled; must not exec")
		return nil
	}
	t.Cleanup(func() { doRestart = prev })

	disabled, err := WatchFor(cfg, false, "")
	if err != nil {
		t.Fatalf("WatchFor(disabled) error = %v, want nil", err)
	}
	var watch Poller = disabled
	if disabled != nil {
		t.Fatal("expected a nil SourceWatch")
	}
	if v := reflect.ValueOf(watch); !v.IsValid() || v.Kind() != reflect.Pointer || !v.IsNil() {
		t.Fatal("the fixture is not the one this row exists for: the Poller is nil already")
	}

	st := store.New(cfg, nil)
	ReloadIfChanged(watch, st, func(string) { t.Fatal("must not notify with reloading disabled") })

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("journal events = %v, want none", eventNames(got))
	}
}

func TestAFailedExecLeavesTheLoopRunning(t *testing.T) {
	// Convenience must never be the thing that takes a scheduler down.
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)
	writeCandidate(t, candidate, workingCandidate+"# edited\n")

	discardRestartNotice(t)

	prev := doRestart
	doRestart = func([]string) error {
		return &os.PathError{Op: "exec", Path: "gone", Err: os.ErrNotExist}
	}
	t.Cleanup(func() { doRestart = prev })

	st := store.New(cfg, nil)
	var notified []string
	ReloadIfChanged(w, st, func(msg string) { notified = append(notified, msg) })

	found := false
	for _, m := range notified {
		if strings.Contains(m, "could not restart") {
			found = true
		}
	}
	if !found {
		t.Errorf("notify calls = %v, want one containing %q", notified, "could not restart")
	}

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	names := eventNames(got)
	want := []string{events.SchedulerReloaded, events.SchedulerReloadRefused}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] {
		t.Fatalf("journal events = %v, want %v", names, want)
	}
}

// -- proving a restart took -------------------------------------------------

func TestAnnounceStartRecordsPidAndArgv(t *testing.T) {
	// Otherwise the only evidence a loop is alive is output nobody flushed.
	cfg := newConfig(t)
	st := store.New(cfg, nil)

	if err := AnnounceStart(st); err != nil {
		t.Fatalf("AnnounceStart: %v", err)
	}

	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("journal events = %v, want exactly one record", eventNames(got))
	}
	record := got[0]
	if record.Event != events.SchedulerStarted {
		t.Errorf("event = %q, want %q", record.Event, events.SchedulerStarted)
	}

	// The journal round-trips numbers through json.Number, not the int
	// AnnounceStart wrote — this checks the VALUE it decodes to.
	pid, ok := record.Data["pid"].(json.Number)
	if !ok {
		t.Fatalf("data[pid] = %#v, want a json.Number", record.Data["pid"])
	}
	if n, err := pid.Int64(); err != nil || int(n) != os.Getpid() {
		t.Errorf("data[pid] = %v, want %d", pid, os.Getpid())
	}

	argv, ok := record.Data["argv"].([]any)
	if !ok || len(argv) != len(os.Args[1:]) {
		t.Errorf("data[argv] = %v, want length %d", record.Data["argv"], len(os.Args[1:]))
	}
}

// TestRestartRunsThePreExecHookBeforeTheExec proves a registered pre-exec
// hook (cmd/shachar's telemetry flush in production) runs before the exec, and
// that a panicking hook still lets the exec happen.
func TestRestartRunsThePreExecHookBeforeTheExec(t *testing.T) {
	for _, panics := range []bool{false, true} {
		var order []string
		withRestartSeams(t, &order)
		SetPreExec(func() {
			order = append(order, "hook")
			if panics {
				panic("flush blew up")
			}
		})
		if err := Restart([]string{"x"}); err == nil || err.Error() != "fake exec" {
			t.Fatalf("panics=%v: Restart = %v, want the fake exec's error", panics, err)
		}
		if strings.Join(order, ",") != "hook,exec" {
			t.Errorf("panics=%v: order = %v, want [hook exec]", panics, order)
		}
	}
}

// TestRestartWithoutAHookStillExecs proves no hook is the zero behaviour.
func TestRestartWithoutAHookStillExecs(t *testing.T) {
	var order []string
	withRestartSeams(t, &order)
	SetPreExec(nil)
	_ = Restart([]string{"x"})
	if strings.Join(order, ",") != "exec" {
		t.Errorf("order = %v, want [exec]", order)
	}
}

// withRestartSeams swaps package globals (sysExec, restartArgvFunc, preExec),
// so tests using it must not call t.Parallel.
func withRestartSeams(t *testing.T, order *[]string) {
	t.Helper()
	prevExec, prevArgv, prevHook := sysExec, restartArgvFunc, preExec
	t.Cleanup(func() { sysExec, restartArgvFunc, preExec = prevExec, prevArgv, prevHook })
	restartArgvFunc = func(argv []string) []string { return append([]string{"/bin/self"}, argv...) }
	sysExec = func(string, []string, []string) error {
		*order = append(*order, "exec")
		return errors.New("fake exec")
	}
}
