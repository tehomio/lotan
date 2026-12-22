package hubforge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func newSecurityTestClient(t *testing.T, handler http.HandlerFunc) (*Client, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, tokenFile, []byte(testToken+"\n"))
	c, err := New(Config{
		TokenFile: tokenFile,
		APIURL:    srv.URL,
		Timeout:   10 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, srv.URL
}

func TestHubforgeListDependabotAlertsPaginationAndUnavailable(t *testing.T) {
	var srvURL string
	c, u := newSecurityTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/dependabot/alerts":
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`[{"number":2,"state":"open","security_advisory":{"ghsa_id":"GHSA-2222","severity":"medium","summary":"Second"}}]`))
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/owner/repo/dependabot/alerts?page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`[{"number":1,"state":"open","security_advisory":{"cve_id":"CVE-2025-0001","severity":"high","summary":"First"},"security_vulnerability":{"package":{"ecosystem":"go","name":"example.com/a"},"first_patched_version":{"identifier":"1.0.1"}},"dependency":{"manifest_path":"go.mod"}}]`))
		default:
			http.NotFound(w, r)
		}
	})
	srvURL = u

	repo := hubstore.Repo{HubRepoID: "repo", RepoName: "owner/repo"}
	sup, err := c.SupervisorClient(repo)
	if err != nil {
		t.Fatalf("SupervisorClient: %v", err)
	}
	sac, ok := sup.(supervisorforge.SecurityAlertClient)
	if !ok {
		t.Fatalf("SupervisorClient does not implement supervisorforge.SecurityAlertClient")
	}

	alerts, err := sac.ListDependabotAlerts(context.Background(), "")
	if err != nil {
		t.Fatalf("ListDependabotAlerts: %v", err)
	}
	if len(alerts) != 2 {
		t.Fatalf("got %d alerts, want 2", len(alerts))
	}
	if alerts[0].AdvisoryID != "CVE-2025-0001" || alerts[1].AdvisoryID != "GHSA-2222" {
		t.Fatalf("unexpected alerts: %+v", alerts)
	}

	c404, _ := newSecurityTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	if _, err := c404.ListDependabotAlerts(context.Background(), repo); !errors.Is(err, supervisorforge.ErrSecurityAlertsUnavailable) {
		t.Fatalf("expected ErrSecurityAlertsUnavailable on 404, got %v", err)
	}
}

func TestHubforgeListDependabotAlertsRejectsCrossOriginLink(t *testing.T) {
	c, _ := newSecurityTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://evil.example.com/next>; rel="next"`)
		_, _ = w.Write([]byte(`[{"number":1,"state":"open"}]`))
	})
	_, err := c.ListDependabotAlerts(context.Background(), hubstore.Repo{HubRepoID: "repo", RepoName: "owner/repo"})
	if err == nil {
		t.Fatalf("expected error on cross-origin Link next")
	}
}

func TestHubforgeListSecretScanningAlertsOmitsSecretAndMaps403(t *testing.T) {
	const rawSecret = "ghp_SUPERSECRETVALUE1234567890"
	c, _ := newSecurityTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/secret-scanning/alerts":
			_, _ = fmt.Fprintf(w, `[{"number":5,"state":"open","secret_type":"github_personal_access_token","secret_type_display_name":"GitHub PAT","secret":%q,"html_url":"https://github.com/owner/repo/security/secret-scanning/5"}]`, rawSecret)
		case "/repos/owner/repo/secret-scanning/alerts/5/locations":
			_, _ = w.Write([]byte(`[{"type":"commit","details":{"path":"main.go","start_line":3,"end_line":3,"commit_sha":"deadbeef"}}]`))
		default:
			http.NotFound(w, r)
		}
	})

	repo := hubstore.Repo{HubRepoID: "repo", RepoName: "owner/repo"}
	alerts, err := c.ListSecretScanningAlerts(context.Background(), repo)
	if err != nil {
		t.Fatalf("ListSecretScanningAlerts: %v", err)
	}
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	if strings.Contains(fmt.Sprintf("%+v", alerts), rawSecret) {
		t.Fatalf("raw secret surfaced in alert struct: %+v", alerts)
	}
	if len(alerts[0].Locations) != 1 || alerts[0].Locations[0].Path != "main.go" {
		t.Fatalf("unexpected locations: %+v", alerts[0].Locations)
	}

	c403, _ := newSecurityTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})
	if _, err := c403.ListSecretScanningAlerts(context.Background(), repo); !errors.Is(err, supervisorforge.ErrSecurityAlertsUnavailable) {
		t.Fatalf("expected ErrSecurityAlertsUnavailable on 403, got %v", err)
	}
}
