//go:build !linux

package terminate

import "syscall"

// OpenPID has no pidfd off Linux: it opens an unpinned, pid-addressed handle.
// The tie check reads /proc and so fails closed there, which means nothing is
// signalled anyway.
func OpenPID(pid int) (Process, error) { return KillOpener(syscall.Kill)(pid) }
