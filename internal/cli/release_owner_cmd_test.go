package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func TestReleaseOwnerGetTakeAndReturn(t *testing.T) {
	const adminTok = "admin-token-0123456789abcdef0123456789"
	const supTok = "super-token-0123456789abcdef0123456789"

	var (
		mu       sync.Mutex
		method   string
		uri      string
		auth     string
		body     string
		reply    string
		status   = http.StatusOK
		respType = "application/json"
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		method, uri, auth, body = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)
		st, rep, ct := status, reply, respType
		mu.Unlock()
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(st)
		_, _ = io.WriteString(w, rep)
	}))
	t.Cleanup(ts.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(supervisorrun.EnvSupervisorRuntime, "")
	t.Setenv(config.SupervisorTokenFileEnv, "")
	t.Setenv(hubAdminTokenEnv, "")
	adminFile := writeTestTokenFile(t, home, "admin.token", adminTok, 0o600)
	supFile := writeTestTokenFile(t, home, "sup.token", supTok, 0o600)
	addr := strings.TrimPrefix(ts.URL, "http://")
	writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n", addr, adminFile, supFile))

	t.Run("take sends PUT with admin token and prints lotan.release.owner/v1", func(t *testing.T) {
		mu.Lock()
		status = http.StatusOK
		respType = "application/json"
		reply = `{"schema":"lotan.release.owner/v1","hubRepoId":"tehomio/lotan","ownerRole":"admin","ownerName":"aaron","prs":[510],"epics":["lotan-lgw5"],"note":"0.17.0","generation":1}`
		mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := run([]string{"release", "owner", "take", "--hub-repo", "tehomio/lotan", "--epic", "lotan-lgw5", "--pr", "510", "--note", "0.17.0", "--expected-generation", "0", "--json"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		mu.Lock()
		m, u, a, b := method, uri, auth, body
		mu.Unlock()
		if m != http.MethodPut || u != "/api/v1/repos/tehomio%2Flotan/release-owner" {
			t.Fatalf("got %s %s", m, u)
		}
		if a != "Bearer "+adminTok {
			t.Fatalf("got auth %q, want admin token", a)
		}
		var sent map[string]any
		if err := json.Unmarshal([]byte(b), &sent); err != nil {
			t.Fatalf("invalid sent JSON %q: %v", b, err)
		}
		if prs, ok := sent["prs"].([]any); !ok || len(prs) != 1 || prs[0] != float64(510) {
			t.Fatalf("unexpected PUT prs: %v (raw=%s)", sent["prs"], b)
		}
		if epics, ok := sent["epics"].([]any); !ok || len(epics) != 1 || epics[0] != "lotan-lgw5" {
			t.Fatalf("unexpected PUT epics: %v (raw=%s)", sent["epics"], b)
		}
		if sent["note"] != "0.17.0" {
			t.Fatalf("unexpected PUT note: %v (raw=%s)", sent["note"], b)
		}
		if gen, ok := sent["expectedGeneration"].(float64); !ok || gen != 0 {
			t.Fatalf("unexpected PUT expectedGeneration: %v (raw=%s)", sent["expectedGeneration"], b)
		}
		if len(sent) != 4 {
			t.Fatalf("unexpected extra fields in PUT body: %v", sent)
		}
		var doc struct {
			Schema     string `json:"schema"`
			OwnerName  string `json:"ownerName"`
			Generation int64  `json:"generation"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
		}
		if doc.Schema != "lotan.release.owner/v1" || doc.OwnerName != "aaron" || doc.Generation != 1 {
			t.Fatalf("unexpected doc: %+v", doc)
		}
	})

	t.Run("show sends GET and formats text", func(t *testing.T) {
		mu.Lock()
		status = http.StatusOK
		respType = "application/json"
		reply = `{"schema":"lotan.release.owner/v1","hubRepoId":"tehomio/lotan","ownerRole":"admin","ownerName":"aaron","prs":[510],"epics":["lotan-lgw5"],"note":"0.17.0","generation":2}`
		mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := run([]string{"release", "owner", "--hub-repo", "tehomio/lotan"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		mu.Lock()
		m, u := method, uri
		mu.Unlock()
		if m != http.MethodGet || u != "/api/v1/repos/tehomio%2Flotan/release-owner" {
			t.Fatalf("got %s %s", m, u)
		}
		out := stdout.String()
		for _, want := range []string{"tehomio/lotan", "aaron", "generation 2", "#510", "lotan-lgw5", "0.17.0"} {
			if !strings.Contains(out, want) {
				t.Fatalf("text output missing %q: %q", want, out)
			}
		}
	})

	t.Run("return sends DELETE and prints supervisor", func(t *testing.T) {
		mu.Lock()
		status = http.StatusOK
		respType = "application/json"
		reply = `{"schema":"lotan.release.owner/v1","hubRepoId":"tehomio/lotan","ownerRole":"supervisor","ownerName":"supervisor","prs":[],"epics":[],"generation":0}`
		mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := run([]string{"release", "owner", "return", "--hub-repo", "tehomio/lotan"}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		mu.Lock()
		m, u, a := method, uri, auth
		mu.Unlock()
		if m != http.MethodDelete || u != "/api/v1/repos/tehomio%2Flotan/release-owner" || a != "Bearer "+adminTok {
			t.Fatalf("got %s %s auth=%q", m, u, a)
		}
		if !strings.Contains(stdout.String(), "supervisor") {
			t.Fatalf("expected supervisor in output, got %q", stdout.String())
		}
	})

	t.Run("older hub without route reports unsupported", func(t *testing.T) {
		mu.Lock()
		status = http.StatusNotFound
		respType = "text/plain; charset=utf-8"
		reply = "404 page not found\n"
		mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := run([]string{"release", "owner", "--hub-repo", "tehomio/lotan"}, &stdout, &stderr)
		if code != exitHubRefused {
			t.Fatalf("exit=%d, want %d", code, exitHubRefused)
		}
		if !strings.Contains(stderr.String(), "hub does not support release ownership") {
			t.Fatalf("stderr = %q, want unsupported message", stderr.String())
		}
	})

	t.Run("invalid flags exit 2", func(t *testing.T) {
		for _, args := range [][]string{
			{"release", "owner", "bogus"},
			{"release", "owner", "take", "--hub-repo", "tehomio/lotan", "--pr", "0"},
			{"release", "owner", "take", "--hub-repo", "tehomio/lotan", "--expected-generation", "-1"},
		} {
			var stdout, stderr bytes.Buffer
			if code := run(args, &stdout, &stderr); code != exitUsage {
				t.Fatalf("args %v: exit=%d, want %d (stderr=%q)", args, code, exitUsage, stderr.String())
			}
		}
	})
}
