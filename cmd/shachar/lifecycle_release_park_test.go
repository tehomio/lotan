package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/worker"
)

// seedParkedRelease journals the parked run releaseParked releases and installs the fake bd.
func seedParkedRelease(t *testing.T, label string, labelErr error) (options, string, *lifecycleFakeBeads) {
	t.Helper()
	return seedParkedReleaseData(t, map[string]any{"label": label, "reason": "exhausted"}, labelErr)
}

// seedParkedReleaseData is seedParkedRelease with the run.parked payload given whole.
func seedParkedReleaseData(t *testing.T, parked map[string]any, labelErr error) (options, string, *lifecycleFakeBeads) {
	t.Helper()
	opts, state := lifecycleOptions(t)
	const runID = "tevel-parked"
	t.Setenv(worker.EnvRun, runID)
	lifecycleRecord(t, state, runID, events.RunAdopted, map[string]any{"pane_id": ""})
	lifecycleRecord(t, state, runID, events.RunExhausted, map[string]any{"reason": "out of budget"})
	lifecycleRecord(t, state, runID, events.RunParked, parked)

	oldClock := lifecycleClock
	lifecycleClock = func() time.Time { return time.Date(2026, 10, 1, 2, 3, 4, 0, time.UTC) }
	t.Cleanup(func() { lifecycleClock = oldClock })
	fake := &lifecycleFakeBeads{labelErr: labelErr}
	oldBeads := newLifecycleBeads
	newLifecycleBeads = func(string) lifecycleBeads { return fake }
	t.Cleanup(func() { newLifecycleBeads = oldBeads })
	return opts, state, fake
}

// releaseParked journals a parked run whose run.parked recorded label, releases it with argv,
// and returns the fake bd, stderr, and the archived journal's events in order.
func releaseParked(t *testing.T, label string, labelErr error, argv ...string) (*lifecycleFakeBeads, string, []string) {
	t.Helper()
	return releaseParkedData(t, map[string]any{"label": label, "reason": "exhausted"}, labelErr, argv...)
}

// releaseParkedData is releaseParked with the run.parked payload given whole.
func releaseParkedData(t *testing.T, parked map[string]any, labelErr error, argv ...string) (*lifecycleFakeBeads, string, []string) {
	t.Helper()
	opts, state, fake := seedParkedReleaseData(t, parked, labelErr)
	const runID = "tevel-parked"
	var out, errb bytes.Buffer
	if got := runReleaseSubcommand(argv, opts, &out, &errb); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errb.String())
	}
	records, err := journal.Read(filepath.Join(state, "archive", runID+"-20261001T020304Z", journal.JournalFilename))
	if err != nil {
		t.Fatalf("read archived journal: %v", err)
	}
	if len(records) == 0 {
		t.Fatal("the run was not archived")
	}
	var names []string
	for _, r := range records {
		names = append(names, r.Event)
	}
	return fake, errb.String(), names
}

