package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestFetchFailureStopsBeforeCreationCopyAndSetup(t *testing.T) {
	for _, uncheckedResult := range []bool{false, true} {
		t.Run(map[bool]string{false: "checked-error", true: "nonzero-without-error"}[uncheckedResult], func(t *testing.T) {
			cfg, repo := newTestConfig(t)
			writeSecret(t, repo)
			cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
			cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}
			fetch := []string{"git", "-C", repo, "fetch", "origin", "--quiet"}
			runner := &process.RecordingRunner{}
			if uncheckedResult {
				// Default returns nonzero without an error even for checked calls.
				runner.Default = &process.CommandResult{ReturnCode: 128, Stdout: "fetch failed"}
			} else {
				runner.Register(fetch, "fetch failed", 128)
			}
			path, _, err := Paths(cfg, "tevel-a1")
			if err != nil {
				t.Fatal(err)
			}

			wt, err := Ensure(cfg, "tevel-a1", runner)

			var failed *process.CommandFailed
			if !errors.As(err, &failed) {
				t.Fatalf("Ensure = %+v / %v, want fetch CommandFailed", wt, err)
			}
			if failed.Result.ReturnCode != 128 || !slices.Equal(failed.Result.Argv, fetch) {
				t.Errorf("failure result = %+v, want failed fetch", failed.Result)
			}
			if len(runner.Calls) != 1 || !slices.Equal(runner.Calls[0], fetch) {
				t.Fatalf("Calls = %v, want only %v (no add, fallback, guard, setup or teardown)", runner.Calls, fetch)
			}
			if runner.CallOptions[0].NoCheck {
				t.Error("fetch must request checked execution")
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Errorf("worktree/copy path exists after failed fetch: %v", statErr)
			}
		})
	}
}

// Execution errors must propagate unchanged, retaining the original cause.
type fetchExecutionErrorRunner struct {
	process.RecordingRunner
	err error
}

func (r *fetchExecutionErrorRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	result, _ := r.RecordingRunner.Run(argv, opts)
	return result, r.err
}

func TestFetchExecutionErrorIsReturnedUnchanged(t *testing.T) {
	cfg, repo := newTestConfig(t)
	cause := errors.New("cannot execute git")
	runner := &fetchExecutionErrorRunner{err: cause}
	_, err := Ensure(cfg, "tevel-a1", runner)
	if err != cause {
		t.Errorf("Ensure error = %v, want original %v", err, cause)
	}
	fetch := []string{"git", "-C", repo, "fetch", "origin", "--quiet"}
	if len(runner.Calls) != 1 || !slices.Equal(runner.Calls[0], fetch) {
		t.Errorf("Calls = %v, want only %v", runner.Calls, fetch)
	}
}

func TestANewWorktreeBranchesOffTheConfiguredBase(t *testing.T) {
	cfg, repo := newTestConfig(t)
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !result.Created {
		t.Errorf("Created = false, want true")
	}

	wantPath, wantBranch, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if result.Path != wantPath || result.Branch != wantBranch {
		t.Errorf("Ensure returned (%q, %q), want (%q, %q)", result.Path, result.Branch, wantPath, wantBranch)
	}

	// Full argv, element-by-element — not just the trailing flags — so a
	// mutant that reorders "-C"/repo or drops "--quiet" is caught.
	wantFetch := []string{"git", "-C", repo, "fetch", "origin", "--quiet"}
	wantAdd := []string{"git", "-C", repo, "worktree", "add", wantPath, "-b", "sched/a1", "origin/main"}

	if len(runner.Calls) != 2 {
		t.Fatalf("Calls = %v, want exactly 2 (fetch, add)", runner.Calls)
	}
	if !slices.Equal(runner.Calls[0], wantFetch) {
		t.Errorf("fetch call = %v, want %v", runner.Calls[0], wantFetch)
	}
	if runner.CallOptions[0].NoCheck {
		t.Error("fetch must request checked execution")
	}
	if !slices.Equal(runner.Calls[1], wantAdd) {
		t.Errorf("add call = %v, want %v", runner.Calls[1], wantAdd)
	}
}

