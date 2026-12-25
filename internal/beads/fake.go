package beads

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

var (
	_ Client  = (*Fake)(nil)
	_ Creator = (*Fake)(nil)
)

// Fake is the in-memory double for Client. It is a NON-TEST file (fake.go,
// not fake_test.go) on purpose: Go cannot import a _test.go file across packages, and other
// packages import this Fake to drive the reconciler without a real `bd`.
//
// Every field is exported so a test can configure it inline.
//
// NO NON-TEST FILE OUTSIDE THIS ONE NAMES AN EXPORTED PACKAGE-LEVEL
// SYMBOL THIS FILE DECLARES — enforced by fake_containment_test.go in
// this package, which scans every fake.go in the module. Another
// fake.go is bound by it too; a _test.go, here or in any package, is
// free to name them, which is what this file being a non-test file is
// FOR.
//
// This file's UNEXPORTED package-level names are guarded too, but only
// within package beads: a non-test file here that names one of this
// file's unexported package-level helpers is reported. Outside the
// guard's scope: this file's methods, its unexported names as seen from
// another package, and everything in this file as seen from this file
// (the guard never scans a fake.go against its own symbols, either
// half). The same guard rejects a fake.go in package main outright, and
// rejects a package-level init() in any fake family file: an init() here
// assigning to a var declared in beads.go would name no symbol of this
// file from outside it, so no position the symbol scans visit would carry
// the reach.
type Fake struct {
	MetadataErr    map[string]error
	MetadataWrites map[string][]json.RawMessage
	ReadyBeads     []Record
	Claimed        []string
	Released       []string
	Blocked        []string
	// Closed is every id closed either by WorkerCloses or by Close, in
	// call order.
	Closed   []string
	Statuses map[string]string
	// BlockedReasons is bead id -> the reason text passed to the most recent
	// Block call. Keyed lookup only; never ranged.
	BlockedReasons map[string]string
	// ReleasedReasons is bead id -> the reason text passed to the most
	// recent Release call. Keyed lookup only; never ranged.
	ReleasedReasons map[string]string
	// BlockersByBead is bead id -> the open beads blocking it, as `bd show`
	// reports them. Keyed lookup only; never ranged.
	BlockersByBead map[string][]string
	// Notes is bead id -> every text passed to Note, in order. Only DIRECT
	// calls: the real Client writes the reason of a Release/Block as a note
	// too, but those are already captured by ReleasedReasons/BlockedReasons.
	// Keyed lookup only; never ranged.
	Notes map[string][]string
	// LabelsAdded is bead id -> labels passed to AddLabel, in order. Keyed
	// lookup only; never ranged.
	LabelsAdded map[string][]string
	// LabelsRemoved is bead id -> labels passed to RemoveLabel, in order.
	// Keyed lookup only; never ranged.
	LabelsRemoved map[string][]string
	// Comments is bead id -> texts passed to Comment, in order. Keyed lookup
	// only; never ranged.
	Comments map[string][]string
	// LabelError, when set, is returned by AddLabel and RemoveLabel, which
	// then record nothing.
	LabelError error
	// CommentError, when set, is returned by Comment, which then records
	// nothing.
	CommentError error
	// CommentErrors is bead id -> the error Comment returns for that id
	// (checked before CommentError); nothing is recorded. Keyed lookup only.
	CommentErrors map[string]error
	// ShowErrors is bead id -> the error Show returns for that id (checked
	// before ReadError). Keyed lookup only.
	ShowErrors map[string]error
	// UnfinishedErr, when set, is returned by Unfinished (and so by Subtree,
	// which reads through it), checked before ReadError. Show, FocusTree,
	// ClosedSince and ResearchGoals ignore it: it is a listing outage with
	// the per-bead reads still up. Use an errs.Beadsf error (a scheduler-kind
	// error, as the drain tests do): a plain error makes resolveDrains fail
	// the whole tick instead of reporting.
	UnfinishedErr error
	// ClaimError, when set, is returned by Claim instead of recording it.
	ClaimError error
	// ClaimLands, with ClaimError set, records the claim (Claimed, Statuses
	// in_progress) BEFORE returning ClaimError: a bd whose claim exits
	// non-zero after committing.
	ClaimLands bool
	// ClaimCalls is every id Claim was called with, in call order, whatever
	// the outcome.
	ClaimCalls []string
	// CloseErr is bead id -> the error Close returns for that id instead of
	// closing it; Close then records nothing. The failure persists on every
	// call until the test deletes the entry. Keyed lookup only; never ranged.
	CloseErr map[string]error
	// CloseReasons is bead id -> the reason text passed to the most recent
	// successful Close call. Keyed lookup only; never ranged.
	CloseReasons map[string]string
	// Records is bead id -> the record `bd show` returns for it. A bead
	// nobody registered is reported as an ordinary open task (see Show),
	// which is what the vast majority of the suite wants without saying so.
	// Keyed lookup only; never ranged.
	Records map[string]Record
	// ChildrenByParent is parent id -> its children's records, at one
	// level. A tree is far easier to state this way than as the flat
	// listing `bd list` returns, so Unfinished flattens it — stamping each
	// record's Parent — rather than making every test spell the same tree
	// out sideways.
	//
	// Unfinished RANGES over this map in SORTED parent-id order to build a
	// flat listing, and that listing's order is the input to SubtreeOf's
	// BFS — so it is OBSERVABLE OUTPUT. Sorting the keys is what makes the
	// listing deterministic: a bare Go map range would randomize it and
	// make the subtree order flap from run to run. Every OTHER map on this
	// type is keyed-lookup only.
	//
	// A record here is where a test SEEDS the listing's blocking edges: give
	// it list-shape dependencies (WithBlockedBy, or WithField("dependencies",
	// ...) for any other type) and Unfinished returns them deep-copied on
	// the record, exactly as `bd list --json` would, for BlockingEdges.
	ChildrenByParent map[string][]Record
	// LateChildren is parent id -> children that Children reports but
	// Unfinished does not: a bead reparented under the parent after the
	// tick's listing was taken, which only a fresh per-epic read sees.
	// Keyed lookup only; never ranged.
	LateChildren map[string][]Record
	// ChildrenErrors is bead id -> the error Children returns for that id
	// (checked before ReadError). Keyed lookup only.
	ChildrenErrors map[string]error
	// ChildrenCalls is every id Children was called with, in call order,
	// whatever the outcome.
	ChildrenCalls []string
	// ResearchRoots is goal bead -> the Research root naming it, returned by
	// ResearchGoals. Keyed lookup only; never ranged in an observable order.
	ResearchRoots map[string]string
	// ReadError, when set, is returned by Show/Unfinished/FocusTree/
	// ClosedSince/ResearchGoals instead of answering (UnfinishedErr and
	// ShowErrors take precedence in their methods) — a tracker that is down, which
	// focus has to survive without silently ending itself.
	ReadError error
	// FocusTreeCalls is every roots argument FocusTree received, in call order (cloned).
	FocusTreeCalls [][]string
	// ClosedSinceCalls is every ClosedSince call, in call order (labels cloned).
	ClosedSinceCalls []ClosedSinceCall
	// CreateError, when set, is returned by CreateChild instead of creating a bead.
	CreateError error
	// Created records every CreateChild request in call order (cloned).
	Created []CreateRequest
	// DetachErr, when set, is returned by DetachChildToDiscoveredFrom, which
	// then changes nothing (the call is still recorded).
	DetachErr error
	// DetachCalls is every DetachChildToDiscoveredFrom call, in call order,
	// whatever the outcome.
	DetachCalls []DetachCall
	// nextCreatedID is a monotonic counter for deterministic Fake.CreateChild IDs.
	nextCreatedID int
}

