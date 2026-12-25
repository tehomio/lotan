package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
)

const (
	oidcClientSecret = "oidc-client-secret-31c7"
	hostA            = "hub-a.test"
	hostB            = "hub-b.test"
	hostTLS          = "hub-tls.test"
)

// oidcHub is a hub with OIDC sign-in in front of a fake provider.
type oidcHub struct {
	t     *testing.T
	idp   *oidcrptest.Provider
	st    hubstore.Store
	srv   *Server
	base  string
	clock *testClock
}

// startOIDCHub starts a hub whose --oidc-config maps the groups readers,
// ops and admins to viewer, operator and admin on three public URLs (two
// plain HTTP hosts and one HTTPS host), plus appendTOML. rpOpts configure
// its OIDC client.
func startOIDCHub(t *testing.T, appendTOML string, opts Options, rpOpts ...oidcrp.Option) *oidcHub {
	t.Helper()
	idp, err := oidcrptest.New("hub", oidcClientSecret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	secret := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(secret, []byte(oidcClientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := oidcrp.ParseConfig(`issuer = "` + idp.Issuer() + `"
client_id = "hub"
client_secret_file = "` + secret + `"
public_urls = ["http://` + hostA + `", "http://` + hostB + `", "https://` + hostTLS + `"]
[roles]
viewer = ["readers"]
operator = ["ops"]
admin = ["admins"]
` + appendTOML)
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{now: time.Now()}
	idp.SetClock(clock.Now)
	st := opts.Store
	if st == nil {
		st = openTestStore(t)
	}
	opts.AuthToken, opts.Store, opts.Now, opts.OIDC = testToken, st, clock.Now, oidcrp.New(cfg, rpOpts...)
	srv, base := startServer(t, opts)
	return &oidcHub{t: t, idp: idp, st: st, srv: srv, base: base, clock: clock}
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// call sends one request to the hub as if it came to host, with the given
// headers, and returns the response with its body read.
func (h *oidcHub) call(method, host, path, body string, hdr map[string]string) (*http.Response, string) {
	h.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, h.base+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// signIn plays a browser through the sign-in on host as user, starting at
// login query q, carrying cookie (a prior session, or ""), and returns the
// callback's response.
func (h *oidcHub) signIn(host string, user oidcrptest.User, q, cookie string) (*http.Response, string) {
	h.t.Helper()
	path, hdr := h.startSignIn(host, user, q, cookie)
	return h.call(http.MethodGet, host, path, "", hdr)
}

// startSignIn plays a browser through signIn up to the provider's redirect
// back and returns the callback's path and the headers to send it with.
func (h *oidcHub) startSignIn(host string, user oidcrptest.User, q, cookie string) (string, map[string]string) {
	h.t.Helper()
	h.idp.SetUser(user)
	resp, body := h.call(http.MethodGet, host, oidcLoginPath+q, "", nil)
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("login on %s = %d %s, want 302", host, resp.StatusCode, body)
	}
	cookies := resp.Cookies()
	cb, err := h.idp.Authorize(resp.Header.Get("Location"))
	if err != nil {
		h.t.Fatalf("authorize: %v", err)
	}
	if cb.Host != host {
		h.t.Fatalf("provider redirected to %s, want the sign-in host %s", cb, host)
	}
	hdr := map[string]string{}
	for _, c := range cookies {
		hdr["Cookie"] = c.Name + "=" + c.Value
	}
	if cookie != "" {
		hdr["Cookie"] = strings.TrimPrefix(hdr["Cookie"]+"; "+cookie, "; ")
	}
	return cb.RequestURI(), hdr
}

// session signs user in on host and returns the session cookie header.
func (h *oidcHub) session(host string, user oidcrptest.User) string {
	h.t.Helper()
	resp, body := h.signIn(host, user, "", "")
	if resp.StatusCode != http.StatusFound {
		h.t.Fatalf("callback = %d %s, want 302", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie || c.Name == SecureSessionCookie {
			return c.Name + "=" + c.Value
		}
	}
	h.t.Fatalf("callback set no session cookie: %v", resp.Cookies())
	return ""
}

// as returns headers for a cookie request from the hub's own page on host.
func as(cookie, host string) map[string]string {
	return map[string]string{"Cookie": cookie, "Origin": "http://" + host, "Content-Type": "application/json"}
}

func (h *oidcHub) sessions() []hubstore.Session {
	h.t.Helper()
	out, err := h.st.ListSessions(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *oidcHub) audit(action string) []hubstore.AuditEntry {
	h.t.Helper()
	rows, err := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: action})
	if err != nil {
		h.t.Fatal(err)
	}
	return rows
}

var (
	ada    = oidcrptest.User{Subject: "sub-ada", Username: "ada", Groups: []string{"ops"}}
	viewer = oidcrptest.User{Subject: "sub-vic", Username: "vic", Groups: []string{"readers"}}
	boss   = oidcrptest.User{Subject: "sub-boss", Username: "boss", Groups: []string{"admins", "readers"}}
)

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSignInCreatesARoleSessionOnItsHost(t *testing.T) {
	h := startOIDCHub(t, "", Options{})

	resp, body := h.signIn(hostB, ada, "?return="+url.QueryEscape("/repos/app?tab=drains"), "")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/repos/app?tab=drains" {
		t.Fatalf("callback = %d %q %s, want 302 back to the starting page", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Secure || cookie.Path != "/" {
		t.Fatalf("session cookie = %+v, want HttpOnly, SameSite=Lax, not Secure on plain HTTP, path /", cookie)
	}
	sessions := h.sessions()
	if len(sessions) != 1 || sessions[0].Role != RoleOperator || sessions[0].Host != hostB || sessions[0].Subject != "sub-ada" {
		t.Fatalf("sessions = %+v, want one operator session on %s", sessions, hostB)
	}

	ck := cookie.Name + "=" + cookie.Value
	if r, b := h.call(http.MethodGet, hostB, "/api/v1/clients", "", as(ck, hostB)); r.StatusCode != http.StatusOK {
		t.Fatalf("read with the session on its host = %d %s, want 200", r.StatusCode, b)
	}
	if r, _ := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(ck, hostA)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the session on the other host = %d, want 401", r.StatusCode)
	}
	rows := h.audit(actionSignIn)
	if len(rows) != 1 || rows[0].ActorName != "oidc:ada" || rows[0].ActorSubject != "sub-ada" || rows[0].ActorRole != RoleOperator || rows[0].Outcome != AuditOK {
		t.Fatalf("sign-in audit = %+v, want one ok row for oidc:ada with the subject", rows)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSignInReturnsOnlyToTheHubOrAnAllowedOrigin(t *testing.T) {
	h := startOIDCHub(t, "", Options{AllowedOrigins: []string{"https://app.example"}})
	for ret, want := range map[string]string{
		"":                               "/",
		"/runs/1?x=y#top":                "/runs/1?x=y#top",
		"http://" + hostA + "/approvals": "http://" + hostA + "/approvals",
		"https://app.example/board":      "https://app.example/board",
		"http://app.example/board":       "/",
		"https://evil.example/":          "/",
		"//evil.example/":                "/",
		"/\\evil.example":                "/",
		"javascript:alert(1)":            "/",
		"https://user@app.example/":      "/",
		"runs":                           "/",
		// Bounded at sign-in start: the longest address is kept, one byte
		// more becomes the root.
		longReturn(oidcrp.MaxReturnLen):     longReturn(oidcrp.MaxReturnLen),
		longReturn(oidcrp.MaxReturnLen + 1): "/",
		// Within the cap as sent but past it once normalized.
		"http://" + hostA + "/" + strings.Repeat("é", 1000): "/",
	} {
		resp, body := h.signIn(hostA, ada, "?return="+url.QueryEscape(ret), "")
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != want {
			t.Errorf("return %q: callback = %d %q %s, want 302 to %q", ret, resp.StatusCode, resp.Header.Get("Location"), body, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSignInStateFitsABrowserCookie(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	// The longest return address a sign-in carries, on the host with the
	// longest cookie name and attributes.
	q := "?return=" + url.QueryEscape(longReturn(oidcrp.MaxReturnLen))
	resp, body := h.call(http.MethodGet, hostTLS, oidcLoginPath+q, "", nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login = %d %s, want 302", resp.StatusCode, body)
	}
	// A browser silently drops a cookie larger than 4096 bytes, and the
	// sign-in could then never finish.
	if c := resp.Header.Get("Set-Cookie"); c == "" || len(c) > 4096 {
		t.Fatalf("the sign-in cookie is %d bytes, want one a browser keeps (at most 4096)", len(c))
	}
	if resp, body := h.signIn(hostTLS, ada, q, ""); resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != longReturn(oidcrp.MaxReturnLen) {
		t.Fatalf("callback = %d %.60q %s, want 302 back to the long address", resp.StatusCode, resp.Header.Get("Location"), body)
	}
}

// longReturn is a hub path of exactly n bytes.
func longReturn(n int) string { return "/" + strings.Repeat("a", n-1) }

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSignInRefusesUnmappedForgedAndSingleFactorIdentities(t *testing.T) {
	h := startOIDCHub(t, `[second_factor]
roles = ["admin"]
amr = ["mfa"]
`, Options{})

	resp, body := h.signIn(hostA, oidcrptest.User{Subject: "sub-x", Username: "x", Groups: []string{"strangers"}}, "", "")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "no access") {
		t.Fatalf("unmapped user = %d %s, want 403 saying the account has no access", resp.StatusCode, body)
	}
	resp, body = h.signIn(hostA, oidcrptest.User{Subject: "sub-b", Username: "b", Groups: []string{"admins"}, AMR: []string{"pwd"}}, "", "")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "second-factor-required") {
		t.Fatalf("admin without a second factor = %d %s, want 403 second-factor-required", resp.StatusCode, body)
	}
	// A forged provider response is refused as unauthenticated; the oidcrp
	// tests cover each kind of forgery.
	h.idp.SetForgery(oidcrptest.Forgery{ForeignKey: true})
	if resp, body := h.signIn(hostA, ada, "", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged response = %d %s, want 401", resp.StatusCode, body)
	}
	h.idp.SetForgery(oidcrptest.Forgery{})

	if s := h.sessions(); len(s) != 0 {
		t.Fatalf("refused sign-ins created sessions: %+v", s)
	}
	if rows := h.audit(actionSignIn); len(rows) != 2 || rows[0].Outcome != AuditDenied || rows[1].Outcome != AuditDenied {
		t.Fatalf("sign-in audit = %+v, want the two refused identities recorded as denied", rows)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
func TestOIDCViewerAndOperatorAreDeniedUnclassifiedRoutes(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	vic := h.session(hostA, viewer)
	op := h.session(hostA, ada)

	if r, b := h.call(http.MethodGet, hostA, "/api/v1/supervisors", "", as(vic, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("viewer read = %d %s, want 200", r.StatusCode, b)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/supervisors/heartbeat", `{"supervisorId":"by-viewer"}`},
		{http.MethodPost, "/api/v1/leases/l1/abort", `{}`},
		{http.MethodGet, "/api/v1/tokens", ""},
	} {
		if r, b := h.call(c.method, hostA, c.path, c.body, as(vic, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
			t.Fatalf("viewer %s %s = %d %s, want 403 %s", c.method, c.path, r.StatusCode, b, codeForbiddenRole)
		}
	}
	if hubListsSupervisor(t, h.base, "by-viewer") {
		t.Fatal("a viewer's refused change was applied")
	}

	if r, b := h.call(http.MethodPost, hostA, "/api/v1/tokens", `{"name":"op-made","repos":["*"],"role":"admin"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("operator token mint = %d %s, want 403", r.StatusCode, b)
	}
	if toks, _ := h.st.ListTokens(context.Background()); len(toks) != 0 {
		t.Fatalf("operator minted %d tokens", len(toks))
	}
	attach := "/api/v1/clients/c1/terminals/attach?machine=m&terminal=t&cols=80&rows=24"
	if r, b := h.call(http.MethodGet, hostA, attach, "", as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Fatalf("operator terminal attach = %d %s, want 403 %s", r.StatusCode, b, codeForbiddenRole)
	}
	if r, b := h.call(http.MethodDelete, hostA, "/api/v1/clients/c1", "", as(op, hostA)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("operator on an admin route = %d %s, want 403", r.StatusCode, b)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
func TestOIDCOperatorReachesEveryEscalationActionAViewerCannot(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	vic := h.session(hostA, viewer)
	op := h.session(hostA, ada)

	esc := "/api/v1/supervisors/S1/escalations/e1/"
	for _, c := range []struct{ action, body string }{
		{"answer", `{"text":"I reboot it myself"}`},
		{"resolve", ""},
		{"park", ""},
		{"unpark", ""},
	} {
		if r, b := h.call(http.MethodPost, hostA, esc+c.action, c.body, as(vic, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
			t.Errorf("viewer escalation %s = %d %s, want 403 %s", c.action, r.StatusCode, b, codeForbiddenRole)
		}
		// No supervisor S1 is connected, so a request past the role table
		// reaches the relay and answers its not-found.
		if r, b := h.call(http.MethodPost, hostA, esc+c.action, c.body, as(op, hostA)); r.StatusCode != http.StatusNotFound {
			t.Errorf("operator escalation %s = %d %s, want the relay's 404", c.action, r.StatusCode, b)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
func TestOIDCStaleSignInMustReauthenticateToStartATerminal(t *testing.T) {
	// The client must outlive the two hours the clock moves.
	h := startOIDCHub(t, "", Options{StaleAfter: 72 * time.Hour})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, h.srv, hub, registerRequest("repo"), func(req *hubpb.Request) *hubpb.Reply {
		return &hubpb.Reply{Result: &hubpb.Reply_TerminalStart{TerminalStart: &hubpb.Terminal{Id: "t1", Machine: "m"}}}
	})
	admin := h.session(hostA, boss)
	start := "/api/v1/clients/" + fc.id() + "/terminals"

	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, start, `{"machine":"m"}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("terminal start two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	select {
	case req := <-fc.requests:
		t.Fatalf("the refused start reached the client: %v", req)
	default:
	}
	// The admin token is never asked to sign in again.
	if r, b := h.call(http.MethodPost, hostA, start, `{"machine":"m"}`, map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusCreated {
		t.Fatalf("admin-token terminal start = %d %s, want 201", r.StatusCode, b)
	}
	recv(t, fc.requests)

	resp, body := h.signIn(hostA, boss, "?reauth=1", admin)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("re-authentication = %d %s, want 302", resp.StatusCode, body)
	}
	var fresh *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie {
			fresh = c
		}
	}
	if fresh == nil {
		t.Fatalf("re-authentication set no session cookie: %v", resp.Cookies())
	}
	if r, _ := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(admin, hostA)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the replaced session = %d, want 401", r.StatusCode)
	}
	if r, b := h.call(http.MethodPost, hostA, start, `{"machine":"m"}`, as(fresh.Name+"="+fresh.Value, hostA)); r.StatusCode != http.StatusCreated {
		t.Fatalf("terminal start after signing in again = %d %s, want 201", r.StatusCode, b)
	}
	if req := recv(t, fc.requests); req.GetTerminalStart().GetMachine() != "m" {
		t.Fatalf("client got %v, want the terminal start", req)
	}
	if rows := h.audit(actionReauth); len(rows) != 1 || rows[0].ActorName != "oidc:boss" {
		t.Fatalf("re-authentication audit = %+v, want one row for oidc:boss", rows)
	}
	starters := map[string]string{}
	for _, row := range h.audit(actionTermStart) {
		starters[row.ActorName] = row.ActorSubject
	}
	if len(starters) != 2 || starters["oidc:boss"] != "sub-boss" || starters[ActorAdminTokenFile] != "" {
		t.Fatalf("terminal start audit actors = %v, want oidc:boss (with the subject) and the admin token", starters)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
func TestOIDCStaleSignInMustReauthenticateToApproveADeploy(t *testing.T) {
	h := startOIDCHub(t, "", Options{DeployCommitCheck: onDefaultBranch})
	ctx := context.Background()
	if err := h.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app"}); err != nil {
		t.Fatal(err)
	}
	card, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: "org/app", Kind: approvalKindDeploy, TargetRef: "app-1", Summary: "Deploy", DetailsJSON: `{"commit":"0123abc"}`, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	decide := "/api/v1/approvals/" + card.ApprovalID + "/decide"
	admin := h.session(hostA, boss)

	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("deploy approval two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if got, err := h.st.GetApproval(ctx, card.ApprovalID); err != nil || got.Status != hubstore.ApprovalPending {
		t.Fatalf("card after the refused approval = %+v (%v), want pending", got, err)
	}

	resp, body := h.signIn(hostA, boss, "?reauth=1", admin)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("re-authentication = %d %s, want 302", resp.StatusCode, body)
	}
	var fresh string
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie {
			fresh = c.Name + "=" + c.Value
		}
	}
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(fresh, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("deploy approval after signing in again = %d %s, want 200", r.StatusCode, b)
	}
	if got, err := h.st.GetApproval(ctx, card.ApprovalID); err != nil || got.Status != hubstore.ApprovalApproved || got.DecidedBy != "oidc:boss" {
		t.Fatalf("card = %+v (%v), want approved by oidc:boss", got, err)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
func TestOIDCStaleSignInMustReauthenticateToOpenTheCapabilityWindow(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	ctx := context.Background()
	if err := h.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app"}); err != nil {
		t.Fatal(err)
	}
	prompt, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: "org/app", Kind: approvalKindReleaseTrain, TargetRef: "org/app", Summary: "Open the window", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: "org/app", Kind: releaseplan.PlanApproveKind, TargetRef: "plan-1", Summary: "Approve plan", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	open := "/api/v1/repos/org%2Fapp/release-train/open"
	admin := h.session(hostA, boss)

	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, open, `{}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("release-train open two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	// Approving a release plan opens the same window, so it is held the same way.
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/approvals/"+plan.ApprovalID+"/decide", `{"decision":"approve"}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("release-plan approval two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	for _, id := range []string{prompt.ApprovalID, plan.ApprovalID} {
		if got, err := h.st.GetApproval(ctx, id); err != nil || got.Status != hubstore.ApprovalPending {
			t.Fatalf("card after the refusals = %+v (%v), want pending", got, err)
		}
	}
	if rt, err := h.st.GetReleaseTrain(ctx, "org/app"); err == nil && rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after the refusals = %+v, want patch-only", rt)
	}

	// The admin token is never asked to sign in again.
	token := map[string]string{"Authorization": "Bearer " + testToken, "Content-Type": "application/json"}
	if r, b := h.call(http.MethodPost, hostA, open, `{}`, token); r.StatusCode != http.StatusOK {
		t.Fatalf("admin-token release-train open = %d %s, want 200", r.StatusCode, b)
	}
	if got, err := h.st.GetApproval(ctx, prompt.ApprovalID); err != nil || got.Status != hubstore.ApprovalApproved {
		t.Fatalf("prompt after the admin-token open = %+v (%v), want approved", got, err)
	}
	if rt, err := h.st.GetReleaseTrain(ctx, "org/app"); err != nil || rt.Mode != hubstore.ModeAcceptingCapabilities {
		t.Fatalf("release train = %+v (%v), want accepting-capabilities", rt, err)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human actions are audited by person
func TestOIDCOperatorAnswersAnApprovalAsThemselves(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	// A provider username that imitates the hub is still a person.
	imitator := oidcrptest.User{Subject: "sub-imitator", Username: "lotan-server", Groups: []string{"ops"}}
	op := h.session(hostA, imitator)
	ctx := context.Background()
	if err := h.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app"}); err != nil {
		t.Fatal(err)
	}
	card, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: "org/app", Kind: approvalKindDeploy, TargetRef: "app-1", Summary: "Deploy", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	decide := "/api/v1/approvals/" + card.ApprovalID + "/decide"
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden {
		t.Fatalf("operator approving a deploy = %d %s, want 403", r.StatusCode, b)
	}
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"reject","note":"not now"}`, as(op, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("operator rejecting = %d %s, want 200", r.StatusCode, b)
	}
	got, err := h.st.GetApproval(ctx, card.ApprovalID)
	if err != nil || got.Status != hubstore.ApprovalRejected || got.DecidedBy != "oidc:lotan-server" {
		t.Fatalf("card = %+v (%v), want rejected by oidc:lotan-server", got, err)
	}
	rows := h.audit(actionApprovalDecide)
	if len(rows) != 2 {
		t.Fatalf("decide audit = %+v, want the refusal and the decision", rows)
	}
	for _, row := range rows {
		if row.ActorName != "oidc:lotan-server" || row.ActorSubject != "sub-imitator" || row.ActorName == ActorHubServer {
			t.Fatalf("audit row %+v, want oidc:lotan-server with the provider subject", row)
		}
	}

	// A change whose handler writes no audit row of its own is recorded too.
	if r, _ := h.call(http.MethodDelete, hostA, "/api/v1/repos/org%2Fapp/drains/app-9", "", as(op, hostA)); r.StatusCode >= 500 {
		t.Fatalf("operator drain removal = %d", r.StatusCode)
	}
	req := h.audit("api.request")
	if len(req) != 1 || req[0].ActorName != "oidc:lotan-server" || !strings.HasPrefix(req[0].Target, "DELETE /api/v1/repos/") {
		t.Fatalf("api.request audit = %+v, want the drain removal attributed to the person", req)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human sessions expire and can be revoked
func TestOIDCSessionsExpireAndCanBeRevoked(t *testing.T) {
	h := startOIDCHub(t, `[session]
idle_timeout = "1h"
absolute_timeout = "4h"
`, Options{})
	first := h.session(hostA, ada)
	h.clock.advance(time.Second)
	second := h.session(hostA, ada)
	reads := func(cookie string) int {
		r, _ := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(cookie, hostA))
		return r.StatusCode
	}
	admin := map[string]string{"Authorization": "Bearer " + testToken}
	resp, body := h.call(http.MethodGet, hostA, "/api/v1/sessions", "", admin)
	var list struct {
		Sessions []struct {
			SessionID string `json:"sessionId"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || resp.StatusCode != http.StatusOK || len(list.Sessions) != 2 {
		t.Fatalf("GET /api/v1/sessions = %d %s, want both sessions", resp.StatusCode, body)
	}
	if strings.Contains(body, strings.SplitN(first, "=", 2)[1]) {
		t.Fatal("the session list shows a cookie secret")
	}
	// Newest first: the second sign-in's session is listed first.
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/sessions/revoke", `{"sessionId":"`+list.Sessions[0].SessionID+`"}`, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("revoke by id = %d %s", r.StatusCode, b)
	}
	if reads(second) != http.StatusUnauthorized || reads(first) != http.StatusOK {
		t.Fatalf("after revoking one session: second=%d first=%d, want 401 and 200", reads(second), reads(first))
	}
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/sessions/revoke", `{"subject":"sub-ada"}`, admin); r.StatusCode != http.StatusOK || !strings.Contains(b, `"revoked":1`) {
		t.Fatalf("revoke by subject = %d %s, want one revoked", r.StatusCode, b)
	}
	if reads(first) != http.StatusUnauthorized {
		t.Fatal("a revoked person's next request was not 401")
	}

	idle := h.session(hostA, ada)
	h.clock.advance(50 * time.Minute)
	if reads(idle) != http.StatusOK {
		t.Fatal("a session used within its idle time ended")
	}
	h.clock.advance(61 * time.Minute)
	if reads(idle) != http.StatusUnauthorized {
		t.Fatal("a session idle past its idle timeout still works")
	}
	busy := h.session(hostA, ada)
	for range 4 {
		h.clock.advance(50 * time.Minute)
		if reads(busy) != http.StatusOK {
			t.Fatal("a session in steady use ended before its absolute time")
		}
	}
	h.clock.advance(50 * time.Minute)
	if reads(busy) != http.StatusUnauthorized {
		t.Fatal("a session in steady use outlived its absolute time")
	}
}

// @spec-drift-reviewed: lotan-tkyh
// @spec-ref: openspec/specs/lotan/web/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
func TestOIDCSessionCookieOnAnHTTPSPublicURLIsSecureAndHostPrefixed(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	resp, body := h.signIn(hostTLS, ada, "", "")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("callback = %d %s", resp.StatusCode, body)
	}
	var got *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == SecureSessionCookie {
			got = c
		}
	}
	if got == nil || !strings.HasPrefix(got.Name, "__Host-") || !got.Secure || !got.HttpOnly || got.SameSite != http.SameSiteLaxMode || got.Path != "/" || got.Domain != "" {
		t.Fatalf("cookies = %v, want a Secure, HttpOnly, Lax %s cookie on path /", resp.Cookies(), SecureSessionCookie)
	}
	tok, _ := h.call(http.MethodPost, hostTLS, "/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if c := tok.Cookies(); len(c) != 1 || !c[0].Secure || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("admin-token cookie on an HTTPS public URL = %v, want Secure and Strict", c)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
func TestAdminTokenSignInWorksAndIsAuditedWhileTheProviderIsDown(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	h.idp.SetDown(true)
	if r, b := h.call(http.MethodGet, hostA, oidcLoginPath, "", nil); r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("sign-in with the provider down = %d %s, want 503", r.StatusCode, b)
	}
	r, b := h.call(http.MethodPost, hostA, "/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 {
		t.Fatalf("admin-token sign-in = %d %s, want 204 and the cookie", r.StatusCode, b)
	}
	if rows := h.audit(actionSignIn); len(rows) != 1 || rows[0].ActorName != ActorDashboard || rows[0].Outcome != AuditOK {
		t.Fatalf("sign-in audit = %+v, want the admin-token sign-in", rows)
	}
	ck := r.Cookies()[0].Name + "=" + r.Cookies()[0].Value
	if r, b := h.call(http.MethodGet, hostA, "/api/v1/tokens", "", as(ck, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("admin-token session = %d %s, want full admin rights", r.StatusCode, b)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Clients can discover sign-in methods and version
func TestAuthMethodsTellASignedOutClientWhatTheHubOffers(t *testing.T) {
	h := startOIDCHub(t, "", Options{ServerVersion: "v9.8.7"})
	r, b := h.call(http.MethodGet, hostA, "/api/v1/auth/methods", "", nil)
	var m struct {
		ServerVersion string   `json:"serverVersion"`
		Methods       []string `json:"methods"`
	}
	if err := json.Unmarshal([]byte(b), &m); err != nil || r.StatusCode != http.StatusOK || m.ServerVersion != "v9.8.7" ||
		strings.Join(m.Methods, ",") != "token,oidc" {
		t.Fatalf("GET /api/v1/auth/methods = %d %s, want the version and token,oidc", r.StatusCode, b)
	}

	_, base := startServer(t, Options{AuthToken: testToken})
	code, _, body := get(t, base+"/api/v1/auth/methods")
	if code != http.StatusOK || !strings.Contains(body, `"methods":["token"]`) {
		t.Fatalf("without OIDC: %d %s, want token only", code, body)
	}
	if code, _, _ := get(t, base+oidcLoginPath); code != http.StatusUnauthorized {
		t.Fatalf("OIDC sign-in route without OIDC = %d, want it not served (401)", code)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
// @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
func TestOIDCRolesOnReleaseRunRoutes(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	if err := h.st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "app", RepoName: "app"}); err != nil {
		t.Fatal(err)
	}
	vic := h.session(hostA, viewer)
	op := h.session(hostA, ada)
	admin := h.session(hostA, boss)
	runs := "/api/v1/repos/app/release-runs"

	// Every route the release run adds, by the tier it belongs to: a route
	// left out of the role table by accident would refuse the viewer's reads
	// or let a stale admin steer the release.
	for _, path := range []string{runs, runs + "/r1"} {
		if r, b := h.call(http.MethodGet, hostA, path, "", as(vic, hostA)); r.StatusCode == http.StatusForbidden {
			t.Errorf("viewer GET %s = %d %s, want it past the role table", path, r.StatusCode, b)
		}
	}
	adminOnly := []string{runs + "/r1/cancel", runs + "/r1/unfreeze", runs + "/r1/soak", runs + "/r1/reviews", "/api/v1/repos/app/release-plans/p1/control"}
	steering := []string{runs + "/r1/resume", runs + "/r1/steps/s1/confirm"}
	for _, path := range append(append([]string{}, adminOnly...), steering...) {
		if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
			t.Errorf("operator POST %s = %d %s, want 403 %s", path, r.StatusCode, b, codeForbiddenRole)
		}
	}
	// Approving release contents lets the run merge, release and roll out.
	card, err := h.st.PutApproval(context.Background(), hubstore.Approval{HubRepoID: "app", Kind: releasecontrol.ApproveKind, TargetRef: "r1", Summary: "Approve release contents", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	decide := "/api/v1/approvals/" + card.ApprovalID + "/decide"
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Errorf("operator approving release contents = %d %s, want 403 %s", r.StatusCode, b, codeForbiddenRole)
	}

	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Errorf("stale admin approving release contents = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if got, err := h.st.GetApproval(context.Background(), card.ApprovalID); err != nil || got.Status != hubstore.ApprovalPending {
		t.Fatalf("card after the refusals = %+v (%v), want pending", got, err)
	}
	if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(h.session(hostA, boss), hostA)); r.StatusCode != http.StatusOK {
		t.Errorf("recently signed-in admin approving release contents = %d %s, want 200", r.StatusCode, b)
	}
	for _, path := range steering {
		if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
			t.Errorf("stale admin POST %s = %d %s, want 403 %s", path, r.StatusCode, b, codeStepUpRequired)
		}
	}
	// Stopping a run, lifting a finished run's freeze and the other control
	// actions never wait for a fresh sign-in.
	for _, path := range adminOnly {
		if r, b := h.call(http.MethodPost, hostA, path, `{}`, as(admin, hostA)); r.StatusCode == http.StatusForbidden {
			t.Errorf("stale admin POST %s = %d %s, want it past the role table", path, r.StatusCode, b)
		}
	}
}

// sessionCountingStore counts the session-cookie lookups and revocations a
// request makes.
type sessionCountingStore struct {
	hubstore.Store
	lookups, revokes atomic.Int32
}

func (s *sessionCountingStore) LookupSessionByHash(ctx context.Context, hash string, now time.Time) (hubstore.Session, error) {
	s.lookups.Add(1)
	return s.Store.LookupSessionByHash(ctx, hash, now)
}

func (s *sessionCountingStore) RevokeSessionByHash(ctx context.Context, hash string, now time.Time) error {
	s.revokes.Add(1)
	return s.Store.RevokeSessionByHash(ctx, hash, now)
}

// floodCookies is a Cookie header holding n forged values of each browser
// session cookie name, followed by real.
func floodCookies(n int, real string) string {
	parts := make([]string, 0, 2*n+1)
	for i := range n {
		parts = append(parts, fmt.Sprintf("%s=forged-%d", SessionCookie, i), fmt.Sprintf("%s=forged-%d", SecureSessionCookie, i))
	}
	if real != "" {
		parts = append(parts, real)
	}
	return strings.Join(parts, "; ")
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human sessions expire and can be revoked
func TestOIDCSessionCookieLookupsAreBoundedPerRequest(t *testing.T) {
	st := &sessionCountingStore{Store: openTestStore(t)}
	h := startOIDCHub(t, "", Options{Store: st})
	ck := h.session(hostA, ada)

	st.lookups.Store(0)
	if r, b := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(floodCookies(500, ""), hostA)); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged cookies = %d %s, want 401", r.StatusCode, b)
	}
	if n := st.lookups.Load(); n > 2 {
		t.Fatalf("a request with 1000 forged session cookies made %d session lookups, want at most one per cookie name", n)
	}
	// The first cookie of a name is the one the browser holds.
	if r, b := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(ck, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("live session = %d %s, want 200", r.StatusCode, b)
	}

	st.lookups.Store(0)
	st.revokes.Store(0)
	if r, b := h.call(http.MethodDelete, hostA, "/api/v1/auth/session", "", as(floodCookies(500, ""), hostA)); r.StatusCode != http.StatusNoContent {
		t.Fatalf("sign-out with forged cookies = %d %s, want 204", r.StatusCode, b)
	}
	if l, rv := st.lookups.Load(), st.revokes.Load(); l > 2 || rv > 2 {
		t.Fatalf("sign-out with 1000 forged session cookies made %d lookups and %d revocations, want at most one each per cookie name", l, rv)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
func TestOIDCSignInExpiresALeftoverAdminTokenCookie(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	tok, b := h.call(http.MethodPost, hostTLS, "/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if tok.StatusCode != http.StatusNoContent || len(tok.Cookies()) != 1 {
		t.Fatalf("admin-token sign-in = %d %s", tok.StatusCode, b)
	}
	jar := map[string]string{SessionCookie: tok.Cookies()[0].Value}

	// The Strict admin cookie may not reach the callback (a cross-site
	// redirect from the provider), so it is expired whether or not it came.
	for _, carried := range []bool{true, false} {
		prior := ""
		if carried {
			prior = SessionCookie + "=" + jar[SessionCookie]
		}
		resp, body := h.signIn(hostTLS, viewer, "", prior)
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("callback = %d %s", resp.StatusCode, body)
		}
		expired := false
		for _, c := range resp.Cookies() {
			if c.Name == SessionCookie && c.MaxAge < 0 && c.Path == "/" {
				expired = true
			}
		}
		if !expired {
			t.Fatalf("callback (admin cookie carried: %v) set %v, want %s expired", carried, resp.Cookies(), SessionCookie)
		}
	}

	// A browser that applied the callback's cookies acts as the viewer.
	resp, _ := h.signIn(hostTLS, viewer, "", SessionCookie+"="+jar[SessionCookie])
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(jar, c.Name)
		} else if c.Name == SessionCookie || c.Name == SecureSessionCookie {
			jar[c.Name] = c.Value
		}
	}
	parts := []string{}
	for name, v := range jar {
		parts = append(parts, name+"="+v)
	}
	hdr := map[string]string{"Cookie": strings.Join(parts, "; "), "Origin": "https://" + hostTLS}
	if r, b := h.call(http.MethodGet, hostTLS, "/api/v1/tokens", "", hdr); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Fatalf("token administration after an SSO viewer sign-in = %d %s, want 403 %s (the viewer, not the admin cookie)", r.StatusCode, b, codeForbiddenRole)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
func TestOIDCOperatorApprovesOnlyAllowlistedApprovalKinds(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	op := h.session(hostA, ada)
	admin := h.session(hostB, boss)
	ctx := context.Background()
	if err := h.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app"}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"self_release", "some-future-kind"} {
		card, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: "org/app", Kind: kind, TargetRef: "x", Summary: kind, CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		decide := "/api/v1/approvals/" + card.ApprovalID + "/decide"
		if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
			t.Fatalf("operator approving a %s card = %d %s, want 403 %s", kind, r.StatusCode, b, codeForbiddenRole)
		}
		if got, _ := h.st.GetApproval(ctx, card.ApprovalID); got.Status != hubstore.ApprovalPending {
			t.Fatalf("%s card after the refused approval = %s, want pending", kind, got.Status)
		}
		h.clock.advance(time.Hour)
		if r, b := h.call(http.MethodPost, hostB, decide, `{"decision":"approve"}`, as(admin, hostB)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
			t.Fatalf("stale OIDC admin approving a %s card = %d %s, want 403 %s", kind, r.StatusCode, b, codeStepUpRequired)
		}
		admin = h.session(hostB, boss)
		if r, b := h.call(http.MethodPost, hostB, decide, `{"decision":"approve"}`, as(admin, hostB)); r.StatusCode != http.StatusOK {
			t.Fatalf("fresh OIDC admin approving a %s card = %d %s, want 200", kind, r.StatusCode, b)
		}
	}
}

// A provider that sends no auth_time says nothing about when the person last
// authenticated: a silent single sign-on round trip must not count as a
// recent sign-in, so the session cannot take a dangerous action until a
// re-authentication, which asks the provider for a fresh login.
//
// @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
func TestOIDCSignInWithoutAuthTimeMustReauthenticateForADangerousAction(t *testing.T) {
	h := startOIDCHub(t, "", Options{})
	h.idp.SetOmitAuthTime(true)
	admin := h.session(hostA, boss)
	if r, b := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(admin, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("read with the session = %d %s, want 200", r.StatusCode, b)
	}
	mint := `{"name":"w1","role":"admin","repos":[]}`
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/tokens", mint, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("token mint by a session without auth_time = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}

	resp, body := h.call(http.MethodGet, hostA, oidcLoginPath+"?reauth=1", "", nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("re-authentication login = %d %s, want 302", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if q := loc.Query(); q.Get("prompt") != "login" || !q.Has("max_age") || q.Get("max_age") != "0" {
		t.Fatalf("re-authentication sends the provider %v, want prompt=login and max_age=0", q)
	}
}

// holdTokenRequests holds every token request until release is closed.
type holdTokenRequests struct {
	reached chan struct{}
	release chan struct{}
}

func (h *holdTokenRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/token") {
		h.reached <- struct{}{}
		<-h.release
	}
	return http.DefaultTransport.RoundTrip(req)
}

// expiresBinding reports whether resp expires a sign-in binding cookie.
func expiresBinding(resp *http.Response) bool {
	return slices.ContainsFunc(resp.Cookies(), func(c *http.Cookie) bool {
		return (c.Name == bindingCookie || c.Name == secureBindingCookie) && c.MaxAge < 0
	})
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCCallbackRefusedForCapacityCanBeRetried(t *testing.T) {
	const most = 64
	hold := &holdTokenRequests{reached: make(chan struct{}, most), release: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(hold.release) }) }
	t.Cleanup(release)
	h := startOIDCHub(t, "", Options{}, oidcrp.WithHTTPClient(&http.Client{Transport: hold}))
	callback := func(path string, hdr map[string]string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, h.base+path, nil)
		if err != nil {
			return nil, err
		}
		req.Host = hostA
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := noRedirect.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return resp, err
	}

	// Callbacks are held at the provider until one finds the exchange cap
	// full; that one is answered at once.
	type answer struct {
		resp *http.Response
		err  error
	}
	var held []chan answer
	var refused *http.Response
	var refusedPath string
	var refusedHdr map[string]string
	for refused == nil {
		if len(held) == most {
			t.Fatalf("%d held callbacks and none refused for capacity", most)
		}
		path, hdr := h.startSignIn(hostA, ada, "", "")
		done := make(chan answer, 1)
		go func() {
			resp, err := callback(path, hdr)
			done <- answer{resp, err}
		}()
		select {
		case <-hold.reached:
			held = append(held, done)
		case a := <-done:
			if a.err != nil || a.resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("callback beyond the cap = %+v, want 503", a)
			}
			refused, refusedPath, refusedHdr = a.resp, path, hdr
		}
	}
	if expiresBinding(refused) {
		t.Fatalf("a callback refused for capacity expired its binding cookie: %v", refused.Cookies())
	}

	release()
	for _, done := range held {
		if a := <-done; a.err != nil || a.resp.StatusCode != http.StatusFound {
			t.Fatalf("held callback = %+v, want 302", a)
		}
	}
	// The browser reloads the same callback with the cookie it kept.
	resp, err := callback(refusedPath, refusedHdr)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusFound || !slices.ContainsFunc(resp.Cookies(), func(c *http.Cookie) bool { return c.Name == SessionCookie && c.Value != "" }) {
		t.Fatalf("retried callback = %d cookies %v, want 302 with a session cookie", resp.StatusCode, resp.Cookies())
	}
	// A spent sign-in is refused, and its binding is expired.
	resp, err = callback(refusedPath, refusedHdr)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized || !expiresBinding(resp) {
		t.Fatalf("replayed callback = %d cookies %v, want 401 expiring the binding cookie", resp.StatusCode, resp.Cookies())
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSignInWhoseAuditStallsIsUndoneWithinABound(t *testing.T) {
	for _, stallRevoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoke stalls %v", stallRevoke), func(t *testing.T) {
			shortenSignInAuditTimeout(t, 20*time.Millisecond)
			st := &stalledAuditStore{Store: openTestStore(t), stallRevoke: stallRevoke}
			h := startOIDCHub(t, "", Options{Store: st})
			path, hdr := h.startSignIn(hostA, ada, "", "")
			type result struct {
				status int
				body   string
			}
			done := make(chan result, 1)
			go func() {
				// h.call may not fail the test off its goroutine; the
				// callback is a plain request.
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, h.base+path, nil)
				req.Host = hostA
				for k, v := range hdr {
					req.Header.Set(k, v)
				}
				resp, err := noRedirect.Do(req)
				if err != nil {
					done <- result{body: err.Error()}
					return
				}
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				done <- result{resp.StatusCode, string(b)}
			}()
			select {
			case r := <-done:
				if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "audit-failed") {
					t.Fatalf("callback with a stalled audit store = %d %s, want 503 audit-failed", r.status, r.body)
				}
			case <-time.After(2 * time.Second): // well under the real bound
				t.Fatal("callback with a stalled audit store did not answer within the bound")
			}
			actors, revokes := st.seen()
			if len(actors) != 1 || actors[0] != "oidc:ada" || revokes != 1 {
				t.Fatalf("audit actors %v, revocations %d; want one oidc:ada audit attempt and one revocation", actors, revokes)
			}
			if !stallRevoke {
				if s := h.sessions(); len(s) != 1 || s[0].RevokedAt == nil {
					t.Fatalf("sessions = %+v, want the unaudited session revoked", s)
				}
			}
		})
	}
}

