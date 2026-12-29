//go:build integration

package itest_test

// IT-SUP-15: standalone no-server `lotan watcher` execution over local SQLite
// (migration v15), exercising built-in + external-http + external-exec plugins,
// default require_approval=true local approve/reject, lotan.watcher.*/v1 JSON
// CLI verbs, and fail-closed exit-2 startup config validation.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/extplugin"
)

// TestITSup15WatcherStandaloneSQLiteAndCLI is IT-SUP-15.
func TestITSup15WatcherStandaloneSQLiteAndCLI(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-SUP-15",
		Boundary: "supervisor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/spec.md#Standalone no-server watcher execution and hub-connected runner CLI",
			"openspec/specs/lotan/configuration/spec.md#Trusted server-side watcher and notifier configuration with fail-closed validation",
			"openspec/specs/lotan/payload/spec.md#Incident-watcher triage guidance in lotan-supervisor-alerts skill and self-hosted compose bundle",
		},
		MaxDuration: 15 * time.Second,
	})

	e := NewEnv(t)
	e.Setenv("LOTAN_TEST_SECRET_MUST_NOT_LEAK", "top-secret-parent-env-value")

	// ---- 1. Fail-closed exit 2 startup config validation ----
	for _, tc := range []struct {
		name string
		toml string
	}{
		{
			name: "unknown_key",
			toml: "[watcher]\nenabled = true\nunknown_option = true\n",
		},
		{
			name: "invalid_duration",
			toml: "[watcher]\nenabled = true\ndefault_check_interval = \"not-a-duration\"\n",
		},
		{
			name: "cyclic_topology",
			toml: "[watcher]\nenabled = true\n[watcher.topology.services.a]\ndepends_on = [\"b\"]\n[watcher.topology.services.b]\ndepends_on = [\"a\"]\n",
		},
	} {
		badCfg := filepath.Join(e.Root, "bad-"+tc.name+".toml")
		badDB := filepath.Join(e.Root, "bad-"+tc.name+".sqlite")
		writeFile(t, badCfg, tc.toml, 0o600)
		res := e.Run(ctx, e.Root, bins.Lotan, "watcher", "run", "--config", badCfg, "--db", badDB, "--once", "--json")
		if res.Code != 2 {
			t.Fatalf("bad config %s: exit %d, stdout=%q stderr=%q; want exit 2", tc.name, res.Code, res.Stdout, res.Stderr)
		}
		if _, err := os.Stat(badDB); err == nil {
			t.Fatalf("bad config %s created SQLite DB %s before failing closed", tc.name, badDB)
		}
	}

	// ---- 2. Loopback fakes for built-in http, external-http, and external-exec ----
	var appHealthy atomic.Bool
	var remediateCalls atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			if appHealthy.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"message":"indexer sync stalled"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/command":
			remediateCalls.Add(1)
			appHealthy.Store(true)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7,"status":"queued"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(targetSrv.Close)

	rejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"message":"rejectable failure"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rejectSrv.Close)

	extHTTPSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/lotan-watcher/probe" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(extplugin.PluginResponse{
			Schema:   extplugin.ResponseSchema,
			Status:   watcher.StatusFailing,
			Severity: watcher.SeveritySev3,
			Summary:  "ext-http probe detected degraded queue",
			Evidence: map[string]any{"source": "external-http", "queue_depth": 12},
		})
	}))
	t.Cleanup(extHTTPSrv.Close)

	// External-exec script verifies scrubbed env (LOTAN_TEST_SECRET_MUST_NOT_LEAK
	// must be empty) and emits a valid lotan.watcher.plugin.resp/v1 JSON object.
	execPlugin := filepath.Join(e.Root, "ext-exec-probe.sh")
	writeFile(t, execPlugin, `#!/bin/sh
cat >/dev/null
if [ -n "$LOTAN_TEST_SECRET_MUST_NOT_LEAK" ]; then
  printf '{"schema":"lotan.watcher.plugin.resp/v1","status":"failing","summary":"parent env leaked"}\n'
  exit 0
fi
printf '{"schema":"lotan.watcher.plugin.resp/v1","status":"ok","summary":"exec probe clean","evidence":{"env_scrubbed":true}}\n'
`, 0o700)

	apiKeyFile := filepath.Join(e.Root, "arr-api-key")
	writeFile(t, apiKeyFile, "itest-arr-key-secret\n", 0o600)

	dbPath := filepath.Join(e.Root, "watcher.sqlite")
	cfgPath := filepath.Join(e.Root, "watcher.toml")
	writeFile(t, cfgPath, fmt.Sprintf(`
[secrets.arr_key]
secret_file = %q

[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "10s"

[watcher.providers.ext_http_prov]
plugin = "external-http"
endpoint = %q

[watcher.providers.ext_exec_prov]
plugin = "external-exec"
binary_path = %q

[watcher.checks.arr_health]
enabled = true
service = "prowlarr"
plugin = "http"
failure_threshold = 1
severity = "sev2"
remediation = "arr_resync"

[watcher.checks.arr_health.params]
url = %q
auth_header = "X-Api-Key"
secret_ref = "arr_key"
expect_status = 200
expect_empty_array = true

[watcher.checks.reject_health]
enabled = true
service = "bazarr"
plugin = "http"
failure_threshold = 1
severity = "sev2"
remediation = "reject_resync"

[watcher.checks.reject_health.params]
url = %q
expect_status = 200
expect_empty_array = true

[watcher.checks.ext_http_check]
enabled = true
service = "queue"
plugin = "external-http"
provider = "ext_http_prov"
failure_threshold = 1
severity = "sev3"

[watcher.checks.ext_exec_check]
enabled = true
service = "disk"
plugin = "external-exec"
provider = "ext_exec_prov"
failure_threshold = 1
severity = "sev3"

[watcher.remediations.arr_resync]
enabled = true
plugin = "http"
action = "arr_command"
# require_approval omitted intentionally: must default to true.

[watcher.remediations.arr_resync.fixed_params]
base_url = %q
api_version = "v1"
command_name = "ApplicationIndexerSync"
secret_ref = "arr_key"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.reject_resync]
enabled = true
plugin = "http"
action = "arr_command"

[watcher.remediations.reject_resync.fixed_params]
base_url = %q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"
`, apiKeyFile, extHTTPSrv.URL, execPlugin,
		targetSrv.URL+"/api/v1/health",
		rejectSrv.URL+"/api/v1/health",
		targetSrv.URL,
		rejectSrv.URL), 0o600)

	runJSON := func(wantCode int, args ...string) map[string]any {
		t.Helper()
		res := e.Run(ctx, e.Root, bins.Lotan, args...)
		if res.Code != wantCode {
			t.Fatalf("lotan %v = exit %d, stdout=%q stderr=%q; want exit %d", args, res.Code, res.Stdout, res.Stderr, wantCode)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("lotan %v invalid JSON: %v (stdout=%q)", args, err, res.Stdout)
		}
		return doc
	}

	// ---- 3. Standalone `lotan watcher run --once --json` ----
	runDoc := runJSON(0, "watcher", "run", "--config", cfgPath, "--db", dbPath, "--once", "--json")
	if runDoc["schema"] != "lotan.watcher.run/v1" {
		t.Fatalf("watcher run schema = %v, want lotan.watcher.run/v1", runDoc["schema"])
	}
	if remediateCalls.Load() != 0 {
		t.Fatalf("remediation executed %d times before approval; want 0 (default require_approval=true)", remediateCalls.Load())
	}

	// ---- 4. Operator verbs (lotan.watcher.*/v1 JSON) ----
	statusDoc := runJSON(0, "watcher", "status", "--local", dbPath, "--json")
	if statusDoc["schema"] != "lotan.watcher.status/v1" {
		t.Fatalf("status schema = %v", statusDoc["schema"])
	}

	incDoc := runJSON(0, "watcher", "incidents", "--local", dbPath, "--json")
	if incDoc["schema"] != "lotan.watcher.incidents/v1" {
		t.Fatalf("incidents schema = %v", incDoc["schema"])
	}
	rawIncs, _ := json.Marshal(incDoc["incidents"])
	var incidents []struct {
		IncidentID string `json:"incident_id"`
		CheckName  string `json:"check_name"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(rawIncs, &incidents); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	incByCheck := map[string]string{}
	for _, in := range incidents {
		incByCheck[in.CheckName] = in.IncidentID
	}
	for _, want := range []string{"arr_health", "reject_health", "ext_http_check"} {
		if incByCheck[want] == "" {
			t.Fatalf("missing open incident for %s in %+v", want, incidents)
		}
	}
	if incByCheck["ext_exec_check"] != "" {
		t.Fatalf("ext_exec_check should be ok (env scrubbed), got incident %s", incByCheck["ext_exec_check"])
	}

	checksDoc := runJSON(0, "watcher", "checks", "--local", dbPath, "--json")
	if checksDoc["schema"] != "lotan.watcher.checks/v1" {
		t.Fatalf("checks schema = %v", checksDoc["schema"])
	}
	rawChecks, _ := json.Marshal(checksDoc["checks"])
	var checks []struct {
		CheckName string `json:"CheckName"`
		Status    string `json:"Status"`
		Summary   string `json:"Summary"`
	}
	if err := json.Unmarshal(rawChecks, &checks); err != nil {
		t.Fatalf("decode checks: %v", err)
	}
	if !slices.ContainsFunc(checks, func(c struct {
		CheckName string `json:"CheckName"`
		Status    string `json:"Status"`
		Summary   string `json:"Summary"`
	}) bool {
		return c.CheckName == "ext_exec_check" && c.Status == "ok" && strings.Contains(c.Summary, "exec probe clean")
	}) {
		t.Fatalf("checks = %+v, want ext_exec_check ok with scrubbed env", checks)
	}

	runnersDoc := runJSON(0, "watcher", "runners", "--local", dbPath, "--json")
	if runnersDoc["schema"] != "lotan.watcher.runners/v1" {
		t.Fatalf("runners schema = %v", runnersDoc["schema"])
	}

	trigDoc := runJSON(0, "watcher", "trigger", "ext_exec_check", "--local", dbPath, "--config", cfgPath, "--json")
	if trigDoc["schema"] != "lotan.watcher.trigger/v1" {
		t.Fatalf("trigger schema = %v", trigDoc["schema"])
	}

	// ---- 5. `show` + local `approve` and `reject` ----
	showAction := func(incID string) string {
		t.Helper()
		showDoc := runJSON(0, "watcher", "show", incID, "--local", dbPath, "--json")
		if showDoc["schema"] != "lotan.watcher.show/v1" {
			t.Fatalf("show schema = %v", showDoc["schema"])
		}
		rawAct, _ := json.Marshal(showDoc["actions"])
		var actions []struct {
			ActionID string `json:"ActionID"`
			Status   string `json:"Status"`
		}
		if err := json.Unmarshal(rawAct, &actions); err != nil {
			t.Fatalf("decode actions: %v", err)
		}
		for _, a := range actions {
			if a.Status == "pending_approval" {
				return a.ActionID
			}
		}
		t.Fatalf("incident %s has no pending_approval action in %+v", incID, actions)
		return ""
	}

	approveActionID := showAction(incByCheck["arr_health"])
	rejectActionID := showAction(incByCheck["reject_health"])

	approveDoc := runJSON(0, "watcher", "approve", approveActionID, "--local", dbPath, "--config", cfgPath, "--actor", "alice", "--note", "approved in itest", "--json")
	if approveDoc["schema"] != "lotan.watcher.approve/v1" {
		t.Fatalf("approve schema = %v", approveDoc["schema"])
	}
	if remediateCalls.Load() != 1 {
		t.Fatalf("remediation calls after local approve = %d, want 1", remediateCalls.Load())
	}

	// Verify incident resolved after PostVerify succeeded.
	showAfter := runJSON(0, "watcher", "show", incByCheck["arr_health"], "--local", dbPath, "--json")
	incMap, _ := showAfter["incident"].(map[string]any)
	if incMap["status"] != "resolved" {
		t.Fatalf("arr_health incident status after approve = %v, want resolved", incMap["status"])
	}

	rejectDoc := runJSON(0, "watcher", "reject", rejectActionID, "--local", dbPath, "--actor", "bob", "--note", "manual handling", "--json")
	if rejectDoc["schema"] != "lotan.watcher.reject/v1" {
		t.Fatalf("reject schema = %v", rejectDoc["schema"])
	}
	showRejected := runJSON(0, "watcher", "show", incByCheck["reject_health"], "--local", dbPath, "--json")
	rawRejAct, _ := json.Marshal(showRejected["actions"])
	if !strings.Contains(string(rawRejAct), `"Status":"rejected"`) {
		t.Fatalf("reject_health actions after reject = %s, want status rejected", rawRejAct)
	}
}
