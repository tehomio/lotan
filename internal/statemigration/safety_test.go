package statemigration

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return st.Ino
}

// A directory that appears at the destination after the approved empty one was removed is never
// replaced by the commit, even though it is empty.
func TestStateMigrationCommitNeverReplacesAnIntruderAtTheDestination(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var intruder uint64
	faultHook = func(point string) error {
		if point == "destination-cleared" {
			if err := os.Mkdir(l.RepoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			intruder = inodeOf(t, l.RepoDir)
		}
		return nil
	}
	_, err := Apply(mustPlan(t, l, Migrate))
	if !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("Apply = %v; want the no-replace refusal", err)
	}
	if got := inodeOf(t, l.RepoDir); got != intruder {
		t.Fatalf("the destination was replaced: inode %d, want %d", got, intruder)
	}
	if names, _ := os.ReadDir(l.RepoDir); len(names) != 0 {
		t.Errorf("the intruder was filled: %v", names)
	}
	j, rerr := readJournal(l)
	if rerr != nil || j.Phase != phaseOriginalsHeld {
		t.Fatalf("journal %+v %v; want originals-held", j, rerr)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(l.RepoDir), j.stageName(), "config.toml")); err != nil {
		t.Errorf("the stage was not kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.GitCommonDir, recoveryContainerName, j.Transaction, recoveredName, "config.toml")); err != nil {
		t.Errorf("the original was not kept: %v", err)
	}
}

