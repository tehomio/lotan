package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// Exit codes matching the legacy worktree_sync.py contract.
const (
	ExitOK        = 0
	ExitRefused   = 1
	ExitConflict  = 3
	ExitTransient = 4
)

const (
	gitDefaultTimeout = 120 * time.Second
	gitSyncTimeout    = 300 * time.Second
)

var (
	inProgressMarkers = []string{"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD"}
	protectedBranches = map[string]bool{"main": true, "master": true}
)

// StopError is a structured refusal or transient failure from Setup, Sync, or Cleanup.
type StopError struct {
	Status string
	Reason string
	Code   int
}

func (e *StopError) Error() string {
	return e.Status + ": " + e.Reason
}

// SetupResult is the JSON payload emitted by `shachar worktrees setup`.
type SetupResult struct {
	Action   string `json:"action"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
	Base     string `json:"base"`
	Status   string `json:"status"`
	Head     string `json:"head"`
}

// SyncResult is the JSON payload emitted by `shachar worktrees sync`.
type SyncResult struct {
	Action     string `json:"action"`
	Branch     string `json:"branch"`
	Base       string `json:"base"`
	HeadBefore string `json:"head_before"`
	HeadAfter  string `json:"head_after"`
	Status     string `json:"status"`
}

// CleanupResult is the JSON payload emitted by `shachar worktrees cleanup`.
type CleanupResult struct {
	Action   string `json:"action"`
	Status   string `json:"status"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
}

type worktreeEntry struct {
	Path     string
	Branch   string
	Prunable bool
}

func defaultRunner(r process.Runner) process.Runner {
	if r != nil {
		return r
	}
	return process.Default
}

func runGit(r process.Runner, repo string, timeout time.Duration, args ...string) (process.CommandResult, error) {
	if timeout <= 0 {
		timeout = gitDefaultTimeout
	}
	argv := append([]string{GitBin, "-C", repo}, args...)
	return defaultRunner(r).Run(argv, process.Options{Timeout: timeout})
}

func gitOut(r process.Runner, repo string, args ...string) (string, error) {
	res, err := runGit(r, repo, gitDefaultTimeout, args...)
	if err != nil || !res.OK() {
		return "", &StopError{Status: "unverified", Reason: "git-failed", Code: ExitRefused}
	}
	return strings.TrimSpace(res.Stdout), nil
}

// resolvePath returns an absolute path with existing symlinked ancestors resolved,
// matching Python's Path.resolve() even when the target leaf does not exist yet.
func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
	}
}

func samePath(a, b string) bool {
	return resolvePath(a) == resolvePath(b)
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func listWorktrees(r process.Runner, repo string) ([]worktreeEntry, error) {
	out, err := gitOut(r, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var entries []worktreeEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "worktree ") {
			entries = append(entries, worktreeEntry{Path: strings.TrimPrefix(line, "worktree ")})
		} else if len(entries) > 0 && line != "" {
			k, v, _ := strings.Cut(line, " ")
			switch k {
			case "branch":
				entries[len(entries)-1].Branch = v
			case "prunable":
				entries[len(entries)-1].Prunable = true
			}
		}
	}
	return entries, nil
}

func fetchAndResolve(r process.Runner, repo, base string, fetch, fallback bool) (string, error) {
	if fetch {
		rawRemotes, err := gitOut(r, repo, "remote")
		if err != nil {
			return "", err
		}
		remotes := map[string]bool{}
		for _, line := range strings.Split(rawRemotes, "\n") {
			if name := strings.TrimSpace(line); name != "" {
				remotes[name] = true
			}
		}
		cand := "origin"
		if before, _, ok := strings.Cut(base, "/"); ok {
			cand = before
		}
		remote := ""
		if remotes[cand] {
			remote = cand
		} else if remotes["origin"] {
			remote = "origin"
		}
		if remote != "" {
			res, err := runGit(r, repo, gitDefaultTimeout, "fetch", remote)
			if err != nil || !res.OK() {
				return "", &StopError{Status: "fetch-failed", Reason: "origin-fetch-failed", Code: ExitTransient}
			}
		}
	}
	if res, err := runGit(r, repo, gitDefaultTimeout, "rev-parse", "--verify", base+"^{commit}"); err == nil && res.OK() {
		return strings.TrimSpace(res.Stdout), nil
	}
	if fallback && base == "origin/main" {
		if res, err := runGit(r, repo, gitDefaultTimeout, "rev-parse", "--verify", "refs/heads/main^{commit}"); err == nil && res.OK() {
			return strings.TrimSpace(res.Stdout), nil
		}
	}
	return "", &StopError{Status: "base-missing", Reason: "cannot resolve " + base, Code: ExitRefused}
}

