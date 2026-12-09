package fspath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	// errAbsolutePattern rejects an absolute glob pattern.
	errAbsolutePattern = errors.New("fspath: an absolute glob pattern is unsupported")
	// errEmptyPattern rejects a pattern with no path component.
	errEmptyPattern = errors.New("fspath: a glob pattern must name at least one path component")
	// errBadDoubleStar rejects "**" used as part of a component.
	errBadDoubleStar = errors.New("fspath: \"**\" must be an entire path component")
)

// ValidatePattern reports a syntax problem with pattern's components: a component containing "**"
// without being exactly "**" (wraps errBadDoubleStar), or one filepath.Match rejects (wraps
// filepath.ErrBadPattern). It does not judge absolute or empty patterns.
func ValidatePattern(pattern string) error {
	for _, comp := range strings.Split(pattern, "/") {
		if comp == "" || comp == "**" {
			continue
		}
		if strings.Contains(comp, "**") {
			return fmt.Errorf("%w: %q", errBadDoubleStar, comp)
		}
		if _, err := filepath.Match(comp, ""); err != nil {
			return fmt.Errorf("fspath: component %q: %w", comp, filepath.ErrBadPattern)
		}
	}
	return nil
}

// Glob expands a relative pattern against root and returns the matching paths, joined with
// filepath.Join, deduplicated and sorted byte-wise. "*", "?" and "[...]" match within one
// component (filepath.Match syntax; "*" matches names beginning with "."). "**" as a whole component
// matches zero or more directories and does not descend symlinked directories. A trailing "/"
// restricts the last component to directories. Filesystem errors below root are skipped, not
// returned. A missing or non-directory root yields an empty, non-nil slice.
func Glob(root, pattern string) ([]string, error) {
	if filepath.IsAbs(pattern) {
		return nil, errAbsolutePattern
	}
	if err := ValidatePattern(pattern); err != nil {
		return nil, err
	}
	comps, dirOnly := patternComponents(pattern)
	if len(comps) == 0 {
		return nil, errEmptyPattern
	}
	root = filepath.Clean(root)
	if !isDir(root) {
		return []string{}, nil
	}
	return dedupeSorted(expand(root, comps, dirOnly)), nil
}

// patternComponents splits pattern on "/" into its non-empty, non-"." components and reports
// whether a trailing "/" restricts the last component to directories.
func patternComponents(pattern string) (comps []string, dirOnly bool) {
	dirOnly = strings.HasSuffix(pattern, "/")
	for _, c := range strings.Split(pattern, "/") {
		if c != "" && c != "." {
			comps = append(comps, c)
		}
	}
	return comps, dirOnly
}

// expand applies each pattern component in turn to the paths matched so far, starting at root.
func expand(root string, comps []string, dirOnly bool) []string {
	current := []string{root}
	for i, comp := range comps {
		needDir := i < len(comps)-1 || dirOnly
		switch {
		case comp == "**":
			current = walkDirs(current)
		case !strings.ContainsAny(comp, "*?[\\"):
			current = literalStep(current, comp, needDir)
		default:
			current = wildcardStep(current, comp, needDir)
		}
		if len(current) == 0 {
			break
		}
	}
	return current
}

// dedupeSorted returns a new, non-nil, byte-wise sorted copy of paths without duplicates.
func dedupeSorted(paths []string) []string {
	out := append([]string{}, paths...)
	slices.Sort(out)
	return slices.Compact(out)
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// walkDirs returns every directory at or below each current entry, without following child symlinks.
func walkDirs(current []string) []string {
	var out []string
	for _, c := range current {
		if !isDir(c) {
			continue
		}
		_ = fs.WalkDir(os.DirFS(c), ".", func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				out = append(out, filepath.Join(c, p))
			}
			return nil
		})
	}
	return out
}

func literalStep(current []string, comp string, needDir bool) []string {
	var out []string
	for _, c := range current {
		cand := filepath.Join(c, comp)
		if _, err := os.Lstat(cand); err != nil {
			continue
		}
		if !needDir || isDir(cand) {
			out = append(out, cand)
		}
	}
	return out
}

func wildcardStep(current []string, comp string, needDir bool) []string {
	var out []string
	for _, c := range current {
		entries, err := os.ReadDir(c)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if ok, _ := filepath.Match(comp, e.Name()); !ok {
				continue
			}
			cand := filepath.Join(c, e.Name())
			if !needDir || isDir(cand) {
				out = append(out, cand)
			}
		}
	}
	return out
}
