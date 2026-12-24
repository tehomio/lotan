package reload

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// These rows cover the reload path a usage-writer lease holder depends on: the
// injected restart a conductor binds (ReloadIfChangedWithRestart), and a watch
// over the checked configuration layers (config.ResolvedLayerPaths), which
// includes the home-local layer but never the user-wide usage snapshot or its
// lease.

// handoverHome is a private scratch HOME (0755, never writable by others) and
// a real Git repository inside a separate scratch directory, with a state
// directory outside the checkout. It returns the config and the resolved
// layout.
func handoverHome(t *testing.T) (config.Config, config.Layout) {
	t.Helper()
	t.Setenv(config.ConfigPathEnv, "")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo)
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatalf("ResolveLayout: %v", err)
	}
	return config.Config{RepoRoot: repo, StateDir: filepath.Join(t.TempDir(), "state")}, layout
}

// gitInit makes dir a Git repository, with no inherited repository-selection
// variable able to redirect the command.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init", "-q", dir)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
}

// writeHomeLayer writes the home-local layer through the private-file helper
// (0700 parents, a 0600 file) and returns its path.
func writeHomeLayer(t *testing.T, layout config.Layout, body string) string {
	t.Helper()
	return writePrivateLayer(t, layout.LocalConfigPath, body)
}