// ClosedSinceCall is one recorded ClosedSince call.
type ClosedSinceCall struct {
	Since  time.Time
	Labels []string
}

// DetachCall is one recorded DetachChildToDiscoveredFrom call.
type DetachCall struct {
	Child  string
	Parent string
}

// NewFake returns a Fake with every map initialised, so a caller can write
// to any field without a nil-map panic.
func NewFake() *Fake {
	return &Fake{
		MetadataErr:     map[string]error{},
		MetadataWrites:  map[string][]json.RawMessage{},
		ReadyBeads:      []Record{},
		Claimed:         []string{},
		Released:        []string{},
		Blocked:         []string{},
		Closed:          []string{},
		ClaimCalls:      []string{},
		Statuses:        map[string]string{},
		BlockedReasons:  map[string]string{},
		ReleasedReasons: map[string]string{},
		BlockersByBead:  map[string][]string{},
		Notes:           map[string][]string{},
		LabelsAdded:     map[string][]string{},
		LabelsRemoved:   map[string][]string{},
		Comments:        map[string][]string{},
		Records:         map[string]Record{},
		ResearchRoots:   map[string]string{},
		LateChildren:    map[string][]Record{},
		ChildrenErrors:  map[string]error{},
		ChildrenCalls:   []string{},
		CloseErr:        map[string]error{},
		CloseReasons:    map[string]string{},

		ChildrenByParent: map[string][]Record{},
		Created:          []CreateRequest{},
	}
}

