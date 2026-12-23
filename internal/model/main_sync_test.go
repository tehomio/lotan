package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// mainSyncFold replays records on the scheduler journal and returns the folded
// MainSync, which is what Board.MainSync is built from.
func mainSyncFold(t *testing.T, records ...events.Event) *MainSyncState {
	t.Helper()
	return Replay("_scheduler", records).MainSync
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Primary checkout LLM `main-sync` lifecycle journals on `_scheduler`
func TestMainSyncFold(t *testing.T) {
	started := tsEvt(events.MainSyncStarted, events.ActorScheduler, foldTS, d{
		"pane_id": "terminal_9", "head_sha": "H", "base_sha": "B", "base_ref": "origin/main", "reason": "merge conflicts",
	})

	t.Run("nil without main_sync events", func(t *testing.T) {
		if got := mainSyncFold(t, evt(events.WorktreesFetched, d{"domain": "rust"})); got != nil {
			t.Errorf("MainSync = %+v, want nil", got)
		}
	})

	t.Run("started marks the pane active", func(t *testing.T) {
		got := mainSyncFold(t, started)
		want := MainSyncState{
			Active: true, PaneID: "terminal_9", StartedAt: foldTS, HeadSHA: "H", BaseSHA: "B",
			BaseRef: "origin/main", Reason: "merge conflicts", RecentSpawns: []string{foldTS},
		}
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("MainSync = %+v, want %+v", got, want)
		}
	})

	t.Run("completed clears active, backoff, and consecutive failures", func(t *testing.T) {
		failed := evt(events.MainSyncFailed, d{"pane_id": "terminal_9", "head_sha": "H", "base_sha": "B", "reason": "x", "outcome": "failed"})
		completed := evt(events.MainSyncCompleted, d{"pane_id": "terminal_9", "head_sha": "H2", "base_sha": "B", "new_head_sha": "N"})
		got := mainSyncFold(t, started, failed, started, completed)
		if got == nil || got.Active || got.PaneID != "" || got.BackedOffHead != "" || got.BackedOffBase != "" ||
			got.ConsecutiveFailures != 0 || got.LastOutcome != "completed" {
			t.Errorf("MainSync = %+v, want inactive, no backoff, 0 failures, outcome completed", got)
		}
	})

	t.Run("timeout records the backoff pair and increments consecutive failures", func(t *testing.T) {
		got := mainSyncFold(t, started, evt(events.MainSyncFailed, d{
			"pane_id": "terminal_9", "head_sha": "H", "base_sha": "B", "reason": "timed out", "outcome": "timeout",
		}))
		if got == nil || got.Active || got.PaneID != "" || got.BackedOffHead != "H" || got.BackedOffBase != "B" ||
			got.ConsecutiveFailures != 1 || got.LastOutcome != "timeout" || got.LastReason != "timed out" {
			t.Errorf("MainSync = %+v, want inactive, backoff H/B, 1 failure, timeout", got)
		}
	})

	t.Run("a later start keeps the backoff pair until completion", func(t *testing.T) {
		got := mainSyncFold(t, started, evt(events.MainSyncFailed, d{"head_sha": "H", "base_sha": "B", "outcome": "failed"}),
			evt(events.MainSyncStarted, d{"pane_id": "p2", "head_sha": "H3", "base_sha": "B3"}))
		if got == nil || !got.Active || got.PaneID != "p2" || got.BackedOffHead != "H" || got.BackedOffBase != "B" || got.ConsecutiveFailures != 1 {
			t.Errorf("MainSync = %+v, want active p2 with backoff H/B and 1 failure retained", got)
		}
	})

	t.Run("consecutive failures accumulate on the same HEAD and reset when HEAD changes", func(t *testing.T) {
		got := mainSyncFold(t,
			evt(events.MainSyncFailed, d{"head_sha": "H1", "base_sha": "B1", "outcome": "failed"}),
			evt(events.MainSyncFailed, d{"head_sha": "H1", "base_sha": "B2", "outcome": "timeout"}),
		)
		if got == nil || got.BackedOffHead != "H1" || got.ConsecutiveFailures != 2 {
			t.Fatalf("MainSync = %+v, want BackedOffHead H1 and 2 consecutive failures", got)
		}
		got = mainSyncFold(t,
			evt(events.MainSyncFailed, d{"head_sha": "H1", "base_sha": "B1", "outcome": "failed"}),
			evt(events.MainSyncFailed, d{"head_sha": "H1", "base_sha": "B2", "outcome": "timeout"}),
			evt(events.MainSyncFailed, d{"head_sha": "H2", "base_sha": "B3", "outcome": "failed"}),
		)
		if got == nil || got.BackedOffHead != "H2" || got.ConsecutiveFailures != 1 {
			t.Errorf("MainSync = %+v, want BackedOffHead H2 and ConsecutiveFailures reset to 1", got)
		}
	})
}