func TestUsageReloadWatchesTheHomeLocalLayer(t *testing.T) {
	cfg, layout := handoverHome(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	layer := writeHomeLayer(t, layout, "poll_interval_seconds = 5\n")

	paths, err := WatchedPaths(cfg, "")
	if err != nil {
		t.Fatalf("WatchedPaths: %v", err)
	}
	found := false
	for _, p := range paths {
		found = found || p == layer
	}
	if !found {
		t.Fatalf("watched set %v lacks the home-local layer %s", paths, layer)
	}

	w := newWatch(t, cfg)
	if got := w.Poll(); got != (Decision{}) {
		t.Fatalf("unchanged: Poll() = %+v, want nothing", got)
	}
	writeHomeLayer(t, layout, "poll_interval_seconds = 7\n")
	if got := w.Poll(); !got.Restart {
		t.Fatalf("after a home-local layer edit: Poll() = %+v, want Restart", got)
	}
}

// writePrivateLayer writes body to path through the private-file helper (0700 parents, a 0600
// file) and returns path.
func writePrivateLayer(t *testing.T, path, body string) string {
	t.Helper()
	f, err := fspath.CreatePrivateRegular(path)
	if err != nil {
		t.Fatalf("create layer %s: %v", path, err)
	}
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// The two ~/.lotan/overlay config.toml layers Load reads are watched like the other layers: an
// edit to either asks for a restart, and an unsafe one fails the initial watch naming it.
func TestReloadWatchesTheOverlayConfigLayers(t *testing.T) {
	for _, name := range []string{"user-global-overlay", "per-repo-overlay"} {
		t.Run(name, func(t *testing.T) {
			cfg, layout := handoverHome(t)
			withCandidate(t, newCandidate(t, workingCandidate))
			dir := layout.UserLayerDir
			if name == "per-repo-overlay" {
				dir = layout.RepoLayerDir
			}
			layer := writePrivateLayer(t, filepath.Join(dir, "config.toml"), "poll_interval_seconds = 5\n")

			paths, err := WatchedPaths(cfg, "")
			if err != nil {
				t.Fatalf("WatchedPaths: %v", err)
			}
			if !slices.Contains(paths, layer) {
				t.Fatalf("watched set %v lacks the overlay layer %s", paths, layer)
			}
			w := newWatch(t, cfg)
			writePrivateLayer(t, layer, "poll_interval_seconds = 7\n")
			if got := w.Poll(); !got.Restart {
				t.Fatalf("after an overlay layer edit: Poll() = %+v, want Restart", got)
			}

			if err := os.Chmod(layer, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := New(cfg, ""); err == nil || !strings.Contains(err.Error(), layer) {
				t.Fatalf("New() with an unsafe overlay layer = %v, want an error naming %s", err, layer)
			}
		})
	}
}

func TestUsageReloadIgnoresTheUsageSnapshotAndLease(t *testing.T) {
	cfg, layout := handoverHome(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	writeHomeLayer(t, layout, "poll_interval_seconds = 5\n")
	w := newWatch(t, cfg)

	for _, p := range []string{layout.UsageSnapshotPath, layout.UsageLockPath} {
		for _, body := range []string{"first", "second generation"} {
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := w.Poll(); got != (Decision{}) {
				t.Fatalf("after writing %s: Poll() = %+v, want nothing", filepath.Base(p), got)
			}
		}
	}
	paths, err := WatchedPaths(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if p == layout.UsageSnapshotPath || p == layout.UsageLockPath {
			t.Fatalf("watched set %v includes %s", paths, p)
		}
	}
}

// An unsafe home-local layer is an actionable error when the watch is built,
// never a runnable executable-only watch.
func TestUsageReloadUnsafeLayerFailsTheInitialWatch(t *testing.T) {
	cfg, layout := handoverHome(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	layer := writeHomeLayer(t, layout, "poll_interval_seconds = 5\n")
	if err := os.Chmod(layer, 0o644); err != nil {
		t.Fatal(err)
	}

	w, err := New(cfg, "")
	if err == nil || w != nil {
		t.Fatalf("New() = %v, %v, want an error and no watch", w, err)
	}
	for _, want := range []string{"watched configuration layers", layer} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err, want)
		}
	}
	if w, err := WatchFor(cfg, true, ""); err == nil || w != nil {
		t.Fatalf("WatchFor(enabled) = %v, %v, want the same error", w, err)
	}
}

// A layer that becomes unsafe after the watch was built is refused through the
// existing watched-set refusal, once, and the baseline is kept: restoring the
// layer's exact bytes and mode asks for nothing.
func TestUsageReloadUnsafeLayerLaterIsRefusedAndKeepsTheBaseline(t *testing.T) {
	cfg, layout := handoverHome(t)
	withCandidate(t, newCandidate(t, workingCandidate))
	layer := writeHomeLayer(t, layout, "poll_interval_seconds = 5\n")
	w := newWatch(t, cfg)
	baseline := w.Baseline()

	if err := os.Chmod(layer, 0o644); err != nil {
		t.Fatal(err)
	}
	got := w.Poll()
	if got.Restart || !strings.Contains(got.Refused, "could not determine the watched set") || !strings.Contains(got.Refused, layer) {
		t.Fatalf("unsafe layer: Poll() = %+v, want a watched-set refusal naming the layer", got)
	}
	if again := w.Poll(); again != (Decision{}) {
		t.Fatalf("second poll of the same failure = %+v, want it reported once", again)
	}
	if w.Baseline() != baseline {
		t.Fatal("the refusal replaced the baseline")
	}
	if err := os.Chmod(layer, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := w.Poll(); got != (Decision{}) {
		t.Fatalf("restored layer: Poll() = %+v, want nothing (baseline kept)", got)
	}
}

// changedWatch is a watch whose candidate was edited, so its next Poll passes
// preflight and asks for a restart.
func changedWatch(t *testing.T) (config.Config, *SourceWatch) {
	t.Helper()
	cfg := newConfig(t)
	candidate := newCandidate(t, workingCandidate)
	withCandidate(t, candidate)
	w := newWatch(t, cfg)
	writeCandidate(t, candidate, workingCandidate+"# edited\n")
	return cfg, w
}

// forbidDoRestart makes the package's own restart fail the test, so a row
// proves the injected restart was the one used.
func forbidDoRestart(t *testing.T) {
	t.Helper()
	prev := doRestart
	doRestart = func([]string) error {
		t.Error("the default restart ran in place of the injected one")
		return errors.New("forbidden")
	}
	t.Cleanup(func() { doRestart = prev })
}

func TestUsageReloadInjectedRestartRunsAfterTheJournal(t *testing.T) {
	cfg, w := changedWatch(t)
	discardRestartNotice(t)
	forbidDoRestart(t)
	st := store.New(cfg, nil)

	var calls [][]string
	var journaledAtCall []string
	restart := func(argv []string) error {
		calls = append(calls, argv)
		got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
		if err != nil {
			t.Errorf("journal.Read at restart: %v", err)
		}
		journaledAtCall = eventNames(got)
		return errors.New("exec failed: binary moved")
	}
	var notified []string
	ReloadIfChangedWithRestart(w, st, func(m string) { notified = append(notified, m) }, restart)

	if len(calls) != 1 || calls[0] != nil {
		t.Fatalf("restart calls = %#v, want exactly one with the nil (own) argv", calls)
	}
	if !reflect.DeepEqual(journaledAtCall, []string{events.SchedulerReloaded}) {
		t.Fatalf("journal at restart = %v, want the reload journaled first", journaledAtCall)
	}
	got, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatal(err)
	}
	if names := eventNames(got); !reflect.DeepEqual(names, []string{events.SchedulerReloaded, events.SchedulerReloadRefused}) {
		t.Fatalf("journal = %v, want reloaded then reload_refused for the failed exec", names)
	}
	if len(notified) != 1 || !strings.Contains(notified[0], "could not restart") {
		t.Fatalf("notices = %q, want the failed-exec notice", notified)
	}
}

// A refusal, an unchanged watch, a disabled watch and a failed journal write
// never reach the restart.
func TestUsageReloadRestartIsNotReachedWithoutAJournaledReload(t *testing.T) {
	restartForbidden := func(t *testing.T) func([]string) error {
		return func([]string) error {
			t.Error("restart reached")
			return nil
		}
	}
	t.Run("refused", func(t *testing.T) {
		cfg := newConfig(t)
		candidate := newCandidate(t, workingCandidate)
		withCandidate(t, candidate)
		w := newWatch(t, cfg)
		writeCandidate(t, candidate, brokenCandidate)
		forbidDoRestart(t)
		ReloadIfChangedWithRestart(w, store.New(cfg, nil), func(string) {}, restartForbidden(t))
	})
	t.Run("unchanged", func(t *testing.T) {
		cfg := newConfig(t)
		withCandidate(t, newCandidate(t, workingCandidate))
		w := newWatch(t, cfg)
		forbidDoRestart(t)
		ReloadIfChangedWithRestart(w, store.New(cfg, nil), func(string) {}, restartForbidden(t))
	})
	t.Run("disabled", func(t *testing.T) {
		cfg := newConfig(t)
		forbidDoRestart(t)
		ReloadIfChangedWithRestart(nil, store.New(cfg, nil), func(string) {}, restartForbidden(t))
	})
	t.Run("journal write fails", func(t *testing.T) {
		cfg, w := changedWatch(t)
		discardRestartNotice(t)
		forbidDoRestart(t)
		blocker := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.StateDir = blocker
		var notified []string
		ReloadIfChangedWithRestart(w, store.New(cfg, nil), func(m string) { notified = append(notified, m) }, restartForbidden(t))
		if len(notified) != 1 || !strings.Contains(notified[0], "could not record the reload") {
			t.Fatalf("notices = %q, want the journal refusal", notified)
		}
	})
}

// A nil restart is the package's own, so ReloadIfChanged stays the
// compatibility form of ReloadIfChangedWithRestart.
func TestUsageReloadNilRestartIsTheDefault(t *testing.T) {
	for _, viaWrapper := range []bool{false, true} {
		cfg, w := changedWatch(t)
		discardRestartNotice(t)
		calls := 0
		prev := doRestart
		doRestart = func(argv []string) error {
			calls++
			if argv != nil {
				t.Errorf("default restart argv = %v, want nil", argv)
			}
			return errors.New("simulated exec failure")
		}
		st := store.New(cfg, nil)
		if viaWrapper {
			ReloadIfChanged(w, st, func(string) {})
		} else {
			ReloadIfChangedWithRestart(w, st, func(string) {}, nil)
		}
		doRestart = prev
		if calls != 1 {
			t.Fatalf("viaWrapper=%v: default restart calls = %d, want 1", viaWrapper, calls)
		}
	}
}
