// Tests for Wrapper and ReleasePane: every
// outcome is asserted on the returned Outcome, never on a zellij snapshot —
// this package's whole contract is that it reports only whether SIGTERM was
// DELIVERED, and the caller proves the pane is actually gone against the
// next snapshot (see the package doc comment).
package terminate

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
)

func int64p(v int64) *int64 { return &v }

func alwaysTied(int64, string) error { return nil }

func TestTerminateWrapperMissingPidIsReportedWithoutAttemptingASignal(t *testing.T) {
	var calls []int
	kill := func(pid int, sig syscall.Signal) error {
		calls = append(calls, pid)
		return nil
	}

	outcome := Wrapper(nil, "terminal_9", KillOpener(kill), alwaysTied)

	if outcome != (Outcome{OK: false, Reason: "no wrapper pid on record"}) {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(calls) != 0 {
		t.Fatalf("kill called: %v", calls)
	}
}

// pid 0 is the caller's own process group and pid 1 is init — neither is
// ever a wrapper — and a pid above MaxInt32 is truncated by the kernel to its
// low 32 bits (1<<32 becomes 0), so all are refused before open or kill is called.
func TestTerminateWrapperPidOutsideTheKernelRangeIsTreatedAsNoPidOnRecordNotSignalled(t *testing.T) {
	var calls []int
	kill := func(pid int, sig syscall.Signal) error {
		calls = append(calls, pid)
		return nil
	}
	opens := 0
	open := func(pid int) (Process, error) { opens++; return KillOpener(kill)(pid) }

	for _, pid := range []int64{0, 1, math.MaxInt32 + 1, 1 << 32} {
		outcome := Wrapper(int64p(pid), "terminal_9", open, alwaysTied)
		if outcome != (Outcome{OK: false, Reason: "no wrapper pid on record"}) {
			t.Fatalf("pid %d: outcome = %+v", pid, outcome)
		}
	}
	if len(calls) != 0 || opens != 0 {
		t.Fatalf("kill called: %v, opens: %d", calls, opens)
	}
}

func TestTerminateWrapperLivePidIsSentSigtermAndReportedOK(t *testing.T) {
	type call struct {
		pid int
		sig syscall.Signal
	}
	var calls []call
	kill := func(pid int, sig syscall.Signal) error {
		calls = append(calls, call{pid, sig})
		return nil
	}

	outcome := Wrapper(int64p(4242), "terminal_9", KillOpener(kill), alwaysTied)

	if !outcome.OK {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(calls) != 1 || calls[0] != (call{4242, syscall.SIGTERM}) {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestTerminateWrapperPidAlreadyGoneIsReportedNotRaised(t *testing.T) {
	kill := func(pid int, sig syscall.Signal) error { return syscall.ESRCH }

	outcome := Wrapper(int64p(4242), "terminal_9", KillOpener(kill), alwaysTied)

	if outcome != (Outcome{OK: false, Reason: "wrapper 4242 is already gone"}) {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestTerminateWrapperPermissionErrorIsReportedWithItsErrnoTextNotRaised(t *testing.T) {
	kill := func(pid int, sig syscall.Signal) error { return syscall.EPERM }

	outcome := Wrapper(int64p(4242), "terminal_9", KillOpener(kill), alwaysTied)

	if outcome.OK {
		t.Fatalf("outcome = %+v", outcome)
	}
	if !strings.Contains(outcome.Reason, "4242") {
		t.Fatalf("reason missing pid: %q", outcome.Reason)
	}
	if !strings.Contains(outcome.Reason, syscall.EPERM.Error()) {
		t.Fatalf("reason missing errno text: %q", outcome.Reason)
	}
}

// errno 22 (EINVAL) deliberately, not ESRCH/EPERM: those are covered above
// by their own named-errno branch. This exercises the plain "other error"
// branch.
func TestTerminateWrapperGenericOSErrorIsReportedNotRaised(t *testing.T) {
	kill := func(pid int, sig syscall.Signal) error { return syscall.EINVAL }

	outcome := Wrapper(int64p(4242), "terminal_9", KillOpener(kill), alwaysTied)

	if outcome.OK {
		t.Fatalf("outcome = %+v", outcome)
	}
	if !strings.Contains(outcome.Reason, syscall.EINVAL.Error()) {
		t.Fatalf("reason missing errno text: %q", outcome.Reason)
	}
}

// -- ReleasePane: the reap policy, once ---------------------------

type fakeSnapshot struct {
	panes map[string]bool
}

func newFakeSnapshot(paneIDs ...string) *fakeSnapshot {
	panes := make(map[string]bool, len(paneIDs))
	for _, id := range paneIDs {
		panes[id] = true
	}
	return &fakeSnapshot{panes: panes}
}

func (f *fakeSnapshot) Pane(paneID string) (multiplexer.PaneInfo, bool) {
	if f.panes[paneID] {
		return multiplexer.PaneInfo{PaneID: paneID}, true
	}
	return multiplexer.PaneInfo{}, false
}

// recordingSnapshot counts Pane calls so a test can assert the snapshot was
// never consulted, distinct from asserting on the returned outcome alone.
type recordingSnapshot struct {
	calls int
}

func newRecordingSnapshot() *recordingSnapshot {
	return &recordingSnapshot{}
}

func (r *recordingSnapshot) Pane(paneID string) (multiplexer.PaneInfo, bool) {
	r.calls++
	return multiplexer.PaneInfo{}, false
}

type fakeCloser struct {
	closed [][2]string
	raises error
}

func (f *fakeCloser) ClosePane(paneID, restoreFocusTo string) error {
	if f.raises != nil {
		return f.raises
	}
	f.closed = append(f.closed, [2]string{paneID, restoreFocusTo})
	return nil
}

func killRecorder() (*[]int64, func(int, syscall.Signal) error) {
	calls := &[]int64{}
	return calls, func(pid int, sig syscall.Signal) error {
		*calls = append(*calls, int64(pid))
		return nil
	}
}

// The gate is load-bearing, not tidy. A recorded workerPID outlives its
// wrapper indefinitely, so signalling it unchecked sends SIGTERM to whatever
// process holds that number now — and because Wrapper reports OK for any
// kill that did not error, an unguarded success would ALSO skip the
// ClosePane fallback and leak a pane that really was still there.
func TestReleasePaneAPaneTheSnapshotNoLongerListsIsNeitherSignalledNorClosed(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()

	outcome, err := ReleasePane(closer, newFakeSnapshot(), "terminal_9", int64p(4242), ReleaseOptions{OpenProcess: KillOpener(kill), Tied: alwaysTied})

	if outcome != nil || err != nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(*calls) != 0 || len(closer.closed) != 0 {
		t.Fatalf("calls=%v closed=%v", *calls, closer.closed)
	}
}

// protect is the tick's supervisor pane, and it must short-circuit first —
// BEFORE the snapshot gate, not merely before signalling or closing. The
// protected pane is deliberately ABSENT from the snapshot here: if the
// snapshot gate ran first, it alone would already return nil for an absent
// pane, so a test that seeds the pane into the snapshot cannot tell "protect
// ran first" from "snapshot ran first". Recording Pane's call count is what
// proves the order, not just the outcome.
func TestReleasePaneAProtectedPaneIsLeftAloneWithoutEvenConsultingTheSnapshot(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()
	snapshot := newRecordingSnapshot()

	outcome, err := ReleasePane(closer, snapshot, "terminal_1", int64p(4242),
		ReleaseOptions{Protect: "terminal_1", OpenProcess: KillOpener(kill), Tied: alwaysTied})

	if outcome != nil || err != nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(*calls) != 0 || len(closer.closed) != 0 {
		t.Fatalf("calls=%v closed=%v", *calls, closer.closed)
	}
	if snapshot.calls != 0 {
		t.Fatalf("Pane called %d times; the protect gate must short-circuit before the snapshot is ever consulted", snapshot.calls)
	}
}

// close-pane is a no-op with zero clients attached, so it is the fallback.
func TestReleasePaneAPresentPaneIsReapedBySignallingItsWrapperAndNeverClosed(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242), ReleaseOptions{OpenProcess: KillOpener(kill), Tied: alwaysTied})

	if err != nil || outcome == nil || !outcome.OK {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(*calls) != 1 || (*calls)[0] != 4242 {
		t.Fatalf("calls=%v", *calls)
	}
	if len(closer.closed) != 0 {
		t.Fatalf("closed=%v", closer.closed)
	}
}

// The panes that predate the pairing: nothing will close them on their own.
func TestReleasePaneAPaneWithNoWrapperPidFallsBackToClosingIt(t *testing.T) {
	closer := &fakeCloser{}

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", nil, ReleaseOptions{})

	if err != nil || outcome == nil || outcome.OK {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(closer.closed) != 1 || closer.closed[0] != ([2]string{"terminal_9", ""}) {
		t.Fatalf("closed=%v", closer.closed)
	}
}

// A caller whose answer is expensive — or can raise outside zellij — must
// not pay for it on the common route, where nothing is being focused.
func TestReleasePaneTheHomePaneIsOnlyAskedForOnTheFallbackPath(t *testing.T) {
	var asked int
	home := func() string {
		asked++
		return "terminal_1"
	}
	closer := &fakeCloser{}
	_, kill := killRecorder()

	_, _ = ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{HomePaneID: home, OpenProcess: KillOpener(kill), Tied: alwaysTied})
	if asked != 0 {
		t.Fatalf("asked = %d on the terminate-succeeded path", asked)
	}

	_, _ = ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", nil, ReleaseOptions{HomePaneID: home})
	if asked != 1 {
		t.Fatalf("asked = %d on the fallback path", asked)
	}
	if len(closer.closed) != 1 || closer.closed[0] != ([2]string{"terminal_9", "terminal_1"}) {
		t.Fatalf("closed=%v", closer.closed)
	}
}

func TestReleasePaneAnEmptyHomePaneIdRestoresFocusToNothingRatherThanToTheEmptyString(t *testing.T) {
	closer := &fakeCloser{}

	_, _ = ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", nil,
		ReleaseOptions{HomePaneID: func() string { return "" }})

	if len(closer.closed) != 1 || closer.closed[0] != ([2]string{"terminal_9", ""}) {
		t.Fatalf("closed=%v", closer.closed)
	}
}

// One route wants a report.errors entry, the other a line on stderr — and
// neither can be chosen here, which is why this propagates rather than
// swallowing it into the returned outcome.
func TestReleasePaneACloseThatRaisesPropagatesSoTheCallerCanChooseHowToReportIt(t *testing.T) {
	wantErr := errors.New("no client attached")
	closer := &fakeCloser{raises: wantErr}

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", nil, ReleaseOptions{})

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if outcome == nil || outcome.OK {
		t.Fatalf("outcome = %v", outcome)
	}
}

func TestReleasePaneARunWithNoPaneAtAllIsANoOp(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "", int64p(4242), ReleaseOptions{OpenProcess: KillOpener(kill), Tied: alwaysTied})

	if outcome != nil || err != nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("calls=%v", *calls)
	}
}

// -- ReleaseOptions.Tied -----------------------------------------------------

type tiedRecorder struct {
	answer error
	calls  [][2]any
}

func (r *tiedRecorder) fn(pid int64, paneID string) error {
	r.calls = append(r.calls, [2]any{pid, paneID})
	return r.answer
}

func TestReleasePaneAnUntiedPidIsNotSignalledAndThePaneIsClosedInstead(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()
	tied := &tiedRecorder{answer: ErrNotTied}
	homeAsked := 0

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242), ReleaseOptions{
		OpenProcess: KillOpener(kill), Tied: tied.fn,
		HomePaneID: func() string { homeAsked++; return "terminal_1" },
	})

	if err != nil || outcome == nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if *outcome != (Outcome{OK: false, Reason: "wrapper pid 4242 is not tied to pane terminal_9"}) {
		t.Fatalf("outcome = %+v", *outcome)
	}
	if len(*calls) != 0 {
		t.Fatalf("kill called: %v", *calls)
	}
	if len(closer.closed) != 1 || closer.closed[0] != ([2]string{"terminal_9", "terminal_1"}) || homeAsked != 1 {
		t.Fatalf("closed=%v homeAsked=%d", closer.closed, homeAsked)
	}
	if len(tied.calls) != 1 || tied.calls[0] != ([2]any{int64(4242), "terminal_9"}) {
		t.Fatalf("tied calls = %v", tied.calls)
	}
}

