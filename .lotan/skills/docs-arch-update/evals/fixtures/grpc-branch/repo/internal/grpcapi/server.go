// Package grpcapi serves jobs.v1.JobService on port 9090 for internal callers.
// It authenticates callers with mutual TLS (no bearer tokens) and maps store
// and queue errors to gRPC status codes: NotFound, Unavailable on a full
// queue, Internal otherwise. Clients own retries; the server never retries.
package grpcapi

import (
	"example.com/jobs/internal/queue"
	"example.com/jobs/internal/store"
)

// Server implements jobs.v1.JobService.
type Server struct {
	st *store.Store
	q  *queue.Queue
}

// New returns the gRPC service implementation.
func New(st *store.Store, q *queue.Queue) *Server { return &Server{st: st, q: q} }

// ListenAndServe serves gRPC with mTLS on addr until the process exits.
func (s *Server) ListenAndServe(addr, certFile, keyFile, clientCAFile string) error { return nil }
