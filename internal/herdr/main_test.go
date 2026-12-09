package herdr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain isolates the package from the operator's live herdr session
// before any test runs. An agent's shell inherits HERDR_ENV, HERDR_PANE_ID,
// HERDR_SOCKET_PATH and friends from the pane it runs in, and a bare herdr
// call addressed through them mutates the LIVE fleet. So every HERDR_*
// variable is unset, and HERDR_SOCKET_PATH is then pointed at a path under a
// fresh temp dir that does not exist: a test that somehow reached a real
// herdr could only hit a dead socket.
func TestMain(m *testing.M) {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "HERDR_") {
			if err := os.Unsetenv(key); err != nil {
				fmt.Fprintln(os.Stderr, "unset", key, err)
				os.Exit(2)
			}
		}
	}
	dir, err := os.MkdirTemp("", "shachar-herdr-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkdtemp", err)
		os.Exit(2)
	}
	if err := os.Setenv("HERDR_SOCKET_PATH", filepath.Join(dir, "absent", "herdr.sock")); err != nil {
		fmt.Fprintln(os.Stderr, "setenv", err)
		os.Exit(2)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
