package hubserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func doReq(t *testing.T, c *http.Client, method, url, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

// @spec-drift-reviewed: lotan-tkyh
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding
func TestHubAuthGuardsHTTPAPIAndSessionCookie(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken})
	c := http.DefaultClient

	if r := doReq(t, c, http.MethodGet, base+"/api/v1/hub", "", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credentials = %d, want 401", r.StatusCode)
	}
	if r := doReq(t, c, http.MethodGet, base+"/api/v1/hub", "", map[string]string{"Authorization": "Bearer wrong"}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d, want 401", r.StatusCode)
	}
	if r := doReq(t, c, http.MethodGet, base+"/api/v1/hub", "", map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusOK {
		t.Fatalf("valid bearer = %d, want 200", r.StatusCode)
	}
	if r := doReq(t, c, http.MethodGet, base+"/healthz", "", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200 without credentials", r.StatusCode)
	}
	if r := doReq(t, c, http.MethodPost, base+"/api/v1/auth/session", `{"token":"wrong"}`, nil); r.StatusCode != http.StatusUnauthorized || len(r.Cookies()) != 0 {
		t.Fatalf("wrong session token = %d cookies %v, want 401 and none", r.StatusCode, r.Cookies())
	}

	r := doReq(t, c, http.MethodPost, base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 {
		t.Fatalf("session = %d cookies %v, want 204 and one cookie", r.StatusCode, r.Cookies())
	}
	cookie := r.Cookies()[0]
	if cookie.Name != SessionCookie || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Secure {
		t.Fatalf("cookie = %+v, want HttpOnly SameSite=Strict Path=/ without Secure on plain HTTP", cookie)
	}
	if strings.Contains(cookie.Value, testToken) {
		t.Fatal("the session cookie carries the raw token")
	}
	if r := doReq(t, c, http.MethodGet, base+"/api/v1/clients", "", map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}); r.StatusCode != http.StatusOK {
		t.Fatalf("cookie = %d, want 200", r.StatusCode)
	}
	if r := doReq(t, c, http.MethodGet, base+"/api/v1/clients", "", map[string]string{"Cookie": "shachar_session=" + cookie.Value}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("legacy shachar_session cookie = %d, want 401", r.StatusCode)
	}
	r = doReq(t, c, http.MethodDelete, base+"/api/v1/auth/session", "", nil)
	expired := map[string]bool{}
	for _, ck := range r.Cookies() {
		expired[ck.Name] = ck.MaxAge < 0
	}
	if r.StatusCode != http.StatusNoContent || len(expired) != 1 || !expired["lotan_session"] {
		t.Fatalf("logout = %d cookies %v, want 204 and lotan_session expired", r.StatusCode, r.Cookies())
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
func TestHubSessionCookieIsSecureOverTLS(t *testing.T) {
	ts := httptest.NewTLSServer(New(Options{AuthToken: testToken}).Handler())
	defer ts.Close()
	r := doReq(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 || !r.Cookies()[0].Secure {
		t.Fatalf("TLS session = %d cookies %v, want a Secure cookie", r.StatusCode, r.Cookies())
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
func TestHubGRPCRequiresBearerMetadata(t *testing.T) {
	_, base := startServer(t, Options{ServerVersion: "dev", AuthToken: testToken})
	hub := dial(t, base)
	for name, md := range map[string]metadata.MD{
		"none":  nil,
		"wrong": metadata.Pairs("authorization", "Bearer wrong"),
	} {
		ctx := metadata.NewOutgoingContext(context.Background(), md)
		if _, err := hub.Register(ctx, registerRequest("tevel")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("%s metadata: Register err = %v, want Unauthenticated", name, err)
		}
	}
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "bearer "+testToken))
	if _, err := hub.Register(ctx, registerRequest("tevel")); err != nil {
		t.Fatalf("valid bearer: Register = %v", err)
	}
}

func TestHubWithoutATokenFailsClosed(t *testing.T) {
	_, base := startServer(t, Options{})
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/hub", "", map[string]string{"Authorization": "Bearer "}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty bearer = %d, want 401", r.StatusCode)
	}
	if r := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/auth/session", `{"token":""}`, nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty session token = %d, want 401", r.StatusCode)
	}
	if _, err := dial(t, base).Register(context.Background(), registerRequest("tevel")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("Register err = %v, want Unauthenticated", err)
	}
}