// Ready returns deep copies of ReadyBeads, so a caller mutating a returned
// Record (or its Labels, Dependencies or Priority) cannot reach back into the
// Fake's own store.
func (f *Fake) Ready() ([]Record, error) {
	out := make([]Record, len(f.ReadyBeads))
	for i, record := range f.ReadyBeads {
		out[i] = cloneRecord(record)
	}
	return out, nil
}

// Show returns ReadError if set; otherwise a deep copy of Records[id], or, if
// that record is ABSENT OR HAS NO ID, an ordinary open task record built by
// Bead(id, "Do a thing"). An explicitly-registered
// empty record falls back to the default exactly like a missing one — so
// `Records["x"] = Record{}` is treated as "nothing registered" rather than
// shown verbatim with no id.
//
// The record's Status is then OVERWRITTEN with statusOf(id), because Statuses
// is the live one: a test that closes a bead through WorkerCloses must not
// have to remember to edit Records too.
func (f *Fake) Show(id string) (Record, error) {
	if err := f.ShowErrors[id]; err != nil {
		return Record{}, err
	}
	if f.ReadError != nil {
		return Record{}, f.ReadError
	}
	record := Bead(id, "Do a thing")
	if r, ok := f.Records[id]; ok && r.ID != "" {
		record = cloneRecord(r)
	}
	record.Status = f.statusOf(id)
	if blockers := f.BlockersByBead[id]; len(blockers) > 0 {
		existing := make(map[string]struct{}, len(record.Dependencies))
		for _, dep := range record.Dependencies {
			if strings.EqualFold(dep.DependencyType, BlockingDependency) {
				existing[dep.ID] = struct{}{}
			}
		}
		for _, b := range blockers {
			if _, ok := existing[b]; ok {
				continue
			}
			record.Dependencies = append(record.Dependencies, Dependency{
				ID:             b,
				DependencyType: BlockingDependency,
				Status:         StatusOpen,
			})
		}
	}
	return record, nil
}

// ShowBounded is Show: the fake has no timeout to bound.
func (f *Fake) ShowBounded(id string) (Record, error) { return f.Show(id) }

// Unfinished returns ReadError if set; otherwise ChildrenByParent flattened
// in ascending parent-id (sorted key) order — for each parent key in that
// order, and each record under it in order, a deep copy of the record with
// Parent stamped —
// DROPPING any whose statusOf is "closed", exactly as `bd list`'s own
// default does, so a test ends an epic by closing its beads rather than by
// editing the tree out from under itself.
func (f *Fake) Unfinished() ([]Record, error) {
	if f.UnfinishedErr != nil {
		return nil, f.UnfinishedErr
	}
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	out := []Record{}
	for _, parent := range slices.Sorted(maps.Keys(f.ChildrenByParent)) {
		for _, record := range f.ChildrenByParent[parent] {
			copied := cloneRecord(record)
			if f.statusOf(copied.ID) == StatusClosed {
				continue
			}
			copied.Parent = parent
			out = append(out, copied)
		}
	}
	return out, nil
}

