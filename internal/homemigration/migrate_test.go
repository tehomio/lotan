package homemigration

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
)

// fixture is a home with a legacy private root and both legacy XDG trees.
type fixture struct {
	o Options
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := Options{
		Home:       filepath.Join(root, "home"),
		ConfigHome: filepath.Join(root, "home", ".config"),
		StateHome:  filepath.Join(root, "home", ".local", "state"),
	}
	f := fixture{o: o}
	f.write(t, filepath.Join(o.Home, ".shachar", "config.toml"), "state_dir = \"~/.shachar/x\"\n")
	f.write(t, filepath.Join(o.Home, ".shachar", "usage.json"), "{}\n")
	f.write(t, filepath.Join(o.Home, ".shachar", "repos", "k1", "state", "loop.lock"), "")
	f.write(t, filepath.Join(o.Home, ".shachar", "repos", "k1", "state", "journal.jsonl"), "{\"event\":\"x\"}\n")
	f.write(t, filepath.Join(o.ConfigHome, "shachar", "otlp.env"),
		"# keep me\nOTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example\nSHACHAR_TELEMETRY_DISABLED=false\nSHACHAR_TELEMETRY_SIGNALS_OFF=logs\n")
	f.write(t, filepath.Join(o.StateHome, "shachar", "telemetry", "log.jsonl"), "line\n")
	return f
}

func (fixture) write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// snapshot is every path below dir (relative) with its content, "/" for a directory.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.Type()&fs.ModeSymlink != 0 {
			out[rel] = "-> link"
			return nil
		}
		if d.IsDir() {
			out[rel] = "/"
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func names(m map[string]string) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func equalTrees(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: entries %v, want %v", what, names(got), names(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s = %q, want %q", what, k, got[k], v)
		}
	}
}

func TestPreviewReportsTheTreesAndChangesNothing(t *testing.T) {
	f := newFixture(t)
	before := snapshot(t, f.o.Home)
	plan, err := Preview(f.o)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Blockers) != 0 {
		t.Fatalf("blockers = %v, want none", plan.Blockers)
	}
	if plan.Schema != Schema || len(plan.Trees) != 3 {
		t.Fatalf("plan = %+v", plan)
	}
	for _, tree := range plan.Trees {
		if !tree.Present || tree.Files == 0 || !strings.HasSuffix(tree.Destination, "lotan") {
			t.Errorf("tree %+v, want a present tree with files bound for a lotan destination", tree)
		}
	}
	if !strings.Contains(strings.Join(plan.Warnings, "\n"), "config.toml names ~/.shachar") {
		t.Errorf("warnings %v, want the ~/.shachar reference in config.toml flagged", plan.Warnings)
	}
	equalTrees(t, "home after preview", snapshot(t, f.o.Home), before)
}

