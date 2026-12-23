// Package store reads and writes the scheduler's board.
//
// THERE IS NO SNAPSHOT FILE TO FALL OUT OF DATE: the board is *always*
// recomputed by replaying journals. That is the whole recovery story — kill the
// scheduler at any point, start it again, and it knows exactly what the dead one
// knew, because it never knew anything the journals did not.
//
// So nothing here caches, memoises, or snapshots a Board or a RunState, and
// nothing should be added that does. LoadBoard re-discovers the run ids and
// re-folds every journal on every call; that is not an oversight to be optimised
// away, it is the property that makes a crash indistinguishable from a pause. A
// Store holds a configuration and a clock and no state at all — which is also
// why two Stores over one state directory, in one process or in two, always
// agree.
package store

import (
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

// Store is the reader and writer of the scheduler's board.
//
// It carries no run state — see the package comment — so it is cheap to build
// and safe to build more than one of.
type Store struct {
	cfg   config.Config
	clock func() time.Time
}

// New builds a Store over cfg's state directory.
//
// A NIL clock means events.Utcnow. Go has no default arguments, so a caller
// that wants the real clock (every production caller) passes nil rather than
// repeating events.Utcnow at every call site — the same convention
// journal.Append already uses, and the nil is resolved in exactly one place
// here so Record and Append cannot drift apart about what "no clock" means.
func New(cfg config.Config, clock func() time.Time) *Store {
	if clock == nil {
		clock = events.Utcnow
	}
	return &Store{cfg: cfg, clock: clock}
}

// JournalPath returns the path of one run's journal.
//
// Delegated to journal.Path over config.RunDir rather than spelled out here,
// because the two together are not a string concatenation: RunDir joins with
// filepath.Join (the result is Cleaned, empty or duplicated separators are
// dropped, and an ABSOLUTE run id is nested under RunsDir rather than winning)
// — `JournalPath("/etc")` is ".../runs/etc/journal.jsonl", not
// ".../runs//etc/journal.jsonl". Run ids are gated at the CLI
// (cmd/lotan/runid.go).
func (s *Store) JournalPath(runID string) string {
	return journal.Path(s.cfg.RunDir(runID))
}

// LoadRun folds one run's journal into the state it describes.
//
// A MISSING JOURNAL IS NOT AN ERROR — journal.Read yields nothing for it — so
// an unknown run id replays to a QUEUED RunState whose RunID and BeadID are
// both that id. Several callers depend on it: a
// run the scheduler is about to claim is asked about before its journal exists.
func (s *Store) LoadRun(runID string) (model.RunState, error) {
	records, err := journal.Read(s.JournalPath(runID))
	if err != nil {
		return model.RunState{}, fmt.Errorf("store: load run %s: %w", runID, err)
	}
	return model.Replay(runID, records), nil
}

// Record appends one event to a run's journal and returns it with Seq and TS
// filled in.
//
// THE ACTOR IS REQUIRED; there is no default.
// events.ActorScheduler is what every scheduler-side caller passes and
// events.ActorWorker is what the wrapper passes; the empty string is NOT
// silently promoted to either, because an unstamped actor is itself meaningful
// — model's worker-exit fold reads the actor to decide whether a report is a
// sign of life from inside the pane.
//
// A nil data map is fine: journal.Append snapshots it and normalizes nil to an
// empty map, because `data` must never be null on the wire.
func (s *Store) Record(
	runID, event string, data map[string]any, actor string,
) (events.Event, error) {
	record, err := journal.Append(s.JournalPath(runID), journal.Entry{
		Run:   runID,
		Actor: actor,
		Event: event,
		Data:  data,
	}, s.clock)
	if err != nil {
		return events.Event{}, fmt.Errorf("store: record %s on run %s: %w", event, runID, err)
	}
	return record, nil
}

// LoadBoard rebuilds the whole board out of every journal on disk.
//
// THE SCHEDULER'S OWN RUN IS BOTH EXCLUDED AND ESSENTIAL, and the two halves
// are one design: config.SchedulerRunID never appears in Runs — it is the
// fleet's own bookkeeping, not a bead anybody is working — while it is the sole
// source of the scheduler-level fields below, because its journal is the
// one that is never archived. A fact that has to outlive the run it describes
// (a molecule's members, a bead's death tally, a focus) can only live there.
//
// That includes the molecule declaration history ("Off-workflow detection
// reads the whole run", contract scheduler-package-split): the root and
// poured_by of every molecule.poured in the scheduler run's journal, carried
// onto the board through Board.WithMoleculeDeclarations and kept by ForDomain,
// so Board.MoleculeDeclaredBy answers the same on a full and a narrowed board.
//
// EVERY COLLECTION BELOW IS BUILT FRESH ON EVERY CALL, and no field is
// defensively copied on the way out. Those two facts are the same fact: the four
// maps are allocated here, and the slice-shaped fields (the molecule
// declaration history among them) come
// straight off a RunState that model.Replay allocated for this call, so the Board
// this returns shares storage with nothing — not with the Store (which holds no
// board), not with a previous Board, not with the next one. A caller that writes
// through a slice header or a Map it was handed therefore damages only its own
// value, and the following LoadBoard re-reads the journals regardless. Copying
// them here would buy nothing. The no-snapshot rule is
// what makes the aliasing harmless; if a cache is ever added, this paragraph
// stops being true before anything else does.
func (s *Store) LoadBoard() (model.Board, error) {
	ids, err := journal.DiscoverRunIDs(s.cfg.RunsDir())
	if err != nil {
		// REPORTED, NOT SWALLOWED. journal.DiscoverRunIDs' own comment explains
		// that "no runs" is the dangerous direction to guess in: a reconciler
		// handed an empty board treats every live pane as unowned.
		return model.Board{}, fmt.Errorf("store: load board: %w", err)
	}

	runs := make(map[string]model.RunState, len(ids))
	for _, runID := range ids {
		// A mutation aliases a directory, while skipping it creates a dangerous
		// short board; reject the discovery result before it can become either.
		if term.ScrubName(runID) != runID {
			return model.Board{}, fmt.Errorf("store: load board: unsafe discovered run id %q", runID)
		}
		if runID == config.SchedulerRunID {
			continue
		}
		state, err := s.LoadRun(runID)
		if err != nil {
			return model.Board{}, fmt.Errorf("store: load board: %w", err)
		}
		// Board.AllRuns reports in ascending run-id order, which is also the
		// order journal.DiscoverRunIDs yields them in.
		runs[runID] = state
	}

	schedulerState, err := s.LoadRun(config.SchedulerRunID)
	if err != nil {
		return model.Board{}, fmt.Errorf("store: load board: %w", err)
	}

	// THE ORDER OF values IS LOAD-BEARING — aggregateHealth resolves a tie on
	// FailingSince by it (first minimum in slice order). It is built by walking
	// RunState.Healths in SLICE order, which model.Replay emitted in the fold's
	// own insertion order, and NOT by ranging the healths map.
	healths := make(map[string]model.SchedulerHealth, len(schedulerState.Healths))
	values := make([]model.SchedulerHealth, 0, len(schedulerState.Healths))
	for _, e := range schedulerState.Healths {
		h := model.SchedulerHealth{FailingSince: e.FailingSince, Error: e.Error}
		healths[e.Domain] = h
		values = append(values, h)
	}

	beadAttempts := make(map[string]model.BeadAttempts, len(schedulerState.BeadAttempts))
	for _, entry := range schedulerState.BeadAttempts {
		beadAttempts[entry.Bead] = entry
	}

	fetches := make(map[string]string, len(schedulerState.Fetches))
	for _, entry := range schedulerState.Fetches {
		fetches[entry.Domain] = entry.At
	}

	// Non-nil whatever the fold left: the board's readers (the console, the
	// research dispatch) range it, and "nothing pending" is an empty list, not
	// an absent one. The fold's own slice is reused when it has entries.
	researchRequests := schedulerState.ResearchRequests
	if researchRequests == nil {
		researchRequests = []model.ResearchRequest{}
	}

	retired := schedulerState.RetiredMolecules
	if retired == nil {
		retired = []model.RetiredMolecule{}
	}

	// A scheduler pour supplies a generation only when the run journal did not.
	// Retired roots are never a fallback for the active run.
	for _, declaration := range schedulerState.MoleculeDeclarations {
		if declaration.Root == "" || declaration.PouredBy == "" || declaration.Generation == 0 {
			continue
		}
		isRetired := false
		for _, entry := range retired {
			if entry.Root == declaration.Root {
				isRetired = true
				break
			}
		}
		if run, ok := runs[declaration.PouredBy]; ok && !isRetired && !run.Retired && run.Generation == 0 {
			run.Generation = declaration.Generation
			runs[declaration.PouredBy] = run
		}
	}

	// Nil when no epic is mid-closeout, like Focuses.
	var epicCloseouts map[string]model.EpicCloseout
	if len(schedulerState.EpicCloseouts) > 0 {
		epicCloseouts = make(map[string]model.EpicCloseout, len(schedulerState.EpicCloseouts))
		for _, closeout := range schedulerState.EpicCloseouts {
			epicCloseouts[closeout.Epic] = closeout
		}
	}

	return model.Board{
		DeployAuth:         schedulerState.DeployAuth,
		RetiredMolecules:   retired,
		Runs:               runs,
		SchedulerQuestions: schedulerState.Questions,
		IgnoredBeads:       schedulerState.IgnoredBeads,
		SchedulerHealth:    aggregateHealth(values),
		Healths:            healths,
		BeadAttempts:       beadAttempts,
		Focuses:            schedulerState.Focuses,
		EpicCloseouts:      epicCloseouts,
		Pauses:             schedulerState.Pauses,
		ResearchRequests:   researchRequests,
		Fetches:            fetches,
		MainSync:           schedulerState.MainSync,
	}.WithMoleculeDeclarations(schedulerState.MoleculeDeclarations), nil
}

// aggregateHealth is the board-level SchedulerHealth: the OLDEST open episode
// across every domain.
//
// Failing iff any domain is, which is the whole point — `status` and the CLI's
// scheduler-health lines read this single aggregate and neither has to learn
// about domains at all. OLDEST rather than "the first one found": a cold reader
// asking "how long has the fleet been unwell" wants the episode that has been
// open longest, not whichever domain's dict entry happened to be built last. A
// single-domain fleet (every event folds under domain "", exactly as a journal
// written before the per-domain package existed does) has at most one entry
// here, so the aggregate reduces to that one domain's own episode — this is what
// keeps Board.SchedulerHealth behaving exactly as it always did for the fleet
// shape it always served.
//
// TWO THINGS ARE EASY TO GET WRONG HERE, and both have a test of their own:
//
//   - It takes the OLDEST failure, not the first domain's: the domain in the
//     first slot can be holding the newer timestamp once a domain fails a
//     SECOND time.
//   - A tie resolves by ITERATION ORDER: two domains failing on the same
//     timestamp aggregate to whichever was journalled FIRST. Hence the walk
//     below is over the slice (journalled order)
//     and replaces only on a STRICTLY SMALLER FailingSince. A `<=` here
//     silently reverses tie behaviour, and sorting the keys instead would
//     answer with a different domain entirely while looking deterministic.
//
// IT TAKES A SLICE, NOT A MAP: the body needs exactly one thing — the ordered
// sequence — and the order contract sits with the caller (LoadBoard), which is
// where the order is actually established.
//
// Comparing the timestamps as strings is right, not a shortcut: Go compares
// UTF-8 bytes, and UTF-8 preserves code-point order, so that is the same as
// comparing code points on every valid string. Said here rather than left to
// be re-derived at the next site that wants to sort a timestamp.
func aggregateHealth(healths []model.SchedulerHealth) model.SchedulerHealth {
	// The zero SchedulerHealth is no episode open, so it is also the answer when nothing is failing, which is why
	// there is no separate empty-list branch. `found` is a real flag rather
	// than a Failing() test on the accumulator: the two happen to agree today
	// and keeping them separate means the walk cannot be broken by a change to
	// what Failing() means.
	var oldest model.SchedulerHealth
	found := false
	for _, health := range healths {
		if !health.Failing() {
			continue
		}
		if !found || health.FailingSince < oldest.FailingSince {
			oldest, found = health, true
		}
	}
	return oldest
}