// flattenAll is ChildrenByParent flattened in ascending parent-id order, closed
// beads KEPT, each record deep-copied with Status stamped from statusOf (so a
// bead a test closed through WorkerCloses reads as closed) and Parent stamped.
func (f *Fake) flattenAll() []Record {
	out := []Record{}
	for _, parent := range slices.Sorted(maps.Keys(f.ChildrenByParent)) {
		for _, record := range f.ChildrenByParent[parent] {
			copied := cloneRecord(record)
			copied.Status = f.statusOf(copied.ID)
			copied.Parent = parent
			out = append(out, copied)
		}
	}
	return out
}

// FocusTree runs CLI.FocusTree's own walk (FocusTreeOf) over the Fake's
// listing: each root's own record, then every descendant of every root at any
// depth, any status. It records roots in FocusTreeCalls first, then returns
// ReadError if set.
func (f *Fake) FocusTree(roots []string) ([]Record, error) {
	f.FocusTreeCalls = append(f.FocusTreeCalls, slices.Clone(roots))
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	return FocusTreeOf(f.flattenAll(), roots), nil
}

// ClosedSince mirrors bd's count: closed beads whose ClosedAt is not before
// since (inclusive bound) and that carry a label exactly equal (case-sensitive)
// to a non-empty entry of labels. It records the call first, then returns
// ReadError if set.
func (f *Fake) ClosedSince(since time.Time, labels []string) (int, error) {
	f.ClosedSinceCalls = append(f.ClosedSinceCalls, ClosedSinceCall{Since: since, Labels: slices.Clone(labels)})
	if f.ReadError != nil {
		return 0, f.ReadError
	}
	n := 0
	for _, r := range f.flattenAll() {
		if r.Status != StatusClosed {
			continue
		}
		t, err := time.Parse(time.RFC3339, r.ClosedAt)
		if err != nil || t.Before(since) {
			continue
		}
		if slices.ContainsFunc(r.Labels, func(l string) bool { return l != "" && slices.Contains(labels, l) }) {
			n++
		}
	}
	return n, nil
}

// ResearchGoals returns ReadError if set; otherwise a copy of ResearchRoots.
func (f *Fake) ResearchGoals() (map[string]string, error) {
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	out := map[string]string{}
	maps.Copy(out, f.ResearchRoots)
	return out, nil
}

// Subtree drives the REAL walk (SubtreeOf) over Unfinished(). Deliberately
// not a second traversal — see SubtreeOf's own doc comment for why.
func (f *Fake) Subtree(root string) ([]Record, error) {
	unfinished, err := f.Unfinished()
	if err != nil {
		return nil, err
	}
	return SubtreeOf(unfinished, root), nil
}

// Children records id in ChildrenCalls, then returns ChildrenErrors[id] or
// ReadError if set (UnfinishedErr does not reach it: a fresh per-bead read,
// like Show). Otherwise it is deep copies of ChildrenByParent[id] followed by
// LateChildren[id], each with Parent stamped, DROPPING any whose statusOf is
// "closed", as CLI.Children does.
func (f *Fake) Children(id string) ([]Record, error) {
	f.ChildrenCalls = append(f.ChildrenCalls, id)
	if err := f.ChildrenErrors[id]; err != nil {
		return nil, err
	}
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	out := []Record{}
	for _, record := range slices.Concat(f.ChildrenByParent[id], f.LateChildren[id]) {
		copied := cloneRecord(record)
		if f.statusOf(copied.ID) == StatusClosed {
			continue
		}
		copied.Parent = id
		out = append(out, copied)
	}
	return out, nil
}

// Claim records the call in ClaimCalls, then returns ClaimError if set
// (first recording the claim when ClaimLands); otherwise appends id to
// Claimed and sets its status to "in_progress".
func (f *Fake) Claim(id string) error {
	f.ClaimCalls = append(f.ClaimCalls, id)
	if f.ClaimError != nil {
		if f.ClaimLands {
			f.Claimed = append(f.Claimed, id)
			f.Statuses[id] = StatusInProgress
		}
		return f.ClaimError
	}
	f.Claimed = append(f.Claimed, id)
	f.Statuses[id] = StatusInProgress
	return nil
}

// Release appends id to Released, sets its status to "open", and records
// reason (the empty string when none was given).
func (f *Fake) Release(id, reason string) error {
	f.Released = append(f.Released, id)
	f.Statuses[id] = StatusOpen
	f.ReleasedReasons[id] = reason
	return nil
}