func TestReleasePaneAGoneWrapperIsReportedAsGoneNotUntied(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()
	gone := &fs.PathError{Op: "open", Path: "/proc/4242/environ", Err: syscall.ENOENT}
	tied := &tiedRecorder{answer: gone}

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242), ReleaseOptions{
		OpenProcess: KillOpener(kill), Tied: tied.fn,
		HomePaneID: func() string { return "terminal_1" },
	})

	if err != nil || outcome == nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if *outcome != (Outcome{OK: false, Reason: "wrapper 4242 is already gone"}) {
		t.Fatalf("outcome = %+v", *outcome)
	}
	if len(*calls) != 0 {
		t.Fatalf("kill called: %v", *calls)
	}
	if len(closer.closed) != 1 || closer.closed[0] != ([2]string{"terminal_9", "terminal_1"}) {
		t.Fatalf("closed=%v", closer.closed)
	}
}

func TestReleasePaneAnUnreadableTieIsReportedAsNotTied(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()
	tied := &tiedRecorder{answer: errors.New("permission denied")}

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{OpenProcess: KillOpener(kill), Tied: tied.fn})

	if err != nil || outcome == nil {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if *outcome != (Outcome{OK: false, Reason: "wrapper pid 4242 is not tied to pane terminal_9"}) {
		t.Fatalf("outcome = %+v", *outcome)
	}
	if len(*calls) != 0 || len(closer.closed) != 1 {
		t.Fatalf("kill=%v closed=%v", *calls, closer.closed)
	}
}

