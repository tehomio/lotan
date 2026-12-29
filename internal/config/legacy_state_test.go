package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fleets"
)

// putLegacyState makes dir/.scheduler hold files (name -> body), as an old
// binary would have left it.
func putLegacyState(t *testing.T, root string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, LocalConfigRelDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// writeJournal writes the migration journal for layout l with the given body.
func writeJournal(t *testing.T, l Layout, body string) string {
	t.Helper()
	if err := os.MkdirAll(l.MigrationDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(l.MigrationDir, l.RepoKey+".json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func journalBody(kind string, version int, phase string) string {
	return fmt.Sprintf(`{"kind":%q,"version":%d,"phase":%q}`, kind, version, phase)
}

func requireNotPending(t *testing.T, l Layout) {
	t.Helper()
	plan, err := InspectLegacy(l)
	if err != nil {
		t.Fatalf("InspectLegacy: %v", err)
	}
	if plan.Pending() {
		t.Fatalf("plan is pending: %+v", plan)
	}
	if err := CheckLegacy(l); err != nil {
		t.Fatalf("CheckLegacy: %v", err)
	}
}

func requirePending(t *testing.T, l Layout) LegacyPlan {
	t.Helper()
	plan, err := InspectLegacy(l)
	if err != nil {
		t.Fatalf("InspectLegacy: %v", err)
	}
	if !plan.Pending() {
		t.Fatalf("plan is not pending: %+v", plan)
	}
	err = CheckLegacy(l)
	requireConfigError(t, err)
	if !strings.Contains(err.Error(), "lotan init --migrate-state") && l.GitCommonDir != "" {
		t.Fatalf("refusal does not direct the operator to init --migrate-state: %v", err)
	}
	return plan
}

// ── detection ──────────────────────────────────────────────────────────

func TestHomeLegacyNothingPendingWithoutLegacyState(t *testing.T) {
	repo := newCommittedRepo(t)
	l := mustLayout(t, repo)
	requireNotPending(t, l)
	plan, _ := InspectLegacy(l)
	if plan.Lock != filepath.Join(l.MigrationDir, l.RepoKey+".lock") || plan.Journal != "" {
		t.Fatalf("plan = %+v", plan)
	}
	if len(plan.Worktrees) != 1 || plan.Worktrees[0] != l.RepoRoot {
		t.Fatalf("Worktrees = %v, want just the root", plan.Worktrees)
	}
	// An empty legacy directory alone is not pending.
	if err := os.Mkdir(filepath.Join(repo, LocalConfigRelDir), 0o755); err != nil {
		t.Fatal(err)
	}
	requireNotPending(t, l)
}

func TestHomeLegacyAnyLegacyStateInAnyLinkedWorktreeBlocksEveryNormalPath(t *testing.T) {
	primary := newCommittedRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
	other := filepath.Join(t.TempDir(), "other")
	git(t, primary, "worktree", "add", "-q", other, "-b", "side2")

	for name, files := range map[string]map[string]string{
		"config only":            {"config.toml": "[zellij]\nmax_panes = 3\n"},
		"state only":             {"runs/r1/journal.jsonl": "{}\n"},
		"loop lock only":         {"loop.lock": ""},
		"config and state split": {"config.toml": "x = 1\n", "archive/a": "a"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := putLegacyState(t, linked, files)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })

			// Seen from the primary, the linked and an unrelated third worktree alike.
			for _, root := range []string{primary, linked, other} {
				l := mustLayout(t, root)
				plan := requirePending(t, l)
				if len(plan.StateDirs) != 1 || plan.StateDirs[0] != filepath.Join(canonicalPath(t, linked), LocalConfigRelDir) {
					t.Errorf("from %s: StateDirs = %v", root, plan.StateDirs)
				}
				if _, err := Load(root, ""); err == nil {
					t.Errorf("Load from %s ran beside legacy state", root)
				}
				if _, err := ResolvedLayerPaths(root, ""); err == nil {
					t.Errorf("ResolvedLayerPaths from %s ran beside legacy state", root)
				}
			}
			if _, hasConfig := files["config.toml"]; hasConfig {
				if plan, _ := InspectLegacy(mustLayout(t, primary)); len(plan.SourceRoots) != 1 {
					t.Errorf("SourceRoots = %v, want the one worktree holding a legacy config", plan.SourceRoots)
				}
			}
		})
	}
}

