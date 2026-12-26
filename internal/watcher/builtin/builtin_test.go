package builtin_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/builtin"
)

func newTestSecrets(t *testing.T, vals map[string]string) *watcher.DefaultSecretResolver {
	t.Helper()
	dir := t.TempDir()
	sources := make(map[string]watcher.SecretSource, len(vals))
	for k, v := range vals {
		p := filepath.Join(dir, k)
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		sources[k] = watcher.SecretSource{File: p}
	}
	res, err := watcher.NewSecretResolver(sources)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestHTTPPluginProbesAndArrRemediations(t *testing.T) {
	ctx := context.Background()
	apiKey := "prowlarr-super-secret-999"
	arr := newFakeArrServer(t, apiKey)
	secrets := newTestSecrets(t, map[string]string{"arr_key": apiKey})
	plugin := builtin.NewHTTPPlugin(arr.server.Client())

	// 1. expect_empty_array: healthy then failing (with secret redaction).
	res, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Secrets: secrets,
		Params: map[string]any{
			"url":                arr.server.URL + "/api/v1/health",
			"auth_header":        "X-Api-Key",
			"secret_ref":         "arr_key",
			"expect_status":      200,
			"expect_empty_array": true,
		},
	})
	if err != nil || res.Status != watcher.StatusOK {
		t.Fatalf("healthy empty array probe = (%+v, %v)", res, err)
	}

	arr.mu.Lock()
	arr.healthItems = []any{map[string]any{"source": "IndexerCheck", "message": "sync failed with " + apiKey}}
	arr.mu.Unlock()

	res, err = plugin.Probe(ctx, watcher.ProbeRequest{
		Secrets: secrets,
		Params: map[string]any{
			"url":                arr.server.URL + "/api/v1/health",
			"auth_header":        "X-Api-Key",
			"secret_ref":         "arr_key",
			"expect_status":      200,
			"expect_empty_array": true,
		},
	})
	if err != nil || res.Status != watcher.StatusFailing {
		t.Fatalf("expected failing probe on non-empty array, got (%+v, %v)", res, err)
	}
	if strings.Contains(res.EvidenceJSON, apiKey) {
		t.Fatalf("evidence leaked API key: %s", res.EvidenceJSON)
	}

	// 2. arr_command remediation: PreCheck -> Execute -> PostVerify.
	arr.mu.Lock()
	arr.clearQueueOnCmd = true
	arr.mu.Unlock()

	cmdReq := watcher.RemediationRequest{
		Action:  "arr_command",
		Secrets: secrets,
		FixedParams: map[string]any{
			"base_url":          arr.server.URL,
			"api_version":       "v1",
			"command_name":      "ApplicationIndexerSync",
			"force_sync":        true,
			"secret_ref":        "arr_key",
			"post_verify_path":  "/api/v1/health",
			"post_verify_delay": "0s",
		},
	}
	pre, err := plugin.PreCheck(ctx, cmdReq)
	if err != nil || !pre.Passed {
		t.Fatalf("arr_command PreCheck = (%+v, %v)", pre, err)
	}
	execRes, err := plugin.Execute(ctx, cmdReq)
	if err != nil || !execRes.Passed {
		t.Fatalf("arr_command Execute = (%+v, %v)", execRes, err)
	}
	postRes, err := plugin.PostVerify(ctx, cmdReq)
	if err != nil || !postRes.Passed {
		t.Fatalf("arr_command PostVerify = (%+v, %v)", postRes, err)
	}
	arr.mu.Lock()
	if len(arr.commands) != 1 || arr.commands[0]["name"] != "ApplicationIndexerSync" || arr.commands[0]["forceSync"] != true {
		t.Fatalf("unexpected arr_command payload: %#v", arr.commands)
	}
	arr.mu.Unlock()

	// 3. arr_stalled_import probe: healthy queue returns StatusOK; stalled item returns StatusFailing.
	dlID := "0123456789abcdef0123456789abcdef"
	stalledProbeReq := watcher.ProbeRequest{
		Secrets: secrets,
		Params: map[string]any{
			"url":         arr.server.URL + "/api/v3/queue?includeUnknownSeriesItems=false",
			"auth_header": "X-Api-Key",
			"secret_ref":  "arr_key",
			"check_kind":  "arr_stalled_import",
		},
	}
	arr.mu.Lock()
	arr.queueRecords = []map[string]any{{
		"id":                    9,
		"title":                 "Healthy.Release",
		"downloadId":            dlID,
		"trackedDownloadStatus": "ok",
		"trackedDownloadState":  "downloading",
	}}
	arr.mu.Unlock()

	healthyQueueRes, err := plugin.Probe(ctx, stalledProbeReq)
	if err != nil || healthyQueueRes.Status != watcher.StatusOK {
		t.Fatalf("expected healthy arr_stalled_import probe, got (%+v, %v)", healthyQueueRes, err)
	}

	arr.mu.Lock()
	arr.queueRecords = []map[string]any{{
		"id":                    10,
		"title":                 "Example.Release",
		"downloadId":            dlID,
		"trackedDownloadStatus": "warning",
		"trackedDownloadState":  "importPending",
	}}
	arr.mu.Unlock()

	stalledRes, err := plugin.Probe(ctx, stalledProbeReq)
	if err != nil || stalledRes.Status != watcher.StatusFailing {
		t.Fatalf("expected failing arr_stalled_import probe, got (%+v, %v)", stalledRes, err)
	}

	// 4. arr_manual_import: rejections != [] fails PreCheck; rejections == [] passes full cycle.
	allowedSchema := watcher.ParamSchema{
		"download_id": {Type: watcher.ParamTypeString, Required: true, Pattern: `^[A-Fa-f0-9]{16,64}$`},
	}
	arr.mu.Lock()
	arr.manualItems = []map[string]any{{
		"id":         1,
		"path":       "/downloads/file.mkv",
		"downloadId": dlID,
		"rejections": []any{map[string]any{"reason": "sample file"}},
	}}
	arr.mu.Unlock()

	miReq := watcher.RemediationRequest{
		Action:        "arr_manual_import",
		Secrets:       secrets,
		AllowedParams: allowedSchema,
		FixedParams: map[string]any{
			"base_url":                arr.server.URL,
			"api_version":             "v3",
			"secret_ref":              "arr_key",
			"require_zero_rejections": true,
		},
		Params: map[string]any{"download_id": dlID},
	}
	preRej, err := plugin.PreCheck(ctx, miReq)
	if err != nil || preRej.Passed {
		t.Fatalf("expected PreCheck failure when rejections != [], got (%+v, %v)", preRej, err)
	}

	// Invalid download_id fails closed via ParamSchema.
	badReq := miReq
	badReq.Params = map[string]any{"download_id": "bad;rm -rf /"}
	if _, err := plugin.PreCheck(ctx, badReq); err == nil {
		t.Fatal("expected shell metacharacter download_id to fail closed")
	}

	// Clean manualimport item succeeds PreCheck -> Execute -> PostVerify.
	arr.mu.Lock()
	arr.manualItems = []map[string]any{{
		"id":         1,
		"path":       "/downloads/file.mkv",
		"downloadId": dlID,
		"seriesId":   42,
		"episodeIds": []int{100},
		"rejections": []any{},
	}}
	arr.mu.Unlock()

	preClean, err := plugin.PreCheck(ctx, miReq)
	if err != nil || !preClean.Passed {
		t.Fatalf("arr_manual_import clean PreCheck = (%+v, %v)", preClean, err)
	}
	execClean, err := plugin.Execute(ctx, miReq)
	if err != nil || !execClean.Passed {
		t.Fatalf("arr_manual_import Execute = (%+v, %v)", execClean, err)
	}
	arr.mu.Lock()
	if len(arr.commands) != 2 {
		arr.mu.Unlock()
		t.Fatalf("expected 2 recorded commands, got %d: %#v", len(arr.commands), arr.commands)
	}
	miCmd := arr.commands[1]
	arr.mu.Unlock()
	if miCmd["name"] != "ManualImport" {
		t.Fatalf("arr_manual_import command name = %v, want ManualImport", miCmd["name"])
	}
	miFiles, ok := miCmd["files"].([]any)
	if !ok || len(miFiles) != 1 {
		t.Fatalf("arr_manual_import files = %#v, want 1 file", miCmd["files"])
	}
	miFile, ok := miFiles[0].(map[string]any)
	if !ok || miFile["downloadId"] != dlID {
		t.Fatalf("arr_manual_import file[0] = %#v, want downloadId %q", miFiles[0], dlID)
	}
	postClean, err := plugin.PostVerify(ctx, miReq)
	if err != nil || !postClean.Passed {
		t.Fatalf("arr_manual_import PostVerify = (%+v, %v)", postClean, err)
	}
}