// Block appends id to Blocked, sets its status to "blocked", and records
// reason (the empty string when none was given).
func (f *Fake) Block(id, reason string) error {
	f.Blocked = append(f.Blocked, id)
	f.Statuses[id] = StatusBlocked
	f.BlockedReasons[id] = reason
	return nil
}

// Close returns CloseErr[id] when that entry is non-nil, recording
// nothing; otherwise appends id to Closed, sets its status to "closed"
// (so Unfinished drops it and Show/StatusOf report it closed) and records
// reason in CloseReasons. An empty or whitespace-only id is refused as
// errs.ErrBeads, recording nothing, exactly as CLI.Close refuses it.
func (f *Fake) Close(id, reason string) error {
	if strings.TrimSpace(id) == "" {
		return errs.Beadsf("close: empty bead id")
	}
	if err := f.CloseErr[id]; err != nil {
		return err
	}
	f.Closed = append(f.Closed, id)
	f.Statuses[id] = StatusClosed
	f.CloseReasons[id] = reason
	return nil
}

// DetachChildToDiscoveredFrom records the call, then returns DetachErr if
// set, changing nothing. An empty or self-referential pair is refused as
// errs.ErrBeads, as CLI refuses it. Otherwise it mirrors the detachment: the
// child leaves ChildrenByParent[parentID] and LateChildren[parentID] (so
// Children, Unfinished and Subtree stop reporting it under the parent), the
// parent leaves BlockersByBead[childID] and the child's registered record's
// blocking edges to it, and the child's record (a default one when none is
// registered) gains a discovered-from dependency on the parent. Detaching an
// already-detached child succeeds, as a retry does against the real clients.
func (f *Fake) DetachChildToDiscoveredFrom(childID, parentID string) error {
	f.DetachCalls = append(f.DetachCalls, DetachCall{Child: childID, Parent: parentID})
	if f.DetachErr != nil {
		return f.DetachErr
	}
	childID, parentID = strings.TrimSpace(childID), strings.TrimSpace(parentID)
	if childID == "" || parentID == "" {
		return errs.Beadsf("detach child: empty bead id")
	}
	if childID == parentID {
		return errs.Beadsf("detach child: %s cannot be its own parent", childID)
	}
	isChild := func(r Record) bool { return r.ID == childID }
	if kids, ok := f.ChildrenByParent[parentID]; ok {
		f.ChildrenByParent[parentID] = slices.DeleteFunc(slices.Clone(kids), isChild)
	}
	if kids, ok := f.LateChildren[parentID]; ok {
		f.LateChildren[parentID] = slices.DeleteFunc(slices.Clone(kids), isChild)
	}
	if blockers, ok := f.BlockersByBead[childID]; ok {
		f.BlockersByBead[childID] = slices.DeleteFunc(slices.Clone(blockers), func(b string) bool { return b == parentID })
	}
	record := Bead(childID, "Do a thing")
	if r, ok := f.Records[childID]; ok && r.ID != "" {
		record = cloneRecord(r)
	}
	record.Dependencies = slices.DeleteFunc(record.Dependencies, func(d Dependency) bool {
		return d.ID == parentID && strings.EqualFold(d.DependencyType, BlockingDependency)
	})
	if record.Parent == parentID {
		record.Parent = ""
	}
	record.Dependencies = append(record.Dependencies, Dependency{
		ID:             parentID,
		DependencyType: DiscoveredFromDependency,
		Status:         f.statusOf(parentID),
	})
	f.Records[childID] = record
	return nil
}

// WorkerCloses simulates the PANE closing its own bead — the completion
// signal. It is deliberately distinct from Close, which is the scheduler's
// own close through the Client (e.g. a finished epic), and it never
// consults CloseErr.
func (f *Fake) WorkerCloses(id string) {
	f.Closed = append(f.Closed, id)
	f.Statuses[id] = StatusClosed
}

// StatusOf returns Statuses[id], or "open" when id has no recorded status.
func (f *Fake) StatusOf(id string) (string, error) {
	return f.statusOf(id), nil
}