func TestReleasePaneATiedPidIsSignalledAsBefore(t *testing.T) {
	closer := &fakeCloser{}
	calls, kill := killRecorder()
	tied := &tiedRecorder{}

	outcome, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{OpenProcess: KillOpener(kill), Tied: tied.fn})

	if err != nil || outcome == nil || !outcome.OK {
		t.Fatalf("outcome=%v err=%v", outcome, err)
	}
	if len(*calls) != 1 || (*calls)[0] != 4242 || len(closer.closed) != 0 {
		t.Fatalf("calls=%v closed=%v", *calls, closer.closed)
	}
}

func TestReleasePaneTiedIsNotAskedWhenNothingWouldBeSignalled(t *testing.T) {
	noWrapper := &Outcome{OK: false, Reason: "no wrapper pid on record"}
	closedBare := [][2]string{{"terminal_9", ""}}
	cases := []struct {
		name        string
		paneID      string
		snap        PaneSource
		protect     string
		pid         *int64
		wantOutcome *Outcome
		wantClosed  [][2]string
	}{
		{"pane absent", "terminal_9", newFakeSnapshot(), "", int64p(4242), nil, nil},
		{"protected", "terminal_9", newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242), nil, nil},
		{"nil pid", "terminal_9", newFakeSnapshot("terminal_9"), "", nil, noWrapper, closedBare},
		{"pid 0", "terminal_9", newFakeSnapshot("terminal_9"), "", int64p(0), noWrapper, closedBare},
		{"pid 1", "terminal_9", newFakeSnapshot("terminal_9"), "", int64p(1), noWrapper, closedBare},
		{"pid MaxInt32+1", "terminal_9", newFakeSnapshot("terminal_9"), "", int64p(math.MaxInt32 + 1), noWrapper, closedBare},
		{"pid 1<<32", "terminal_9", newFakeSnapshot("terminal_9"), "", int64p(1 << 32), noWrapper, closedBare},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			closer := &fakeCloser{}
			calls, kill := killRecorder()
			tied := &tiedRecorder{answer: ErrNotTied}
			outcome, err := ReleasePane(closer, tc.snap, tc.paneID, tc.pid,
				ReleaseOptions{OpenProcess: KillOpener(kill), Tied: tied.fn, Protect: tc.protect})
			if err != nil {
				t.Fatal(err)
			}
			if len(tied.calls) != 0 || len(*calls) != 0 {
				t.Fatalf("tied=%v kill=%v", tied.calls, *calls)
			}
			if (outcome == nil) != (tc.wantOutcome == nil) || (outcome != nil && *outcome != *tc.wantOutcome) {
				t.Fatalf("outcome = %v, want %v", outcome, tc.wantOutcome)
			}
			if len(closer.closed) != len(tc.wantClosed) || (len(tc.wantClosed) > 0 && !slices.Equal(closer.closed, tc.wantClosed)) {
				t.Fatalf("closed = %v, want %v", closer.closed, tc.wantClosed)
			}
		})
	}
}

