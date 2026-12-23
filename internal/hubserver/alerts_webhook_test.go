package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	webhookGrafanaSecret = "wh-secret-grafana-0123456789abcdef0123456789abcdef"
	webhookOtherSecret   = "wh-secret-other-fedcba9876543210fedcba9876543210"
)

const sampleGrafanaFiring = `{
  "receiver": "lotan",
  "status": "firing",
  "alerts": [
    {
      "status": "firing",
      "labels": {
        "alertname": "HighCPU",
        "severity": "critical",
        "channel": "prod-alerts",
        "instance": "web-1"
      },
      "annotations": {
        "summary": "CPU usage above 90%",
        "description": "web-1 CPU has been above 90% for 5m",
        "runbook": "https://runbooks.example/cpu"
      },
      "startsAt": "2026-12-20T22:00:00Z",
      "endsAt": "0001-01-01T00:00:00Z",
      "generatorURL": "https://grafana.example/alerting/rule-1",
      "fingerprint": "fp-cpu-web1",
      "valueString": "[ var='A' labels={instance=web-1} value=94.2 ]"
    }
  ]
}`

const sampleGrafanaResolved = `{
  "status": "resolved",
  "alerts": [
    {
      "status": "resolved",
      "labels": {
        "alertname": "HighCPU",
        "severity": "critical",
        "channel": "prod-alerts"
      },
      "annotations": {
        "summary": "CPU usage above 90%"
      },
      "startsAt": "2026-12-20T22:00:00Z",
      "endsAt": "2026-12-20T22:15:00Z",
      "generatorURL": "https://grafana.example/alerting/rule-1",
      "fingerprint": "fp-cpu-web1"
    }
  ]
}`

func mintRoleToken(t *testing.T, base, name, role string, repos []string) string {
	t.Helper()
	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken, jsonOf(t, map[string]any{
		"name":  name,
		"role":  role,
		"repos": repos,
	}))
	if code != http.StatusCreated {
		t.Fatalf("mint %s token = %d %v", role, code, body)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("mint %s token returned empty token", role)
	}
	return tok
}