// TestANewWorktreeHonoursANonDefaultBaseRefAndBranchTemplate is the
// companion to the test above, and exists because that one drives ONLY the
// shipped defaults.
//
// With BaseRef left at "origin/main" and BranchTemplate at "sched/{slug}",
// three call sites that READ CONFIG are indistinguishable from hardcoded
// constants: `remote := RemoteOf(cfg.Worktree.BaseRef)` could be
// `remote := "origin"`, the add's trailing base ref could be the "origin/main"
// literal, and Paths' branch could be "sched/"+slug — all three survive the
// rest of the suite. RemoteOf is the one that matters: its whole reason for
// existing is this call site (see its doc comment — a fleet cutting from
// `upstream/trunk` would otherwise fetch a remote nothing updates and branch
// off a stale ref), and TestRemoteOf proves the FUNCTION while nothing proved
// that Ensure calls it.
//
// So this fixture changes both values away from their defaults at once, and
// asserts the full argv element-by-element.
func TestANewWorktreeHonoursANonDefaultBaseRefAndBranchTemplate(t *testing.T) {
	cfg, repo := newTestConfig(t)
	cfg.Worktree.BaseRef = "upstream/trunk"
	cfg.Worktree.BranchTemplate = "wip/{bead}-{slug}"
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if result.Branch != "wip/tevel-a1-a1" {
		t.Errorf("branch = %q, want %q", result.Branch, "wip/tevel-a1-a1")
	}

	wantFetch := []string{"git", "-C", repo, "fetch", "upstream", "--quiet"}
	wantAdd := []string{"git", "-C", repo, "worktree", "add", result.Path, "-b", "wip/tevel-a1-a1", "upstream/trunk"}
	if len(runner.Calls) != 2 {
		t.Fatalf("Calls = %v, want exactly 2 (fetch, add)", runner.Calls)
	}
	if !slices.Equal(runner.Calls[0], wantFetch) {
		t.Errorf("fetch call = %v, want %v (the remote the base ref NAMES, not \"origin\")", runner.Calls[0], wantFetch)
	}
	if !slices.Equal(runner.Calls[1], wantAdd) {
		t.Errorf("add call = %v, want %v", runner.Calls[1], wantAdd)
	}
}

func TestAnExistingBranchIsCheckedOutInsteadOfRecreated(t *testing.T) {
	cfg, repo := newTestConfig(t)
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", repo, "worktree", "add"}, "already exists", 1)

	wantPath, wantBranch, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}

	_, err = Ensure(cfg, "tevel-a1", runner)
	if err == nil {
		t.Fatalf("Ensure: want an error, got nil")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("errors.Is(err, errs.ErrScheduler) = false; err = %v", err)
	}
	var cf *process.CommandFailed
	if !errors.As(err, &cf) {
		t.Errorf("errors.As(err, &cf) = false; err = %v (%T)", err, err)
	}

	adds := runner.CallsMatching("git", "-C", repo, "worktree", "add")
	if len(adds) != 2 {
		t.Fatalf("adds = %v, want exactly 2 (the -b attempt, then the plain checkout)", adds)
	}
	wantFirst := []string{"git", "-C", repo, "worktree", "add", wantPath, "-b", wantBranch, "origin/main"}
	wantSecond := []string{"git", "-C", repo, "worktree", "add", wantPath, wantBranch}
	if !slices.Equal(adds[0], wantFirst) {
		t.Errorf("first add = %v, want %v", adds[0], wantFirst)
	}
	if !slices.Equal(adds[1], wantSecond) {
		t.Errorf("second add = %v, want %v (no \"-b\": checking out, not creating)", adds[1], wantSecond)
	}

	if _, statErr := os.Stat(wantPath); !os.IsNotExist(statErr) {
		t.Errorf("worktree path %q exists on disk (stat err = %v), want absent", wantPath, statErr)
	}
}

func TestAnExistingWorktreeIsAdoptedWithoutTouchingGit(t *testing.T) {
	cfg, _ := newTestConfig(t)
	path, branch, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q/.git): %v", path, err)
	}
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if result.Created {
		t.Errorf("Created = true, want false")
	}
	if result.Path != path || result.Branch != branch {
		t.Errorf("Ensure returned (%q, %q), want (%q, %q)", result.Path, result.Branch, path, branch)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("Calls = %v, want empty — adopting an existing worktree makes no runner call at all", runner.Calls)
	}
}

func TestGitignoredCredentialsAreCopiedIntoAFreshWorktree(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	result, err := Ensure(cfg, "tevel-a1", &process.RecordingRunner{})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(result.Path, "infra", "ansible", ".vault_pass"))
	if err != nil {
		t.Fatalf("ReadFile of copied credential: %v", err)
	}
	if string(got) != "hunter2" {
		t.Errorf("copied content = %q, want %q", got, "hunter2")
	}
}

func TestAFailingSetupCommandIsReportedNotRaised(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}
	runner := &process.RecordingRunner{}
	runner.Register([]string{"mise", "trust"}, "untrusted config", 1)

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err != nil {
		t.Fatalf("Ensure: want nil error (a failed setup step must not strand the worktree), got %v", err)
	}
	if !result.Created {
		t.Errorf("Created = false, want true")
	}
	if len(result.SetupFailures) == 0 {
		t.Fatalf("SetupFailures is empty, want at least one entry")
	}
	if !strings.Contains(result.SetupFailures[0], "mise trust") {
		t.Errorf("SetupFailures[0] = %q, want it to contain %q", result.SetupFailures[0], "mise trust")
	}
}

