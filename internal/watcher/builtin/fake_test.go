package builtin_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type fakeArrServer struct {
	mu              sync.Mutex
	server          *httptest.Server
	expectedAPIKey  string
	healthItems     []any
	queueRecords    []map[string]any
	manualItems     []map[string]any
	commands        []map[string]any
	clearQueueOnCmd bool
}

func newFakeArrServer(t *testing.T, apiKey string) *fakeArrServer {
	t.Helper()
	f := &fakeArrServer{expectedAPIKey: apiKey}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.expectedAPIKey != "" && r.Header.Get("X-Api-Key") != f.expectedAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/health" || r.URL.Path == "/api/v3/health"):
			items := f.healthItems
			if items == nil {
				items = []any{}
			}
			_ = json.NewEncoder(w).Encode(items)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/queue":
			recs := f.queueRecords
			if recs == nil {
				recs = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"records": recs})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/manualimport":
			items := f.manualItems
			if items == nil {
				items = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(items)
		case r.Method == http.MethodPost && (r.URL.Path == "/api/v1/command" || r.URL.Path == "/api/v3/command"):
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.commands = append(f.commands, body)
			if f.clearQueueOnCmd {
				f.queueRecords = nil
				f.healthItems = nil
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "status": "queued"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

type recordedWebhook struct {
	mu      sync.Mutex
	headers http.Header
	body    []byte
	hits    int
	server  *httptest.Server
}

func newFakeWebhookServer(t *testing.T, status int) *recordedWebhook {
	t.Helper()
	rec := &recordedWebhook{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.hits++
		rec.headers = r.Header.Clone()
		rec.body = b
		rec.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(rec.server.Close)
	return rec
}
