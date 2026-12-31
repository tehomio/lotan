package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/worker"
)

// acpLivePID is the pid an ACP marker names in these tests; stubAlive
// decides whether the stubbed process table holds it.
const acpLivePID = 777001

// stubACPAlive makes acpPIDAlive answer alive for acpLivePID only (or for no
// pid when alive is false), restored when the test ends.
func stubACPAlive(t *testing.T, alive bool) {
	t.Helper()
	previous := acpPIDAlive
	acpPIDAlive = func(pid int) bool { return alive && pid == acpLivePID }
	t.Cleanup(func() { acpPIDAlive = previous })
}

// writeACPMarker writes the worker-acp.json an ACP worker session leaves in
// runDir.
func writeACPMarker(t *testing.T, runDir, spawn string) {
	t.Helper()
	if err := worker.WriteACPMarker(runDir, worker.ACPMarker{PID: acpLivePID, Spawn: spawn, Harness: "agy"}); err != nil {
		t.Fatalf("write ACP marker: %v", err)
	}
}

// claimSteers claims every steer file in runDir the way lotan worker does.
func claimSteers(t *testing.T, runDir string) []worker.SteerMessage {
	t.Helper()
	claimed, err := worker.ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatalf("claim steer files: %v", err)
	}
	var out []worker.SteerMessage
	for _, c := range claimed {
		if c.Err != nil {
			t.Fatalf("steer file %s is invalid: %v", c.ID, c.Err)
		}
		out = append(out, c.Message)
		c.Remove()
	}
	return out
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestBriefSteersALiveACPWorkerAndTypesIntoEveryOtherPane(t *testing.T) {
	cases := []struct {
		name        string
		marker      bool
		spawn       string
		alive       bool
		wantSteered bool
	}{
		{name: "live ACP worker for this spawn", marker: true, spawn: "tok-1", alive: true, wantSteered: true},
		{name: "marker of an older spawn", marker: true, spawn: "tok-0", alive: true},
		{name: "marker of a dead worker", marker: true, spawn: "tok-1", alive: false},
		{name: "no marker", alive: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubACPAlive(t, tc.alive)
			s, st, zf, _, _, _ := newWatchScheduler(t)
			s.SourceFingerprint = "src-v2"
			tabID, _ := zf.NewTab("rust-slaves", "")
			paneID := zf.AddPane(tabID, "tevel-a1")
			mustRecord(t, st, "tevel-a1", events.RunClaimed, map[string]any{"bead": "tevel-a1"}, events.ActorScheduler)
			mustRecord(t, st, "tevel-a1", events.RunSpawned,
				map[string]any{"pane_id": paneID, "tab_id": tabID, "spawn": "tok-1"}, events.ActorScheduler)
			seedWorkerStarted(t, st, "tevel-a1")
			runDir := s.Config.RunDir("tevel-a1")
			if tc.marker {
				writeACPMarker(t, runDir, tc.spawn)
			}

			if err := s.briefStalePanes(loadBoard(t, st), &TickReport{}); err != nil {
				t.Fatalf("briefStalePanes: %v", err)
			}

			steers := claimSteers(t, runDir)
			if tc.wantSteered {
				if len(steers) != 1 || steers[0].Kind != steerKindBrief || steers[0].Text != config.ReloadNotice {
					t.Errorf("steer files = %+v, want one brief", steers)
				}
				if len(zf.Written) != 0 {
					t.Errorf("typed into the pane %v, want nothing typed into an ACP worker", zf.Written)
				}
			} else if len(steers) != 0 || len(zf.Written) != 1 {
				t.Errorf("steer files = %+v, typed = %v; want the brief typed into the pane only", steers, zf.Written)
			}
			if run := loadBoard(t, st).Runs["tevel-a1"]; run.BriefedFingerprint != "src-v2" {
				t.Errorf("briefed fingerprint = %q, want the brief journalled either way", run.BriefedFingerprint)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestRebaseNoticeSteersALiveACPWorker(t *testing.T) {
	stubACPAlive(t, true)
	git := newWiredGit()
	legacyRefresh(t, legacyRebased(1))
	w := newRefreshWorld(t, git, true)
	pane := w.Zellij.AddPane(worldHomeTabID, "tevel-a1")
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), pane)
	runDir := w.S.Config.RunDir("tevel-a1")
	writeACPMarker(t, runDir, "") // a run with no spawn token takes the live marker of any spawn

	w.tick()

	steers := claimSteers(t, runDir)
	if len(steers) != 1 || steers[0].Kind != steerKindRefresh || !strings.Contains(steers[0].Text, "rebased onto origin/main") {
		t.Errorf("steer files = %+v, want the rebase notice", steers)
	}
	for _, written := range w.Zellij.Written {
		if written[0] == pane {
			t.Errorf("typed %q into the ACP worker's pane", written[1])
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestReviewFeedbackSteersALiveACPWorker(t *testing.T) {
	stubACPAlive(t, true)
	w, fg, _ := loopWorld(t, "auto", 2)
	runDir := w.S.Config.RunDir("tevel-a1")
	writeACPMarker(t, runDir, w.run("tevel-a1").SpawnToken)
	written := len(w.Zellij.Written)
	fg.Feedback[531] = []forge.ReviewComment{feedbackAt(0, "alice", "please fix")}

	w.tick()

	dispatched := eventsNamed(w.journal("tevel-a1"), events.RunPRFeedbackDispatched)
	if len(dispatched) != 1 {
		t.Fatalf("run.pr_feedback_dispatched = %d, want 1", len(dispatched))
	}
	file, _ := dispatched[0].Data[events.RunPRFeedbackFileKey].(string)
	steers := claimSteers(t, runDir)
	if len(steers) != 1 || steers[0].Kind != steerKindReview || !strings.Contains(steers[0].Text, file) {
		t.Errorf("steer files = %+v, want one review brief naming %s", steers, file)
	}
	if got := w.Zellij.Written[written:]; len(got) != 0 {
		t.Errorf("typed %v into the pane, want nothing typed into an ACP worker", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestHandoffRequestSteersALiveACPWorker(t *testing.T) {
	stubACPAlive(t, true)
	w, led, pane := throttledWorld(t)
	runDir := w.S.Config.RunDir(headlessBead)
	writeACPMarker(t, runDir, w.run(headlessBead).SpawnToken)
	ctx := throttleCtx(ThrottleOrders{Level: "80%", Pct: 83, GraceSeconds: 120,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}})

	report := w.tickAs(ctx, nil)

	want := HandoffNotice(83, "80%", headlessBead, 120)
	steers := claimSteers(t, runDir)
	if len(steers) != 1 || steers[0].Kind != steerKindHandoff || steers[0].Text != want {
		t.Errorf("steer files = %+v, want the handoff notice %q", steers, want)
	}
	for _, wr := range w.Zellij.Written {
		if wr[0] == pane {
			t.Errorf("typed %q into the ACP worker's pane", wr[1])
		}
	}
	if brief := findEvent(w.journal(headlessBead), events.RunBriefed); brief == nil || brief.Data["text"] != want {
		t.Errorf("run.briefed = %+v, want the handoff journalled", brief)
	}
	if len(led.requested) != 1 || countKind(report, HandoffRequestedKind) != 1 {
		t.Errorf("requested = %v, actions = %v; want the handoff requested", led.requested, report.Actions)
	}
}
