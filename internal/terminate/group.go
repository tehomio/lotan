// group.go: signalling the process group a tied wrapper leads. terminate.go owns the package doc.

package terminate

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// GroupSignaller is the optional capability of a Process that can tell whether it leads its own
// process group and signal that whole group. Production OpenPID's pidfd handle implements it;
// KillOpener's handle and OpenPID's unpinned fallback do NOT, so Group refuses them (fails closed).
type GroupSignaller interface {
	// LeadsGroup reports getpgid(pid) == pid for the opened process. An error wrapping
	// syscall.ESRCH means the process has exited.
	LeadsGroup() (bool, error)
	// SignalGroup sends sig to the process group the opened process leads: kill(-pid, sig).
	// It returns syscall.EINVAL without signalling when the pid is <= 1 or above MaxInt32.
	SignalGroup(sig syscall.Signal) error
}

// killGroupProcess is KillOpener's unpinned handle plus a getpgid seam. FOR TESTS.
type killGroupProcess struct {
	killProcess
	getpgid func(int) (int, error)
}

func (p killGroupProcess) LeadsGroup() (bool, error) {
	pgid, err := p.getpgid(p.pid)
	if err != nil {
		return false, err
	}
	return pgid == p.pid, nil
}

func (p killGroupProcess) SignalGroup(sig syscall.Signal) error {
	if p.pid <= 1 || p.pid > maxKernelPid {
		return syscall.EINVAL
	}
	return p.kill(-p.pid, sig)
}

// KillGroupOpener is KillOpener whose handles also implement GroupSignaller through getpgid and a
// pid-addressed kill (SignalGroup calls kill(-pid, sig)). It pins nothing. For tests only; a
// production caller uses OpenPID.
func KillGroupOpener(kill func(int, syscall.Signal) error, getpgid func(int) (int, error)) Opener {
	return func(pid int) (Process, error) {
		return killGroupProcess{killProcess: killProcess{pid: pid, kill: kill}, getpgid: getpgid}, nil
	}
}

// Group sends SIGTERM to the process group a recorded wrapper pid leads. Same pin-tie-signal
// order as Wrapper, and the same "delivery, never death" rule. The steps, in this order:
//
//  1. pid nil, <= 1 or above MaxInt32: nothing on record (kill(0) would hit the caller's group, kill(-1)
//     everyone, and a pid above pid_t is truncated by the kernel into one of those).
//  2. tied nil: not tied (fails closed; nothing opened).
//  3. open the pid; an error is reported by openFailure. The handle is closed on return.
//  4. ask tied: fs.ErrNotExist is "already gone", any other error is "not tied".
//  5. the handle must implement GroupSignaller, else it cannot signal a process group.
//  6. LeadsGroup: ESRCH is "already gone", another error is unreadable, and a wrapper that does
//     not lead its own group is refused (its group is somebody else's, possibly the caller's).
//  7. SignalGroup(SIGTERM): ESRCH is "group already gone", another error is a failed signal.
//
// A not-OK Outcome means NOTHING was signalled. Group never calls ClosePane; that fallback is the
// caller's. Grandchildren that left the wrapper's group (setsid, setpgid) are not signalled, and
// there is no escalation past SIGTERM.
func Group(pid *int64, paneID string, open Opener, tied func(int64, string) error) Outcome {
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
	return signalLeadingGroup(proc, *pid)
}

// signalLeadingGroup is steps 5-7 of Group: the handle must be a GroupSignaller that leads its own
// group, and then the group gets SIGTERM.
func signalLeadingGroup(proc Process, pid int64) Outcome {
	g, ok := proc.(GroupSignaller)
	if !ok {
		return Outcome{OK: false, Reason: fmt.Sprintf("wrapper %d's handle cannot signal a process group", pid)}
	}
	leads, err := g.LeadsGroup()
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return goneOutcome(pid)
		}
		return Outcome{OK: false, Reason: fmt.Sprintf("could not read the process group of wrapper %d: %s", pid, err)}
	}
	if !leads {
		return Outcome{OK: false, Reason: fmt.Sprintf("wrapper %d does not lead its own process group", pid)}
	}
	if err := g.SignalGroup(syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return Outcome{OK: false, Reason: fmt.Sprintf("process group %d is already gone", pid)}
		}
		return Outcome{OK: false, Reason: fmt.Sprintf("could not signal process group %d: %s", pid, err)}
	}
	return Outcome{OK: true, Reason: fmt.Sprintf("sent SIGTERM to wrapper %d's process group", pid)}
}