func TestHomeLegacyConflictingRootsAreReportedNotResolved(t *testing.T) {
	primary := newCommittedRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
	// Identical bytes in two worktrees: still two roots, neither chosen nor merged.
	putLegacyState(t, primary, map[string]string{"config.toml": "x = 1\n"})
	putLegacyState(t, linked, map[string]string{"config.toml": "x = 1\n"})
	plan := requirePending(t, mustLayout(t, primary))
	if len(plan.SourceRoots) != 2 || len(plan.StateDirs) != 2 {
		t.Fatalf("plan = %+v, want both roots reported", plan)
	}
}

func TestHomeLegacyASymlinkedLegacyDirectoryIsStillLegacy(t *testing.T) {
	repo := newCommittedRepo(t)
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(repo, LocalConfigRelDir)); err != nil {
		t.Fatal(err)
	}
	plan := requirePending(t, mustLayout(t, repo))
	if len(plan.StateDirs) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestHomeLegacyNonGitDirectoryIsRefusedWithoutOfferingAMigration(t *testing.T) {
	dir := newRepo(t)
	putLegacyState(t, dir, map[string]string{"config.toml": "x = 1\n"})
	l := mustLayout(t, dir)
	err := CheckLegacy(l)
	requireConfigError(t, err)
	if strings.Contains(err.Error(), "init --migrate-state") {
		t.Errorf("a non-Git directory was offered a migration it cannot have: %v", err)
	}
	if _, err := Load(dir, ""); err == nil {
		t.Error("Load ran beside the legacy state of a non-Git directory")
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestHomeLegacyLoadRefusesBeforeUsingAnyLayerOrCreatingAnything(t *testing.T) {
	repo := newCommittedRepo(t)
	home := os.Getenv("HOME")
	putLegacyState(t, repo, map[string]string{"config.toml": homeSentinel})
	_, err := Load(repo, "")
	requireConfigError(t, err)
	if strings.Contains(err.Error(), "home-sentinel-value") {
		t.Errorf("refusal echoes legacy content: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".lotan")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused Load created ~/.lotan (err = %v)", err)
	}
	// An explicit layer does not get past the guard either.
	explicit := filepath.Join(t.TempDir(), "e.toml")
	writeFileMode(t, explicit, "[zellij]\nmax_panes = 2\n", 0o600)
	if _, err := Load(repo, explicit); err == nil {
		t.Error("an explicit layer bypassed the legacy guard")
	}
}

func TestHomeLegacyJournalKindVersionAndPhase(t *testing.T) {
	repo := newCommittedRepo(t)
	l := mustLayout(t, repo)
	for name, tc := range map[string]struct {
		body    string
		pending bool
		bad     bool
	}{
		"unfinished phase":     {journalBody(MigrationJournalKind, MigrationJournalVersion, "copying"), true, false},
		"another phase":        {journalBody(MigrationJournalKind, MigrationJournalVersion, "verified"), true, false},
		"committed":            {journalBody(MigrationJournalKind, MigrationJournalVersion, MigrationPhaseCommitted), false, false},
		"aborted":              {journalBody(MigrationJournalKind, MigrationJournalVersion, MigrationPhaseAborted), false, false},
		"rolled back":          {journalBody(MigrationJournalKind, MigrationJournalVersion, MigrationPhaseRolledBack), false, false},
		"unknown kind":         {journalBody("something.else", MigrationJournalVersion, MigrationPhaseCommitted), false, true},
		"unknown version":      {journalBody(MigrationJournalKind, MigrationJournalVersion+1, MigrationPhaseCommitted), false, true},
		"corrupt":              {"{not json", false, true},
		"empty":                {"", false, true},
		"missing phase":        {`{"kind":"` + MigrationJournalKind + `","version":1}`, false, true},
		"terminal-looking bad": {journalBody("x", 9, MigrationPhaseCommitted), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeJournal(t, l, tc.body)
			t.Cleanup(func() { _ = os.Remove(path) })
			plan, err := InspectLegacy(l)
			switch {
			case tc.bad:
				requireConfigError(t, err)
				// Fail closed: a normal path may not run beside a journal it cannot read.
				requireConfigError(t, CheckLegacy(l))
				if _, lerr := Load(repo, ""); lerr == nil {
					t.Error("Load ran beside an unreadable journal")
				}
			case tc.pending:
				if err != nil || !plan.Pending() || plan.Journal != path {
					t.Fatalf("plan = %+v, %v, want pending with the journal %s", plan, err, path)
				}
				requireConfigError(t, CheckLegacy(l))
				if _, lerr := Load(repo, ""); lerr == nil {
					t.Error("Load ran beside an unfinished transaction")
				}
			default:
				if err != nil || plan.Pending() {
					t.Fatalf("plan = %+v, %v, want not pending", plan, err)
				}
				if _, lerr := Load(repo, ""); lerr != nil {
					t.Errorf("Load refused beside a terminal journal: %v", lerr)
				}
			}
		})
	}
}

func TestHomeLegacyJournalMustBeATrustedPrivateFile(t *testing.T) {
	repo := newCommittedRepo(t)
	l := mustLayout(t, repo)
	path := writeJournal(t, l, journalBody(MigrationJournalKind, MigrationJournalVersion, MigrationPhaseCommitted))
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectLegacy(l); err == nil {
		t.Fatal("a world-readable journal was trusted")
	}
}

// ── liveness ───────────────────────────────────────────────────────────

// stateDirWithLock returns a legacy state dir under a fresh root holding an
// unheld loop.lock.
func stateDirWithLock(t *testing.T) (root, dir, lock string) {
	t.Helper()
	root = newCommittedRepo(t)
	dir = putLegacyState(t, root, map[string]string{"loop.lock": ""})
	return root, dir, filepath.Join(dir, election.LockFilename)
}

func planFor(t *testing.T, root string) LegacyPlan {
	t.Helper()
	plan, err := InspectLegacy(mustLayout(t, root))
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// holdLock takes the conductor flock on path from an independent open file
// description, as a running loop would.
func holdLock(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
}

func registerLoop(t *testing.T, stateDir, domain string, pid int) {
	t.Helper()
	reg := fleets.Registration{
		Domain: domain, TabBase: "Tab", Source: fleets.SourceLoop,
		RegisteredAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", LoopPID: &pid,
	}
	if _, err := fleets.Register(stateDir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

// deadPID is the pid of a child that has exited and been reaped: ESRCH.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestHomeLegacyAcquireRefusesAHeldConductorLock(t *testing.T) {
	root, _, lock := stateDirWithLock(t)
	holdLock(t, lock)
	plan := planFor(t, root)
	if release, err := AcquireStoppedState(plan, nil); err == nil {
		_ = release()
		t.Fatal("AcquireStoppedState took a held conductor lock")
	} else {
		requireConfigError(t, err)
	}
	if err := PreviewStoppedState(plan, nil); err == nil {
		t.Fatal("PreviewStoppedState passed a held conductor lock")
	}
}

func TestHomeLegacyAcquireRefusesALiveFollowerPID(t *testing.T) {
	root, dir, _ := stateDirWithLock(t)
	registerLoop(t, dir, "rust", os.Getpid())
	plan := planFor(t, root)
	if release, err := AcquireStoppedState(plan, nil); err == nil {
		_ = release()
		t.Fatal("a live follower's registration did not block the acquire")
	}
	if err := PreviewStoppedState(plan, nil); err == nil {
		t.Fatal("a live follower's registration did not block the preview")
	}
}

func TestHomeLegacyAcquireTreatsOnlyESRCHAsStale(t *testing.T) {
	root, dir, _ := stateDirWithLock(t)
	pid := deadPID(t)
	registerLoop(t, dir, "rust", pid)
	plan := planFor(t, root)

	// A stale PID and an unheld stale lock do not alone prevent an attended
	// migration.
	release, err := AcquireStoppedState(plan, nil)
	if err != nil {
		t.Fatalf("a stale pid and lock blocked the transition: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}

	// Anything but ESRCH is not "stale": permission denied and an unanswerable
	// probe are refusals. A seam stands in for the signal, so this holds when
	// the suite runs as root (where kill(pid, 0) never says EPERM).
	previous := processSignal
	t.Cleanup(func() { processSignal = previous })
	for name, answer := range map[string]error{
		"permission denied": syscall.EPERM,
		"uncertain":         errors.New("could not tell"),
		"alive":             nil,
	} {
		processSignal = func(int) error { return answer }
		if release, err := AcquireStoppedState(plan, nil); err == nil {
			_ = release()
			t.Errorf("%s: treated as stale", name)
		}
	}
	processSignal = func(int) error { return syscall.ESRCH }
	release, err = AcquireStoppedState(plan, nil)
	if err != nil {
		t.Fatalf("ESRCH was not treated as stale: %v", err)
	}
	_ = release()
}

func TestHomeLegacyAcquireRefusesMalformedRegistriesAndLocks(t *testing.T) {
	t.Run("malformed registration", func(t *testing.T) {
		root, dir, _ := stateDirWithLock(t)
		if err := os.MkdirAll(fleets.RegistryDir(dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fleets.RegistryDir(dir), "rust.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			t.Fatal("a malformed registry did not block the acquire")
		}
	})
	t.Run("lock is not a regular file", func(t *testing.T) {
		root := newCommittedRepo(t)
		dir := putLegacyState(t, root, nil)
		if err := os.Mkdir(filepath.Join(dir, election.LockFilename), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			t.Fatal("a directory in place of the lock did not block the acquire")
		}
	})
	t.Run("lock is a symlink", func(t *testing.T) {
		root := newCommittedRepo(t)
		dir := putLegacyState(t, root, map[string]string{"x": "x"})
		if err := os.Symlink(filepath.Join(t.TempDir(), "target"), filepath.Join(dir, election.LockFilename)); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			t.Fatal("a symlinked lock did not block the acquire")
		}
	})
	t.Run("unreadable lock", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses permission bits; the malformed-lock cases above are the root-proof companions")
		}
		root, _, lock := stateDirWithLock(t)
		if err := os.Chmod(lock, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			t.Fatal("permission denied on the lock did not block the acquire")
		}
	})
}

func TestHomeLegacyAcquireRefusesASymlinkedStateDirectory(t *testing.T) {
	root := newCommittedRepo(t)
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, LocalConfigRelDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
		t.Fatal("a symlinked legacy state directory was probed through")
	}
	// Nothing was created through the link.
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("the probe wrote through the symlink: %v", entries)
	}
}

func TestHomeLegacyAcquireHoldsLeasesAndCreatesOnlyWhenApproved(t *testing.T) {
	root := newCommittedRepo(t)
	dir := putLegacyState(t, root, map[string]string{"runs/r/journal.jsonl": "{}\n"})
	override := t.TempDir() // a deliberate state override
	if err := os.Chmod(override, 0o700); err != nil {
		t.Fatal(err)
	}
	plan := planFor(t, root)
	lock := filepath.Join(dir, election.LockFilename)
	overrideLock := filepath.Join(override, election.LockFilename)

	// A preview probes only locks that exist: nothing is created.
	if err := PreviewStoppedState(plan, []string{override}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{lock, overrideLock} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a preview created %s (err = %v)", path, err)
		}
	}
	// A missing destination directory is skipped, never created.
	if _, err := os.Lstat(plan.Layout.DefaultStateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the destination state dir exists after a preview (err = %v)", err)
	}

	release, err := AcquireStoppedState(plan, []string{override})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{lock, overrideLock} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v, want a private lock created in the existing state dir", path, info, err)
		}
		if data, _ := os.ReadFile(path); len(data) != 0 {
			t.Errorf("%s: a pid was written (%q)", path, data)
		}
	}
	if _, err := os.Lstat(plan.Layout.DefaultStateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the destination state dir was created (err = %v)", err)
	}

	// The leases are held: another probe is refused until release.
	for _, path := range []string{lock, overrideLock} {
		fd, err := unix.Open(path, unix.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Errorf("%s: flock after Acquire = %v, want EWOULDBLOCK (lease not held)", path, err)
		}
		_ = unix.Close(fd)
	}
	if _, err := AcquireStoppedState(plan, []string{override}); err == nil {
		t.Error("a second acquire succeeded while the first held the leases")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release2, err := AcquireStoppedState(plan, []string{override})
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	_ = release2()
}

