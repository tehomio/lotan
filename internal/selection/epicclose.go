package selection

import (
	"strings"

	"github.com/tehomio/lotan/internal/beads"
)

// needsHumanLabel is the scheduler's park label (scheduler.ParkLabel). It is
// restated here because selection sits beneath the scheduler package and
// cannot import it. A parked epic that would be finished is held, never
// closed, so a drain held only by it ends and names it instead of retrying.
const needsHumanLabel = "needs-human"

// Hold causes the classifier itself records in EpicClosePlan.Holds.
const (
	holdCauseNoAuto     = "labelled no-auto"
	holdCauseNeedsHuman = "labelled needs-human"
)

// HoldFunc is a caller-supplied hold over an epic the classifier would
// otherwise judge finished. It returns the cause and true to hold the epic.
//
// It is how a caller adds an I/O-backed hold (the scheduler's OpenSpec change
// guard) without the classifier doing any I/O itself.
type HoldFunc func(rec beads.Record) (cause string, held bool)

// Hold names one epic held by its own label or by the HoldFunc, with why.
type Hold struct {
	Epic  string
	Cause string
}

// EpicClosePlan is FinishedEpics' verdict over one epic's subtree.
//
// An epic is finished when no unfinished bead other than finished sub-epics
// lies beneath it; an epic with no children at all is finished. Close lists
// the finished epics bottom-up: every descendant before its ancestor, the
// root last when it is included.
//
// A finished epic labelled no-auto (ConsentLabels) or needs-human, or held by
// the caller's HoldFunc, is never in Close: it is held, and every ancestor
// that would be finished but for it is held too. Held lists only epics that
// would otherwise be finished, in the same bottom-up order, the root included
// when so; an ancestor that also has unfinished work is merely unfinished and
// appears in neither list. Holds names each epic held in its own right (by
// its label or the HoldFunc) with its cause, in the same order; an ancestor
// held only because a descendant is held is in Held and never in Holds.
type EpicClosePlan struct {
	// Close is bottom-up: every descendant before its ancestor, root last when included.
	Close []string
	// Held holds only epics that would be finished but for a held epic at or
	// beneath them, root included when so, same order.
	Held []string
	// Holds names each epic held by its own label or the HoldFunc, with its cause.
	Holds []Hold
	// RootFinished reports whether root itself is finished (and so last in Close).
	RootFinished bool
}

// epicState is one node's classification inside FinishedEpics' walk.
type epicState int

const (
	stateUnfinished epicState = iota
	stateFinished
	stateHeld
)

// FinishedEpics classifies root's subtree into the epics that are finished
// (closable) and those held, bottom-up.
//
// unfinished is the tracker listing (beads.Client.Unfinished's shape) and is
// the only source of the tree; records is the caller's id->Record index and
// may be nil. A record is looked up in records first, then in unfinished.
// Closed records and records without an id in the listing are ignored.
//
// Rules, applied by one post-order depth-first walk from root:
//   - a non-epic is unfinished (it is work), and so is a molecule-shaped epic,
//     which a run owns and which is never closed; finished epics beneath
//     either are still found and closed;
//   - an epic is finished when every child is finished, or it has no
//     children; it is held when no child is unfinished but one is held; it is
//     unfinished otherwise;
//   - a finished epic labelled no-auto (matched like FocusScope.NeedsConsent,
//     with no per-bead allowance) or needs-human is held instead; otherwise
//     the HoldFunc (nil means no extra hold) may hold it. hold is called only
//     for such a would-be-finished, unlabelled, non-molecule epic, at most
//     once per epic per call;
//   - a parent cycle terminates: a child already on the walk's path is
//     unfinished.
//
// A root that cannot be found, or that is not an epic, yields the zero plan.
// FinishedEpics never decides whether the caller closes the root itself
// (a ceiling drain or a held root is the caller's call). It is pure: no
// tracker I/O, no config, no clock, and its inputs are left unchanged.
func FinishedEpics(root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc) EpicClosePlan {
	return walkFinishedEpics(root, unfinished, records, hold, nil)
}

// PreMergeFinishedEpics classifies root's subtree for pre-merge integration
// readiness, treating unfinished non-epic nodes in PostMergeSet(root, unfinished)
// as finished. An unlabelled sub-epic whose unfinished descendants are all in
// PostMergeSet is treated as pre-merge-ready so it does not hold back root's
// integration PR, while FinishedEpics still keeps it open until its post-merge
// descendants finish.
func PreMergeFinishedEpics(root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc) EpicClosePlan {
	return walkFinishedEpics(root, unfinished, records, hold, PostMergeSet(root, unfinished))
}

// PostMergeFinishedEpics classifies root's subtree for closure once root's
// integration has landed, treating unfinished non-epic nodes in
// PostMergeChoreSet(root, unfinished) as finished: only blocking post-merge
// work (PostMergeBlockingSet) and ordinary unfinished beads still hold root
// open, so a remainder of post-merge-chore beads alone leaves RootFinished true.
// The caller owns detaching those chores before it closes root.
func PostMergeFinishedEpics(root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc) EpicClosePlan {
	return walkFinishedEpics(root, unfinished, records, hold, PostMergeChoreSet(root, unfinished))
}

