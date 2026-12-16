package drains

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
)

// EnsureEpicOutcome says what EnsureEpic decided for an epic.
type EnsureEpicOutcome string

const (
	// EnsureAdded: a focus.set was journalled and the epic is now a drain.
	EnsureAdded EnsureEpicOutcome = "added"
	// EnsureAlreadyDrained: the epic is already a drain; nothing was written,
	// so its ceiling, note and allowances are untouched.
	EnsureAlreadyDrained EnsureEpicOutcome = "already-drained"
	// EnsureBeneathActiveDrain: an ancestor is an active drain; nothing written.
	EnsureBeneathActiveDrain EnsureEpicOutcome = "beneath-active-drain"
	// EnsureContainsActiveDrain: a descendant is an active drain; nothing written.
	EnsureContainsActiveDrain EnsureEpicOutcome = "contains-active-drain"
	// EnsureNoUnfinishedChildren: the epic has no unfinished non-epic
	// descendants, so a drain would end at once; nothing written.
	EnsureNoUnfinishedChildren EnsureEpicOutcome = "no-unfinished-children"
)

// ErrNotEpic is returned by EnsureEpic for a bead whose issue type is not epic.
var ErrNotEpic = errors.New("not an epic")

// EnsureEpicRequest is one idempotent enrollment of an epic as a drain.
type EnsureEpicRequest struct {
	ID          string
	MaxPriority *int
	Note, SetBy string
}

// EnsureEpicResult is what EnsureEpic decided and the state it decided from.
type EnsureEpicResult struct {
	Outcome EnsureEpicOutcome
	// Entry is populated when Outcome is EnsureAdded or EnsureAlreadyDrained.
	Entry Entry
	// Record is the resolved epic record (canonical id).
	Record beads.Record
	// ConflictingID is the epic itself (EnsureAlreadyDrained), the active
	// parent drain (EnsureBeneathActiveDrain) or the contained drain
	// (EnsureContainsActiveDrain).
	ConflictingID string
	// Unfinished is the shared tracker listing snapshot, set when the listing
	// was read (always for EnsureAdded and EnsureNoUnfinishedChildren).
	Unfinished []beads.Record
	// Focuses is the active drain ids after the operation, in journal order;
	// on EnsureAdded the new epic is last.
	Focuses []string
}

// ensureAdmissionRounds bounds EnsureEpic's locked rounds. Every round but the
// last re-checks newly added drains outside the focus lock; the last re-checks
// them under it, so admission always ends in a write or a skip.
const ensureAdmissionRounds = 3

// maxParentLevels bounds how many ancestors an overlap walk fetches.
const maxParentLevels = 16

var errWalkTooDeep = errors.New("parent chain deeper than the overlap walk's bound")

// EnsureEpic enrols an epic as a drain unless it is already one, overlaps an
// active drain, or has no unfinished non-epic children. It is safe to call
// repeatedly and concurrently with `drain add`: it serialises on the focus
// admission lock and re-reads the board under it.
func EnsureEpic(st *store.Store, client beads.Client, req EnsureEpicRequest) (EnsureEpicResult, error) {
	if req.MaxPriority != nil && (*req.MaxPriority < 0 || *req.MaxPriority > 4) {
		return EnsureEpicResult{}, ErrCeilingRange
	}
	record, err := client.Show(req.ID)
	if err != nil {
		return EnsureEpicResult{}, fmt.Errorf("show %s: %w", req.ID, err)
	}
	if record.ID != "" {
		req.ID = record.ID
	}
	if !selection.IsEpic(selection.ParseBead(record)) {
		return EnsureEpicResult{}, ErrNotEpic
	}
	if _, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(record.Status))]; refused {
		return EnsureEpicResult{}, ErrClosed
	}
	e := ensurer{st: st, client: client, req: req, record: record, listing: beads.NewListing(client)}
	board, err := st.LoadBoard()
	if err != nil {
		return EnsureEpicResult{}, fmt.Errorf("load board: %w", err)
	}
	if res, done, err := e.decide(board, board.Focuses); done || err != nil {
		return res, err
	}
	unfinished, err := e.listing.Get()
	if err != nil {
		return EnsureEpicResult{}, fmt.Errorf("list unfinished: %w", err)
	}
	if countNonEpicDescendants(unfinished, req.ID) == 0 {
		res := e.result(EnsureNoUnfinishedChildren, board)
		res.Unfinished = unfinished
		return res, nil
	}
	checked := board.Focuses
	for round := 1; ; round++ {
		res, added, fresh, err := e.round(checked, round == ensureAdmissionRounds)
		if err != nil || added == nil {
			return res, err
		}
		// Drains appeared since checked: check just those with no lock held,
		// since the check calls the tracker, then try again.
		if res, done, err := e.checkOverlap(added, fresh); done || err != nil {
			return res, err
		}
		checked = fresh.Focuses
	}
}

