// Replay: journals in, run state out, plus the eight fold-local collections it
// threads through the fold.
//
// The scheduler keeps no durable state but the journals, so this function IS
// the state: everything any phase asks about a run is folded here out of the
// lines a previous process wrote. Nothing here does I/O, so the whole state
// machine is exercisable by building an []events.Event by hand.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import (
	"slices"

	"github.com/tehomio/lotan/internal/events"
)

// foldState holds the collections the fold accumulates across records.
//
// IT IS ONE STRUCT PASSED BY POINTER RATHER THAN EIGHT PARAMETERS, and that is
// deliberate: the fold step would otherwise take ten positional arguments,
// eight of which are same-shaped collections. Ten adjacent parameters of
// similar type is exactly the transposition hazard internal/journal.Entry's own
// comment describes — swap two and everything still compiles.
//
// Every keyed collection but wrappers is a SLICE of its output element type
// (moleculeIndex is a lookup aid beside the molecules slice, not a collection),
// kept in INSERTION ORDER, because the output is emitted in that
// order and a Go map has no such order. Sorting is not a substitute: it is a
// DIFFERENT order, and it would silently move a tie in store's
// `_aggregate_health` to the wrong domain. The semantics every fold branch
// relies on: assigning to an existing key replaces the value IN PLACE (the
// position is kept); assigning to a new key appends; a pop removes the entry
// (a no-op when absent), so a later re-insert appends at the end; a clear
// empties the slice.
//
// BY POINTER IS NOT OPTIONAL: appends, upserts and deletes reassign the slice
// fields, so a fold that mutated a COPY of this struct would lose every one of
// them. Everything below therefore mutates through `fold`.
type foldState struct {
	// questions is keyed by Question.ID — `input.answered` finds the question
	// it answers, and a second `input.requested` for the same id replaces it
	// in place, keeping its position.
	questions []Question
	// molecules is keyed by molecule root so `molecule.forgotten` can drop a
	// whole molecule in one event, and so a second report for the same root
	// accumulates the arms bonded after the first.
	molecules []moleculeMembers
	// moleculeIndex maps a root to its position in molecules, so a pour finds
	// its entry by key rather than by scanning. It is a lookup aid only: the
	// slice still owns the order, and the map is never iterated. Read and
	// written only through moleculeFor and forgetMolecule, which keep the two
	// in step; a zero foldState starts with a nil map, built on first use.
	//
	// MOLECULES ARE THE ONE KEYED COLLECTION INDEXED, AND THAT IS MEASURED,
	// not an oversight (tevel-m9zu6.173). The scheduler journal accumulates a
	// pour per Build run and forgets few, so its distinct roots grow without
	// bound: on a real 1,312-line journal (427 pours, 245 roots) the linear
	// root lookup was two thirds of Replay's CPU, and replay time grew
	// quadratically with journal length (0.75 ms, 12.7 ms, 783 ms at 1x, 10x,
	// 100x). Every other keyed collection here is keyed by fleet domain, by a
	// run's own question ids, or by a bead whose tally is cleared when it
	// completes or trips the breaker: a handful of keys, where a linear scan
	// is cheaper than hashing.
	moleculeIndex map[string]int
	// attempts is keyed by BeadAttempts.Bead — the per-bead death tally, which
	// outlives every run of that bead.
	attempts []BeadAttempts
	// wrappers maps a pane id to the spawn token this journal minted for the
	// wrapper it launched into that pane. Fold-local rather than a field on
	// RunState because it is HISTORY, not current state: it answers "whose
	// wrapper is in that pane" for a pane the run does not hold right now. See
	// fromCurrentWrapper.
	//
	// A PLAIN GO MAP IS CORRECT HERE, and it is the one collection that is not
	// a slice: it is read by key and by value-membership only, never iterated
	// for order, so no output tuple can inherit Go's randomized iteration.
	wrappers map[string]string
	// fetches holds when each fleet last fetched, keyed by Fetch.Domain.
	// Keyed-latest: the LATEST per fleet is the whole of what anything reads.
	fetches []Fetch
	// healths holds every failing-tick episode CURRENTLY OPEN, keyed by
	// Health.Domain. A recovery (or scheduler.started) REMOVES the domain
	// rather than overwriting it, which is what lets the final slice hold open
	// episodes only — see Health and Board.HealthFor.
	healths []Health
	// compactions holds each domain's last reset, keyed by Compaction.Domain,
	// keyed-latest exactly like fetches: a reset has no open/closed state to
	// track, only a clock.
	compactions []Compaction
	// promptsSeen holds the supervisor-prompt fingerprint last seen, keyed by
	// PromptsSeen.Domain, keyed-latest exactly like fetches.
	promptsSeen []PromptsSeen
	// epicCloseouts holds each epic's closeout, keyed by EpicCloseout.Epic and
	// kept in first-seen order: a closeout is replaced in place by a later
	// update and removed by a clear.
	epicCloseouts []EpicCloseout
}

