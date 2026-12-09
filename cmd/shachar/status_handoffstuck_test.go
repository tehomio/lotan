package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

const (
	notWorkerRemedy = "its agent may still be running; once it has exited, close the pane and the next tick finishes the handoff"
	byHandRemedy    = "the scheduler will not close this pane (never the supervisor's home pane); a person must end the run's agent and resolve the run by hand"
)

func stuckRun(kind string) model.RunState {
	return model.RunState{RunID: "stuck-run", BeadID: "bead-h", Lifecycle: model.LifecycleRunning, PaneID: stringPtr("10"),
		HandoffStuck: true, HandoffStuckKind: kind, HandoffStuckReason: "why", HandoffStuckAt: "2026-01-02T03:04:10Z", Title: "stuck title"}
}

func boardOf(runs ...model.RunState) model.Board {
	m := map[string]model.RunState{}
	for _, r := range runs {
		m[r.RunID] = r
	}
	return model.Board{Runs: m}
}

func TestRenderBoardHandoffStuckSection(t *testing.T) {
	stalled := model.RunState{RunID: "stalled", Lifecycle: model.LifecycleRunning, Stalled: true, StalledReason: "silent"}
	asked := model.RunState{RunID: "asked", Lifecycle: model.LifecycleQueued, Questions: []model.Question{{ID: "q", Text: "qq", Actor: "worker"}}}
	run := stuckRun("not-worker-pane")
	out := renderBoard(boardOf(run, stalled, asked))
	want := fmt.Sprintf("  %s pane=10 kind=not-worker-pane: why \u2014 %s", renderPad("stuck-run", 18), notWorkerRemedy)
	if !strings.Contains(out, "\nhandoff stuck:\n"+want+"\n") {
		t.Fatalf("missing section/line %q in:\n%s", want, out)
	}
	s, h, q := strings.Index(out, "\nstalled:"), strings.Index(out, "\nhandoff stuck:"), strings.Index(out, "\npending questions:")
	if s < 0 || s >= h || h >= q {
		t.Fatalf("section order wrong (%d %d %d):\n%s", s, h, q, out)
	}
}

func TestRenderBoardHandoffStuckByHandRemedy(t *testing.T) {
	for _, kind := range []string{"home-pane", "", "bogus"} {
		out := renderBoard(boardOf(stuckRun(kind)))
		if !strings.Contains(out, byHandRemedy) {
			t.Errorf("kind %q: by-hand remedy missing:\n%s", kind, out)
		}
		if strings.Contains(out, "close the pane") {
			t.Errorf("kind %q: must not advise closing the pane:\n%s", kind, out)
		}
	}
}

func TestRenderBoardHandoffStuckSkipsInactive(t *testing.T) {
	run := stuckRun("home-pane")
	run.Lifecycle = model.LifecycleReleased
	if out := renderBoard(boardOf(run)); strings.Contains(out, "handoff stuck:") {
		t.Fatalf("released run listed:\n%s", out)
	}
}

func TestStatusPayloadStuckHandoffs(t *testing.T) {
	var empty map[string]json.RawMessage
	raw, err := json.Marshal(newStatusPayload(model.Board{}, nil, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &empty); err != nil {
		t.Fatal(err)
	}
	if got := string(empty["stuck_handoffs"]); got != "[]" {
		t.Fatalf("empty stuck_handoffs = %q, want []", got)
	}

	raw, err = json.Marshal(newStatusPayload(boardOf(stuckRun("home-pane")), nil, 0))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Stuck []map[string]any `json:"stuck_handoffs"`
		Runs  []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	wantEntry := map[string]any{"run": "stuck-run", "bead": "bead-h", "pane": "10", "kind": "home-pane", "reason": "why", "since": "2026-01-02T03:04:10Z", "title": "stuck title"}
	if len(doc.Stuck) != 1 || fmt.Sprint(doc.Stuck[0]) != fmt.Sprint(wantEntry) {
		t.Fatalf("stuck_handoffs = %v, want [%v]", doc.Stuck, wantEntry)
	}
	if len(doc.Runs) != 1 || doc.Runs[0]["handoff_stuck"] != true || doc.Runs[0]["handoff_stuck_kind"] != "home-pane" || doc.Runs[0]["handoff_stuck_reason"] != "why" {
		t.Fatalf("run entry = %v", doc.Runs)
	}
}

func TestRenderStatusScrubsHandoffStuckReason(t *testing.T) {
	run := stuckRun("home-pane")
	run.HandoffStuckReason = "safe\x1b]2;forged\areason"
	out := renderStatus(boardOf(run), nil, 0)
	if strings.ContainsAny(out, "\x1b\a") || !strings.Contains(out, "handoff stuck:") {
		t.Fatalf("not scrubbed: %q", out)
	}
}

func TestStatusCLIHandoffStuckLifecycle(t *testing.T) {
	repo := writeTempRepo(t, minimalSchedulerTOML)
	state := filepath.Join(t.TempDir(), "state")
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	now := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	s := store.New(cfg, func() time.Time { now = now.Add(time.Second); return now })
	record := func(event string, data map[string]any) {
		t.Helper()
		if _, err := s.Record("hs-run", event, data, events.ActorScheduler); err != nil {
			t.Fatalf("record %s: %v", event, err)
		}
	}
	record(events.RunClaimed, map[string]any{"bead": "bead-h", "title": "stuck title"})
	record(events.RunSpawned, map[string]any{"pane_id": "10"})
	record(events.RunHandoffStuck, map[string]any{"reason": "why"})

	type doc struct {
		Stuck []map[string]any `json:"stuck_handoffs"`
	}
	read := func() (string, doc) {
		t.Helper()
		human := string(runBoardRead(t, runStatusSubcommand, repo, state, false))
		var d doc
		if err := json.Unmarshal(runBoardRead(t, runStatusSubcommand, repo, state, true), &d); err != nil {
			t.Fatal(err)
		}
		return human, d
	}

	human, d := read()
	// Empty kind renders as "-" and takes the by-hand remedy.
	want := fmt.Sprintf("  %s pane=10 kind=-: why \u2014 %s", renderPad("hs-run", 18), byHandRemedy)
	if !strings.Contains(human, "\nhandoff stuck:\n"+want+"\n") {
		t.Fatalf("missing %q in:\n%s", want, human)
	}
	if len(d.Stuck) != 1 || d.Stuck[0]["run"] != "hs-run" || d.Stuck[0]["kind"] != "" {
		t.Fatalf("stuck_handoffs = %v", d.Stuck)
	}

	record(events.RunHandoffStuck, map[string]any{"kind": "not-worker-pane"})
	human, d = read()
	if len(d.Stuck) != 1 || d.Stuck[0]["kind"] != "not-worker-pane" || !strings.Contains(human, "kind=not-worker-pane") {
		t.Fatalf("kind not surfaced: %v\n%s", d.Stuck, human)
	}

	record(events.RunHandoffUnstuck, map[string]any{})
	human, d = read()
	if d.Stuck == nil || len(d.Stuck) != 0 || strings.Contains(human, "handoff stuck:") {
		t.Fatalf("unstuck not dropped: %v\n%s", d.Stuck, human)
	}
}
