package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/zellij"
)

func TestRefreshHoldRealTick(t *testing.T) {
	isolateEnvironment(t)
	root := t.TempDir()
	wt := filepath.Join(t.TempDir(), "run")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git("init", "-b", "main")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "watched"), []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "watched")
	git("commit", "-m", "base")
	git("remote", "add", "origin", root)
	git("config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
	git("worktree", "add", "-b", "sched/a1", wt)
	if err := os.WriteFile(filepath.Join(root, "watched"), []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "watched")
	git("commit", "-m", "advance")
	before := git("-C", wt, "rev-parse", "HEAD")
	opts := options{repo: root, stateDir: t.TempDir()}
	cfg := config.DefaultConfig(root)
	cfg.StateDir = opts.stateDir
	cfg.Selection.Mode = config.SelectionModeDrains
	cfg.Selection.Domain = ""
	cfg.Selection.RequireDomain = false
	cfg.Worktree.Enabled = true
	cfg.Worktree.BaseRef = "origin/main"
	cfg.Refresh.Enabled = true
	cfg.Refresh.IncludeRepoRoot = false
	cfg.Refresh.Paths = []string{"watched"}
	cfg.Refresh.IntervalSeconds = 1
	cfg.Tracker.CommitIntervalSeconds = 0
	st := store.New(cfg, nil)
	for _, e := range []struct {
		name string
		data map[string]any
	}{{events.RunClaimed, map[string]any{"bead": "tevel-a1"}}, {events.RunWorktreeReady, map[string]any{"path": wt, "branch": "sched/a1"}}} {
		if _, err := st.Record("tevel-a1", e.name, e.data, events.ActorScheduler); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	s := scheduler.New(scheduler.Options{Config: cfg, Mux: zellij.Adapt(zellij.NewFake()), Beads: beads.NewFake(), Github: github.NewFake(), Store: st, Sleep: func(float64) {}, Clock: func() time.Time { return now }})
	var out, stderr bytes.Buffer
	t.Setenv(worker.EnvRun, "tevel-a1")
	if code := runRefreshHoldSubcommand(nil, opts, &out, &stderr); code != 0 {
		t.Fatalf("set %d: %s", code, stderr.String())
	}
	budget := 0
	report, err := s.Tick(nil, &budget)
	if err != nil {
		t.Fatal(err)
	}
	if got := git("-C", wt, "rev-parse", "HEAD"); got != before {
		t.Fatalf("held HEAD moved %s -> %s", before, got)
	}
	if !strings.Contains(fmt.Sprint(report.Actions), "refresh hold") {
		t.Fatalf("no hold skip: %+v errors=%v", report.Actions, report.Errors)
	}
	t.Setenv(worker.EnvRun, "")
	if code := runRefreshHoldSubcommand([]string{"--clear", "--run", "tevel-a1", "--reason", "reviewed"}, opts, &out, &stderr); code != 0 {
		t.Fatalf("clear %d: %s", code, stderr.String())
	}
	now = now.Add(time.Hour)
	report, err = s.Tick(nil, &budget)
	if err != nil {
		t.Fatal(err)
	}
	if got := git("-C", wt, "rev-parse", "HEAD"); got == before {
		t.Fatalf("released HEAD did not move: actions=%v errors=%v", report.Actions, report.Errors)
	}
}
