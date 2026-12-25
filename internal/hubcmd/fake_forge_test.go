package hubcmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeGitHub is a loopback GitHub REST API serving one open pull request of
// org/app.
type fakeGitHub struct {
	srv *httptest.Server
}

// newFakeGitHub serves PR #7 ("fix: tidy", head headRef at headSHA, mergeable,
// no CI reporters). Any token is accepted.
func newFakeGitHub(t *testing.T, headRef, headSHA string) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{}
	pr := map[string]any{
		"number": 7, "title": "fix: tidy", "state": "open", "html_url": "https://example.invalid/pull/7",
		"head": map[string]any{"ref": headRef, "sha": headSHA}, "base": map[string]any{"ref": "main"},
		"user": map[string]any{"login": "dev"}, "mergeable": true, "mergeable_state": "clean",
	}
	mux := http.NewServeMux()
	reply := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	mux.HandleFunc("GET /repos/org/app/pulls", reply([]any{pr}))
	mux.HandleFunc("GET /repos/org/app/pulls/7", reply(pr))
	mux.HandleFunc("GET /repos/org/app/actions/runs", reply(map[string]any{"workflow_runs": []any{}}))
	mux.HandleFunc("GET /repos/org/app/commits/"+headSHA+"/status", reply(map[string]any{"state": "pending", "statuses": []any{}}))
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

// fakeWorkflowDispatch is a loopback GitHub workflow-dispatch endpoint that
// records the last received request path and JSON body and replies 204.
type fakeWorkflowDispatch struct {
	srv  *httptest.Server
	mu   sync.Mutex
	path string
	body map[string]any
}

func newFakeWorkflowDispatch(t *testing.T) *fakeWorkflowDispatch {
	t.Helper()
	f := &fakeWorkflowDispatch{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.path = r.URL.Path
		f.body = body
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeWorkflowDispatch) last() (string, map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.path, f.body
}

// poisonedGH puts a gh executable first on PATH that records its execution in
// a marker file; ghRan reports whether it ever ran.
func poisonedGH(t *testing.T) (ghRan func() bool) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "gh-ran")
	script := "#!/bin/sh\necho ran >> '" + marker + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil { //nolint:gosec // an executable shim
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}
}