func postWebhookRaw(t *testing.T, url, bearerTok, payload string) (int, map[string]any, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearerTok != "" {
		req.Header.Set("Authorization", "Bearer "+bearerTok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	return resp.StatusCode, decoded, string(raw)
}

func TestAlertWebhookAuthIsolationAndRoles(t *testing.T) {
	st := openTestStore(t)
	wh := newFakeAlertWebhookHandler(
		map[string]string{
			"grafana": webhookGrafanaSecret,
			"other":   webhookOtherSecret,
		},
		map[string][]string{
			"grafana": {"org/repo"},
			"other":   {"org/other"},
		},
	)
	_, base := startServer(t, Options{
		AuthToken:     testToken,
		Store:         st,
		AlertWebhooks: wh,
	})

	workerTok := mintRoleToken(t, base, "w1", hubstore.RoleWorker, []string{"org/repo"})
	supAllowedTok := mintRoleToken(t, base, "s-allowed", hubstore.RoleSupervisor, []string{"org/repo"})
	supDeniedTok := mintRoleToken(t, base, "s-denied", hubstore.RoleSupervisor, []string{"org/other"})

	// Own webhook secret succeeds with 200 and summary JSON.
	code, body, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, sampleGrafanaFiring)
	if code != http.StatusOK {
		t.Fatalf("own webhook secret = %d %v, want 200", code, body)
	}
	if body["source"] != "grafana" || body["received"] != float64(1) || body["processed"] != float64(1) || body["wakes"] != float64(1) {
		t.Fatalf("webhook response = %v, want source=grafana received=1 processed=1 wakes=1", body)
	}

	// Same webhook secret on a different {source} fails 401.
	code, _, raw := postWebhookRaw(t, base+"/api/v1/alerts/webhook/other", webhookGrafanaSecret, sampleGrafanaFiring)
	if code != http.StatusUnauthorized {
		t.Fatalf("cross-source webhook secret = %d, want 401", code)
	}
	if strings.Contains(raw, webhookGrafanaSecret) {
		t.Fatalf("error response leaked webhook secret")
	}

	// Same webhook secret on another HTTP route fails 401.
	if resp := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/repos", "", map[string]string{
		"Authorization": "Bearer " + webhookGrafanaSecret,
	}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("webhook secret on /api/v1/repos = %d, want 401", resp.StatusCode)
	}

	// Missing credentials fail 401.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", "", sampleGrafanaFiring); code != http.StatusUnauthorized {
		t.Fatalf("no credentials = %d, want 401", code)
	}

	// Worker token fails 403.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", workerTok, sampleGrafanaFiring); code != http.StatusForbidden {
		t.Fatalf("worker token = %d, want 403", code)
	}

	// Admin token succeeds 200.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", testToken, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("admin token = %d, want 200", code)
	}

	// Authorized supervisor succeeds 200; out-of-scope supervisor fails 403.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", supAllowedTok, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("allowed supervisor token = %d, want 200", code)
	}
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", supDeniedTok, sampleGrafanaFiring); code != http.StatusForbidden {
		t.Fatalf("denied supervisor token = %d, want 403", code)
	}

	// Verify audit rows for ok and denied across roles, and zero secret leakage.
	rows := auditRows(t, base, testToken, "action=alert.webhook")
	if !hasAudit(rows, actionAlertWebhook, AuditOK, RoleWebhook, "grafana") {
		t.Fatalf("missing ok audit row for webhook role: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditOK, RoleAdmin, "grafana") {
		t.Fatalf("missing ok audit row for admin role: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditOK, RoleSupervisor, "grafana") {
		t.Fatalf("missing ok audit row for supervisor role: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditDenied, RoleWorker, "grafana") {
		t.Fatalf("missing denied audit row for worker role: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditDenied, RoleSupervisor, "grafana") {
		t.Fatalf("missing denied audit row for supervisor role: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditDenied, "", "other") {
		t.Fatalf("missing denied audit row for cross-source 401: %v", rows)
	}
	for _, r := range rows {
		if name, _ := r["actorName"].(string); name == "" {
			t.Fatalf("audit row has empty actorName: %v", r)
		}
		if r["actorRole"] == RoleWebhook && r["actorName"] != "webhook:grafana" {
			t.Fatalf("webhook actorName = %v, want webhook:grafana", r["actorName"])
		}
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), webhookGrafanaSecret) || strings.Contains(string(b), webhookOtherSecret) {
			t.Fatalf("audit row leaked webhook secret: %s", b)
		}
	}
}

func TestWebhookUnauthenticatedAndFailedAuthAuditActorName(t *testing.T) {
	st := openTestStore(t)
	wh := newFakeAlertWebhookHandler(
		map[string]string{"grafana": webhookGrafanaSecret},
		map[string][]string{"grafana": {"org/repo"}},
	)
	_, base := startServer(t, Options{
		AuthToken:     testToken,
		Store:         st,
		AlertWebhooks: wh,
	})

	// Unauthenticated webhook call (no credentials): 401 and denied audit row
	// carrying ActorUnauthenticated with an empty role.
	code, body, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", "", sampleGrafanaFiring)
	if code != http.StatusUnauthorized || body["error"] != "unauthenticated" {
		t.Fatalf("unauthenticated webhook = %d %v, want 401 unauthenticated", code, body)
	}

	// Failed webhook authentication (backend error): 503 and failed audit row
	// carrying ActorUnauthenticated with an empty role.
	wh.mu.Lock()
	wh.authErr = errors.New("webhook secret store unavailable")
	wh.mu.Unlock()
	code, body, _ = postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", "some-unknown-bearer-token-0123456789", sampleGrafanaFiring)
	if code != http.StatusServiceUnavailable || body["error"] != "unavailable" {
		t.Fatalf("failed webhook auth = %d %v, want 503 unavailable", code, body)
	}

	rows := auditRows(t, base, testToken, "action=alert.webhook")
	var sawDenied, sawFailed bool
	for _, r := range rows {
		name, _ := r["actorName"].(string)
		role, _ := r["actorRole"].(string)
		if name != ActorUnauthenticated || role != "" {
			t.Fatalf("webhook auth audit row = %v, want actorName=%q actorRole=\"\"", r, ActorUnauthenticated)
		}
		if r["target"] != "grafana" {
			t.Fatalf("webhook audit target = %v, want grafana", r["target"])
		}
		switch r["outcome"] {
		case AuditDenied:
			sawDenied = true
		case AuditFailed:
			sawFailed = true
		}
	}
	if !sawDenied || !sawFailed {
		t.Fatalf("want both denied and failed audit rows, saw denied=%v failed=%v rows=%v", sawDenied, sawFailed, rows)
	}
}

func TestAlertWebhookGrafanaMappingRepeatAndResolved(t *testing.T) {
	now := time.Date(2026, 12, 20, 22, 30, 0, 0, time.UTC)
	wh := newFakeAlertWebhookHandler(map[string]string{"grafana": webhookGrafanaSecret}, nil)
	_, base := startServer(t, Options{
		AuthToken:     testToken,
		AlertWebhooks: wh,
		Now:           func() time.Time { return now },
	})

	// First firing delivery.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("first firing = %d, want 200", code)
	}
	// Repeat firing delivery (identical payload, 5 minutes later).
	now = now.Add(5 * time.Minute)
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("repeat firing = %d, want 200", code)
	}
	// Resolved delivery.
	now = now.Add(5 * time.Minute)
	code, body, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, sampleGrafanaResolved)
	if code != http.StatusOK {
		t.Fatalf("resolved = %d, want 200", code)
	}
	if body["received"] != float64(1) || body["processed"] != float64(1) || body["wakes"] != float64(0) {
		t.Fatalf("resolved response = %v, want received=1 processed=1 wakes=0", body)
	}

	deliveries := wh.recorded()
	if len(deliveries) != 3 {
		t.Fatalf("deliveries = %d, want 3", len(deliveries))
	}
	first := deliveries[0].Msgs[0]
	repeat := deliveries[1].Msgs[0]
	resolved := deliveries[2].Msgs[0]

	if !strings.HasPrefix(first.ID, "wh:") || !strings.HasSuffix(first.ID, ":0") {
		t.Fatalf("first.ID = %q, want wh:<deliveryID>:0", first.ID)
	}
	if first.ID == repeat.ID {
		t.Fatalf("repeat delivery reused ID %q; repeat firings must get distinct IDs", first.ID)
	}
	if first.Timestamp != "2026-12-20T22:30:00Z" || repeat.Timestamp != "2026-12-20T22:35:00Z" {
		t.Fatalf("timestamps = %q, %q; want server clock now", first.Timestamp, repeat.Timestamp)
	}
	if first.State != "firing" || first.Fingerprint != "fp-cpu-web1" || first.Severity != "critical" || first.ChannelName != "prod-alerts" {
		t.Fatalf("first mapped fields = %+v", first)
	}
	if first.Title != "HighCPU: CPU usage above 90%" {
		t.Fatalf("first.Title = %q, want %q", first.Title, "HighCPU: CPU usage above 90%")
	}
	if first.URL != "https://grafana.example/alerting/rule-1" {
		t.Fatalf("first.URL = %q", first.URL)
	}
	for _, wantSubstr := range []string{
		"web-1 CPU has been above 90% for 5m",
		"values: [ var='A' labels={instance=web-1} value=94.2 ]",
		"startsAt: 2026-12-20T22:00:00Z",
		"instance=web-1",
		"runbook=https://runbooks.example/cpu",
	} {
		if !strings.Contains(first.Body, wantSubstr) {
			t.Fatalf("first.Body missing %q:\n%s", wantSubstr, first.Body)
		}
	}
	if strings.Contains(first.Body, "endsAt:") {
		t.Fatalf("zero endsAt should be omitted from body:\n%s", first.Body)
	}

	if resolved.State != "resolved" || resolved.Fingerprint != "fp-cpu-web1" {
		t.Fatalf("resolved mapped fields = %+v", resolved)
	}
	if !strings.Contains(resolved.Body, "endsAt: 2026-12-20T22:15:00Z") {
		t.Fatalf("resolved.Body missing endsAt:\n%s", resolved.Body)
	}
}

