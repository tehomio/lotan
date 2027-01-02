//go:build linux

package disk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

const deletedSuffix = " (deleted)"

// openHandleDirs scans /proc/<pid>/{cwd,fd/*} for processes holding an open
// file descriptor or working directory inside any directory in dirs. It
// returns the subset of dirs that have at least one live holder.
func openHandleDirs(ctx context.Context, dirs []string) (map[string]bool, error) {
	if len(dirs) == 0 {
		return nil, ctx.Err()
	}
	type target struct {
		orig      string
		canonical string
		prefix    string
	}
	targets := make([]target, 0, len(dirs))
	for _, d := range dirs {
		canon, err := filepath.EvalSymlinks(d)
		if err != nil {
			canon = filepath.Clean(d)
		}
		targets = append(targets, target{
			orig:      d,
			canonical: canon,
			prefix:    canon + string(filepath.Separator),
		})
	}

	busy := make(map[string]bool)
	markIfMatch := func(link string) {
		link = strings.TrimSuffix(link, deletedSuffix)
		for _, t := range targets {
			if busy[t.orig] {
				continue
			}
			if link == t.canonical || strings.HasPrefix(link, t.prefix) {
				busy[t.orig] = true
			}
		}
	}

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, nil
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return busy, err
		}
		if len(busy) == len(targets) {
			break
		}
		name := e.Name()
		if !isAllDigits(name) {
			continue
		}
		pidDir := filepath.Join("/proc", name)
		if cwd, err := os.Readlink(filepath.Join(pidDir, "cwd")); err == nil {
			markIfMatch(cwd)
		}
		fdDir := filepath.Join(pidDir, "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if len(busy) == len(targets) {
				break
			}
			if link, err := os.Readlink(filepath.Join(fdDir, fd.Name())); err == nil {
				markIfMatch(link)
			}
		}
	}
	return busy, ctx.Err()
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
