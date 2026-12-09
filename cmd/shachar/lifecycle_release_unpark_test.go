package main

import (
	"errors"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
)

// A run.unparked write that fails after bd release succeeded is a warning, not a failed release:
// the label comes off, the run is still archived (exit 0), and stderr names the unjournaled event.
func TestReleaseUnparkJournalFailureWarnsAndStillArchives(t *testing.T) {
	old := releaseEndParking
	releaseEndParking = func(_ *store.Store, labels scheduler.LabelRemover, run model.RunState) (bool, error, error) {
		if err := labels.RemoveLabel(run.BeadID, scheduler.ParkLabel); err != nil {
			return false, err, nil
		}
		return true, nil, errors.New("journal is full")
	}
	t.Cleanup(func() { releaseEndParking = old })

	fake, stderr, names := releaseParked(t, scheduler.ParkLabel, nil)
	if want := "could not journal run.unparked for tevel-parked: journal is full; the bead was released, archiving it anyway\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
	if len(fake.released) != 1 {
		t.Errorf("released = %v, want the bead handed back once", fake.released)
	}
	if want := [][2]string{{"tevel-parked", scheduler.ParkLabel}}; !slices.Equal(fake.labelsRemoved, want) {
		t.Errorf("labels removed = %v, want %v", fake.labelsRemoved, want)
	}
	if !slices.Contains(names, events.RunArchived) {
		t.Errorf("archived journal = %v, want %s", names, events.RunArchived)
	}
	if slices.Contains(names, events.RunUnparked) {
		t.Errorf("archived journal = %v, want no %s (its write failed)", names, events.RunUnparked)
	}
}
