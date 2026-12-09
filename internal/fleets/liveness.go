// Fleet liveness: whether the loop that registered a domain still exists.
//
// This departs from internal/election/election.go, which forbids reading a
// lock-holder pid back because the held flock itself answers the question.
// Here no lock exists for another process's lifetime, so ESRCH is
// authoritative for "gone", and every other answer fails OPEN (the
// registration is served as today), so a recycled pid costs nothing new.

package fleets

import (
	"errors"
	"syscall"
)

// ProcessSignal is kill(pid, 0): nil when the process exists, syscall.ESRCH when it does not,
// any other error (EPERM, …) when the question could not be answered.
type ProcessSignal func(pid int) error

// KillSignal is the production ProcessSignal.
func KillSignal() ProcessSignal { return func(pid int) error { return syscall.Kill(pid, 0) } }

// StaleLoop reports whether reg was written by a loop that is provably gone: Source == SourceLoop,
// LoopPID != nil, and signal(*LoopPID) is syscall.ESRCH (errors.Is). Every other case — nil signal,
// another source, no pid, any other error — is false: the registration is served as it always was.
func StaleLoop(reg Registration, signal ProcessSignal) bool {
	if signal == nil || reg.Source != SourceLoop || reg.LoopPID == nil {
		return false
	}
	return errors.Is(signal(*reg.LoopPID), syscall.ESRCH)
}