func TestAlertWebhookValidationCapsAndAuditFailures(t *testing.T) {
	st := openTestStore(t)
	wh := newFakeAlertWebhookHandler(map[string]string{"grafana": webhookGrafanaSecret}, nil)
	_, base := startServer(t, Options{
		AuthToken:     testToken,
		Store:         st,
		AlertWebhooks: wh,
	})

	// Malformed JSON -> 400.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, `{not-json`); code != http.StatusBadRequest {
		t.Fatalf("malformed JSON = %d, want 400", code)
	}

	// Missing alerts array -> 400.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, `{"status":"firing"}`); code != http.StatusBadRequest {
		t.Fatalf("missing alerts = %d, want 400", code)
	}

	// Invalid alert status -> 400.
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, `{"alerts":[{"status":"unknown"}]}`); code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d, want 400", code)
	}

	// Over 1 MiB body -> 413.
	oversized := `{"alerts":[{"status":"firing","annotations":{"description":"` + strings.Repeat("a", maxBodyBytes+1024) + `"}}]}`
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, oversized); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", code)
	}

	// 201 alerts -> 400; 200 alerts -> 200.
	buildBatch := func(n int) string {
		items := make([]string, n)
		for i := range n {
			items[i] = fmt.Sprintf(`{"status":"firing","fingerprint":"fp-%d","labels":{"alertname":"A%d"}}`, i, i)
		}
		return `{"alerts":[` + strings.Join(items, ",") + `]}`
	}
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, buildBatch(maxWebhookAlerts+1)); code != http.StatusBadRequest {
		t.Fatalf("201 alerts = %d, want 400", code)
	}
	if code, body, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, buildBatch(maxWebhookAlerts)); code != http.StatusOK || body["received"] != float64(maxWebhookAlerts) {
		t.Fatalf("200 alerts = %d %v, want 200 received=200", code, body)
	}

	// Ingest failure -> 500 + failed audit row.
	wh.mu.Lock()
	wh.ingestErr = errors.New("boom")
	wh.mu.Unlock()
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", webhookGrafanaSecret, sampleGrafanaFiring); code != http.StatusInternalServerError {
		t.Fatalf("ingest error = %d, want 500", code)
	}

	rows := auditRows(t, base, testToken, "action=alert.webhook")
	if !hasAudit(rows, actionAlertWebhook, AuditFailed, RoleWebhook, "grafana") {
		t.Fatalf("missing failed audit row for webhook failures: %v", rows)
	}
	if !hasAudit(rows, actionAlertWebhook, AuditOK, RoleWebhook, "grafana") {
		t.Fatalf("missing ok audit row for 200-alert batch: %v", rows)
	}
}

