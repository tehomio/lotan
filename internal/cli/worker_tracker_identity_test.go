package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/worker"
)

// A sandboxed pane resolves the tracker shape, host and port the launcher
// resolved, although the sandbox masks every user layer: `lotan worker`
// projects them into the pane as LOTAN_TRACKER_IDENTITY, and the pane's
// reader honours it in place of the layers it cannot open, whether bwrap hides
// ~/.lotan behind an empty tmpfs or seatbelt denies the reads.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Tracker identity comes from user-level layers and bd metadata
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Consumer worker panes run on the user-level asset roots
func TestSandboxedPaneResolvesTheLaunchersTrackerIdentity(t *testing.T) {
	isolateEnvironment(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(home, ".lotan", "overlay")
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}
	// The user layer also holds a secret, which must never reach the pane.
	userLayer := "[tracker]\nshape = \"server\"\nserver_host = \"db.example.test\"\nserver_port = 3307\n\n[worker.env]\nAPI_TOKEN = \"s3cret\"\n"
	if err := os.WriteFile(filepath.Join(overlay, "config.toml"), []byte(userLayer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, config.TrackerMetadataRelPath), []byte(`{"dolt_database":"widget"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	host, err := config.ReadTrackerIdentity(repo)
	if err != nil || host.Shape != config.TrackerShapeServer {
		t.Fatalf("host identity = (%+v, %v), want the server shape", host, err)
	}

	captured := stubRunWorker(t, 0)
	stateDir := repo + "-state"
	argv := []string{"--repo", repo, "--state-dir", stateDir, "worker", "--run", "tevel-a1", "--", "echo", "hi"}
	var stdout, stderr bytes.Buffer
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("run(%v) = %d\nstderr: %s", argv, code, stderr.String())
	}
	paneEnv := worker.Env(nil, captured.RunID, captured.StateDir, captured.JournalFile, captured.Repo, captured.SpawnToken, captured.ExtraEnv)
	for _, entry := range paneEnv {
		if strings.Contains(entry, "s3cret") && !strings.HasPrefix(entry, "API_TOKEN=") {
			t.Fatalf("pane env entry %q leaks the user layer's secret", entry)
		}
	}
	enterPane := func(t *testing.T) {
		t.Helper()
		for _, entry := range paneEnv {
			key, value, _ := strings.Cut(entry, "=")
			t.Setenv(key, value)
		}
	}

	t.Run("bwrap hides ~/.lotan", func(t *testing.T) {
		lotanDir := filepath.Join(home, ".lotan")
		hidden := filepath.Join(home, "hidden-lotan")
		if err := os.Rename(lotanDir, hidden); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Rename(hidden, lotanDir) })
		if got, err := config.ReadTrackerIdentity(repo); err != nil || got.Shape != config.TrackerShapeLocal {
			t.Fatalf("outside a pane the masked layers read as (%+v, %v), want local", got, err)
		}
		enterPane(t)
		if got, err := config.ReadTrackerIdentity(repo); err != nil || got != host {
			t.Fatalf("pane identity = (%+v, %v), want the host's %+v", got, err, host)
		}
	})

	t.Run("seatbelt denies ~/.lotan/overlay", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-0 directory")
		}
		if err := os.Chmod(overlay, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(overlay, 0o700) })
		if _, err := config.ReadTrackerIdentity(repo); err == nil {
			t.Fatal("outside a pane a denied layer read succeeded, want an error")
		}
		enterPane(t)
		if got, err := config.ReadTrackerIdentity(repo); err != nil || got != host {
			t.Fatalf("pane identity = (%+v, %v), want the host's %+v", got, err, host)
		}
	})
}