func TestApplyMovesEveryTreeAndRollbackRestoresThem(t *testing.T) {
	f := newFixture(t)
	legacyHome := snapshot(t, filepath.Join(f.o.Home, ".shachar"))
	legacyConfig := snapshot(t, filepath.Join(f.o.ConfigHome, "shachar"))
	legacyState := snapshot(t, filepath.Join(f.o.StateHome, "shachar"))

	res, err := Apply(f.o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Phase != PhaseCommitted || len(res.Trees) != 3 {
		t.Fatalf("apply result = %+v", res)
	}
	equalTrees(t, "~/.lotan", snapshot(t, filepath.Join(f.o.Home, ".lotan")), legacyHome)
	equalTrees(t, "state/lotan", snapshot(t, filepath.Join(f.o.StateHome, "lotan")), legacyState)
	otlp, err := os.ReadFile(filepath.Join(f.o.ConfigHome, "lotan", "otlp.env"))
	if err != nil {
		t.Fatal(err)
	}
	want := "# keep me\nOTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example\nLOTAN_TELEMETRY_DISABLED=false\nLOTAN_TELEMETRY_SIGNALS_OFF=logs\n"
	if string(otlp) != want {
		t.Errorf("migrated otlp.env = %q, want %q", otlp, want)
	}
	for _, gone := range []string{filepath.Join(f.o.Home, ".shachar"), filepath.Join(f.o.ConfigHome, "shachar"), filepath.Join(f.o.StateHome, "shachar")} {
		if _, err := os.Lstat(gone); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still exists after apply", gone)
		}
	}
	if root, legacy := fspath.PrivateRootUnder(f.o.Home); legacy || root != filepath.Join(f.o.Home, ".lotan") {
		t.Errorf("active private root after apply = %s (legacy %v), want ~/.lotan", root, legacy)
	}
	if _, err := Apply(f.o); !errors.Is(err, ErrAlreadyMigrated) {
		t.Errorf("second apply = %v, want ErrAlreadyMigrated", err)
	}

	back, err := Rollback(f.o)
	if err != nil {
		t.Fatal(err)
	}
	if back.Phase != PhaseRolledBack {
		t.Fatalf("rollback result = %+v", back)
	}
	equalTrees(t, "~/.shachar", snapshot(t, filepath.Join(f.o.Home, ".shachar")), legacyHome)
	equalTrees(t, "config/shachar", snapshot(t, filepath.Join(f.o.ConfigHome, "shachar")), legacyConfig)
	equalTrees(t, "state/shachar", snapshot(t, filepath.Join(f.o.StateHome, "shachar")), legacyState)
	if _, err := os.Lstat(filepath.Join(f.o.Home, ".lotan")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("~/.lotan still exists after rollback")
	}
	for _, tree := range back.Trees {
		if tree.Name == treeHome {
			if _, err := os.Stat(tree.Parked); tree.Parked == "" || err != nil {
				t.Errorf("the migrated home was not parked: %+v (%v)", tree, err)
			}
		}
	}
	if _, err := Rollback(f.o); !errors.Is(err, ErrNothingToRollBack) {
		t.Errorf("second rollback = %v, want ErrNothingToRollBack", err)
	}
}

func TestApplyRefusesWhileALockIsHeld(t *testing.T) {
	for _, rel := range []string{"usage.lock", "hub-server.lock", "repos/k1/state/loop.lock", "dirs/k2/state/scheduler.lock"} {
		t.Run(rel, func(t *testing.T) {
			f := newFixture(t)
			path := filepath.Join(f.o.Home, ".shachar", rel)
			f.write(t, path, "")
			lock, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Close() }()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, f.o.Home)
			_, err = Apply(f.o)
			if !errors.Is(err, ErrLocksHeld) || !strings.Contains(err.Error(), path) {
				t.Fatalf("apply = %v, want ErrLocksHeld naming %s", err, path)
			}
			equalTrees(t, "home after a refused apply", snapshot(t, f.o.Home), before)
		})
	}
}

func TestApplyRefusesUnsafeTreesAndExistingDestinations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f fixture)
		want  error
	}{
		{"symlink inside the home", func(t *testing.T, f fixture) {
			if err := os.Symlink("/etc", filepath.Join(f.o.Home, ".shachar", "repos", "escape")); err != nil {
				t.Fatal(err)
			}
		}, fspath.ErrUnsafePrivatePath},
		{"symlinked XDG state tree", func(t *testing.T, f fixture) {
			dir := filepath.Join(f.o.StateHome, "shachar")
			if err := os.Rename(dir, dir+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dir+".real", dir); err != nil {
				t.Fatal(err)
			}
		}, fspath.ErrUnsafePrivatePath},
		{"existing ~/.lotan", func(t *testing.T, f fixture) {
			if err := os.Mkdir(filepath.Join(f.o.Home, ".lotan"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, ErrDestinationExists},
		{"existing XDG config lotan", func(t *testing.T, f fixture) {
			if err := os.Mkdir(filepath.Join(f.o.ConfigHome, "lotan"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, ErrDestinationExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(t, f)
			before := snapshot(t, f.o.Home)
			if _, err := Apply(f.o); !errors.Is(err, tc.want) {
				t.Fatalf("apply = %v, want %v", err, tc.want)
			}
			equalTrees(t, "home after a refused apply", snapshot(t, f.o.Home), before)
		})
	}
}
