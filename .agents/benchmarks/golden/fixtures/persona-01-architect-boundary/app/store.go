// Package app holds the notes store and its command-line front end.
package app

import "errors"

// ErrNotFound is returned when a note ID is unknown.
var ErrNotFound = errors.New("note not found")

// Note is one stored note.
type Note struct {
	ID   string
	Text string
}

// Store keeps notes in memory.
type Store struct {
	notes map[string]Note
}

// NewStore returns an empty Store.
func NewStore() *Store { return &Store{notes: map[string]Note{}} }

// Add stores n, replacing any note with the same ID.
func (s *Store) Add(n Note) { s.notes[n.ID] = n }

// List returns every stored note.
func (s *Store) List() []Note {
	out := make([]Note, 0, len(s.notes))
	for _, n := range s.notes {
		out = append(out, n)
	}
	return out
}

// Delete removes the note with the given ID.
func (s *Store) Delete(id string) error {
	if _, ok := s.notes[id]; !ok {
		return ErrNotFound
	}
	delete(s.notes, id)
	return nil
}
