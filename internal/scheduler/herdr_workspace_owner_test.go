package scheduler

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
)

const ownerEndpoint = worldMuxEndpoint

const ownerOrphanTitle = "build: tevel-abc12"

// ownerSeed puts an operator-style "Rust" workspace g9 with an orphan pane in
// its Rust-slaves-1 tab, and returns the orphan's pane id.
func ownerSeed(w *world) string {
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g9", Name: "Rust", Position: 9})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g9:t50", Name: "Rust-slaves-1", Position: 2, Group: "g9"})
	return w.Mux.AddPane("g9:t50", ownerOrphanTitle)
}

func ownerAdopted(report TickReport) bool {
	for _, a := range report.Actions {
		if (a.Kind == "adopted" || a.Kind == "adopted-unknown") && a.RunID == "tevel-abc12" {
			return true
		}
	}
	return false
}

func ownerRefusal(paneID, group string) string {
	return fmt.Sprintf(`tevel-abc12: pane %s is in workspace "Rust" (id %s), which no scheduler on this board created; not adopted`,
		paneID, group)
}

// bound is a creation (binding) note's data. String literals, not the
// constants, so a renamed key fails the tests.
func bound(id, label, endpoint string) map[string]any {
	return map[string]any{
		"message":         fmt.Sprintf("created workspace %q (id %s)", label, id),
		"workspace_id":    id,
		"workspace_label": label,
		"herdr_endpoint":  endpoint,
		"herdr_instance":  multiplexer.FakeServerInstance,
	}
}

// revoke is a revocation note's data.
func revoke(id, label, endpoint string) map[string]any {
	return map[string]any{
		"message":              fmt.Sprintf("workspace %q (id %s) is gone", label, id),
		"revoked_workspace_id": id,
		"workspace_label":      label,
		"herdr_endpoint":       endpoint,
		"herdr_instance":       multiplexer.FakeServerInstance,
	}
}

type ownerNote struct {
	data  map[string]any
	actor string // "" means events.ActorScheduler
	event string // "" means events.Note
}

func sched(data map[string]any) ownerNote { return ownerNote{data: data} }

