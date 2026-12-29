//go:build integration

package itest_test

// IT-HUB-22: a person signs in to lotan-server through an OpenID Connect
// provider (a fake one on loopback), acts under their own name, is asked to
// sign in again for a dangerous action once the re-authentication window has
// passed, signs in again, and is refused after an administrator revokes them
// through `lotan-server session revoke`; a viewer on the second public host
// is held to reads and revoked through the API, which also ends the event
// stream the viewer had open.

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
)

const (
	oidcHostA = "hub-a.test"
	oidcHostB = "hub-b.test"
)

var oidcNoRedirect = &http.Client{
	Timeout:       hubWait,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// oidcCall sends one request to s as if it came to host, with hdr, and
// returns the response and its body.
func oidcCall(t testing.TB, s *Server, method, host, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := oidcNoRedirect.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

// oidcSignIn plays the browser through a sign-in on host as user, from login
// query q, carrying a prior session cookie (or ""); it returns the callback
// redirect target and the new session cookie ("name=value").
func oidcSignIn(t testing.TB, s *Server, idp *oidcrptest.Provider, host string, user oidcrptest.User, q, prior string) (location, cookie string) {
	t.Helper()
	idp.SetUser(user)
	login, body := oidcCall(t, s, http.MethodGet, host, "/api/v1/auth/oidc/login"+q, "", nil)
	if login.StatusCode != http.StatusFound || len(login.Cookies()) != 1 {
		t.Fatalf("login on %s = %d %s, want 302 with the browser binding", host, login.StatusCode, body)
	}
	cb, err := idp.Authorize(login.Header.Get("Location"))
	if err != nil {
		t.Fatalf("provider authorize: %v", err)
	}
	if cb.Host != host {
		t.Fatalf("provider returned to %s, want the callback on the sign-in host %s", cb, host)
	}
	c := login.Cookies()[0]
	jar := c.Name + "=" + c.Value
	if prior != "" {
		jar += "; " + prior
	}
	resp, body := oidcCall(t, s, http.MethodGet, host, cb.RequestURI(), "", map[string]string{"Cookie": jar})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("callback on %s = %d %s, want 302", host, resp.StatusCode, body)
	}
	for _, sc := range resp.Cookies() {
		if sc.Name == "lotan_session" && sc.Value != "" {
			return resp.Header.Get("Location"), sc.Name + "=" + sc.Value
		}
	}
	t.Fatalf("callback set no session cookie: %v", resp.Cookies())
	return "", ""
}

// browser is the headers of a page the hub served on host, with cookie.
func browser(host, cookie string) map[string]string {
	return map[string]string{"Cookie": cookie, "Origin": "http://" + host, "Content-Type": "application/json"}
}

func TestITHubOIDCSignInActReauthenticateRevoke(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-tkyh
	itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-22",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in",
			"openspec/specs/lotan/web/hub-api-and-auth/spec.md#WebSocket `Origin` guard before terminal attach",
			"openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Every audited action names its actor",
		},
	})
	e := NewEnv(t)
	idp, err := oidcrptest.New("hub", "itest-oidc-secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	secret := filepath.Join(e.Root, "oidc-secret")
	writeFile(t, secret, "itest-oidc-secret\n", 0o600)
	cfg := filepath.Join(e.Root, "oidc.toml")
	writeFile(t, cfg, `issuer = "`+idp.Issuer()+`"
client_id = "hub"
client_secret_file = "`+secret+`"
public_urls = ["http://`+oidcHostA+`", "http://`+oidcHostB+`"]
[roles]
viewer = ["readers"]
admin = ["admins"]
[session]
reauth_window = "4s"
`, 0o600)
	s := e.StartServer("--oidc-config", cfg)
	admin := map[string]string{"Authorization": "Bearer " + s.Token}

	// A signed-out client learns that SSO is offered and which hub answers.
	resp, body := oidcCall(t, s, http.MethodGet, oidcHostA, "/api/v1/auth/methods", "", nil)
	var methods struct {
		ServerVersion string   `json:"serverVersion"`
		Methods       []string `json:"methods"`
	}
	if err := json.Unmarshal([]byte(body), &methods); err != nil || resp.StatusCode != http.StatusOK ||
		methods.ServerVersion == "" || strings.Join(methods.Methods, ",") != "token,oidc" {
		t.Fatalf("GET /api/v1/auth/methods = %d %s, want the version and token,oidc", resp.StatusCode, body)
	}

	// Sign in on the second host and come back to the starting page.
	boss := oidcrptest.User{Subject: "sub-boss", Username: "boss", Groups: []string{"admins"}}
	where, cookie := oidcSignIn(t, s, idp, oidcHostB, boss, "?return="+url.QueryEscape("/approvals"), "")
	if where != "/approvals" {
		t.Fatalf("sign-in returned to %q, want /approvals", where)
	}
	mint := func(cookie, name string) (int, string) {
		r, b := oidcCall(t, s, http.MethodPost, oidcHostB, "/api/v1/tokens", `{"name":"`+name+`","repos":["*"],"role":"worker"}`, browser(oidcHostB, cookie))
		return r.StatusCode, b
	}
	if code, b := mint(cookie, "minted-fresh"); code != http.StatusCreated {
		t.Fatalf("token mint right after sign-in = %d %s, want 201", code, b)
	}

	// Once the window passes, a dangerous action needs a fresh sign-in. The
	// probe is a terminal attach without a terminal: past the sign-in check
	// it is a harmless 400.
	probe := func(cookie string) (int, string) {
		r, b := oidcCall(t, s, http.MethodGet, oidcHostB, "/api/v1/clients/none/terminals/attach", "", browser(oidcHostB, cookie))
		return r.StatusCode, b
	}
	if code, b := probe(cookie); code != http.StatusBadRequest {
		t.Fatalf("attach probe with a fresh sign-in = %d %s, want 400", code, b)
	}
	WaitFor(t, raceScale(10*time.Second), "the sign-in to need refreshing", func() bool {
		code, b := probe(cookie)
		return code == http.StatusForbidden && strings.Contains(b, "step-up-required")
	})
	if code, b := mint(cookie, "minted-stale"); code != http.StatusForbidden || !strings.Contains(b, "step-up-required") {
		t.Fatalf("token mint with a stale sign-in = %d %s, want 403 step-up-required", code, b)
	}
	_, fresh := oidcSignIn(t, s, idp, oidcHostB, boss, "?reauth=1", cookie)
	if code, b := mint(fresh, "minted-after-reauth"); code != http.StatusCreated {
		t.Fatalf("token mint after signing in again = %d %s, want 201", code, b)
	}
	if r, _ := oidcCall(t, s, http.MethodGet, oidcHostB, "/api/v1/clients", "", browser(oidcHostB, cookie)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the replaced session = %d, want 401", r.StatusCode)
	}

	// The person's actions are recorded under their name and subject.
	var audit struct {
		Entries []struct {
			ActorName    string `json:"actorName"`
			ActorSubject string `json:"actorSubject"`
			Target       string `json:"target"`
			Outcome      string `json:"outcome"`
		} `json:"entries"`
	}
	if r, b := oidcCall(t, s, http.MethodGet, oidcHostA, "/api/v1/audit?action=token.mint", "", admin); r.StatusCode != http.StatusOK || json.Unmarshal([]byte(b), &audit) != nil {
		t.Fatalf("GET /api/v1/audit = %d %s", r.StatusCode, b)
	}
	minted := map[string]bool{}
	for _, row := range audit.Entries {
		if row.ActorName != "oidc:boss" || row.ActorSubject != "sub-boss" {
			t.Fatalf("token.mint audit row %+v, want oidc:boss with the provider subject", row)
		}
		minted[row.Target+"/"+row.Outcome] = true
	}
	if !minted["minted-fresh/ok"] || !minted["minted-after-reauth/ok"] || minted["minted-stale/ok"] {
		t.Fatalf("token.mint audit = %+v, want the two mints made with a recent sign-in", audit.Entries)
	}

	// A viewer on the other host reads but cannot change anything, and an
	// administrator revokes them through the API.
	vic := oidcrptest.User{Subject: "sub-vic", Username: "vic", Groups: []string{"readers"}}
	_, view := oidcSignIn(t, s, idp, oidcHostA, vic, "", "")
	if r, b := oidcCall(t, s, http.MethodGet, oidcHostA, "/api/v1/clients", "", browser(oidcHostA, view)); r.StatusCode != http.StatusOK {
		t.Fatalf("viewer read = %d %s, want 200", r.StatusCode, b)
	}
	if r, b := oidcCall(t, s, http.MethodPost, oidcHostA, "/api/v1/tokens", `{"name":"by-viewer","repos":["*"]}`, browser(oidcHostA, view)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer token mint = %d %s, want 403", r.StatusCode, b)
	}
	events := oidcEventStream(t, s, oidcHostA, view)
	if r, b := oidcCall(t, s, http.MethodPost, oidcHostA, "/api/v1/sessions/revoke", `{"subject":"sub-vic"}`, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("API revoke = %d %s", r.StatusCode, b)
	}
	if r, _ := oidcCall(t, s, http.MethodGet, oidcHostA, "/api/v1/clients", "", browser(oidcHostA, view)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked viewer = %d, want 401", r.StatusCode)
	}
	// The stream the viewer opened before the revocation ends with it.
	if _, err := io.Copy(io.Discard, events); err != nil {
		t.Fatalf("the revoked viewer's event stream did not end: %v", err)
	}

	// The command-line revocation ends the person's session at once.
	rev := e.Run(t.Context(), e.Root, bins.Server, "session", "revoke", "--subject", "sub-boss", "--db-dsn", s.DBPath)
	if rev.Code != 0 {
		t.Fatalf("lotan-server session revoke = %d\n%s%s", rev.Code, rev.Stdout, rev.Stderr)
	}
	if r, b := oidcCall(t, s, http.MethodGet, oidcHostB, "/api/v1/clients", "", browser(oidcHostB, fresh)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked person = %d %s, want 401", r.StatusCode, b)
	}
}

// oidcEventStream opens GET /api/v1/events on host with cookie, reads its
// first line, and returns the rest of the stream; reading it fails if the
// hub has not ended the stream within raceScale(10s).
func oidcEventStream(t *testing.T, s *Server, host, cookie string) io.Reader {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), raceScale(10*time.Second))
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/v1/events", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("Cookie", cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); resp.StatusCode != http.StatusOK || err != nil || line != "event: hub\n" {
		t.Fatalf("GET /api/v1/events = %d, first line %q, %v; want 200 with the snapshot", resp.StatusCode, line, err)
	}
	return br
}