func (f *Fake) statusOf(id string) string {
	if status, ok := f.Statuses[id]; ok {
		return status
	}
	return StatusOpen
}

// Blockers returns a copy of BlockersByBead[id].
func (f *Fake) Blockers(id string) ([]string, error) {
	existing := f.BlockersByBead[id]
	out := make([]string, len(existing))
	copy(out, existing)
	return out, nil
}

// Note appends text to Notes[id].
func (f *Fake) Note(id, text string) error {
	f.Notes[id] = append(f.Notes[id], text)
	return nil
}

// AddLabel appends label to LabelsAdded[id] and, when Records[id] exists and
// lacks it, to that record's Labels so a later Show sees it.
func (f *Fake) AddLabel(id, label string) error {
	if f.LabelError != nil {
		return f.LabelError
	}
	f.LabelsAdded[id] = append(f.LabelsAdded[id], label)
	if rec, ok := f.Records[id]; ok {
		for _, have := range rec.Labels {
			if have == label {
				return nil
			}
		}
		rec.Labels = append(append([]string{}, rec.Labels...), label)
		f.Records[id] = rec
	}
	return nil
}

// RemoveLabel appends label to LabelsRemoved[id] and removes it from
// Records[id].Labels when present.
func (f *Fake) RemoveLabel(id, label string) error {
	if f.LabelError != nil {
		return f.LabelError
	}
	f.LabelsRemoved[id] = append(f.LabelsRemoved[id], label)
	if rec, ok := f.Records[id]; ok {
		kept := []string{}
		for _, have := range rec.Labels {
			if have != label {
				kept = append(kept, have)
			}
		}
		rec.Labels = kept
		f.Records[id] = rec
	}
	return nil
}

// Comment appends text to Comments[id].
func (f *Fake) Comment(id, text string) error {
	if err := f.CommentErrors[id]; err != nil {
		return err
	}
	if f.CommentError != nil {
		return f.CommentError
	}
	f.Comments[id] = append(f.Comments[id], text)
	return nil
}

// cloneRecord returns a deep copy of r: Labels, Dependencies, Metadata and
// Priority are fresh, so the copy shares no mutable state with the Fake's store. A nil
// slice stays nil (bd's JSON null), an empty one stays empty.
func cloneRecord(r Record) Record {
	out := r
	if r.Labels != nil {
		out.Labels = append([]string{}, r.Labels...)
	}
	if r.Dependencies != nil {
		out.Dependencies = append([]Dependency{}, r.Dependencies...)
	}
	if r.Priority != nil {
		p := *r.Priority
		out.Priority = &p
	}
	if r.Metadata != nil {
		out.Metadata = append(json.RawMessage{}, r.Metadata...)
	}
	return out
}

// BeadOption customises one field of a Bead-built Record away from its
// default.
type BeadOption func(*Record)

// WithStatus overrides the default "open" status.
func WithStatus(status string) BeadOption {
	return func(r *Record) { r.Status = status }
}

// WithPriority overrides the default priority of 1.
func WithPriority(priority int) BeadOption {
	return func(r *Record) {
		p := priority
		r.Priority = &p
	}
}

// WithLabels overrides the default labels of ["auto"]. It accepts the shapes
// a test naturally writes: nil (bd's JSON null — no labels), a []string
// (copied), or a []any whose elements are all strings (converted). Anything
// else PANICS naming the type: real bd emits labels only as a list of
// strings, so a Fake holding another shape would be a double the CLI decoder
// could never produce — the CLI refuses that record with errs.ErrBeads.
func WithLabels(labels any) BeadOption {
	converted := labelsFrom(labels)
	return func(r *Record) { r.Labels = cloneRecord(Record{Labels: converted}).Labels }
}

// labelsFrom converts WithLabels' argument; see its doc comment.
func labelsFrom(labels any) []string {
	switch t := labels.(type) {
	case nil:
		return nil
	case []string:
		return append([]string{}, t...)
	case []any:
		out := make([]string, len(t))
		for i, item := range t {
			s, ok := item.(string)
			if !ok {
				panic(fmt.Sprintf("beads: fake labels element %d is %T, want string", i, item))
			}
			out[i] = s
		}
		return out
	default:
		panic(fmt.Sprintf("beads: fake labels are %T, want nil, []string or []any of strings", labels))
	}
}

