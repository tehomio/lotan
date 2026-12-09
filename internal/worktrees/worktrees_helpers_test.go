package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
)

// Invariant legend. Test comments across this package's worktrees_*_test.go
// files cite these copy_paths / path invariants by letter:
//
//	(a) a non-local entry (absolute, empty, or ".." escaping after cleaning)
//	    is refused lexically by filepath.IsLocal, before anything is touched;
//	(b) an entry whose spelling stays local but escapes through a planted
//	    symlink is refused by the kernel-resolved containment check;
//	(c) a DANGLING symlink (leaf or directory component) is refused
//	    fail-closed (fspath.ErrDanglingSymlink);
//	(d) containment checks the resolved PARENT as well as the resolved
//	    target, not the target alone;
//	(e) a degenerate entry naming the worktree root itself (".", "a/..") or
//	    an empty entry is refused, with a distinct message for the former;
//	(f) the legitimate production entry still copies when the worktree root
//	    is handed over unresolved (symlinked TMPDIR);
//	(g) Paths resolves a relative Worktree.Root under the repo root through
//	    symlinks, and an absolute name_template wins as-is.
//
// observingRunner embeds the shared process.RecordingRunner, which now
// records both argv and Options (Calls / CallOptions), so this stub exists
// ONLY for the observe hook: Ensure's copy-then-setup ORDER is observable
// only to something that looks at disk while a setup command is notionally
// running, and the shared fake has no hook for that. Adding one there is out
// of scope — no other package needs it.
//
// Run defensively copies argv before using it, mirroring copyArgv's
// discipline in the shared fake (the same discipline copyOptions's own doc
// comment invokes for Env) — harmless at today's single call site, but this
// stub should not fall out of step with the discipline the diff it lives in
// invokes elsewhere.
//
// The hook fires AFTER RecordingRunner.Run has recorded the call, so
// r.Calls/r.CallOptions already include the current call by the time observe
// runs — chosen deliberately so a future hook could key off len(r.Calls) to
// identify which call it is on without an off-by-one. The only current
// consumer stats disk and is indifferent to the order.
type observingRunner struct {
	process.RecordingRunner
	observe func(argv []string, opts process.Options)
}

func (r *observingRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	call := append([]string(nil), argv...)
	result, err := r.RecordingRunner.Run(call, opts)
	if r.observe != nil {
		r.observe(call, opts)
	}
	return result, err
}

// writeSecret plants a mode-0600 credential at repo/infra/ansible/.vault_pass
// and returns its path. Chmod is explicit because os.WriteFile's mode is
// masked by the process umask on create.
func writeSecret(t *testing.T, repo string) string {
	t.Helper()
	dir := filepath.Join(repo, "infra", "ansible")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	secret := filepath.Join(dir, ".vault_pass")
	if err := os.WriteFile(secret, []byte("hunter2"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", secret, err)
	}
	if err := os.Chmod(secret, 0o600); err != nil {
		t.Fatalf("Chmod(%q): %v", secret, err)
	}
	return secret
}

// newTestConfig builds the shared fixture: a fresh repo directory, and a worktree root that is a
// SIBLING of the repo (not nested under it), matching every test's
// expectations about where a worktree path resolves to.
func newTestConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", repo, err)
	}
	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	return &cfg, repo
}

// mustMkdirAll and mustSymlink are the fixture verbs the containment tests are
// mostly made of. They exist for the reason writeSecret does: an `if err != nil
// { t.Fatalf }` per directory is real cyclomatic complexity in a test whose
// actual control flow is a straight line, and it buries the fixture's SHAPE —
// which is the only interesting thing about it — in error handling.
func mustMkdirAll(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	return dir
}

// mustResolve is fspath.ResolvePrefix with the test's error handling folded in.
// The containment fixtures' pre-flight guards resolve constantly, and a failure
// to resolve a fixture path means the fixture is not the shape the test believes
// it is, so it is fatal here rather than folded into the assertion. (Fixtures
// that build a symlink loop or a dangling link deliberately resolve THROUGH
// copyIn, not through this helper.)
func mustResolve(t *testing.T, path string) string {
	t.Helper()
	resolved, err := fspath.ResolvePrefix(path)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", path, err)
	}
	return resolved
}

// mustSymlink takes its arguments in os.Symlink's order: the path the link
// POINTS AT first, the link itself second.
func mustSymlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", link, target, err)
	}
	return link
}