func TestRemovalPrunesTheWorktreeListEvenWhenRemoveFails(t *testing.T) {
	cfg, repo := newTestConfig(t)
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", repo, "worktree", "remove"}, "not a working tree", 1)

	// The path was never created (RecordingRunner never touches disk), so
	// "gone afterwards" is true even though remove itself failed.
	if got := Remove(cfg, path, runner); !got {
		t.Errorf("Remove = false, want true (the path never existed)")
	}

	wantRemove := []string{"git", "-C", repo, "worktree", "remove", "--force", path}
	wantPrune := []string{"git", "-C", repo, "worktree", "prune"}
	if len(runner.Calls) != 2 {
		t.Fatalf("Calls = %v, want exactly 2 (remove, then prune)", runner.Calls)
	}
	if !slices.Equal(runner.Calls[0], wantRemove) {
		t.Errorf("remove call = %v, want %v", runner.Calls[0], wantRemove)
	}
	if !slices.Equal(runner.Calls[1], wantPrune) {
		t.Errorf("prune call = %v, want %v", runner.Calls[1], wantPrune)
	}
}

func TestRemovalReturnsTrueOnSuccessEvenWhenThePathStillExistsOnDisk(t *testing.T) {
	cfg, _ := newTestConfig(t)
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	runner := &process.RecordingRunner{} // unmatched call -> exit 0

	if got := Remove(cfg, path, runner); !got {
		t.Errorf("Remove = false, want true (result.OK() alone is enough)")
	}
}

func TestRemovalReturnsFalseWhenRemoveFailsAndThePathStillExists(t *testing.T) {
	cfg, repo := newTestConfig(t)
	path, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", repo, "worktree", "remove"}, "not a working tree", 1)

	if got := Remove(cfg, path, runner); got {
		t.Errorf("Remove = true, want false (removal failed and the path is still there)")
	}
}

// TestGoneFailsClosedWhenTheProbeCannotAnswer is the direct unit table for
// `gone`, the liveness probe teardown/Remove use once `git worktree remove`
// itself has failed. Before this fix the probe was
// `_, statErr := os.Stat(path); return statErr != nil` — ANY stat error, not
// only "not found", made that expression true, so a path the probe could not
// even ANSWER (a permission-denied parent, most concretely) was reported as
// GONE. That is the wrong direction to be wrong in: it is exactly the input
// on which the tree is still there and the next tick will silently ADOPT it.
//
// ENAMETOOLONG rather than a chmod-000 fixture, deliberately: this suite runs
// as uid 0 under CI, where root bypasses the permission bit entirely and a
// chmod-000 parent would make `os.Stat` succeed rather than fail — proving
// nothing about the fail-closed branch while still reporting green. A path
// whose final component exceeds the filesystem's NAME_MAX errors with
// ENAMETOOLONG regardless of the caller's uid, so this is the root-proof
// route to the same "the probe could not answer" input, the same
// distinction `gone` makes between "absent" and "cannot tell".
func TestGoneFailsClosedWhenTheProbeCannotAnswer(t *testing.T) {
	dir := t.TempDir()
	tooLong := filepath.Join(dir, strings.Repeat("a", 4096))

	if got := gone(tooLong); got {
		t.Errorf("gone(%q) = true, want false — a probe that cannot answer must not be read as removed", tooLong)
	}

	// The one case that DOES mean gone, so the fix is not just "always
	// return false": a path that plainly does not exist.
	absent := filepath.Join(dir, "never-created")
	if got := gone(absent); !got {
		t.Errorf("gone(%q) = false, want true — FileNotFoundError-equivalent is the one verdict that means gone", absent)
	}
}

