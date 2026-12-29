package statemigration

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
)

// ── fixtures ───────────────────────────────────────────────────────────

// TestMain pins a conventional umask: the migration refuses group-writable checkouts, Git
// directories and homes, and a developer's umask 002 would make every fixture one.
func TestMain(m *testing.M) {
	syscall.Umask(0o022)
	os.Exit(m.Run())
}

const legacyConfigBody = "# legacy local layer\n[zellij]\nsession = \"fleet\"\nstate_dir_note = \"kept\"\n"

// isolate gives the test a private HOME and clears the runtime overrides.
func isolate(t *testing.T) string {
	t.Helper()
	home := canonical(t, t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")
	t.Setenv(config.StateDirEnv, "")
	t.Cleanup(func() { faultHook = nil })
	return home
}

func canonical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.test", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newRepo is a committed Git repository in a fresh directory.
func newRepo(t *testing.T) string {
	t.Helper()
	root := canonical(t, t.TempDir())
	git(t, root, "init", "-q")
	git(t, root, "commit", "-q", "--allow-empty", "-m", "init")
	return root
}

// putLegacy writes root/.scheduler as an old binary left it: config, runtime state and a lock.
func putLegacy(t *testing.T, root string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, config.LocalConfigRelDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if body == "LOCKRECORD" {
			body = deadPID() + "\n"
			files[name] = body
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// deadPID is the pid of a child that has exited and been reaped.
func deadPID() string {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		panic(err)
	}
	return fmt.Sprint(cmd.Process.Pid)
}

// defaultLegacy is a legacy tree with a config, runtime state and a stale conductor lock whose
// holder record names a process that has exited.
func defaultLegacy() map[string]string {
	return map[string]string{
		"config.toml":           legacyConfigBody,
		"loop.lock":             "LOCKRECORD",
		"journal.jsonl":         "{\"event\":\"tick\"}\n",
		"runs/abc/report.md":    "report body\n",
		"fleets/README.ignored": "x",
	}
}

func layoutFor(t *testing.T, root string) config.Layout {
	t.Helper()
	l, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}
	return l
}

// snapshot records every object under the roots: type, mode and content digest.
func snapshot(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Name() == ".git" && d.IsDir() {
				return filepath.SkipDir
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			entry := info.Mode().String()
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				sum := sha256.Sum256(data)
				entry += " " + hex.EncodeToString(sum[:])
			}
			out[path] = entry
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return out
}

func requireSameSnapshot(t *testing.T, before, after map[string]string) {
	t.Helper()
	for path, v := range before {
		if after[path] != v {
			t.Errorf("%s changed: %q -> %q", path, v, after[path])
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s was created", path)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func requireMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Errorf("%s: mode %04o, want %04o", path, info.Mode().Perm(), want)
	}
}

func mustPlan(t *testing.T, l config.Layout, mode Mode) *Preview {
	t.Helper()
	p, err := Plan(l, mode)
	if err != nil {
		t.Fatalf("Plan(%s): %v", mode, err)
	}
	return p
}

func mustApply(t *testing.T, l config.Layout, mode Mode) *Result {
	t.Helper()
	res, err := Apply(mustPlan(t, l, mode))
	if err != nil {
		t.Fatalf("Apply(%s): %v", mode, err)
	}
	return res
}

func requirePlanRefused(t *testing.T, l config.Layout, mode Mode, want string) error {
	t.Helper()
	_, err := Plan(l, mode)
	if err == nil {
		t.Fatalf("Plan(%s) succeeded; want a refusal mentioning %q", mode, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Plan(%s) = %v; want it to mention %q", mode, err, want)
	}
	return err
}

// requireMigrated checks the committed layout: private, byte-identical copies, no lock, and the
// original kept whole at the recovery path.
func requireMigrated(t *testing.T, l config.Layout, files map[string]string, res *Result) {
	t.Helper()
	if got := readFile(t, l.LocalConfigPath); got != files["config.toml"] {
		t.Errorf("home config = %q, want the legacy bytes", got)
	}
	requireMode(t, l.RepoDir, 0o700)
	requireMode(t, l.LocalConfigPath, 0o600)
	requireMode(t, l.DefaultStateDir, 0o700)
	for name, body := range files {
		if name == "config.toml" {
			continue
		}
		path := filepath.Join(l.DefaultStateDir, name)
		if name == "loop.lock" {
			// The legacy lock is never carried over; the stopped-state proof may hold an empty
			// lease file of its own in an already committed tree.
			if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
				t.Errorf("the ephemeral conductor lock was carried over: %q", data)
			}
			continue
		}
		if got := readFile(t, path); got != body {
			t.Errorf("%s = %q, want %q", path, got, body)
		}
		requireMode(t, path, 0o600)
		requireMode(t, filepath.Dir(path), 0o700)
	}
	if _, err := os.Lstat(filepath.Join(l.RepoRoot, config.LocalConfigRelDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the legacy .scheduler is still in the checkout: %v", err)
	}
	for name, body := range files {
		if got := readFile(t, filepath.Join(res.Recovery, name)); got != body {
			t.Errorf("recovered %s = %q, want the original bytes", name, got)
		}
	}
	if err := config.CheckLegacy(l); err != nil {
		t.Errorf("the legacy guard still refuses after the migration: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(l.RepoDir), ".*"))
	for _, path := range leftovers {
		if !strings.Contains(path, ".parked-") {
			t.Errorf("leftover beside the destination: %s", path)
		}
	}
}

// ── preview ────────────────────────────────────────────────────────────

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationPreviewIsReadOnlyAndPathOnly(t *testing.T) {
	home := isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	before := snapshot(t, home, root)

	p := mustPlan(t, l, Migrate)

	requireSameSnapshot(t, before, snapshot(t, home, root))
	if p.Done || p.Source != filepath.Join(root, ".scheduler") || !p.HasConfig || p.Files != 3 || p.Dirs != 3 {
		t.Fatalf("preview = %+v", p)
	}
	if len(p.Skipped) != 1 || p.Skipped[0] != "loop.lock" {
		t.Errorf("skipped = %v, want the conductor lock", p.Skipped)
	}
	if p.RecoveryDir != filepath.Join(l.GitCommonDir, recoveryContainerName) || p.StageParent != filepath.Dir(l.RepoDir) {
		t.Errorf("recovery %s / stage parent %s", p.RecoveryDir, p.StageParent)
	}
	if strings.Contains(fmt.Sprintf("%+v", *p), "fleet") {
		t.Error("the preview carries configuration values")
	}
}

func TestStateMigrationNothingToMigrateIsACleanNoOp(t *testing.T) {
	home := isolate(t)
	root := newRepo(t)
	l := layoutFor(t, root)
	before := snapshot(t, home, root)
	res := mustApply(t, l, Migrate)
	if !res.Done {
		t.Fatalf("result = %+v, want nothing to do", res)
	}
	requireSameSnapshot(t, before, snapshot(t, home, root))
}

// ── the transaction ────────────────────────────────────────────────────

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationMovesPrivatelyAndKeepsTheOriginals(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	files := defaultLegacy()
	src := putLegacy(t, root, files)
	var srcSt syscall.Stat_t
	if err := syscall.Lstat(src, &srcSt); err != nil {
		t.Fatal(err)
	}
	l := layoutFor(t, root)

	res := mustApply(t, l, Migrate)

	if res.Phase != phaseCommitted {
		t.Fatalf("phase = %q", res.Phase)
	}
	requireMigrated(t, l, files, res)
	// The original directory itself was moved, not copied: same inode, private parent.
	var heldSt syscall.Stat_t
	if err := syscall.Lstat(filepath.Dir(res.Recovery), &heldSt); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Lstat(res.Recovery, &heldSt); err != nil || heldSt.Ino != srcSt.Ino {
		t.Errorf("the recovery holds inode %d, want the original %d (%v)", heldSt.Ino, srcSt.Ino, err)
	}
	requireMode(t, filepath.Dir(res.Recovery), 0o700)
	requireMode(t, filepath.Dir(filepath.Dir(res.Recovery)), 0o700)
	requireMode(t, filepath.Join(l.MigrationDir, l.RepoKey+".json"), 0o600)

	// A repeat is a clean no-op.
	again := mustApply(t, l, Migrate)
	if !again.Done {
		t.Fatalf("repeat = %+v, want nothing to do", again)
	}
}

func TestStateMigrationStateOnlyTreeWithoutConfig(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	files := map[string]string{"journal.jsonl": "x\n"}
	putLegacy(t, root, files)
	l := layoutFor(t, root)
	res := mustApply(t, l, Migrate)
	if got := readFile(t, filepath.Join(l.DefaultStateDir, "journal.jsonl")); got != "x\n" {
		t.Fatalf("state = %q", got)
	}
	if _, err := os.Lstat(l.LocalConfigPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a home config appeared without a legacy one: %v", err)
	}
	if readFile(t, filepath.Join(res.Recovery, "journal.jsonl")) != "x\n" {
		t.Error("original not kept")
	}
}

func TestStateMigrationReplacesOnlyAnApprovedEmptyDestination(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	files := defaultLegacy()
	putLegacy(t, root, files)
	l := layoutFor(t, root)
	if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := mustPlan(t, l, Migrate)
	if !p.EmptyDestination {
		t.Fatal("the empty destination was not noticed")
	}
	res, err := Apply(p)
	if err != nil {
		t.Fatal(err)
	}
	requireMigrated(t, l, files, res)
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationRefusesAnUnexpectedDestination(t *testing.T) {
	cases := map[string]func(t *testing.T, l config.Layout){
		"holds config": func(t *testing.T, l config.Layout) {
			if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(l.LocalConfigPath, []byte("x = 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"holds unrelated data": func(t *testing.T, l config.Layout) {
			if err := os.MkdirAll(filepath.Join(l.RepoDir, "other"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"empty but not private": func(t *testing.T, l config.Layout) {
			if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(l.RepoDir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"is a symlink": func(t *testing.T, l config.Layout) {
			if err := os.MkdirAll(filepath.Dir(l.RepoDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), l.RepoDir); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, occupy := range cases {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			root := newRepo(t)
			putLegacy(t, root, defaultLegacy())
			l := layoutFor(t, root)
			occupy(t, l)
			before := snapshot(t, home, root)
			_ = requirePlanRefused(t, l, Migrate, l.RepoDir) // The helper already asserts the refusal.
			requireSameSnapshot(t, before, snapshot(t, home, root))
		})
	}
}

func TestStateMigrationRefusesUnsupportedObjects(t *testing.T) {
	cases := map[string]struct {
		make func(t *testing.T, src string)
		want string
	}{
		"symlink": {func(t *testing.T, src string) {
			if err := os.Symlink("/etc/hostname", filepath.Join(src, "link")); err != nil {
				t.Fatal(err)
			}
		}, "symlink"},
		"fifo": {func(t *testing.T, src string) {
			if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "special file"},
		"hardlink": {func(t *testing.T, src string) {
			if err := os.Link(filepath.Join(src, "journal.jsonl"), filepath.Join(t.TempDir(), "other")); err != nil {
				t.Fatal(err)
			}
		}, "hard links"},
		"symlinked legacy directory": {func(t *testing.T, src string) {
			target := t.TempDir()
			if err := os.Rename(src, filepath.Join(target, "moved")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(target, "moved"), src); err != nil {
				t.Fatal(err)
			}
		}, "not a plain directory"},
		"group-writable legacy directory": {func(t *testing.T, src string) {
			if err := os.Chmod(src, 0o775); err != nil {
				t.Fatal(err)
			}
		}, "writable by group"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			root := newRepo(t)
			src := putLegacy(t, root, defaultLegacy())
			c.make(t, src)
			l := layoutFor(t, root)
			before := snapshot(t, home, root)
			_ = requirePlanRefused(t, l, Migrate, c.want) // The helper already asserts the refusal.
			requireSameSnapshot(t, before, snapshot(t, home, root))
		})
	}
}

func TestStateMigrationRefusesTrackedState(t *testing.T) {
	home := isolate(t)
	root := newRepo(t)
	putLegacy(t, root, defaultLegacy())
	git(t, root, "add", "-f", ".scheduler/journal.jsonl")
	git(t, root, "commit", "-q", "-m", "track")
	l := layoutFor(t, root)
	before := snapshot(t, home, root)
	_ = requirePlanRefused(t, l, Migrate, "git tracks") // The helper already asserts the refusal.
	requireSameSnapshot(t, before, snapshot(t, home, root))
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationRefusesUnsafeOrAmbiguousWorktrees(t *testing.T) {
	t.Run("legacy state in two linked worktrees", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		wt := filepath.Join(canonical(t, t.TempDir()), "wt")
		git(t, root, "worktree", "add", "-q", wt)
		putLegacy(t, root, defaultLegacy())
		putLegacy(t, wt, map[string]string{"journal.jsonl": "other\n"})
		l := layoutFor(t, root)
		before := snapshot(t, home, root, wt)
		_ = requirePlanRefused(t, l, Migrate, "more than one place") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root, wt))
	})
	t.Run("legacy state in another worktree", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		wt := filepath.Join(canonical(t, t.TempDir()), "wt")
		git(t, root, "worktree", "add", "-q", wt)
		putLegacy(t, wt, defaultLegacy())
		l := layoutFor(t, root)
		before := snapshot(t, home, root, wt)
		_ = requirePlanRefused(t, l, Migrate, "run the migration from that worktree") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root, wt))
	})
	t.Run("a non-Git directory", func(t *testing.T) {
		home := isolate(t)
		root := canonical(t, t.TempDir())
		putLegacy(t, root, defaultLegacy())
		l := layoutFor(t, root)
		before := snapshot(t, home, root)
		_ = requirePlanRefused(t, l, Migrate, "not a Git repository") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root))
	})
}

func holdFlock(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
}

func registerLoop(t *testing.T, stateDir string, pid int) {
	t.Helper()
	reg := fleets.Registration{
		Domain: "fleet", TabBase: "Tab", Source: fleets.SourceLoop,
		RegisteredAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", LoopPID: &pid,
	}
	if _, err := fleets.Register(stateDir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationRefusesActiveLoops(t *testing.T) {
	t.Run("held conductor lease", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		src := putLegacy(t, root, defaultLegacy())
		holdFlock(t, filepath.Join(src, "loop.lock"))
		l := layoutFor(t, root)
		before := snapshot(t, home, root)
		_ = requirePlanRefused(t, l, Migrate, "holds the conductor lock") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root))
	})
	t.Run("live follower pid", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		src := putLegacy(t, root, defaultLegacy())
		registerLoop(t, src, os.Getpid())
		l := layoutFor(t, root)
		before := snapshot(t, home, root)
		_ = requirePlanRefused(t, l, Migrate, "running or could not be checked") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root))
	})
	t.Run("lease taken between preview and apply", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		src := putLegacy(t, root, defaultLegacy())
		l := layoutFor(t, root)
		p := mustPlan(t, l, Migrate)
		holdFlock(t, filepath.Join(src, "loop.lock"))
		before := snapshot(t, root)
		if _, err := Apply(p); err == nil || !strings.Contains(err.Error(), "holds the conductor lock") {
			t.Fatalf("Apply = %v; want the live-loop refusal", err)
		}
		requireSameSnapshot(t, before, snapshot(t, root))
		if _, err := os.Lstat(l.RepoDir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("destination created: %v (home %s)", err, home)
		}
	})
	t.Run("live loop on an explicit state override", func(t *testing.T) {
		home := isolate(t)
		root := newRepo(t)
		putLegacy(t, root, defaultLegacy())
		explicit := canonical(t, t.TempDir())
		holdFlock(t, filepath.Join(explicit, "loop.lock"))
		t.Setenv(config.StateDirEnv, explicit)
		l := layoutFor(t, root)
		before := snapshot(t, home, root)
		_ = requirePlanRefused(t, l, Migrate, "holds the conductor lock") // The helper already asserts the refusal.
		requireSameSnapshot(t, before, snapshot(t, home, root))
	})
}

func TestStateMigrationRuntimeOverridesAndAliases(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		setup func(t *testing.T, root, src string)
		want  string
	}{
		"legacy state_dir inside the moved tree": {
			files: map[string]string{"config.toml": "state_dir = \".scheduler/runtime-secret\"\n"},
			want:  "state_dir names a location inside",
		},
		"policy state_dir inside the moved tree": {
			files: map[string]string{"journal.jsonl": "x\n"},
			setup: func(t *testing.T, root, _ string) {
				writeTracked(t, root, ".agents/lotan.toml", "state_dir = \".scheduler/runtime-secret\"\n")
			},
			want: "lotan.toml: state_dir names a location inside",
		},
		"state override inside the moved tree": {
			files: defaultLegacy(),
			setup: func(t *testing.T, _, src string) {
				t.Setenv(config.StateDirEnv, filepath.Join(src, "runtime-secret"))
			},
			want: config.StateDirEnv + " names a location inside",
		},
		"config override inside the moved tree": {
			files: defaultLegacy(),
			setup: func(t *testing.T, _, src string) { t.Setenv(config.ConfigPathEnv, filepath.Join(src, "override.toml")) },
			want:  config.ConfigPathEnv + " names a file inside",
		},
		"config override aliasing the legacy config": {
			files: defaultLegacy(),
			setup: func(t *testing.T, _, src string) {
				alias := filepath.Join(t.TempDir(), "alias.toml")
				if err := os.Symlink(filepath.Join(src, "config.toml"), alias); err != nil {
					t.Fatal(err)
				}
				t.Setenv(config.ConfigPathEnv, alias)
			},
			want: "another link to the legacy config",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			root := newRepo(t)
			src := putLegacy(t, root, c.files)
			if c.setup != nil {
				c.setup(t, root, src)
			}
			l := layoutFor(t, root)
			before := snapshot(t, home, root)
			err := requirePlanRefused(t, l, Migrate, c.want)
			if strings.Contains(err.Error(), "runtime-secret") {
				t.Errorf("the refusal echoes a configuration value: %v", err)
			}
			requireSameSnapshot(t, before, snapshot(t, home, root))
		})
	}
}

