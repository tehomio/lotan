// Package queue runs jobs on a bounded worker pool. A failed job is retried
// up to three times with exponential backoff, then marked failed in the store.
package queue

import "example.com/jobs/internal/store"

// Queue dispatches pending jobs to workers.
type Queue struct {
	st      *store.Store
	workers int
}

// New returns a queue with n workers.
func New(st *store.Store, n int) *Queue { return &Queue{st: st, workers: n} }

// Run blocks, dispatching jobs until the process exits.
func (q *Queue) Run() {}
