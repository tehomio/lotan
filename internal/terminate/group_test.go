// Tests for Group, KillGroupOpener and killGroupProcess (portable: no real process is signalled).
// Every refusal row asserts the exact Reason AND that the kill recorder is empty, because a
// not-OK Group outcome promises that nothing was signalled.
package terminate

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"syscall"
	"testing"
)

type groupKillCall struct {
	pid int
	sig syscall.Signal
}

// groupRig is one Group call's fakes: a recording kill, a getpgid answer, and an Opener wrapper
// that counts opens and closes of the handles it hands out.
type groupRig struct {
	kills   []groupKillCall
	killErr error
	pgid    func(int) (int, error)
	opens   int
	closes  int
	pgids   int // getpgid calls
}

func (r *groupRig) kill(pid int, sig syscall.Signal) error {
	r.kills = append(r.kills, groupKillCall{pid, sig})
	return r.killErr
}

type countedProcess struct {
	Process
	rig *groupRig
}

func (p countedProcess) Close() error { p.rig.closes++; return p.Process.Close() }

// GroupSignaller is NOT promoted through the embedded Process interface, so a wrapper handle must
// forward it explicitly; countedGroupProcess does.
type countedGroupProcess struct {
	countedProcess
	g GroupSignaller
}

func (p countedGroupProcess) LeadsGroup() (bool, error)          { return p.g.LeadsGroup() }
func (p countedGroupProcess) SignalGroup(s syscall.Signal) error { return p.g.SignalGroup(s) }

// counted wraps inner so every handle it opens is counted open and closed.
func (r *groupRig) counted(inner Opener) Opener {
	return func(pid int) (Process, error) {
		proc, err := inner(pid)
		if err != nil {
			return nil, err
		}
		r.opens++
		cp := countedProcess{Process: proc, rig: r}
		if g, ok := proc.(GroupSignaller); ok {
			return countedGroupProcess{countedProcess: cp, g: g}, nil
		}
		return cp, nil
	}
}

func (r *groupRig) groupOpener() Opener {
	return r.counted(KillGroupOpener(r.kill, func(pid int) (int, error) { r.pgids++; return r.pgid(pid) }))
}

func pgidIs(v int) func(int) (int, error) { return func(int) (int, error) { return v, nil } }

func pgidErr(err error) func(int) (int, error) { return func(int) (int, error) { return 0, err } }

func newRig(pgid func(int) (int, error)) *groupRig { return &groupRig{pgid: pgid} }

func TestGroupSignalsTheNegatedPidWithSIGTERMAndNothingElse(t *testing.T) {
	rig := newRig(pgidIs(4242))
	out := Group(int64p(4242), "terminal_9", rig.groupOpener(), alwaysTied)
	want := Outcome{OK: true, Reason: "sent SIGTERM to wrapper 4242's process group"}
	if out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
	if !slices.Equal(rig.kills, []groupKillCall{{-4242, syscall.SIGTERM}}) {
		t.Fatalf("kills = %v, want exactly [(-4242, SIGTERM)] and no positive-pid kill", rig.kills)
	}
	if rig.opens != 1 || rig.closes != 1 {
		t.Fatalf("opens=%d closes=%d, want 1 and 1", rig.opens, rig.closes)
	}
}

// Fixture honesty: the opener hands the pid it was given to getpgid and to kill, so the rows
// below are about the pid under test and not a constant.
func TestGroupUsesTheRecordedPidForGetpgidAndKill(t *testing.T) {
	var asked []int
	rig := newRig(func(pid int) (int, error) { asked = append(asked, pid); return pid, nil })
	if out := Group(int64p(77), "p", rig.groupOpener(), alwaysTied); !out.OK {
		t.Fatalf("outcome = %+v", out)
	}
	if !slices.Equal(asked, []int{77}) || !slices.Equal(rig.kills, []groupKillCall{{-77, syscall.SIGTERM}}) {
		t.Fatalf("getpgid asked %v, kills %v", asked, rig.kills)
	}
}

