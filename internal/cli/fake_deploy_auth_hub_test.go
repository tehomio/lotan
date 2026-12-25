package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
)

// fakeDeployAuthHub is an httptest lotan-server answering the deploy-auth and
// drains APIs of the repository acme/app with canned documents, recording
// every request. status answers GET, PUT and DELETE deploy-auth alike (as the
// real hub answers the fresh status); a non-zero denyMutations answers PUT and
// DELETE with that HTTP status instead.
type fakeDeployAuthHub struct {
	mu            sync.Mutex
	status        *hubpb.HubDeployAuthStatus
	drains        *hubpb.HubDrainList
	denyMutations int
	// drainStatus and drainReply answer the drain mutations (POST drains, PUT
	// drains/{id}/hold): a zero status is 200.
	drainStatus int
	drainReply  string
	reqs        []fakeHubRequest
	// root is the repository checkout whose [server] mode is "worker" at this hub.
	root string
}

const fakeDeployAuthHubRepoID = "acme/app"

// startFakeDeployAuthHub starts the hub and a hub-worker repository (origin
// acme/app) pointed at it, under a private HOME.
func startFakeDeployAuthHub(t *testing.T) *fakeDeployAuthHub {
	t.Helper()
	home := daemonHome(t)
	hub := &fakeDeployAuthHub{
		status: &hubpb.HubDeployAuthStatus{HubRepoId: fakeDeployAuthHubRepoID, Status: "none", EvaluatedAt: "2030-01-02T03:04:05Z"},
		drains: &hubpb.HubDrainList{HubRepoId: fakeDeployAuthHubRepoID},
	}
	ts := httptest.NewServer(http.HandlerFunc(hub.serve))
	t.Cleanup(ts.Close)
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	table := "[server]\nenabled = true\nmode = \"worker\"\naddress = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n"
	if err := os.WriteFile(config.ServerConfigPath(home), []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	hub.root = gitRepoAt(t, t.TempDir(), "app", "git@github.com:acme/app.git")
	return hub
}

func (h *fakeDeployAuthHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reqs = append(h.reqs, fakeHubRequest{r.Method, r.URL.EscapedPath(), string(body)})
	w.Header().Set("Content-Type", "application/json")
	var doc []byte
	drainsPath := "/api/v1/repos/" + url.PathEscape(fakeDeployAuthHubRepoID) + "/drains"
	switch {
	case r.URL.EscapedPath() == drainsPath && r.Method == http.MethodGet:
		doc, _ = protojson.Marshal(h.drains)
	case strings.HasPrefix(r.URL.EscapedPath(), drainsPath) && r.Method != http.MethodGet:
		if h.drainStatus != 0 {
			w.WriteHeader(h.drainStatus)
		}
		_, _ = io.WriteString(w, h.drainReply)
		return
	case r.URL.EscapedPath() == "/api/v1/repos/"+url.PathEscape(fakeDeployAuthHubRepoID)+"/deploy-auth":
		if r.Method != http.MethodGet && h.denyMutations != 0 {
			w.WriteHeader(h.denyMutations)
			_, _ = io.WriteString(w, `{"error":"forbidden","message":"admin only"}`)
			return
		}
		doc, _ = protojson.Marshal(h.status)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not-found","message":"no such route"}`)
		return
	}
	_, _ = w.Write(doc)
}

func (h *fakeDeployAuthHub) requests() []fakeHubRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]fakeHubRequest(nil), h.reqs...)
}
