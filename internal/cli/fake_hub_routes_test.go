package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeHubReply is one canned hub answer.
type fakeHubReply struct {
	status int
	body   string
}

// fakeHubRequest is one request a fakeRoutedHub took.
type fakeHubRequest struct {
	method, uri, body string
}

// fakeRoutedHub is an httptest hub that answers each "METHOD /decoded/path"
// with a canned reply (404 for any other route) and records every request, for
// verbs that make more than one call.
type fakeRoutedHub struct {
	mu     sync.Mutex
	routes map[string]fakeHubReply
	reqs   []fakeHubRequest
}

func startRoutedHub(t *testing.T, routes map[string]fakeHubReply) *fakeRoutedHub {
	t.Helper()
	hub := &fakeRoutedHub{routes: routes}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hub.mu.Lock()
		hub.reqs = append(hub.reqs, fakeHubRequest{r.Method, r.URL.RequestURI(), string(b)})
		reply, ok := hub.routes[r.Method+" "+r.URL.Path]
		hub.mu.Unlock()
		if !ok {
			reply = fakeHubReply{http.StatusNotFound, `{"error":"not-found","message":"no such route"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	}))
	t.Cleanup(ts.Close)
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)
	return hub
}

func (h *fakeRoutedHub) requests() []fakeHubRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]fakeHubRequest(nil), h.reqs...)
}
