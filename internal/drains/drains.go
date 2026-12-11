// Package drains provides journal-backed drain admission and inspection.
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

type Kind string

const (
	KindEpic Kind = "epic"
	KindBead Kind = "bead"
)

type Entry struct {
	ID                 string
	Kind               Kind
	MaxPriority        *int
	Note, SetAt, SetBy string
	Allowed            []string
	// Closeout is the epic's closeout in flight (its PR and release), nil when none.
	Closeout *model.EpicCloseout
}
type AddRequest struct {
	ID          string
	MaxPriority *int
	Note, SetBy string
}

var (
	ErrUnderActiveDrain    = errors.New("under active drain")
	ErrAlreadyDrained      = errors.New("already drained")
	ErrCeilingOnBead       = errors.New("ceiling on bead")
	ErrBeadNeedsDrainsMode = errors.New("bead needs drains mode")
	ErrNotDrained          = errors.New("not drained")
	ErrClosed              = errors.New("closed")
	ErrCeilingRange        = errors.New("ceiling outside 0..4")
)

func Entries(board model.Board) []Entry {
	out := make([]Entry, 0, len(board.Focuses))
	for _, f := range board.Focuses {
		kind := KindEpic
		if f.Bead {
			kind = KindBead
		}
		allowed := slices.Clone(f.Allowed)
		slices.Sort(allowed)
		entry := Entry{ID: f.Epic, Kind: kind, MaxPriority: f.MaxPriority, Note: f.Note, SetAt: f.SetAt, SetBy: f.SetBy, Allowed: allowed}
		if c, ok := board.EpicCloseouts[f.Epic]; ok {
			entry.Closeout = &c
		}
		out = append(out, entry)
	}
	return out
}
func List(st *store.Store) ([]Entry, error) {
	b, e := st.LoadBoard()
	if e != nil {
		return nil, fmt.Errorf("load board: %w", e)
	}
	return Entries(b), nil
}
func Add(st *store.Store, client beads.Client, cfg config.Config, req AddRequest) (Entry, error) {
	release, err := st.LockFocusAdmission()
	if err != nil {
		return Entry{}, fmt.Errorf("lock admission: %w", err)
	}
	defer release()
	r, err := client.Show(req.ID)
	if err != nil {
		return Entry{}, fmt.Errorf("show %s: %w", req.ID, err)
	}
	if r.ID != "" {
		req.ID = r.ID
	}
	if _, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(r.Status))]; refused {
		return Entry{}, ErrClosed
	}
	b, err := st.LoadBoard()
	if err != nil {
		return Entry{}, fmt.Errorf("load board: %w", err)
	}
	for _, f := range b.Focuses {
		if f.Epic == req.ID {
			return Entry{}, ErrAlreadyDrained
		}
	}
	epic := selection.IsEpic(selection.ParseBead(r))
	if !epic {
		if !cfg.DrainsMode() {
			return Entry{}, ErrBeadNeedsDrainsMode
		}
		if req.MaxPriority != nil {
			return Entry{}, ErrCeilingOnBead
		}
		seen := map[string]bool{}
		for id := req.ID; id != ""; {
			if seen[id] {
				return Entry{}, fmt.Errorf("parent cycle at %s", id)
			}
			seen[id] = true
			for _, f := range b.Focuses {
				if !f.Bead && f.Epic == id {
					return Entry{}, ErrUnderActiveDrain
				}
			}
			if id == req.ID {
				id = r.Parent
				continue
			}
			parent, e := client.Show(id)
			if e != nil {
				return Entry{}, fmt.Errorf("show parent %s: %w", id, e)
			}
			id = parent.Parent
		}
	}
	if req.MaxPriority != nil && (*req.MaxPriority < 0 || *req.MaxPriority > 4) {
		return Entry{}, ErrCeilingRange
	}
	data := map[string]any{"epic": req.ID, "set_by": req.SetBy, "note": req.Note, "trace_id": telemetry.NewTraceID().String(), events.FocusSetModeKey: events.FocusSetModeAdd}
	if !epic {
		data[events.FocusSetDrainKindKey] = events.FocusSetDrainKindBead
	}
	if req.MaxPriority != nil {
		data[events.FocusSetMaxPriorityKey] = *req.MaxPriority
	}
	if _, err = st.Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
		return Entry{}, fmt.Errorf("record drain: %w", err)
	}
	entries, err := List(st)
	if err != nil {
		return Entry{}, err
	}
	for _, entry := range entries {
		if entry.ID == req.ID {
			return entry, nil
		}
	}
	return Entry{}, errors.New("recorded drain missing")
}
func Remove(st *store.Store, id, by, reason string) error {
	release, err := st.LockFocusAdmission()
	if err != nil {
		return fmt.Errorf("lock admission: %w", err)
	}
	defer release()
	entries, err := List(st)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.ID == id {
			_, err = st.Record(config.SchedulerRunID, events.FocusCleared, map[string]any{"epic": id, "reason": reason, "kind": "cleared"}, events.ActorScheduler)
			if err != nil {
				return fmt.Errorf("clear drain: %w", err)
			}
			return nil
		}
	}
	return ErrNotDrained
}
