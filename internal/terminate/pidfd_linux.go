//go:build linux

// OpenPID pins a recorded pid with a pidfd so the tie check and the signal are
// about the same process. The seams below are swapped only by tests; the real
// ones are golang.org/x/sys/unix wrappers (already a direct dependency). The
// //go:build split with pidfd_other.go mirrors internal/limits/seams_linux.go.

package terminate

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	pidfdOpen       = unix.PidfdOpen
	pidfdSendSignal = unix.PidfdSendSignal
	pidfdClose      = unix.Close
	fallbackKill    = syscall.Kill
	getpgid         = unix.Getpgid
	groupKill       = syscall.Kill
)

// pidfdProcess is a Process backed by a pidfd, and a GroupSignaller. pid is the number the pidfd
// was opened for; it is only ever used while the pidfd confirms that process is still alive.
type pidfdProcess struct{ fd, pid int }

func (p pidfdProcess) Signal(sig syscall.Signal) error {
	return pidfdSendSignal(p.fd, sig, nil, 0)
}

func (p pidfdProcess) Close() error { return pidfdClose(p.fd) }

// LeadsGroup asks getpgid for the pid, THEN confirms through the pidfd (signal 0) that the pinned
// process is still alive, so the answer was about it and not about a reused pid.
func (p pidfdProcess) LeadsGroup() (bool, error) {
	pgid, err := getpgid(p.pid)
	if err != nil {
		return false, err
	}
	if err := pidfdSendSignal(p.fd, 0, nil, 0); err != nil {
		return false, err
	}
	return pgid == p.pid, nil
}

// SignalGroup re-confirms the pinned leader is alive through the pidfd and then signals its
// group by pid. While the leader lives its pid, and so its pgid, cannot be reused. It refuses a
// pid <= 1 or above MaxInt32 (kill(0) is the caller's own group, kill(-1) is every process).
func (p pidfdProcess) SignalGroup(sig syscall.Signal) error {
	if p.pid <= 1 || p.pid > maxKernelPid {
		return syscall.EINVAL
	}
	if err := pidfdSendSignal(p.fd, 0, nil, 0); err != nil {
		return err
	}
	return groupKill(-p.pid, sig)
}

// fallbackProcess is OpenPID's unpinned fallback: a pid-addressed kill that says why it is
// unpinned, so Wrapper's Outcome names the weaker path (unpinnedProcess). It deliberately has no
// group methods (embedding Process promotes only Signal and Close): Group refuses an unpinned handle.
type fallbackProcess struct {
	Process
	err error
}

func (p fallbackProcess) unpinnedNote() string { return "pidfd_open: " + p.err.Error() }

// OpenPID opens pid as a pidfd (pidfd_open(2), flags 0; the fd is close-on-exec). ENOSYS (kernel
// older than 5.3) and EPERM (the syscall filtered by seccomp/LSM — pidfd_open makes no permission
// check on the target) fall back to an unpinned, pid-addressed signal after the tie check, which
// is the behaviour before pinning; that handle is marked unpinned, so the Outcome Reason ends
// " (unpinned: pidfd_open: <errno>)". Every other error is returned as-is (ESRCH: no such process).
func OpenPID(pid int) (Process, error) {
	fd, err := pidfdOpen(pid, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM) {
			proc, kerr := KillOpener(func(p int, sig syscall.Signal) error { return fallbackKill(p, sig) })(pid)
			if kerr != nil {
				return nil, kerr
			}
			return fallbackProcess{Process: proc, err: err}, nil
		}
		return nil, err
	}
	return pidfdProcess{fd: fd, pid: pid}, nil
}