// WithCreatedAt overrides the default created_at of "2026-01-01".
func WithCreatedAt(createdAt string) BeadOption {
	return func(r *Record) { r.CreatedAt = createdAt }
}

// WithMetadata sets Metadata to a copy of raw.
func WithMetadata(raw json.RawMessage) BeadOption {
	return func(r *Record) { r.Metadata = json.RawMessage(append([]byte{}, raw...)) }
}

// WithDeployRun sets Metadata to {"deploy_run": run}, the shape `bd` emits for
// a deploy bead filed with --metadata.
func WithDeployRun(run string) BeadOption {
	raw, err := json.Marshal(map[string]string{DeployRunKey: run})
	if err != nil {
		panic(err)
	}
	return func(r *Record) { r.Metadata = json.RawMessage(append([]byte{}, raw...)) }
}

// WithBlockedBy appends one `bd list --json`-shape dependency per blocker,
// {issue_id: the record's id, depends_on_id: blocker, type: "blocks"}, in
// argument order — the shape BlockingEdges reads from Unfinished. The
// record's id is read when the option applies, so put any WithField("id")
// before it.
func WithBlockedBy(blockers ...string) BeadOption {
	copied := slices.Clone(blockers)
	return func(r *Record) {
		for _, blocker := range copied {
			r.Dependencies = append(r.Dependencies,
				Dependency{IssueID: r.ID, DependsOnID: blocker, Type: BlockingDependency})
		}
	}
}

// WithCausedBy appends one `bd list --json`-shape non-blocking caused-by
// dependency per cause, {issue_id: the record's id, depends_on_id: cause,
// type: "caused-by"}, in argument order.
func WithCausedBy(causes ...string) BeadOption {
	copied := slices.Clone(causes)
	return func(r *Record) {
		for _, cause := range copied {
			r.Dependencies = append(r.Dependencies,
				Dependency{IssueID: r.ID, DependsOnID: cause, Type: CausedByDependency})
		}
	}
}

// WithField sets one Record field by its bd JSON key. It supports exactly the keys Record
// decodes: "id", "title", "description", "external_ref", "notes", "status",
// "issue_type", "created_at", "parent" and "metadata" (value a string;
// metadata is raw JSON text), "priority" (an int), "labels" (as WithLabels)
// and "dependencies" (a []Dependency). Any other key, or a value of the wrong
// type, PANICS naming the key: the CLI decoder would ignore an unknown key
// and refuse a wrong-typed value, so silently accepting either here would
// make the Fake a double the real client disagrees with.
func WithField(key string, value any) BeadOption {
	str := func(set func(*Record, string)) BeadOption {
		s, ok := value.(string)
		if !ok {
			panic(fmt.Sprintf("beads: fake field %q wants a string, got %T", key, value))
		}
		return func(r *Record) { set(r, s) }
	}
	switch key {
	case "id":
		return str(func(r *Record, s string) { r.ID = s })
	case "title":
		return str(func(r *Record, s string) { r.Title = s })
	case "description":
		return str(func(r *Record, s string) { r.Description = s })
	case "external_ref":
		return str(func(r *Record, s string) { r.ExternalRef = s })
	case "notes":
		return str(func(r *Record, s string) { r.Notes = s })
	case "status":
		return str(func(r *Record, s string) { r.Status = s })
	case "issue_type":
		return str(func(r *Record, s string) { r.IssueType = s })
	case "created_at":
		return str(func(r *Record, s string) { r.CreatedAt = s })
	case "parent":
		return str(func(r *Record, s string) { r.Parent = s })
	case "metadata":
		return str(func(r *Record, s string) { r.Metadata = json.RawMessage(s) })
	case "priority":
		p, ok := value.(int)
		if !ok {
			panic(fmt.Sprintf("beads: fake field %q wants an int, got %T", key, value))
		}
		return WithPriority(p)
	case "labels":
		return WithLabels(value)
	case "dependencies":
		deps, ok := value.([]Dependency)
		if !ok {
			panic(fmt.Sprintf("beads: fake field %q wants a []beads.Dependency, got %T", key, value))
		}
		copied := cloneRecord(Record{Dependencies: deps}).Dependencies
		return func(r *Record) { r.Dependencies = cloneRecord(Record{Dependencies: copied}).Dependencies }
	default:
		panic(fmt.Sprintf("beads: fake field %q is not a Record field", key))
	}
}