// moleculeMembers is one molecule's member beads, in the order they were first
// reported. beads[0] is always root: the root is a member of itself.
type moleculeMembers struct {
	root  string
	beads []string
	// member holds every bead in beads, so a repeat report's membership test
	// is a lookup rather than a scan of a molecule that may have many arms.
	// Read by key only; beads alone carries the order.
	member map[string]struct{}
}

// moleculeFor returns the position of root's entry in fold.molecules, appending
// a new entry — the root as its own first member — when root has none.
func (fold *foldState) moleculeFor(root string) int {
	if fold.moleculeIndex == nil {
		fold.moleculeIndex = map[string]int{}
	}
	if i, ok := fold.moleculeIndex[root]; ok {
		return i
	}
	fold.molecules = append(fold.molecules, moleculeMembers{
		root:   root,
		beads:  []string{root},
		member: map[string]struct{}{root: {}},
	})
	i := len(fold.molecules) - 1
	fold.moleculeIndex[root] = i
	return i
}

// addMember appends bead to the molecule at position i unless it is already a
// member, keeping first-reported order.
func (fold *foldState) addMember(i int, bead string) {
	m := &fold.molecules[i]
	if _, dup := m.member[bead]; dup {
		return
	}
	m.member[bead] = struct{}{}
	m.beads = append(m.beads, bead)
}

// forgetMolecule removes root's entry, a no-op when it has none, so a later
// pour of the same root appends at the end. The entries after it shift down
// one place, and so do their positions in the index.
func (fold *foldState) forgetMolecule(root string) {
	i := slices.IndexFunc(fold.molecules, func(m moleculeMembers) bool { return m.root == root })
	if i < 0 {
		return
	}
	fold.molecules = slices.Delete(fold.molecules, i, i+1)
	if fold.moleculeIndex == nil {
		return
	}
	delete(fold.moleculeIndex, root)
	for j := i; j < len(fold.molecules); j++ {
		fold.moleculeIndex[fold.molecules[j].root] = j
	}
}

// upsertBy replaces the element whose key equals key, in place, or appends item.
func upsertBy[T any](items []T, key string, keyOf func(T) string, item T) []T {
	if i := slices.IndexFunc(items, func(existing T) bool { return keyOf(existing) == key }); i >= 0 {
		items[i] = item
		return items
	}
	return append(items, item)
}

// Replay folds a journal into the state it describes.
//
// The starting state is NewRunState(runID), so a run is
// named after the bead it works until an event says otherwise.
//
// EVERY COLLECTION THAT FEEDS AN OUTPUT SLICE IS AN INSERTION-ORDERED SLICE,
// because the output is emitted in INSERTION ORDER (questions, attempts,
// fetches, and so on). See
// foldState for the replace-in-place and append semantics.
func Replay(runID string, records []events.Event) RunState {
	state := NewRunState(runID)
	fold := &foldState{
		questions:   []Question{},
		attempts:    []BeadAttempts{},
		wrappers:    map[string]string{},
		fetches:     []Fetch{},
		healths:     []Health{},
		compactions: []Compaction{},
		promptsSeen: []PromptsSeen{},
	}

	for _, record := range records {
		state = apply(state, record, fold)
		// `if record.ts:` — a record with an EMPTY timestamp must not clear the
		// clock back to empty. Only a record that actually carries one may move
		// it.
		if record.TS != "" {
			state.LastEventTS = record.TS
		}
	}

	// A FLATTENING DEDUPE that keeps FIRST-SEEN order across molecules: two
	// molecules naming the same bead leave it where the first one put it. The
	// seen set is read by key only, so Go's map order never reaches the output.
	ignored := []string{}
	seen := map[string]struct{}{}
	for _, members := range fold.molecules {
		for _, bead := range members.beads {
			if _, dup := seen[bead]; dup {
				continue
			}
			seen[bead] = struct{}{}
			ignored = append(ignored, bead)
		}
	}

	state.Questions = fold.questions
	state.IgnoredBeads = ignored
	state.BeadAttempts = fold.attempts
	state.Fetches = fold.fetches
	state.Healths = fold.healths
	state.Compactions = fold.compactions
	state.PromptsSeen = fold.promptsSeen
	// Nil when none, so a journal with no closeout events leaves RunState as
	// it always was.
	if len(fold.epicCloseouts) > 0 {
		state.EpicCloseouts = fold.epicCloseouts
	}

	return state
}