func TestArrManualImportPostVerifyFailsClosedOnTruncatedQueuePage(t *testing.T) {
	ctx := context.Background()
	dlID := "0123456789abcdef0123456789abcdef"
	var gotPageSize string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/queue" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotPageSize = r.URL.Query().Get("pageSize")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"totalRecords": 1200,
			"records": []map[string]any{{
				"id":                    1,
				"title":                 "Other.Release",
				"downloadId":            "ffffffffffffffffffffffffffffffff",
				"trackedDownloadStatus": "ok",
				"trackedDownloadState":  "downloading",
			}},
		})
	}))
	defer srv.Close()

	plugin := builtin.NewHTTPPlugin(srv.Client())
	res, err := plugin.PostVerify(ctx, watcher.RemediationRequest{
		Action: "arr_manual_import",
		AllowedParams: watcher.ParamSchema{
			"download_id": {Type: watcher.ParamTypeString, Required: true},
		},
		FixedParams: map[string]any{
			"base_url":    srv.URL,
			"api_version": "v3",
		},
		Params: map[string]any{"download_id": dlID},
	})
	if err != nil {
		t.Fatalf("PostVerify unexpected error: %v", err)
	}
	pageSize, err := strconv.Atoi(gotPageSize)
	if err != nil || pageSize <= 10 {
		t.Fatalf("PostVerify pageSize = %q, want integer > 10", gotPageSize)
	}
	if res.Passed || res.Status != watcher.StatusError {
		t.Fatalf("PostVerify on truncated queue page = (%+v), want Passed=false and StatusError", res)
	}
}