// -- open -> tie -> signal ordering, Tied nil, open errors -------------------

// orderLog is one shared, ordered call log that the Opener, Process and Tied fakes all append to.
type orderLog struct{ entries []string }

type logProcess struct {
	log       *orderLog
	signalErr error
}

func (p *logProcess) Signal(sig syscall.Signal) error {
	p.log.entries = append(p.log.entries, "signal("+sig.String()+")")
	return p.signalErr
}

func (p *logProcess) Close() error {
	p.log.entries = append(p.log.entries, "close")
	return nil
}

func (l *orderLog) opener(proc *logProcess, err error) Opener {
	return func(pid int) (Process, error) {
		l.entries = append(l.entries, fmt.Sprintf("open(%d)", pid))
		if err != nil {
			return nil, err
		}
		return proc, nil
	}
}

func (l *orderLog) tied(answer error) func(int64, string) error {
	return func(pid int64, paneID string) error {
		l.entries = append(l.entries, fmt.Sprintf("tied(%d,%s)", pid, paneID))
		return answer
	}
}

func TestWrapperOpensThenTiesThenSignalsThenClosesForATiedPid(t *testing.T) {
	log := &orderLog{}
	out := Wrapper(int64p(4242), "terminal_9", log.opener(&logProcess{log: log}, nil), log.tied(nil))
	if !out.OK {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"open(4242)", "tied(4242,terminal_9)", "signal(terminated)", "close"}
	if !slices.Equal(log.entries, want) {
		t.Fatalf("log = %v, want %v", log.entries, want)
	}
}