func TestGroupRefusalsReportTheirExactReasonAndSignalNothing(t *testing.T) {
	notTied := errors.New("environ names another pane")
	tests := []struct {
		name       string
		pid        *int64
		tied       func(int64, string) error
		pgid       func(int) (int, error)
		wantReason string
		wantOpens  int // handles opened (each must also be closed)
	}{
		{"nil pid", nil, alwaysTied, pgidIs(1), "no wrapper pid on record", 0},
		{"pid 0", int64p(0), alwaysTied, pgidIs(0), "no wrapper pid on record", 0},
		{"pid 1", int64p(1), alwaysTied, pgidIs(1), "no wrapper pid on record", 0},
		{"pid MaxInt32+1", int64p(math.MaxInt32 + 1), alwaysTied, pgidIs(1), "no wrapper pid on record", 0},
		{"pid 1<<32", int64p(1 << 32), alwaysTied, pgidIs(1), "no wrapper pid on record", 0},
		{"tied nil", int64p(4242), nil, pgidIs(4242), "wrapper pid 4242 is not tied to pane terminal_9", 0},
		{"tied says gone", int64p(4242), func(int64, string) error { return fmt.Errorf("read: %w", fs.ErrNotExist) }, pgidIs(4242),
			"wrapper 4242 is already gone", 1},
		{"tied says no", int64p(4242), func(int64, string) error { return notTied }, pgidIs(4242),
			"wrapper pid 4242 is not tied to pane terminal_9", 1},
		{"getpgid ESRCH", int64p(4242), alwaysTied, pgidErr(syscall.ESRCH), "wrapper 4242 is already gone", 1},
		{"getpgid EPERM", int64p(4242), alwaysTied, pgidErr(syscall.EPERM),
			"could not read the process group of wrapper 4242: operation not permitted", 1},
		{"leads another group", int64p(4242), alwaysTied, pgidIs(1), "wrapper 4242 does not lead its own process group", 1},
		{"leads the callers group", int64p(4242), alwaysTied, pgidIs(31337), "wrapper 4242 does not lead its own process group", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(tc.pgid)
			out := Group(tc.pid, "terminal_9", rig.groupOpener(), tc.tied)
			if want := (Outcome{OK: false, Reason: tc.wantReason}); out != want {
				t.Fatalf("outcome = %+v, want %+v", out, want)
			}
			if len(rig.kills) != 0 {
				t.Fatalf("kills = %v, want none", rig.kills)
			}
			if rig.opens != tc.wantOpens || rig.closes != tc.wantOpens {
				t.Fatalf("opens=%d closes=%d, want %d each", rig.opens, rig.closes, tc.wantOpens)
			}
			if tc.wantOpens == 0 && rig.pgids != 0 {
				t.Fatalf("getpgid called %d times, want none", rig.pgids)
			}
		})
	}
}

// Without the capability the handle cannot signal a group: KillOpener's handle (and OpenPID's
// unpinned fallback, see group_linux_test.go) fail closed even though the pid is tied.
func TestGroupRefusesAHandleWithoutTheGroupCapability(t *testing.T) {
	rig := newRig(pgidIs(4242))
	out := Group(int64p(4242), "terminal_9", rig.counted(KillOpener(rig.kill)), alwaysTied)
	want := Outcome{OK: false, Reason: "wrapper 4242's handle cannot signal a process group"}
	if out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
	if len(rig.kills) != 0 || rig.opens != 1 || rig.closes != 1 {
		t.Fatalf("kills=%v opens=%d closes=%d", rig.kills, rig.opens, rig.closes)
	}
}

func TestGroupOpenErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"ESRCH", fmt.Errorf("open: %w", syscall.ESRCH), "wrapper 4242 is already gone"},
		{"other", syscall.EMFILE, "could not open wrapper 4242: too many open files"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(pgidIs(4242))
			tiedCalls := 0
			out := Group(int64p(4242), "terminal_9",
				func(int) (Process, error) { return nil, tc.err },
				func(int64, string) error { tiedCalls++; return nil })
			if want := (Outcome{OK: false, Reason: tc.want}); out != want {
				t.Fatalf("outcome = %+v, want %+v", out, want)
			}
			if len(rig.kills) != 0 || tiedCalls != 0 {
				t.Fatalf("kills=%v tiedCalls=%d, want neither", rig.kills, tiedCalls)
			}
		})
	}
}