// attachHub serves a hub with one fake client that accepts every terminal
// attach; it returns the hub's base URL, the attach URL and the client.
func attachHub(t *testing.T, opts Options) (string, string, *fakeClient) {
	t.Helper()
	srv, base := startServer(t, opts)
	withToken := func(ctx context.Context) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+opts.AuthToken)
	}
	cc, err := grpc.NewClient(base[len("http://"):], grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, m string, req, reply any, cc *grpc.ClientConn, inv grpc.UnaryInvoker, o ...grpc.CallOption) error {
			return inv(withToken(ctx), m, req, reply, cc, o...)
		}),
		grpc.WithStreamInterceptor(func(ctx context.Context, d *grpc.StreamDesc, cc *grpc.ClientConn, m string, s grpc.Streamer, o ...grpc.CallOption) (grpc.ClientStream, error) {
			return s(withToken(ctx), d, cc, m, o...)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	hub := hubpb.NewHubServiceClient(cc)
	fc := newFakeClient(t, srv, hub, registerRequest("tevel"), func(req *hubpb.Request) *hubpb.Reply {
		if req.GetTerminalAttach() != nil {
			return &hubpb.Reply{Result: &hubpb.Reply_TerminalAttach{TerminalAttach: &hubpb.TerminalAttachResult{}}}
		}
		return nil
	})
	return base, base + "/api/v1/clients/" + fc.id() + "/terminals/attach?machine=m1&terminal=t1&cols=80&rows=24", fc
}

func upgradeStatus(t *testing.T, url string, hdr map[string]string) int {
	t.Helper()
	h := map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"}
	for k, v := range hdr {
		h[k] = v
	}
	return doReq(t, http.DefaultClient, http.MethodGet, url, "", h).StatusCode
}

func noTerminalOpened(t *testing.T, fc *fakeClient) {
	t.Helper()
	select {
	case req := <-fc.requests:
		t.Fatalf("the client was asked to open a terminal: %v", req)
	case <-time.After(100 * time.Millisecond):
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#WebSocket `Origin` guard before terminal attach
func TestHubTerminalAttachRefusesForeignOriginsBeforeOpening(t *testing.T) {
	for _, insecureHub := range []bool{false, true} {
		opts := Options{AllowUnauthenticated: insecureHub}
		auth := map[string]string{}
		if !insecureHub {
			opts.AuthToken = testToken
			auth["Authorization"] = "Bearer " + testToken
		}
		base, attach, fc := attachHub(t, opts)
		for _, origin := range []string{"", "https://evil.example", "file://" + strings.TrimPrefix(base, "http://")} {
			h := map[string]string{"Origin": origin}
			for k, v := range auth {
				h[k] = v
			}
			if code := upgradeStatus(t, attach, h); code != http.StatusForbidden {
				t.Fatalf("insecure=%v origin %q = %d, want 403", insecureHub, origin, code)
			}
		}
		noTerminalOpened(t, fc)
		if !insecureHub {
			if code := upgradeStatus(t, attach, map[string]string{"Origin": base}); code != http.StatusUnauthorized {
				t.Fatalf("same origin without credentials = %d, want 401", code)
			}
			noTerminalOpened(t, fc)
		}

		cfg, err := websocket.NewConfig("ws"+strings.TrimPrefix(attach, "http"), base)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range auth {
			cfg.Header.Set(k, v)
		}
		ws, err := websocket.DialConfig(cfg)
		if err != nil {
			t.Fatalf("insecure=%v same-origin attach: %v", insecureHub, err)
		}
		_ = ws.Close()
		if recv(t, fc.requests).GetTerminalAttach() == nil {
			t.Fatal("the same-origin attach did not reach the client")
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#WebSocket `Origin` guard before terminal attach
func TestHubTerminalAttachAcceptsAnAllowedOrigin(t *testing.T) {
	base, attach, fc := attachHub(t, Options{AllowUnauthenticated: true, AllowedOrigins: []string{"http://LOCALHOST:5173"}})
	cfg, err := websocket.NewConfig("ws"+strings.TrimPrefix(attach, "http"), "http://localhost:5173")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		t.Fatalf("allowed-origin attach via %s: %v", base, err)
	}
	_ = ws.Close()
	if recv(t, fc.requests).GetTerminalAttach() == nil {
		t.Fatal("the allowed-origin attach did not reach the client")
	}
}

// privateHome points HOME at a fresh owner-only directory, as fspath's
// private-path rule requires of the home above ~/.lotan.
func privateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

func TestHubTokenFileIsCreatedPrivateAndReused(t *testing.T) {
	home := privateHome(t)
	tok, err := LoadOrCreateToken("~/.lotan/server.token")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(tok) {
		t.Fatalf("token is not 64 lowercase hex characters (len %d)", len(tok))
	}
	for p, want := range map[string]os.FileMode{filepath.Join(home, ".lotan"): 0o700, filepath.Join(home, ".lotan", "server.token"): 0o600} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s mode = %v (%v), want %04o", p, st.Mode().Perm(), err, want)
		}
	}
	again, err := LoadOrCreateToken("~/.lotan/server.token")
	if err != nil || again != tok {
		t.Fatalf("second load = (changed=%v, %v), want the same token", again != tok, err)
	}
	if read, err := ReadToken("~/.lotan/server.token"); err != nil || read != tok {
		t.Fatalf("ReadToken = (changed=%v, %v)", read != tok, err)
	}
	entries, _ := os.ReadDir(filepath.Join(home, ".lotan"))
	if len(entries) != 1 {
		t.Fatalf("~/.lotan holds %d entries, want only the token", len(entries))
	}

	// Outside ~/.lotan a missing file is created 0600 as well.
	outside := filepath.Join(t.TempDir(), "hub.token")
	if _, err := LoadOrCreateToken(outside); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(outside); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("outside token mode = %v (%v), want 0600", st.Mode().Perm(), err)
	}
}

func TestHubTokenFileRefusesUnsafeFiles(t *testing.T) {
	home := privateHome(t)
	dir := filepath.Join(home, ".lotan")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "real.token")
	if err := os.WriteFile(target, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	cases := map[string]func() string{
		"symlink": func() string {
			p := filepath.Join(dir, "link.token")
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"group-readable": func() string {
			p := filepath.Join(dir, "group.token")
			if err := os.WriteFile(p, []byte(testToken), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o640); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"short": func() string {
			p := filepath.Join(dir, "short.token")
			if err := os.WriteFile(p, []byte("tooshort"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"outside symlink": func() string {
			p := filepath.Join(outsideDir, "link.token")
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"outside group-readable": func() string {
			p := filepath.Join(outsideDir, "group.token")
			if err := os.WriteFile(p, []byte(testToken), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		},
	}
	for name, setup := range cases {
		p := setup()
		tok, err := LoadOrCreateToken(p)
		if err == nil {
			t.Fatalf("%s: token file accepted", name)
		}
		if tok != "" || strings.Contains(err.Error(), testToken) {
			t.Fatalf("%s: error leaks the token: %v", name, err)
		}
	}
}

func TestWebhookSecretNeverAuthenticatesOtherRoutesOrGRPC(t *testing.T) {
	const defectSecret = "wh-secret-sentry-fedcba9876543210fedcba9876543210"
	alertRoute, defectRoute := "/api/v1/alerts/webhook/grafana", "/api/v1/defects/ingest/sentry-prod"
	st := openTestStore(t)
	seedRepo(t, st)
	wh := newFakeAlertWebhookHandler(map[string]string{"grafana": webhookGrafanaSecret}, nil)
	dw := newFakeDefectWebhooks(st)
	dw.add("sentry-prod", defectSecret, defects.SourceSentry, actionRepo)
	_, base := startServer(t, Options{
		ServerVersion:  "dev",
		AuthToken:      testToken,
		Store:          st,
		AlertWebhooks:  wh,
		DefectWebhooks: dw,
	})
	post := func(secret, path, body string) int {
		t.Helper()
		r := doReq(t, http.DefaultClient, http.MethodPost, base+path, body, map[string]string{
			"Authorization": "Bearer " + secret, "Content-Type": "application/json",
		})
		defer func() { _ = r.Body.Close() }()
		return r.StatusCode
	}
	ingestsOK := func() int {
		ok := 0
		for _, r := range auditRows(t, base, testToken, "action=defect.ingest") {
			if r["outcome"] == AuditOK {
				ok++
			}
		}
		return ok
	}

	if r := doReq(t, http.DefaultClient, http.MethodGet, base+alertRoute, "", map[string]string{
		"Authorization": "Bearer " + webhookGrafanaSecret,
	}); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET %s with webhook secret = %d, want 401", alertRoute, r.StatusCode)
	}

	// Each secret opens only its own route and source.
	if code := post(webhookGrafanaSecret, alertRoute, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("alert secret on its route = %d, want 200", code)
	}
	if code := post(defectSecret, defectRoute, sentryDelivery); code != http.StatusOK {
		t.Fatalf("defect secret on its route = %d, want 200", code)
	}
	alertsBefore, ingestsBefore := len(wh.recorded()), ingestsOK()
	for _, c := range []struct{ name, secret, path, body string }{
		{"alert secret", webhookGrafanaSecret, defectRoute, sentryDelivery},
		{"alert secret", webhookGrafanaSecret, "/api/v1/defects/ingest/grafana", sentryDelivery},
		{"defect secret", defectSecret, alertRoute, sampleGrafanaFiring},
		{"defect secret", defectSecret, "/api/v1/alerts/webhook/sentry-prod", sampleGrafanaFiring},
	} {
		if code := post(c.secret, c.path, c.body); code != http.StatusUnauthorized {
			t.Fatalf("%s on POST %s = %d, want 401", c.name, c.path, code)
		}
	}
	if got := len(wh.recorded()); got != alertsBefore {
		t.Fatalf("alert deliveries = %d after cross-route posts, want %d", got, alertsBefore)
	}
	if got := ingestsOK(); got != ingestsBefore {
		t.Fatalf("defect.ingest ok rows = %d after cross-route posts, want %d", got, ingestsBefore)
	}

	for _, secret := range []string{webhookGrafanaSecret, defectSecret} {
		ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+secret))
		if _, err := dial(t, base).Register(ctx, registerRequest("tevel")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("gRPC Register with webhook secret %.12s... = %v, want Unauthenticated", secret, err)
		}
	}
}

// auditFailingStore fails every audit write, as during a database outage.
type auditFailingStore struct{ hubstore.Store }

func (auditFailingStore) AppendAudit(context.Context, hubstore.AuditEntry) (hubstore.AuditEntry, error) {
	return hubstore.AuditEntry{}, errors.New("database is down")
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#The admin token remains a fallback
func TestAdminTokenSignInSurvivesAnAuditOutage(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken, Store: auditFailingStore{openTestStore(t)}})
	r := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 || r.Cookies()[0].Name != SessionCookie {
		t.Fatalf("admin-token sign-in with the audit store down = %d cookies %v, want 204 and the session cookie", r.StatusCode, r.Cookies())
	}
}

// stalledAuditStore is a store that drops packets: AppendAudit (and, with
// stallRevoke, RevokeSession) return only when their context ends.
type stalledAuditStore struct {
	hubstore.Store
	stallRevoke bool
	mu          sync.Mutex
	actors      []string
	revokes     int
}

func (s *stalledAuditStore) AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error) {
	s.mu.Lock()
	s.actors = append(s.actors, e.ActorName)
	s.mu.Unlock()
	<-ctx.Done()
	return hubstore.AuditEntry{}, ctx.Err()
}

func (s *stalledAuditStore) RevokeSession(ctx context.Context, sessionID string, now time.Time) error {
	s.mu.Lock()
	s.revokes++
	s.mu.Unlock()
	if s.stallRevoke {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Store.RevokeSession(ctx, sessionID, now)
}

func (s *stalledAuditStore) seen() (actors []string, revokes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.actors), s.revokes
}

// shortenSignInAuditTimeout sets signInAuditTimeout to d for one test.
func shortenSignInAuditTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := signInAuditTimeout
	signInAuditTimeout = d
	t.Cleanup(func() { signInAuditTimeout = prev })
}

// shortenSignInStoreTimeout sets signInStoreTimeout to d for one test.
func shortenSignInStoreTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	armSignInStoreTimeout(t, d)()
}

// armSignInStoreTimeout registers the restore of signInStoreTimeout for the
// end of the test and returns the func that sets it to d. Call it before the
// hub starts, so the restore runs after the hub has shut down, and call the
// returned func once the test's setup is done: a setup write on a loaded
// machine can outlast a short timeout, which only the stalled operation under
// test should hit.
func armSignInStoreTimeout(t *testing.T, d time.Duration) (arm func()) {
	t.Helper()
	prev := signInStoreTimeout
	t.Cleanup(func() { signInStoreTimeout = prev })
	return func() { signInStoreTimeout = d }
}

// logRecorder is a slog handler keeping the messages logged.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logRecorder) WithGroup(string) slog.Handler            { return l }
func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.msgs = append(l.msgs, r.Message)
	l.mu.Unlock()
	return nil
}

func (l *logRecorder) logged(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.msgs, func(m string) bool { return strings.Contains(m, substr) })
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#The admin token remains a fallback
func TestAdminTokenSignInDoesNotHangOnAStalledAuditWrite(t *testing.T) {
	shortenSignInAuditTimeout(t, 20*time.Millisecond)
	logs := &logRecorder{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: &stalledAuditStore{Store: openTestStore(t)}, Log: slog.New(logs)})
	// Well under the real bound, so only the shortened one can answer in time.
	client := &http.Client{Timeout: 2 * time.Second}
	r := doReq(t, client, http.MethodPost, base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if r.StatusCode != http.StatusNoContent || len(r.Cookies()) != 1 || r.Cookies()[0].Name != SessionCookie {
		t.Fatalf("admin-token sign-in with a stalled audit store = %d cookies %v, want 204 and the session cookie", r.StatusCode, r.Cookies())
	}
	if !logs.logged("audit row was not written") {
		t.Fatal("the unwritten audit row was not logged")
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
func TestSignOutWithoutOIDCLooksUpNoSessions(t *testing.T) {
	st := &sessionCountingStore{Store: openTestStore(t)}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	r := doReq(t, http.DefaultClient, http.MethodDelete, base+"/api/v1/auth/session", "",
		map[string]string{"Cookie": floodCookies(500, ""), "Origin": base})
	if r.StatusCode != http.StatusNoContent {
		t.Fatalf("sign-out = %d, want 204", r.StatusCode)
	}
	if l, rv := st.lookups.Load(), st.revokes.Load(); l != 0 || rv != 0 {
		t.Fatalf("sign-out without OIDC made %d session lookups and %d revocations, want none", l, rv)
	}
}

func TestVaultRoutesAuthMatrix(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/a", RepoName: "org/a"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/b", RepoName: "org/b"}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Vault: &fakeVaultService{}})

	mint := func(name, role string, repos []string) string {
		t.Helper()
		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken,
			jsonOf(t, map[string]any{"name": name, "role": role, "repos": repos}))
		if code != http.StatusCreated {
			t.Fatalf("mint %s = %d %v", name, code, body)
		}
		tok, _ := body["token"].(string)
		return tok
	}
	supA := mint("sup-a", RoleSupervisor, []string{"org/a"})
	wrkA := mint("wrk-a", RoleWorker, []string{"org/a"})

	routes := []struct {
		method, suffix, body string
		wantOK               int
	}{
		{http.MethodGet, "/vault/status", "", http.StatusOK},
		{http.MethodPost, "/vault/probe", `{"path":"app/x"}`, http.StatusOK},
		{http.MethodPost, "/vault/seed", `{"path":"app/x","generator":"uuid"}`, http.StatusCreated},
	}
	for _, rt := range routes {
		// RoleAdmin allowed on org/a.
		if code, resp := apiJSON(t, rt.method, base+"/api/v1/repos/org%2Fa"+rt.suffix, testToken, rt.body); code != rt.wantOK {
			t.Fatalf("admin %s %s = %d %v, want %d", rt.method, rt.suffix, code, resp, rt.wantOK)
		}
		// Scoped RoleSupervisor allowed on org/a, refused 403 on org/b.
		if code, resp := apiJSON(t, rt.method, base+"/api/v1/repos/org%2Fa"+rt.suffix, supA, rt.body); code != rt.wantOK {
			t.Fatalf("supervisor(org/a) %s %s on org/a = %d %v, want %d", rt.method, rt.suffix, code, resp, rt.wantOK)
		}
		if code, resp := apiJSON(t, rt.method, base+"/api/v1/repos/org%2Fb"+rt.suffix, supA, rt.body); code != http.StatusForbidden {
			t.Fatalf("supervisor(org/a) %s %s on org/b = %d %v, want 403", rt.method, rt.suffix, code, resp)
		}
		// RoleWorker refused 403 on all vault HTTP routes.
		if code, resp := apiJSON(t, rt.method, base+"/api/v1/repos/org%2Fa"+rt.suffix, wrkA, rt.body); code != http.StatusForbidden {
			t.Fatalf("worker %s %s on org/a = %d %v, want 403", rt.method, rt.suffix, code, resp)
		}
	}
}
