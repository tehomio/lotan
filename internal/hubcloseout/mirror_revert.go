package hubcloseout

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
)

// ErrRevertBranchTaken means the branch a revert was to be pushed to already
// exists on the remote and does not hold a revert of that commit. It is never
// overwritten.
var ErrRevertBranchTaken = errors.New("hubcloseout: the revert branch already exists with other content")

// RevertRequest is one commit to revert onto a new branch.
type RevertRequest struct {
	// Commit is the commit to revert, a 7-40 character hex SHA. It must be an
	// ancestor of origin/<Base>. A merge commit is reverted against its first
	// parent, the branch it was merged into; a squash or plain commit as is.
	Commit string
	// Base is the branch Commit is on; the revert is made on top of its tip.
	// Empty means the repository's default branch.
	Base string
	// Branch is the new branch the revert is pushed to. It must not be Base.
	Branch string
}

// RevertResult is what RevertCommit did.
type RevertResult struct {
	// Head is the tip of Branch on the remote: the revert commit.
	Head string
	// Existed is true when Branch was already on the remote carrying this
	// revert (an earlier try pushed it), so nothing was pushed now.
	Existed bool
	// Conflict is true when the revert does not apply cleanly to Base's tip;
	// Files names the conflicting paths and nothing was pushed.
	Conflict bool
	Files    []string
}

// revertMarker is the line `git revert` writes into the message of the commit
// it makes, which ties a pushed branch to the commit it reverts.
func revertMarker(sha string) string { return "This reverts commit " + sha }

// RevertCommit reverts req.Commit on top of origin/<req.Base> in a hookless
// worktree of repo's refreshed mirror and pushes the result to a new branch
// req.Branch of the remote. It never forces: a branch that already holds this
// revert is reported as Existed (so a restarted caller adopts it), and one
// that holds anything else is ErrRevertBranchTaken. A revert that conflicts
// is aborted and reported as Conflict, leaving the worktree clean. A commit
// that is not on Base is an error wrapping ErrCommitNotOnDefaultBranch.
func (m *Mirrors) RevertCommit(ctx context.Context, repo hubstore.Repo, req RevertRequest) (RevertResult, error) {
	commit := strings.TrimSpace(req.Commit)
	if !IsValidCommitSHA(commit) {
		return RevertResult{}, fmt.Errorf("%w: invalid commit SHA %q", ErrCommitNotOnDefaultBranch, commit)
	}
	base := cmp.Or(strings.TrimSpace(req.Base), strings.TrimSpace(repo.DefaultBranch), "main")
	if err := validRef(base); err != nil {
		return RevertResult{}, err
	}
	if err := validRef(req.Branch); err != nil {
		return RevertResult{}, err
	}
	if req.Branch == base {
		return RevertResult{}, fmt.Errorf("hubcloseout: the revert branch must not be the base branch %q", base)
	}
	var res RevertResult
	err := m.WithWorktree(ctx, repo, mirrorRemote+"/"+base, func(w *Worktree) error {
		var err error
		res, err = w.revert(ctx, commit, base, req.Branch)
		return err
	})
	if err != nil {
		return RevertResult{}, err
	}
	return res, nil
}

// revert is RevertCommit's work inside a worktree at origin/<base>.
func (w *Worktree) revert(ctx context.Context, commit, base, branch string) (RevertResult, error) {
	out, err := w.runner.Run([]string{"git", "rev-parse", "--verify", "--quiet", commit + "^{commit}"}, process.Options{Cwd: w.dir, NoCheck: true})
	if err != nil {
		return RevertResult{}, err
	}
	full := strings.TrimSpace(out.Stdout)
	if out.ReturnCode != 0 || full == "" {
		return RevertResult{}, fmt.Errorf("%w: commit %s is not reachable on %s/%s", ErrCommitNotOnDefaultBranch, commit, mirrorRemote, base)
	}
	anc, err := w.runner.Run([]string{"git", "merge-base", "--is-ancestor", full, "HEAD"}, process.Options{Cwd: w.dir, NoCheck: true})
	if err != nil {
		return RevertResult{}, err
	}
	switch anc.ReturnCode {
	case 0:
	case 1:
		return RevertResult{}, fmt.Errorf("%w: commit %s is not an ancestor of %s/%s", ErrCommitNotOnDefaultBranch, commit, mirrorRemote, base)
	default:
		return RevertResult{}, fmt.Errorf("git merge-base --is-ancestor failed (exit %d): %s", anc.ReturnCode, strings.TrimSpace(anc.Stderr))
	}

	// A branch an earlier try pushed is adopted when it carries this revert.
	remoteBranch := mirrorRemote + "/" + branch
	if tip, err := w.runner.Run([]string{"git", "rev-parse", "--verify", "--quiet", "refs/remotes/" + remoteBranch + "^{commit}"}, process.Options{Cwd: w.dir, NoCheck: true}); err != nil {
		return RevertResult{}, err
	} else if tip.ReturnCode == 0 {
		msg, err := w.git("log", "-n", "1", "--format=%B", strings.TrimSpace(tip.Stdout), "--")
		if err != nil {
			return RevertResult{}, err
		}
		if !strings.Contains(msg.Stdout, revertMarker(full)) {
			return RevertResult{}, fmt.Errorf("%w: %s", ErrRevertBranchTaken, remoteBranch)
		}
		return RevertResult{Head: strings.TrimSpace(tip.Stdout), Existed: true}, nil
	}

	parents, err := w.git("rev-list", "--parents", "-n", "1", full)
	if err != nil {
		return RevertResult{}, err
	}
	args := []string{"revert", "--no-edit"}
	n := len(strings.Fields(parents.Stdout)) - 1
	switch n {
	case 1:
	case 2:
		args = append(args, "-m", "1")
	default:
		return RevertResult{}, fmt.Errorf("hubcloseout: commit %s has %d parents and cannot be reverted", commit, n)
	}
	if _, err := w.git(append(args, full)...); err != nil {
		var failed *process.CommandFailed
		if !errors.As(err, &failed) {
			return RevertResult{}, err
		}
		files := w.unmergedFiles()
		_, aerr := w.runner.Run([]string{"git", "revert", "--abort"}, process.Options{Cwd: w.dir, NoCheck: true})
		if len(files) == 0 {
			// Nothing unmerged is not a conflict (an empty revert, a dirty
			// tree): do not let the caller read it as one.
			return RevertResult{}, err
		}
		if aerr != nil {
			return RevertResult{}, aerr
		}
		return RevertResult{Conflict: true, Files: files}, nil
	}
	head, err := w.Head()
	if err != nil {
		return RevertResult{}, err
	}
	if err := w.Push(ctx, branch); err != nil {
		return RevertResult{}, err
	}
	return RevertResult{Head: head}, nil
}

// unmergedFiles is the paths left conflicted in the worktree.
func (w *Worktree) unmergedFiles() []string {
	r, err := w.runner.Run([]string{"git", "diff", "--name-only", "--diff-filter=U"}, process.Options{Cwd: w.dir, NoCheck: true})
	if err != nil {
		return nil
	}
	var files []string
	for _, f := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files
}