type ensurer struct {
	st      *store.Store
	client  beads.Client
	req     EnsureEpicRequest
	record  beads.Record
	listing *beads.Listing
}

// result builds a result for outcome from board, with Focuses and, when the
// epic is a drain there, Entry populated.
func (e ensurer) result(outcome EnsureEpicOutcome, board model.Board) EnsureEpicResult {
	res := EnsureEpicResult{Outcome: outcome, Record: e.record, Focuses: focusEpics(board.Focuses)}
	for _, entry := range Entries(board) {
		if entry.ID == e.req.ID {
			res.Entry = entry
		}
	}
	return res
}

// decide is the already-drained and overlap decision on board, checking
// active (the drains not yet checked). done reports a final skip outcome.
func (e ensurer) decide(board model.Board, active []model.Focus) (EnsureEpicResult, bool, error) {
	if _, ok := focusDrain(board.Focuses, e.req.ID); ok {
		res := e.result(EnsureAlreadyDrained, board)
		res.ConflictingID = e.req.ID
		return res, true, nil
	}
	return e.checkOverlap(active, board)
}

// checkOverlap reports whether the epic sits beneath, or contains, a drain in
// active, with Focuses taken from board.
func (e ensurer) checkOverlap(active []model.Focus, board model.Board) (EnsureEpicResult, bool, error) {
	if len(active) == 0 {
		return EnsureEpicResult{}, false, nil
	}
	parent, err := e.beneath(active)
	if err != nil {
		return EnsureEpicResult{}, false, err
	}
	if parent != "" {
		res := e.result(EnsureBeneathActiveDrain, board)
		res.ConflictingID = parent
		return res, true, nil
	}
	child, err := e.contains(active)
	if err != nil {
		return EnsureEpicResult{}, false, err
	}
	if child != "" {
		res := e.result(EnsureContainsActiveDrain, board)
		res.ConflictingID = child
		return res, true, nil
	}
	return EnsureEpicResult{}, false, nil
}

// round is one locked round. Under the lock it re-reads the board; an epic
// that is already a drain there, or an overlap with drains added since
// checked on the last round, ends it with a skip. With no drain added (or
// after the last round's check) it appends focus.set and returns EnsureAdded.
// Otherwise it writes nothing and returns the added drains and the fresh
// board for the caller to check unlocked and retry against.
func (e ensurer) round(checked []model.Focus, last bool) (res EnsureEpicResult, added []model.Focus, fresh model.Board, err error) {
	release, err := e.st.LockFocusAdmission()
	if err != nil {
		return EnsureEpicResult{}, nil, model.Board{}, fmt.Errorf("lock admission: %w", err)
	}
	defer release()
	board, err := e.st.LoadBoard()
	if err != nil {
		return EnsureEpicResult{}, nil, model.Board{}, fmt.Errorf("load board: %w", err)
	}
	if _, ok := focusDrain(board.Focuses, e.req.ID); ok {
		res := e.result(EnsureAlreadyDrained, board)
		res.ConflictingID = e.req.ID
		return res, nil, board, nil
	}
	if newer := focusesAddedSince(checked, board.Focuses); len(newer) > 0 {
		if !last {
			return EnsureEpicResult{}, newer, board, nil
		}
		if res, done, err := e.checkOverlap(newer, board); done || err != nil {
			return res, nil, board, err
		}
	}
	data := map[string]any{"epic": e.req.ID, "set_by": e.req.SetBy, "note": e.req.Note, "trace_id": telemetry.NewTraceID().String(), events.FocusSetModeKey: events.FocusSetModeAdd}
	if e.req.MaxPriority != nil {
		data[events.FocusSetMaxPriorityKey] = *e.req.MaxPriority
	}
	if _, err := e.st.Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
		return EnsureEpicResult{}, nil, board, fmt.Errorf("record drain: %w", err)
	}
	after, err := e.st.LoadBoard()
	if err != nil {
		return EnsureEpicResult{}, nil, board, fmt.Errorf("load board: %w", err)
	}
	res = e.result(EnsureAdded, after)
	if res.Entry.ID == "" {
		return EnsureEpicResult{}, nil, board, errors.New("recorded drain missing")
	}
	unfinished, err := e.listing.Get()
	if err != nil {
		return EnsureEpicResult{}, nil, board, fmt.Errorf("list unfinished: %w", err)
	}
	res.Unfinished = unfinished
	return res, nil, board, nil
}