func walkFinishedEpics(
	root string, unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc, postMerge map[string]struct{},
) EpicClosePlan {
	w := newEpicWalker(unfinished, records, hold, postMerge)
	rec, ok := w.lookup(root)
	if !ok || !IsEpic(ParseBead(rec)) {
		return EpicClosePlan{}
	}
	state := w.visit(root)
	w.plan.RootFinished = state == stateFinished
	return w.plan
}

// epicWalker carries FinishedEpics' single post-order walk.
type epicWalker struct {
	index      beads.ChildIndex
	records    map[string]beads.Record
	unfinished []beads.Record
	hold       HoldFunc
	postMerge  map[string]struct{}
	onPath     map[string]struct{}
	state      map[string]epicState
	plan       EpicClosePlan
}

func newEpicWalker(unfinished []beads.Record, records map[string]beads.Record, hold HoldFunc, postMerge map[string]struct{}) *epicWalker {
	live := make([]beads.Record, 0, len(unfinished))
	for _, rec := range unfinished {
		if rec.ID == "" || strings.ToLower(strings.TrimSpace(rec.Status)) == "closed" {
			continue
		}
		live = append(live, rec)
	}
	return &epicWalker{
		index:      beads.IndexChildren(live),
		records:    records,
		unfinished: unfinished,
		hold:       hold,
		postMerge:  postMerge,
		onPath:     map[string]struct{}{},
		state:      map[string]epicState{},
	}
}

// lookup returns records[id] when present, else the first listing entry with
// that id.
func (w *epicWalker) lookup(id string) (beads.Record, bool) {
	if rec, ok := w.records[id]; ok {
		return rec, true
	}
	for _, rec := range w.unfinished {
		if rec.ID == id {
			return rec, true
		}
	}
	return beads.Record{}, false
}

// visit classifies id after its children, records it in the plan, and
// returns its state.
func (w *epicWalker) visit(id string) epicState {
	w.onPath[id] = struct{}{}
	children := w.childStates(id)
	delete(w.onPath, id)

	rec, _ := w.lookup(id)
	state := w.classify(rec, children)
	w.state[id] = state
	if IsEpic(ParseBead(rec)) {
		switch state {
		case stateFinished:
			w.plan.Close = append(w.plan.Close, id)
		case stateHeld:
			w.plan.Held = append(w.plan.Held, id)
		case stateUnfinished:
		}
	}
	return state
}

// childStates walks every child of id in listing order and reports the
// combined verdict: unfinished if any child is, else held if any is, else
// finished (including no children at all).
func (w *epicWalker) childStates(id string) epicState {
	combined := stateFinished
	for _, child := range w.index[id] {
		state := w.childState(child.ID)
		switch {
		case state == stateUnfinished:
			combined = stateUnfinished
		case state == stateHeld && combined == stateFinished:
			combined = stateHeld
		}
	}
	return combined
}

// childState is one child's state: unfinished when it is on the walk's path
// (a parent cycle), reused when already visited, walked otherwise.
func (w *epicWalker) childState(id string) epicState {
	if _, cycle := w.onPath[id]; cycle {
		return stateUnfinished
	}
	if state, seen := w.state[id]; seen {
		return state
	}
	return w.visit(id)
}

// classify turns a node and its children's combined verdict into the node's
// own state, applying the label holds and the HoldFunc.
func (w *epicWalker) classify(rec beads.Record, children epicState) epicState {
	c := ParseBead(rec)
	if IsMolecule(c) {
		return stateUnfinished
	}
	if !IsEpic(c) {
		if _, pm := w.postMerge[rec.ID]; pm && children != stateUnfinished {
			return children
		}
		return stateUnfinished
	}
	if children == stateUnfinished {
		return stateUnfinished
	}
	if children == stateHeld {
		return stateHeld
	}
	if cause, held := w.selfHold(rec, c); held {
		w.plan.Holds = append(w.plan.Holds, Hold{Epic: rec.ID, Cause: cause})
		return stateHeld
	}
	return stateFinished
}

// selfHold reports whether a would-be-finished epic is held in its own right:
// a consent label first, then the park label, then the caller's HoldFunc.
func (w *epicWalker) selfHold(rec beads.Record, c Candidate) (string, bool) {
	if hasLabelToken(c.Labels, ConsentLabels) {
		return holdCauseNoAuto, true
	}
	if hasLabelToken(c.Labels, map[string]struct{}{needsHumanLabel: {}}) {
		return holdCauseNeedsHuman, true
	}
	if w.hold != nil {
		return w.hold(rec)
	}
	return "", false
}

// hasLabelToken reports whether any label's LabelTokens meets want — the
// matching FocusScope.NeedsConsent applies, without its allowances.
func hasLabelToken(labels []string, want map[string]struct{}) bool {
	for _, label := range labels {
		for token := range LabelTokens(label) {
			if _, ok := want[token]; ok {
				return true
			}
		}
	}
	return false
}
