//go:build !linux

package prompts

import "errors"

// openat is a fallback for non-Linux platforms where syscall.Openat is unavailable.
// This exists for non-Linux compilation; the fixture only runs in Linux CI and
// the existing caller's t.Fatalf handles unsupported.
func openat(int, string, int, uint32) (int, error) {
	return -1, errors.ErrUnsupported
}
