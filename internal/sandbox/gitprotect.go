package sandbox

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// gitProtection is the set of Git paths an agent must not write: code that a
// later host-side git would run (hooks, config, info/attributes, submodule
// gitdirs), the gitfile that points a linked worktree at its gitdir and the
// commondir file that points a gitdir at its common dir. The
// rest of the Git common dir (objects, refs, logs, index, lock files) stays
// writable so commit, fetch and push keep working.
//
// Resolving it never mutates the host: a protected path that does not exist
// yet is reported anyway, and each backend decides what it can do with it.
type gitProtection struct {
	// CommonDir is the cleaned Git common dir ("" when not a Git checkout).
	CommonDir string
	// Dirs are protected directory trees: hooks, info, modules.
	Dirs []string
	// Files are protected files: config, the main checkout's config.worktree
	// and commondir, and every existing worktrees/<name>/config.worktree.
	Files []string
	// WorktreeFiles are this linked worktree's own gitdir config.worktree and
	// commondir (which a later host-side git follows to find the common dir).
	WorktreeFiles []string
	// GitFile is a linked worktree's <WorktreeDir>/.git gitfile; empty in a
	// main checkout, whose .git directory stays writable.
	GitFile string
}

// all is every protected path, directories first.
func (g gitProtection) all() []string {
	out := append([]string{}, g.Dirs...)
	out = append(out, g.Files...)
	out = append(out, g.WorktreeFiles...)
	if g.GitFile != "" {
		out = append(out, g.GitFile)
	}
	return out
}

// resolveGitProtectedPaths finds the Git escape paths for a worktree. A
// symlinked <worktreeDir>/.git is refused: it could redirect the protection
// away from the gitdir git actually uses.
func resolveGitProtectedPaths(worktreeDir, gitCommonDir string) (gitProtection, error) {
	if gitCommonDir == "" {
		return gitProtection{}, nil
	}
	common := filepath.Clean(gitCommonDir)
	g := gitProtection{
		CommonDir: common,
		Dirs: []string{
			filepath.Join(common, "hooks"), filepath.Join(common, "info"), filepath.Join(common, "modules"),
		},
		Files: []string{
			filepath.Join(common, "config"), filepath.Join(common, "config.worktree"), filepath.Join(common, "commondir"),
		},
	}
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return gitProtection{}, errs.Configf("[worker.sandbox] cannot list the Git worktrees to protect: %v", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		f := filepath.Join(common, "worktrees", e.Name(), "config.worktree")
		if _, err := os.Lstat(f); err == nil {
			g.Files = append(g.Files, f)
		}
	}
	if worktreeDir == "" {
		return g, nil
	}
	gitPath := filepath.Join(filepath.Clean(worktreeDir), ".git")
	info, err := os.Lstat(gitPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return g, nil
	case err != nil:
		return gitProtection{}, errs.Configf("[worker.sandbox] cannot inspect %s: %v", gitPath, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return gitProtection{}, errs.Configf("[worker.sandbox] %s is a symlink; refusing to sandbox a worktree "+
			"whose gitdir could be redirected", gitPath)
	case info.Mode().IsRegular():
		gitdir, err := readGitdir(gitPath)
		if err != nil {
			return gitProtection{}, err
		}
		g.GitFile = gitPath
		for _, name := range []string{"config.worktree", "commondir"} {
			if f := filepath.Join(gitdir, name); !slices.Contains(g.Files, f) {
				g.WorktreeFiles = append(g.WorktreeFiles, f)
			}
		}
	}
	return g, nil
}

// readGitdir parses the "gitdir: <path>" line of a linked worktree's gitfile;
// a relative path is relative to the gitfile's directory.
func readGitdir(gitPath string) (string, error) {
	f, err := os.Open(gitPath) //nolint:gosec // the worktree's own gitfile
	if err != nil {
		return "", errs.Configf("[worker.sandbox] cannot read %s: %v", gitPath, err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "gitdir:"); ok {
			dir := strings.TrimSpace(rest)
			if dir != "" && !hasControl(dir) {
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(filepath.Dir(gitPath), dir)
				}
				return filepath.Clean(dir), nil
			}
		}
	}
	return "", errs.Configf("[worker.sandbox] %s is not a gitdir file; refusing to sandbox the worktree", gitPath)
}