func TestWrapperOpensThenTiesThenClosesWithoutSignallingAnUntiedPid(t *testing.T) {
	log := &orderLog{}
	out := Wrapper(int64p(4242), "terminal_9", log.opener(&logProcess{log: log}, nil), log.tied(ErrNotTied))
	if out != (Outcome{OK: false, Reason: "wrapper pid 4242 is not tied to pane terminal_9"}) {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"open(4242)", "tied(4242,terminal_9)", "close"}
	if !slices.Equal(log.entries, want) {
		t.Fatalf("log = %v, want %v", log.entries, want)
	}
}

// The pid was opened, then the tie's /proc read found it gone (#1082's
// "already gone" from the tie check): reported as gone, never signalled, and
// the handle is still closed.
func TestWrapperATieThatFindsThePidGoneIsAlreadyGoneAndClosesUnsignalled(t *testing.T) {
	log := &orderLog{}
	gone := &fs.PathError{Op: "open", Path: "/proc/4242/environ", Err: syscall.ENOENT}
	out := Wrapper(int64p(4242), "terminal_9", log.opener(&logProcess{log: log}, nil), log.tied(gone))
	if out != (Outcome{OK: false, Reason: "wrapper 4242 is already gone"}) {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"open(4242)", "tied(4242,terminal_9)", "close"}
	if !slices.Equal(log.entries, want) {
		t.Fatalf("log = %v, want %v", log.entries, want)
	}
}

func TestWrapperASignalThatReportsESRCHAfterATrueTieIsAlreadyGoneAndStillCloses(t *testing.T) {
	log := &orderLog{}
	out := Wrapper(int64p(4242), "terminal_9", log.opener(&logProcess{log: log, signalErr: syscall.ESRCH}, nil), log.tied(nil))
	if out != (Outcome{OK: false, Reason: "wrapper 4242 is already gone"}) {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"open(4242)", "tied(4242,terminal_9)", "signal(terminated)", "close"}
	if !slices.Equal(log.entries, want) {
		t.Fatalf("log = %v, want %v", log.entries, want)
	}
}

func TestWrapperAnOpenErrorIsReportedWithoutAskingTied(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"esrch", syscall.ESRCH, "wrapper 4242 is already gone"},
		{"other", errors.New("boom"), "could not open wrapper 4242: boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &orderLog{}
			out := Wrapper(int64p(4242), "terminal_9", log.opener(nil, tc.err), log.tied(nil))
			if out != (Outcome{OK: false, Reason: tc.want}) {
				t.Fatalf("outcome = %+v", out)
			}
			if !slices.Equal(log.entries, []string{"open(4242)"}) {
				t.Fatalf("log = %v; tied must not be asked and nothing closed", log.entries)
			}
		})
	}
}

