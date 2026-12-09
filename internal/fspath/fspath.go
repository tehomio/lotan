// Package fspath holds the few filesystem-path helpers shachar needs beyond path/filepath and os.
package fspath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrDanglingSymlink reports a path that passes through a symlink whose target is missing.
var ErrDanglingSymlink = errors.New("fspath: path passes through a dangling symlink")

// ExpandUser expands a leading "~" or "~/" to the home directory. ok=false for "~name" (any other
// leading "~", including "~~/x"), and when no home directory can be determined. Paths not starting
// with "~" are returned unchanged with ok=true (not cleaned).
func ExpandUser(p string) (string, bool) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, ok := homeDir()
		if !ok {
			return "", false
		}
		if p == "~" {
			return filepath.Clean(home), true
		}
		return filepath.Join(home, p[2:]), true
	}
	if strings.HasPrefix(p, "~") {
		return "", false
	}
	return p, true
}

// homeDir: an empty-but-set HOME means "/", an unset HOME falls back to the passwd entry.
func homeDir() (string, bool) {
	if h, set := os.LookupEnv("HOME"); set {
		if h == "" {
			return "/", true
		}
		return h, true
	}
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		return "", false
	}
	return u.HomeDir, true
}

// ResolvePrefix makes p absolute and resolves symlinks in its longest existing prefix, re-appending
// the not-yet-existing tail. ".." is applied lexically (filepath.Abs cleans) before any link is
// followed. A path through a dangling symlink is refused with ErrDanglingSymlink.
//
// ENOTDIR (a component that is a regular file) is walked past exactly like ENOENT: such a path
// cannot exist, the same verdict IsRegularFile gives it, so it is a not-yet-existing tail and the
// caller's own I/O on it fails or skips as it would for any missing path (tevel-m9zu6.170).
func ResolvePrefix(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	existing := abs
	var tail []string // outermost-first
	for {
		r, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(append([]string{r}, tail...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}
		if _, lerr := os.Lstat(existing); lerr == nil {
			return "", fmt.Errorf("%s: %w", existing, ErrDanglingSymlink)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", err
		}
		tail = append([]string{filepath.Base(existing)}, tail...)
		existing = parent
	}
}

// IsRegularFile reports whether p names an existing regular file, following symlinks.
// (false, nil) when p does not exist or cannot name one: ENOENT, ENOTDIR, ELOOP, EBADF, or a NUL byte.
// Any other stat error (EACCES, ENAMETOOLONG, ...) is returned so the caller can decide.
func IsRegularFile(p string) (bool, error) {
	if strings.ContainsRune(p, 0) {
		return false, nil
	}
	info, err := os.Stat(p)
	if err == nil {
		return info.Mode().IsRegular(), nil
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EBADF) {
		return false, nil
	}
	return false, err
}