func TestPromQLPluginMetricsAndCapacityRunwayProbe(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		val := "0"
		if strings.Contains(q, "predict_linear") {
			val = "2" // 2 disks predicted to fill within 7d
		} else if strings.Contains(q, "tun0") {
			val = "0.2" // tunnel stalled (< 1.0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result": []any{
					map[string]any{
						"metric": map[string]string{"instance": "qbittorrent01"},
						"value":  []any{float64(1735000000), val},
					},
				},
			},
		})
	}))
	defer srv.Close()

	plugin := builtin.NewPromQLPlugin(srv.Client())

	// MetricQueryPlugin
	mq, err := plugin.QueryMetrics(ctx, watcher.MetricQueryRequest{
		Endpoint: srv.URL,
		Query:    `count(predict_linear(node_filesystem_avail_bytes{fstype!~"tmpfs|overlay"}[24h], 7*86400) < 0) or vector(0)`,
	})
	if err != nil || len(mq.Samples) != 1 || mq.Samples[0].Value != 2 {
		t.Fatalf("QueryMetrics = (%+v, %v)", mq, err)
	}

	// Capacity runway ProbePlugin: breached (2 > 0.0 -> failing) and healthy (0 > 0.0 -> ok).
	runwayRes, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Endpoint: srv.URL,
		Params: map[string]any{
			"query":     `count(predict_linear(node_filesystem_avail_bytes{fstype!~"tmpfs|overlay"}[24h], 7*86400) < 0) or vector(0)`,
			"operator":  "gt",
			"threshold": 0.0,
		},
	})
	if err != nil || runwayRes.Status != watcher.StatusFailing {
		t.Fatalf("expected capacity runway probe to fail, got (%+v, %v)", runwayRes, err)
	}

	runwayOK, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Endpoint: srv.URL,
		Params: map[string]any{
			"query":     `vector(0)`,
			"operator":  "gt",
			"threshold": 0.0,
		},
	})
	if err != nil || runwayOK.Status != watcher.StatusOK {
		t.Fatalf("expected non-breached gt 0 probe to pass, got (%+v, %v)", runwayOK, err)
	}

	// Tunnel stall ProbePlugin: breached (0.2 < 1.0 -> failing) and healthy (0.2 < 0.1 -> ok).
	tunRes, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Endpoint: srv.URL,
		Params: map[string]any{
			"query":     `sum(rate(node_network_receive_bytes_total{instance="qbittorrent01", device="tun0"}[10m])) or vector(0)`,
			"operator":  "lt",
			"threshold": 1.0,
		},
	})
	if err != nil || tunRes.Status != watcher.StatusFailing {
		t.Fatalf("expected tunnel stall probe to fail, got (%+v, %v)", tunRes, err)
	}

	tunOK, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Endpoint: srv.URL,
		Params: map[string]any{
			"query":     `sum(rate(node_network_receive_bytes_total{instance="qbittorrent01", device="tun0"}[10m])) or vector(0)`,
			"operator":  "lt",
			"threshold": 0.1,
		},
	})
	if err != nil || tunOK.Status != watcher.StatusOK {
		t.Fatalf("expected non-breached lt probe to pass, got (%+v, %v)", tunOK, err)
	}
}

