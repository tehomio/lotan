//go:build linux

package worktreesweep

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// busyPathsAt reads the cwd of every process under root (/proc layout).
//
// A same-uid process whose cwd read fails with a permission error — a
// non-dumpable process such as ssh-agent or a screen locker, or one confined
// by a sandbox — is skipped when its status parses, but only after this
// process's own <root>/<self>/cwd reads: a /proc that cannot show even that
// is broken, and the probe fails closed. On the live /proc that self check
// runs up front, so a /proc that cannot show our own cwd fails every pass.
func busyPathsAt(root string) (map[string]bool, error) {
	self := func() error { return selfCwdReadable(root) }
	if root == liveProcRoot {
		if err := self(); err != nil {
			return nil, err
		}
	}
	return scanProc(root, procScan{selfCheck: self})
}

// selfCwdReadable reads <root>/<own pid>/cwd.
func selfCwdReadable(root string) error {
	link := filepath.Join(root, strconv.Itoa(os.Getpid()), "cwd")
	if _, err := readlinkCwd(link); err != nil {
		return fmt.Errorf("read own cwd %s: %w", link, err)
	}
	return nil
}
