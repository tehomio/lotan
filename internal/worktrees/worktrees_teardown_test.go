package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// TestEnsurePropagatesACopyRefusalInsteadOfReportingIt pins the one thing
// every other copy test leaves open by calling copyIn directly: that Ensure
// RAISES a copy failure rather than swallowing or downgrading it. Turning the
// call site into `_ = copyIn(cfg, path)` leaves the whole file green today —
// Ensure then returns a Worktree with Created: true and a nil error for a run
// whose credential never arrived, which is the worst shape this failure can
// take, because the pane starts and only fails later somewhere unrelated.
//
// The contrast with TestAFailingSetupCommandIsReportedNotRaised is the point,
// and it is why SetupFailures is asserted here too: setup_commands are
// REPORTED (a failed `mise trust` must not strand an otherwise fine worktree),
// copy_paths are RAISED (a worktree missing its credential is not fine). A
// mutant that filed the refusal into SetupFailures instead of returning it
// would be moving a failure from the second bucket to the first.
func TestEnsurePropagatesACopyRefusalInsteadOfReportingIt(t *testing.T) {
	cfg, repo := newTestConfig(t)
	// An entry that escapes the worktree, which is copyEntry's own refusal
	// rather than copyFile2's. The source is PLANTED even though the refusal
	// precedes os.Stat(source), so that this test turns red for exactly
	// one reason — a regression in Ensure's propagation — and not also for a
	// regression in that ordering, which
	// TestCopyInRefusesAnEscapingEntryEvenWhenItsSourceIsMissing owns.
	cfg.Worktree.CopyPaths = []string{"../victim/.vault_pass"}
	victimDir := filepath.Join(filepath.Dir(repo), "victim")
	if err := os.MkdirAll(victimDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", victimDir, err)
	}
	if err := os.WriteFile(filepath.Join(victimDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(victim source): %v", err)
	}
	cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err == nil {
		t.Fatalf("Ensure: want the copy refusal to propagate, got nil (result = %+v)", result)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), notLocalRefusal) {
		t.Errorf("Ensure error = %v, want the copy_paths refusal", err)
	}
	if len(result.SetupFailures) != 0 {
		t.Errorf("SetupFailures = %v, want empty — a copy refusal is raised, not reported like a setup failure", result.SetupFailures)
	}
	// And it aborts BEFORE setup: copyIn precedes runSetup, so a refused copy
	// must not leave a setup command having run against a worktree the
	// scheduler is about to disown.
	if opts := runner.OptionsMatching("mise", "trust"); len(opts) != 0 {
		t.Errorf("the setup command ran %d time(s), want 0 — Ensure must abort at the copy refusal", len(opts))
	}
}

// gitWorktreeRunner is a RecordingRunner that also performs `git worktree`'s
// DISK effects. Every other test in this package can leave the runner inert,
// because what they assert about is one call in isolation; the teardown tests
// below cannot, because what they pin is what the NEXT tick meets, and the
// branch Ensure takes on that tick turns on whether <path>/.git is on disk —
// exactly the thing an inert runner never changes.
//
// Three behaviours are modelled and nothing else: `worktree add` creates the
// directory and a .git file in it; `worktree add … -b <branch>` FAILS once
// that branch exists, the way git does, which is what turns the teardown's
// branch question (Remove drops the tree, not the branch) into an asserted
// fact; and `worktree remove` deletes the directory, but only when the
// scripted result says it succeeded, so a test can register a failing remove
// and get a tree that really is still there.
//
// Separate from observingRunner (worktrees_helpers_test.go) rather than
// folded into it: that stub exists for its observe hook, which fires AFTER
// Run has returned and so can never make a call fail — and a failing
// `add -b` is the whole point here.
//
// The same three behaviours are modelled over process.RecordingRunner for
// every test that needs a real-looking `git worktree add`.
type gitWorktreeRunner struct {
	process.RecordingRunner
	t        *testing.T
	branches map[string]bool
}

func newGitWorktreeRunner(t *testing.T) *gitWorktreeRunner {
	t.Helper()
	return &gitWorktreeRunner{t: t, branches: map[string]bool{}}
}

