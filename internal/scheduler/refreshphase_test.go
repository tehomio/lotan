package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/refresh"
)

// TestRefreshPhaseAWorkerSyncIsJournalledAndThePaneTold: a targeted sync
// commit on a run's branch is recorded against the run (run.synced) and the
// live pane is told which agent files it now carries — and which pending
// ones were left alone because the agent touched them itself.
// @spec-ref: openspec/specs/lotan/journal/spec.md#Targeted worker sync journals `run.synced`
func TestRefreshPhaseAWorkerSyncIsJournalledAndThePaneTold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		skipped    []string
		wantNotice string
	}{
		{
			name: "nothing skipped",
			wantNotice: "[scheduler] Synced agent files from origin/main (deadbeef): updated .lotan/a.md, AGENTS.md. " +
				"Re-read any updated skills or formulas you rely on.",
		},
		{
			name:    "a path skipped",
			skipped: []string{".lotan/b.md"},
			wantNotice: "[scheduler] Synced agent files from origin/main (deadbeef): updated .lotan/a.md, AGENTS.md; " +
				"skipped .lotan/b.md. Re-read any updated skills or formulas you rely on.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacyRefresh(t, func(refresh.Target) refresh.Outcome {
				return refresh.Outcome{
					Action: refresh.Synced, Detail: "synced 2 agent files", Head: "deadbeef", BaseSHA: "base0",
					UpdatedPaths: []string{".lotan/a.md", "AGENTS.md"}, SkippedPaths: tc.skipped,
				}
			})
			w := newRefreshWorld(t, newWiredGit(), true)
			pane := w.Zellij.AddPane(worldHomeTabID, "tevel-a1")
			aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), pane)

			report := w.tick()

			if got := countActions(report, SyncedKind); got != 1 {
				t.Fatalf("synced actions = %d, want 1; actions = %v", got, report.Actions)
			}
			var synced []events.Event
			for _, record := range w.journal("tevel-a1") {
				if record.Event == events.RunSynced {
					synced = append(synced, record)
				}
			}
			if len(synced) != 1 {
				t.Fatalf("run.synced entries = %d, want 1", len(synced))
			}
			data := synced[0].NormalizedData()
			if data["base"] != "origin/main" || data["base_sha"] != "base0" || data["head"] != "deadbeef" {
				t.Errorf("run.synced data = %v, want base origin/main, base_sha base0, head deadbeef", data)
			}
			if _, has := data["skipped"]; has != (len(tc.skipped) > 0) {
				t.Errorf("run.synced skipped present = %v, want %v: %v", has, len(tc.skipped) > 0, data)
			}
			var told []string
			for _, written := range w.Zellij.Written {
				if written[0] == pane {
					told = append(told, written[1])
				}
			}
			if len(told) != 1 || told[0] != tc.wantNotice {
				t.Errorf("pane told %q, want exactly %q", told, tc.wantNotice)
			}
		})
	}
}

// TestRefreshPhaseAPrimarySyncIsReportedNotJournalled: the primary checkout
// has no run to journal against and no agent to tell.
func TestRefreshPhaseAPrimarySyncIsReportedNotJournalled(t *testing.T) {
	legacyRefresh(t, func(refresh.Target) refresh.Outcome {
		return refresh.Outcome{Action: refresh.Synced, Detail: "fast-forwarded onto origin/main (3 commits)", Head: "deadbeef"}
	})
	w := newRefreshWorld(t, newWiredGit(), false)

	report := w.tick()

	var synced []Action
	for _, action := range report.Actions {
		if action.Kind == SyncedKind {
			synced = append(synced, action)
		}
	}
	if len(synced) != 1 || synced[0].RunID != "" || !strings.Contains(synced[0].Detail, refresh.RepoLabel) {
		t.Errorf("synced actions = %v, want one for %s with no run", synced, refresh.RepoLabel)
	}
	if len(w.Zellij.Written) != 0 {
		t.Errorf("written = %v, want nothing typed for the primary checkout", w.Zellij.Written)
	}
}
