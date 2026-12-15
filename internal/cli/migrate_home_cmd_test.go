package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/homemigration"
)

// migrateHomeFixture is a private HOME holding a legacy ~/.shachar and a
// legacy XDG state tree, with XDG_CONFIG_HOME and XDG_STATE_HOME inside it.
func migrateHomeFixture(t *testing.T) string {
	t.Helper()
	isolateEnvironment(t)
	home, err := filepath.EvalSymlinks(fitHome(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	for _, p := range []string{
		filepath.Join(home, ".shachar", "config.toml"),
		filepath.Join(home, ".local", "state", "shachar", "reconciled", "user-x.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// TestMigrateHomePreviewApplyRollback drives the wired command end to end:
// the default is a read-only preview emitting lotan.migrate-home/v1, --apply
// moves the trees, --rollback restores them.
func TestMigrateHomePreviewApplyRollback(t *testing.T) {
	home := migrateHomeFixture(t)
	legacy, lotan := filepath.Join(home, ".shachar"), filepath.Join(home, ".lotan")

	code, out, errOut := runCapture(t, "migrate-home", "--json")
	if code != exitOK {
		t.Fatalf("preview = %d stderr=%q", code, errOut)
	}
	var plan homemigration.Plan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("preview json %q: %v", out, err)
	}
	if plan.Schema != "lotan.migrate-home/v1" || len(plan.Blockers) != 0 {
		t.Fatalf("preview plan = %+v", plan)
	}
	if !exists(legacy) || exists(lotan) {
		t.Fatal("preview changed the home")
	}

	code, out, errOut = runCapture(t, "migrate-home", "--apply", "--json")
	if code != exitOK {
		t.Fatalf("apply = %d stderr=%q", code, errOut)
	}
	var res homemigration.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Schema != homemigration.Schema {
		t.Fatalf("apply json %q: %v", out, err)
	}
	if exists(legacy) || !exists(filepath.Join(lotan, "config.toml")) ||
		!exists(filepath.Join(home, ".local", "state", "lotan", "reconciled", "user-x.json")) {
		t.Fatal("apply did not move the home and state trees")
	}

	// A second --apply has nothing to migrate: a refusal, not a usage error.
	if code, _, _ := runCapture(t, "migrate-home", "--apply"); code != exitMigrateRefused {
		t.Fatalf("second apply = %d, want %d", code, exitMigrateRefused)
	}

	if code, _, errOut := runCapture(t, "migrate-home", "--rollback"); code != exitOK {
		t.Fatalf("rollback = %d stderr=%q", code, errOut)
	}
	if !exists(filepath.Join(legacy, "config.toml")) || exists(lotan) {
		t.Fatal("rollback did not restore ~/.shachar")
	}
}

func TestMigrateHomeRefusesApplyWithRollback(t *testing.T) {
	home := migrateHomeFixture(t)
	if code, _, _ := runCapture(t, "migrate-home", "--apply", "--rollback"); code != exitUsage {
		t.Fatalf("--apply --rollback = %d, want %d", code, exitUsage)
	}
	if !exists(filepath.Join(home, ".shachar", "config.toml")) {
		t.Fatal("a usage error changed the home")
	}
}