func (r *gitWorktreeRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	call := append([]string(nil), argv...)
	creating := len(call) >= 8 && call[3] == "worktree" && call[4] == "add" && call[6] == "-b"
	if creating && r.branches[call[7]] {
		// Routed through the embedded RecordingRunner rather than appending to
		// r.Calls/r.CallOptions by hand: Register + Run is what gives this
		// branch the SAME deep copy of opts (RecordingRunner.Run's copyOptions,
		// unexported in package process and so unreachable from here directly)
		// that every other call in this package gets, and the same NoCheck/finalize
		// semantics — Run(), not a hand-built CommandFailed, is what decides
		// whether the non-zero exit becomes an error. A prior version of this
		// stub appended the raw opts, aliasing the caller's Options.Env map
		// against recorded history instead of copying it.
		r.Responses = append(r.Responses, process.Response{
			Prefix: call,
			Result: process.CommandResult{
				ReturnCode: 128,
				Stderr:     "fatal: a branch named '" + call[7] + "' already exists",
			},
		})
		return r.RecordingRunner.Run(call, opts)
	}

	result, err := r.RecordingRunner.Run(call, opts)
	if err != nil || !result.OK() {
		return result, err
	}
	if len(call) >= 7 && call[3] == "worktree" && call[4] == "add" {
		path := call[5]
		mustMkdirAll(r.t, path)
		// Write the ".git" file's content the way a real `git worktree add`
		// does: not just the repo's own ".git", but the PER-WORKTREE metadata
		// directory beneath it. Nothing in this package reads the content
		// back today, but a fixture whose disk shape diverges from real git
		// for no reason is
		// drift worth avoiding.
		gitdir := "gitdir: " + call[2] + "/.git/worktrees/" + filepath.Base(path) + "\n"
		if writeErr := os.WriteFile(filepath.Join(path, ".git"), []byte(gitdir), 0o644); writeErr != nil {
			r.t.Fatalf("WriteFile(%q/.git): %v", path, writeErr)
		}
		if creating {
			r.branches[call[7]] = true
		} else {
			r.branches[call[6]] = true
		}
	}
	if len(call) >= 7 && call[3] == "worktree" && call[4] == "remove" {
		if removeErr := os.RemoveAll(call[len(call)-1]); removeErr != nil {
			r.t.Fatalf("RemoveAll(%q): %v", call[len(call)-1], removeErr)
		}
	}
	return result, err
}

// duplicatedEntryConfig gives cfg a CopyPaths list naming the production entry
// TWICE, and plants the source. The duplicated entry is the shape that
// GUARANTEES a successful copy precedes the refusal — the first occurrence
// lands the credential in the fresh tree, the second finds it there and is
// refused — which is what makes it the fixture for the ORPHAN half of the
// teardown: anything left behind is a real credential at 0600, not an empty
// directory.
func duplicatedEntryConfig(t *testing.T, cfg *config.Config, repo string) {
	t.Helper()
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass", "infra/ansible/.vault_pass"}
}

// TestEnsureTearsDownTheWorktreeWhoseCopyRefusalFired pins two failures of a
// bare `if err := copyIn(cfg, path); err != nil { return … }` at once.
//
// (1) copyIn is a loop with no rollback, and the duplicated entry guarantees
// the first occurrence's copy LANDED before the second was refused. Ensure
// returns before its caller records RunWorktreeReady, so the run's worktree
// field stays empty and the reaper gated on it never touches the tree: the
// vault password would sit at 0600 in an untracked worktree nothing ever
// cleans up. (2) the tree that survives is also what makes the refusal
// one-shot — that half is
// TestASecondEnsureAfterACopyRefusalRefusesAgainRatherThanAdopting.
//
// The worktree Ensure created must be torn down when its copy refusal fires.
func TestEnsureTearsDownTheWorktreeWhoseCopyRefusalFired(t *testing.T) {
	cfg, repo := newTestConfig(t)
	duplicatedEntryConfig(t, cfg, repo)
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := newGitWorktreeRunner(t)

	_, ensureErr := Ensure(cfg, "tevel-a1", runner)

	assertConfigError(t, ensureErr, "already exists") // the refusal itself still surfaces
	// The teardown ran, with the same runner the `add` used, against the tree
	// this call created.
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1 — the refused copy must take its tree with it", len(calls))
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("Stat(%q) = %v, want IsNotExist — the worktree outlived its own copy refusal", path, statErr)
	}
	// The credential the FIRST occurrence copied went with it. This is the
	// assertion the orphan finding is about: an implementation that emptied the
	// tree without removing it would pass the check above and fail this one.
	copied := filepath.Join(path, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Stat(copied); !os.IsNotExist(statErr) {
		t.Errorf("Stat(%q) = %v, want IsNotExist — the landed credential was orphaned", copied, statErr)
	}
}