// With the stage gone, only the recorded stage itself at the destination counts as a commit that
// already happened.
func TestStateMigrationCommitBlocksOnAForeignDestinationWhenTheStageIsGone(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	crashAt(phaseOriginalsHeld)
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) {
		t.Fatalf("Apply = %v", err)
	}
	faultHook = nil
	j, err := readJournal(l)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(filepath.Dir(l.RepoDir), j.stageName())
	if err := os.Rename(stage, stage+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(l.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := basePreview(l, Migrate)
	p.journal = j
	tx, err := openTxn(p)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.close()
	var b *BlockedError
	if err := tx.commit(); !errors.As(err, &b) {
		t.Fatalf("commit = %v; want a blocked recovery", err)
	}
	if again, _ := readJournal(l); again.Phase != phaseOriginalsHeld {
		t.Fatalf("journal phase %q; want originals-held", again.Phase)
	}
}

// A different directory at the recorded backup path is not the original: rollback blocks before
// parking or restoring anything.
func TestStateMigrationRollbackBlocksOnAForeignBackup(t *testing.T) {
	l, _, recovery, _ := migrated(t)
	if err := os.Rename(recovery, recovery+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(recovery, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recovery, "foreign"), []byte("foreign\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The stopped-state proof may create an empty lease file; make it exist up front.
	if err := os.WriteFile(filepath.Join(l.DefaultStateDir, "loop.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, l.RepoDir, recovery, recovery+".aside", l.RepoRoot)
	_, err := Apply(mustPlan(t, l, Rollback))
	var b *BlockedError
	if !errors.As(err, &b) {
		t.Fatalf("Apply = %v; want a blocked recovery", err)
	}
	requireSameSnapshot(t, before, snapshot(t, l.RepoDir, recovery, recovery+".aside", l.RepoRoot))
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(l.RepoDir), ".*.parked-*")); len(matches) != 0 {
		t.Errorf("parked although blocked: %v", matches)
	}
}

// flockFree reports whether a separate descriptor can take the lock at path right now.
func flockFree(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

// Apply holds the stopped-state lease on every involved conductor lock for the whole operation.
func TestStateMigrationHoldsTheStoppedStateLeaseThroughout(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	src := putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	heldDuring := map[string]bool{}
	faultHook = func(point string) error {
		switch point {
		case phaseIntent:
			heldDuring[point] = !flockFree(t, filepath.Join(src, "loop.lock"))
		case phaseRollbackIntent:
			heldDuring[point] = !flockFree(t, filepath.Join(l.DefaultStateDir, "loop.lock"))
		}
		return nil
	}
	res := mustApply(t, l, Migrate)
	if !heldDuring[phaseIntent] {
		t.Error("the legacy conductor lock was not held during the migration")
	}
	if !flockFree(t, filepath.Join(res.Recovery, "loop.lock")) {
		t.Error("the lease was not released after the migration")
	}
	back := mustApply(t, l, Rollback)
	if !heldDuring[phaseRollbackIntent] {
		t.Error("the new conductor lock was not held during the rollback")
	}
	if !flockFree(t, filepath.Join(back.Parked, "state", "loop.lock")) {
		t.Error("the lease was not released after the rollback")
	}
}

// A filesystem that rejects the no-replace rename is found before anything is journaled or
// reserved.
func TestStateMigrationRejectingFilesystemLeavesNothingBehind(t *testing.T) {
	home := isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	before := snapshot(t, root, filepath.Join(l.GitCommonDir))
	faultHook = func(point string) error {
		if point == "probe" {
			return errNoReplaceUnsupported
		}
		return nil
	}
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errNoReplaceUnsupported) {
		t.Fatalf("Apply = %v", err)
	}
	requireSameSnapshot(t, before, snapshot(t, root, filepath.Join(l.GitCommonDir)))
	if _, err := os.Lstat(filepath.Join(l.MigrationDir, l.RepoKey+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a journal was written: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(l.RepoDir), ".*")); len(matches) != 0 {
		t.Errorf("reserved directories left: %v (home %s)", matches, home)
	}
	if _, err := os.Lstat(filepath.Join(l.GitCommonDir, recoveryContainerName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a recovery directory was reserved: %v", err)
	}
	if err := config.CheckLegacy(l); err == nil || !strings.Contains(err.Error(), ".scheduler") {
		t.Errorf("the legacy state is not untouched and pending: %v", err)
	}
}

// Once the legacy config has moved into recovery, the explicit state directory it names is still
// proved stopped on resume and on rollback.
func TestStateMigrationResumeStillProvesTheConfiguredStateDirStopped(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	explicit := canonical(t, t.TempDir())
	putLegacy(t, root, map[string]string{"config.toml": "state_dir = \"" + explicit + "\"\n", "journal.jsonl": "x\n"})
	l := layoutFor(t, root)
	crashAt(phaseOriginalsHeld)
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) {
		t.Fatalf("Apply = %v", err)
	}
	faultHook = nil
	holdFlock(t, filepath.Join(explicit, "loop.lock"))
	for _, mode := range []Mode{Migrate, Rollback} {
		_ = requirePlanRefused(t, l, mode, "holds the conductor lock") // The helper already asserts the refusal.
	}
}

// A same-user swap of the stage between its identity check and the commit rename is caught by
// the confirmation after the rename: blocked, never committed, and both trees kept.
func TestStateMigrationCommitConfirmsWhatTheRenameMoved(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var stage string
	var impostor uint64
	faultHook = func(point string) error {
		if point == "destination-cleared" {
			j, err := readJournal(l)
			if err != nil {
				t.Fatal(err)
			}
			stage = filepath.Join(filepath.Dir(l.RepoDir), j.stageName())
			if err := os.Rename(stage, stage+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(stage, 0o700); err != nil {
				t.Fatal(err)
			}
			impostor = inodeOf(t, stage)
		}
		return nil
	}
	_, err := Apply(mustPlan(t, l, Migrate))
	var b *BlockedError
	if !errors.As(err, &b) {
		t.Fatalf("Apply = %v; want a blocked recovery", err)
	}
	if !strings.Contains(err.Error(), "an object was moved and then found not to be the expected one; nothing else was changed and nothing was removed") ||
		strings.Contains(err.Error(), "nothing was moved") {
		t.Errorf("the refusal misstates what happened: %v", err)
	}
	if got := inodeOf(t, l.RepoDir); got != impostor {
		t.Errorf("destination inode %d, want the impostor %d kept where the rename put it", got, impostor)
	}
	if _, err := os.Stat(filepath.Join(stage+".real", "config.toml")); err != nil {
		t.Errorf("the real stage was not kept: %v", err)
	}
	if j, _ := readJournal(l); j.Phase != phaseOriginalsHeld {
		t.Fatalf("journal phase %q; want originals-held", j.Phase)
	}
}

// When the journal records a config but none of its copies can be read, the explicit state
// directory it may name cannot be proved stopped: refuse.
func TestStateMigrationResumeRefusesWhenTheMovedConfigIsUnreadable(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	crashAt(phaseOriginalsHeld)
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) {
		t.Fatalf("Apply = %v", err)
	}
	faultHook = nil
	j, err := readJournal(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(l.GitCommonDir, recoveryContainerName, j.Transaction, recoveredName, "config.toml"),
		filepath.Join(filepath.Dir(l.RepoDir), j.stageName(), "config.toml"),
	} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot(t, root, l.HomeDir)
	for _, mode := range []Mode{Migrate, Rollback} {
		_ = requirePlanRefused(t, l, mode, "cannot read the moved legacy configuration") // The helper already asserts the refusal.
	}
	requireSameSnapshot(t, before, snapshot(t, root, l.HomeDir))
}

// ~/.shachar/repos is shared: one repository's probe never removes another's.
func TestStateMigrationProbeLeavesOtherRepositoriesProbesAlone(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	files := defaultLegacy()
	putLegacy(t, root, files)
	l := layoutFor(t, root)
	other, _ := probeNames(strings.Repeat("0", 64))
	foreign := filepath.Join(filepath.Dir(l.RepoDir), other)
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	res := mustApply(t, l, Migrate)
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("another repository's probe was removed: %v", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	requireMigrated(t, l, files, res)
}