func TestReleasePaneAnOpenErrorFallsBackToClosingThePane(t *testing.T) {
	log := &orderLog{}
	closer := &fakeCloser{}
	out, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{OpenProcess: log.opener(nil, syscall.ESRCH), Tied: log.tied(nil)})
	if err != nil || out == nil || *out != (Outcome{OK: false, Reason: "wrapper 4242 is already gone"}) {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	if len(closer.closed) != 1 {
		t.Fatalf("closed = %v", closer.closed)
	}
}

func TestReleasePaneNilTiedNeverOpensAndFallsBackToClosingThePane(t *testing.T) {
	log := &orderLog{}
	closer := &fakeCloser{}
	out, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{OpenProcess: log.opener(&logProcess{log: log}, nil), Tied: nil})
	if err != nil || out == nil {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	if *out != (Outcome{OK: false, Reason: "wrapper pid 4242 is not tied to pane terminal_9"}) {
		t.Fatalf("outcome = %+v", *out)
	}
	if len(log.entries) != 0 {
		t.Fatalf("Opener was reached with Tied nil: %v", log.entries)
	}
	if len(closer.closed) != 1 {
		t.Fatalf("closed = %v", closer.closed)
	}
}

// Fixture honesty: the same fixture with a Tied DOES open and signal.
func TestReleasePaneAlwaysTiedFixtureOpensAndSignals(t *testing.T) {
	log := &orderLog{}
	closer := &fakeCloser{}
	out, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", int64p(4242),
		ReleaseOptions{OpenProcess: log.opener(&logProcess{log: log}, nil), Tied: alwaysTied})
	if err != nil || out == nil {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	if !out.OK || !slices.Equal(log.entries, []string{"open(4242)", "signal(terminated)", "close"}) {
		t.Fatalf("always-tied: out=%+v log=%v", *out, log.entries)
	}
	if len(closer.closed) != 0 {
		t.Fatalf("closed = %v", closer.closed)
	}
}

// unpinnedLogProcess is a logProcess that reports itself unpinned, as OpenPID's fallback does.
type unpinnedLogProcess struct{ *logProcess }

func (unpinnedLogProcess) unpinnedNote() string { return "pidfd_open: why" }

func TestWrapperNotesAnUnpinnedHandleOnEverySignalledOutcome(t *testing.T) {
	cases := []struct {
		name      string
		signalErr error
		want      Outcome
	}{
		{"delivered", nil, Outcome{OK: true, Reason: "sent SIGTERM to wrapper 4242 (unpinned: pidfd_open: why)"}},
		{"esrch", syscall.ESRCH, Outcome{OK: false, Reason: "wrapper 4242 is already gone (unpinned: pidfd_open: why)"}},
		{"other", errors.New("boom"), Outcome{OK: false, Reason: "could not signal wrapper 4242: boom (unpinned: pidfd_open: why)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &orderLog{}
			proc := unpinnedLogProcess{&logProcess{log: log, signalErr: tc.signalErr}}
			open := func(pid int) (Process, error) { return proc, nil }
			if out := Wrapper(int64p(4242), "terminal_9", open, log.tied(nil)); out != tc.want {
				t.Fatalf("outcome = %+v, want %+v", out, tc.want)
			}
		})
	}
}

// The note is only for an outcome that reached the signal: an untied pid opened unpinned says nothing about pinning.
func TestWrapperDoesNotNoteAnUnpinnedHandleThatWasNeverSignalled(t *testing.T) {
	log := &orderLog{}
	proc := unpinnedLogProcess{&logProcess{log: log}}
	open := func(pid int) (Process, error) { return proc, nil }
	out := Wrapper(int64p(4242), "terminal_9", open, log.tied(ErrNotTied))
	if out != (Outcome{OK: false, Reason: "wrapper pid 4242 is not tied to pane terminal_9"}) {
		t.Fatalf("outcome = %+v", out)
	}
}