func TestAlertWebhookRouteAbsentWhenUnconfigured(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken})
	if code, _, _ := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", testToken, sampleGrafanaFiring); code != http.StatusNotFound {
		t.Fatalf("unconfigured webhook route with admin token = %d, want 404", code)
	}
}

func TestAlertWebhookAuthBackendErrorsReturn503AndAuditFailed(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, base string, wh *fakeAlertWebhookHandler) string
		wantRole string
	}{
		{
			name: "authenticate error",
			setup: func(_ *testing.T, _ string, wh *fakeAlertWebhookHandler) string {
				wh.authErr = errors.New("secret store unavailable")
				return webhookGrafanaSecret
			},
			wantRole: "",
		},
		{
			name: "allows supervisor error",
			setup: func(t *testing.T, base string, wh *fakeAlertWebhookHandler) string {
				wh.allowsErr = errors.New("policy store unavailable")
				return mintRoleToken(t, base, "s-err", hubstore.RoleSupervisor, []string{"org/repo"})
			},
			wantRole: RoleSupervisor,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			wh := newFakeAlertWebhookHandler(
				map[string]string{"grafana": webhookGrafanaSecret},
				map[string][]string{"grafana": {"org/repo"}},
			)
			_, base := startServer(t, Options{
				AuthToken:     testToken,
				Store:         st,
				AlertWebhooks: wh,
			})
			tok := tc.setup(t, base, wh)

			code, _, raw := postWebhookRaw(t, base+"/api/v1/alerts/webhook/grafana", tok, sampleGrafanaFiring)
			if code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d (%s), want 503", code, raw)
			}
			rows := auditRows(t, base, testToken, "action=alert.webhook")
			if !hasAudit(rows, actionAlertWebhook, AuditFailed, tc.wantRole, "grafana") {
				t.Fatalf("missing failed audit row (role=%q): %v", tc.wantRole, rows)
			}
		})
	}
}