func TestHomeLegacyAcquireDoesNotCreateALockInAnUnsafeStateDirectory(t *testing.T) {
	root := newCommittedRepo(t)
	dir := putLegacyState(t, root, map[string]string{"x": "x"})
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if release, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
		_ = release()
		t.Fatal("a lock was created in a world-writable state directory")
	}
	if _, err := os.Lstat(filepath.Join(dir, election.LockFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lock exists (err = %v)", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#A local telemetry source needs a confirmed untracked layer
func TestHomeLegacyValidateConfigSourceNeedsPositiveEvidenceAndPlainFiles(t *testing.T) {
	t.Run("untracked regular file", func(t *testing.T) {
		root := newGitRepo(t)
		write(t, root, ".gitignore", "/.scheduler/\n")
		writeLegacy(t, root, trackedPanesBody)
		requireValidated(t, root)
	})
	t.Run("hardlinked", func(t *testing.T) {
		root := newGitRepo(t)
		writeLegacy(t, root, trackedPanesBody)
		if err := os.Link(filepath.Join(root, LocalConfigRelPath), filepath.Join(t.TempDir(), "other")); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
		if err := requireRefused(t, root); !strings.Contains(err.Error(), "hard links") {
			t.Errorf("not the hardlink refusal: %v", err)
		}
	})
	t.Run("symlinked config", func(t *testing.T) {
		root := newGitRepo(t)
		writeLegacy(t, root, "x = 1\n")
		real := filepath.Join(t.TempDir(), "c.toml")
		writeFileMode(t, real, trackedPanesBody, 0o600)
		path := filepath.Join(root, LocalConfigRelPath)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, path); err != nil {
			t.Fatal(err)
		}
		_ = requireRefused(t, root) // The helper already asserts the refusal.
	})
	t.Run("not a regular file", func(t *testing.T) {
		root := newGitRepo(t)
		if err := os.MkdirAll(filepath.Join(root, LocalConfigRelPath), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = requireRefused(t, root) // The helper already asserts the refusal.
	})
	t.Run("non-Git directory cannot prove untracked", func(t *testing.T) {
		captureLocalLayerWarnings(t)
		root := newRepo(t)
		writeLegacy(t, root, trackedPanesBody)
		_ = requireRefused(t, root) // The helper already asserts the refusal.
	})
	t.Run("missing config", func(t *testing.T) {
		root := newGitRepo(t)
		if err := ValidateLegacyConfigSource(root); !errors.Is(err, errs.ErrConfig) {
			t.Errorf("err = %v, want a config error", err)
		}
	})
}

// ── review-gate round 1 ────────────────────────────────────────────────

// The tracked-file probe must answer from the selected worktree's own index. An inherited
// GIT_INDEX_FILE naming an empty index would otherwise make a tracked legacy config look untracked.
func TestHomeLegacyValidateConfigSourceIgnoresInheritedGitRedirection(t *testing.T) {
	root := newGitRepo(t)
	writeLegacy(t, root, trackedPanesBody)
	gitInTrackedRepo(t, root, "add", "-f", LocalConfigRelPath)
	_ = requireRefused(t, root) // The helper asserts the tracked, no-override refusal.

	other := newGitRepo(t) // a different, empty repository
	for name, env := range map[string]map[string]string{
		"index file":            {"GIT_INDEX_FILE": filepath.Join(t.TempDir(), "empty-index")},
		"git dir and work tree": {"GIT_DIR": filepath.Join(other, ".git"), "GIT_WORK_TREE": other},
		"injected config":       {"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.worktree", "GIT_CONFIG_VALUE_0": other},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			err := requireRefused(t, root)
			if !strings.Contains(err.Error(), "git rm -r --cached") {
				t.Errorf("not the tracked-layer refusal (the override changed what the probe saw): %v", err)
			}
		})
	}
}