func writeTracked(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", rel)
	git(t, root, "commit", "-q", "-m", "policy")
}

func TestStateMigrationKeepsAnExplicitStateDirectoryInPlace(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	explicit := canonical(t, t.TempDir())
	if err := os.Chmod(explicit, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(explicit, "journal.jsonl"), []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"config.toml": "state_dir = \"" + explicit + "\"\n", "journal.jsonl": "inside\n"}
	putLegacy(t, root, files)
	l := layoutFor(t, root)
	p := mustPlan(t, l, Migrate)
	if len(p.ExplicitStateDirs) != 1 || p.ExplicitStateDirs[0] != explicit {
		t.Fatalf("explicit state dirs = %v", p.ExplicitStateDirs)
	}
	res, err := Apply(p)
	if err != nil {
		t.Fatal(err)
	}
	requireMigrated(t, l, files, res)
	if readFile(t, filepath.Join(explicit, "journal.jsonl")) != "outside\n" {
		t.Error("the explicit state directory was changed")
	}
	requireMode(t, explicit, 0o711)
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestStateMigrationRefusesAChangeSincePreview(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	src := putLegacy(t, root, defaultLegacy())
	l := layoutFor(t, root)
	p := mustPlan(t, l, Migrate)
	if err := os.WriteFile(filepath.Join(src, "late.jsonl"), []byte("late\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root)
	if _, err := Apply(p); !errors.Is(err, ErrChanged) {
		t.Fatalf("Apply = %v; want ErrChanged", err)
	}
	requireSameSnapshot(t, before, snapshot(t, root))
	if _, err := os.Lstat(l.RepoDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("destination created: %v", err)
	}
}

func TestStateMigrationRefusesAForeignOrCorruptJournal(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt": "{not json",
		"foreign": `{"kind":"shachar.state-migration","version":1,"phase":"intent","transaction":"0123456789abcdef0123456789abcdef","repo_key":"` +
			strings.Repeat("a", 64) + `","git_common_dir":"/elsewhere","source_root":"/elsewhere","repo_dir":"/elsewhere"}`,
		"unknown version": `{"kind":"shachar.state-migration","version":9,"phase":"intent"}`,
	} {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			root := newRepo(t)
			putLegacy(t, root, defaultLegacy())
			l := layoutFor(t, root)
			if err := os.MkdirAll(l.MigrationDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(l.MigrationDir, l.RepoKey+".json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, home, root)
			for _, mode := range []Mode{Migrate, Rollback} {
				_ = requirePlanRefused(t, l, mode, "migration journal") // The helper already asserts the refusal.
			}
			requireSameSnapshot(t, before, snapshot(t, home, root))
		})
	}
}

// ── restart at every boundary ──────────────────────────────────────────

var errCrash = errors.New("simulated crash")

// crashAt makes the next pass through point fail once, as a crash there would.
func crashAt(point string) *bool {
	hit := new(bool)
	faultHook = func(p string) error {
		if p == point && !*hit {
			*hit = true
			return errCrash
		}
		return nil
	}
	return hit
}

var migrationPoints = []string{
	phaseIntent, "reserved", "copied", phaseStaged, "originals-moved", phaseOriginalsHeld,
	"destination-cleared", "commit-moved", phaseCommitted,
}

func TestStateMigrationRestartsAtEveryJournalBoundary(t *testing.T) {
	for _, point := range migrationPoints {
		t.Run(point, func(t *testing.T) {
			isolate(t)
			root := newRepo(t)
			files := defaultLegacy()
			original := listing(t, putLegacy(t, root, files))
			l := layoutFor(t, root)
			if point == "destination-cleared" {
				if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			hit := crashAt(point)
			if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) || !*hit {
				t.Fatalf("Apply = %v (hit %t); want the simulated crash", err, *hit)
			}
			if point != phaseCommitted {
				if err := config.CheckLegacy(l); err == nil {
					t.Fatal("the legacy guard lets normal startup run on an unfinished migration")
				}
			}
			faultHook = nil
			res := mustApply(t, l, Migrate)
			if point == phaseCommitted {
				if !res.Done {
					t.Fatalf("retry after commit = %+v, want nothing to do", res)
				}
				res.Recovery = recoveryFor(t, l)
			}
			requireMigrated(t, l, files, res)
			requireListing(t, res.Recovery, original)
			requireListing(t, l.RepoDir, migratedListing(files))
		})
	}
}

// listing is every object below root by relative path: mode and, for a file, its bytes. An empty
// top-level state/loop.lock, the lease file the stopped-state proof may create, is left out.
func listing(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if rel == filepath.Join("state", "loop.lock") && len(data) == 0 {
				return nil
			}
			entry += " " + string(data)
		}
		out[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func requireListing(t *testing.T, root string, want map[string]string) {
	t.Helper()
	got := listing(t, root)
	for rel, v := range want {
		if got[rel] != v {
			t.Errorf("%s/%s = %q, want %q", root, rel, got[rel], v)
		}
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Errorf("%s/%s is unexpected", root, rel)
		}
	}
}

// migratedListing is the committed tree a clean migration of files produces.
func migratedListing(files map[string]string) map[string]string {
	dir, file := fs.ModeDir|0o700, fs.FileMode(0o600)
	out := map[string]string{".": dir.String(), "state": dir.String()}
	for name, body := range files {
		switch name {
		case "config.toml":
			out[name] = file.String() + " " + body
			continue
		case "loop.lock":
			continue
		}
		rel := filepath.Join("state", name)
		out[rel] = file.String() + " " + body
		for d := filepath.Dir(rel); d != "state"; d = filepath.Dir(d) {
			out[d] = dir.String()
		}
	}
	return out
}

// recoveryFor finds the one kept original for l's transaction.
func recoveryFor(t *testing.T, l config.Layout) string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(l.GitCommonDir, recoveryContainerName, "*", recoveredName))
	if len(matches) != 1 {
		t.Fatalf("recovery copies = %v, want exactly one", matches)
	}
	return matches[0]
}

func TestStateMigrationBlocksWhenDiskDisagreesWithTheJournal(t *testing.T) {
	isolate(t)
	root := newRepo(t)
	files := defaultLegacy()
	putLegacy(t, root, files)
	l := layoutFor(t, root)
	crashAt(phaseOriginalsHeld)
	if _, err := Apply(mustPlan(t, l, Migrate)); !errors.Is(err, errCrash) {
		t.Fatalf("Apply = %v", err)
	}
	faultHook = nil
	// Something unknown takes the destination while the transaction is open.
	if err := os.MkdirAll(filepath.Join(l.RepoDir, "intruder"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root, l.HomeDir)
	_, err := Plan(l, Migrate)
	if err == nil {
		t.Fatal("Plan resumed over an unknown destination")
	}
	requireSameSnapshot(t, before, snapshot(t, root, l.HomeDir))
	if err := config.CheckLegacy(l); err == nil {
		t.Fatal("the guard does not block the unfinished transaction")
	}
}
