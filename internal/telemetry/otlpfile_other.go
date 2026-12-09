//go:build !linux

package telemetry

import "golang.org/x/sys/unix"

// otlpDirFlags: O_PATH is Linux-only; elsewhere a read-only directory descriptor. Platform
// difference: opening a directory O_RDONLY needs read permission, not only search permission, so
// outside Linux every ancestor of the written path must be readable and an execute-only ancestor
// (e.g. a 0711 home) is refused, where the earlier path-based Lstat walk passed through it.
// golang.org/x/sys/unix (v0.48.0) exposes no O_SEARCH/O_EXEC for darwin, the other released
// target, so a search-only descriptor would mean hard-coding an untested kernel flag.
const otlpDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