// TestASecondEnsureAfterACopyRefusalRefusesAgainRatherThanAdopting pins that
// the refusal repeats every tick instead of firing once and going quiet.
//
// Without the teardown this is the shape the bug takes: tick 1 returns the
// refusal and the caller hands the bead back, but the tree it left has a
// .git, so tick 2 returns Created: false from the check at the top of Ensure
// WITHOUT calling copyIn at all — no refusal, no error, and a pane spawned
// into a worktree whose credential never arrived. One `git add -f` would buy
// a single loud error followed by an indefinite run of silent
// credential-less worktrees.
//
// The second `add` is also where the branch question is answered: Remove
// deletes the TREE, not the branch `add -b` created, so tick 2's `add … -b`
// fails exactly as git's does and the existing branch-already-exists fallback
// checks the same branch out into a fresh tree. That fallback is what makes
// the teardown repeatable.
//
// A repeat Ensure must refuse again, not adopt the half-built tree.
func TestASecondEnsureAfterACopyRefusalRefusesAgainRatherThanAdopting(t *testing.T) {
	cfg, repo := newTestConfig(t)
	duplicatedEntryConfig(t, cfg, repo)
	path, branch, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := newGitWorktreeRunner(t)

	for _, tick := range []string{"first", "second"} {
		_, ensureErr := Ensure(cfg, "tevel-a1", runner)
		if ensureErr == nil {
			t.Fatalf("%s tick: Ensure = nil, want the copy refusal — a silently adopted worktree", tick)
		}
		assertConfigError(t, ensureErr, "already exists")
	}

	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "add", path, "-b", branch); len(calls) != 2 {
		t.Errorf("`worktree add -b` ran %d time(s), want 2 — both ticks must create the tree", len(calls))
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "add", path, branch); len(calls) != 1 {
		t.Errorf("the branch-already-exists fallback ran %d time(s), want 1 — only the second tick meets the branch the first left", len(calls))
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("Stat(%q) = %v, want IsNotExist", path, statErr)
	}
}

// TestEnsureStillSurfacesTheRefusalWhenTheTeardownFails pins that a teardown
// which fails must not swallow — or replace — the refusal it was cleaning up
// after. Remove REPORTS (bool) rather than erroring, so the original comes
// back either way; this is the one path where the message has to GAIN
// something, because a tree that could not be removed is a tree the next tick
// really will adopt, and only an operator can break that loop by hand.
//
// A failing teardown must not mask the refusal Ensure returns.
func TestEnsureStillSurfacesTheRefusalWhenTheTeardownFails(t *testing.T) {
	cfg, repo := newTestConfig(t)
	duplicatedEntryConfig(t, cfg, repo)
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := newGitWorktreeRunner(t)
	runner.Register([]string{GitBin, "-C", repo, "worktree", "remove"}, "", 1)

	_, ensureErr := Ensure(cfg, "tevel-a1", runner)

	if ensureErr == nil {
		t.Fatalf("Ensure = nil, want the copy refusal")
	}
	assertConfigError(t, ensureErr, "already exists") // the refusal, not just the teardown failure
	if !strings.Contains(ensureErr.Error(), "could NOT be removed") {
		t.Errorf("Ensure error = %v, want it to name the failed teardown", ensureErr)
	}
	if !strings.Contains(ensureErr.Error(), path) {
		t.Errorf("Ensure error = %v, want it to name %q — the tree an operator has to remove by hand", ensureErr, path)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("Stat(%q) = %v, want the tree still present — the fixture's failing remove did not take", path, statErr)
	}
}

