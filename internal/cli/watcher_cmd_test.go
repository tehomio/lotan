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
	"strings"
	"sync/atomic"
	"testing"

	_ "modernc.org/sqlite"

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

	var appActionID, rejectActionID, appIncidentID string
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
		}
	}
	if appActionID == "" || rejectActionID == "" {
		t.Fatalf("expected non-empty action IDs: app=%q reject=%q", appActionID, rejectActionID)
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

	// 2. Verify operator read verbs against --local <db> emit lotan.watcher.*/v1 JSON.
	for _, tc := range []struct {
		args   []string
		schema string
	}{
		{[]string{"status", "--local", dbPath, "--json"}, watcherSchemaStatus},
		{[]string{"incidents", "--local", dbPath, "--active", "--json"}, watcherSchemaIncidents},
		{[]string{"show", appIncidentID, "--local", dbPath, "--json"}, watcherSchemaShow},
		{[]string{"checks", "--local", dbPath, "--json"}, watcherSchemaChecks},
		{[]string{"runners", "--local", dbPath, "--json"}, watcherSchemaRunners},
	} {
		stdout.Reset()
		stderr.Reset()
		code := runWatcherSubcommand(tc.args, options{}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("watcher %v exited %d: %s", tc.args, code, stderr.String())
		}
		var hdr struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &hdr); err != nil || hdr.Schema != tc.schema {
			t.Fatalf("watcher %v: expected schema %q, got %q (raw=%s)", tc.args, tc.schema, hdr.Schema, stdout.String())
		}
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
	for _, lim := range []string{"-5", "0", "501"} {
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

	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer hub-admin-tok" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/repo-1/incidents/inc-1"):
			_, _ = w.Write([]byte(`{"incident":{"incidentId":"inc-1","status":"open"},"events":[],"actions":[],"children":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/repo-1/incidents":
			_, _ = w.Write([]byte(`{"hubRepoId":"repo-1","incidents":[{"incidentId":"inc-1","status":"awaiting_approval"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/repo-1/watcher/checks":
			_, _ = w.Write([]byte(`{"hubRepoId":"repo-1","checks":[{"checkName":"c1","status":"failing"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/watcher/runners":
			_, _ = w.Write([]byte(`{"runners":[{"clientId":"rn-1","mode":"watcher-runner"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/repo-1/watcher/run-check":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"hubRepoId":"repo-1","check":"c1","status":"dispatched"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/approvals/appr-1/decide":
			_, _ = w.Write([]byte(`{"approvalId":"appr-1","status":"approved"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fakeHub.Close)

	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte("hub-admin-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badTokFile := filepath.Join(dir, "bad-token")
	if err := os.WriteFile(badTokFile, []byte("wrong-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	common := []string{"--hub", fakeHub.URL, "--token-file", tokFile, "--hub-repo", "repo-1", "--json"}
	for _, tc := range []struct {
		verbArgs []string
		schema   string
	}{
		{[]string{"status"}, watcherSchemaStatus},
		{[]string{"incidents"}, watcherSchemaIncidents},
		{[]string{"show", "inc-1"}, watcherSchemaShow},
		{[]string{"checks"}, watcherSchemaChecks},
		{[]string{"runners"}, watcherSchemaRunners},
		{[]string{"trigger", "c1"}, watcherSchemaTrigger},
		{[]string{"approve", "appr-1"}, watcherSchemaApprove},
		{[]string{"reject", "appr-1"}, watcherSchemaReject},
	} {
		var stdout, stderr bytes.Buffer
		args := append(tc.verbArgs, common...)
		code := runWatcherSubcommand(args, options{}, &stdout, &stderr)
		if code != exitOK {
			t.Fatalf("hub watcher %v exited %d: %s", tc.verbArgs, code, stderr.String())
		}
		var hdr struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &hdr); err != nil || hdr.Schema != tc.schema {
			t.Fatalf("hub watcher %v: expected schema %q, got %q (raw=%s)", tc.verbArgs, tc.schema, hdr.Schema, stdout.String())
		}
	}

	// Verify 403 exits 1 (operational failure).
	var stdout, stderr bytes.Buffer
	code := runWatcherSubcommand([]string{"status", "--hub", fakeHub.URL, "--token-file", badTokFile, "--hub-repo", "repo-1", "--json"}, options{}, &stdout, &stderr)
	if code != exitHubRefused {
		t.Fatalf("expected exit %d on hub 403, got %d", exitHubRefused, code)
	}
}
