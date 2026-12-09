// Package terminate is the reap-side half of `--close-on-exit` — the
// release policy: snapshot gate, tie check, terminate the wrapper, fall back
// to closing the pane, report what was done. It imports nothing from the
// rest of this module beyond internal/multiplexer, for the PaneInfo type its
// PaneSource interface names (and multiplexer.TieEnvKeys, for tie.go). tie.go
// reads /proc/<pid>/environ: a recorded pid is signalled only when its
// environment names the pane (Linux-effective; elsewhere the read errors and
// the check fails closed). The pid is opened as a pidfd BEFORE that check and
// signalled through the pidfd (pidfd_linux.go), so the check and the signal
// are about the same process. On Linux this package imports
// golang.org/x/sys/unix for that.
//
// Two lessons shape this package:
//
//   - DELIVERY, NEVER DEATH. Wrapper reports only whether SIGTERM was
//     DELIVERED, never whether the wrapper (or the pane) actually died. The
//     caller proves the pane is gone against the NEXT zellij snapshot, not
//     against this call's return value. No waiting, no escalation: a wrapper
//     that never reacts to SIGTERM is a bug in the wrapper, not something
//     this package papers over with a SIGKILL timeout.
//
//   - THE SNAPSHOT-FIRST GATE IS LOAD-BEARING, NOT TIDY. A recorded worker
//     pid outlives its wrapper indefinitely — it is cleared only by a fresh
//     spawn or revive — so a legacy pane, or anything left on the board
//     across a reboot or a zellij restart, still carries one. Signalling it
//     without the gate sends SIGTERM to whatever process holds that pid NOW.
//     And because Wrapper reports OK for any kill that did not error, an
//     unguarded success would also skip the ClosePane fallback, leaking a
//     pane that really was still there. The gate in ReleasePane checks a
//     FRESH snapshot before anything is signalled.
package terminate

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"syscall"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// Outcome is what Wrapper (or ReleasePane) did — never what became of the
// pane. OK means SIGTERM was DELIVERED, deliberately not "the process died"
// or "the pane is gone". Reason is one human-readable line for the report or
// the log, on both outcomes.
type Outcome struct {
	OK     bool
	Reason string
}

// Process is one process, opened BEFORE the tie check and signalled through the same handle.
// On Linux it is a pidfd, which stays bound to the process it was opened on: once that process
// exits, Signal reports ESRCH even if the pid number has been reused.
type Process interface {
	Signal(sig syscall.Signal) error // errors.Is(err, syscall.ESRCH): the process has exited
	Close() error
}

// Opener opens a Process for pid.
type Opener func(pid int) (Process, error)

// killProcess is the unpinned Process KillOpener hands out.
type killProcess struct {
	pid  int
	kill func(int, syscall.Signal) error
}

func (p killProcess) Signal(sig syscall.Signal) error { return p.kill(p.pid, sig) }
func (killProcess) Close() error                      { return nil }

// KillOpener adapts a pid-addressed kill into an Opener that PINS NOTHING: Signal calls
// kill(pid, sig); Close returns nil; opening never fails. For tests, and for OpenPID's fallback
// where pidfd is unavailable. A production caller must use OpenPID (or leave the seam nil).
func KillOpener(kill func(int, syscall.Signal) error) Opener {
	return func(pid int) (Process, error) { return killProcess{pid: pid, kill: kill}, nil }
}

// unpinnedProcess is implemented by a Process that signals by pid rather than
// through a pinned handle — OpenPID's fallback when pidfd_open is unavailable.
// Wrapper appends " (unpinned: <note>)" to the Reason of every outcome that
// reached the signal, so an operator can tell the weaker path ran.
type unpinnedProcess interface {
	unpinnedNote() string
}

// Wrapper sends SIGTERM to a recorded wrapper pid, in this order: nothing on
// record (nil, <=1 or above MaxInt32, which would hit the caller's own group or init) ->
// not OK; tied nil -> not tied (fails closed, nothing opened); open the pid
// (ESRCH -> already gone, any other error -> could not open); ask tied
// (fs.ErrNotExist -> already gone, any other error -> not tied); signal
// through the opened handle (noting an unpinned handle); close the
// handle. SIGTERM therefore reaches only a process whose environment the tie
// verified, or nothing. open is injectable; this package has no idea where
// the pid came from.
func Wrapper(pid *int64, paneID string, open Opener, tied func(int64, string) error) Outcome {
	if !pidOnRecord(pid) {
		return Outcome{OK: false, Reason: "no wrapper pid on record"}
	}
	if tied == nil {
		return notTiedOutcome(*pid, paneID)
	}
	proc, err := open(int(*pid))
	if err != nil {
		return openFailure(*pid, err)
	}
	defer func() { _ = proc.Close() }()
	if err := tied(*pid, paneID); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return goneOutcome(*pid)
		}
		return notTiedOutcome(*pid, paneID)
	}
	out := Outcome{OK: true, Reason: fmt.Sprintf("sent SIGTERM to wrapper %d", *pid)}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		out = signalFailure(*pid, err)
	}
	if u, ok := proc.(unpinnedProcess); ok {
		out.Reason += " (unpinned: " + u.unpinnedNote() + ")"
	}
	return out
}

// maxKernelPid is the largest value pid_t (int32) can carry. A recorded pid above it would be
// truncated to its low 32 bits by the kernel: 1<<32 reaches kill(2) as pid 0, the caller's own group.
const maxKernelPid = math.MaxInt32

// pidOnRecord reports whether pid names a process that may be signalled: non-nil, above 1 (kill(0)
// is the caller's group, kill(-1) every process) and within pid_t (not truncated into those values).
func pidOnRecord(pid *int64) bool {
	return pid != nil && *pid > 1 && *pid <= maxKernelPid
}