func without(data map[string]any, key string) map[string]any {
	out := map[string]any{}
	for k, v := range data {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func with(data map[string]any, key string, v any) map[string]any {
	out := without(data, key)
	out[key] = v
	return out
}

func revocationNotes(w *world) []events.Event {
	var out []events.Event
	for _, ev := range w.journal(config.SchedulerRunID) {
		if _, ok := ev.Data["revoked_workspace_id"]; ok && ev.Event == events.Note {
			out = append(out, ev)
		}
	}
	return out
}

func TestHerdrHeadlessAdoptionRequiresABoundRecordedWorkspace(t *testing.T) {
	E := ownerEndpoint
	other := "session:other"
	scratch := &multiplexer.GroupInfo{Group: "g7", Name: "Scratch", Position: 12}
	cases := []struct {
		name    string
		notes   []ownerNote
		extra   *multiplexer.GroupInfo
		adopted bool
	}{
		{"no note", nil, nil, false},
		{"bound", []ownerNote{sched(bound("g9", "Rust", E))}, nil, true},
		{"legacy message only", []ownerNote{sched(map[string]any{
			"message": `created workspace "Rust" (id g9)`})}, nil, false},
		{"workspace_id only", []ownerNote{sched(map[string]any{
			"message": `created workspace "Rust" (id g9)`, "workspace_id": "g9"})}, nil, false},
		{"label mismatch", []ownerNote{sched(bound("g9", "Go", E))}, nil, false},
		{"label key missing", []ownerNote{sched(without(bound("g9", "Rust", E), "workspace_label"))}, nil, false},
		{"endpoint mismatch", []ownerNote{sched(bound("g9", "Rust", other))}, nil, false},
		{"endpoint key missing", []ownerNote{sched(without(bound("g9", "Rust", E), "herdr_endpoint"))}, nil, false},
		{"label non-string", []ownerNote{sched(with(bound("g9", "Rust", E), "workspace_label", 7))}, nil, false},
		{"endpoint non-string", []ownerNote{sched(with(bound("g9", "Rust", E), "herdr_endpoint", 7))}, nil, false},
		{"human actor", []ownerNote{{data: bound("g9", "Rust", E), actor: events.ActorHuman}}, nil, false},
		{"non-note scheduler event", []ownerNote{{data: bound("g9", "Rust", E), event: "other"}}, nil, false},
		{"superseded", []ownerNote{sched(bound("g9", "Rust", E)), sched(bound("g7", "Rust", E))}, scratch, false},
		{"reverse order", []ownerNote{sched(bound("g7", "Rust", E)), sched(bound("g9", "Rust", E))}, scratch, true},
		{"revoked", []ownerNote{sched(bound("g9", "Rust", E)), sched(revoke("g9", "Rust", E))}, nil, false},
		{"re-created", []ownerNote{
			sched(bound("g9", "Rust", E)), sched(revoke("g9", "Rust", E)), sched(bound("g9", "Rust", E))}, nil, true},
		{"revocation of other id", []ownerNote{sched(bound("g9", "Rust", E)), sched(revoke("g3", "Rust", E))}, nil, true},
		{"revocation other endpoint", []ownerNote{sched(bound("g9", "Rust", E)), sched(revoke("g9", "Rust", other))}, nil, true},
		{"revocation other label", []ownerNote{sched(bound("g9", "Rust", E)), sched(revoke("g9", "Go", E))}, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newHerdrWorld(t, worldHeadless())
			paneID := ownerSeed(w)
			for _, n := range tc.notes {
				actor := n.actor
				if actor == "" {
					actor = events.ActorScheduler
				}
				event := n.event
				if event == "" {
					event = events.Note
				}
				w.record(config.SchedulerRunID, event, n.data, actor)
			}
			if tc.extra != nil {
				w.Mux.PutGroup(*tc.extra)
			}
			report := w.tickAs(rustContext(), nil)

			if got := ownerAdopted(report); got != tc.adopted {
				t.Errorf("adopted = %v, want %v; actions = %v errors = %q", got, tc.adopted, report.Actions, report.Errors)
			}
			refusal := ownerRefusal(paneID, "g9")
			if !tc.adopted && tc.name == "no note" && !slices.Equal(report.Errors, []string{refusal}) {
				t.Errorf("errors = %q, want exactly [%q]", report.Errors, refusal)
			}
			if has := slices.Contains(report.Errors, refusal); has == tc.adopted {
				t.Errorf("refusal reported = %v, want %v; errors = %q", has, !tc.adopted, report.Errors)
			}
			if !tc.adopted {
				assertNothingAdopted(t, w, report)
			}
			if tc.name == "bound" && len(revocationNotes(w)) != 0 {
				t.Errorf("a live proven workspace was revoked: %v", revocationNotes(w))
			}
		})
	}
}

// assertNothingAdopted fails t unless a refusal left no trace beyond its
// report line: no action (nothing is ready, so any action came from the
// refused pane), no run journal for the orphan's bead, and no run holding a
// slot on the board.
func assertNothingAdopted(t *testing.T, w *world, report TickReport) {
	t.Helper()
	if len(report.Actions) != 0 {
		t.Errorf("a refusal produced actions: %v", report.Actions)
	}
	if len(w.journal("tevel-abc12")) != 0 {
		t.Errorf("a refused pane got a run journal: %v", w.journal("tevel-abc12"))
	}
	if active := loadBoard(t, w.Store).Active(); len(active) != 0 {
		t.Errorf("a refusal consumed a slot: active runs = %v", active)
	}
}

func TestHerdrHeadlessRevokesProofWhenWorkspaceIsGone(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.Beads.ReadyBeads = nil

	report := w.tickAs(rustContext(), nil)
	if len(report.Errors) != 0 {
		t.Fatalf("errors = %q, want none", report.Errors)
	}
	revs := revocationNotes(w)
	if len(revs) != 1 {
		t.Fatalf("revocation notes = %v, want exactly one", revs)
	}
	ev := revs[0]
	wantMsg := `workspace "Rust" (id g5) is gone; its creation note no longer proves ownership`
	if ev.Data["revoked_workspace_id"] != "g5" || ev.Data["workspace_label"] != "Rust" ||
		ev.Data["herdr_endpoint"] != worldMuxEndpoint || ev.Data["herdr_instance"] != multiplexer.FakeServerInstance ||
		ev.Actor != events.ActorScheduler ||
		ev.Data["message"] != wantMsg {
		t.Errorf("revocation = %+v", ev)
	}

	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Rust", Position: 9})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g5:t50", Name: "Rust-slaves-1", Position: 2, Group: "g5"})
	paneID := w.Mux.AddPane("g5:t50", ownerOrphanTitle)
	report = w.tickAs(rustContext(), nil)
	if ownerAdopted(report) {
		t.Errorf("adopted into a reused id: %v", report.Actions)
	}
	if !slices.Contains(report.Errors, ownerRefusal(paneID, "g5")) {
		t.Errorf("errors = %q, want the refusal", report.Errors)
	}
	if n := len(revocationNotes(w)); n != 1 {
		t.Errorf("revocation notes = %d, want still exactly one", n)
	}
}

