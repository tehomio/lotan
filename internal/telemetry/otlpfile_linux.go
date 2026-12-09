//go:build linux

package telemetry

import "golang.org/x/sys/unix"

// otlpDirFlags opens a directory as an O_PATH descriptor: usable as the dirfd of the *at calls but
// needing only search permission, so an execute-only ancestor (e.g. /home 0711) stays
// writable-through as it was with the path-based walk.
const otlpDirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
