package supervisorrun

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerCredsSupported: this OS can verify a Unix socket peer's UID.
const peerCredsSupported = true

// peerUID returns the effective UID of the process that connected c
// (LOCAL_PEERCRED, the getpeereid(3) mechanism).
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("peer credentials: %w", err)
	}
	var cred *unix.Xucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) //nolint:gosec // fd from the live conn
	}); err != nil {
		return 0, fmt.Errorf("peer credentials: %w", err)
	}
	if sockErr != nil {
		return 0, fmt.Errorf("peer credentials: LOCAL_PEERCRED: %w", sockErr)
	}
	return cred.Uid, nil
}
