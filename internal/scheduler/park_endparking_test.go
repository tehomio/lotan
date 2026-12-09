// The journal-write failure branch of EndParking (the label is already off the bead, then
// run.unparked cannot be recorded) through the scheduler's two callers, and the other archiveRun
// callers (dead-worker release, forced throttle handoff) over a flagged run.
package scheduler

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// unparkBreakingBeads removes the label like the fake and then makes the run's journal
// unwritable (a directory where the file was), so the Store.Record that follows fails. Root-proof:
// opening a directory for append fails for every uid.
type unparkBreakingBeads struct {
	beads.Client
	journalPath string
}

func (b unparkBreakingBeads) RemoveLabel(id, label string) error {
	if err := b.Client.RemoveLabel(id, label); err != nil {
		return err
	}
	if err := os.Remove(b.journalPath); err != nil {
		return err
	}
	return os.Mkdir(b.journalPath, 0o755)
}

// flaggedParkedWorld parks tevel-a1 (label added, pane culled, run lost) and then makes the
// journal break as soon as the label comes off.
func flaggedParkedWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick()
	if got := w.run("tevel-a1"); !got.ParkFlagged || got.ParkLabel != ParkLabel {
		t.Fatalf("fixture: run park state = flagged %v label %q", got.ParkFlagged, got.ParkLabel)
	}
	w.S.Beads = unparkBreakingBeads{Client: w.Beads, journalPath: w.Store.JournalPath("tevel-a1")}
	return w
}

// archiveRun returns EndParking's journal failure and leaves the run on the board.
func TestParkArchiveRunReturnsTheUnparkedJournalFailureAndKeepsTheRun(t *testing.T) {
	w := flaggedParkedWorld(t)

	path, err := w.S.archiveRun("tevel-a1", &TickReport{}, nil)

	if err == nil {
		t.Fatalf("archiveRun = %q, nil; want the run.unparked write failure", path)
	}
	// It is EndParking's own failure, not a later step's: the write that broke is run.unparked.
	if !strings.Contains(err.Error(), events.RunUnparked) {
		t.Errorf("err = %v, want it to name %s", err, events.RunUnparked)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want the label already off (the failing step is the journal)", got)
	}
	if _, statErr := os.Stat(w.S.Config.RunDir("tevel-a1")); statErr != nil {
		t.Errorf("run dir gone after a failed archive: %v", statErr)
	}
	if entries, _ := os.ReadDir(w.S.Config.ArchiveDir()); len(entries) != 0 {
		t.Errorf("archive dir = %v, want nothing archived", entries)
	}
}

// unflagParked returns it too (the next tick retries; the label is already off).
func TestParkUnflagParkedReturnsTheUnparkedJournalFailure(t *testing.T) {
	w := flaggedParkedWorld(t)
	run := w.run("tevel-a1")
	pane := "terminal_1"
	run.PaneID = &pane

	report := &TickReport{}
	if err := w.S.unflagParked(run, report); err == nil {
		t.Fatal("unflagParked returned nil, want the run.unparked write failure")
	}
	if hasAction(*report, "unparked") {
		t.Errorf("reported unparked despite the failure: %v", report.Actions)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want [%s]", got, ParkLabel)
	}
}

// assertUnparkedBeforeArchived: the flagged run was archived with its label removed and
// run.unparked journaled ahead of run.archived.
func assertUnparkedBeforeArchived(t *testing.T, w *world, runID string) {
	t.Helper()
	if got := w.Beads.LabelsRemoved[runID]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want [%s]", got, ParkLabel)
	}
	records := archivedJournal(t, w, runID)
	unparked, archived := eventIndex(records, events.RunUnparked), eventIndex(records, events.RunArchived)
	if unparked < 0 || archived < 0 || unparked > archived {
		t.Errorf("archived journal: %s at %d, %s at %d; want unparked first", events.RunUnparked, unparked, events.RunArchived, archived)
	}
}

// failFirstRemoveBeads refuses the first RemoveLabel and delegates every later one.
type failFirstRemoveBeads struct {
	beads.Client
	calls *int
}

func (b failFirstRemoveBeads) RemoveLabel(id, label string) error {
	*b.calls++
	if *b.calls == 1 {
		return errBd
	}
	return b.Client.RemoveLabel(id, label)
}