func markerPresent(r process.Runner, wt, marker string) (bool, error) {
	raw, err := gitOut(r, wt, "rev-parse", "--git-path", marker)
	if err != nil {
		return false, err
	}
	p := raw
	if !filepath.IsAbs(p) {
		p = filepath.Join(wt, p)
	}
	return pathExists(p), nil
}

// Setup creates or reuses a linked worktree on branch based on base.
func Setup(r process.Runner, repo, worktree, branch, base string) (SetupResult, error) {
	if protectedBranches[branch] {
		return SetupResult{}, &StopError{Status: "main-branch", Reason: "protected-branch-refused", Code: ExitRefused}
	}
	if base == "" {
		base = "origin/main"
	}
	repo = resolvePath(repo)
	worktree = resolvePath(worktree)
	baseSHA, err := fetchAndResolve(r, repo, base, true, false)
	if err != nil {
		return SetupResult{}, err
	}
	entries, err := listWorktrees(r, repo)
	if err != nil {
		return SetupResult{}, err
	}
	ref := "refs/heads/" + branch
	out := SetupResult{Action: "setup", Worktree: worktree, Branch: branch, Base: baseSHA}
	for _, entry := range entries {
		if samePath(entry.Path, worktree) {
			if entry.Branch == ref && !entry.Prunable && isDir(worktree) {
				head, err := gitOut(r, worktree, "rev-parse", "HEAD")
				if err != nil {
					return SetupResult{}, err
				}
				out.Status = "reused"
				out.Head = head
				return out, nil
			}
			return SetupResult{}, &StopError{Status: "worktree-mismatch", Reason: "existing-worktree-does-not-match", Code: ExitRefused}
		}
	}
	if pathExists(worktree) {
		return SetupResult{}, &StopError{Status: "worktree-exists", Reason: "target-path-occupied", Code: ExitRefused}
	}
	for _, entry := range entries {
		if entry.Branch == ref {
			return SetupResult{}, &StopError{Status: "branch-in-use", Reason: "branch-checked-out-elsewhere", Code: ExitRefused}
		}
	}
	if err := os.MkdirAll(filepath.Dir(worktree), 0o755); err != nil {
		return SetupResult{}, &StopError{Status: "unverified", Reason: "git-error", Code: ExitRefused}
	}
	cmd := []string{"worktree", "add", "--no-guess-remote"}
	if res, err := runGit(r, repo, gitDefaultTimeout, "show-ref", "--verify", "--quiet", ref); err == nil && res.OK() {
		cmd = append(cmd, "--", worktree, branch)
	} else {
		cmd = append(cmd, "-b", branch, "--", worktree, baseSHA)
	}
	add, err := runGit(r, repo, gitDefaultTimeout, cmd...)
	if err != nil || !add.OK() {
		reason := strings.TrimSpace(add.Stderr)
		if reason == "" {
			reason = "git-worktree-add-failed"
		}
		return SetupResult{}, &StopError{Status: "worktree-add-failed", Reason: reason, Code: ExitRefused}
	}
	head, err := gitOut(r, worktree, "rev-parse", "HEAD")
	if err != nil {
		return SetupResult{}, err
	}
	out.Status = "created"
	out.Head = head
	return out, nil
}

