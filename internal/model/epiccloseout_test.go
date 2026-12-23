package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

const (
	closeoutT1 = "2026-07-28T12:00:00Z"
	closeoutT2 = "2026-07-28T12:05:00Z"
	closeoutT3 = "2026-07-28T12:10:00Z"
)

func closeoutUpdated(ts string, data d) events.Event {
	return tsEvt(events.EpicCloseoutUpdated, events.ActorScheduler, ts, data)
}

func closeoutAlerted(ts, epic, updatedAt string) events.Event {
	return tsEvt(events.EpicCloseoutAlerted, events.ActorScheduler, ts,
		d{"epic": epic, "updated_at": updatedAt, "channel": "home_pane"})
}

func closeoutOf(t *testing.T, records ...events.Event) EpicCloseout {
	t.Helper()
	state := Replay("_scheduler", records)
	if len(state.EpicCloseouts) != 1 {
		t.Fatalf("EpicCloseouts = %+v, want exactly one", state.EpicCloseouts)
	}
	return state.EpicCloseouts[0]
}

// TestSameStageUpdatesKeepStartedAtAndATransitionRestartsIt: StartedAt is the
// stage clock timeout_minutes reads, so it must survive same-stage updates.
func TestSameStageUpdatesKeepStartedAtAndATransitionRestartsIt(t *testing.T) {
	got := closeoutOf(t,
		closeoutUpdated(closeoutT1, d{"epic": "E", "stage": "awaiting-release", "release_run_id": "100"}),
		closeoutUpdated(closeoutT2, d{"epic": "E", "stage": "awaiting-release", "release_run_id": "101"}),
	)
	want := EpicCloseout{
		Epic: "E", Stage: CloseoutAwaitingRelease, ReleaseRunID: "101",
		StartedAt: closeoutT1, UpdatedAt: closeoutT2,
	}
	if got != want {
		t.Errorf("closeout = %+v, want %+v", got, want)
	}

	got = closeoutOf(t,
		closeoutUpdated(closeoutT1, d{"epic": "E", "stage": "pr-open", "pr_number": 4}),
		closeoutUpdated(closeoutT2, d{
			"epic": "E", "stage": "awaiting-release-pr", "pr_number": 4, "merge_sha": "abc",
			"release_mode": "release-please", "release_pr_merge": "auto",
		}),
	)
	if got.StartedAt != closeoutT2 || got.UpdatedAt != closeoutT2 || got.MergeSHA != "abc" || got.PRNumber != 4 {
		t.Errorf("after a stage change closeout = %+v, want StartedAt %s and the new fields", got, closeoutT2)
	}
}

func TestClearRemovesTheCloseoutAndLeavesOthers(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		closeoutUpdated(closeoutT1, d{"epic": "A", "stage": "pr-open"}),
		closeoutUpdated(closeoutT1, d{"epic": "B", "stage": "pr-open"}),
		tsEvt(events.EpicCloseoutCleared, events.ActorScheduler, closeoutT2, d{"epic": "A", "reason": "closed"}),
		tsEvt(events.EpicCloseoutCleared, events.ActorScheduler, closeoutT2, d{"epic": "nobody", "reason": "closed"}),
	})
	if len(state.EpicCloseouts) != 1 || state.EpicCloseouts[0].Epic != "B" {
		t.Errorf("EpicCloseouts = %+v, want only B", state.EpicCloseouts)
	}
}

func TestMalformedCloseoutUpdatesFoldNothing(t *testing.T) {
	state := Replay("_scheduler", []events.Event{
		closeoutUpdated(closeoutT1, d{"stage": "pr-open"}),
		closeoutUpdated(closeoutT1, d{"epic": "E", "stage": "bogus"}),
		closeoutUpdated(closeoutT1, d{"epic": "E"}),
	})
	if state.EpicCloseouts != nil {
		t.Errorf("EpicCloseouts = %+v, want none", state.EpicCloseouts)
	}
}

