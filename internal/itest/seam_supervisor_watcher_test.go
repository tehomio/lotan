//go:build integration

package itest_test

// IT-SUP-15: compiled-binary process-boundary proof for standalone `lotan
// watcher`: real SQLite (migration v15), real external-exec subprocess with
// scrubbed parent env, real external-http server, exit-2 fail-closed startup
// validation, lotan.watcher.*/v1 JSON across the process boundary, and
// execution of the shipped self-hosted deploy/watcher.example.toml via the
// command declared in deploy/docker-compose.watcher.yml.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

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
			"openspec/specs/lotan/cli/supervisor/spec.md#Standalone no-server watcher execution and hub-connected runner CLI",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Trusted server-side watcher and notifier configuration with fail-closed validation",
			"openspec/specs/lotan/payload/bundled-suites/spec.md#Incident-watcher triage guidance in lotan-supervisor-alerts skill and self-hosted compose bundle",
		},
		MaxDuration: 15 * time.Second,
	})

	e := NewEnv(t)
	e.Setenv("LOTAN_TEST_SECRET_MUST_NOT_LEAK", "top-secret-parent-env-value")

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

	// ---- 1. Process-boundary fail-closed exit 2 (no SQLite DB created) ----
	badCfg := filepath.Join(e.Root, "bad-unknown-key.toml")
	badDB := filepath.Join(e.Root, "bad-unknown-key.sqlite")
	writeFile(t, badCfg, "[watcher]\nenabled = true\nunknown_option = true\n", 0o600)
	if res := e.Run(ctx, e.Root, bins.Lotan, "watcher", "run", "--config", badCfg, "--db", badDB, "--once", "--json"); res.Code != 2 {
		t.Fatalf("bad config exit %d, stdout=%q stderr=%q; want exit 2", res.Code, res.Stdout, res.Stderr)
	}
	if _, err := os.Stat(badDB); err == nil {
		t.Fatalf("bad config created SQLite DB %s before failing closed", badDB)
	}

	// ---- 2. Shipped self-hosted bundle: deploy/docker-compose.watcher.yml + deploy/watcher.example.toml ----
	// Parse the standalone service's declared command from the shipped compose
	// file and execute the real compiled binary against a temp copy of
	// deploy/watcher.example.toml (substituting only container secret paths and
	// external service hostnames with local loopback fakes).
	composeBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "docker-compose.watcher.yml"))
	if err != nil {
		t.Fatalf("read deploy/docker-compose.watcher.yml: %v", err)
	}
	var compose struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeBytes, &compose); err != nil {
		t.Fatalf("parse deploy/docker-compose.watcher.yml: %v", err)
	}
	standaloneCmd := compose.Services["watcher-standalone"].Command
	if len(standaloneCmd) == 0 {
		t.Fatalf("deploy/docker-compose.watcher.yml missing services.watcher-standalone.command")
	}

	var healthzHits, promqlHits atomic.Int64
	bundleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/silences"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/query"):
			promqlHits.Add(1)
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0"]}]}}`))
		case r.URL.Path == "/healthz":
			healthzHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(bundleSrv.Close)

	bundleURL, err := url.Parse(bundleSrv.URL)
	if err != nil {
		t.Fatalf("parse bundleSrv.URL %q: %v", bundleSrv.URL, err)
	}

	bundleSecretsDir := filepath.Join(e.Root, "bundle-secrets")
	writeFile(t, filepath.Join(bundleSecretsDir, "app-api-key"), "bundle-app-key\n", 0o600)
	writeFile(t, filepath.Join(bundleSecretsDir, "alertmanager-token"), "bundle-am-token\n", 0o600)

	exampleBytes, err := os.ReadFile(filepath.Join("..", "..", "deploy", "watcher.example.toml"))
	if err != nil {
		t.Fatalf("read deploy/watcher.example.toml: %v", err)
	}
	bundleCfgText := strings.NewReplacer(
		"/var/run/lotan-secrets", bundleSecretsDir,
		"http://alertmanager:9093", bundleSrv.URL,
		"http://prometheus:9090", bundleSrv.URL,
		"http://app-api:8080", bundleSrv.URL,
	).Replace(string(exampleBytes))
	var parsedExample map[string]any
	if err := toml.Unmarshal([]byte(bundleCfgText), &parsedExample); err != nil {
		t.Fatalf("parse substituted deploy/watcher.example.toml: %v", err)
	}
	var checkSubstitutedURLs func(path string, v any)
	checkSubstitutedURLs = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				checkSubstitutedURLs(path+"."+k, val)
			}
		case []any:
			for i, val := range x {
				checkSubstitutedURLs(fmt.Sprintf("%s[%d]", path, i), val)
			}
		case string:
			if strings.Contains(x, "://") {
				u, err := url.Parse(x)
				if err != nil {
					t.Fatalf("deploy/watcher.example.toml %s has invalid URL %q: %v", path, x, err)
				}
				if u.Host != bundleURL.Host {
					t.Fatalf("deploy/watcher.example.toml %s contains unsubstituted host in URL %q (got %q, want loopback fake %q)", path, x, u.Host, bundleURL.Host)
				}
			}
		}
	}
	checkSubstitutedURLs("root", parsedExample)
	bundleCfg := filepath.Join(e.Root, "watcher.example.copy.toml")
	bundleDB := filepath.Join(e.Root, "bundle.sqlite")
	writeFile(t, bundleCfg, bundleCfgText, 0o600)

	bundleArgs := make([]string, 0, len(standaloneCmd)+2)
	for _, arg := range standaloneCmd {
		switch arg {
		case "/etc/lotan/watcher.toml":
			bundleArgs = append(bundleArgs, bundleCfg)
		case "/var/lib/lotan/watcher.sqlite":
			bundleArgs = append(bundleArgs, bundleDB)
		default:
			bundleArgs = append(bundleArgs, arg)
		}
	}
	bundleArgs = append(bundleArgs, "--once", "--json")
	bundleRes := e.Run(ctx, e.Root, bins.Lotan, bundleArgs...)
	if bundleRes.Code != 0 {
		t.Fatalf("shipped bundle run exit %d, stdout=%q stderr=%q; want exit 0", bundleRes.Code, bundleRes.Stdout, bundleRes.Stderr)
	}
	var bundleReport watcher.StandaloneRunReport
	if err := json.Unmarshal([]byte(bundleRes.Stdout), &bundleReport); err != nil {
		t.Fatalf("shipped bundle run invalid JSON: %v (stdout=%q)", err, bundleRes.Stdout)
	}
	if bundleReport.Schema != watcher.RunReportSchema {
		t.Fatalf("shipped bundle run schema = %q, want %q", bundleReport.Schema, watcher.RunReportSchema)
	}
	if bundleReport.ChecksRun != 2 || len(bundleReport.Checks) != 2 {
		t.Fatalf("shipped bundle checks_run = %d (len(checks)=%d), want 2; report=%+v", bundleReport.ChecksRun, len(bundleReport.Checks), bundleReport)
	}
	if bundleReport.IncidentsOpened != 0 {
		t.Fatalf("shipped bundle incidents_opened = %d, want 0; report=%+v", bundleReport.IncidentsOpened, bundleReport)
	}
	for _, c := range bundleReport.Checks {
		if c.Status != string(watcher.StatusOK) {
			t.Errorf("shipped bundle check %q status = %q, want %q (summary=%q)", c.CheckName, c.Status, watcher.StatusOK, c.Summary)
		}
	}
	if healthzHits.Load() < 1 {
		t.Errorf("shipped bundle loopback fake received %d requests on /healthz, want >= 1", healthzHits.Load())
	}
	if promqlHits.Load() < 1 {
		t.Errorf("shipped bundle loopback fake received %d requests on /api/v1/query, want >= 1", promqlHits.Load())
	}

	// ---- 3. Compiled binary + real external-http server + real external-exec subprocess ----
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

	// External-exec script verifies scrubbed env across the real OS process
	// boundary (LOTAN_TEST_SECRET_MUST_NOT_LEAK must be empty).
	execPlugin := filepath.Join(e.Root, "ext-exec-probe.sh")
	writeFile(t, execPlugin, `#!/bin/sh
cat >/dev/null
if [ -n "$LOTAN_TEST_SECRET_MUST_NOT_LEAK" ]; then
  printf '{"schema":"lotan.watcher.plugin.resp/v1","status":"failing","summary":"parent env leaked"}\n'
  exit 0
fi
printf '{"schema":"lotan.watcher.plugin.resp/v1","status":"ok","summary":"exec probe clean","evidence":{"env_scrubbed":true}}\n'
`, 0o700)

	dbPath := filepath.Join(e.Root, "watcher.sqlite")
	cfgPath := filepath.Join(e.Root, "watcher.toml")
	writeFile(t, cfgPath, fmt.Sprintf(`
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
`, extHTTPSrv.URL, execPlugin), 0o600)

	runDoc := runJSON(0, "watcher", "run", "--config", cfgPath, "--db", dbPath, "--once", "--json")
	if runDoc["schema"] != "lotan.watcher.run/v1" {
		t.Fatalf("watcher run schema = %v, want lotan.watcher.run/v1", runDoc["schema"])
	}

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
		IncidentID string `json:"incidentId"`
		CheckName  string `json:"checkName"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(rawIncs, &incidents); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(incidents) != 1 || incidents[0].CheckName != "ext_http_check" || incidents[0].Status != "open" {
		t.Fatalf("incidents = %+v, want only open ext_http_check (ext_exec_check must be ok with scrubbed env)", incidents)
	}

	checksDoc := runJSON(0, "watcher", "checks", "--local", dbPath, "--json")
	if checksDoc["schema"] != "lotan.watcher.checks/v1" {
		t.Fatalf("checks schema = %v", checksDoc["schema"])
	}
	rawChecks, _ := json.Marshal(checksDoc["checks"])
	var checks []struct {
		CheckName string `json:"checkName"`
		Status    string `json:"status"`
		Summary   string `json:"summary"`
	}
	if err := json.Unmarshal(rawChecks, &checks); err != nil {
		t.Fatalf("decode checks: %v", err)
	}
	if !slices.ContainsFunc(checks, func(c struct {
		CheckName string `json:"checkName"`
		Status    string `json:"status"`
		Summary   string `json:"summary"`
	}) bool {
		return c.CheckName == "ext_exec_check" && c.Status == "ok" && strings.Contains(c.Summary, "exec probe clean")
	}) {
		t.Fatalf("checks = %+v, want ext_exec_check ok with scrubbed env", checks)
	}
}
