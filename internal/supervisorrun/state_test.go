package supervisorrun

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// testHome points HOME at a fresh 0700 directory, which the private helpers
// require, and returns it.
func testHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestRoundTripWritesPrivateFiles(t *testing.T) {
	home := testHome(t)
	st := NewStore(home)
	if _, err := st.Update(func(s *RuntimeState) {
		s.SupervisorID = "host:default"
		s.SessionGeneration = 4
		s.RequestRecycle("skills changed")
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.SupervisorID != "host:default" || got.SessionGeneration != 4 || !got.RecyclePending || got.RecycleReason != "skills changed" {
		t.Fatalf("round trip lost fields: %+v", got)
	}
	path := config.SupervisorRuntimeStatePath(home)
	if m := mode(t, path); m != 0o600 {
		t.Fatalf("state file mode = %o, want 600", m)
	}
	if m := mode(t, config.SupervisorDir(home)); m != 0o700 {
		t.Fatalf("supervisor dir mode = %o, want 700", m)
	}
}

func TestSymlinkedStateFileRefused(t *testing.T) {
	home := testHome(t)
	dir := config.SupervisorDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "elsewhere.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, config.SupervisorRuntimeStatePath(home)); err != nil {
		t.Fatal(err)
	}
	st := NewStore(home)
	if _, err := st.Load(); err == nil {
		t.Fatal("Load followed a symlinked state file")
	}
	if _, err := st.Update(func(s *RuntimeState) { s.SupervisorID = "x" }); err == nil {
		t.Fatal("Update wrote through a symlinked state file")
	}
	if raw, _ := os.ReadFile(target); string(raw) != "{}" {
		t.Fatalf("symlink target modified: %q", raw)
	}
}

func TestCorruptStateRecoversAsEmpty(t *testing.T) {
	home := testHome(t)
	st := NewStore(home)
	if _, err := st.Update(func(s *RuntimeState) { s.SupervisorID = "x" }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SupervisorRuntimeStatePath(home), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatalf("corrupt state must load as empty, got %v", err)
	}
	if got.SupervisorID != "" {
		t.Fatalf("corrupt state kept data: %+v", got)
	}
	if _, err := st.Update(func(s *RuntimeState) { s.SupervisorID = "y" }); err != nil {
		t.Fatalf("update over corrupt state: %v", err)
	}
	if got, _ := st.Load(); got.SupervisorID != "y" {
		t.Fatalf("update did not replace corrupt state: %+v", got)
	}
}

func TestCanRecycleDefersOnBlockers(t *testing.T) {
	var s RuntimeState
	if !s.CanRecycle(false) {
		t.Fatal("idle state with no blockers must be recyclable")
	}
	if s.CanRecycle(true) {
		t.Fatal("active turn must defer recycle")
	}
	s.InFlightSubagents = []SubagentRecord{{ID: "sub-1", Status: "running"}}
	if s.CanRecycle(false) {
		t.Fatal("in-flight subagent must defer recycle")
	}
	s.InFlightSubagents = nil
	s.PendingApprovals = []ApprovalRecord{{ID: "apr-1"}}
	if s.CanRecycle(false) {
		t.Fatal("pending approval must defer recycle")
	}
	s.PendingApprovals = nil
	if !s.CanRecycle(false) {
		t.Fatal("drained blockers must allow recycle")
	}
}

func TestPluginFingerprintDeterministic(t *testing.T) {
	home := testHome(t)
	cfg := config.Config{RepoRoot: home}
	ctx := context.Background()
	off := NewStaticSkillPluginRegistry(cfg, config.DefaultSupervisorAlerts(), config.DefaultSupervisorRenovate())

	a, err := off.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := off.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a.Fingerprint == "" || a.Fingerprint != b.Fingerprint {
		t.Fatalf("same inputs must give the same non-empty fingerprint: %q vs %q", a.Fingerprint, b.Fingerprint)
	}

	alerts := config.DefaultSupervisorAlerts()
	alerts.Enabled = true
	on, err := NewStaticSkillPluginRegistry(cfg, alerts, config.DefaultSupervisorRenovate()).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if on.Fingerprint == a.Fingerprint {
		t.Fatal("enabling a plugin must change the fingerprint")
	}
}