// beneath returns the drain in active that is an ancestor of the epic, or "".
// Within the walk's bound the parent chain decides, whatever the beads'
// status; past it, unfinished-subtree membership does.
func (e ensurer) beneath(active []model.Focus) (string, error) {
	epics := focusEpics(active)
	found, err := walkParents(e.client, e.record, func(id string) bool { return slices.Contains(epics, id) })
	if errors.Is(err, errWalkTooDeep) {
		unfinished, lerr := e.listing.Get()
		if lerr != nil {
			return "", fmt.Errorf("list unfinished: %w", lerr)
		}
		for _, d := range active {
			if slices.ContainsFunc(beads.SubtreeOf(unfinished, d.Epic), func(r beads.Record) bool { return r.ID == e.req.ID }) {
				return d.Epic, nil
			}
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return found, nil
}

// contains returns the drain in active that the epic is an ancestor of, or "".
func (e ensurer) contains(active []model.Focus) (string, error) {
	for _, d := range active {
		dr, err := e.client.Show(d.Epic)
		if err != nil {
			return "", fmt.Errorf("show %s: %w", d.Epic, err)
		}
		found, err := walkParents(e.client, dr, func(id string) bool { return id == e.req.ID })
		if errors.Is(err, errWalkTooDeep) {
			unfinished, lerr := e.listing.Get()
			if lerr != nil {
				return "", fmt.Errorf("list unfinished: %w", lerr)
			}
			if slices.ContainsFunc(beads.SubtreeOf(unfinished, e.req.ID), func(r beads.Record) bool { return r.ID == d.Epic }) {
				return d.Epic, nil
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if found != "" {
			return d.Epic, nil
		}
	}
	return "", nil
}

// walkParents hit-checks from's ancestors nearest first and returns the first
// one hit accepts. It Shows at most maxParentLevels ancestors, never one
// twice; a parent cycle ends the walk with no hit. When the chain continues
// past the bound without a hit it returns errWalkTooDeep.
func walkParents(client beads.Client, from beads.Record, hit func(string) bool) (string, error) {
	seen := map[string]bool{}
	if from.ID != "" {
		seen[from.ID] = true
	}
	cur := from.Parent
	for level := 0; cur != ""; level++ {
		if seen[cur] {
			return "", nil
		}
		if hit(cur) {
			return cur, nil
		}
		if level == maxParentLevels {
			return "", errWalkTooDeep
		}
		seen[cur] = true
		rec, err := client.Show(cur)
		if err != nil {
			return "", fmt.Errorf("show %s: %w", cur, err)
		}
		cur = rec.Parent
	}
	return "", nil
}

func countNonEpicDescendants(unfinished []beads.Record, epic string) int {
	n := 0
	for _, r := range beads.SubtreeOf(unfinished, epic) {
		if !selection.IsEpic(selection.ParseBead(r)) {
			n++
		}
	}
	return n
}

func focusDrain(focuses []model.Focus, epic string) (model.Focus, bool) {
	for _, f := range focuses {
		if f.Epic == epic {
			return f, true
		}
	}
	return model.Focus{}, false
}

func focusEpics(focuses []model.Focus) []string {
	epics := make([]string, 0, len(focuses))
	for _, f := range focuses {
		epics = append(epics, f.Epic)
	}
	return epics
}

// focusesAddedSince returns the drains in now whose epic is not a drain in before.
func focusesAddedSince(before, now []model.Focus) []model.Focus {
	var added []model.Focus
	for _, f := range now {
		if _, ok := focusDrain(before, f.Epic); !ok {
			added = append(added, f)
		}
	}
	return added
}