func TestLokiPluginBoundedLinesAndBytes(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/query_range" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "streams",
				"result": []any{
					map[string]any{
						"stream": map[string]string{"app": "prowlarr"},
						"values": [][]string{
							{"1735000000000000000", "error connecting token=topsecret12345"},
							{"1735000001000000000", strings.Repeat("B", 200)},
							{"1735000002000000000", strings.Repeat("C", 200)},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	plugin := builtin.NewLokiPlugin(srv.Client())
	res, err := plugin.QueryLogs(ctx, watcher.LogQueryRequest{
		Endpoint: srv.URL,
		Query:    `{app="prowlarr"}`,
		Limit:    10,
		MaxBytes: 120,
	})
	if err != nil {
		t.Fatalf("QueryLogs: %v", err)
	}
	if !res.Truncated {
		t.Fatal("expected Truncated=true when MaxBytes cap is exceeded")
	}
	if strings.Contains(res.EvidenceJSON, "topsecret12345") {
		t.Fatalf("loki evidence leaked secret: %s", res.EvidenceJSON)
	}
}

func TestAlertmanagerSilencePlugin(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/silences") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		isEq := true
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":        "sil-expired",
				"comment":   "[tevel-maint:old] expired",
				"createdBy": "ops",
				"status":    map[string]string{"state": "expired"},
				"matchers":  []map[string]any{{"name": "service", "value": "prowlarr", "isRegex": false, "isEqual": isEq}},
			},
			{
				"id":        "sil-active",
				"comment":   "[tevel-maint:upgrade] upgrading media stack",
				"createdBy": "ops",
				"status":    map[string]string{"state": "active"},
				"matchers":  []map[string]any{{"name": "service", "value": "prowlarr|sonarr", "isRegex": true, "isEqual": isEq}},
			},
		})
	}))
	defer srv.Close()

	plugin := builtin.NewAlertmanagerPlugin(srv.Client())
	res, err := plugin.CheckSilence(ctx, watcher.SilenceQueryRequest{
		Endpoint:  srv.URL + "/api/alertmanager/grafana/api/v2/silences",
		TagPrefix: "[tevel-maint:",
		Labels:    map[string]string{"service": "prowlarr"},
	})
	if err != nil {
		t.Fatalf("CheckSilence: %v", err)
	}
	if !res.Silenced || len(res.Matches) != 1 || res.Matches[0].ID != "sil-active" {
		t.Fatalf("expected active silence match, got %+v", res)
	}

	// Non-matching label returns Silenced=false.
	noMatch, err := plugin.CheckSilence(ctx, watcher.SilenceQueryRequest{
		Endpoint:  srv.URL,
		TagPrefix: "[tevel-maint:",
		Labels:    map[string]string{"service": "postgres"},
	})
	if err != nil || noMatch.Silenced {
		t.Fatalf("expected no match for postgres, got (%+v, %v)", noMatch, err)
	}
}