// Legacy state at the canonical selected root counts even when that root is a subdirectory of a
// checkout, which no registered checkout top names.
func TestHomeLegacyScansTheSelectedSubdirectoryRoot(t *testing.T) {
	top := newCommittedRepo(t)
	sub := filepath.Join(top, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	l := mustLayout(t, sub)
	requireNotPending(t, l)

	dir := putLegacyState(t, sub, map[string]string{"config.toml": "x = 1\n"})
	plan := requirePending(t, l)
	if len(plan.StateDirs) != 1 || plan.StateDirs[0] != filepath.Join(canonicalPath(t, dir)) {
		t.Fatalf("StateDirs = %v, want the subdirectory's %s", plan.StateDirs, dir)
	}
	if len(plan.SourceRoots) != 1 || plan.SourceRoots[0] != l.RepoRoot {
		t.Fatalf("SourceRoots = %v, want the selected root %s", plan.SourceRoots, l.RepoRoot)
	}
	if _, err := Load(sub, ""); err == nil {
		t.Error("Load activated the home layout beside legacy state at the selected subdirectory")
	}
	// Selected at the top, the subdirectory's state is not that root's legacy state.
	if plan := planFor(t, top); len(plan.StateDirs) != 0 {
		t.Errorf("top-level plan = %+v, want the subdirectory state to be only the subdirectory's", plan)
	}

	// Deduplicated: a root that is also a checkout top is scanned once.
	topDir := putLegacyState(t, top, map[string]string{"loop.lock": ""})
	plan = planFor(t, top)
	if len(plan.StateDirs) != 1 || plan.StateDirs[0] != canonicalPath(t, topDir) {
		t.Fatalf("StateDirs at the top = %v, want one entry", plan.StateDirs)
	}
}

// A lock held in a directory the probe cannot vouch for proves nothing about it.
func TestHomeLegacyAcquireRefusesAStatePathItCannotVouchFor(t *testing.T) {
	t.Run("symlinked ancestor component", func(t *testing.T) {
		root := newCommittedRepo(t)
		realParent := filepath.Join(t.TempDir(), "real")
		if err := os.MkdirAll(filepath.Join(realParent, "state"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(realParent, link); err != nil {
			t.Fatal(err)
		}
		plan := planFor(t, root)
		if release, err := AcquireStoppedState(plan, []string{filepath.Join(link, "state")}); err == nil {
			_ = release()
			t.Fatal("a state path through a symlinked component was probed")
		}
		if entries, _ := os.ReadDir(filepath.Join(realParent, "state")); len(entries) != 0 {
			t.Fatalf("the probe wrote through the symlink: %v", entries)
		}
	})
	t.Run("group or other writable directory with an existing lock", func(t *testing.T) {
		root, dir, _ := stateDirWithLock(t)
		for _, mode := range []os.FileMode{0o775, 0o757, 0o777} {
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if release, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
				_ = release()
				t.Fatalf("mode %04o: an existing lock in a writable directory was accepted", mode)
			}
			if err := PreviewStoppedState(planFor(t, root), nil); err == nil {
				t.Fatalf("mode %04o: the preview accepted it", mode)
			}
		}
	})
	t.Run("foreign-owned directory (owner seam, root-proof)", func(t *testing.T) {
		root, _, _ := stateDirWithLock(t)
		previous := stateOwnerUID
		t.Cleanup(func() { stateOwnerUID = previous })
		stateOwnerUID = func() int { return os.Geteuid() + 1 }
		if release, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			_ = release()
			t.Fatal("a foreign-owned state directory was accepted")
		}
	})
	t.Run("hardlinked lock", func(t *testing.T) {
		root, _, lock := stateDirWithLock(t)
		if err := os.Link(lock, filepath.Join(t.TempDir(), "other")); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
		if release, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			_ = release()
			t.Fatal("a hardlinked lock was accepted")
		}
	})
	t.Run("registry anchored to the verified directory", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "state")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		if err := requireSameDirectory(fd, dir); err != nil {
			t.Fatalf("same directory refused: %v", err)
		}
		// The path now names a different directory than the one that was verified and locked.
		if err := os.Rename(dir, filepath.Join(parent, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := requireSameDirectory(fd, dir); err == nil {
			t.Fatal("a replaced directory was treated as the verified one")
		}
		if err := refuseLiveRegistrations(fd, dir); err == nil {
			t.Fatal("the registry was read from a path that no longer names the verified directory")
		}
	})
	t.Run("registry that is a symlink", func(t *testing.T) {
		root := newCommittedRepo(t)
		dir := putLegacyState(t, root, map[string]string{"x": "x"})
		if err := os.Symlink(t.TempDir(), filepath.Join(dir, fleets.RegistryDirname)); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireStoppedState(planFor(t, root), nil); err == nil {
			t.Fatal("a symlinked fleet registry was read")
		}
	})
}

