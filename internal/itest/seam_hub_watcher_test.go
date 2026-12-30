//go:build integration

package itest_test

// IT-HUB-26: real lotan-server (seamserver) + `lotan watcher runner` over gRPC
// with loopback fakes covering runner auth/scoping (zero bead leases),
// WatchJob patrol -> durable hub_incidents across restart, blast-radius
// topology parent/child grouping, automatic Tier 0 ChangeProvider recent-change
// correlation, Alertmanager maintenance silence suppression, quiet-hours hold
// vs sev1 page, default require_approval=true incident-remediate approval card
// + 403 for non-admin + admin approve -> PreCheck/Execute/PostVerify, failed
// post-verify & operator reject -> circuit breaker + Tier 2 bead escalation,
// opt-in require_approval=false, postmortem/toil-reduction bead on resolved
// sev1, runner-offline self-monitor sev1 + auto-resolve on reconnect,
// NotifierPlugin escalation_needs_decision + SSRF block, all 8 incident/watcher
// HTTP routes, and bounded-cardinality lotan.incident.* OTel metrics.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// TestITHub26WatcherRunnerPatrolRemediationAndMetrics is IT-HUB-26.
func TestITHub26WatcherRunnerPatrolRemediationAndMetrics(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-26",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Durable incident ledger (migration v15) and subscriber-based DefectsFlow integration",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Push-based beadless WatchJob dispatch over HubService.Connect",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Three-tier incident autonomy with approval-gated Tier 1 remediation by default",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Pluggable maintenance silence suppression and quiet-hours notification holding",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Reusable server-side NotifierPlugin plane with SSRF protection",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Blast-radius correlation, automatic recent-change correlation, postmortem toil loop, and watcher self-monitoring",
			"openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Authenticated incident, check, and watcher-runner HTTP/SSE APIs",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Trusted server-side watcher and notifier configuration with fail-closed validation",
			"openspec/specs/lotan/cli/supervisor/spec.md#Standalone no-server watcher execution and hub-connected runner CLI",
			"openspec/specs/lotan/observability/metrics-and-logs/spec.md#Bounded-cardinality lotan.incident.* OpenTelemetry metrics",
		},
		MaxDuration: 15 * time.Second,
	})

	e := NewEnv(t)

	// ---- 1. Loopback fakes ----
	// Fake Dolt with one open bead: the watcher runner must NEVER receive a
	// bead lease for it.
	dolt := StartDolt(t, DoltIssue{
		ID:     "app-unleased-1",
		Title:  "Open bead that watcher-runner must never lease",
		Status: "open",
	})

	// Fake OTLP/HTTP metrics collector.
	collector := newOTLPCollector(t)

	// Fake Discord webhook (explicitly allowlisted on seamserver only).
	var (
		discordMu       sync.Mutex
		discordPayloads []string
	)
	discordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		discordMu.Lock()
		discordPayloads = append(discordPayloads, string(raw))
		discordMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(discordSrv.Close)
	discordURL, err := url.Parse(discordSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	discordHas := func(substr string) bool {
		discordMu.Lock()
		defer discordMu.Unlock()
		for _, p := range discordPayloads {
			if strings.Contains(p, substr) {
				return true
			}
		}
		return false
	}

	// Second loopback server NOT in the seamserver allowlist: proves the real
	// SSRF DialContext blocks private/loopback addresses with zero outbound I/O.
	var ssrfHits atomic.Int32
	ssrfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ssrfHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ssrfSrv.Close)

	// Fake Alertmanager returning an active [tevel-maint:] silence for service "silenced_svc".
	amSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/silences") {
			http.NotFound(w, r)
			return
		}
		now := time.Now().UTC()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id":        "sil-maint-1",
			"comment":   "[tevel-maint:] scheduled media maintenance",
			"createdBy": "ops",
			"startsAt":  now.Add(-5 * time.Minute).Format(time.RFC3339),
			"endsAt":    now.Add(30 * time.Minute).Format(time.RFC3339),
			"status":    map[string]any{"state": "active"},
			"matchers":  []map[string]any{{"name": "service", "value": "silenced_svc", "isRegex": false}},
		}})
	}))
	t.Cleanup(amSrv.Close)

	// Fake K8s REST API for built-in k8s ChangeProvider (Flux Kustomization).
	k8sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "kustomizations") {
			ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"metadata": map[string]any{"name": "media-stack", "namespace": "flux-system"},
					"status": map[string]any{
						"lastAppliedRevision": "main@sha1:deadbeef",
						"conditions": []map[string]any{{
							"type":               "Ready",
							"status":             "True",
							"lastTransitionTime": ts,
							"message":            "Applied revision: main@sha1:deadbeef",
						}},
					},
				}},
			})
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	t.Cleanup(k8sSrv.Close)

	// Fake probe + remediation targets.
	var (
		rootFail        atomic.Bool
		childFail       atomic.Bool
		approvalHealthy atomic.Bool
		optinHealthy    atomic.Bool
		sev1Fail        atomic.Bool
		quietFail       atomic.Bool
		silencedFail    atomic.Bool
		circuitFail     atomic.Bool
		rejectFail      atomic.Bool

		approvalExecs atomic.Int32
		optinExecs    atomic.Int32
		circuitExecs  atomic.Int32
		rejectExecs   atomic.Int32
	)
	rootFail.Store(true)
	silencedFail.Store(true)
	quietFail.Store(true)
	sev1Fail.Store(true)

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/root/health":
			if rootFail.Load() {
				_, _ = w.Write([]byte(`[{"message":"postgres down"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case "/child/health":
			if childFail.Load() {
				_, _ = w.Write([]byte(`[{"message":"prowlarr cannot reach postgres"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case "/silenced/health":
			if silencedFail.Load() {
				_, _ = w.Write([]byte(`[{"message":"maintenance restart"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case "/quiet/health":
			if quietFail.Load() {
				_, _ = w.Write([]byte(`[{"message":"minor cache miss"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case "/sev1/health":
			if sev1Fail.Load() {
				_, _ = w.Write([]byte(`[{"message":"critical storage offline"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case "/approval/api/v1/health":
			if approvalHealthy.Load() {
				_, _ = w.Write([]byte(`[]`))
			} else {
				_, _ = w.Write([]byte(`[{"message":"approval target unhealthy"}]`))
			}
		case "/approval/api/v1/command":
			approvalExecs.Add(1)
			approvalHealthy.Store(true)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1,"status":"queued"}`))
		case "/optin/api/v1/health":
			if optinHealthy.Load() {
				_, _ = w.Write([]byte(`[]`))
			} else {
				_, _ = w.Write([]byte(`[{"message":"optin target unhealthy"}]`))
			}
		case "/optin/api/v1/command":
			optinExecs.Add(1)
			optinHealthy.Store(true)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":2,"status":"queued"}`))
		case "/circuit/api/v1/health":
			if !circuitFail.Load() {
				_, _ = w.Write([]byte(`[]`))
			} else {
				// Remains unhealthy even after command -> PostVerify fails!
				_, _ = w.Write([]byte(`[{"message":"persistent failure"}]`))
			}
		case "/circuit/api/v1/command":
			circuitExecs.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":3,"status":"queued"}`))
		case "/reject/api/v1/health":
			if !rejectFail.Load() {
				_, _ = w.Write([]byte(`[]`))
			} else {
				_, _ = w.Write([]byte(`[{"message":"rejectable failure"}]`))
			}
		case "/reject/api/v1/command":
			rejectExecs.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":4,"status":"queued"}`))
		case "/manual/health":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(targetSrv.Close)
	approvalHealthy.Store(true)
	optinHealthy.Store(true)

	// ---- 2. Configuration files ----
	repos := forgeHubRepos(e, dolt, e.Origin)

	discordURLFile := filepath.Join(e.Root, "discord.url")
	writeFile(t, discordURLFile, discordSrv.URL+"/webhook\n", 0o600)
	ssrfURLFile := filepath.Join(e.Root, "ssrf.url")
	writeFile(t, ssrfURLFile, ssrfSrv.URL+"/blocked\n", 0o600)

	quietNow := time.Now().UTC()
	quietStart := quietNow.Add(-1 * time.Hour).Format("15:04")
	quietEnd := quietNow.Add(2 * time.Hour).Format("15:04")

	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, fmt.Sprintf(`
[flows.alerts]
enabled = true

[watcher]
enabled = true
default_check_interval = "200ms"
job_timeout = "5s"
change_lookback = "1h"
change_providers = ["k8s_changes"]
silence_provider = "am_maint"

[watcher.self_monitor]
enabled = true
runner_offline_after = "300ms"
check_stale_multiplier = 20

[watcher.postmortem]
enabled = true
on_severities = ["sev1"]
recurrence_threshold = 3
recurrence_window = "24h"
auto_file_bead = true
bead_labels = ["postmortem", "toil-reduction"]

[watcher.topology]
storm_window = "5m"

[watcher.topology.services.prowlarr]
depends_on = ["postgres"]

[watcher.quiet_hours]
enabled = true
timezone = "UTC"
start = %[20]q
end = %[21]q
bypass_severities = ["sev1"]
morning_digest = true

[watcher.providers.am_maint]
plugin = "alertmanager"
runner_tags = ["homelab"]
endpoint = %[1]q
tag_prefix = "[tevel-maint:]"

[watcher.providers.k8s_changes]
plugin = "k8s"
runner_tags = ["homelab"]
endpoint = %[2]q

[watcher.checks.root_db]
enabled = true
repo = %[3]q
service = "postgres"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
[watcher.checks.root_db.params]
url = %[4]q
expect_status = 200
expect_empty_array = true

[watcher.checks.child_arr]
enabled = true
repo = %[3]q
service = "prowlarr"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
remediation = "child_noop"
[watcher.checks.child_arr.params]
url = %[5]q
expect_status = 200
expect_empty_array = true

[watcher.checks.silenced_check]
enabled = true
repo = %[3]q
service = "silenced_svc"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
[watcher.checks.silenced_check.params]
url = %[6]q
expect_status = 200
expect_empty_array = true

[watcher.checks.quiet_check]
enabled = true
repo = %[3]q
service = "quiet_svc"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev3"
[watcher.checks.quiet_check.params]
url = %[7]q
expect_status = 200
expect_empty_array = true

[watcher.checks.sev1_check]
enabled = true
repo = %[3]q
service = "storage"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev1"
[watcher.checks.sev1_check.params]
url = %[8]q
expect_status = 200
expect_empty_array = true

[watcher.checks.approval_check]
enabled = true
repo = %[3]q
service = "sonarr"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
remediation = "approval_play"
[watcher.checks.approval_check.params]
url = %[9]q
expect_status = 200
expect_empty_array = true

[watcher.checks.optin_check]
enabled = true
repo = %[3]q
service = "radarr"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
remediation = "optin_play"
[watcher.checks.optin_check.params]
url = %[10]q
expect_status = 200
expect_empty_array = true

[watcher.checks.circuit_check]
enabled = true
repo = %[3]q
service = "lidarr"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
remediation = "circuit_play"
[watcher.checks.circuit_check.params]
url = %[11]q
expect_status = 200
expect_empty_array = true

[watcher.checks.reject_check]
enabled = true
repo = %[3]q
service = "bazarr"
plugin = "http"
runner_tags = ["homelab"]
interval = "200ms"
failure_threshold = 1
severity = "sev2"
remediation = "reject_play"
[watcher.checks.reject_check.params]
url = %[12]q
expect_status = 200
expect_empty_array = true

[watcher.checks.manual_check]
enabled = true
repo = %[3]q
service = "manual_svc"
plugin = "http"
runner_tags = ["homelab"]
interval = "1h"
failure_threshold = 1
severity = "sev3"
[watcher.checks.manual_check.params]
url = %[22]q
expect_status = 200
expect_empty_array = true

[watcher.remediations.child_noop]
enabled = true
repo = %[3]q
plugin = "http"
action = "arr_command"
runner_tags = ["homelab"]
[watcher.remediations.child_noop.fixed_params]
base_url = %[13]q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.approval_play]
enabled = true
repo = %[3]q
plugin = "http"
action = "arr_command"
runner_tags = ["homelab"]
# require_approval omitted -> defaults to true.
[watcher.remediations.approval_play.fixed_params]
base_url = %[14]q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.optin_play]
enabled = true
repo = %[3]q
plugin = "http"
action = "arr_command"
runner_tags = ["homelab"]
require_approval = false
[watcher.remediations.optin_play.fixed_params]
base_url = %[15]q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.circuit_play]
enabled = true
repo = %[3]q
plugin = "http"
action = "arr_command"
runner_tags = ["homelab"]
require_approval = false
max_attempts_per_window = 1
attempt_window = "1h"
cooldown = "1ms"
circuit_breaker_duration = "1h"
[watcher.remediations.circuit_play.fixed_params]
base_url = %[16]q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[watcher.remediations.reject_play]
enabled = true
repo = %[3]q
plugin = "http"
action = "arr_command"
runner_tags = ["homelab"]
[watcher.remediations.reject_play.fixed_params]
base_url = %[17]q
api_version = "v1"
command_name = "ApplicationIndexerSync"
post_verify_path = "/api/v1/health"
post_verify_delay = "10ms"

[deploy.adapters.noop]
command = ["/bin/true"]
timeout = "30s"
require_approval = true

[notifiers.discord_ops]
enabled = true
plugin = "discord"
webhook_url_file = %[18]q
events = ["incident_opened", "incident_resolved", "incident_escalated", "approval_pending", "escalation_needs_decision", "postmortem_due"]
min_severity = "sev3"
repeat_interval = "1h"

[notifiers.ssrf_blocked]
enabled = true
plugin = "webhook"
webhook_url_file = %[19]q
events = ["incident_opened"]
min_severity = "sev1"
repeat_interval = "1h"
`, amSrv.URL, k8sSrv.URL, hubRepoName,
		targetSrv.URL+"/root/health",
		targetSrv.URL+"/child/health",
		targetSrv.URL+"/silenced/health",
		targetSrv.URL+"/quiet/health",
		targetSrv.URL+"/sev1/health",
		targetSrv.URL+"/approval/api/v1/health",
		targetSrv.URL+"/optin/api/v1/health",
		targetSrv.URL+"/circuit/api/v1/health",
		targetSrv.URL+"/reject/api/v1/health",
		targetSrv.URL+"/child",
		targetSrv.URL+"/approval",
		targetSrv.URL+"/optin",
		targetSrv.URL+"/circuit",
		targetSrv.URL+"/reject",
		discordURLFile, ssrfURLFile,
		quietStart, quietEnd,
		targetSrv.URL+"/manual/health"), 0o600)

	// ---- 3. Start seamserver + watcher runner ----
	e.Setenv("LOTAN_SEAM_WATCHER_TICK", "100ms")
	e.Setenv("LOTAN_SEAM_NOTIFIER_ALLOW_ADDR", discordURL.Host)
	e.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)

	startHub := func() *Server {
		s := e.StartSeamServer("--strict-worker-auth", "--repos-config", repos, "--supervisor-config", supCfg)
		waitHubRepo(t, s)
		return s
	}
	s := startHub()

	workerToken := mintWorkerToken(t, s, "watcher-runner-1", hubRepoName)
	operatorToken := mintToken(t, s, "sup-watcher", "supervisor", hubRepoName)
	workerTokenFile := filepath.Join(e.Root, "runner.token")
	writeFile(t, workerTokenFile, workerToken+"\n", 0o600)
	adminTokenFile := filepath.Join(e.Root, "admin.token")
	writeFile(t, adminTokenFile, s.Token+"\n", 0o600)

	runnerCfg := filepath.Join(e.Root, "runner.toml")
	writeFile(t, runnerCfg, fmt.Sprintf("[runner]\nrepo = %q\ntags = [\"homelab\"]\nmax_concurrent = 16\n", hubRepoName), 0o600)

	startRunner := func(hubURL string) *Proc {
		return e.Start("watcher-runner", e.Root, bins.Lotan, "watcher", "runner",
			"--hub", hubURL,
			"--token-file", workerTokenFile,
			"--config", runnerCfg,
			"--repo", hubRepoName,
			"--tags", "homelab")
	}
	runner := startRunner(s.URL)

	type incidentView struct {
		IncidentID       string          `json:"incidentId"`
		ParentIncidentID string          `json:"parentIncidentId"`
		SourceKind       string          `json:"sourceKind"`
		Service          string          `json:"service"`
		CheckName        string          `json:"checkName"`
		Severity         string          `json:"severity"`
		Status           string          `json:"status"`
		BeadID           string          `json:"beadId"`
		PostmortemBeadID string          `json:"postmortemBeadId"`
		ApprovalID       string          `json:"approvalId"`
		CircuitOpenUntil string          `json:"circuitOpenUntil"`
		Evidence         json.RawMessage `json:"evidence"`
	}
	getIncidents := func(srv *Server) []incidentView {
		code, body := hubCall(t, srv, http.MethodGet, hubRepoPath+"/incidents", srv.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET incidents = %d %s", code, body)
		}
		var doc struct {
			Incidents []incidentView `json:"incidents"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode incidents: %v (%s)", err, body)
		}
		return doc.Incidents
	}
	findInc := func(srv *Server, pred func(incidentView) bool) (incidentView, bool) {
		for _, in := range getIncidents(srv) {
			if pred(in) {
				return in, true
			}
		}
		return incidentView{}, false
	}
	getDetail := func(srv *Server, id string) (incidentView, string) {
		code, body := hubCall(t, srv, http.MethodGet, hubRepoPath+"/incidents/"+id, srv.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET incident %s = %d %s", id, code, body)
		}
		var doc struct {
			Incident incidentView `json:"incident"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode incident %s: %v", id, err)
		}
		return doc.Incident, string(body)
	}

	// ---- 4. Runner auth/scoping + zero bead leases ----
	WaitFor(t, hubWait, "watcher runner registered", func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/watcher/runners", s.Token, nil)
		return code == http.StatusOK && strings.Contains(string(body), `"mode":"watcher-runner"`)
	})
	// CLI `lotan watcher runners --hub ...` also sees the runner.
	cliRunners := e.Run(ctx, e.Root, bins.Lotan, "watcher", "runners", "--hub", s.URL, "--token-file", adminTokenFile, "--hub-repo", hubRepoName, "--json")
	var cliRunnersDoc struct {
		Schema  string `json:"schema"`
		Runners []struct {
			Mode string `json:"mode"`
		} `json:"runners"`
	}
	if cliRunners.Code != 0 || json.Unmarshal([]byte(cliRunners.Stdout), &cliRunnersDoc) != nil || cliRunnersDoc.Schema != "lotan.watcher.runners/v1" || len(cliRunnersDoc.Runners) != 1 || cliRunnersDoc.Runners[0].Mode != "watcher-runner" {
		t.Fatalf("lotan watcher runners = %d %q %q", cliRunners.Code, cliRunners.Stdout, cliRunners.Stderr)
	}
	// Zero bead leases for the watcher-runner.
	code, leaseBody := hubCall(t, s, http.MethodGet, "/api/v1/leases?state=all", s.Token, nil)
	if code != http.StatusOK {
		t.Fatalf("GET leases = %d %s", code, leaseBody)
	}
	var leases hubpb.LeaseList
	if err := protojson.Unmarshal(leaseBody, &leases); err != nil {
		t.Fatalf("decode leases: %v", err)
	}
	if len(leases.GetLeases()) != 0 {
		t.Fatalf("watcher-runner received %d bead leases; want 0", len(leases.GetLeases()))
	}

	// ---- 5. Patrol opens root, quiet_sev3, sev1; silenced_check is suppressed; ChangeProvider correlates ----
	var rootInc, sev1Inc, quietInc incidentView
	WaitFor(t, hubWait, "initial patrol incidents (root, sev1, quiet) opened", func() bool {
		var ok1, ok2, ok3 bool
		rootInc, ok1 = findInc(s, func(i incidentView) bool { return i.CheckName == "root_db" && i.Status == "open" })
		sev1Inc, ok2 = findInc(s, func(i incidentView) bool { return i.CheckName == "sev1_check" && i.Status == "open" })
		quietInc, ok3 = findInc(s, func(i incidentView) bool { return i.CheckName == "quiet_check" && i.Status == "open" })
		return ok1 && ok2 && ok3
	})
	// Silence check must be suppressed (no open incident for silenced_check, check status suppressed).
	WaitFor(t, hubWait, "silenced_check recorded as suppressed", func() bool {
		code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/watcher/checks", s.Token, nil)
		return code == http.StatusOK && strings.Contains(string(body), `"checkName":"silenced_check"`) && strings.Contains(string(body), `"status":"suppressed"`)
	})
	if _, found := findInc(s, func(i incidentView) bool { return i.CheckName == "silenced_check" && i.Status == "open" }); found {
		t.Fatalf("silenced_check opened an incident despite active [tevel-maint:] silence")
	}

	// Verify ChangeProvider correlated Flux Kustomization into evidence.recent_changes.
	WaitFor(t, hubWait, "ChangeProvider recent_changes correlated onto root_db", func() bool {
		_, raw := getDetail(s, rootInc.IncidentID)
		return strings.Contains(raw, "main@sha1:deadbeef") && strings.Contains(raw, "change_correlated")
	})

	// Quiet hours hold (sev3 held_quiet) vs sev1 bypass (delivered to Discord) + SSRF block.
	WaitFor(t, hubWait, "sev1 delivered to fake Discord", func() bool {
		return discordHas("sev1_check") || discordHas("storage")
	})
	if discordHas("quiet_svc") || discordHas("minor cache miss") {
		t.Fatalf("sev3 quiet_check bypassed quiet hours and was delivered to Discord")
	}
	// Verify quiet_check is held_quiet and ssrf_blocked failed with zero hits to ssrfSrv.
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: s.DBPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	WaitFor(t, hubWait, "held_quiet and ssrf failed notifications logged", func() bool {
		held, _ := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: hubRepoName, Status: hubstore.NotificationHeldQuiet})
		failed, _ := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: hubRepoName, Notifier: "ssrf_blocked", Status: hubstore.NotificationFailed})
		return len(held) > 0 && len(failed) > 0
	})
	if ssrfHits.Load() != 0 {
		t.Fatalf("SSRF-blocked notifier hit loopback server %d times; want 0", ssrfHits.Load())
	}

	// ---- 6. Blast-radius topology grouping: child_arr links to root_db and suppresses child card ----
	childFail.Store(true)
	var childInc incidentView
	WaitFor(t, hubWait, "child_arr linked to root_db parent", func() bool {
		var ok bool
		childInc, ok = findInc(s, func(i incidentView) bool {
			return i.CheckName == "child_arr" && i.ParentIncidentID == rootInc.IncidentID
		})
		return ok
	})
	if childInc.ApprovalID != "" || childInc.BeadID != "" {
		t.Fatalf("child_arr opened approval %q or bead %q while parent root_db is open", childInc.ApprovalID, childInc.BeadID)
	}

	// ---- 7. Restart lotan-server: hub_incidents survive restart ----
	s.Stop()
	runner.Stop()
	s = startHub()
	runner = startRunner(s.URL)
	WaitFor(t, hubWait, "watcher runner reconnected after hub restart", func() bool {
		code, body := hubCall(t, s, http.MethodGet, "/api/v1/watcher/runners", s.Token, nil)
		return code == http.StatusOK && strings.Contains(string(body), `"mode":"watcher-runner"`)
	})
	if _, ok := findInc(s, func(i incidentView) bool { return i.IncidentID == rootInc.IncidentID }); !ok {
		t.Fatalf("root_db incident %s did not survive hub restart", rootInc.IncidentID)
	}

	// ---- 8. Default require_approval=true card + 403 non-admin + admin approve -> PreCheck/Execute/PostVerify ----
	approvalHealthy.Store(false)
	var approvalInc incidentView
	WaitFor(t, hubWait, "approval_check opens incident with approvalId", func() bool {
		var ok bool
		approvalInc, ok = findInc(s, func(i incidentView) bool { return i.CheckName == "approval_check" && i.ApprovalID != "" })
		return ok
	})
	if approvalExecs.Load() != 0 {
		t.Fatalf("approval_play executed before approval")
	}
	// Non-admin (operator) approving incident-remediate gets 403.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+approvalInc.ApprovalID+"/decide", operatorToken, map[string]any{"decision": "approve"}); code != http.StatusForbidden {
		t.Fatalf("operator approving incident-remediate = %d %s, want 403", code, body)
	}
	// Admin approves -> PreCheck/Execute/PostVerify runs and resolves incident.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+approvalInc.ApprovalID+"/decide", s.Token, map[string]any{"decision": "approve", "note": "approved"}); code != http.StatusOK {
		t.Fatalf("admin approving incident-remediate = %d %s, want 200", code, body)
	}
	WaitFor(t, hubWait, "approval_check remediated and resolved", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.IncidentID == approvalInc.IncidentID })
		return ok && in.Status == "resolved" && approvalExecs.Load() == 1
	})

	// ---- 9. Opt-in require_approval=false executes automatically ----
	optinHealthy.Store(false)
	WaitFor(t, hubWait, "optin_check auto-remediated without approval card", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.CheckName == "optin_check" })
		return ok && in.Status == "resolved" && in.ApprovalID == "" && optinExecs.Load() == 1
	})

	// ---- 10. Failed PostVerify -> circuit breaker + Tier 2 bead; Operator reject -> Tier 2 bead ----
	circuitFail.Store(true)
	rejectFail.Store(true)
	WaitFor(t, hubWait, "circuit_check trips circuit breaker and files Tier 2 bead", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.CheckName == "circuit_check" })
		return ok && in.CircuitOpenUntil != "" && in.BeadID != "" && circuitExecs.Load() == 1
	})
	var rejectInc incidentView
	WaitFor(t, hubWait, "reject_check opens incident-remediate approval card", func() bool {
		var ok bool
		rejectInc, ok = findInc(s, func(i incidentView) bool { return i.CheckName == "reject_check" && i.ApprovalID != "" })
		return ok
	})
	// Rejecting the incident-remediate card escalates to a Tier 2 bead.
	if code, body := hubCall(t, s, http.MethodPost, "/api/v1/approvals/"+rejectInc.ApprovalID+"/decide", s.Token, map[string]any{"decision": "reject", "note": "escalate"}); code != http.StatusOK {
		t.Fatalf("rejecting incident-remediate = %d %s, want 200", code, body)
	}
	WaitFor(t, hubWait, "reject_check escalated to Tier 2 bead", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.IncidentID == rejectInc.IncidentID })
		return ok && in.BeadID != ""
	})
	if rejectExecs.Load() != 0 {
		t.Fatalf("reject_play executed %d times on reject path; want 0", rejectExecs.Load())
	}

	// ---- 11. Operator routes (resolve, suppress, run-check) + admin remediate route + postmortem bead on resolved sev1 ----
	sev1Fail.Store(false)
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/incidents/"+sev1Inc.IncidentID+"/resolve", operatorToken, map[string]any{"note": "storage restored"}); code != http.StatusOK {
		t.Fatalf("POST resolve sev1 = %d %s, want 200", code, body)
	}
	WaitFor(t, hubWait, "postmortem toil-reduction bead filed for resolved sev1", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.IncidentID == sev1Inc.IncidentID })
		return ok && in.PostmortemBeadID != ""
	})
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/incidents/"+quietInc.IncidentID+"/suppress", operatorToken, map[string]any{"note": "ack"}); code != http.StatusOK {
		t.Fatalf("POST suppress quiet_check = %d %s, want 200", code, body)
	}
	manualCheckRuns := func() int {
		code, body := hubCall(t, s, http.MethodGet, hubRepoPath+"/watcher/checks?check=manual_check", s.Token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET watcher/checks?check=manual_check = %d %s", code, body)
		}
		var doc struct {
			Checks []struct {
				CheckRunID string `json:"checkRunId"`
			} `json:"checks"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode watcher/checks: %v (%s)", err, body)
		}
		return len(doc.Checks)
	}
	WaitFor(t, hubWait, "manual_check initial run completed before on-demand trigger", func() bool {
		return manualCheckRuns() >= 1
	})
	runsBefore := manualCheckRuns()
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/watcher/run-check", operatorToken, map[string]any{"check": "manual_check"}); code != http.StatusAccepted {
		t.Fatalf("POST watcher/run-check = %d %s, want 202", code, body)
	}
	WaitFor(t, hubWait, "on-demand manual_check run recorded in GET /watcher/checks", func() bool {
		return manualCheckRuns() > runsBefore
	})
	// Operator POST remediate returns 403; admin POST remediate on suppressed incident returns 409.
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/incidents/"+rejectInc.IncidentID+"/remediate", operatorToken, map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("operator POST remediate = %d %s, want 403", code, body)
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/incidents/"+quietInc.IncidentID+"/remediate", s.Token, map[string]any{}); code != http.StatusConflict {
		t.Fatalf("admin POST remediate on suppressed incident = %d %s, want 409", code, body)
	}

	// ---- 12. NotifierPlugin for escalation_needs_decision ----
	supCC, err := grpc.NewClient(s.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = supCC.Close() })
	supStream, err := hubpb.NewHubServiceClient(supCC).SupervisorConnect(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.Token))
	if err != nil {
		t.Fatalf("SupervisorConnect: %v", err)
	}
	if err := supStream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{
		Hello: &hubpb.SupervisorHello{SupervisorId: "sup-watcher-it", Host: "test-host"},
	}}); err != nil {
		t.Fatalf("SupervisorConnect hello: %v", err)
	}
	if err := supStream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_State{
		State: &hubpb.SupervisorRuntimeState{
			Escalations: []*hubpb.SupervisorEscalation{{
				Id:          "esc-decide-it25",
				DedupKey:    "esc-decide-it25",
				Flow:        "unblock",
				Kind:        "scope-fork",
				Severity:    "sev1",
				Disposition: "needs_decision",
				Summary:     "human decision needed for watcher it25",
				CreatedAt:   time.Now().UTC().Format(time.RFC3339),
			}},
		},
	}}); err != nil {
		t.Fatalf("SupervisorConnect state: %v", err)
	}
	WaitFor(t, hubWait, "escalation_needs_decision delivered to Discord", func() bool {
		return discordHas("human decision needed for watcher it25")
	})

	// Non-incident hub_approvals card (deploy) logs one deduplicated held_quiet
	// approval_pending row on discord_ops through NotifyStore/NotifierHub, and
	// the incident-remediate card's approval_pending row carries coordinator
	// incident context (proving NotifyStore skipped it for WatcherCoordinator).
	mainSHA := e.Git("--git-dir", e.Origin, "rev-parse", "main")
	var deployResp struct {
		Error      string `json:"error"`
		ApprovalID string `json:"approvalId"`
	}
	if code, body := hubCall(t, s, http.MethodPost, hubRepoPath+"/deploy", operatorToken, map[string]any{
		"adapter":   "noop",
		"beadId":    "bd-it26-deploy",
		"deploySha": mainSHA,
	}); code != http.StatusConflict || json.Unmarshal(body, &deployResp) != nil || deployResp.Error != "approval-required" || deployResp.ApprovalID == "" {
		t.Fatalf("POST /deploy for non-incident approval notification = %d %s; want 409 approval-required with approvalId", code, body)
	}
	nonIncDedup := "approval_pending|" + deployResp.ApprovalID
	incDedup := "approval_pending|" + approvalInc.ApprovalID
	var incPayloadJSON string
	WaitFor(t, hubWait, "one deduplicated held_quiet approval_pending row per approval card on discord_ops", func() bool {
		rows, _ := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: hubRepoName})
		var nonIncHeld, nonIncTotal, incHeld, incTotal int
		incPayloadJSON = ""
		for _, row := range rows {
			if row.EventKind != "approval_pending" {
				continue
			}
			if row.DedupKey == nonIncDedup {
				nonIncTotal++
			}
			if row.DedupKey == incDedup {
				incTotal++
			}
			switch {
			case row.Notifier == "discord_ops" && row.DedupKey == nonIncDedup && row.Status == hubstore.NotificationHeldQuiet:
				nonIncHeld++
			case row.Notifier == "discord_ops" && row.DedupKey == incDedup && row.Status == hubstore.NotificationHeldQuiet:
				incHeld++
				incPayloadJSON = row.PayloadJSON
			}
		}
		return nonIncHeld == 1 && nonIncTotal == 1 && incHeld == 1 && incTotal == 1
	})
	var incPayload struct {
		IncidentID string            `json:"incident_id"`
		Fields     map[string]string `json:"fields"`
	}
	if err := json.Unmarshal([]byte(incPayloadJSON), &incPayload); err != nil {
		t.Fatalf("unmarshal incident approval_pending payload %q: %v", incPayloadJSON, err)
	}
	if incPayload.IncidentID != approvalInc.IncidentID || incPayload.Fields["check"] != "approval_check" {
		t.Fatalf("incident approval_pending payload = %+v; want incident_id=%q and fields.check=%q", incPayload, approvalInc.IncidentID, "approval_check")
	}

	// ---- 13. Runner-offline self-monitor sev1 + auto-resolve on reconnect ----
	runner.Stop()
	var selfInc incidentView
	WaitFor(t, hubWait, "runner-offline self-monitor opens sev1 self incident", func() bool {
		var ok bool
		selfInc, ok = findInc(s, func(i incidentView) bool { return i.SourceKind == "self" && i.Severity == "sev1" && i.Status == "open" })
		return ok
	})
	runner2 := startRunner(s.URL)
	defer runner2.Stop()
	WaitFor(t, hubWait, "runner-offline self incident auto-resolved on reconnect", func() bool {
		in, ok := findInc(s, func(i incidentView) bool { return i.IncidentID == selfInc.IncidentID })
		return ok && in.Status == "resolved"
	})

	// ---- 14. Flush OTLP exporter and verify bounded lotan.incident.* metrics ----
	s.Stop()
	metrics, _ := collector.snapshot()
	forbidden := []string{"incident_id", "fingerprint", "target_ref", "runner_client_id", "url"}
	for _, want := range []string{
		"lotan.incident.checks",
		"lotan.incident.check.duration",
		"lotan.incident.open",
		"lotan.incident.remediations",
		"lotan.incident.notifications",
		"lotan.incident.runners.connected",
	} {
		attrs, ok := metrics[want]
		if !ok {
			t.Errorf("OTLP collector missing metric %q; got %v", want, metrics)
			continue
		}
		for _, bad := range forbidden {
			if slices.Contains(attrs, bad) {
				t.Errorf("metric %q exported high-cardinality attribute %q (attrs=%v)", want, bad, attrs)
			}
		}
	}
}