func TestK8sPluginProbesLogsAndChangeProvider(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	recent := now.Add(-15 * time.Minute).Format(time.RFC3339)
	old := now.Add(-4 * time.Hour).Format(time.RFC3339)
	saToken := "k8s-sa-secret-token-777"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+saToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/namespaces/media/pods":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]string{"name": "prowlarr-0", "namespace": "media"},
						"status": map[string]any{
							"phase": "Running",
							"containerStatuses": []any{
								map[string]any{
									"name":         "prowlarr",
									"restartCount": 4,
									"state": map[string]any{
										"waiting": map[string]string{"reason": "CrashLoopBackOff", "message": "back-off restarting"},
									},
								},
							},
						},
					},
					map[string]any{
						"metadata": map[string]string{"name": "sonarr-0", "namespace": "media"},
						"status": map[string]any{
							"phase": "Running",
							"containerStatuses": []any{
								map[string]any{
									"name":         "sonarr",
									"restartCount": 2,
									"lastState": map[string]any{
										"terminated": map[string]any{"reason": "OOMKilled", "exitCode": 137},
									},
								},
							},
						},
					},
				},
			})
		case "/api/v1/namespaces/media/pods/prowlarr-0/log":
			_, _ = fmt.Fprintf(w, "%s starting prowlarr token=%s\n%s crash!\n", recent, saToken, recent)
		case "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/infra/kustomizations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]string{"name": "platform", "namespace": "infra"},
						"status": map[string]any{
							"lastAppliedRevision": "main@sha1:abc1234",
							"conditions": []any{
								map[string]string{"type": "Ready", "status": "False", "reason": "ReconciliationFailed", "lastTransitionTime": recent},
							},
						},
					},
					map[string]any{
						"metadata": map[string]string{"name": "old-ks", "namespace": "infra"},
						"status": map[string]any{
							"lastAppliedRevision": "main@sha1:0000000",
							"conditions": []any{
								map[string]string{"type": "Ready", "status": "True", "lastTransitionTime": old},
							},
						},
					},
				},
			})
		case "/apis/helm.toolkit.fluxcd.io/v2/namespaces/infra/helmreleases":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]string{"name": "lotan-server", "namespace": "infra"},
						"status": map[string]any{
							"lastAppliedRevision": "1.2.3",
							"conditions": []any{
								map[string]string{"type": "Ready", "status": "True", "lastTransitionTime": recent},
							},
						},
					},
				},
			})
		case "/apis/secrets.hashicorp.com/v1beta1/namespaces/infra/vaultstaticsecrets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]string{"name": "vso-prowlarr", "namespace": "infra"},
						"status": map[string]any{
							"lastGeneration": 5,
							"conditions": []any{
								map[string]string{"type": "SecretSynced", "status": "True", "lastTransitionTime": recent},
							},
						},
					},
				},
			})
		case "/apis/secrets.hashicorp.com/v1beta1/namespaces/infra/vaultdynamicsecrets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"metadata": map[string]string{"name": "vso-db-creds", "namespace": "infra"},
						"status": map[string]any{
							"lastRotation": recent,
							"conditions": []any{
								map[string]string{"type": "SecretSynced", "status": "False", "reason": "LeaseExpired", "lastTransitionTime": recent},
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Write a kubeconfig pointing to srv to exercise kubeconfig loading too.
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	kcYAML := fmt.Sprintf(`
current-context: test
contexts:
  - name: test
    context:
      cluster: c1
      user: u1
clusters:
  - name: c1
    cluster:
      server: %s
users:
  - name: u1
    user:
      token: %s
`, srv.URL, saToken)
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	plugin := builtin.NewK8sPlugin(builtin.K8sConfig{
		KubeconfigPath: kcPath,
		HTTPClient:     srv.Client(),
	})

	// 1. Pods probe detects CrashLoopBackOff + OOMKilled.
	podRes, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Params: map[string]any{"check_kind": "pods", "namespaces": []string{"media"}},
	})
	if err != nil || podRes.Status != watcher.StatusFailing {
		t.Fatalf("pods probe = (%+v, %v)", podRes, err)
	}
	if !strings.Contains(podRes.EvidenceJSON, "CrashLoopBackOff") || !strings.Contains(podRes.EvidenceJSON, "OOMKilled") {
		t.Fatalf("expected CrashLoopBackOff and OOMKilled in evidence: %s", podRes.EvidenceJSON)
	}

	// 2. Flux & VSO probe detects unhealthy Kustomization & VaultDynamicSecret.
	fvRes, err := plugin.Probe(ctx, watcher.ProbeRequest{
		Params: map[string]any{"check_kind": "flux_and_vso", "namespaces": []string{"infra"}},
	})
	if err != nil || fvRes.Status != watcher.StatusFailing {
		t.Fatalf("flux_and_vso probe = (%+v, %v)", fvRes, err)
	}
	if !strings.Contains(fvRes.EvidenceJSON, "flux.kustomization") || !strings.Contains(fvRes.EvidenceJSON, "vso.vaultdynamicsecret") {
		t.Fatalf("expected flux & vso issues in evidence: %s", fvRes.EvidenceJSON)
	}

	// 3. Pod logs query scrubs SA token.
	logRes, err := plugin.QueryLogs(ctx, watcher.LogQueryRequest{
		Params: map[string]any{"namespace": "media", "pod": "prowlarr-0"},
		Limit:  10,
	})
	if err != nil || len(logRes.Entries) != 2 {
		t.Fatalf("k8s QueryLogs = (%+v, %v)", logRes, err)
	}
	if strings.Contains(logRes.EvidenceJSON, saToken) {
		t.Fatalf("k8s pod logs leaked SA token: %s", logRes.EvidenceJSON)
	}

	// 4. ChangeProvider returns recent Flux + VSO transitions and excludes old ones.
	chRes, err := plugin.QueryChanges(ctx, watcher.ChangeQueryRequest{
		Since:      now.Add(-60 * time.Minute),
		Until:      now,
		Namespaces: []string{"infra"},
	})
	if err != nil {
		t.Fatalf("k8s QueryChanges: %v", err)
	}
	if len(chRes.Changes) != 4 {
		t.Fatalf("expected 4 recent changes (ks, hr, vss, vds; excluding old-ks), got %d: %+v", len(chRes.Changes), chRes.Changes)
	}
}

