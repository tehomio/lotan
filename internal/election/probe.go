package election

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ProbeState is the read-only answer Probe gives about whether a conductor
// currently holds the election lock for a state directory.
//
// PID is informational. It is populated only when Running is true, and only
// after the flock has already proven a live holder; it is never used to
// decide whether a conductor is running. PID is zero when the holder's pid
// bytes are missing or unparsable, even though Running is true.
type ProbeState struct {
	Running bool
	PID     int
}

// Probe reports whether a conductor holds <stateDir>/loop.lock, without
// taking the lock or creating anything.
//
// Liveness is decided by flock alone, matching the package doc: a
// non-blocking exclusive lock attempt that succeeds means nobody holds the
// lock (any pid bytes left in the file are stale and ignored), and one that
// would block means a live holder exists. Only in that second case is the
// pid read back, and it is then reported as informational data — the pid
// never decides liveness. A missing lock file reports Running:false.
//
// Probe never creates the lock file or the state directory, so it is safe
// to call against a directory no scheduler has ever touched.
func Probe(stateDir string) (ProbeState, error) {
	path := filepath.Join(stateDir, LockFilename)
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ProbeState{Running: false}, nil
		}
		return ProbeState{}, fmt.Errorf("election: probe open lock file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return ProbeState{}, fmt.Errorf("election: probe lock %s: %w", path, err)
		}
		return ProbeState{Running: true, PID: readInformationalPID(f)}, nil
	}
	// Nobody holds it. Release our probe lock immediately; stale pid bytes are ignored.
	_ = syscall.Flock(fd, syscall.LOCK_UN)
	return ProbeState{Running: false}, nil
}

// readInformationalPID reads up to 32 bytes of the lock file and parses the
// holder's decimal pid. It returns 0 when the content is unparsable or not a
// positive integer. Callers must only invoke it after flock has proven a live
// holder.
func readInformationalPID(f *os.File) int {
	buf := make([]byte, 32)
	n, err := io.ReadFull(io.NewSectionReader(f, 0, 32), buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
