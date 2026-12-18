package supervisorrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

func TestStateLoadsFileWithoutResolvedApprovalsOrPromptPanes(t *testing.T) {
	home := testHome(t)
	st := NewStore(home)
	if _, err := st.Update(func(s *RuntimeState) { s.SupervisorID = "old" }); err != nil {
		t.Fatal(err)
	}
	legacy := `{"schema_version": 1, "supervisor_id": "legacy", "session_generation": 2,
  "pending_approvals": [{"id": "p1", "kind": "deploy"}], "reset_counters": {"a": 1}}`
	if err := os.WriteFile(config.SupervisorRuntimeStatePath(home), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.SupervisorID != "legacy" || got.SessionGeneration != 2 || len(got.PendingApprovals) != 1 || len(got.ResolvedApprovals) != 0 || got.PromptPanes != nil {
		t.Fatalf("legacy file did not load cleanly: %+v", got)
	}
	// An update on top of it works and adds the new maps.
	pane := PromptPaneRecord{Key: "approval:p1", PaneID: "w1:3", Kind: "approval", Spawns: 2, GaveUp: true}
	if _, err := st.Update(func(s *RuntimeState) {
		s.ResolvedApprovals = map[string]ApprovalDecisionRecord{"p1": {ID: "p1", Decision: "approved"}}
		s.PromptPanes = map[string]PromptPaneRecord{pane.Key: pane}
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Load(); got.SupervisorID != "legacy" || got.ResolvedApprovals["p1"].Decision != "approved" || got.PromptPanes[pane.Key] != pane {
		t.Fatalf("update over legacy file lost data: %+v", got)
	}
}

func TestStateUpdatePrunesResolvedApprovalsToNewest(t *testing.T) {
	st := NewStore(testHome(t))
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	total := maxResolvedApprovals + 40
	if _, err := st.Update(func(s *RuntimeState) {
		s.ResolvedApprovals = map[string]ApprovalDecisionRecord{}
		for i := range total {
			// Insertion order is irrelevant: eviction is by ResolvedAt.
			id := fmt.Sprintf("a-%03d", total-1-i)
			s.ResolvedApprovals[id] = ApprovalDecisionRecord{ID: id, Decision: "approved", ResolvedAt: base.Add(time.Duration(total-1-i) * time.Minute)}
		}
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ResolvedApprovals) != maxResolvedApprovals {
		t.Fatalf("resolved = %d, want %d", len(got.ResolvedApprovals), maxResolvedApprovals)
	}
	for i := range total {
		_, kept := got.ResolvedApprovals[fmt.Sprintf("a-%03d", i)]
		if want := i >= total-maxResolvedApprovals; kept != want {
			t.Fatalf("a-%03d kept = %v, want %v", i, kept, want)
		}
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

func TestLivePluginRegistryTracksDynamicPluginChanges(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{RepoRoot: testHome(t)}
	cfg.Supervisor.Plugins = map[string]config.SupervisorCustomPlugin{}
	reg := NewLivePluginRegistry(func(context.Context) (config.Config, error) { return cfg, nil })

	base, err := reg.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := reg.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if base.Fingerprint == "" || base.Fingerprint != again.Fingerprint {
		t.Fatalf("same config must give the same non-empty fingerprint: %q vs %q", base.Fingerprint, again.Fingerprint)
	}
	if len(base.ActiveSkills) != 0 {
		t.Fatalf("unconfigured plugins must contribute no active skills, got %v", base.ActiveSkills)
	}

	cfg.Supervisor.Closeout.Enabled = true
	cfg.Supervisor.Plugins = map[string]config.SupervisorCustomPlugin{
		"backups": {Enabled: true, Skill: "backups.md"},
	}
	on, err := reg.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if on.Fingerprint == base.Fingerprint {
		t.Fatal("enabling plugins must change the fingerprint")
	}
	for _, want := range []string{"lotan-supervisor-closeout", "backups"} {
		if !slices.Contains(on.ActiveSkills, want) {
			t.Errorf("active skills = %v, want %q", on.ActiveSkills, want)
		}
	}
	var gotCloseout, gotBackups bool
	for _, p := range on.Plugins {
		gotCloseout = gotCloseout || (p.Name == "closeout" && p.Enabled)
		gotBackups = gotBackups || (p.Name == "backups" && p.Enabled)
	}
	if !gotCloseout || !gotBackups {
		t.Errorf("plugins = %+v, want closeout and backups enabled", on.Plugins)
	}

	cfg.Supervisor.Closeout.Enabled = false
	cfg.Supervisor.Plugins["backups"] = config.SupervisorCustomPlugin{}
	off, err := reg.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if off.Fingerprint == on.Fingerprint || len(off.ActiveSkills) != 0 {
		t.Fatalf("disabling plugins must change the fingerprint and drop skills: %+v", off)
	}
}

func TestLivePluginRegistryReportsLoadFailure(t *testing.T) {
	reg := NewLivePluginRegistry(func(context.Context) (config.Config, error) { return config.Config{}, errBoom })
	if _, err := reg.Snapshot(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want the loader's error", err)
	}
}