// A dead-worker release archives the run through archiveRun, which ends a flagged run's parking
// episode. The flag is recorded directly: a run flagged for a block that has since cleared, whose
// pane survived, then lost its worker. The pane survived, so parkRuns tries to unflag it first in
// the same tick; that removal is refused (the run stays flagged), which leaves the dead-worker
// release as the only thing that can end the episode before the journal moves.
func TestParkDeadWorkerReleaseOfAFlaggedRunRemovesTheLabel(t *testing.T) {
	w := newWorld(t)
	calls := 0
	w.S.Beads = failFirstRemoveBeads{Client: w.Beads, calls: &calls}
	parkRun(t, w)
	w.record("tevel-a1", events.RunParked, map[string]any{"label": ParkLabel, "reason": "blocked"}, events.ActorScheduler)
	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	if run := w.run("tevel-a1"); !run.ParkFlagged || !run.WorkerExited() || DeadWorkerExempt(run) != "" {
		t.Fatalf("fixture: flagged=%v exited=%v exempt=%q", run.ParkFlagged, run.WorkerExited(), DeadWorkerExempt(run))
	}
	w.advance(10 * time.Minute)

	report := w.tick()

	if !hasAction(report, "released-dead-worker") {
		t.Fatalf("the dead worker was not released: %v %v", report.Actions, report.Errors)
	}
	if calls != 2 {
		t.Errorf("RemoveLabel calls = %d, want 2 (the refused unflag, then the archive's)", calls)
	}
	if !reportHasError(report, "could not remove the "+ParkLabel+" label after it resumed") {
		t.Errorf("the unflag was not refused first: %v", report.Errors)
	}
	assertUnparkedBeforeArchived(t, w, "tevel-a1")
}

// A forced usage-throttle handoff of a flagged run whose block cleared but which was not yet
// revived (so still lost, still flagged) archives it through archiveRun too.
func TestParkForcedThrottleHandoffOfAFlaggedRunRemovesTheLabel(t *testing.T) {
	w, led, pane := throttledWorld(t)
	cullParked(t, w, pane, parkStates["blocked"])
	w.tickAs(headlessContext(), nil) // lost
	w.record(headlessBead, events.RunUnblocked, map[string]any{"reason": ""}, events.ActorWorker)
	if run := w.run(headlessBead); !run.Lost || !run.ParkFlagged || run.Blocked || run.Exhausted {
		t.Fatalf("fixture: lost=%v flagged=%v blocked=%v exhausted=%v", run.Lost, run.ParkFlagged, run.Blocked, run.Exhausted)
	}

	report := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 120, Halted: true,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)

	if len(led.forced) != 1 || countKind(report, HandoffForcedKind) != 1 {
		t.Fatalf("handoff not forced: forced=%v actions=%v errors=%v", led.forced, report.Actions, report.Errors)
	}
	assertUnparkedBeforeArchived(t, w, headlessBead)
}

// clockAdvancingBeads runs advance when a label is removed.
type clockAdvancingBeads struct {
	beads.Client
	advance func()
}

func (b clockAdvancingBeads) RemoveLabel(id, label string) error {
	b.advance()
	return b.Client.RemoveLabel(id, label)
}