// TestGoneDoesNotFollowADanglingSymlinkLeftAtThePathItself is the direct
// unit test for the Stat/Lstat distinction `gone` has to make: it asks only
// whether something answers AT path itself, not what a leaf symlink there
// might point at.
//
// The fixture nests the symlink's TARGET under a directory the link itself
// does not share, and asserts the two paths differ, so the two calls below
// are provably asking about different things rather than passing vacuously:
// `link` is the path `gone` is asked about; `notYetThere` is a path nothing
// has ever created, nested two levels under `dir` so it cannot collide with
// `link`, which sits directly under `dir`.
//
// os.Stat resolves `link`, finds nothing at `notYetThere`, and reports
// os.IsNotExist — so a pre-fix `gone` (os.Stat) reads this as GONE, even
// though a filesystem entry (the symlink itself) still sits at `link`: the
// wrong verdict, in the direction that lets the next tick silently ADOPT a
// tree that isn't actually gone, or — for `copyIn`'s own use of the same
// distinction — write through a link into a location the caller never
// named. os.Lstat sees the symlink itself and correctly reports NOT gone.
func TestGoneDoesNotFollowADanglingSymlinkLeftAtThePathItself(t *testing.T) {
	dir := t.TempDir()
	notYetThere := filepath.Join(dir, "nested", "never-created")
	link := filepath.Join(dir, "worktree")
	if link == notYetThere {
		t.Fatalf("fixture is vacuous: link (%q) and its target (%q) are the same path", link, notYetThere)
	}
	if err := os.Symlink(notYetThere, link); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", link, notYetThere, err)
	}

	if got := gone(link); got {
		t.Errorf("gone(%q) = true, want false — a dangling symlink still sitting at the path is not the same as nothing being there", link)
	}
}

// TestSetupCommandsRunInsideTheWorktree covers the Cwd and NoCheck INTENT of
// a setup command, via the shared process.RecordingRunner's CallOptions.
func TestSetupCommandsRunInsideTheWorktree(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}
	runner := &process.RecordingRunner{}

	result, err := Ensure(cfg, "tevel-a1", runner)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	opts := runner.OptionsMatching("mise", "trust")
	if len(opts) != 1 {
		t.Fatalf("len(OptionsMatching(\"mise\", \"trust\")) = %d, want exactly one match", len(opts))
	}
	if opts[0].Cwd != result.Path {
		t.Errorf("setup command Cwd = %q, want the worktree %q", opts[0].Cwd, result.Path)
	}
	if !opts[0].NoCheck {
		t.Errorf("setup command NoCheck = false, want true — a failed setup step is reported, not raised")
	}
}

// TestCredentialsAreCopiedInBeforeSetupCommandsRun pins Ensure's ORDER.
// `mise trust` is the real setup command and the real copy_paths entry is a
// credential; a setup step that ran before the copy would see a worktree
// missing exactly what it was configured to make usable. The order is only
// observable from inside a running command, hence the observe hook.
func TestCredentialsAreCopiedInBeforeSetupCommandsRun(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	cfg.Worktree.SetupCommands = [][]string{{"mise", "trust"}}

	wantPath, _, err := Paths(cfg, "tevel-a1")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	copied := filepath.Join(wantPath, "infra", "ansible", ".vault_pass")

	seen := "the setup command never ran"
	runner := &observingRunner{observe: func(argv []string, _ process.Options) {
		if !slices.Equal(argv, []string{"mise", "trust"}) {
			return
		}
		if _, statErr := os.Stat(copied); statErr != nil {
			seen = "absent"
			return
		}
		seen = "present"
	}}

	if _, err := Ensure(cfg, "tevel-a1", runner); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if seen != "present" {
		t.Errorf("credential at setup time = %s, want present — copy_paths must land before setup_commands run", seen)
	}
}

// TestEnsureRefusesABaseRefWhoseRemoteIsNotABareName: git accepts a URL or
// SCP-style address wherever it expects a remote, so the remote RemoteOf
// derives from a base ref must be a bare name, and git must never run.
func TestEnsureRefusesABaseRefWhoseRemoteIsNotABareName(t *testing.T) {
	for _, baseRef := range []string{
		"user@host:repo/main",
		"ssh://host/repo/main",
		"ext::sh -c evil/main",
		"-oProxyCommand=evil/main",
		"../main",
		"./main",
		".hidden/main",
	} {
		t.Run(baseRef, func(t *testing.T) {
			cfg, _ := newTestConfig(t)
			cfg.Worktree.BaseRef = baseRef
			runner := &process.RecordingRunner{}

			if _, err := Ensure(cfg, "tevel-a1", runner); !errors.Is(err, errs.ErrConfig) {
				t.Errorf("Ensure error = %v, want errs.ErrConfig", err)
			}
			if _, _, err := EnsureEpicBranch(cfg, "kwt", runner); !errors.Is(err, errs.ErrConfig) {
				t.Errorf("EnsureEpicBranch error = %v, want errs.ErrConfig", err)
			}
			if len(runner.Calls) != 0 {
				t.Errorf("git ran: %v, want no calls for a refused base ref", runner.Calls)
			}
		})
	}
}

// TestEnsureRefusesADashLedRenderedBranch: a branch_template that renders a
// name beginning with a dash would read as a git option.
func TestEnsureRefusesADashLedRenderedBranch(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.BranchTemplate = "-{bead}"
	runner := &process.RecordingRunner{}

	_, err := Ensure(cfg, "tevel-a1", runner)

	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("git ran: %v, want no calls for a refused branch", runner.Calls)
	}
}
