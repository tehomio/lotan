package hubserver

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/defects"
)

// hubListsSupervisor reports whether the hub lists the supervisor id.
func hubListsSupervisor(t *testing.T, base, id string) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/api/v1/supervisors", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode == http.StatusOK && strings.Contains(string(body), id)
}

// heartbeat posts a supervisor heartbeat, a change any caller can observe.
func heartbeat(t *testing.T, base, id string, hdr map[string]string) *http.Response {
	t.Helper()
	return doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"`+id+`"}`, hdr)
}

func sessionCookieHeader(t *testing.T, base string) string {
	t.Helper()
	r := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 {
		t.Fatalf("session login = %d cookies %v, want 204 and one cookie", r.StatusCode, r.Cookies())
	}
	return r.Cookies()[0].Name + "=" + r.Cookies()[0].Value
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestHubCookieChangesNeedAnAllowedOrigin(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken, AllowedOrigins: []string{"https://app.example", "HTTP://Other.Example:8080"}})
	cookie := sessionCookieHeader(t, base)

	// Refused, and nothing changes: no Origin, a foreign page, the right host
	// with the wrong scheme, and a port that is not listed.
	for name, origin := range map[string]string{
		"missing":      "",
		"foreign":      "http://evil.example",
		"wrong scheme": "http://app.example",
		"wrong port":   "http://other.example:9090",
		"null":         "null",
	} {
		hdr := map[string]string{"Cookie": cookie}
		if origin != "" {
			hdr["Origin"] = origin
		}
		id := "refused-" + strings.ReplaceAll(name, " ", "-")
		r := heartbeat(t, base, id, hdr)
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s Origin with a valid cookie = %d, want 403", name, r.StatusCode)
		}
		if r.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s Origin got CORS headers %v", name, r.Header)
		}
		if hubListsSupervisor(t, base, id) {
			t.Fatalf("%s Origin changed state: the supervisor was recorded", name)
		}
	}
	if r := doReq(t, http.DefaultClient, http.MethodDelete, base+"/api/v1/auth/session", "", map[string]string{"Cookie": cookie, "Origin": "http://evil.example"}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign-origin logout = %d, want 403", r.StatusCode)
	}

	// Reads are not state changes.
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/clients", "", map[string]string{"Cookie": cookie, "Origin": "http://evil.example"}); r.StatusCode != http.StatusOK {
		t.Fatalf("cookie read from a foreign origin = %d, want 200", r.StatusCode)
	}

	// The hub's own host needs no list entry, and the bearer needs no Origin
	// (or any) at all.
	for name, hdr := range map[string]map[string]string{
		"same-origin":     {"Cookie": cookie, "Origin": base},
		"bearer":          {"Authorization": "Bearer " + testToken},
		"bearer, foreign": {"Authorization": "Bearer " + testToken, "Origin": "http://evil.example"},
	} {
		id := "ok-" + strings.ReplaceAll(name, " ", "-")
		if r := heartbeat(t, base, id, hdr); r.StatusCode != http.StatusOK || !hubListsSupervisor(t, base, id) {
			t.Fatalf("%s change = %d (recorded %v), want 200 and recorded", name, r.StatusCode, hubListsSupervisor(t, base, id))
		}
	}

	// An allowed origin succeeds, scheme and port taken as listed.
	r := heartbeat(t, base, "from-allowed", map[string]string{"Cookie": cookie, "Origin": "https://app.example"})
	if r.StatusCode != http.StatusOK || !hubListsSupervisor(t, base, "from-allowed") {
		t.Fatalf("allowed-origin cookie change = %d, want 200 and recorded", r.StatusCode)
	}
	if got := r.Header.Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the allowed origin", got)
	}
	if r.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("an allowed origin did not get credentialed CORS")
	}
	if r := heartbeat(t, base, "from-mixed-case", map[string]string{"Cookie": cookie, "Origin": "http://other.example:8080"}); r.StatusCode != http.StatusOK {
		t.Fatalf("allowed origin listed in mixed case = %d, want 200", r.StatusCode)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestHubAnswersPreflightBeforeAuthentication(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken, AllowedOrigins: []string{"https://app.example"}})
	preflight := func(origin string) *http.Response {
		return doReq(t, http.DefaultClient, http.MethodOptions, base+"/api/v1/repos/r/drains", "", map[string]string{
			"Origin":                         origin,
			"Access-Control-Request-Method":  "POST",
			"Access-Control-Request-Headers": "content-type, authorization",
		})
	}

	r := preflight("https://app.example")
	if r.StatusCode != http.StatusNoContent {
		t.Fatalf("allowed preflight without credentials = %d, want 204", r.StatusCode)
	}
	if r.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || r.Header.Get("Access-Control-Allow-Credentials") != "true" ||
		r.Header.Get("Access-Control-Allow-Methods") == "" || r.Header.Get("Access-Control-Allow-Headers") != "content-type, authorization" {
		t.Fatalf("preflight headers = %v", r.Header)
	}
	for _, origin := range []string{"http://app.example", "https://evil.example"} {
		r := preflight(origin)
		if r.StatusCode != http.StatusForbidden || r.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("preflight from %s = %d %v, want 403 without CORS headers", origin, r.StatusCode, r.Header)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestHubGivesAllowedOriginsCredentialedCORSOnTheEventStream(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken, AllowedOrigins: []string{"https://app.example"}})
	cookie := sessionCookieHeader(t, base)

	r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/events", "", map[string]string{"Cookie": cookie, "Origin": "https://app.example"})
	if r.StatusCode != http.StatusOK || r.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("event stream = %d %v", r.StatusCode, r.Header)
	}
	if r.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || r.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("event stream headers = %v, want credentialed CORS", r.Header)
	}
	r = doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/events", "", map[string]string{"Cookie": cookie, "Origin": "http://app.example"})
	if r.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("http origin got CORS for an https entry: %v", r.Header)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestHubWithoutAuthIgnoresOriginOnChanges(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true})
	if r := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"s1"}`, map[string]string{"Origin": "http://evil.example"}); r.StatusCode != http.StatusOK {
		t.Fatalf("change on a hub without auth from a foreign origin = %d, want 200", r.StatusCode)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestHubCookieWebhookPostsNeedAnAllowedOrigin(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	wh := newFakeAlertWebhookHandler(map[string]string{"grafana": webhookGrafanaSecret}, nil)
	dw := newFakeDefectWebhooks(st)
	dw.add("sentry-prod", "wh-secret-sentry-fedcba9876543210fedcba9876543210", defects.SourceSentry, actionRepo)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, AlertWebhooks: wh, DefectWebhooks: dw})
	cookie := sessionCookieHeader(t, base)

	routes := []struct{ name, path, body, action string }{
		{"alert", "/api/v1/alerts/webhook/grafana", sampleGrafanaFiring, "alert.webhook"},
		{"defect", "/api/v1/defects/ingest/sentry-prod", sentryDelivery, "defect.ingest"},
	}
	for _, rt := range routes {
		// A simple cross-site text/plain POST carries the cookie with a
		// foreign or no Origin: refused before the handler, nothing recorded.
		for _, origin := range []string{"http://evil.example", ""} {
			hdr := map[string]string{"Cookie": cookie, "Content-Type": "text/plain"}
			if origin != "" {
				hdr["Origin"] = origin
			}
			r := doReq(t, http.DefaultClient, http.MethodPost, base+rt.path, rt.body, hdr)
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("%s webhook, cookie with Origin %q = %d, want 403", rt.name, origin, r.StatusCode)
			}
		}
		if rows := auditRows(t, base, testToken, "action="+rt.action); len(rows) != 0 {
			t.Fatalf("%s webhook refused origins left audit rows %v", rt.name, rows)
		}
	}
	if got := len(wh.recorded()); got != 0 {
		t.Fatalf("alert handler saw %d deliveries from refused origins, want 0", got)
	}

	// The same cookie from the hub's own origin still gets through.
	r := doReq(t, http.DefaultClient, http.MethodPost, base+routes[0].path, routes[0].body, map[string]string{
		"Cookie": cookie, "Origin": base, "Content-Type": "application/json",
	})
	if r.StatusCode != http.StatusOK || len(wh.recorded()) != 1 {
		t.Fatalf("same-origin cookie alert webhook = %d (%d deliveries), want 200 and 1", r.StatusCode, len(wh.recorded()))
	}
}