func TestGroupSignalFailures(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"ESRCH", fmt.Errorf("kill: %w", syscall.ESRCH), "process group 4242 is already gone"},
		{"EPERM", syscall.EPERM, "could not signal process group 4242: operation not permitted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(pgidIs(4242))
			rig.killErr = tc.err
			out := Group(int64p(4242), "terminal_9", rig.groupOpener(), alwaysTied)
			if want := (Outcome{OK: false, Reason: tc.want}); out != want {
				t.Fatalf("outcome = %+v, want %+v", out, want)
			}
			if !slices.Equal(rig.kills, []groupKillCall{{-4242, syscall.SIGTERM}}) {
				t.Fatalf("kills = %v, want the one attempted (-4242, SIGTERM)", rig.kills)
			}
			if rig.opens != 1 || rig.closes != 1 {
				t.Fatalf("opens=%d closes=%d", rig.opens, rig.closes)
			}
		})
	}
}

// The ordering contract: the tie is asked after the open and before any group question, and a
// refused tie never reaches getpgid.
func TestGroupOpensThenTiesThenReadsTheGroupThenSignals(t *testing.T) {
	var log []string
	kill := func(pid int, sig syscall.Signal) error {
		log = append(log, fmt.Sprintf("kill(%d,%s)", pid, sig))
		return nil
	}
	getpgid := func(pid int) (int, error) { log = append(log, fmt.Sprintf("getpgid(%d)", pid)); return pid, nil }
	inner := KillGroupOpener(kill, getpgid)
	open := func(pid int) (Process, error) { log = append(log, fmt.Sprintf("open(%d)", pid)); return inner(pid) }
	tied := func(pid int64, paneID string) error {
		log = append(log, fmt.Sprintf("tied(%d,%s)", pid, paneID))
		return nil
	}
	if out := Group(int64p(9), "terminal_3", open, tied); !out.OK {
		t.Fatalf("outcome = %+v", out)
	}
	want := []string{"open(9)", "tied(9,terminal_3)", "getpgid(9)", "kill(-9,terminated)"}
	if !slices.Equal(log, want) {
		t.Fatalf("calls = %q, want %q", log, want)
	}

	log = nil
	refuse := func(pid int64, paneID string) error { log = append(log, "tied"); return errors.New("no") }
	if out := Group(int64p(9), "terminal_3", open, refuse); out.OK {
		t.Fatalf("outcome = %+v", out)
	}
	if want := []string{"open(9)", "tied"}; !slices.Equal(log, want) {
		t.Fatalf("calls after a refused tie = %q, want %q", log, want)
	}
}

// killGroupProcess is the test handle, but it carries the same guard as the production one (pid
// <= 1, or above MaxInt32 where the kernel truncates it to the low 32 bits), so a test opener can
// never turn into kill(0) or kill(-1) either.
func TestKillGroupProcessRefusesPidsOutsideTheKernelRange(t *testing.T) {
	for _, pid := range []int{1, 0, -1, math.MaxInt32 + 1, 1 << 32} {
		t.Run(fmt.Sprint(pid), func(t *testing.T) {
			rig := newRig(pgidIs(pid))
			p, err := KillGroupOpener(rig.kill, rig.pgid)(pid)
			if err != nil {
				t.Fatal(err)
			}
			g, ok := p.(GroupSignaller)
			if !ok {
				t.Fatalf("%T does not implement GroupSignaller", p)
			}
			if err := g.SignalGroup(syscall.SIGTERM); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("SignalGroup = %v, want EINVAL", err)
			}
			if len(rig.kills) != 0 {
				t.Fatalf("kills = %v, want none", rig.kills)
			}
		})
	}
}

// Fixture honesty for the row above: a pid above 1 does reach the recorder, negated.
func TestKillGroupProcessSignalsTheNegatedPidAboveOne(t *testing.T) {
	rig := newRig(pgidIs(2))
	p, _ := KillGroupOpener(rig.kill, rig.pgid)(2)
	if err := p.(GroupSignaller).SignalGroup(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rig.kills, []groupKillCall{{-2, syscall.SIGHUP}}) {
		t.Fatalf("kills = %v", rig.kills)
	}
}