// archiveRun summarises the run AFTER ending its parking episode: the reload picks up the
// run.unparked it just journaled, so the archived summary's last event is that one.
func TestParkArchivedSummaryReflectsTheUnparkedEvent(t *testing.T) {
	w := newWorld(t)
	parkThenClose(t, w)
	// reap journals run.reaped in the same tick, so move the store clock when the label comes off:
	// run.unparked then lands strictly after every event before it.
	w.S.Beads = clockAdvancingBeads{Client: w.Beads, advance: func() { w.advanceBoth(time.Hour) }}

	if report := w.tick(); !hasAction(report, "archived") {
		t.Fatalf("fixture: not reaped: %v %v", report.Actions, report.Errors)
	}

	records := archivedJournal(t, w, "tevel-a1")
	i := eventIndex(records, events.RunUnparked)
	if i < 0 {
		t.Fatal("fixture: no run.unparked in the archived journal")
	}
	entries, _ := os.ReadDir(w.S.Config.ArchiveDir())
	body, err := os.ReadFile(w.S.Config.ArchiveDir() + "/" + entries[0].Name() + "/" + archive.SummaryFilename)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"last_event_ts": "` + records[i].TS + `"`; !strings.Contains(string(body), want) {
		t.Errorf("summary = %s, want it to carry %s (the reload after endParking)", body, want)
	}
}

// firstRemoveBreaksJournalBeads: the first RemoveLabel delegates and then swaps the journal for a
// directory (the run.unparked write fails); later calls just delegate.
type firstRemoveBreaksJournalBeads struct {
	beads.Client
	journalPath string
	saved       *[]byte
	calls       *int
}

func (b firstRemoveBreaksJournalBeads) RemoveLabel(id, label string) error {
	if err := b.Client.RemoveLabel(id, label); err != nil {
		return err
	}
	*b.calls++
	if *b.calls > 1 {
		return nil
	}
	data, err := os.ReadFile(b.journalPath)
	if err != nil {
		return err
	}
	*b.saved = data
	if err := os.Remove(b.journalPath); err != nil {
		return err
	}
	return os.Mkdir(b.journalPath, 0o755)
}

// RemoveLabel succeeded, run.unparked failed; the next attempt re-removes the now-absent label and
// journals run.unparked once. The fake (beads.Fake.RemoveLabel) accepts removing an absent label by
// construction, so this proves the retry path given bd's documented exit 0 for that case
// (beads.CLI.RemoveLabel, bd 1.2.2), not bd's behaviour itself.
func TestParkUnparkedJournalFailureRetriesTheRemovalAgainstATolerantFake(t *testing.T) {
	w := flaggedParkedWorld(t)
	var saved []byte
	calls := 0
	path := w.Store.JournalPath("tevel-a1")
	w.S.Beads = firstRemoveBreaksJournalBeads{Client: w.Beads, journalPath: path, saved: &saved, calls: &calls}
	run := w.run("tevel-a1")
	pane := "terminal_1"
	run.PaneID = &pane

	if err := w.S.unflagParked(run, &TickReport{}); err == nil {
		t.Fatal("unflagParked returned nil, want the run.unparked write failure")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	run = w.run("tevel-a1")
	if !run.ParkFlagged {
		t.Fatal("run no longer flagged after the failed journal write")
	}
	run.PaneID = &pane

	report := &TickReport{}
	if err := w.S.unflagParked(run, report); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel, ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want the removal retried", got)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunUnparked); n != 1 {
		t.Errorf("run.unparked count = %d, want 1", n)
	}
	if w.run("tevel-a1").ParkFlagged {
		t.Error("run still flagged")
	}
}

// A run whose label add bd always refused is reaped: the removal still runs (bd may have added the
// label before a crash) but nothing claims a removal.
func TestParkReapOfAPendingNeverAddedLabelUnparksWithoutClaimingARemoval(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.Beads.LabelError = errBd
	w.tick()
	if run := w.run("tevel-a1"); !run.ParkLabelPending {
		t.Fatal("fixture: the label is not pending")
	}
	w.Beads.LabelError = nil
	w.Beads.WorkerCloses("tevel-a1")
	w.record("tevel-a1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)

	report := w.tick()

	if !hasAction(report, "archived") {
		t.Fatalf("the closed run was not reaped: %v %v", report.Actions, report.Errors)
	}
	if got := w.Beads.LabelsAdded["tevel-a1"]; len(got) != 0 {
		t.Errorf("LabelsAdded = %v, the add never succeeded", got)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want [%s]: the archive path must still run the removal", got, ParkLabel)
	}
	assertUnparkedBeforeArchived(t, w, "tevel-a1")
	for _, a := range report.Actions {
		if strings.Contains(a.Detail, "removed the "+ParkLabel) {
			t.Errorf("action %+v claims a removal of a label only claimed", a)
		}
	}
}

func TestEndParkingOfAPendingLabelRemovesButReportsNotRemoved(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.Beads.LabelError = errBd
	w.tick()
	w.Beads.LabelError = nil
	run := w.run("tevel-a1")
	if !run.ParkLabelPending {
		t.Fatal("fixture: the label is not pending")
	}

	removed, labelErr, err := EndParking(w.Store, w.Beads, run)

	if removed || labelErr != nil || err != nil {
		t.Errorf("EndParking = %v, %v, %v; want false, nil, nil", removed, labelErr, err)
	}
	if got := w.Beads.LabelsRemoved["tevel-a1"]; !slices.Equal(got, []string{ParkLabel}) {
		t.Errorf("LabelsRemoved = %v, want [%s]", got, ParkLabel)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunUnparked); n != 1 {
		t.Errorf("run.unparked count = %d, want 1", n)
	}
}

func TestEndParkingOfAConfirmedLabelReportsRemoved(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	parkExhaust(w)
	w.tick()
	w.tick()
	run := w.run("tevel-a1")
	if !run.ParkFlagged || run.ParkLabelPending {
		t.Fatalf("fixture: flagged %v pending %v", run.ParkFlagged, run.ParkLabelPending)
	}

	removed, labelErr, err := EndParking(w.Store, w.Beads, run)

	if !removed || labelErr != nil || err != nil {
		t.Errorf("EndParking = %v, %v, %v; want true, nil, nil", removed, labelErr, err)
	}
}
