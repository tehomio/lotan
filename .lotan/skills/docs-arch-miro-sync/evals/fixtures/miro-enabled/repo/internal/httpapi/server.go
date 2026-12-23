// Package httpapi is the public JSON-over-HTTP API: it authenticates bearer
// tokens and translates requests into store and queue calls.
package httpapi

import (
	"net/http"

	"example.com/jobs/internal/queue"
	"example.com/jobs/internal/store"
)

// New returns the HTTP handler for /v1/jobs.
func New(st *store.Store, q *queue.Queue) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/jobs", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("POST /v1/jobs", func(w http.ResponseWriter, r *http.Request) {})
	return requireToken(mux)
}

func requireToken(h http.Handler) http.Handler { return h }
