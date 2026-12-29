package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/extplugin"
)

// TestWatcherExecPluginHelper is invoked as a subprocess by external-exec in
// TestWatcherStandaloneRunOnceAndLocalApprovals to verify zero-shell execution
// and environment scrubbing without requiring external scripts.
func TestWatcherExecPluginHelper(t *testing.T) {
	if os.Getenv("LOTAN_WATCHER_EXEC_HELPER") != "1" {
		return
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	var req extplugin.PluginRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		os.Exit(2)
	}
	// Verify unscrubbed parent secret is NOT leaked into child env.
	leaked := os.Getenv("LOTAN_TEST_UNALLOWED_SECRET")
	resp := extplugin.PluginResponse{
		Schema:  extplugin.ResponseSchema,
		Status:  watcher.StatusOK,
		Summary: fmt.Sprintf("exec ok (leaked=%q)", leaked),
		Evidence: map[string]any{
			"leaked_env": leaked,
			"capability": req.Capability,
		},
	}
	if leaked != "" {
		resp.Status = watcher.StatusFailing
		resp.Summary = "env leak detected"
	}
	_ = json.NewEncoder(os.Stdout).Encode(resp)
	os.Exit(0)
}

func TestWatcherStandaloneRunOnceAndLocalApprovals(t *testing.T) {
	// Set an unallowed secret env var to prove external-exec scrubs it.
	t.Setenv("LOTAN_TEST_UNALLOWED_SECRET", "must-not-leak-into-exec")
	t.Setenv("LOTAN_WATCHER_EXEC_HELPER", "1")

	var healthy atomic.Bool
	var remediated atomic.Int32

	// Fake target app supporting health probe + arr_command Tier 1 remediation.
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			if healthy.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"message":"sync broken"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/command":
			remediated.Add(1)
			healthy.Store(true)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":42,"status":"queued"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(targetSrv.Close)

	// Fake external-http plugin server.
	extHTTPSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/lotan-watcher/probe" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(extplugin.PluginResponse{
			Schema:   extplugin.ResponseSchema,
			Status:   watcher.StatusOK,
			Summary:  "ext-http ok",
			Evidence: map[string]any{"source": "ext-http"},
		})
	}))
	t.Cleanup(extHTTPSrv.Close)

	// Fake failing probe for testing local reject path.
	rejectTargetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`unavailable`))
	}))
	t.Cleanup(rejectTargetSrv.Close)

	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "watcher.sqlite")
	apiKeyFile := filepath.Join(dir, "api-key")
	if err := os.WriteFile(apiKeyFile, []byte("test-api-key-9999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "watcher.toml")
	cfgTOML := fmt.Sprintf(`
[secrets.app_key]
secret_file = %q

[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "15s"

[watcher.providers.ext_http_prov]
plugin = "external-http"
endpoint = %q

[watcher.providers.ext_exec_prov]
plugin = "external-exec"
binary_path = %q
args = ["-test.run=^TestWatcherExecPluginHelper$"]
env_allow = ["LOTAN_WATCHER_EXEC_HELPER"]

[watcher.checks.app_health]
enabled = true
service = "prowlarr"
plugin = "http"
failure_threshold = 1
severity = "sev2"
remediation = "app_resync"

[watcher.checks.app_health.params]
url = %q
auth_header = "X-Api-Key"
secret_ref = "app_key"
expect_status = 200
expect_empty_array = true

[watcher.checks.ext_http_check]
enabled = true
service = "ext_http_svc"
provider = "ext_http_prov"
severity = "sev3"

[watcher.checks.ext_exec_check]
enabled = true
service = "ext_exec_svc"
provider = "ext_exec_prov"
severity = "sev3"

[watcher.checks.reject_me]
enabled = true
service = "reject_svc"
plugin = "http"
failure_threshold = 1
severity = "sev3"
remediation = "reject_playbook"

[watcher.checks.reject_me.params]
url = %q
expect_status = 200

[watcher.remediations.app_resync]
enabled = true
plugin = "http"
action = "arr_command"
cooldown = "30m"

[watcher.remediations.app_resync.fixed_params]
base_url = %q
api_version = "v1"
command_name = "ApplicationIndexerSync"
force_sync = true
secret_ref = "app_key"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.reject_playbook]
enabled = true
plugin = "http"
action = "arr_command"
cooldown = "30m"

[watcher.remediations.reject_playbook.fixed_params]
base_url = %q
api_version = "v1"
command_name = "ApplicationIndexerSync"
`, apiKeyFile, extHTTPSrv.URL, testBin, targetSrv.URL+"/api/v1/health", rejectTargetSrv.URL, targetSrv.URL, rejectTargetSrv.URL)

	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Run `lotan watcher run --config ... --db ... --once --json`
	var stdout, stderr bytes.Buffer
	code := runWatcherSubcommand([]string{"run", "--config", cfgPath, "--db", dbPath, "--once", "--json"}, options{}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("watcher run exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	var runDoc watcher.StandaloneRunReport
	if err := json.Unmarshal(stdout.Bytes(), &runDoc); err != nil {
		t.Fatalf("decode run json: %v (raw=%s)", err, stdout.String())
	}
	if runDoc.Schema != watcher.RunReportSchema {
		t.Fatalf("expected schema %q, got %q", watcher.RunReportSchema, runDoc.Schema)
	}
	if runDoc.ChecksRun != 4 {
		t.Fatalf("expected 4 checks run, got %d", runDoc.ChecksRun)
	}
	if runDoc.IncidentsOpened != 2 {
		t.Fatalf("expected 2 incidents opened, got %d", runDoc.IncidentsOpened)
	}
	if runDoc.PendingApprovals != 2 {
		t.Fatalf("expected 2 pending approvals, got %d", runDoc.PendingApprovals)
	}

	var appActionID, rejectActionID, appIncidentID, rejectIncidentID string
	for _, c := range runDoc.Checks {
		switch c.CheckName {
		case "ext_http_check", "ext_exec_check":
			if c.Status != "ok" {
				t.Fatalf("expected %s ok, got %q (%s)", c.CheckName, c.Status, c.Summary)
			}
		case "app_health":
			appActionID = c.ActionID
			appIncidentID = c.IncidentID
			if c.ActionStatus != "pending_approval" {
				t.Fatalf("expected app_health action pending_approval, got %q", c.ActionStatus)
			}
		case "reject_me":
			rejectActionID = c.ActionID
			rejectIncidentID = c.IncidentID
		}
	}
	if appActionID == "" || rejectActionID == "" || appIncidentID == "" || rejectIncidentID == "" {
		t.Fatalf("expected non-empty action/incident IDs: app=(%q,%q) reject=(%q,%q)", appActionID, appIncidentID, rejectActionID, rejectIncidentID)
	}

	// Verify hub_repos was NEVER seeded in standalone SQLite.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	var repoCount int
	if err := rawDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM hub_repos`).Scan(&repoCount); err != nil {
		t.Fatalf("query hub_repos: %v", err)
	}
	if repoCount != 0 {
		t.Fatalf("expected 0 rows in hub_repos in standalone mode, got %d", repoCount)
	}

	// 2. Verify operator read verbs against --local <db> return the expected state.
	// status
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"status", "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher status exited %d: %s", code, stderr.String())
	}
	var statusDoc struct {
		Schema           string `json:"schema"`
		ActiveIncidents  int    `json:"active_incidents"`
		ChecksTotal      int    `json:"checks_total"`
		ChecksFailing    int    `json:"checks_failing"`
		PendingApprovals int    `json:"pending_approvals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &statusDoc); err != nil {
		t.Fatalf("decode status json: %v (raw=%s)", err, stdout.String())
	}
	if statusDoc.Schema != watcherSchemaStatus || statusDoc.ActiveIncidents != 2 || statusDoc.ChecksTotal != 4 || statusDoc.ChecksFailing != 2 || statusDoc.PendingApprovals != 2 {
		t.Fatalf("unexpected local status doc: %+v", statusDoc)
	}

	// incidents --active
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"incidents", "--local", dbPath, "--active", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher incidents exited %d: %s", code, stderr.String())
	}
	var incidentsDoc struct {
		Schema    string `json:"schema"`
		Incidents []struct {
			IncidentID string `json:"incident_id"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &incidentsDoc); err != nil {
		t.Fatalf("decode incidents json: %v (raw=%s)", err, stdout.String())
	}
	if incidentsDoc.Schema != watcherSchemaIncidents {
		t.Fatalf("expected schema %q, got %q", watcherSchemaIncidents, incidentsDoc.Schema)
	}
	var gotIncidentIDs []string
	for _, in := range incidentsDoc.Incidents {
		gotIncidentIDs = append(gotIncidentIDs, in.IncidentID)
	}
	if len(gotIncidentIDs) != 2 || !slices.Contains(gotIncidentIDs, appIncidentID) || !slices.Contains(gotIncidentIDs, rejectIncidentID) {
		t.Fatalf("expected active incidents [%s, %s], got %v", appIncidentID, rejectIncidentID, gotIncidentIDs)
	}

	// show <appIncidentID>
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"show", appIncidentID, "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher show exited %d: %s", code, stderr.String())
	}
	var showDoc struct {
		Schema   string `json:"schema"`
		Incident struct {
			IncidentID string `json:"incident_id"`
		} `json:"incident"`
		Actions []hubstore.IncidentAction `json:"actions"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &showDoc); err != nil {
		t.Fatalf("decode show json: %v (raw=%s)", err, stdout.String())
	}
	if showDoc.Schema != watcherSchemaShow || showDoc.Incident.IncidentID != appIncidentID {
		t.Fatalf("unexpected show doc: %+v", showDoc)
	}
	foundPending := false
	for _, a := range showDoc.Actions {
		if a.ActionID == appActionID && a.Status == "pending_approval" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Fatalf("expected show actions to contain %s with status pending_approval, got %+v", appActionID, showDoc.Actions)
	}

	// checks
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"checks", "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher checks exited %d: %s", code, stderr.String())
	}
	var checksDoc struct {
		Schema string                   `json:"schema"`
		Checks []hubstore.IncidentCheck `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &checksDoc); err != nil {
		t.Fatalf("decode checks json: %v (raw=%s)", err, stdout.String())
	}
	if checksDoc.Schema != watcherSchemaChecks {
		t.Fatalf("expected schema %q, got %q", watcherSchemaChecks, checksDoc.Schema)
	}
	var gotChecks []string
	for _, c := range checksDoc.Checks {
		gotChecks = append(gotChecks, c.CheckName)
	}
	slices.Sort(gotChecks)
	wantChecks := []string{"app_health", "ext_exec_check", "ext_http_check", "reject_me"}
	if !slices.Equal(gotChecks, wantChecks) {
		t.Fatalf("expected checks %v, got %v", wantChecks, gotChecks)
	}

	// 3. Approve app_health locally with --config -> executes remediation & resolves incident!
	stdout.Reset()
	stderr.Reset()
	code = runWatcherSubcommand([]string{"approve", appActionID, "--local", dbPath, "--config", cfgPath, "--actor", "alice", "--json"}, options{}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("watcher approve exited %d: %s", code, stderr.String())
	}
	var approveDoc struct {
		Schema         string `json:"schema"`
		ActionStatus   string `json:"action_status"`
		IncidentStatus string `json:"incident_status"`
		Executed       bool   `json:"executed"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &approveDoc); err != nil {
		t.Fatal(err)
	}
	if approveDoc.Schema != watcherSchemaApprove || !approveDoc.Executed || approveDoc.ActionStatus != "succeeded" || approveDoc.IncidentStatus != "resolved" {
		t.Fatalf("unexpected approve result: %+v", approveDoc)
	}
	if remediated.Load() != 1 {
		t.Fatalf("expected remediation endpoint called once, got %d", remediated.Load())
	}

	// 4. Reject reject_me locally -> action rejected, incident escalated!
	stdout.Reset()
	stderr.Reset()
	code = runWatcherSubcommand([]string{"reject", rejectActionID, "--local", dbPath, "--note", "manual fix", "--json"}, options{}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("watcher reject exited %d: %s", code, stderr.String())
	}
	var rejectDoc struct {
		Schema         string `json:"schema"`
		ActionStatus   string `json:"action_status"`
		IncidentStatus string `json:"incident_status"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &rejectDoc); err != nil {
		t.Fatal(err)
	}
	if rejectDoc.Schema != watcherSchemaReject || rejectDoc.ActionStatus != "rejected" || rejectDoc.IncidentStatus != "escalated" {
		t.Fatalf("unexpected reject result: %+v", rejectDoc)
	}
}

func TestWatcherConfigValidationExit2(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name string
		toml string
	}{
		{
			name: "unknown_key",
			toml: "[watcher]\nunknown_knob = true\n",
		},
		{
			name: "cyclic_topology",
			toml: "[watcher.topology.services.a]\ndepends_on = [\"b\"]\n[watcher.topology.services.b]\ndepends_on = [\"a\"]\n",
		},
		{
			name: "bad_allowed_param_regex",
			toml: "[watcher.remediations.r]\nplugin = \"http\"\naction = \"arr_command\"\n[watcher.remediations.r.allowed_params.id]\ntype = \"string\"\npattern = \"[unclosed\"\n",
		},
		{
			name: "conflicting_secret_sources",
			toml: "[secrets.s]\nsecret_file = \"/tmp/a\"\nsecret_env = \"ENV_A\"\n",
		},
		{
			name: "unregistered_check_plugin",
			toml: "[watcher.checks.c]\nplugin = \"nosuchplugin\"\n",
		},
		{
			name: "unregistered_remediation_plugin",
			toml: "[watcher.remediations.r]\nplugin = \"nosuchplugin\"\naction = \"restart\"\n",
		},
		{
			name: "undefined_check_remediation",
			toml: "[watcher.checks.c]\nplugin = \"http\"\nremediation = \"nosuchrem\"\n",
		},
		{
			name: "undefined_check_provider",
			toml: "[watcher.checks.c]\nprovider = \"nosuchprov\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".toml")
			dbPath := filepath.Join(dir, tc.name+".db")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"watcher", "run", "--config", p, "--db", dbPath, "--once"}, &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("%s: expected exit %d, got %d (stderr=%s)", tc.name, exitUsage, code, stderr.String())
			}
			if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
				t.Fatalf("%s: expected db %q not to be created on config validation failure (stat err=%v)", tc.name, dbPath, err)
			}
		})
	}
}

func TestWatcherRunnerBadHubSchemeExit2(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "runner.toml")
	if err := os.WriteFile(cfgPath, []byte("[runner]\nrepo = \"owner/repo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokPath := filepath.Join(dir, "tok")
	if err := os.WriteFile(tokPath, []byte("worker-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"watcher", "runner", "--hub", "ftp://127.0.0.1:9", "--token-file", tokPath, "--config", cfgPath}, &stdout, &stderr)
	if code != exitUsage {
		t.Fatalf("expected exit %d for unsupported hub scheme, got %d (stderr=%s)", exitUsage, code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "unsupported hub scheme") {
		t.Fatalf("expected stderr to mention unsupported hub scheme, got %q", stderr.String())
	}
}

func TestWatcherChecksLimitValidationExit2(t *testing.T) {
	dir := t.TempDir()
	for _, lim := range []string{"0", "501"} {
		dbPath := filepath.Join(dir, "checks-"+lim+".db")
		var stdout, stderr bytes.Buffer
		code := run([]string{"watcher", "checks", "--local", dbPath, "--limit", lim}, &stdout, &stderr)
		if code != exitUsage {
			t.Fatalf("--limit %s: expected exit %d, got %d (stderr=%s)", lim, exitUsage, code, stderr.String())
		}
		if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
			t.Fatalf("--limit %s: expected db %q not to be created on invalid flag", lim, dbPath)
		}
	}
}

func TestWatcherHubModeVerbs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(dir, "hub.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const repoID = "tehomio/lotan"
	const adminTok = "hub-admin-tok-watcher-test"
	now := time.Now().UTC().Truncate(time.Second)

	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID:     repoID,
		RepoName:      repoID,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	up, err := st.UpsertIncident(ctx, hubstore.Incident{
		HubRepoID:   repoID,
		Fingerprint: "check:c1",
		Source:      "c1",
		SourceKind:  "probe",
		Service:     "media",
		CheckName:   "c1",
		Severity:    "sev2",
		Status:      "awaiting_approval",
		Title:       "c1 failing",
		Summary:     "probe failed",
		FirstSeenAt: now,
		LastSeenAt:  now,
	})
	if err != nil {
		t.Fatal(err)
	}
	incID := up.Incident.IncidentID

	if err := st.AppendIncidentCheck(ctx, hubstore.IncidentCheck{
		HubRepoID:  repoID,
		CheckName:  "c1",
		Plugin:     "http",
		Status:     "failing",
		Severity:   "sev2",
		IncidentID: incID,
		Summary:    "http 503",
		CheckedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}

	approveCard, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: repoID,
		Kind:      "incident-remediate",
		TargetRef: incID,
		Summary:   "approve c1 remediation",
		CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	rejectCard, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: repoID,
		Kind:      "incident-remediate",
		TargetRef: incID,
		Summary:   "reject c1 remediation",
		CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}

	backend := &fakeWatcherIncidentBackend{
		checks: map[string]string{"c1": repoID},
		runners: []hubserver.IncidentRunner{
			{
				ClientID:      "rn-1",
				Mode:          watcher.ModeWatcherRunner,
				RepoName:      repoID,
				Host:          "runner-host",
				Plugins:       []string{"http"},
				Tags:          []string{"in-cluster"},
				MaxConcurrent: 4,
				ConnectedAt:   now,
			},
		},
	}

	hub := hubserver.New(hubserver.Options{
		AuthToken: adminTok,
		Store:     st,
		Incidents: backend,
	})
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte(adminTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badTokFile := filepath.Join(dir, "bad-token")
	if err := os.WriteFile(badTokFile, []byte("wrong-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	common := []string{"--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--json"}
	runVerb := func(verbArgs ...string) []byte {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := append(slices.Clone(verbArgs), common...)
		if code := runWatcherSubcommand(args, options{}, &stdout, &stderr); code != exitOK {
			t.Fatalf("hub watcher %v exited %d: %s", verbArgs, code, stderr.String())
		}
		return stdout.Bytes()
	}

	// status
	var statusDoc struct {
		Schema           string `json:"schema"`
		ActiveIncidents  int    `json:"active_incidents"`
		ChecksTotal      int    `json:"checks_total"`
		ChecksFailing    int    `json:"checks_failing"`
		PendingApprovals int    `json:"pending_approvals"`
		RunnersConnected int    `json:"runners_connected"`
	}
	if err := json.Unmarshal(runVerb("status"), &statusDoc); err != nil {
		t.Fatal(err)
	}
	if statusDoc.Schema != watcherSchemaStatus || statusDoc.ActiveIncidents != 1 || statusDoc.ChecksTotal != 1 || statusDoc.ChecksFailing != 1 || statusDoc.PendingApprovals != 1 || statusDoc.RunnersConnected != 1 {
		t.Fatalf("unexpected hub status doc: %+v", statusDoc)
	}

	// incidents
	var incidentsDoc struct {
		Schema    string `json:"schema"`
		Incidents []struct {
			IncidentID string `json:"incidentId"`
			Status     string `json:"status"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(runVerb("incidents"), &incidentsDoc); err != nil {
		t.Fatal(err)
	}
	if incidentsDoc.Schema != watcherSchemaIncidents || len(incidentsDoc.Incidents) != 1 || incidentsDoc.Incidents[0].IncidentID != incID {
		t.Fatalf("unexpected hub incidents doc: %+v (want %q)", incidentsDoc, incID)
	}

	// show
	var showDoc struct {
		Schema   string `json:"schema"`
		Incident struct {
			IncidentID string `json:"incidentId"`
			CheckName  string `json:"checkName"`
		} `json:"incident"`
	}
	if err := json.Unmarshal(runVerb("show", incID), &showDoc); err != nil {
		t.Fatal(err)
	}
	if showDoc.Schema != watcherSchemaShow || showDoc.Incident.IncidentID != incID || showDoc.Incident.CheckName != "c1" {
		t.Fatalf("unexpected hub show doc: %+v", showDoc)
	}

	// checks
	var checksDoc struct {
		Schema string `json:"schema"`
		Checks []struct {
			CheckName string `json:"checkName"`
			Status    string `json:"status"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(runVerb("checks"), &checksDoc); err != nil {
		t.Fatal(err)
	}
	if checksDoc.Schema != watcherSchemaChecks || len(checksDoc.Checks) != 1 || checksDoc.Checks[0].CheckName != "c1" || checksDoc.Checks[0].Status != "failing" {
		t.Fatalf("unexpected hub checks doc: %+v", checksDoc)
	}

	// runners
	var runnersDoc struct {
		Schema  string `json:"schema"`
		Runners []struct {
			ClientID string `json:"clientId"`
			Mode     string `json:"mode"`
		} `json:"runners"`
	}
	if err := json.Unmarshal(runVerb("runners"), &runnersDoc); err != nil {
		t.Fatal(err)
	}
	if runnersDoc.Schema != watcherSchemaRunners || len(runnersDoc.Runners) != 1 || runnersDoc.Runners[0].ClientID != "rn-1" || runnersDoc.Runners[0].Mode != watcher.ModeWatcherRunner {
		t.Fatalf("unexpected hub runners doc: %+v", runnersDoc)
	}

	// trigger
	var trigDoc struct {
		Schema string `json:"schema"`
		Check  string `json:"check"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(runVerb("trigger", "c1"), &trigDoc); err != nil {
		t.Fatal(err)
	}
	if trigDoc.Schema != watcherSchemaTrigger || trigDoc.Check != "c1" || trigDoc.Status != "dispatched" {
		t.Fatalf("unexpected hub trigger doc: %+v", trigDoc)
	}
	if got := backend.triggeredChecks(); !slices.Equal(got, []string{"c1"}) {
		t.Fatalf("expected backend RunCheck([c1]), got %v", got)
	}

	// approve
	var approveDoc struct {
		Schema     string `json:"schema"`
		Decision   string `json:"decision"`
		ApprovalID string `json:"approval_id"`
	}
	if err := json.Unmarshal(runVerb("approve", approveCard.ApprovalID, "--note", "approved via cli"), &approveDoc); err != nil {
		t.Fatal(err)
	}
	if approveDoc.Schema != watcherSchemaApprove || approveDoc.Decision != "approve" || approveDoc.ApprovalID != approveCard.ApprovalID {
		t.Fatalf("unexpected hub approve doc: %+v", approveDoc)
	}
	gotApproved, err := st.GetApproval(ctx, approveCard.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	if gotApproved.Status != hubstore.ApprovalApproved || gotApproved.DecisionNote != "approved via cli" {
		t.Fatalf("expected store approval %s approved with note, got status=%q note=%q", approveCard.ApprovalID, gotApproved.Status, gotApproved.DecisionNote)
	}

	// reject
	var rejectDoc struct {
		Schema     string `json:"schema"`
		Decision   string `json:"decision"`
		ApprovalID string `json:"approval_id"`
	}
	if err := json.Unmarshal(runVerb("reject", rejectCard.ApprovalID, "--note", "rejected via cli"), &rejectDoc); err != nil {
		t.Fatal(err)
	}
	if rejectDoc.Schema != watcherSchemaReject || rejectDoc.Decision != "reject" || rejectDoc.ApprovalID != rejectCard.ApprovalID {
		t.Fatalf("unexpected hub reject doc: %+v", rejectDoc)
	}
	gotRejected, err := st.GetApproval(ctx, rejectCard.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRejected.Status != hubstore.ApprovalRejected || gotRejected.DecisionNote != "rejected via cli" {
		t.Fatalf("expected store approval %s rejected with note, got status=%q note=%q", rejectCard.ApprovalID, gotRejected.Status, gotRejected.DecisionNote)
	}

	// Wrong token must be refused by the real auth guard.
	var stdout, stderr bytes.Buffer
	code := runWatcherSubcommand([]string{"status", "--hub", ts.URL, "--token-file", badTokFile, "--hub-repo", repoID, "--json"}, options{}, &stdout, &stderr)
	if code != exitHubRefused {
		t.Fatalf("expected exit %d on hub auth refusal, got %d (stderr=%s)", exitHubRefused, code, stderr.String())
	}
}