// loopAfterCreateRunner plants a self-referential symlink the instant `git
// worktree add` lands a fresh tree — the only way to get a resolve-failure
// fixture into a tree Ensure itself creates, since the tree does not exist
// before `add` runs and copyIn runs immediately afterward inside the very
// same call, with no seam for a test to reach in between the two the way
// TestCopyInPropagatesAResolveFailureRatherThanSkippingTheEntry does by
// calling copyIn directly against an already-built worktree.
//
// It models a runner whose creation step is followed by a symlink loop.
type loopAfterCreateRunner struct {
	*gitWorktreeRunner
}

func (r *loopAfterCreateRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	result, err := r.gitWorktreeRunner.Run(argv, opts)
	call := append([]string(nil), argv...)
	if len(call) >= 7 && call[3] == "worktree" && call[4] == "add" && result.OK() {
		loop := filepath.Join(call[5], "loop")
		if _, statErr := os.Lstat(loop); os.IsNotExist(statErr) {
			mustSymlink(r.t, loop, loop)
		}
	}
	return result, err
}

// TestEnsureTearsDownTheWorktreeOnANonConfigCopyFailureToo pins that the wide
// `if err := copyIn(cfg, path); err != nil` catch in Ensure — not narrowed to
// errs.ErrConfig — actually gets exercised: every other teardown test refuses
// through copyFile2's pre-existing-target refusal, an errs.ErrConfig. Ensure's
// own comment says the wide catch is deliberate because orphaning is "a
// property of the LOOP" rather than of that one refusal — nothing drove that
// claim through Ensure itself until this test, which reaches a symlink loop
// (mirroring TestCopyInPropagatesAResolveFailureRatherThanSkippingTheEntry's
// fixture) THROUGH Ensure via loopAfterCreateRunner rather than by calling
// copyIn bare.
//
// Two things are asserted: the teardown still ran (the tree Ensure created is
// gone), and — because the teardown here SUCCEEDS — the ORIGINAL error
// surfaces unwrapped: not errs.ErrConfig, and naming the resolve failure.
//
// The teardown applies to non-config copy failures as well.
func TestEnsureTearsDownTheWorktreeOnANonConfigCopyFailureToo(t *testing.T) {
	cfg, repo := newTestConfig(t)
	sourceDir := mustMkdirAll(t, filepath.Join(repo, "loop", "x"))
	if err := os.WriteFile(filepath.Join(sourceDir, ".vault_pass"), []byte(containmentMarker), 0o600); err != nil {
		t.Fatalf("WriteFile(source): %v", err)
	}
	cfg.Worktree.CopyPaths = []string{"loop/x/.vault_pass"}
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := &loopAfterCreateRunner{gitWorktreeRunner: newGitWorktreeRunner(t)}

	_, ensureErr := Ensure(cfg, "tevel-a1", runner)

	if ensureErr == nil {
		t.Fatalf("Ensure = nil, want a resolve failure — the loop must not be silently skipped")
	}
	if errors.Is(ensureErr, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want a non-config error — the original verdict, not the refusal's", ensureErr)
	}
	if !strings.Contains(ensureErr.Error(), "copy loop/x/.vault_pass into worktree") {
		t.Errorf("Ensure error = %v, want it to name the resolve failure's entry", ensureErr)
	}
	if calls := runner.CallsMatching(GitBin, "-C", repo, "worktree", "remove", "--force", path); len(calls) != 1 {
		t.Errorf("`git worktree remove` ran %d time(s), want 1 — the teardown must still run on a non-config failure", len(calls))
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("Stat(%q) = %v, want IsNotExist — the tree outlived a refusal that was not even a ConfigError", path, statErr)
	}
}
