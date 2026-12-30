package cli

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
			IncidentID string `json:"incidentId"`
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
			IncidentID string `json:"incidentId"`
		} `json:"incident"`
		Actions []watcherIncidentActionDoc `json:"actions"`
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
		Schema string            `json:"schema"`
		Checks []watcherCheckDoc `json:"checks"`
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
		{
			name: "external_mcp_unknown_server",
			toml: "[watcher.providers.p]\nplugin = \"external-mcp\"\nserver = \"missing\"\nallowed_tools = [\"check\"]\n",
		},
		{
			name: "external_mcp_relative_command",
			toml: "[mcp_servers.s]\ncommand = \"relative/mcp-bin\"\n[watcher.providers.p]\nplugin = \"external-mcp\"\nserver = \"s\"\nallowed_tools = [\"check\"]\n",
		},
		{
			name: "external_mcp_tool_not_allowed",
			toml: "[mcp_servers.s]\ncommand = \"/usr/bin/env\"\n[watcher.providers.p]\nplugin = \"external-mcp\"\nserver = \"s\"\ndefault_tool = \"check\"\nallowed_tools = [\"check\"]\n[watcher.checks.c]\nprovider = \"p\"\n[watcher.checks.c.params]\ntool = \"forbidden\"\n",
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

func TestWatcherStandaloneFailThenRecover(t *testing.T) {
	var statusCode atomic.Int32
	statusCode.Store(http.StatusServiceUnavailable)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(statusCode.Load()))
		_, _ = w.Write([]byte("status"))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "watcher.sqlite")
	cfgPath := filepath.Join(dir, "watcher.toml")
	cfgTOML := fmt.Sprintf(`
[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "10s"

[watcher.checks.api_health]
enabled = true
service = "api"
plugin = "http"
failure_threshold = 1
severity = "sev2"

[watcher.checks.api_health.params]
url = %q
expect_status = 200
`, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	runOnce := func() watcher.StandaloneRunReport {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := runWatcherSubcommand([]string{"run", "--config", cfgPath, "--db", dbPath, "--once", "--json"}, options{}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("watcher run exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
		var rep watcher.StandaloneRunReport
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("decode run report: %v (raw=%s)", err, stdout.String())
		}
		return rep
	}

	// 1. First failure (HTTP 503) opens one incident.
	rep1 := runOnce()
	if rep1.IncidentsOpened != 1 || rep1.IncidentsUpdated != 0 || rep1.Resolved != 0 {
		t.Fatalf("run 1: want opened=1 updated=0 resolved=0, got %+v", rep1)
	}
	incID := rep1.Checks[0].IncidentID
	if incID == "" {
		t.Fatal("run 1: expected non-empty IncidentID")
	}

	// 2. Different failure code (HTTP 500 -> different FingerprintHint) updates
	// the SAME incident without opening a duplicate.
	statusCode.Store(http.StatusInternalServerError)
	rep2 := runOnce()
	if rep2.IncidentsOpened != 0 || rep2.IncidentsUpdated != 1 || rep2.Resolved != 0 {
		t.Fatalf("run 2: want opened=0 updated=1 resolved=0, got %+v", rep2)
	}
	if rep2.Checks[0].IncidentID != incID {
		t.Fatalf("run 2: expected same incident %q, got %q", incID, rep2.Checks[0].IncidentID)
	}

	// 3. Recovery (HTTP 200) resolves the incident automatically.
	statusCode.Store(http.StatusOK)
	rep3 := runOnce()
	if rep3.IncidentsOpened != 0 || rep3.Resolved != 1 {
		t.Fatalf("run 3: want opened=0 resolved=1, got %+v", rep3)
	}
	if rep3.Checks[0].IncidentID != incID {
		t.Fatalf("run 3: expected resolved incident %q, got %q", incID, rep3.Checks[0].IncidentID)
	}

	// Verify 0 active incidents remain and total incident count is 1.
	var stdout, stderr bytes.Buffer
	if code := runWatcherSubcommand([]string{"incidents", "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher incidents exited %d: %s", code, stderr.String())
	}
	var incDoc struct {
		Incidents []struct {
			IncidentID string `json:"incidentId"`
			Status     string `json:"status"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &incDoc); err != nil {
		t.Fatal(err)
	}
	if len(incDoc.Incidents) != 1 || incDoc.Incidents[0].IncidentID != incID || incDoc.Incidents[0].Status != "resolved" {
		t.Fatalf("expected single resolved incident %q, got %+v", incID, incDoc.Incidents)
	}
}

// TestWatcherMCPServerHelper is invoked as a subprocess stdio MCP server by
// TestWatcherExternalMCPAndExampleConfig.
func TestWatcherMCPServerHelper(t *testing.T) {
	if os.Getenv("LOTAN_WATCHER_MCP_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			os.Exit(2)
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "test-mcp", "version": "1"},
				},
			})
		case "notifications/initialized":
			// notification: no response
		case "tools/call":
			leaked := os.Getenv("LOTAN_TEST_UNALLOWED_SECRET")
			resp := extplugin.PluginResponse{
				Schema:  extplugin.ResponseSchema,
				Status:  watcher.StatusOK,
				Summary: fmt.Sprintf("mcp ok tool=%s leaked=%q", req.Params.Name, leaked),
				Evidence: map[string]any{
					"tool":       req.Params.Name,
					"leaked_env": leaked,
				},
			}
			if leaked != "" {
				resp.Status = watcher.StatusFailing
				resp.Summary = "env leak detected"
			}
			payload, _ := json.Marshal(resp)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": string(payload)},
					},
					"isError": false,
				},
			})
		}
	}
	os.Exit(0)
}

func TestWatcherExternalMCPAndExampleConfig(t *testing.T) {
	// 1. Verify deploy/watcher.example.toml loads cleanly through the CLI loader.
	examplePath := filepath.Join("..", "..", "deploy", "watcher.example.toml")
	loaded, err := loadWatcherConfig(examplePath)
	if err != nil {
		t.Fatalf("loadWatcherConfig(deploy/watcher.example.toml): %v", err)
	}
	if _, ok := loaded.registry.Probe("ops_mcp"); !ok {
		t.Fatal("expected ops_mcp external-mcp provider to be registered from deploy/watcher.example.toml")
	}

	// 2. End-to-end external-mcp probe via `lotan watcher run --once --json`.
	t.Setenv("LOTAN_TEST_UNALLOWED_SECRET", "must-not-leak-into-mcp")
	t.Setenv("LOTAN_WATCHER_MCP_HELPER", "1")

	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mcp.sqlite")
	cfgPath := filepath.Join(dir, "mcp.toml")
	cfgTOML := fmt.Sprintf(`
[mcp_servers.helper_mcp]
command = %q
args = ["-test.run=^TestWatcherMCPServerHelper$"]
env_allow = ["LOTAN_WATCHER_MCP_HELPER"]
timeout = "15s"

[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "15s"

[watcher.providers.ext_mcp]
plugin = "external-mcp"
server = "helper_mcp"
default_tool = "check_health"
allowed_tools = ["check_health"]

[watcher.checks.mcp_health]
enabled = true
service = "mcp_svc"
provider = "ext_mcp"
severity = "sev3"

[watcher.checks.mcp_health.params]
tool = "check_health"
target = "demo"
`, testBin)
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runWatcherSubcommand([]string{"run", "--config", cfgPath, "--db", dbPath, "--once", "--json"}, options{}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("watcher run exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var rep watcher.StandaloneRunReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("decode run json: %v (raw=%s)", err, stdout.String())
	}
	if rep.ChecksRun != 1 || rep.IncidentsOpened != 0 {
		t.Fatalf("unexpected mcp run report: %+v", rep)
	}
	if len(rep.Checks) != 1 || rep.Checks[0].CheckName != "mcp_health" || rep.Checks[0].Status != "ok" {
		t.Fatalf("expected mcp_health ok, got %+v", rep.Checks)
	}
	if !strings.Contains(rep.Checks[0].Summary, "mcp ok tool=check_health") {
		t.Fatalf("unexpected mcp summary: %q", rep.Checks[0].Summary)
	}
}

func TestWatcherLocalStatusAndChecksMultiRepoAndEmptyArray(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "watcher.sqlite")
	cfgPath := filepath.Join(dir, "watcher.toml")
	cfgTOML := fmt.Sprintf(`
[watcher]
enabled = true
repo = "org/homelab"
default_check_interval = "5m"
job_timeout = "15s"

[watcher.checks.api_down]
enabled = true
service = "api"
plugin = "http"
failure_threshold = 1
severity = "sev2"

[watcher.checks.api_down.params]
url = %q
expect_status = 200

[watcher.checks.other_ok]
enabled = true
repo = "org/other"
service = "other"
plugin = "http"
failure_threshold = 1
severity = "sev3"

[watcher.checks.other_ok.params]
url = %q
expect_status = 200
`, srv.URL+"/fail", srv.URL+"/ok")
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Run one patrol cycle with [watcher].repo="org/homelab" and per-check repo="org/other".
	var stdout, stderr bytes.Buffer
	if code := runWatcherSubcommand([]string{"run", "--config", cfgPath, "--db", dbPath, "--once", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher run exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}

	type statusDoc struct {
		Schema           string `json:"schema"`
		HubRepoID        string `json:"hub_repo_id"`
		ActiveIncidents  int    `json:"active_incidents"`
		ChecksTotal      int    `json:"checks_total"`
		ChecksFailing    int    `json:"checks_failing"`
		PendingApprovals int    `json:"pending_approvals"`
	}
	type checksDoc struct {
		Schema    string            `json:"schema"`
		HubRepoID string            `json:"hub_repo_id"`
		Checks    []watcherCheckDoc `json:"checks"`
	}

	// 1. status --local without --hub-repo covers every repo in the DB.
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"status", "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher status exited %d: %s", code, stderr.String())
	}
	var stAll statusDoc
	if err := json.Unmarshal(stdout.Bytes(), &stAll); err != nil {
		t.Fatalf("decode status json: %v (raw=%s)", err, stdout.String())
	}
	if stAll.HubRepoID != "" || stAll.ActiveIncidents != 1 || stAll.ChecksTotal != 2 || stAll.ChecksFailing != 1 {
		t.Fatalf("unexpected status (all repos): %+v (raw=%s)", stAll, stdout.String())
	}

	// 2. checks --local without --hub-repo returns checks from every repo.
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"checks", "--local", dbPath, "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher checks exited %d: %s", code, stderr.String())
	}
	var chAll checksDoc
	if err := json.Unmarshal(stdout.Bytes(), &chAll); err != nil {
		t.Fatalf("decode checks json: %v (raw=%s)", err, stdout.String())
	}
	if chAll.HubRepoID != "" || len(chAll.Checks) != 2 {
		t.Fatalf("unexpected checks (all repos): %+v (raw=%s)", chAll, stdout.String())
	}

	// 3. checks --local --check api_down without --hub-repo finds history across repos.
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"checks", "--local", dbPath, "--check", "api_down", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher checks --check exited %d: %s", code, stderr.String())
	}
	var chNamed checksDoc
	if err := json.Unmarshal(stdout.Bytes(), &chNamed); err != nil {
		t.Fatalf("decode checks --check json: %v (raw=%s)", err, stdout.String())
	}
	if len(chNamed.Checks) != 1 || chNamed.Checks[0].CheckName != "api_down" || chNamed.Checks[0].Status != "failing" {
		t.Fatalf("unexpected checks --check api_down: %+v", chNamed)
	}

	// 4. Explicit --hub-repo filters status and checks to that repo only.
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"status", "--local", dbPath, "--hub-repo", "org/other", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher status --hub-repo exited %d: %s", code, stderr.String())
	}
	var stOther statusDoc
	if err := json.Unmarshal(stdout.Bytes(), &stOther); err != nil {
		t.Fatalf("decode status --hub-repo json: %v (raw=%s)", err, stdout.String())
	}
	if stOther.HubRepoID != "org/other" || stOther.ActiveIncidents != 0 || stOther.ChecksTotal != 1 || stOther.ChecksFailing != 0 {
		t.Fatalf("unexpected status (org/other): %+v", stOther)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"checks", "--local", dbPath, "--hub-repo", "org/homelab", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher checks --hub-repo exited %d: %s", code, stderr.String())
	}
	var chHomelab checksDoc
	if err := json.Unmarshal(stdout.Bytes(), &chHomelab); err != nil {
		t.Fatalf("decode checks --hub-repo json: %v (raw=%s)", err, stdout.String())
	}
	if chHomelab.HubRepoID != "org/homelab" || len(chHomelab.Checks) != 1 || chHomelab.Checks[0].CheckName != "api_down" {
		t.Fatalf("unexpected checks (org/homelab): %+v", chHomelab)
	}

	// 5. Empty check list emits [] rather than null.
	stdout.Reset()
	stderr.Reset()
	if code := runWatcherSubcommand([]string{"checks", "--local", dbPath, "--hub-repo", "org/none", "--json"}, options{}, &stdout, &stderr); code != exitOK {
		t.Fatalf("watcher checks empty repo exited %d: %s", code, stderr.String())
	}
	var rawEmpty struct {
		Checks json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &rawEmpty); err != nil {
		t.Fatalf("decode empty checks json: %v (raw=%s)", err, stdout.String())
	}
	if string(rawEmpty.Checks) != "[]" {
		t.Fatalf("expected empty checks to encode as [], got %s (raw=%s)", string(rawEmpty.Checks), stdout.String())
	}
}

func TestWatcherLocalAndHubJSONShapeParity(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "watcher-parity.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    dbPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const repoID = "tehomio/lotan"
	const adminTok = "hub-admin-tok-parity-test"
	now := time.Now().UTC().Truncate(time.Second)
	circuitUntil := now.Add(15 * time.Minute)
	resolvedAt := now.Add(-5 * time.Minute)

	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID:     repoID,
		RepoName:      repoID,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	// Seed a root incident with minimal optional fields, and a child incident
	// exercising every optional workflow field so both present and omitted
	// keys are compared across --local and --hub.
	rootUp, err := st.UpsertIncident(ctx, hubstore.Incident{
		HubRepoID:    repoID,
		Fingerprint:  "check:root_db",
		Source:       "root_db",
		SourceKind:   "probe",
		Service:      "postgres",
		CheckName:    "root_db",
		Severity:     "sev1",
		Status:       "open",
		Title:        "postgres unreachable",
		Summary:      "dial tcp refused",
		FirstSeenAt:  now.Add(-10 * time.Minute),
		LastSeenAt:   now,
		UpdatedAt:    now,
		EvidenceJSON: `{"port":5432}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	childUp, err := st.UpsertIncident(ctx, hubstore.Incident{
		HubRepoID:   repoID,
		Fingerprint: "check:api_health",
		Source:      "api_health",
		SourceKind:  "probe",
		Service:     "api",
		CheckName:   "api_health",
		Severity:    "sev2",
		Status:      "open",
		Title:       "api 503",
		Summary:     "upstream db down",
		FirstSeenAt: now.Add(-9 * time.Minute),
		LastSeenAt:  now,
		UpdatedAt:   now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.LinkIncidentParent(ctx, childUp.Incident.IncidentID, rootUp.Incident.IncidentID, "watcher", "correlated", now); err != nil {
		t.Fatal(err)
	}
	child := childUp.Incident
	child.Diagnosis = "cascade from postgres"
	child.RunbookRef = "docs/runbooks/api.md"
	child.BeadID = "lotan-abc1"
	child.PostmortemBeadID = "lotan-pm1"
	child.ApprovalID = "appr-1"
	child.RemediationAttempts = 2
	child.CircuitOpenUntil = &circuitUntil
	child.SuppressedBy = "maint-window"
	child.ResolvedAt = &resolvedAt
	child.Status = "resolved"
	child.UpdatedAt = now
	if err := st.UpdateIncident(ctx, child); err != nil {
		t.Fatal(err)
	}

	// Seed checks: one fully populated with structured JSON evidence, and one
	// with empty evidence (must serialize as JSON object {}, never a string).
	if err := st.AppendIncidentCheck(ctx, hubstore.IncidentCheck{
		CheckRunID:          "chk-rich",
		HubRepoID:           repoID,
		CheckName:           "api_health",
		Plugin:              "http",
		RunnerClientID:      "runner-1",
		Status:              "failing",
		Severity:            "sev2",
		ConsecutiveFailures: 3,
		SuppressedBy:        "maint-window",
		IncidentID:          childUp.Incident.IncidentID,
		DurationMS:          142,
		Summary:             "http 503",
		EvidenceJSON:        `{"statusCode":503,"body":"unavailable"}`,
		CheckedAt:           now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendIncidentCheck(ctx, hubstore.IncidentCheck{
		CheckRunID:   "chk-empty-ev",
		HubRepoID:    repoID,
		CheckName:    "root_db",
		Plugin:       "tcp",
		Status:       "ok",
		DurationMS:   12,
		Summary:      "ok",
		EvidenceJSON: "",
		CheckedAt:    now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// Seed events and actions on rootUp exercising both valid/empty JSON
	// payloads and present/omitted optional fields for watcher show parity.
	if err := st.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
		EventID:    "evt-rich",
		IncidentID: rootUp.Incident.IncidentID,
		HubRepoID:  repoID,
		Kind:       "triaged",
		Actor:      "watcher",
		Summary:    "port unreachable",
		DetailJSON: `{"port":5432,"retryable":true}`,
		OccurredAt: now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
		EventID:    "evt-empty-detail",
		IncidentID: rootUp.Incident.IncidentID,
		HubRepoID:  repoID,
		Kind:       "comment",
		Actor:      "operator",
		Summary:    "checked manually",
		DetailJSON: "",
		OccurredAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	preOK := true
	postOK := false
	deadlineAt := now.Add(5 * time.Minute)
	completedAt := now.Add(-30 * time.Second)
	if err := st.UpsertIncidentAction(ctx, hubstore.IncidentAction{
		ActionID:       "act-rich",
		IncidentID:     rootUp.Incident.IncidentID,
		HubRepoID:      repoID,
		Playbook:       "restart_postgres",
		Plugin:         "systemd",
		TargetRef:      "svc:postgres",
		Tier:           1,
		Status:         "failed",
		ApprovalID:     "appr-act-1",
		JobID:          "job-act-1",
		RunnerClientID: "runner-1",
		PreCheckOK:     &preOK,
		PostVerifyOK:   &postOK,
		Actor:          "admin",
		ErrorMessage:   "post-verify failed",
		ParamsJSON:     `{"unit":"postgresql.service"}`,
		ResultJSON:     `{"exitCode":1}`,
		StartedAt:      now.Add(-3 * time.Minute),
		DeadlineAt:     &deadlineAt,
		CompletedAt:    &completedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertIncidentAction(ctx, hubstore.IncidentAction{
		ActionID:   "act-minimal",
		IncidentID: rootUp.Incident.IncidentID,
		HubRepoID:  repoID,
		Playbook:   "check_disk",
		Plugin:     "shell",
		TargetRef:  "host:db-1",
		Tier:       0,
		Status:     "pending_approval",
		Actor:      "watcher",
		ParamsJSON: "",
		ResultJSON: "",
		StartedAt:  now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// Seed an incident with 0 events, 0 actions, and 0 children so empty arrays
	// serialize as [] (never null) in both --local and --hub modes.
	emptyUp, err := st.UpsertIncident(ctx, hubstore.Incident{
		HubRepoID:   repoID,
		Fingerprint: "check:empty_incident",
		Source:      "empty_check",
		SourceKind:  "probe",
		Service:     "cache",
		CheckName:   "empty_check",
		Severity:    "sev3",
		Status:      "open",
		Title:       "cache warm",
		Summary:     "no timeline yet",
		FirstSeenAt: now.Add(-4 * time.Minute),
		LastSeenAt:  now.Add(-4 * time.Minute),
		UpdatedAt:   now.Add(-4 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `DELETE FROM hub_incident_events WHERE incident_id = ?`, emptyUp.Incident.IncidentID); err != nil {
		t.Fatal(err)
	}

	hub := hubserver.New(hubserver.Options{
		AuthToken: adminTok,
		Store:     st,
	})
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte(adminTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runMode := func(args ...string) map[string]any {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runWatcherSubcommand(args, options{}, &stdout, &stderr); code != exitOK {
			t.Fatalf("watcher %v exited %d: stderr=%s stdout=%s", args, code, stderr.String(), stdout.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("decode watcher %v json: %v (raw=%s)", args, err, stdout.String())
		}
		return doc
	}

	sortedKeys := func(m map[string]any) []string {
		return slices.Sorted(maps.Keys(m))
	}

	assertParity := func(name, schema, listKey string, localDoc, hubDoc map[string]any) []map[string]any {
		t.Helper()
		if !slices.Equal(sortedKeys(localDoc), sortedKeys(hubDoc)) {
			t.Fatalf("%s: top-level keys diverge: local=%v hub=%v", name, sortedKeys(localDoc), sortedKeys(hubDoc))
		}
		if localDoc["schema"] != schema || hubDoc["schema"] != schema {
			t.Fatalf("%s: schema mismatch: local=%v hub=%v want=%q", name, localDoc["schema"], hubDoc["schema"], schema)
		}
		if localDoc["target"] != "local" || hubDoc["target"] != "hub" {
			t.Fatalf("%s: unexpected targets: local=%v hub=%v", name, localDoc["target"], hubDoc["target"])
		}
		if localDoc["hub_repo_id"] != repoID || hubDoc["hub_repo_id"] != repoID {
			t.Fatalf("%s: hub_repo_id mismatch: local=%v hub=%v", name, localDoc["hub_repo_id"], hubDoc["hub_repo_id"])
		}

		localList, okL := localDoc[listKey].([]any)
		hubList, okH := hubDoc[listKey].([]any)
		if !okL || !okH {
			t.Fatalf("%s: %s must be JSON arrays (local=%T hub=%T)", name, listKey, localDoc[listKey], hubDoc[listKey])
		}
		if len(localList) == 0 || len(localList) != len(hubList) {
			t.Fatalf("%s: %s length mismatch: local=%d hub=%d", name, listKey, len(localList), len(hubList))
		}

		out := make([]map[string]any, 0, len(localList))
		for i := range localList {
			lm, ok1 := localList[i].(map[string]any)
			hm, ok2 := hubList[i].(map[string]any)
			if !ok1 || !ok2 {
				t.Fatalf("%s[%d]: expected JSON objects, got local=%T hub=%T", name, i, localList[i], hubList[i])
			}
			if !slices.Equal(sortedKeys(lm), sortedKeys(hm)) {
				t.Fatalf("%s[%d]: item keys diverge:\nlocal=%v\nhub  =%v", name, i, sortedKeys(lm), sortedKeys(hm))
			}
			if !reflect.DeepEqual(lm, hm) {
				t.Fatalf("%s[%d]: item values diverge:\nlocal=%#v\nhub  =%#v", name, i, lm, hm)
			}
			out = append(out, lm)
		}
		return out
	}

	// 1. lotan.watcher.incidents/v1
	localInc := runMode("incidents", "--local", dbPath, "--hub-repo", repoID, "--json")
	hubInc := runMode("incidents", "--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--json")
	incItems := assertParity("incidents", watcherSchemaIncidents, "incidents", localInc, hubInc)
	for i, item := range incItems {
		if _, ok := item["incidentId"]; !ok {
			t.Fatalf("incidents[%d]: missing canonical camelCase incidentId: %v", i, sortedKeys(item))
		}
		if _, ok := item["hubRepoId"]; !ok {
			t.Fatalf("incidents[%d]: missing canonical camelCase hubRepoId: %v", i, sortedKeys(item))
		}
		if _, bad := item["incident_id"]; bad {
			t.Fatalf("incidents[%d]: unexpected snake_case incident_id: %v", i, sortedKeys(item))
		}
	}

	// 2. lotan.watcher.checks/v1 (latest)
	localChecks := runMode("checks", "--local", dbPath, "--hub-repo", repoID, "--json")
	hubChecks := runMode("checks", "--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--json")
	checkItems := assertParity("checks", watcherSchemaChecks, "checks", localChecks, hubChecks)
	for i, item := range checkItems {
		for _, wantKey := range []string{"checkRunId", "checkName", "consecutiveFailures", "durationMs", "checkedAt", "evidence"} {
			if _, ok := item[wantKey]; !ok {
				t.Fatalf("checks[%d]: missing canonical camelCase key %q: %v", i, wantKey, sortedKeys(item))
			}
		}
		for _, badKey := range []string{"CheckRunID", "CheckName", "ConsecutiveFailures", "EvidenceJSON"} {
			if _, bad := item[badKey]; bad {
				t.Fatalf("checks[%d]: unexpected PascalCase key %q: %v", i, badKey, sortedKeys(item))
			}
		}
		if _, isObj := item["evidence"].(map[string]any); !isObj {
			t.Fatalf("checks[%d]: evidence must be a JSON object, got %T (%v)", i, item["evidence"], item["evidence"])
		}
	}

	// 3. lotan.watcher.checks/v1 (--check history)
	localHist := runMode("checks", "--local", dbPath, "--hub-repo", repoID, "--check", "api_health", "--json")
	hubHist := runMode("checks", "--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--check", "api_health", "--json")
	assertParity("checks --check", watcherSchemaChecks, "checks", localHist, hubHist)

	assertShowParity := func(name string, localDoc, hubDoc map[string]any) (events, actions, children []map[string]any) {
		t.Helper()
		if !slices.Equal(sortedKeys(localDoc), sortedKeys(hubDoc)) {
			t.Fatalf("%s: top-level keys diverge: local=%v hub=%v", name, sortedKeys(localDoc), sortedKeys(hubDoc))
		}
		if localDoc["schema"] != watcherSchemaShow || hubDoc["schema"] != watcherSchemaShow {
			t.Fatalf("%s: schema mismatch: local=%v hub=%v want=%q", name, localDoc["schema"], hubDoc["schema"], watcherSchemaShow)
		}
		if localDoc["target"] != "local" || hubDoc["target"] != "hub" {
			t.Fatalf("%s: unexpected targets: local=%v hub=%v", name, localDoc["target"], hubDoc["target"])
		}

		localIncObj, okL := localDoc["incident"].(map[string]any)
		hubIncObj, okH := hubDoc["incident"].(map[string]any)
		if !okL || !okH {
			t.Fatalf("%s: incident must be a JSON object (local=%T hub=%T)", name, localDoc["incident"], hubDoc["incident"])
		}
		if !slices.Equal(sortedKeys(localIncObj), sortedKeys(hubIncObj)) {
			t.Fatalf("%s: incident keys diverge:\nlocal=%v\nhub  =%v", name, sortedKeys(localIncObj), sortedKeys(hubIncObj))
		}
		if !reflect.DeepEqual(localIncObj, hubIncObj) {
			t.Fatalf("%s: incident values diverge:\nlocal=%#v\nhub  =%#v", name, localIncObj, hubIncObj)
		}

		compareArray := func(field string) []map[string]any {
			t.Helper()
			localArr, ok1 := localDoc[field].([]any)
			hubArr, ok2 := hubDoc[field].([]any)
			if !ok1 || !ok2 {
				t.Fatalf("%s: %s must be a JSON array (not null): local=%T hub=%T", name, field, localDoc[field], hubDoc[field])
			}
			if len(localArr) != len(hubArr) {
				t.Fatalf("%s: %s length mismatch: local=%d hub=%d", name, field, len(localArr), len(hubArr))
			}
			out := make([]map[string]any, 0, len(localArr))
			for i := range localArr {
				lm, okL := localArr[i].(map[string]any)
				hm, okH := hubArr[i].(map[string]any)
				if !okL || !okH {
					t.Fatalf("%s.%s[%d]: expected JSON objects, got local=%T hub=%T", name, field, i, localArr[i], hubArr[i])
				}
				if !slices.Equal(sortedKeys(lm), sortedKeys(hm)) {
					t.Fatalf("%s.%s[%d]: keys diverge:\nlocal=%v\nhub  =%v", name, field, i, sortedKeys(lm), sortedKeys(hm))
				}
				if !reflect.DeepEqual(lm, hm) {
					t.Fatalf("%s.%s[%d]: values diverge:\nlocal=%#v\nhub  =%#v", name, field, i, lm, hm)
				}
				out = append(out, lm)
			}
			return out
		}

		return compareArray("events"), compareArray("actions"), compareArray("children")
	}

	// 4. lotan.watcher.show/v1 (populated: events, actions, children, optional fields & JSON payloads)
	localShowPop := runMode("show", rootUp.Incident.IncidentID, "--local", dbPath, "--json")
	hubShowPop := runMode("show", rootUp.Incident.IncidentID, "--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--json")
	popEvents, popActions, popChildren := assertShowParity("show populated", localShowPop, hubShowPop)
	if len(popEvents) < 2 || len(popActions) != 2 || len(popChildren) != 1 {
		t.Fatalf("show populated: unexpected counts events=%d actions=%d children=%d", len(popEvents), len(popActions), len(popChildren))
	}
	for i, ev := range popEvents {
		for _, wantKey := range []string{"eventId", "kind", "actor", "summary", "detail", "occurredAt"} {
			if _, ok := ev[wantKey]; !ok {
				t.Fatalf("show.events[%d]: missing canonical key %q: %v", i, wantKey, sortedKeys(ev))
			}
		}
		for _, badKey := range []string{"incidentId", "hubRepoId", "EventID", "DetailJSON", "OccurredAt"} {
			if _, bad := ev[badKey]; bad {
				t.Fatalf("show.events[%d]: unexpected key %q: %v", i, badKey, sortedKeys(ev))
			}
		}
		if _, isObj := ev["detail"].(map[string]any); !isObj {
			t.Fatalf("show.events[%d]: detail must be a JSON object, got %T (%v)", i, ev["detail"], ev["detail"])
		}
	}
	for i, act := range popActions {
		for _, wantKey := range []string{"actionId", "playbook", "plugin", "targetRef", "tier", "status", "actor", "params", "result", "startedAt"} {
			if _, ok := act[wantKey]; !ok {
				t.Fatalf("show.actions[%d]: missing canonical key %q: %v", i, wantKey, sortedKeys(act))
			}
		}
		for _, badKey := range []string{"incidentId", "hubRepoId", "ActionID", "ErrorMessage", "ParamsJSON", "ResultJSON", "StartedAt"} {
			if _, bad := act[badKey]; bad {
				t.Fatalf("show.actions[%d]: unexpected key %q: %v", i, badKey, sortedKeys(act))
			}
		}
		if _, isObj := act["params"].(map[string]any); !isObj {
			t.Fatalf("show.actions[%d]: params must be a JSON object, got %T (%v)", i, act["params"], act["params"])
		}
		if _, isObj := act["result"].(map[string]any); !isObj {
			t.Fatalf("show.actions[%d]: result must be a JSON object, got %T (%v)", i, act["result"], act["result"])
		}
	}

	// 5. lotan.watcher.show/v1 (empty: 0 events, 0 actions, 0 children -> [] not null)
	localShowEmpty := runMode("show", emptyUp.Incident.IncidentID, "--local", dbPath, "--json")
	hubShowEmpty := runMode("show", emptyUp.Incident.IncidentID, "--hub", ts.URL, "--token-file", tokFile, "--hub-repo", repoID, "--json")
	emptyEvents, emptyActions, emptyChildren := assertShowParity("show empty", localShowEmpty, hubShowEmpty)
	if len(emptyEvents) != 0 || len(emptyActions) != 0 || len(emptyChildren) != 0 {
		t.Fatalf("show empty: expected 0 events/actions/children, got %d/%d/%d", len(emptyEvents), len(emptyActions), len(emptyChildren))
	}
}
