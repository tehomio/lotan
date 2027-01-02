//go:build !linux

package disk

import "context"

// openHandleDirs is a no-op on platforms without /proc; callers still enforce
// dead-PID lock checks and per-session mtime cutoffs.
func openHandleDirs(ctx context.Context, _ []string) (map[string]bool, error) {
	return nil, ctx.Err()
}
