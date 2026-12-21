// artifacts.go strips gitignored build output (target/, node_modules/ and
// the like) from idle linked worktrees. It deletes a directory only when git
// itself says the directory is ignored and tracks nothing inside it, never
// follows a symlink, and never touches the primary checkout.

package worktreesweep

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worktrees"
)

// ArtifactStripOptions is one strip of one linked worktree.
type ArtifactStripOptions struct {
	// Tree is the linked worktree to strip: absolute, a real directory (not
	// a symlink) whose .git is a file.
	Tree string
	// RepoRoot is the primary checkout, which is always refused.
	RepoRoot string
	// ArtifactDirs are the directory basenames ([worktree] artifact_dirs)
	// matched at any depth.
	ArtifactDirs []string
	// DryRun measures what would go and removes nothing.
	DryRun bool
	// Runner runs git; nil means process.Default. Every git command runs
	// with GIT_OPTIONAL_LOCKS=0.
	Runner process.Runner
}

// StrippedArtifact is one matched directory: removed, or with DryRun, what
// would be.
type StrippedArtifact struct {
	Path  string
	Bytes int64
}

// ArtifactStripResult is what one strip did. Err is set, and nothing was
// walked, when the tree itself was refused; Errors names each directory the
// strip could not judge or remove, which it then left alone.
type ArtifactStripResult struct {
	Tree     string
	Stripped []StrippedArtifact
	// Bytes is the total size of the regular files under Stripped.
	Bytes  int64
	Errors []string
	Err    error
}

// StripWorktreeArtifacts walks opts.Tree without following symlinks,
// skipping .git and any nested checkout, and removes every real directory
// whose basename is in opts.ArtifactDirs once all of these hold:
//
//  1. it lies inside the tree with no symlink between the tree and it;
//  2. `git check-ignore -q -- ./<rel>` exits 0 (a matched directory git does
//     not ignore is descended into instead, so an ignored dir nested in it
//     still counts);
//  3. `git ls-files -z -- ./<rel>` prints nothing, so no force-added tracked
//     file lives inside it (otherwise the whole directory is kept).
//
// Read-only directories inside it are made writable before removal, as
// Go's module cache and some Cargo outputs are.
func StripWorktreeArtifacts(opts ArtifactStripOptions) ArtifactStripResult {
	res := ArtifactStripResult{Tree: opts.Tree}
	if err := refuseStripRoot(opts.Tree, opts.RepoRoot); err != nil {
		res.Err = err
		return res
	}
	names := map[string]bool{}
	for _, name := range opts.ArtifactDirs {
		if name != "" {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return res
	}
	runner := opts.Runner
	if runner == nil {
		runner = process.Default
	}
	s := &artifactStrip{tree: opts.Tree, names: names, dryRun: opts.DryRun, runner: lockFreeRunner{inner: runner}, res: &res}
	if err := filepath.WalkDir(opts.Tree, s.visit); err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("walk %s: %v", opts.Tree, err))
	}
	return res
}

// refuseStripRoot says why tree may not be stripped: it is not a clean
// absolute path, it is the primary checkout, it is a symlink or not a
// directory, or its .git is not the file a linked worktree has.
func refuseStripRoot(tree, repoRoot string) error {
	if tree == "" || !filepath.IsAbs(tree) || filepath.Clean(tree) != tree {
		return fmt.Errorf("worktreesweep: strip %q: not a clean absolute path", tree)
	}
	if repoRoot != "" && (filepath.Clean(repoRoot) == tree || canonicalPath(repoRoot) == canonicalPath(tree)) {
		return fmt.Errorf("worktreesweep: strip %s: refusing the primary checkout", tree)
	}
	info, err := os.Lstat(tree)
	switch {
	case err != nil:
		return fmt.Errorf("worktreesweep: strip %s: %w", tree, err)
	case info.Mode()&fs.ModeSymlink != 0 || !info.IsDir():
		return fmt.Errorf("worktreesweep: strip %s: not a real directory", tree)
	}
	gitInfo, err := os.Lstat(filepath.Join(tree, ".git"))
	if err != nil || !gitInfo.Mode().IsRegular() {
		return fmt.Errorf("worktreesweep: strip %s: not a linked worktree (its .git is not a file)", tree)
	}
	return nil
}

// artifactStrip is one strip's walk state.
type artifactStrip struct {
	tree   string
	names  map[string]bool
	dryRun bool
	runner process.Runner
	res    *ArtifactStripResult
}