// Sync fetches base and merges or rebases worktree onto it.
// If beforeMutate is non-nil, it is invoked immediately before running merge/rebase.
func Sync(r process.Runner, worktree, base, strategy string, beforeMutate func()) (SyncResult, error) {
	if base == "" {
		base = "origin/main"
	}
	if strategy == "" {
		strategy = "merge"
	}
	worktree = resolvePath(worktree)
	if !isDir(worktree) {
		return SyncResult{}, &StopError{Status: "not-a-worktree", Reason: "directory-missing", Code: ExitRefused}
	}
	rawParts, err := gitOut(r, worktree, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return SyncResult{}, err
	}
	parts := strings.Split(rawParts, "\n")
	if len(parts) != 2 {
		return SyncResult{}, &StopError{Status: "not-a-worktree", Reason: "invalid-git-worktree", Code: ExitRefused}
	}
	if samePath(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])) {
		return SyncResult{}, &StopError{Status: "primary-checkout", Reason: "primary-checkout-refused", Code: ExitRefused}
	}
	sym, err := runGit(r, worktree, gitDefaultTimeout, "symbolic-ref", "--quiet", "--short", "HEAD")
	branch := strings.TrimSpace(sym.Stdout)
	if err != nil || !sym.OK() || branch == "" {
		return SyncResult{}, &StopError{Status: "detached-head", Reason: "head-not-on-branch", Code: ExitRefused}
	}
	if protectedBranches[branch] {
		return SyncResult{}, &StopError{Status: "main-branch", Reason: "protected-branch-refused", Code: ExitRefused}
	}

	before, err := gitOut(r, worktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return SyncResult{}, err
	}
	baseSHA, err := fetchAndResolve(r, worktree, base, true, false)
	if err != nil {
		return SyncResult{}, err
	}
	res := SyncResult{
		Action:     "sync",
		Branch:     branch,
		Base:       baseSHA,
		HeadBefore: before,
		HeadAfter:  before,
	}
	if anc, err := runGit(r, worktree, gitDefaultTimeout, "merge-base", "--is-ancestor", baseSHA, "HEAD"); err == nil && anc.OK() {
		res.Status = "current"
		return res, nil
	}
	for _, m := range inProgressMarkers {
		present, err := markerPresent(r, worktree, m)
		if err != nil {
			return SyncResult{}, err
		}
		if present {
			return SyncResult{}, &StopError{Status: "operation-in-progress", Reason: "operation-in-progress", Code: ExitRefused}
		}
	}
	statusOut, err := gitOut(r, worktree, "status", "--porcelain")
	if err != nil {
		return SyncResult{}, err
	}
	if statusOut != "" {
		return SyncResult{}, &StopError{Status: "dirty", Reason: "worktree-has-local-changes", Code: ExitRefused}
	}

	if beforeMutate != nil {
		beforeMutate()
	}

	var cmd []string
	var markers []string
	var abort []string
	var status string
	if strategy == "rebase" {
		cmd = []string{"-c", "rebase.autoStash=false", "rebase", "--no-autostash", baseSHA}
		markers = []string{"rebase-merge", "rebase-apply"}
		abort = []string{"rebase", "--abort"}
		status = "rebased"
	} else {
		cmd = []string{"-c", "merge.autoStash=false", "merge", "--no-edit", "--no-autostash", baseSHA}
		markers = []string{"MERGE_HEAD"}
		abort = []string{"merge", "--abort"}
		status = "merged"
	}
	if mut, err := runGit(r, worktree, gitSyncTimeout, cmd...); err != nil || !mut.OK() {
		for _, m := range markers {
			if present, mErr := markerPresent(r, worktree, m); mErr == nil && present {
				_, _ = runGit(r, worktree, gitDefaultTimeout, abort...)
				return SyncResult{}, &StopError{Status: "conflict", Reason: strategy + "-conflict-aborted", Code: ExitConflict}
			}
		}
		return SyncResult{}, &StopError{Status: "sync-failed", Reason: strategy + "-failed", Code: ExitRefused}
	}

	after, err := gitOut(r, worktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return SyncResult{}, err
	}
	if anc, err := runGit(r, worktree, gitDefaultTimeout, "merge-base", "--is-ancestor", baseSHA, "HEAD"); err != nil || !anc.OK() {
		return SyncResult{}, &StopError{Status: "unverified", Reason: "base-not-in-head", Code: ExitRefused}
	}
	res.Status = status
	res.HeadAfter = after
	return res, nil
}

