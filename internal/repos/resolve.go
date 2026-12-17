// Resolution half of the registry; the package documentation lives in repos.go.

package repos

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
)

// ErrAmbiguous reports a target that matches more than one registered repository. The message
// names every conflicting root.
var ErrAmbiguous = errors.New("repos: ambiguous repository target")

// ErrUnknown reports a target that is not a path and matches no registered repository.
var ErrUnknown = errors.New("repos: unknown repository target")

// Resolution sources, in precedence order.
const (
	SourcePath      = "path"
	SourceKey       = "key"
	SourceAlias     = "alias"
	SourceOwnerRepo = "owner_repo"
	SourceBasename  = "basename"
)

// Resolved is the repository a target names.
type Resolved struct {
	// Source is which rule matched (the Source* constants).
	Source string
	// Root is the repository root: the resolved path for SourcePath, Entry.Root otherwise.
	Root string
	// Entry is the registry entry; nil for SourcePath, which does not consult the index.
	Entry *Entry
}

// Resolve maps target to one repository, in strict order: an existing or path-like path, an exact
// repo key, an alias, owner/repo (case-insensitive), a unique basename. An ambiguous match fails
// closed naming every conflicting root; a miss is a clear error. Resolve never writes.
func Resolve(home, target string) (Resolved, error) {
	if target == "" {
		return Resolved{}, fmt.Errorf("%w: the target is empty", ErrUnknown)
	}
	if expanded, ok := fspath.ExpandUser(target); !ok {
		return Resolved{}, fmt.Errorf(
			"repository %q names a home directory that cannot be resolved: only \"~\" and \"~/...\" are expanded", target)
	} else if pathLike(target, expanded) {
		root, err := fspath.ResolvePrefix(expanded)
		if err != nil {
			return Resolved{}, err
		}
		return Resolved{Source: SourcePath, Root: root}, nil
	}

	entries, err := List(home)
	if err != nil {
		return Resolved{}, err
	}
	if keyPattern.MatchString(target) {
		for i := range entries {
			if entries[i].Key == target {
				return found(SourceKey, entries[i]), nil
			}
		}
	}
	steps := []struct {
		source, advice string
		match          func(Entry) bool
	}{
		{SourceAlias, "fix repos.json or use a path", func(e Entry) bool {
			for _, a := range e.Aliases {
				if a == target {
					return true
				}
			}
			return false
		}},
		{SourceOwnerRepo, "use an alias or a path", func(e Entry) bool {
			return e.OwnerRepo != "" && strings.EqualFold(e.OwnerRepo, target)
		}},
		{SourceBasename, "use owner/repo, an alias or a path", func(e Entry) bool {
			return e.Basename != "" && e.Basename == target
		}},
	}
	for _, step := range steps {
		var hits []Entry
		for _, e := range entries {
			if step.match(e) {
				hits = append(hits, e)
			}
		}
		switch len(hits) {
		case 0:
		case 1:
			return found(step.source, hits[0]), nil
		default:
			roots := make([]string, len(hits))
			for i, e := range hits {
				roots[i] = e.Root
			}
			return Resolved{}, fmt.Errorf("%w: %q matches %d registered repositories by %s (%s); %s",
				ErrAmbiguous, target, len(hits), step.source, strings.Join(roots, ", "), step.advice)
		}
	}
	return Resolved{}, fmt.Errorf(
		"%w: unknown repository %q: not an existing path and matches no registered repo (alias, owner/repo, or basename)",
		ErrUnknown, target)
}

func found(source string, e Entry) Resolved {
	return Resolved{Source: source, Root: e.Root, Entry: &e}
}

// pathLike reports whether target is taken as a path: absolute, ~, ., .., ./ or ../ prefixed, or
// naming something that exists relative to the working directory.
func pathLike(target, expanded string) bool {
	if filepath.IsAbs(expanded) || strings.HasPrefix(target, "~") || target == "." || target == ".." ||
		strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
		return true
	}
	_, err := os.Stat(expanded)
	return err == nil
}