// The holder record in an uncontended lock is validated, never rewritten: only ESRCH is stale.
func TestHomeLegacyAcquireValidatesTheLockHolderRecord(t *testing.T) {
	setup := func(t *testing.T, record string) (LegacyPlan, string) {
		t.Helper()
		root, _, lock := stateDirWithLock(t)
		if err := os.WriteFile(lock, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		return planFor(t, root), lock
	}
	previous := processSignal
	t.Cleanup(func() { processSignal = previous })
	gone := deadPID(t)

	for name, tc := range map[string]struct {
		record string
		signal error
		ok     bool
	}{
		"empty":                        {"", syscall.ESRCH, true},
		"stale pid":                    {itoa(gone), syscall.ESRCH, true},
		"stale pid with final newline": {itoa(gone) + "\n", syscall.ESRCH, true},
		"live pid":                     {itoa(os.Getpid()), nil, false},
		"permission denied":            {itoa(gone), syscall.EPERM, false},
		"unanswerable":                 {itoa(gone), errors.New("could not tell"), false},
		"not a number":                 {"abc", syscall.ESRCH, false},
		"pid and junk":                 {itoa(gone) + " junk", syscall.ESRCH, false},
		"leading zero":                 {"0" + itoa(gone), syscall.ESRCH, false},
		"negative":                     {"-5", syscall.ESRCH, false},
		"zero":                         {"0", syscall.ESRCH, false},
		"two lines":                    {itoa(gone) + "\n" + itoa(gone), syscall.ESRCH, false},
		"oversized":                    {strings.Repeat("1", 4096), syscall.ESRCH, false},
		"binary":                       {"\x00\x01\x02", syscall.ESRCH, false},
		"newline only":                 {"\n", syscall.ESRCH, false},
		"two newlines":                 {"\n\n", syscall.ESRCH, false},
		"pid then two newlines":        {itoa(gone) + "\n\n", syscall.ESRCH, false},
		"space only":                   {" ", syscall.ESRCH, false},
	} {
		t.Run(name, func(t *testing.T) {
			plan, lock := setup(t, tc.record)
			processSignal = func(int) error { return tc.signal }
			release, err := AcquireStoppedState(plan, nil)
			if tc.ok {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				_ = release()
			} else {
				if err == nil {
					_ = release()
					t.Fatal("accepted")
				}
				requireConfigError(t, err)
				// A refusal releases the descriptor: the lock can be taken again.
				fd, oerr := unix.Open(lock, unix.O_RDWR, 0)
				if oerr != nil {
					t.Fatal(oerr)
				}
				if ferr := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); ferr != nil {
					t.Errorf("the refused probe still holds the lock: %v", ferr)
				}
				_ = unix.Close(fd)
				if perr := PreviewStoppedState(plan, nil); perr == nil {
					t.Error("the preview accepted what the acquire refused")
				}
			}
			if data, _ := os.ReadFile(lock); string(data) != tc.record {
				t.Errorf("the holder record was rewritten: %q, want %q", data, tc.record)
			}
		})
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// regBody is a registration fleets accepts, with extra JSON members appended (or overriding, since
// the last duplicate key wins) — "" for none.
func regBody(domain, extra string) string {
	body := `{"domain":"` + domain + `","tab_base":"Tab","home_pane_id":null,"source":"loop",` +
		`"registered_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"`
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

func writeRegistration(t *testing.T, stateDir, domain, body string) {
	t.Helper()
	dir := fleets.RegistryDir(stateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, domain+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The registry is read through descriptors anchored to the verified state directory, never by
// pathname. Here the path is swapped for a different directory holding a live loop's registration
// after the directory was verified: a pathname scan would see the live loop; the anchored scan
// reads the directory that was actually verified and locked.
func TestHomeLegacyRegistryScanIsAnchoredToTheVerifiedDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRegistration(t, dir, "rust", regBody("rust", `"loop_pid":4242`))
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()

	// Swap the path for an imposter with a different registration.
	if err := os.Rename(dir, filepath.Join(parent, "verified")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRegistration(t, dir, "infra", regBody("infra", `"loop_pid":777`))

	pids, err := registryLoopPIDs(fd, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 1 || pids["rust"] != 4242 {
		t.Fatalf("pids = %v, want the verified directory's {rust: 4242}, not the imposter's", pids)
	}
	// And the swap is still caught at the end, so a held lock is never reported for another directory.
	if err := refuseLiveRegistrations(fd, dir); err == nil {
		t.Fatal("a path that no longer names the verified directory was accepted")
	}
}

func TestHomeLegacyRegistryScanFailsClosed(t *testing.T) {
	scan := func(t *testing.T, arrange func(dir string)) error {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		arrange(dir)
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		_, err = registryLoopPIDs(fd, dir)
		return err
	}
	for name, arrange := range map[string]func(dir string){
		"not JSON":           func(d string) { writeRegistration(t, d, "a", "{broken") },
		"not an object":      func(d string) { writeRegistration(t, d, "a", "[1]") },
		"domain mismatch":    func(d string) { writeRegistration(t, d, "a", regBody("b", "")) },
		"loop_pid a string":  func(d string) { writeRegistration(t, d, "a", regBody("a", `"loop_pid":"5"`)) },
		"loop_pid zero":      func(d string) { writeRegistration(t, d, "a", regBody("a", `"loop_pid":0`)) },
		"loop_pid negative":  func(d string) { writeRegistration(t, d, "a", regBody("a", `"loop_pid":-3`)) },
		"loop_pid float":     func(d string) { writeRegistration(t, d, "a", regBody("a", `"loop_pid":5.5`)) },
		"loop_pid too large": func(d string) { writeRegistration(t, d, "a", regBody("a", `"loop_pid":99999999999`)) },
		"registration is a symlink": func(d string) {
			writeRegistration(t, d, "x", regBody("a", ""))
			if err := os.Symlink(filepath.Join(fleets.RegistryDir(d), "x.json"), filepath.Join(fleets.RegistryDir(d), "a.json")); err != nil {
				t.Fatal(err)
			}
		},
		"registration is a directory": func(d string) {
			if err := os.MkdirAll(filepath.Join(fleets.RegistryDir(d), "a.json"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"registry is a symlink": func(d string) {
			if err := os.Symlink(t.TempDir(), fleets.RegistryDir(d)); err != nil {
				t.Fatal(err)
			}
		},
		"registry is a file": func(d string) {
			if err := os.WriteFile(fleets.RegistryDir(d), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := scan(t, arrange); err == nil {
				t.Fatal("accepted")
			} else {
				requireConfigError(t, err)
			}
		})
	}
	t.Run("valid registrations and siblings", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeRegistration(t, dir, "rust", regBody("rust", `"loop_pid":123`))
		writeRegistration(t, dir, "infra", regBody("infra", `"loop_pid":null`))
		writeRegistration(t, dir, "docs", regBody("docs", ""))
		if err := os.MkdirAll(filepath.Join(fleets.RegistryDir(dir), "rust"), 0o755); err != nil { // a report dir
			t.Fatal(err)
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		pids, err := registryLoopPIDs(fd, dir)
		if err != nil || len(pids) != 1 || pids["rust"] != 123 {
			t.Fatalf("pids = %v, %v, want {rust: 123}", pids, err)
		}
	})
}

// Every shape fleets refuses is refused here: a registration missing required fields (the bare
// {"domain": ...} included) is malformed, not "no loop PID".
func TestHomeLegacyRegistrationRulesAgreeWithFleets(t *testing.T) {
	const ts = `"2026-01-01T00:00:00Z"`
	full := func(overrides map[string]string, drop ...string) string {
		members := map[string]string{
			"domain": `"rust"`, "tab_base": `"Tab"`, "home_pane_id": "null", "source": `"loop"`,
			"registered_at": ts, "updated_at": ts,
		}
		for k, v := range overrides {
			members[k] = v
		}
		for _, k := range drop {
			delete(members, k)
		}
		var parts []string
		for k, v := range members {
			parts = append(parts, `"`+k+`":`+v)
		}
		sort.Strings(parts)
		return "{" + strings.Join(parts, ",") + "}"
	}
	type tc struct {
		name, body string
		valid      bool
	}
	cases := []tc{
		{"complete", full(nil), true},
		{"complete with pid", full(map[string]string{"loop_pid": "42"}), true},
		{"complete with max_priority and session", full(map[string]string{"max_priority": "3", "home_pane_session": `"s"`, "home_pane_id": `"7"`}), true},
		{"every source", full(map[string]string{"source": `"attach"`}), true},
		{"only a domain", `{"domain":"rust"}`, false},
		{"domain and pid only", `{"domain":"rust","loop_pid":42}`, false},
		{"missing tab_base", full(nil, "tab_base"), false},
		{"empty tab_base", full(map[string]string{"tab_base": `""`}), false},
		{"tab_base not a string", full(map[string]string{"tab_base": "5"}), false},
		{"missing source", full(nil, "source"), false},
		{"unknown source", full(map[string]string{"source": `"cron"`}), false},
		{"source not a string", full(map[string]string{"source": "1"}), false},
		{"missing registered_at", full(nil, "registered_at"), false},
		{"empty registered_at", full(map[string]string{"registered_at": `""`}), false},
		{"registered_at not a string", full(map[string]string{"registered_at": "1"}), false},
		{"missing updated_at", full(nil, "updated_at"), false},
		{"updated_at not a string", full(map[string]string{"updated_at": "null"}), false},
		{"home_pane_id a number", full(map[string]string{"home_pane_id": "7"}), false},
		{"max_priority out of range", full(map[string]string{"max_priority": "5"}), false},
		{"max_priority negative", full(map[string]string{"max_priority": "-1"}), false},
		{"max_priority a string", full(map[string]string{"max_priority": `"1"`}), false},
		{"max_priority a float", full(map[string]string{"max_priority": "1.5"}), false},
		{"home_pane_session empty", full(map[string]string{"home_pane_session": `""`}), false},
		{"home_pane_session a number", full(map[string]string{"home_pane_session": "3"}), false},
		{"loop_pid zero", full(map[string]string{"loop_pid": "0"}), false},
		{"loop_pid a string", full(map[string]string{"loop_pid": `"5"`}), false},
		{"domain not a string", full(map[string]string{"domain": "5"}), false},
		{"domain missing", full(nil, "domain"), false},
		{"domain with a slash", full(map[string]string{"domain": `"a/b"`}), false},
		{"domain disagrees with the file name", full(map[string]string{"domain": `"infra"`}), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeRegistration(t, dir, "rust", c.body)

			// fleets' own verdict on the same bytes is the reference.
			_, problems := fleets.Scan(dir)
			fleetsValid := len(problems) == 0
			if fleetsValid != c.valid {
				t.Fatalf("fixture error: fleets.Scan valid = %v (problems %v), table says %v", fleetsValid, problems, c.valid)
			}

			fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fd) }()
			_, scanErr := registryLoopPIDs(fd, dir)
			if (scanErr == nil) != fleetsValid {
				t.Fatalf("registryLoopPIDs err = %v, but fleets.Scan valid = %v", scanErr, fleetsValid)
			}
			if scanErr != nil {
				requireConfigError(t, scanErr)
			}
		})
	}
}
