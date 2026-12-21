//go:build darwin

package worktreesweep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// lsofTimeout bounds one lsof run.
const lsofTimeout = 5 * time.Second

// lsofPath is where macOS ships lsof; a PATH lookup is the fallback.
const lsofPath = "/usr/sbin/lsof"

// busyPathsAt reads the cwd of every process of this user. macOS has no
// /proc, so on the live root it asks lsof; any other root is a test override
// read with the /proc layout.
func busyPathsAt(root string) (map[string]bool, error) {
	if root != liveProcRoot {
		return scanProc(root, procScan{})
	}
	return lsofBusyPaths()
}

// lsofBusyPaths runs `lsof -a -w -n -P -d cwd -F pn -u <uid>` with a
// timeout. A timeout, a failure to run, a non-zero exit other than lsof's
// "something was not found" 1, or output that does not list this process's
// own cwd fails the probe, so the caller keeps every tree.
func lsofBusyPaths() (map[string]bool, error) {
	bin := lsofPath
	if _, err := os.Stat(bin); err != nil {
		bin = "lsof"
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-a", "-w", "-n", "-P", "-d", "cwd", "-F", "pn", "-u", strconv.Itoa(os.Getuid()))
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("lsof: %w", ctxErr)
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(out) == 0 {
			return nil, fmt.Errorf("lsof: %w", err)
		}
	}
	return parseLsofCwd(out, os.Getpid())
}
