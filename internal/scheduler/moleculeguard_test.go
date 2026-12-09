package scheduler

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

// declareMoleculeRoot journals a molecule root that lcRunID declared.
func declareMoleculeRoot(t *testing.T, st *store.Store, root string) {
	t.Helper()
	if _, err := st.Record(config.SchedulerRunID, events.MoleculePoured, map[string]any{
		"root": root, "beads": []any{root + ".a"}, "poured_by": lcRunID,
	}, events.ActorWorker); err != nil {
		t.Fatalf("declare molecule %s: %v", root, err)
	}
}

func TestOpenMoleculeRootReadsABurnedRootAsFinishedAndEveryOtherFailureAsOpen(t *testing.T) {
	const first, second = "tevel-mol-g1", "tevel-mol-g2"
	burned := func(root string) error { return fmt.Errorf("%s: %w", root, beads.ErrNotFound) }

	for _, tc := range []struct {
		name     string
		roots    []string
		statuses map[string]string
		errors   map[string]error
		wantRoot string
		wantWhy  string // substring of why; "" when no root is open
	}{
		{
			name:   "the only root is not found",
			roots:  []string{first},
			errors: map[string]error{first: burned(first)},
		},
		{
			name:     "the only root fails with a non-not-found error",
			roots:    []string{first},
			errors:   map[string]error{first: errs.Beadsf("%s: database is locked", first)},
			wantRoot: first,
			wantWhy:  "could not read",
		},
		{
			name:     "first root not found, second open",
			roots:    []string{first, second},
			errors:   map[string]error{first: burned(first)},
			wantRoot: second,
			wantWhy:  "bd shows it open",
		},
		{
			name:     "first root closed, second not found",
			roots:    []string{first, second},
			statuses: map[string]string{first: beads.StatusClosed},
			errors:   map[string]error{second: burned(second)},
		},
		{
			name:     "an error whose text says not found but does not wrap ErrNotFound",
			roots:    []string{first},
			errors:   map[string]error{first: errs.Beadsf("%s: not found", first)},
			wantRoot: first,
			wantWhy:  "could not read",
		},
		{
			name:     "an open root is still open",
			roots:    []string{first},
			wantRoot: first,
			wantWhy:  "bd shows it open",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := beads.NewFake()
			for id, status := range tc.statuses {
				fake.Statuses[id] = status
			}
			fake.ShowErrors = tc.errors
			s, _, st, _ := newLifecycleScheduler(t, fake)
			for _, root := range tc.roots {
				declareMoleculeRoot(t, st, root)
			}
			board, err := st.LoadBoard()
			if err != nil {
				t.Fatalf("LoadBoard: %v", err)
			}

			root, why := s.openMoleculeRoot(board, model.RunState{RunID: lcRunID})

			if root != tc.wantRoot {
				t.Errorf("open root = %q, want %q (why %q)", root, tc.wantRoot, why)
			}
			if (tc.wantWhy == "") != (why == "") || !strings.Contains(why, tc.wantWhy) {
				t.Errorf("why = %q, want it to contain %q (and be empty only with no open root)", why, tc.wantWhy)
			}
		})
	}
}
