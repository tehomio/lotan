package hubcloseout

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
)

// mirrorRemote is the remote every mirror names its upstream.
const mirrorRemote = "origin"

// mirrorFetchRefspec lands the upstream's branches under origin/*, so the
// bare mirror answers the same `origin/<branch>` refs the closeout gate asks
// of a standalone checkout.
const mirrorFetchRefspec = "+refs/heads/*:refs/remotes/origin/*"

// credentialEnv is the ambient credential variables a mirror's git (and the
// GitHub credential helper behind it) may read, besides config.GitEnv's
// scrubbed baseline. Nothing else of the server's environment reaches git.
var credentialEnv = []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND"}

// Mirrors manages one bare, blobless git mirror per hub_repo_id under Dir:
// <Dir>/<sha256(hub_repo_id)[:16]>.git. The closeout gate only reads commits
// and trees, so no blob is ever needed. Every use of one repo's mirror is
// serialised by a per-repo mutex (With), so a refresh never races a gate's
// own fetch.
type Mirrors struct {
	// Dir is the workspace directory (--workspace-dir).
	Dir string
	// Runner runs git; nil is process.Default.
	Runner process.Runner
	// CredentialHelper, when set, is passed to git as -c credential.helper=...
	// (--git-credentials-helper). GH_TOKEN/GITHUB_TOKEN reach git through the
	// environment.
	CredentialHelper string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Path is repo's mirror directory.
func (m *Mirrors) Path(hubRepoID string) string {
	sum := sha256.Sum256([]byte(hubRepoID))
	return filepath.Join(m.Dir, hex.EncodeToString(sum[:])[:16]+".git")
}

// With creates or refreshes repo's mirror (git fetch --prune origin) and runs
// fn with its path and a Runner that runs git non-interactively, all under
// the repo's mutex.
func (m *Mirrors) With(repo hubstore.Repo, fn func(path string, runner process.Runner) error) error {
	unlock := m.lock(repo.HubRepoID)
	defer unlock()
	runner := &gitRunner{inner: m.Runner, helper: m.CredentialHelper}
	path := m.Path(repo.HubRepoID)
	if err := m.sync(runner, repo, path); err != nil {
		return err
	}
	return fn(path, runner)
}

func (m *Mirrors) lock(id string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l, ok := m.locks[id]
	if !ok {
		l = &sync.Mutex{}
		m.locks[id] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (m *Mirrors) sync(runner process.Runner, repo hubstore.Repo, path string) error {
	if strings.TrimSpace(repo.GitRemoteURL) == "" {
		return fmt.Errorf("repo %s has no git_remote_url to mirror", repo.HubRepoID)
	}
	git := func(args ...string) error {
		_, err := runner.Run(append([]string{"git"}, args...), process.Options{})
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(m.Dir, 0o750); err != nil {
			return err
		}
		if err := git("clone", "--bare", "--filter=blob:none", "--", repo.GitRemoteURL, path); err != nil {
			_ = os.RemoveAll(path)
			return fmt.Errorf("cannot mirror %s: %w", repo.HubRepoID, err)
		}
	} else if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"-C", path, "remote", "set-url", mirrorRemote, repo.GitRemoteURL},
		{"-C", path, "config", "remote." + mirrorRemote + ".fetch", mirrorFetchRefspec},
		{"-C", path, "fetch", "--prune", "--quiet", mirrorRemote},
	} {
		if err := git(args...); err != nil {
			return fmt.Errorf("cannot refresh the mirror of %s: %w", repo.HubRepoID, err)
		}
	}
	return nil
}

// gitRunner runs commands that carry no explicit environment under
// config.GitEnv's scrubbed baseline (GIT_TERMINAL_PROMPT=0, so a missing
// credential fails instead of prompting) plus the credential variables. A
// command with its own Env (the release probe) is passed through untouched.
// Every git command gets -c credential.helper=<helper> (when set), so the
// closeout gate's own fetch/ls-remote against origin authenticate like the
// mirror's clone and refresh.
type gitRunner struct {
	inner  process.Runner
	helper string
}

func (g *gitRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if g.helper != "" && len(argv) > 0 && argv[0] == "git" {
		argv = append([]string{"git", "-c", "credential.helper=" + g.helper}, argv[1:]...)
	}
	if opts.Env == nil {
		opts.Env = config.GitEnv()
		for _, name := range credentialEnv {
			if v, ok := os.LookupEnv(name); ok {
				opts.Env[name] = v
			}
		}
	}
	inner := g.inner
	if inner == nil {
		inner = process.Default
	}
	return inner.Run(argv, opts)
}