// newRealpathFixture is newTestConfig's sibling for the containment tests, and
// the two are not interchangeable. newTestConfig puts the repo and the worktree
// at the SAME depth, which collapses source onto target for a ".."-bearing
// entry. The VERDICT survives that collapse — containment precedes
// os.Stat(source) and copyFile2 entirely, so copyFile2's pre-existing-target
// refusal is not reachable on such an input — but the SIDE-EFFECT assertions
// do not: "the credential did not leave" and "the source was not touched"
// would name one and the same file,
// and could no longer tell an escape from a no-op. Here the worktree is one
// level DEEPER than the repo (<tmp>/wt/run against <tmp>/repo), so an escaped
// target's parent is neither inside the worktree nor inside the repo.
//
// EvalSymlinks on t.TempDir() because the containment check compares REALPATHS:
// under a symlinked TMPDIR the fixture's own path spellings would otherwise
// disagree with what copyIn resolves them to.
//
// It returns the three paths and creates the two directories; planting a source
// and building the config are the caller's, because that is exactly where these
// tests differ from each other — the "…EvenWhenItsSourceIsMissing" tests depend
// on the source NOT being planted.
func newRealpathFixture(t *testing.T) (tmp, repo, wt string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(t.TempDir()): %v", err)
	}
	repo = mustMkdirAll(t, filepath.Join(tmp, "repo"))
	wt = mustMkdirAll(t, filepath.Join(tmp, "wt", "run"))
	return tmp, repo, wt
}

// assertConfigError asserts the three things every containment refusal has to
// be at once: an error at all, an errs.ErrConfig (an illegal copy_paths entry,
// not an I/O failure), and the SPECIFIC refusal named by want — the last of
// which is what keeps some other refusal from catching a case by accident and
// passing as "still an errs.ErrConfig".
//
// t.Errorf rather than t.Fatalf on purpose: the callers' side-effect assertions
// name the escaped credential, and they must still run — and report — when a
// mutant drops the refusal and copyIn returns nil.
func assertConfigError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Errorf("copyIn: want an error containing %q, got nil", want)
		return
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("copyIn error = %v, want the refusal containing %q", err, want)
	}
}

// assertDanglingRefusal asserts a dangling-symlink refusal is BOTH things at
// once: an errs.ErrConfig (scheduler/spawn.go abandons and releases the bead
// only on errs.ErrScheduler-family errors, and treats containment refusals as
// KindConfig by construction — a plain wrapped error escapes the tick instead)
// and still an fspath.ErrDanglingSymlink, naming the entry. The first catches
// a regression to fmt.Errorf; the second a Configf that drops the cause.
func assertDanglingRefusal(t *testing.T, err error, entry string) {
	t.Helper()
	if err == nil {
		t.Errorf("copyIn: want a dangling-symlink refusal for entry %q, got nil", entry)
		return
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want errs.ErrConfig — a dangling-symlink refusal must be a config refusal so the scheduler releases the bead", err)
	}
	if !errors.Is(err, fspath.ErrDanglingSymlink) {
		t.Errorf("copyIn error = %v, want fspath.ErrDanglingSymlink in the chain", err)
	}
	if !strings.Contains(err.Error(), "dangling symlink") || !strings.Contains(err.Error(), entry) {
		t.Errorf("copyIn error = %v, want it to name entry %q and the dangling symlink", err, entry)
	}
}

// notLocalRefusal is the text of copyEntry's filepath.IsLocal refusal.
const notLocalRefusal = "must be a relative path inside the worktree"

// assertNotConfigResolveError asserts a resolve failure surfaced as itself: an
// error at all, NOT errs.ErrConfig (the filesystem could not answer, which is
// not the same verdict as an illegal entry), not a dangling-link refusal, and
// naming the entry it failed on and the resolve that failed.
func assertNotConfigResolveError(t *testing.T, err error, entry string) {
	t.Helper()
	if err == nil {
		t.Errorf("copyIn: want a resolve failure for entry %q, got nil — the entry must not be silently accepted or skipped", entry)
		return
	}
	if errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want a non-config error — an unresolvable path is not the same verdict as an illegal entry", err)
	}
	if errors.Is(err, fspath.ErrDanglingSymlink) {
		t.Errorf("copyIn error = %v, want the loop failure, not a dangling-link refusal", err)
	}
	if want := "copy " + entry + " into worktree"; !strings.Contains(err.Error(), want) {
		t.Errorf("copyIn error = %v, want it to name the entry (%q)", err, want)
	}
	// The loop is what failed, not some later step (an os.MkdirAll through the
	// loop fails with the same wrapper): filepath.EvalSymlinks names itself.
	if !strings.Contains(err.Error(), "EvalSymlinks") {
		t.Errorf("copyIn error = %v, want the resolve failure itself", err)
	}
}

// listTree returns every path under root, relative to it, in walk order.
func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q): %v", root, err)
	}
	return out
}

// copyInErr is copyIn for the tests that assert only its error: copyIn also
// returns the landed copies, which only the ignore-guard tests inspect.
func copyInErr(cfg *config.Config, worktree string) error {
	_, err := copyIn(cfg, worktree)
	return err
}
