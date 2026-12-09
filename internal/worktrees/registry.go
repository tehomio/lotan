// registry.go is the sweep's read side of the worktree lifecycle: what git has
// registered, where the scheduler tree root is, whether a registered path is
// still the checkout git registered, and a teardown that never forces.

package worktrees

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
)

// Registered is one worktree as `git worktree list --porcelain` reports it.
// Path is filepath.Clean'ed but otherwise exactly as git prints it (git prints
// the path it recorded, not a symlink-resolved one). Branch is the short name
// of a refs/heads/ branch, empty when the worktree is detached or bare.
type Registered struct {
	Path     string
	Head     string
	Branch   string
	Detached bool
	Bare     bool
	Prunable bool
}

const (
	branchRefPrefix = "refs/heads/"

	// porcelain record keys. "locked" and any key a later git adds are ignored.
	keyWorktree = "worktree"
	keyHead     = "HEAD"
	keyBranch   = "branch"
	keyDetached = "detached"
	keyBare     = "bare"
	keyPrunable = "prunable"
)

// List returns every worktree git has registered for cfg.RepoRoot, the primary
// checkout included (callers skip it). A nil runner means process.Default.
//
// A git failure is an error, never an empty list: an empty answer would read as
// "nothing is registered" to a sweep deciding what is stray. For the same
// reason a successful run that lists no worktree at all is an error, since git
// always lists the primary one.
//
// Prunable is git's verdict reduced to the case the sweep can act on: git
// flags a registration prunable when <path>/.git is missing, which is also true
// of a directory deleted and recreated as a plain directory. Such a path still
// exists, and `git worktree prune` is not a statement about it, so Prunable is
// reported only when nothing answers at the path. An lstat error other than
// not-exist is treated as "exists" (fail closed).
func List(cfg *config.Config, runner process.Runner) ([]Registered, error) {
	if runner == nil {
		runner = process.Default
	}
	argv := []string{GitBin, "-C", cfg.RepoRoot, "worktree", "list", "--porcelain"}
	result, err := runner.Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return nil, fmt.Errorf("worktrees: list registered worktrees: %w", err)
	}
	if !result.OK() {
		return nil, fmt.Errorf("worktrees: list registered worktrees: %s", result.Describe())
	}
	registered := parsePorcelain(result.Stdout)
	if len(registered) == 0 {
		return nil, fmt.Errorf("worktrees: list registered worktrees: %s printed no worktree", strings.Join(argv, " "))
	}
	for i := range registered {
		if registered[i].Prunable && !gone(registered[i].Path) {
			registered[i].Prunable = false
		}
	}
	return registered, nil
}

// parsePorcelain reads `git worktree list --porcelain` output: records of
// "key[ value]" lines separated by blank lines, each opened by its "worktree"
// line. Blank lines (leading, doubled, trailing) separate nothing further, and
// attribute lines before any "worktree" line have no record to attach to.
func parsePorcelain(out string) []Registered {
	var records []Registered
	open := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			open = false
			continue
		}
		key, value, _ := strings.Cut(line, " ")
		if key == keyWorktree {
			records = append(records, Registered{Path: filepath.Clean(value)})
			open = true
			continue
		}
		if !open {
			continue
		}
		current := &records[len(records)-1]
		switch key {
		case keyHead:
			current.Head = value
		case keyBranch:
			current.Branch = strings.TrimPrefix(value, branchRefPrefix)
		case keyDetached:
			current.Detached = true
		case keyBare:
			current.Bare = true
		case keyPrunable:
			current.Prunable = true
		}
	}
	return records
}

