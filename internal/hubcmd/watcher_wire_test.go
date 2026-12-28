package hubcmd

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

const watcherWireDoc = `
[notifiers.ops_webhook]
plugin = "webhook"
webhook_url_env = "LOTAN_TEST_OPS_WEBHOOK"
repeat_interval = "2h"

[notifiers.ops_ext]
plugin = "external-http"
endpoint = "https://notify.example/v1"
secret_env = "LOTAN_TEST_OPS_TOKEN"

[watcher]
enabled = true
incident_retention_days = 10
check_retention_days = 3
notification_retention_days = 5

[watcher.quiet_hours]
enabled = true
timezone = "America/Los_Angeles"
start = "23:00"
end = "07:00"

[watcher.checks.app_health]
repo = "org/app"
service = "api"
plugin = "http"
runner_tags = ["in-cluster"]
remediation = "restart_api"

[watcher.remediations.restart_api]
repo = "org/app"
plugin = "http"
action = "arr_command"
runner_tags = ["in-cluster"]

[watcher.remediations.opt_in]
repo = "org/app"
plugin = "http"
action = "arr_command"
require_approval = false
`

func TestWatcherSettingsKeepRemediationsApprovalGatedUnlessOptedOut(t *testing.T) {
	cfg, err := ParseSupervisorConfig(watcherWireDoc)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.watcherSettings()
	if !s.Enabled || s.Checks["app_health"].Remediation != "restart_api" || s.Checks["app_health"].Repo != "org/app" {
		t.Fatalf("settings = %+v, want the enabled check linked to its playbook", s.Checks)
	}
	if s.Remediations["restart_api"].Unattended {
		t.Error("a playbook with the default require_approval runs unattended")
	}
	if !s.Remediations["opt_in"].Unattended {
		t.Error("a playbook with require_approval = false does not run unattended")
	}
	day := 24 * time.Hour
	if got := cfg.incidentRetention(); got.Incidents != 10*day || got.Checks != 3*day || got.Notifications != 5*day {
		t.Errorf("incidentRetention = %+v, want the configured days", got)
	}
	if got := DefaultSupervisorConfig().incidentRetention(); got.Incidents != 90*day || got.Checks != 14*day || got.Notifications != 30*day {
		t.Errorf("default incidentRetention = %+v, want 90d/14d/30d", got)
	}
	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if hub, err := cfg.notifierHub(st, nil, nil); err != nil || hub == nil {
		t.Fatalf("notifierHub = %v, %v; want the webhook and external-http routes built", hub, err)
	}
}

func TestServeWiresTheIncidentAPIsToTheWatcherCoordinator(t *testing.T) {
	clearForgeEnv(t)
	dir := t.TempDir()
	dsn := filepath.Join(dir, "hub.sqlite")
	seedHubRepo(t, dsn, filepath.Join(dir, "unused.git"))
	addr := startServe(t, io.Discard, "--db-dsn", dsn, "--workspace-dir", filepath.Join(dir, "ws"),
		"--supervisor-config", writeSupervisorConfig(t, watcherWireDoc))
	tok, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr
	repo := base + "/api/v1/repos/org%2Fapp"

	if code, body := api(t, http.MethodGet, base+"/api/v1/watcher/runners", tok, ""); code != http.StatusOK || !strings.Contains(body, `"runners":[]`) {
		t.Fatalf("GET /watcher/runners = %d %s, want an empty list", code, body)
	}
	if code, body := api(t, http.MethodGet, repo+"/incidents", tok, ""); code != http.StatusOK || !strings.Contains(body, `"incidents":[]`) {
		t.Fatalf("GET incidents = %d %s, want an empty list", code, body)
	}
	// The configured check is known to the coordinator (no runner is attached,
	// so the job cannot be placed); an unconfigured one is not.
	if code, body := api(t, http.MethodPost, repo+"/watcher/run-check", tok, `{"check":"app_health"}`); code != http.StatusServiceUnavailable || !strings.Contains(body, "no-runner") {
		t.Fatalf("run-check of a configured check = %d %s, want 503 no-runner", code, body)
	}
	if code, body := api(t, http.MethodPost, repo+"/watcher/run-check", tok, `{"check":"nope"}`); code != http.StatusNotFound {
		t.Fatalf("run-check of an unknown check = %d %s, want 404", code, body)
	}
}