func TestHerdrHeadlessRevokesGoneProofBesideALabelledWorkspace(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	w.record(config.SchedulerRunID, events.Note, bound("g8", "Rust", ownerEndpoint), events.ActorScheduler)

	report := w.tickAs(rustContext(), nil)

	revs := revocationNotes(w)
	if len(revs) != 1 || revs[0].Data["revoked_workspace_id"] != "g8" {
		t.Errorf("revocation notes = %v, want one for g8", revs)
	}
	if ownerAdopted(report) || !slices.Contains(report.Errors, ownerRefusal(paneID, "g9")) {
		t.Errorf("orphan not refused: actions = %v errors = %q", report.Actions, report.Errors)
	}
}

func TestHerdrHeadlessStillGoneProofIsRevokedOnce(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.Beads.ReadyBeads = nil

	for tick := 1; tick <= 2; tick++ {
		report := w.tickAs(rustContext(), nil)
		if len(report.Errors) != 0 {
			t.Fatalf("tick %d: errors = %q, want none", tick, report.Errors)
		}
		if n := len(revocationNotes(w)); n != 1 {
			t.Fatalf("tick %d: revocation notes = %d, want exactly one: %v", tick, n, revocationNotes(w))
		}
	}
}

// unappendable makes the scheduler journal readable but refuse every further
// append, root-safely: a record at seq math.MaxInt64 leaves journal.Append no
// representable next seq (see journal.nextSeq), while journal.Read still
// returns every record. Permission tricks give no coverage under root, which
// CI runs as.
func unappendable(t *testing.T, w *world) {
	t.Helper()
	path := w.S.Store.JournalPath(config.SchedulerRunID)
	line := fmt.Sprintf(`{"actor":"human","data":{},"event":%q,"run":%q,"seq":%d,"ts":"2026-10-08T01:02:03.456789+00:00"}`+"\n",
		events.Note, config.SchedulerRunID, int64(math.MaxInt64))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.S.Store.Record(config.SchedulerRunID, events.Note, nil, events.ActorScheduler); err == nil {
		t.Fatal("the journal still accepts appends; the fault did not take")
	}
}