// SiblingRoot is the absolute scheduler-tree root: cfg.Worktree.Root, joined
// onto cfg.RepoRoot when relative, then resolved with fspath.ResolvePrefix —
// the same steps Paths takes for the directory it places a worktree under, so
// the sweep and the spawn path cannot disagree about where the trees live.
// Paths is not refactored; a root that passes through a dangling symlink is the
// same KindConfig refusal it raises.
func SiblingRoot(cfg *config.Config) (string, error) {
	root := cfg.Worktree.Root
	base := root
	if !filepath.IsAbs(root) {
		base = filepath.Join(cfg.RepoRoot, root)
	}
	resolved, err := fspath.ResolvePrefix(base)
	if err != nil {
		if refusal := danglingSymlinkRefusal(err,
			"worktree root %q passes through a dangling symlink; worktree.root must resolve to a reachable directory",
			base,
		); refusal != nil {
			return "", refusal
		}
		return "", err
	}
	return resolved, nil
}

// VerifyIdentity reports whether path is still the checkout of repo that git
// registered there: `git -C <path> rev-parse --path-format=absolute
// --show-toplevel --git-common-dir` must name path itself as the toplevel and
// repo's own common dir. A directory recreated at a registered path answers
// differently — as the enclosing checkout (toplevel is some ancestor), as
// another repository (common dir differs), or as no repository at all — and
// each of those is false. A path that does not exist is (false, nil); an error
// means the question could not be asked (git missing, or repo itself is not a
// repository), which is not a verdict on path. A nil runner means
// process.Default.
func VerifyIdentity(runner process.Runner, repo, path string) (bool, error) {
	if runner == nil {
		runner = process.Default
	}
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("worktrees: verify identity of %s: %w", path, err)
	}
	_, wantCommon, err := revParseIdentity(runner, repo)
	if err != nil {
		return false, fmt.Errorf("worktrees: verify identity of %s: repo %s: %w", path, repo, err)
	}
	gotTop, gotCommon, err := revParseIdentity(runner, path)
	if err != nil {
		var refused *notAnswered
		if errors.As(err, &refused) {
			return false, nil
		}
		return false, fmt.Errorf("worktrees: verify identity of %s: %w", path, err)
	}
	wantTop := canonical(path)
	return gotTop == wantTop && gotCommon == wantCommon, nil
}

// notAnswered is git exiting non-zero for a directory: not a repository (or
// unreadable). VerifyIdentity reads it as "not the registered checkout".
type notAnswered struct{ describe string }

func (e *notAnswered) Error() string { return e.describe }

// revParseIdentity returns dir's canonical toplevel and git common dir.
func revParseIdentity(runner process.Runner, dir string) (top, common string, err error) {
	argv := []string{GitBin, "-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir"}
	result, runErr := runner.Run(argv, process.Options{NoCheck: true})
	if runErr != nil {
		return "", "", runErr
	}
	if !result.OK() {
		return "", "", &notAnswered{describe: result.Describe()}
	}
	lines := strings.Split(strings.TrimRight(result.Stdout, "\r\n"), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return "", "", &notAnswered{describe: fmt.Sprintf("unexpected rev-parse output %q", result.Stdout)}
	}
	return canonical(lines[0]), canonical(lines[1]), nil
}

// canonical is p cleaned and symlink-resolved; a path that cannot be resolved
// (it does not exist) stays merely cleaned.
func canonical(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

// RemoveClean asks git to remove the worktree at path WITHOUT --force, then
// prunes stale registrations. git itself refuses a tree holding modified or
// untracked files (and a locked one); that refusal is returned as
// (false, git's reason) and the tree is left alone. This never forces — Remove
// and teardown are the forcing path and are untouched. A nil runner means
// process.Default.
func RemoveClean(cfg *config.Config, path string, runner process.Runner) (removed bool, reason string) {
	if runner == nil {
		runner = process.Default
	}
	repo := cfg.RepoRoot

	result, err := runner.Run([]string{GitBin, "-C", repo, "worktree", "remove", path}, process.Options{NoCheck: true})
	_, _ = runner.Run([]string{GitBin, "-C", repo, "worktree", "prune"}, process.Options{NoCheck: true})

	if err == nil && result.OK() {
		return true, ""
	}
	if err != nil && result.OK() {
		return false, err.Error()
	}
	return false, result.Describe()
}