// Bead returns one `bd ready`/`bd show`-shaped Record — the suite's SINGLE
// builder, deliberately shared: four modules once kept four copies with four
// different label defaults, which is precisely how a regression in an
// opt-in gate hides (a test that meant to prove "labelled beads are taken"
// passing because its local default happened to carry a different label).
//
// Defaults, applied before opts run: status "open", priority 1, labels
// ["auto"], created_at "2026-01-01". The result equals what a bd CLI call decodes from the same fields'
// JSON (pinned by this package's CLI-vs-Fake agreement test).
func Bead(id, title string, opts ...BeadOption) Record {
	priority := 1
	record := Record{
		ID:        id,
		Title:     title,
		Status:    StatusOpen,
		Priority:  &priority,
		Labels:    []string{"auto"},
		CreatedAt: "2026-01-01",
	}
	for _, opt := range opts {
		opt(&record)
	}
	return record
}

// SetMetadata records and applies an object metadata write.
func (f *Fake) SetMetadata(id string, metadata json.RawMessage) error {
	compact, err := compactMetadata(id, metadata)
	if err != nil {
		return err
	}
	if err = f.MetadataErr[id]; err != nil {
		return err
	}
	f.MetadataWrites[id] = append(f.MetadataWrites[id], append(json.RawMessage(nil), compact...))
	r, ok := f.Records[id]
	if !ok || r.ID == "" {
		r = Bead(id, "Do a thing")
	}
	r.Metadata = append(json.RawMessage(nil), compact...)
	f.Records[id] = r
	return nil
}

// CreateChild validates req, records it in Created, stores the new open child
// bead in Records and ChildrenByParent, and returns a deep copy.
func (f *Fake) CreateChild(req CreateRequest) (Record, error) {
	norm, err := normalizeCreateRequest(req)
	if err != nil {
		return Record{}, err
	}
	if f.CreateError != nil {
		return Record{}, f.CreateError
	}
	f.Created = append(f.Created, norm)
	f.nextCreatedID++
	id := fmt.Sprintf("fake-%d", f.nextCreatedID)
	if norm.Parent != "" {
		id = fmt.Sprintf("%s.c%d", norm.Parent, f.nextCreatedID)
	}
	priority := 2
	if norm.Priority != nil {
		priority = *norm.Priority
	}
	rec := Record{
		ID:          id,
		Title:       norm.Title,
		Description: norm.Description,
		Status:      StatusOpen,
		IssueType:   norm.IssueType,
		Priority:    &priority,
		Labels:      slices.Clone(norm.Labels),
		Parent:      norm.Parent,
		CreatedAt:   "2026-01-01",
	}
	for _, blocker := range norm.Blockers {
		rec.Dependencies = append(rec.Dependencies, Dependency{
			IssueID:     id,
			DependsOnID: blocker,
			Type:        BlockingDependency,
		})
	}
	if f.Records == nil {
		f.Records = map[string]Record{}
	}
	f.Records[id] = cloneRecord(rec)
	if norm.Parent != "" {
		if f.ChildrenByParent == nil {
			f.ChildrenByParent = map[string][]Record{}
		}
		f.ChildrenByParent[norm.Parent] = append(f.ChildrenByParent[norm.Parent], cloneRecord(rec))
	}
	return cloneRecord(rec), nil
}

// WithBuildTransition sets valid transition metadata on a test bead.
func WithBuildTransition(meta BuildTransitionMetadata) BeadOption {
	return func(r *Record) { r.Metadata, _ = MergeMetadataJSON(r.Metadata, BuildTransitionMetadataKey, meta) }
}

// WithRetiredRootMarker sets a retirement marker on a test bead.
func WithRetiredRootMarker(marker RetiredRootMarker) BeadOption {
	return func(r *Record) {
		r.Metadata, _ = MergeMetadataJSON(r.Metadata, BuildTransitionRetiredMetadataKey, marker)
	}
}