func notTiedOutcome(pid int64, paneID string) Outcome {
	return Outcome{OK: false, Reason: fmt.Sprintf("wrapper pid %d is not tied to pane %s", pid, paneID)}
}

func goneOutcome(pid int64) Outcome {
	return Outcome{OK: false, Reason: fmt.Sprintf("wrapper %d is already gone", pid)}
}

func openFailure(pid int64, err error) Outcome {
	if errors.Is(err, syscall.ESRCH) {
		return goneOutcome(pid)
	}
	return Outcome{OK: false, Reason: fmt.Sprintf("could not open wrapper %d: %s", pid, err)}
}

func signalFailure(pid int64, err error) Outcome {
	if errors.Is(err, syscall.ESRCH) {
		return goneOutcome(pid)
	}
	return Outcome{OK: false, Reason: fmt.Sprintf("could not signal wrapper %d: %s", pid, err)}
}

// PaneCloser is the one thing releasing a pane needs from a zellij client,
// and no more — a small local interface, deliberately not importing a
// concrete client type.
type PaneCloser interface {
	ClosePane(paneID, restoreFocusTo string) error
}

// PaneSource is a multiplexer snapshot, as far as this package cares.
// multiplexer.Snapshot satisfies this without adaptation.
type PaneSource interface {
	Pane(paneID string) (multiplexer.PaneInfo, bool)
}

// ReleaseOptions carries ReleasePane's optional inputs. Protect == "" means
// no protected pane. HomePaneID is called ONLY on
// the fallback path, so a caller whose answer is expensive or can raise does
// not pay for it on the common route; an empty-string result collapses to
// no-restore.
type ReleaseOptions struct {
	Protect    string
	HomePaneID func() string
	// OpenProcess opens the recorded pid before the tie check; nil means OpenPID.
	OpenProcess Opener
	// Tied is asked — after the snapshot gate, for a pid > 1, after that pid
	// has been opened and before any signal — whether the pid is the wrapper
	// of paneID. A nil result means tied. Any non-nil error closes the handle
	// unsignalled and runs the ClosePane fallback with a not-OK Outcome whose
	// Reason is "wrapper N is already gone" when errors.Is(err,
	// fs.ErrNotExist), else "wrapper pid N is not tied to pane P"; the
	// error's own text never reaches Reason. A nil Tied means NOT TIED:
	// nothing is opened or signalled (fails closed).
	Tied func(pid int64, paneID string) error
}

// ReleasePane lets go of one pane: terminate its wrapper, else close the
// pane itself.
//
// A nil Outcome (with a nil error) means nothing was attempted — the pane is
// empty, protected, or a fresh snapshot says it is already gone. Otherwise
// the returned Outcome says which route ran: OK means SIGTERM was delivered
// to the wrapper and nothing else was done; not-OK means no SIGTERM was
// delivered — nothing was on record, the pid could not be opened, the tie
// check declined it, or the signal failed — and ClosePane was called instead.
// When the open fails with anything but ESRCH, the Reason is "could not open
// wrapper N: <error>". When OpenPID fell back to an unpinned pid-addressed
// kill, the Reason of a signalled outcome ends " (unpinned: <why>)".
//
// OPEN, TIE, THEN SIGNAL: a recorded pid outlives its wrapper and may be
// reused, so after the snapshot gate the pid is opened (a pidfd on Linux), THEN
// opts.Tied is asked whether it is tied to paneID, THEN the signal goes through
// the opened handle. The handle pins the process that held the pid at open: if
// it dies after that (and the number is reused) the signal reports ESRCH and
// the new holder is never touched. So SIGTERM reaches only a process whose
// environment the tie verified, or nothing. A nil opts.Tied means NOT TIED:
// nothing is opened or signalled. An untied pid is never signalled; the
// ClosePane fallback runs with a not-OK Outcome saying so — "wrapper N is
// already gone" when the pid no longer exists (the open reports ESRCH, or the
// tie's read reports fs.ErrNotExist), else "wrapper pid N is not tied to
// pane P".
//
// SNAPSHOT FIRST — see the package doc comment for why the gate must run
// before any signal is sent.
//
// TERMINATE BEFORE CLOSING, once the pane is confirmed present, because
// closing does not work unattended: zellij's close-pane acts on the
// requesting CLIENT's focused pane, so with zero clients attached the focus
// and the close both exit 0 and neither does anything. That is the whole
// reason a pane is spawned --close-on-exit with a lingering wrapper.
//
// An error from ClosePane PROPAGATES as this function's error return — only
// the caller knows whether that is a report line or an error — with the
// Outcome still returned alongside: on a ClosePane error, (outcome, err); on
// success, (outcome, nil).
func ReleasePane(
	closer PaneCloser,
	snapshot PaneSource,
	paneID string,
	workerPID *int64,
	opts ReleaseOptions,
) (*Outcome, error) {
	if paneID == "" || (opts.Protect != "" && paneID == opts.Protect) {
		return nil, nil
	}
	if _, ok := snapshot.Pane(paneID); !ok {
		return nil, nil
	}
	open := opts.OpenProcess
	if open == nil {
		open = OpenPID
	}
	outcome := Wrapper(workerPID, paneID, open, opts.Tied)
	if outcome.OK {
		return &outcome, nil
	}
	restoreFocusTo := ""
	if opts.HomePaneID != nil {
		restoreFocusTo = opts.HomePaneID()
	}
	if err := closer.ClosePane(paneID, restoreFocusTo); err != nil {
		return &outcome, err
	}
	return &outcome, nil
}