// stalledSessionStore stalls selected session-store methods until ctx ends.
type stalledSessionStore struct {
	hubstore.Store
	stallCreate     bool
	stallLookup     bool
	stallRevokeHash bool
	stallGet        bool
}

func (s *stalledSessionStore) CreateSession(ctx context.Context, in hubstore.NewSession) (hubstore.Session, error) {
	if s.stallCreate {
		<-ctx.Done()
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.CreateSession(ctx, in)
}

func (s *stalledSessionStore) LookupSessionByHash(ctx context.Context, hash string, now time.Time) (hubstore.Session, error) {
	if s.stallLookup {
		<-ctx.Done()
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.LookupSessionByHash(ctx, hash, now)
}

func (s *stalledSessionStore) RevokeSessionByHash(ctx context.Context, hash string, now time.Time) error {
	if s.stallRevokeHash {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Store.RevokeSessionByHash(ctx, hash, now)
}

func (s *stalledSessionStore) GetSession(ctx context.Context, sessionID string) (hubstore.Session, error) {
	if s.stallGet {
		<-ctx.Done()
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.GetSession(ctx, sessionID)
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Optional OpenID Connect sign-in for people
func TestOIDCSessionStoreStallsReturnWithinBound(t *testing.T) {
	type callResult struct {
		status int
		body   string
	}
	doBounded := func(t *testing.T, method, url, host string, hdr map[string]string, bound time.Duration) callResult {
		t.Helper()
		done := make(chan callResult, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() {
			req, _ := http.NewRequestWithContext(ctx, method, url, nil)
			req.Host = host
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			resp, err := noRedirect.Do(req)
			if err != nil {
				done <- callResult{body: err.Error()}
				return
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			done <- callResult{resp.StatusCode, string(b)}
		}()
		select {
		case res := <-done:
			return res
		case <-time.After(bound):
			cancel()
			t.Fatalf("%s %s did not answer within %v", method, url, bound)
			return callResult{}
		}
	}

	// Well under the real 3s bound, so only the shortened timeout answers in time.
	const bound = 2 * time.Second

	t.Run("stalled CreateSession returns 503", func(t *testing.T) {
		shortenSignInStoreTimeout(t, 20*time.Millisecond)
		st := &stalledSessionStore{Store: openTestStore(t), stallCreate: true}
		h := startOIDCHub(t, "", Options{Store: st})
		path, hdr := h.startSignIn(hostA, ada, "", "")
		res := doBounded(t, http.MethodGet, h.base+path, hostA, hdr, bound)
		if res.status != http.StatusServiceUnavailable || !strings.Contains(res.body, "unavailable") {
			t.Fatalf("callback with stalled CreateSession = %d %s, want 503 unavailable", res.status, res.body)
		}
	})

	t.Run("stalled LookupSessionByHash on callback and api", func(t *testing.T) {
		shortenSignInStoreTimeout(t, 20*time.Millisecond)
		st := &stalledSessionStore{Store: openTestStore(t)}
		h := startOIDCHub(t, "", Options{Store: st})
		priorCookie := h.session(hostA, ada)
		path, hdr := h.startSignIn(hostA, ada, "", "")
		hdr["Cookie"] = hdr["Cookie"] + "; " + priorCookie

		st.stallLookup = true
		res := doBounded(t, http.MethodGet, h.base+path, hostA, hdr, bound)
		if res.status != http.StatusFound {
			t.Fatalf("callback with stalled LookupSessionByHash = %d %s, want 302", res.status, res.body)
		}
		apiRes := doBounded(t, http.MethodGet, h.base+"/api/v1/clients", hostA, map[string]string{"Cookie": priorCookie}, bound)
		if apiRes.status != http.StatusServiceUnavailable {
			t.Fatalf("GET /api/v1/clients with stalled LookupSessionByHash = %d %s, want 503", apiRes.status, apiRes.body)
		}
	})

	t.Run("stalled RevokeSessionByHash on callback and sign-out", func(t *testing.T) {
		shortenSignInStoreTimeout(t, 20*time.Millisecond)
		st := &stalledSessionStore{Store: openTestStore(t)}
		h := startOIDCHub(t, "", Options{Store: st})
		priorCookie := h.session(hostA, ada)
		path, hdr := h.startSignIn(hostA, ada, "", "")
		hdr["Cookie"] = hdr["Cookie"] + "; " + priorCookie

		st.stallRevokeHash = true
		res := doBounded(t, http.MethodGet, h.base+path, hostA, hdr, bound)
		if res.status != http.StatusFound {
			t.Fatalf("callback with stalled RevokeSessionByHash = %d %s, want 302", res.status, res.body)
		}
		outRes := doBounded(t, http.MethodDelete, h.base+"/api/v1/auth/session", hostA, as(priorCookie, hostA), bound)
		if outRes.status != http.StatusNoContent {
			t.Fatalf("sign-out with stalled RevokeSessionByHash = %d %s, want 204", outRes.status, outRes.body)
		}
	})

	t.Run("stalled GetSession in sessionLive returns within bound", func(t *testing.T) {
		shortenSignInStoreTimeout(t, 20*time.Millisecond)
		st := &stalledSessionStore{Store: openTestStore(t), stallGet: true}
		h := startOIDCHub(t, "", Options{Store: st})
		p := Principal{
			Role: RoleOperator, Name: "oidc:ada", Subject: ada.Subject,
			viaOIDC: true, sessionID: "sess-stalled", sessionEnd: h.clock.Now().Add(time.Hour),
		}
		done := make(chan bool, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go func() {
			done <- h.srv.sessionLive(ctx, p)
		}()
		select {
		case live := <-done:
			if !live {
				t.Fatal("sessionLive returned false on transient store timeout, want true")
			}
		case <-time.After(bound):
			cancel()
			t.Fatalf("sessionLive did not return within %v on stalled GetSession", bound)
		}
	})
}

// @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
func TestAdminTokenUnaffectedByStalledSessionStore(t *testing.T) {
	st := &stalledSessionStore{
		Store:           openTestStore(t),
		stallCreate:     true,
		stallLookup:     true,
		stallRevokeHash: true,
		stallGet:        true,
	}
	h := startOIDCHub(t, "", Options{Store: st})
	client := &http.Client{Timeout: 2 * time.Second}

	// Admin-token sign-in succeeds and sets session cookie without touching session store.
	resp := doReq(t, client, http.MethodPost, h.base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if resp.StatusCode != http.StatusNoContent || len(resp.Cookies()) != 1 {
		t.Fatalf("admin-token sign-in with stalled session store = %d cookies %v, want 204", resp.StatusCode, resp.Cookies())
	}
	adminCookie := resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value

	// Admin-token bearer and cookie API calls succeed without touching session store.
	for name, hdr := range map[string]map[string]string{
		"bearer": {"Authorization": "Bearer " + testToken},
		"cookie": {"Cookie": adminCookie},
	} {
		r := doReq(t, client, http.MethodGet, h.base+"/api/v1/clients", "", hdr)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("admin %s GET /api/v1/clients with stalled session store = %d, want 200", name, r.StatusCode)
		}
	}
}