func TestNotifiersDeliveryHMACAndSSRFGuard(t *testing.T) {
	ctx := context.Background()
	hmacSecret := "webhook-hmac-signing-secret"
	ev := watcher.NotificationEvent{
		EventKind:  "incident_opened",
		Severity:   watcher.SeveritySev1,
		Repo:       "tehomio/tevel",
		IncidentID: "inc-123",
		Service:    "prowlarr",
		Title:      "Prowlarr unhealthy",
		Summary:    "health check failed",
		OccurredAt: time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC),
	}

	// Discord delivery (injected test client).
	discordSrv := newFakeWebhookServer(t, http.StatusNoContent)
	discord := builtin.NewDiscordNotifier(discordSrv.server.Client())
	dRes, err := discord.Notify(ctx, watcher.NotifyRequest{
		Event:  ev,
		Params: map[string]any{"webhook_url": discordSrv.server.URL},
	})
	if err != nil || !dRes.Delivered {
		t.Fatalf("discord Notify = (%+v, %v)", dRes, err)
	}
	if !strings.Contains(string(discordSrv.body), `"embeds"`) {
		t.Fatalf("expected discord embeds payload, got: %s", string(discordSrv.body))
	}

	// Slack delivery (injected test client).
	slackSrv := newFakeWebhookServer(t, http.StatusOK)
	slack := builtin.NewSlackNotifier(slackSrv.server.Client())
	sRes, err := slack.Notify(ctx, watcher.NotifyRequest{
		Event:  ev,
		Params: map[string]any{"webhook_url": slackSrv.server.URL},
	})
	if err != nil || !sRes.Delivered {
		t.Fatalf("slack Notify = (%+v, %v)", sRes, err)
	}
	if !strings.Contains(string(slackSrv.body), `"attachments"`) {
		t.Fatalf("expected slack attachments payload, got: %s", string(slackSrv.body))
	}

	// Generic Webhook delivery with HMAC-SHA256 verification.
	whSrv := newFakeWebhookServer(t, http.StatusOK)
	secrets := newTestSecrets(t, map[string]string{"hmac": hmacSecret})
	wh := builtin.NewWebhookNotifier(whSrv.server.Client())
	wRes, err := wh.Notify(ctx, watcher.NotifyRequest{
		Event:   ev,
		Secrets: secrets,
		Params: map[string]any{
			"webhook_url":     whSrv.server.URL,
			"hmac_secret_ref": "hmac",
		},
	})
	if err != nil || !wRes.Delivered {
		t.Fatalf("webhook Notify = (%+v, %v)", wRes, err)
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	mac.Write(whSrv.body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got := whSrv.headers.Get("X-Lotan-Signature-256"); got != wantSig {
		t.Fatalf("HMAC header = %q, want %q", got, wantSig)
	}

	// Default SSRF-guarded notifiers refuse loopback httptest server with zero I/O.
	ssrfSrv := newFakeWebhookServer(t, http.StatusOK)
	for _, n := range []watcher.NotifierPlugin{
		builtin.NewDiscordNotifier(nil),
		builtin.NewSlackNotifier(nil),
		builtin.NewWebhookNotifier(nil),
	} {
		_, err := n.Notify(ctx, watcher.NotifyRequest{
			Event:  ev,
			Params: map[string]any{"webhook_url": ssrfSrv.server.URL},
		})
		if !errors.Is(err, watcher.ErrSSRFBlocked) {
			t.Errorf("%s default client expected ErrSSRFBlocked, got %v", n.Name(), err)
		}
	}
	if ssrfSrv.hits != 0 {
		t.Fatalf("expected 0 hits on SSRF-blocked loopback server, got %d", ssrfSrv.hits)
	}
}