func TestHerdrHeadlessRevocationWriteFailureIsReported(t *testing.T) {
	// Called directly, as the unreadable-journal test does, so the failed
	// write is observed at findGroup rather than wherever a whole tick next
	// appends to the same journal.
	for _, tc := range []struct {
		name       string
		seed       bool
		relabel    bool
		wantGroup  multiplexer.GroupID
		wantProven bool
		wantWhy    string
	}{
		{"no workspace", false, false, "", true, "is gone"},
		{"labelled workspace", true, false, "g9", false, "is gone"},
		{"relabelled proof", false, true, "", true, `is now labelled "Scratch"`},
		{"relabelled proof beside a labelled workspace", true, true, "g9", false, `is now labelled "Scratch"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newHerdrWorld(t, worldHeadless())
			if tc.seed {
				ownerSeed(w)
			}
			if tc.relabel {
				w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Scratch", Position: 5})
			}
			w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
			unappendable(t, w)
			wantPrefix := fmt.Sprintf(`could not journal that workspace "Rust" (id g5) %s: `, tc.wantWhy)

			// Twice: nothing persisted, so the next tick reads the same proof
			// and retries the revocation rather than treating it as done.
			for attempt := 1; attempt <= 2; attempt++ {
				var report TickReport
				group, proven := w.S.findGroup(herdrSnapshot(t, w), fakeInstance, nil, "Rust", &report)

				if group != tc.wantGroup || proven != tc.wantProven {
					t.Errorf("attempt %d: findGroup = %q, %v; want %q, %v",
						attempt, group, proven, tc.wantGroup, tc.wantProven)
				}
				if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0], wantPrefix) {
					t.Errorf("attempt %d: errors = %q, want one starting %q", attempt, report.Errors, wantPrefix)
				}
			}
			if revs := revocationNotes(w); len(revs) != 0 {
				t.Errorf("revocation notes = %v, want none written", revs)
			}
			if proof, err := w.S.provenWorkspace("Rust", multiplexer.FakeServerInstance); err != nil || proof != "g5" {
				t.Errorf("provenWorkspace = %q, %v; want the unrevoked g5", proof, err)
			}
		})
	}
}

func TestHerdrHeadlessRevocationCapsTheHerdrLabel(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	long := strings.Repeat("x", 3*revokedLabelMax)
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: long, Position: 5})
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.Beads.ReadyBeads = nil

	report := w.tickAs(rustContext(), nil)
	if len(report.Errors) != 0 {
		t.Fatalf("errors = %q, want none", report.Errors)
	}
	revs := revocationNotes(w)
	if len(revs) != 1 {
		t.Fatalf("revocation notes = %v, want exactly one", revs)
	}
	wantMsg := fmt.Sprintf(`workspace "Rust" (id g5) is now labelled %q; its creation note no longer proves ownership`,
		long[:revokedLabelMax])
	if got := revs[0].Data["message"]; got != wantMsg {
		t.Errorf("message = %q, want %q", got, wantMsg)
	}
}

func TestHerdrHeadlessUnboundSchedulerProvesNothing(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	w.S.MuxEndpoint = ""
	w.record(config.SchedulerRunID, events.Note, bound("g9", "Rust", ""), events.ActorScheduler)

	report := w.tickAs(rustContext(), nil)

	if ownerAdopted(report) || !slices.Contains(report.Errors, ownerRefusal(paneID, "g9")) {
		t.Errorf("unbound scheduler adopted: actions = %v errors = %q", report.Actions, report.Errors)
	}
	if revs := revocationNotes(w); len(revs) != 0 {
		t.Errorf("unbound scheduler wrote revocations: %v", revs)
	}
}

func TestHerdrHeadlessUnreadableJournalFailsClosed(t *testing.T) {
	// Write-only: appends still succeed, reading the journal does not.
	unreadable := func(t *testing.T) *world {
		t.Helper()
		w := newHerdrWorld(t, worldHeadless())
		ownerSeed(w)
		w.record(config.SchedulerRunID, events.Note, bound("g9", "Rust", ownerEndpoint), events.ActorScheduler)
		if err := os.Chmod(w.S.Store.JournalPath(config.SchedulerRunID), 0o200); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a write-only file")
		}
		return w
	}

	// Called directly: a whole tick would stop at the board load, which
	// reads the same journal, before the refusal could be observed.
	t.Run("labelled workspace", func(t *testing.T) {
		w := unreadable(t)
		var report TickReport
		group, proven := w.S.findGroup(herdrSnapshot(t, w), fakeInstance, nil, "Rust", &report)

		if group != "g9" || proven {
			t.Errorf("findGroup = %q, %v; want g9 and not proven", group, proven)
		}
		if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0],
			`could not read the scheduler journal to check who created workspace "Rust" (id g9): `) {
			t.Errorf("errors = %q, want the journal-read report", report.Errors)
		}
	})
	// Through adoptOrphans: the board is loaded before the journal goes
	// unreadable (a tick's own load would fail first), then findGroup's
	// unproven answer must refuse the orphan rather than adopt it.
	t.Run("labelled workspace refuses adoption", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		paneID := ownerSeed(w)
		w.record(config.SchedulerRunID, events.Note, bound("g9", "Rust", ownerEndpoint), events.ActorScheduler)
		board := loadBoard(t, w.Store)
		if err := os.Chmod(w.S.Store.JournalPath(config.SchedulerRunID), 0o200); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a write-only file")
		}
		snapshot := herdrSnapshot(t, w)
		report := TickReport{HomeTab: "Rust", SlavesTab: "Rust-slaves"}
		group, proven := w.S.findGroup(snapshot, fakeInstance, nil, "Rust", &report)
		tabs := w.S.workerTabs(snapshot, group, "Rust-slaves")
		if len(tabs) == 0 {
			t.Fatalf("no worker tabs in %q; the orphan would never be considered", group)
		}

		if err := w.S.adoptOrphans(board, snapshot, tabs, "rust", proven, &report); err != nil {
			t.Fatalf("adoptOrphans: %v", err)
		}

		if ownerAdopted(report) || len(report.Actions) != 0 {
			t.Errorf("adopted with an unreadable journal: actions = %v", report.Actions)
		}
		if !slices.Contains(report.Errors, ownerRefusal(paneID, "g9")) {
			t.Errorf("errors = %q, want the refusal", report.Errors)
		}
	})
	t.Run("no workspace", func(t *testing.T) {
		w := unreadable(t)
		var report TickReport
		group, proven := w.S.findGroup(herdrSnapshot(t, w), fakeInstance, nil, "Go", &report)

		if group != "" || !proven {
			t.Errorf("findGroup = %q, %v; want empty and proven", group, proven)
		}
		if len(report.Errors) != 1 || !strings.HasPrefix(report.Errors[0],
			`could not read the scheduler journal to check workspace "Go": `) {
			t.Errorf("errors = %q, want the journal-read report", report.Errors)
		}
	})
}

// An unproven workspace gates adoption only: a run whose pane vanished is
// still marked lost on the same tick that refuses the orphan beside it.
func TestHerdrHeadlessUnprovenWorkspaceStillMarksGonePanesLost(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.S.ReviveEnabled = false
	w.ready(rustBead()...)
	w.tickAs(rustContext(), nil)
	w.Beads.ReadyBeads = nil
	run := w.run("tevel-r1")
	if run.PaneID == nil {
		t.Fatalf("tevel-r1 was not spawned: %+v", run)
	}
	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	// Unprove the workspace this board created, keep an orphan in its worker
	// tab so the tab survives, then take the run's pane away.
	w.record(config.SchedulerRunID, events.Note, revoke(string(tab.Group), "Rust", ownerEndpoint), events.ActorScheduler)
	orphan := w.Mux.AddPane(tab.TabID, ownerOrphanTitle)
	w.Mux.RemovePane(*run.PaneID)

	report := w.tickAs(rustContext(), nil)

	if !hasAction(report, "lost") || !w.run("tevel-r1").Lost {
		t.Errorf("gone pane not marked lost under an unproven workspace: actions = %v", report.Actions)
	}
	if ownerAdopted(report) || !slices.Contains(report.Errors, ownerRefusal(orphan, string(tab.Group))) {
		t.Errorf("orphan not refused: actions = %v errors = %q", report.Actions, report.Errors)
	}
}

func TestHerdrHeadlessCreatedWorkspaceIsAdoptableNextTick(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.ready(rustBead()...)
	w.tickAs(rustContext(), nil)

	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	wantMsg := fmt.Sprintf("created workspace %q (id %s)", "Rust", tab.Group)
	noted := false
	for _, ev := range w.journal(config.SchedulerRunID) {
		if ev.Event == events.Note && ev.Data["workspace_id"] == string(tab.Group) && ev.Data["message"] == wantMsg &&
			ev.Data["workspace_label"] == "Rust" && ev.Data["herdr_endpoint"] == worldMuxEndpoint &&
			ev.Data["herdr_instance"] == multiplexer.FakeServerInstance && len(ev.Data) == 5 {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("no bound created-workspace note for %q with message %q: %v",
			tab.Group, wantMsg, w.journal(config.SchedulerRunID))
	}

	w.Mux.AddPane(tab.TabID, ownerOrphanTitle)
	w.Beads.ReadyBeads = nil
	fresh := func(endpoint string) *Scheduler {
		return New(Options{
			Config:      w.S.Config,
			Mux:         w.Mux,
			MuxEndpoint: endpoint,
			Beads:       w.Beads,
			Github:      w.Github,
			Store:       w.Store,
			Runner:      w.Runner,
			Clock:       w.S.Clock,
			Sleep:       func(float64) {},
			OpenProcess: terminate.KillOpener(w.Kill.kill),
			// fakeKill models the wrapper; the tie is proven in release_tie_test.go.
			Tied: func(int64, string) bool { return true },
		})
	}
	// A scheduler on another herdr endpoint shares the journal but not the proof.
	w.S = fresh("session:elsewhere")
	report := w.tickAs(rustContext(), nil)
	if ownerAdopted(report) || len(report.Errors) == 0 {
		t.Errorf("adopted through another endpoint's proof; actions = %v errors = %q", report.Actions, report.Errors)
	}
	if len(w.journal("tevel-abc12")) != 0 {
		t.Errorf("a refused pane got a run journal: %v", w.journal("tevel-abc12"))
	}

	// A fresh Scheduler over the same store, mux and endpoint: only the
	// journal can carry the proof across.
	w.S = fresh(worldMuxEndpoint)
	report = w.tickAs(rustContext(), nil)
	if !ownerAdopted(report) {
		t.Errorf("orphan not adopted in the workspace this board created; actions = %v errors = %q",
			report.Actions, report.Errors)
	}
}

// duplicateRust seeds two "Rust" workspaces, g3 (Position 3) and g5
// (Position 5), each with an orphan pane in its Rust-slaves-1 tab, and
// returns the two pane ids (g3's, g5's).
func duplicateRust(w *world) (string, string) {
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g3", Name: "Rust", Position: 3})
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Rust", Position: 5})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g3:t50", Name: "Rust-slaves-1", Position: 2, Group: "g3"})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g5:t50", Name: "Rust-slaves-1", Position: 2, Group: "g5"})
	return w.Mux.AddPane("g3:t50", ownerOrphanTitle), w.Mux.AddPane("g5:t50", ownerOrphanTitle)
}

// R5a: among duplicate labels the proven workspace wins over a lower-positioned
// unproven one, placement goes into it, and adoption runs there.
func TestHerdrDuplicateLabelsPreferTheProvenWorkspace(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	_, provenPane := duplicateRust(w)
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.ready(rustBead()...)

	report := w.tickAs(rustContext(), nil)

	want := []string{`workspace "Rust" is labelled on 2 workspaces; using g5`}
	if !slices.Equal(report.Errors, want) {
		t.Errorf("errors = %q, want %q", report.Errors, want)
	}
	if !ownerAdopted(report) {
		t.Errorf("orphan %s in the proven workspace not adopted; actions = %v", provenPane, report.Actions)
	}
	if len(w.Mux.Spawns) == 0 {
		t.Fatalf("no worker placed; actions = %v", report.Actions)
	}
	for _, spawn := range w.Mux.Spawns {
		if tab, _ := w.Mux.Tab(spawn.TabID); tab.Group != "g5" {
			t.Errorf("worker placed in %q (tab %s), want the proven g5", tab.Group, spawn.TabID)
		}
	}
}

// R5a: with no proven match the lowest position is used for placement, and
// adoption there is still refused.
func TestHerdrDuplicateLabelsWithoutProofKeepLowestPositionAndGateAdoption(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(w *world)
	}{
		{"no binding note", func(*world) {}},
		{"proof for another label", func(w *world) {
			w.record(config.SchedulerRunID, events.Note, bound("g5", "Go", ownerEndpoint), events.ActorScheduler)
		}},
		{"proof revoked", func(w *world) {
			w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
			w.record(config.SchedulerRunID, events.Note, revoke("g5", "Rust", ownerEndpoint), events.ActorScheduler)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newHerdrWorld(t, worldHeadless())
			lowPane, _ := duplicateRust(w)
			tc.seed(w)

			report := w.tickAs(rustContext(), nil)

			want := []string{`workspace "Rust" is labelled on 2 workspaces; using g3`, ownerRefusal(lowPane, "g3")}
			if !slices.Equal(report.Errors, want) {
				t.Errorf("errors = %q, want %q", report.Errors, want)
			}
			if ownerAdopted(report) {
				t.Errorf("adopted into an unproven duplicate: %v", report.Actions)
			}
		})
	}
}

func TestLatestWorkspaceProof(t *testing.T) {
	const E = "session:e"
	note := func(data map[string]any) events.Event {
		return events.Event{Event: events.Note, Actor: events.ActorScheduler, Data: data}
	}
	cases := []struct {
		name    string
		records []events.Event
		want    string
	}{
		{"empty", nil, ""},
		{"non-note event", []events.Event{{Event: "other", Actor: events.ActorScheduler, Data: bound("g1", "Rust", E)}}, ""},
		{"human actor", []events.Event{{Event: events.Note, Actor: events.ActorHuman, Data: bound("g1", "Rust", E)}}, ""},
		{"empty workspace_id", []events.Event{note(bound("", "Rust", E))}, ""},
		{"non-string workspace_id", []events.Event{note(with(bound("g1", "Rust", E), "workspace_id", 7))}, ""},
		{"revocation before creation", []events.Event{note(revoke("g1", "Rust", E)), note(bound("g2", "Rust", E))}, "g2"},
		{"only revocation", []events.Event{note(revoke("g1", "Rust", E))}, ""},
		{"single", []events.Event{note(bound("g1", "Rust", E))}, "g1"},
		{"latest wins", []events.Event{note(bound("g1", "Rust", E)), note(bound("g2", "Rust", E))}, "g2"},
		{"latest wins reversed", []events.Event{note(bound("g2", "Rust", E)), note(bound("g1", "Rust", E))}, "g1"},
		{"revoked", []events.Event{note(bound("g1", "Rust", E)), note(revoke("g1", "Rust", E))}, ""},
		{"revocation of an older id is ignored", []events.Event{
			note(bound("g1", "Rust", E)), note(bound("g2", "Rust", E)), note(revoke("g1", "Rust", E))}, "g2"},
		{"re-created", []events.Event{
			note(bound("g1", "Rust", E)), note(revoke("g1", "Rust", E)), note(bound("g1", "Rust", E))}, "g1"},
		{"other label", []events.Event{note(bound("g1", "Go", E))}, ""},
		{"other endpoint", []events.Event{note(bound("g1", "Rust", "session:x"))}, ""},
		{"other label's note does not supersede", []events.Event{
			note(bound("g1", "Rust", E)), note(bound("g2", "Go", E))}, "g1"},
		{"other endpoint's revocation ignored", []events.Event{
			note(bound("g1", "Rust", E)), note(revoke("g1", "Rust", "session:x"))}, "g1"},
		{"legacy", []events.Event{note(map[string]any{"workspace_id": "g1"})}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := latestWorkspaceProof(tc.records, "Rust", E, multiplexer.FakeServerInstance); got != tc.want {
				t.Errorf("latestWorkspaceProof = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHerdrHeadlessRevokesProofWhenProvenIDIsRelabelled(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Scratch", Position: 5})
	w.Beads.ReadyBeads = nil

	report := w.tickAs(rustContext(), nil)
	if len(report.Errors) != 0 {
		t.Fatalf("errors = %q, want none", report.Errors)
	}
	revs := revocationNotes(w)
	if len(revs) != 1 {
		t.Fatalf("revocation notes = %v, want exactly one", revs)
	}
	ev := revs[0]
	wantMsg := `workspace "Rust" (id g5) is now labelled "Scratch"; its creation note no longer proves ownership`
	if ev.Data["revoked_workspace_id"] != "g5" || ev.Data["workspace_label"] != "Rust" ||
		ev.Data["herdr_endpoint"] != worldMuxEndpoint || ev.Data["herdr_instance"] != multiplexer.FakeServerInstance ||
		ev.Actor != events.ActorScheduler ||
		ev.Data["message"] != wantMsg {
		t.Errorf("revocation = %+v", ev)
	}

	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Rust", Position: 5})
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g5:t50", Name: "Rust-slaves-1", Position: 2, Group: "g5"})
	paneID := w.Mux.AddPane("g5:t50", ownerOrphanTitle)
	report = w.tickAs(rustContext(), nil)
	if ownerAdopted(report) {
		t.Errorf("adopted after relabel and rename back: %v", report.Actions)
	}
	if !slices.Contains(report.Errors, ownerRefusal(paneID, "g5")) {
		t.Errorf("errors = %q, want the refusal", report.Errors)
	}
	if n := len(revocationNotes(w)); n != 1 {
		t.Errorf("revocation notes = %d, want still exactly one", n)
	}
}

func TestHerdrHeadlessRelabelledProofBesideALabelledWorkspace(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Scratch", Position: 5})
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)

	report := w.tickAs(rustContext(), nil)

	revs := revocationNotes(w)
	if len(revs) != 1 || revs[0].Data["revoked_workspace_id"] != "g5" ||
		!strings.Contains(fmt.Sprint(revs[0].Data["message"]), `is now labelled "Scratch"`) {
		t.Errorf("revocation notes = %v, want one for g5", revs)
	}
	if ownerAdopted(report) || !slices.Contains(report.Errors, ownerRefusal(paneID, "g9")) {
		t.Errorf("orphan not refused: actions = %v errors = %q", report.Actions, report.Errors)
	}
}

func TestHerdrHeadlessProofSurvivesMarkersCaseAndSpace(t *testing.T) {
	probe := newHerdrWorld(t, worldHeadless())
	names := []string{"Rust " + probe.S.Config.Zellij.BlockedMarker, "  rust ", "RUST"}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			w := newHerdrWorld(t, worldHeadless())
			ownerSeed(w)
			w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g9", Name: name, Position: 9})
			w.record(config.SchedulerRunID, events.Note, bound("g9", "Rust", ownerEndpoint), events.ActorScheduler)

			report := w.tickAs(rustContext(), nil)

			if !ownerAdopted(report) {
				t.Errorf("not adopted: actions = %v errors = %q", report.Actions, report.Errors)
			}
			if revs := revocationNotes(w); len(revs) != 0 {
				t.Errorf("revocation notes = %v, want none", revs)
			}
		})
	}
}