// A run parked with a pending label (never added) is still released: the label comes off, the bead
// is handed back, and the journal is unparked before it is archived.
func TestReleaseOfARunWhosePendingLabelWasNeverAdded(t *testing.T) {
	fake, stderr, names := releaseParkedData(t, map[string]any{"label": scheduler.ParkLabel, "label_pending": true, "reason": "exhausted"}, nil)
	if want := [][2]string{{"tevel-parked", scheduler.ParkLabel}}; !slices.Equal(fake.labelsRemoved, want) {
		t.Fatalf("labels removed = %v, want %v", fake.labelsRemoved, want)
	}
	if len(fake.released) != 1 {
		t.Fatalf("released = %v, want the bead handed back once", fake.released)
	}
	unparked, archived := slices.Index(names, events.RunUnparked), slices.Index(names, events.RunArchived)
	if unparked < 0 || unparked > archived {
		t.Fatalf("archived journal = %v, want %s before %s", names, events.RunUnparked, events.RunArchived)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
}

// Releasing a parked run ends its parking episode: the label parking added comes off, after the
// bead is handed back and before the journal is archived.
func TestReleaseOfAFlaggedRunRemovesTheParkLabelAndJournalsUnparked(t *testing.T) {
	fake, stderr, names := releaseParked(t, scheduler.ParkLabel, nil)
	if want := [][2]string{{"tevel-parked", scheduler.ParkLabel}}; !slices.Equal(fake.labelsRemoved, want) {
		t.Fatalf("labels removed = %v, want %v", fake.labelsRemoved, want)
	}
	if len(fake.released) != 1 {
		t.Fatalf("released = %v, want the bead handed back once", fake.released)
	}
	unparked, archived := slices.Index(names, events.RunUnparked), slices.Index(names, events.RunArchived)
	if unparked < 0 || unparked > archived {
		t.Fatalf("archived journal = %v, want %s before %s", names, events.RunUnparked, events.RunArchived)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
}

// A label that was already on the bead is the person's, not parking's: release leaves it.
func TestReleaseOfARunWhoseLabelPreExistedRemovesNothing(t *testing.T) {
	fake, _, _ := releaseParked(t, "", nil)
	if len(fake.released) != 1 {
		t.Fatalf("released = %v, want the bead handed back", fake.released)
	}
	if len(fake.labelsRemoved) != 0 {
		t.Fatalf("labels removed = %v, want none", fake.labelsRemoved)
	}
}

// The journal is data: a run.parked naming any label other than ParkLabel removes nothing.
func TestReleaseNeverRemovesALabelOtherThanParkLabel(t *testing.T) {
	fake, _, _ := releaseParked(t, "auto", nil)
	if len(fake.labelsRemoved) != 0 {
		t.Fatalf("labels removed = %v, want none", fake.labelsRemoved)
	}
}

// --keep-bead leaves the bead in_progress and claimed with nobody working it: a person must
// still look, so the label stays.
func TestReleaseKeepBeadKeepsTheParkLabel(t *testing.T) {
	fake, _, names := releaseParked(t, scheduler.ParkLabel, nil, "--keep-bead")
	if len(fake.released) != 0 || len(fake.labelsRemoved) != 0 {
		t.Fatalf("released = %v, labels removed = %v; want neither", fake.released, fake.labelsRemoved)
	}
	if slices.Contains(names, events.RunUnparked) {
		t.Fatalf("archived journal = %v, want no %s", names, events.RunUnparked)
	}
}

// A refused removal is a warning, not a failed release: the run is still archived and stderr
// tells the person to remove the label by hand.
func TestReleaseWhoseLabelRemovalFailsStillReleases(t *testing.T) {
	fake, stderr, names := releaseParked(t, scheduler.ParkLabel, errors.New("bd is down"))
	if len(fake.released) != 1 || len(fake.labelsRemoved) != 1 {
		t.Fatalf("released = %v, labels removed = %v; want one of each", fake.released, fake.labelsRemoved)
	}
	if !slices.Contains(names, events.RunArchived) || slices.Contains(names, events.RunUnparked) {
		t.Fatalf("archived journal = %v, want archived without %s", names, events.RunUnparked)
	}
	for _, want := range []string{"could not remove the " + scheduler.ParkLabel + " label", "bd is down", "by hand"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, want)
		}
	}
}

// A journal that stays unwritable after the label came off does not fail the release at run.unparked:
// release only warns ("archiving it anyway") and goes on to archive. The release still fails, but
// only because the directory-swapped journal also makes the later run.archived write fail, so the
// run is kept. Both causes are pinned: the warning on stderr and the failed archive.
func TestReleaseWhoseJournalStaysUnwritableWarnsThenFailsAtArchive(t *testing.T) {
	opts, state, fake := seedParkedRelease(t, scheduler.ParkLabel, nil)
	const runID = "tevel-parked"
	journalFile := filepath.Join(state, "runs", runID, journal.JournalFilename)
	// Release runs just before EndParking: swap the journal for a directory so its append fails
	// (EISDIR, for every uid).
	fake.onRelease = func() {
		if err := os.Remove(journalFile); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(journalFile, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var out, errb bytes.Buffer
	if got := runReleaseSubcommand(nil, opts, &out, &errb); got == exitOK {
		t.Fatalf("exit=%d, want a failed release; stderr=%q", got, errb.String())
	}
	if !strings.Contains(errb.String(), events.RunUnparked) {
		t.Errorf("stderr = %q, want it to name the failed %s write", errb.String(), events.RunUnparked)
	}
	if !strings.Contains(errb.String(), "archiving it anyway") {
		t.Errorf("stderr = %q, want the \"archiving it anyway\" warning", errb.String())
	}
	if want := [][2]string{{runID, scheduler.ParkLabel}}; !slices.Equal(fake.labelsRemoved, want) {
		t.Errorf("labels removed = %v, want %v (the label is off before the journal fails)", fake.labelsRemoved, want)
	}
	if entries, _ := os.ReadDir(filepath.Join(state, "archive")); len(entries) != 0 {
		t.Errorf("archive = %v, want the run not archived", entries)
	}
	if _, err := os.Stat(filepath.Join(state, "runs", runID)); err != nil {
		t.Errorf("run dir gone: %v", err)
	}
}