// Cleanup safely removes a linked worktree and deletes its branch.
func Cleanup(r process.Runner, repo, worktree, branch, base string, force bool) (CleanupResult, error) {
	if base == "" {
		base = "origin/main"
	}
	repo = resolvePath(repo)
	worktree = resolvePath(worktree)
	entries, err := listWorktrees(r, repo)
	if err != nil {
		return CleanupResult{}, err
	}
	primary := repo
	if len(entries) > 0 {
		primary = resolvePath(entries[0].Path)
		if samePath(primary, worktree) {
			return CleanupResult{}, &StopError{Status: "primary-checkout", Reason: "primary-checkout-refused", Code: ExitRefused}
		}
	}
	var entry *worktreeEntry
	for i := range entries {
		if samePath(entries[i].Path, worktree) {
			entry = &entries[i]
			break
		}
	}
	wtBranch := ""
	if entry != nil {
		wtBranch = strings.TrimPrefix(entry.Branch, "refs/heads/")
	}
	target := branch
	if target == "" {
		target = wtBranch
	}
	if protectedBranches[target] {
		return CleanupResult{}, &StopError{Status: "main-branch", Reason: "protected-branch-refused", Code: ExitRefused}
	}
	if entry != nil && branch != "" && wtBranch != "" && wtBranch != branch && !force {
		return CleanupResult{}, &StopError{Status: "worktree-mismatch", Reason: "worktree-holds-different-branch", Code: ExitRefused}
	}

	ref := ""
	if target != "" {
		ref = "refs/heads/" + target
	}
	exists := false
	if ref != "" {
		if res, err := runGit(r, primary, gitDefaultTimeout, "show-ref", "--verify", "--quiet", ref); err == nil && res.OK() {
			exists = true
		}
	}
	if exists && !force {
		baseSHA, err := fetchAndResolve(r, primary, base, false, true)
		if err != nil {
			return CleanupResult{}, err
		}
		if anc, err := runGit(r, primary, gitDefaultTimeout, "merge-base", "--is-ancestor", ref, baseSHA); err != nil || !anc.OK() {
			return CleanupResult{}, &StopError{Status: "not-merged", Reason: target + " is not merged into " + base, Code: ExitRefused}
		}
	}
	if entry != nil {
		rm := []string{"worktree", "remove"}
		if force {
			rm = append(rm, "--force")
		}
		rm = append(rm, worktree)
		if res, err := runGit(r, primary, gitDefaultTimeout, rm...); err != nil || !res.OK() {
			return CleanupResult{}, &StopError{Status: "worktree-remove-failed", Reason: "could-not-remove-worktree", Code: ExitRefused}
		}
	} else if pathExists(worktree) {
		return CleanupResult{}, &StopError{Status: "worktree-mismatch", Reason: "path-is-not-a-registered-worktree", Code: ExitRefused}
	}
	if exists {
		if res, err := runGit(r, primary, gitDefaultTimeout, "branch", "-D", target); err != nil || !res.OK() {
			return CleanupResult{}, &StopError{Status: "branch-delete-failed", Reason: "could-not-delete-" + target, Code: ExitRefused}
		}
	}
	return CleanupResult{Action: "cleanup", Status: "removed", Worktree: worktree, Branch: target}, nil
}

// AsStopError extracts a *StopError from err, if present.
func AsStopError(err error) (*StopError, bool) {
	var stop *StopError
	if errors.As(err, &stop) {
		return stop, true
	}
	return nil, false
}
