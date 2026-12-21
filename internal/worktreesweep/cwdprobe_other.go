//go:build !linux && !darwin

package worktreesweep

// busyPathsAt reads the cwd of every process under root with the /proc
// layout. A platform without /proc fails the probe, so the caller keeps
// every tree.
func busyPathsAt(root string) (map[string]bool, error) {
	return scanProc(root, procScan{})
}
