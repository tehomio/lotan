//go:build !linux && !darwin

package supervisorrun

import (
	"errors"
	"net"
)

// peerCredsSupported is false: without a way to verify the peer's UID the
// attach socket is refused (NewAttachServer fails) rather than served open.
const peerCredsSupported = false

func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("peer credentials are unsupported on this OS")
}