func (s *artifactStrip) visit(path string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		if path == s.tree {
			return walkErr
		}
		s.res.Errors = append(s.res.Errors, fmt.Sprintf("%s: %v", path, walkErr))
		if d != nil && d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	if path == s.tree {
		return nil
	}
	if d.Name() == ".git" {
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	// WalkDir reports a symlink as a non-directory and never follows it.
	if !d.IsDir() {
		return nil
	}
	if holdsGitEntry(path) {
		return filepath.SkipDir // a nested checkout is another repository's
	}
	if !s.names[d.Name()] {
		return nil
	}
	return s.judge(path)
}

// judge applies the containment and git checks to a matched directory and
// strips it when they pass. It returns nil to keep descending (git does not
// ignore it) or filepath.SkipDir.
func (s *artifactStrip) judge(path string) error {
	rel, err := containedRel(s.tree, path)
	if err != nil {
		s.res.Errors = append(s.res.Errors, err.Error())
		return filepath.SkipDir
	}
	arg := "./" + filepath.ToSlash(rel)
	ignored, err := s.checkIgnored(arg)
	if err != nil {
		s.res.Errors = append(s.res.Errors, fmt.Sprintf("%s: %v", path, err))
		return filepath.SkipDir
	}
	if !ignored {
		return nil
	}
	tracked, err := s.tracksAny(arg)
	if err != nil {
		s.res.Errors = append(s.res.Errors, fmt.Sprintf("%s: %v", path, err))
		return filepath.SkipDir
	}
	if tracked {
		return filepath.SkipDir
	}
	size := treeBytes(path)
	if !s.dryRun {
		chmodWritable(path)
		if err := os.RemoveAll(path); err != nil {
			s.res.Errors = append(s.res.Errors, fmt.Sprintf("remove %s: %v", path, err))
			return filepath.SkipDir
		}
	}
	s.res.Stripped = append(s.res.Stripped, StrippedArtifact{Path: path, Bytes: size})
	s.res.Bytes += size
	return filepath.SkipDir
}

// containedRel is path relative to tree, refused when it escapes tree or
// any component from tree down to path is not a real directory.
func containedRel(tree, path string) (string, error) {
	rel, err := filepath.Rel(tree, path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s: not inside %s", path, tree)
	}
	at := tree
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if err != nil {
			return "", fmt.Errorf("%s: %w", at, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("%s: %s is not a real directory", path, at)
		}
	}
	return rel, nil
}

// checkIgnored asks git whether arg (a ./-prefixed path, so no pathspec
// magic applies) is ignored: exit 0 is ignored, 1 is not, anything else an
// error.
func (s *artifactStrip) checkIgnored(arg string) (bool, error) {
	result, err := s.runner.Run([]string{worktrees.GitBin, "-C", s.tree, "check-ignore", "-q", "--", arg}, process.Options{NoCheck: true})
	if err != nil {
		return false, err
	}
	switch result.ReturnCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, errors.New(result.Describe())
}

// tracksAny reports whether git tracks any file at or under arg. The
// pathspec is literal, so a glob character in a parent's name matches only
// itself.
func (s *artifactStrip) tracksAny(arg string) (bool, error) {
	result, err := s.runner.Run([]string{worktrees.GitBin, "-C", s.tree, "--literal-pathspecs", "ls-files", "-z", "--", arg}, process.Options{NoCheck: true})
	if err != nil {
		return false, err
	}
	if !result.OK() {
		return false, errors.New(result.Describe())
	}
	return result.Stdout != "", nil
}

// treeBytes is the total size of the regular files under dir, symlinks not
// followed; an unreadable part counts as nothing.
func treeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// chmodWritable gives the owner full access to every real directory under
// dir, so os.RemoveAll can empty read-only ones. Symlinks are not followed
// and failures are left for RemoveAll to report.
func chmodWritable(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			if info, err := d.Info(); err == nil && info.Mode().Perm()&0o700 != 0o700 {
				_ = os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

// ArtifactWorktree is one linked worktree idle enough to strip, and why.
type ArtifactWorktree struct {
	Path, BeadID, RunID, Why string
}

// EligibleArtifactWorktrees lists the linked worktrees whose build artifacts
// may be stripped: registered, identity-verified scheduler and workflow
// trees that no process sits in and that are either held by a parked run or
// owned by no live run (archived, dead-worker, closed in its grace, or
// retired). The primary checkout, unmapped dirs, quarantined trees and any
// tree of an active, unparked run are never listed. It returns nothing when
// [worktree] strip_artifacts_enabled is off, and fails closed — no trees and
// an error — when the process cwd probe cannot be read. A nil runner means
// process.Default; an empty probeRoot means the live process table.
func EligibleArtifactWorktrees(cfg *config.Config, st *store.Store, runner process.Runner, probeRoot string) ([]ArtifactWorktree, error) {
	if cfg == nil || st == nil {
		return nil, errors.New("worktreesweep: EligibleArtifactWorktrees needs a Config and a Store")
	}
	if !cfg.Worktree.StripArtifactsEnabled || len(cfg.Worktree.ArtifactDirs) == 0 {
		return nil, nil
	}
	if runner == nil {
		runner = process.Default
	}
	if probeRoot == "" {
		probeRoot = procRoot
	}
	busy, err := busyPathsAt(probeRoot)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: which directories processes sit in could not be read: %w", err)
	}
	cands, err := inventory(cfg, st, lockFreeRunner{inner: runner})
	if err != nil {
		return nil, err
	}
	board, err := st.LoadBoard()
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: reading the board: %w", err)
	}
	var out []ArtifactWorktree
	for _, c := range cands {
		if !c.Registered || (c.Kind != kindSchedulerTree && c.Kind != kindWorkflowTree) || isQuarantined(filepath.Base(c.Path)) || inUse(busy, c.Path) {
			continue
		}
		w := ArtifactWorktree{Path: c.Path, BeadID: c.BeadID, RunID: c.RunID}
		switch {
		case c.LiveRunID != "":
			run, ok := board.Runs[c.LiveRunID]
			if !ok || !run.Parked() {
				continue
			}
			w.RunID, w.Why = c.LiveRunID, "parked"
		case c.Retired:
			w.Why = "retired"
		default:
			w.Why = "no live run"
		}
		out = append(out, w)
	}
	return out, nil
}
