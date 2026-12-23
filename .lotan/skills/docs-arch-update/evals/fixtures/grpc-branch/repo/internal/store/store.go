// Package store persists jobs in an embedded SQLite file. It is the only
// owner of job state; every write is a transaction.
package store

// Store is the job database.
type Store struct{ path string }

// Open opens or creates the database file.
func Open(path string) (*Store, error) { return &Store{path: path}, nil }