// TestAlertIsPendingOncePerEpisode walks the alert lifecycle: a failure is
// pending, alerting it settles it (also across a CI-only update), and a fresh
// failure episode is pending again.
//
// @spec-ref: openspec/specs/lotan/journal/spec.md#Epic closeout alert deduplication event
func TestAlertIsPendingOncePerEpisode(t *testing.T) {
	failed := d{"epic": "E", "stage": "release-failed", "release_run_id": "101", "detail": "boom"}
	if got := closeoutOf(t, closeoutUpdated(closeoutT1, failed)); !got.CloseoutAlertPending() {
		t.Errorf("fresh release-failed: pending = false, want true")
	}

	alerted := []events.Event{
		closeoutUpdated(closeoutT1, failed),
		closeoutAlerted(closeoutT1, "E", closeoutT1),
	}
	if got := closeoutOf(t, alerted...); got.CloseoutAlertPending() || got.AlertedAt != closeoutT1 {
		t.Errorf("alerted: %+v, want settled with AlertedAt %s", got, closeoutT1)
	}

	// A record naming another episode's updated_at folds nothing.
	stale := append(append([]events.Event{}, alerted[0]), closeoutAlerted(closeoutT2, "E", closeoutT3))
	if got := closeoutOf(t, stale...); !got.CloseoutAlertPending() || got.AlertedAt != "" {
		t.Errorf("alert for a foreign updated_at settled the episode: %+v", got)
	}

	same := append(append([]events.Event{}, alerted...), closeoutUpdated(closeoutT2, failed))
	if got := closeoutOf(t, same...); got.CloseoutAlertPending() {
		t.Errorf("a same-episode update re-opened the alert: %+v", got)
	}

	next := d{"epic": "E", "stage": "release-failed", "release_run_id": "202", "detail": "boom"}
	again := append(append([]events.Event{}, alerted...), closeoutUpdated(closeoutT2, next))
	if got := closeoutOf(t, again...); !got.CloseoutAlertPending() || got.AlertedAt != "" {
		t.Errorf("a new failure episode: %+v, want pending with AlertedAt cleared", got)
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Epic closeout alert deduplication event
func TestOnlyFailedOrHumanGatedCloseoutsAlert(t *testing.T) {
	for name, tc := range map[string]struct {
		data d
		want bool
	}{
		"pr-open":                {d{"stage": "pr-open"}, false},
		"acceptance-queued":      {d{"stage": "acceptance-queued", "acceptance_status": "pending", "acceptance_head_sha": "abc123"}, false},
		"acceptance-running":     {d{"stage": "acceptance-running", "acceptance_status": "running", "acceptance_head_sha": "abc123", "acceptance_round": 1}, false},
		"acceptance-remediating": {d{"stage": "acceptance-remediating", "acceptance_status": "remediating", "acceptance_round": 1}, false},
		"acceptance-escalated":   {d{"stage": "acceptance-escalated", "acceptance_status": "escalated", "acceptance_head_sha": "abc123", "acceptance_round": 2}, true},
		"awaiting-release":       {d{"stage": "awaiting-release"}, false},
		"post-merge":             {d{"stage": "post-merge"}, false},
		"human release PR":       {d{"stage": "awaiting-release-pr", "release_pr_merge": "human", "release_pr_number": 9}, true},
		"auto release PR":        {d{"stage": "awaiting-release-pr", "release_pr_merge": "auto", "release_pr_number": 9}, false},
		"human, no release PR":   {d{"stage": "awaiting-release-pr", "release_pr_merge": "human"}, false},
	} {
		tc.data["epic"] = "E"
		if got := closeoutOf(t, closeoutUpdated(closeoutT1, tc.data)).CloseoutAlertPending(); got != tc.want {
			t.Errorf("%s: CloseoutAlertPending = %v, want %v", name, got, tc.want)
		}
	}
}

func TestAcceptanceCloseoutFieldsAndEscalationEpisode(t *testing.T) {
	first := d{
		"epic": "E", "stage": "acceptance-escalated",
		"acceptance_status": "escalated", "acceptance_head_sha": "sha1",
		"acceptance_round": 2, "detail": "cap exhausted",
	}
	got := closeoutOf(t, closeoutUpdated(closeoutT1, first))
	if got.Stage != CloseoutAcceptanceEscalated || got.AcceptanceStatus != "escalated" ||
		got.AcceptanceHeadSHA != "sha1" || got.AcceptanceRound != 2 || !got.CloseoutAlertPending() {
		t.Fatalf("unexpected acceptance closeout: %+v", got)
	}

	alerted := []events.Event{
		closeoutUpdated(closeoutT1, first),
		closeoutAlerted(closeoutT1, "E", closeoutT1),
	}
	if got := closeoutOf(t, append(alerted, closeoutUpdated(closeoutT2, first))...); got.CloseoutAlertPending() {
		t.Errorf("same-episode acceptance escalation re-opened alert: %+v", got)
	}

	nextSHA := d{
		"epic": "E", "stage": "acceptance-escalated",
		"acceptance_status": "escalated", "acceptance_head_sha": "sha2",
		"acceptance_round": 2, "detail": "cap exhausted",
	}
	if got := closeoutOf(t, append(alerted, closeoutUpdated(closeoutT2, nextSHA))...); !got.CloseoutAlertPending() || got.AlertedAt != "" {
		t.Errorf("new head_sha escalation should alert again: %+v", got)
	}
}
