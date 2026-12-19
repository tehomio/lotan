package hubcloseout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/openspecarchive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// noHooks disables every hook a repository (or the mirror it is a worktree
// of) carries: the hub never runs code from a repo it mirrors.
const noHooks = "core.hooksPath=/dev/null"

// commitIdentity is the author and committer of the commits the hub makes
// (the archive commit); the server's own git config is never consulted for it.
var commitIdentity = []string{"-c", "user.name=lotan-server", "-c", "user.email=lotan-server@localhost", "-c", "commit.gpgsign=false", "-c", "tag.gpgSign=false"}

// refPattern is a ref the hub will hand to git: no leading dash (so it can
// never read as an option), no "..", no whitespace or glob characters.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

func validRef(ref string) error {
	if !refPattern.MatchString(ref) || strings.Contains(ref, "..") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") {
		return fmt.Errorf("hubcloseout: %q is not a usable git ref", ref)
	}
	return nil
}

// hooklessRunner runs every git command with hooks disabled and a fixed
// commit identity.
type hooklessRunner struct{ inner process.Runner }

func (h hooklessRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 0 && argv[0] == "git" {
		pre := append([]string{"git", "-c", noHooks}, commitIdentity...)
		argv = append(pre, argv[1:]...)
	}
	return h.inner.Run(argv, opts)
}

// Worktree is one ephemeral detached worktree of a repo's mirror, valid only
// inside the WithWorktree callback that received it. It satisfies the git side
// of supervisorflows.CloseoutTree (Archive, Rebase, PushLease); the caller owns
// publishing, which needs the forge.
type Worktree struct {
	dir    string
	runner process.Runner
	remote string
}

var _ interface {
	Archive(ctx context.Context, change, epic string) error
	Rebase(ctx context.Context, onto string) (supervisorflows.RebaseResult, error)
	PushLease(ctx context.Context, branch string) error
} = (*Worktree)(nil)

// Dir is the worktree's directory.
func (w *Worktree) Dir() string { return w.dir }

func (w *Worktree) git(args ...string) (process.CommandResult, error) {
	return w.runner.Run(append([]string{"git"}, args...), process.Options{Cwd: w.dir})
}

// Head is the worktree's HEAD commit.
func (w *Worktree) Head() (string, error) {
	r, err := w.git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(r.Stdout), nil
}

// Archive archives the OpenSpec change (openspecarchive.Archive) and commits
// it in the worktree. A refusal is an *supervisorflows.ArchiveRefusal.
func (w *Worktree) Archive(ctx context.Context, change, epic string) error {
	_, err := openspecarchive.Archive(ctx, w.runner, w.dir, change, epic)
	return err
}

// Rebase rebases HEAD onto onto (a ref of the mirror, e.g. origin/main). A
// conflict is aborted before it is reported, leaving the tree clean.
func (w *Worktree) Rebase(ctx context.Context, onto string) (supervisorflows.RebaseResult, error) {
	if err := ctx.Err(); err != nil {
		return supervisorflows.RebaseResult{}, err
	}
	if err := validRef(onto); err != nil {
		return supervisorflows.RebaseResult{}, err
	}
	_, err := w.git("rebase", onto)
	if err == nil {
		return supervisorflows.RebaseResult{}, nil
	}
	var failed *process.CommandFailed
	if !errors.As(err, &failed) {
		return supervisorflows.RebaseResult{}, err
	}
	res := supervisorflows.RebaseResult{Conflict: true}
	if r, derr := w.runner.Run([]string{"git", "diff", "--name-only", "--diff-filter=U"}, process.Options{Cwd: w.dir, NoCheck: true}); derr == nil {
		for _, f := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
			if f != "" {
				res.Files = append(res.Files, f)
			}
		}
	}
	if _, aerr := w.runner.Run([]string{"git", "rebase", "--abort"}, process.Options{Cwd: w.dir, NoCheck: true}); aerr != nil {
		return res, aerr
	}
	if len(res.Files) == 0 {
		// A failure with nothing unmerged is not a conflict (a bad ref,
		// a dirty tree): do not let the caller read it as one.
		return supervisorflows.RebaseResult{}, err
	}
	return res, nil
}

// PushLease pushes HEAD to branch on the mirror's origin with
// --force-with-lease, never --force. The lease is the commit origin/<branch>
// had when the mirror last fetched, so a push that raced someone else's is
// refused rather than overwriting it. A branch absent upstream is leased as
// "must not exist".
func (w *Worktree) PushLease(ctx context.Context, branch string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validRef(branch); err != nil {
		return err
	}
	expect := ""
	r, err := w.runner.Run([]string{"git", "rev-parse", "--verify", "--quiet", "refs/remotes/" + w.remote + "/" + branch + "^{commit}"},
		process.Options{Cwd: w.dir, NoCheck: true})
	if err != nil {
		return err
	}
	if r.OK() {
		expect = strings.TrimSpace(r.Stdout)
	}
	_, err = w.git("push", "--force-with-lease=refs/heads/"+branch+":"+expect, w.remote, "HEAD:refs/heads/"+branch)
	return err
}

// WithWorktree syncs repo's mirror and runs fn in a detached worktree of ref
// (a ref of the mirror, e.g. origin/epic/lot-1), all under the repo's mutex.
// Every git command in it runs with hooks disabled (core.hooksPath=/dev/null),
// and the worktree is removed when fn returns.
func (m *Mirrors) WithWorktree(ctx context.Context, repo hubstore.Repo, ref string, fn func(w *Worktree) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validRef(ref); err != nil {
		return err
	}
	return m.With(repo, func(path string, runner process.Runner) (err error) {
		runner = hooklessRunner{inner: runner}
		parent, err := os.MkdirTemp(m.Dir, "worktree-*")
		if err != nil {
			return err
		}
		dir := filepath.Join(parent, "tree")
		defer func() {
			_, _ = runner.Run([]string{"git", "-C", path, "worktree", "remove", "--force", dir}, process.Options{NoCheck: true})
			_ = os.RemoveAll(parent)
			_, _ = runner.Run([]string{"git", "-C", path, "worktree", "prune"}, process.Options{NoCheck: true})
		}()
		if _, err := runner.Run([]string{"git", "-C", path, "worktree", "add", "--detach", dir, ref}, process.Options{}); err != nil {
			return fmt.Errorf("cannot open a worktree of %s at %s: %w", repo.HubRepoID, ref, err)
		}
		return fn(&Worktree{dir: dir, runner: runner, remote: mirrorRemote})
	})
}
