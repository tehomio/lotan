package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

func openTestStore(t *testing.T) hubstore.Store {
	t.Helper()
	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func mint(t *testing.T, st hubstore.Store, name, role string, repos ...string) string {
	t.Helper()
	raw, _, err := MintToken(context.Background(), st, name, role, repos, time.Now())
	if err != nil {
		t.Fatalf("MintToken %s: %v", name, err)
	}
	return raw
}

func withBearer(tok string) context.Context {
	return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))
}

func registerFor(repoName string) *hubpb.RegisterRequest {
	req := registerRequest("key-" + strings.ReplaceAll(repoName, "/", "-"))
	req.RepoName = repoName
	return req
}

// connectErr opens Connect with tok's credentials and returns the stream's
// first error after a hello for the given registration (nil when the hub
// holds the stream open).
func connectErr(t *testing.T, hub hubpb.HubServiceClient, tok string, reg *hubpb.RegisterResponse) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(withBearer(tok), 2*time.Second)
	defer cancel()
	stream, err := hub.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Hello{Hello: &hubpb.Hello{ClientId: reg.GetClientId(), SessionId: reg.GetSessionId()}}}
	// Send reports io.EOF once the server has already ended the stream; the
	// real status is only available from Recv, so fall through on EOF.
	if err := stream.Send(hello); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	// A refused stream ends promptly; an admitted one idles until the timeout.
	_, err = stream.Recv()
	if status.Code(err) == codes.DeadlineExceeded {
		return nil
	}
	return err
}

func TestWorkerTokenIsRestrictedToItsRepositories(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub := dial(t, base)
	scoped := mint(t, st, "w-a", "worker", "org/repo-a")
	wild := mint(t, st, "w-all", "worker", "*")

	if _, err := hub.Register(withBearer(scoped), registerFor("org/repo-b")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Register for another repo = %v, want PermissionDenied", err)
	}
	if _, err := hub.Register(withBearer(scoped), registerFor("")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Register without a repo name = %v, want PermissionDenied", err)
	}
	reg, err := hub.Register(withBearer(scoped), registerFor("ORG/repo-a"))
	if err != nil {
		t.Fatalf("Register for the authorized repo: %v", err)
	}
	if _, err := hub.Register(withBearer(wild), registerFor("org/anything")); err != nil {
		t.Fatalf("wildcard worker Register: %v", err)
	}

	// Connect re-checks the scope against the registered repository.
	if err := connectErr(t, hub, scoped, reg); err != nil {
		t.Fatalf("authorized Connect = %v", err)
	}
	regB, err := hub.Register(withBearer(testToken), registerFor("org/repo-b"))
	if err != nil {
		t.Fatal(err)
	}
	// Re-registering another repository's client identity under an
	// authorized repo name is refused and leaves its session and repository
	// intact (the Connect checks below still see it in org/repo-b); the
	// token's own client re-registers as before.
	takeover := registerFor("org/repo-b")
	takeover.RepoName = "org/repo-a"
	_, takeoverErr := hub.Register(withBearer(scoped), takeover)
	again, err := hub.Register(withBearer(scoped), registerFor("ORG/repo-a"))
	if status.Code(takeoverErr) != codes.PermissionDenied || err != nil || again.GetClientId() != reg.GetClientId() || connectErr(t, hub, testToken, regB) != nil {
		t.Fatalf("takeover Register = %v (want PermissionDenied); own re-register = %v, %v; the foreign session must survive", takeoverErr, again, err)
	}
	if err := connectErr(t, hub, scoped, regB); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Connect to another repo's session = %v, want PermissionDenied", err)
	}
	// A foreign client answers like an unknown one whatever its session, so
	// a scoped token learns nothing about clients outside its repositories.
	unknown := status.Convert(connectErr(t, hub, scoped, &hubpb.RegisterResponse{ClientId: "nobody", SessionId: "nothing"}))
	for name, r := range map[string]*hubpb.RegisterResponse{
		"live session":  regB,
		"wrong session": {ClientId: regB.GetClientId(), SessionId: "nothing"},
	} {
		got := status.Convert(connectErr(t, hub, scoped, r))
		if got.Code() != codes.PermissionDenied || got.Code() != unknown.Code() ||
			strings.ReplaceAll(got.Message(), regB.GetClientId(), "nobody") != unknown.Message() {
			t.Fatalf("Connect to a foreign client's %s = %v, want the unknown-client answer %v", name, got.Err(), unknown.Err())
		}
	}

	// Workers never reach supervisor streams.
	sc, err := hub.SupervisorConnect(withBearer(scoped))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("worker SupervisorConnect = %v, want PermissionDenied", err)
	}
}

func TestStrictWorkerAuthRefusesTheAdminTokenFileForWorkers(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, StrictWorkerAuth: true})
	hub := dial(t, base)
	worker := mint(t, st, "w", "worker", "org/repo-a")

	if _, err := hub.Register(withBearer(testToken), registerFor("org/repo-a")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("admin token Register = %v, want PermissionDenied", err)
	}
	reg, err := hub.Register(withBearer(worker), registerFor("org/repo-a"))
	if err != nil {
		t.Fatalf("worker token Register = %v", err)
	}
	if err := connectErr(t, hub, testToken, reg); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("admin token Connect = %v, want PermissionDenied", err)
	}
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/hub", "", map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusOK {
		t.Fatalf("admin token on HTTP = %d, want 200", r.StatusCode)
	}
}

func TestWorkerTokensAreForbiddenOnHTTPAPI(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	worker := mint(t, st, "w", "worker", "*")
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/tokens", "", map[string]string{"Authorization": "Bearer " + worker}); r.StatusCode != http.StatusForbidden {
		t.Errorf("worker token on HTTP = %d, want 403", r.StatusCode)
	}
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/tokens", "", map[string]string{"Authorization": "Bearer nope"}); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("unknown token = %d, want 401", r.StatusCode)
	}
	// An admin-role hub token is an operator credential on HTTP.
	admin := mint(t, st, "ops", "admin")
	if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/tokens", "", map[string]string{"Authorization": "Bearer " + admin}); r.StatusCode != http.StatusOK {
		t.Errorf("admin-role token on HTTP = %d, want 200", r.StatusCode)
	}
}

func apiJSON(t *testing.T, method, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// listOf is the array of objects at key of a decoded body.
func listOf(body map[string]any, key string) []map[string]any {
	raw, _ := body[key].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		m, _ := e.(map[string]any)
		out = append(out, m)
	}
	return out
}

func TestTokenAdminAPIMintsListsAndRevokes(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub := dial(t, base)

	code, minted := apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken, `{"name":"w1","repos":["org/repo-a"]}`)
	raw, _ := minted["token"].(string)
	id, _ := minted["tokenId"].(string)
	if code != http.StatusCreated || len(raw) != 64 || id == "" {
		t.Fatalf("mint = %d %v, want 201 with a 64-hex token and id", code, minted)
	}
	if code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken, `{"name":"w1","repos":["org/repo-a"]}`); code != http.StatusConflict {
		t.Fatalf("duplicate mint = %d, want 409", code)
	}
	if code, _ = apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken, `{"name":"w2","repos":["bad"]}`); code != http.StatusBadRequest {
		t.Fatalf("invalid scope = %d, want 400", code)
	}

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/api/v1/tokens", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listed), `"name":"w1"`) || strings.Contains(string(listed), raw) || strings.Contains(string(listed), hubstore.HashToken(raw)) {
		t.Fatalf("list = %s, want w1 without the secret or its hash", listed)
	}

	if _, err := hub.Register(withBearer(raw), registerFor("org/repo-a")); err != nil {
		t.Fatalf("minted token Register: %v", err)
	}
	if code, _ = apiJSON(t, http.MethodDelete, base+"/api/v1/tokens/"+id, testToken, ""); code != http.StatusNoContent {
		t.Fatalf("revoke = %d, want 204", code)
	}
	if _, err := hub.Register(withBearer(raw), registerFor("org/repo-a")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked token Register = %v, want Unauthenticated", err)
	}
	if code, _ = apiJSON(t, http.MethodDelete, base+"/api/v1/tokens/nope", testToken, ""); code != http.StatusNotFound {
		t.Fatalf("revoke unknown = %d, want 404", code)
	}
}

func TestTokenAPIWithoutAStoreIsUnavailable(t *testing.T) {
	_, base := startServer(t, Options{AuthToken: testToken})
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/tokens", testToken, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("GET tokens without a store = %d, want 503", code)
	}
}

func writeAuthConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	real := filepath.Join(dir, "..data")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "auth.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// k3s mounts a Secret as a symlink into a ..data directory.
	link := filepath.Join(dir, "auth.toml")
	if err := os.Symlink(filepath.Join("..data", "auth.toml"), link); err != nil {
		t.Fatal(err)
	}
	return link
}

func TestAuthConfigSyncIsDeclarative(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub := dial(t, base)
	ctx := context.Background()

	const envSecret = "env-secret-0123456789abcdef0123456789abcdef"
	env := func(k string) string {
		if k == "WORKER_B_TOKEN" {
			return envSecret
		}
		return ""
	}

	cfg := writeAuthConfig(t, `
[[workers]]
name = "a"
repos = ["org/repo-a"]
token_hash = "`+hubstore.HashToken("raw-a-secret-0123456789abcdef0123456789")+`"

[[workers]]
name = "b"
repos = ["org/repo-b"]
token_env = "WORKER_B_TOKEN"
`)
	if n, err := SyncAuthConfig(ctx, st, cfg, env, time.Now()); err != nil || n != 2 {
		t.Fatalf("SyncAuthConfig = %d, %v", n, err)
	}
	if _, err := hub.Register(withBearer(envSecret), registerFor("org/repo-b")); err != nil {
		t.Fatalf("token_env worker Register: %v", err)
	}
	if _, err := hub.Register(withBearer("raw-a-secret-0123456789abcdef0123456789"), registerFor("org/repo-a")); err != nil {
		t.Fatalf("token_hash worker Register: %v", err)
	}

	// No --auth-config at all revokes every config token.
	if n, err := SyncAuthConfig(ctx, st, "", env, time.Now()); err != nil || n != 0 {
		t.Fatalf("empty sync = %d, %v", n, err)
	}
	if _, err := hub.Register(withBearer("raw-a-secret-0123456789abcdef0123456789"), registerFor("org/repo-a")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("config worker after empty sync = %v, want Unauthenticated", err)
	}
}

func TestAuthConfigRejectsInvalidEntries(t *testing.T) {
	good := strings.Repeat("a", 64)
	env := func(string) string { return "short" }
	for name, body := range map[string]string{
		"both secrets":   `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"` + "\n" + `token_env="X"`,
		"no secret":      `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]`,
		"short env":      `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_env="X"`,
		"bad hash":       `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="zz"`,
		"no repos":       `[[workers]]` + "\n" + `name="w"` + "\n" + `token_hash="` + good + `"`,
		"admin role":     `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"` + "\n" + `role="admin"`,
		"unknown key":    `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"` + "\n" + `bogus="x"`,
		"duplicate name": `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"` + "\n" + `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"`,
	} {
		path := filepath.Join(t.TempDir(), "auth.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadAuthConfig(path, env); err == nil {
			t.Errorf("%s: LoadAuthConfig accepted an invalid config", name)
		}
	}
	if _, err := LoadAuthConfig(filepath.Join(t.TempDir(), "missing.toml"), nil); err == nil {
		t.Error("a missing auth config must fail startup")
	}
}

func TestAuthConfigDeclaresSupervisorTokens(t *testing.T) {
	st := openTestStore(t)
	cfg := writeAuthConfig(t, `
[[workers]]
name = "sup"
role = "supervisor"
repos = ["org/repo-a"]
token_hash = "`+hubstore.HashToken("raw-sup-secret-0123456789abcdef0123456789")+`"
`)
	if _, err := SyncAuthConfig(context.Background(), st, cfg, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	tok, err := st.LookupTokenByHash(context.Background(), hubstore.HashToken("raw-sup-secret-0123456789abcdef0123456789"))
	if err != nil || tok.Role != RoleSupervisor || tok.Source != hubstore.SourceConfig {
		t.Fatalf("config supervisor token = %+v, %v", tok, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Dedicated `RoleSupervisor` authentication and durable action audit
func TestSupervisorTokenOnGRPC(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub := dial(t, base)
	sup := mint(t, st, "sup", RoleSupervisor, "org/repo-a")

	// SupervisorConnect admits it: the stream idles after a hello.
	ctx, cancel := context.WithTimeout(withBearer(sup), time.Second)
	defer cancel()
	sc, err := hub.SupervisorConnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: &hubpb.SupervisorHello{SupervisorId: "s1"}}}
	if err := sc.Send(hello); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Recv(); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("supervisor SupervisorConnect = %v, want an open stream", err)
	}

	// Worker RPCs and the rest of the API stay closed to it.
	if _, err := hub.Register(withBearer(sup), registerFor("org/repo-a")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("supervisor Register = %v, want PermissionDenied", err)
	}
	reg, err := hub.Register(withBearer(testToken), registerFor("org/repo-a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := connectErr(t, hub, sup, reg); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("supervisor Connect = %v, want PermissionDenied", err)
	}
	if _, err := hub.PaneDigest(withBearer(sup), &hubpb.PaneDigestRequest{ClientId: reg.GetClientId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("supervisor PaneDigest = %v, want PermissionDenied", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Dedicated `RoleSupervisor` authentication and durable action audit
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Scoped `RoleSupervisor` discovery and read-only bead inspection
func TestSupervisorTokenOnHTTPIsRoleAndRepoScoped(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	for _, r := range []hubstore.Repo{{HubRepoID: "org/repo-a", RepoName: "org/repo-a"}, {HubRepoID: "org/repo-b", RepoName: "org/repo-b"}} {
		if err := st.UpsertRepo(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub := dial(t, base)
	regA, err := hub.Register(withBearer(testToken), registerFor("org/repo-a"))
	if err != nil {
		t.Fatal(err)
	}
	regB, err := hub.Register(withBearer(testToken), registerFor("org/repo-b"))
	if err != nil {
		t.Fatal(err)
	}
	scoped := mint(t, st, "sup-a", RoleSupervisor, "org/repo-a")
	wild := mint(t, st, "sup-all", RoleSupervisor, "*")

	for _, tc := range []struct {
		name, method, path, tok string
		want                    int
	}{
		{"wildcard lists repos", "GET", "/api/v1/repos", wild, http.StatusOK},
		{"wildcard reads any repo", "GET", "/api/v1/repos/org%2Frepo-b/drains", wild, http.StatusOK},
		{"scoped reads its repo", "GET", "/api/v1/repos/org%2Frepo-a/drains", scoped, http.StatusOK},
		{"scoped refused another repo", "GET", "/api/v1/repos/org%2Frepo-b/drains", scoped, http.StatusForbidden},
		{"scoped refused an unknown repo", "GET", "/api/v1/repos/nope/drains", scoped, http.StatusForbidden},
		{"scoped repo list is filtered", "GET", "/api/v1/repos", scoped, http.StatusOK},
		{"scoped client list is filtered", "GET", "/api/v1/clients", scoped, http.StatusOK},
		{"scoped refused an unknown client", "POST", "/api/v1/clients/ghost/clear-exhausted", scoped, http.StatusForbidden},
		{"scoped refused another repo's client", "GET", "/api/v1/clients/" + regB.GetClientId() + "/state", scoped, http.StatusForbidden},
		{"scoped lease list is filtered", "GET", "/api/v1/leases", scoped, http.StatusOK},
		{"scoped audit list is filtered", "GET", "/api/v1/audit", scoped, http.StatusOK},
		{"scoped approval list is filtered", "GET", "/api/v1/approvals", scoped, http.StatusOK},
		{"scoped supervisor list is filtered", "GET", "/api/v1/supervisors", scoped, http.StatusOK},
		{"scoped audit list for another repo", "GET", "/api/v1/audit?hub_repo_id=org%2Frepo-b", scoped, http.StatusForbidden},
		{"scoped lease list for its repo", "GET", "/api/v1/leases?hub_repo_id=org%2Frepo-a", scoped, http.StatusOK},
		{"scoped lease list for another repo", "GET", "/api/v1/leases?hub_repo_id=org%2Frepo-b", scoped, http.StatusForbidden},
		{"encoded slash hides a human-only route", "POST", "/api/v1/approvals/a1%2Ffoo/decide", wild, http.StatusForbidden},
		{"scoped release-train open on its own repo", "POST", "/api/v1/repos/org%2Frepo-a/release-train/open", scoped, http.StatusForbidden},
		{"trailing slash fails closed", "GET", "/api/v1/repos/", wild, http.StatusForbidden},
		{"double slash fails closed", "GET", "/api/v1/clients//" + regA.GetClientId() + "/state", wild, http.StatusForbidden},
		{"token admin list", "GET", "/api/v1/tokens", wild, http.StatusForbidden},
		{"token mint", "POST", "/api/v1/tokens", wild, http.StatusForbidden},
		{"token revoke", "DELETE", "/api/v1/tokens/x", wild, http.StatusForbidden},
		{"client forget", "DELETE", "/api/v1/clients/c1", wild, http.StatusForbidden},
		{"approval decide", "POST", "/api/v1/approvals/a1/decide", wild, http.StatusForbidden},
		{"release-train open", "POST", "/api/v1/repos/org%2Frepo-a/release-train/open", wild, http.StatusForbidden},
		{"release-train holds", "POST", "/api/v1/repos/org%2Frepo-a/release-train/holds", wild, http.StatusForbidden},
		{"off-allowlist hub route", "GET", "/api/v1/hub", wild, http.StatusForbidden},
		{"admin token admin list", "GET", "/api/v1/tokens", testToken, http.StatusOK},
	} {
		if code, _ := apiJSON(t, tc.method, base+tc.path, tc.tok, ""); code != tc.want {
			t.Errorf("%s: %s %s = %d, want %d", tc.name, tc.method, tc.path, code, tc.want)
		}
	}
	// Discovery lists only the scoped token's repository and its clients.
	if _, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos", scoped, ""); len(listOf(body, "repos")) != 1 ||
		listOf(body, "repos")[0]["hubRepoId"] != "org/repo-a" {
		t.Errorf("scoped GET /repos = %v, want org/repo-a only", body)
	}
	if _, body := apiJSON(t, http.MethodGet, base+"/api/v1/clients", scoped, ""); len(listOf(body, "clients")) != 1 ||
		listOf(body, "clients")[0]["clientId"] != regA.GetClientId() {
		t.Errorf("scoped GET /clients = %v, want the org/repo-a client only", body)
	}
	if _, body := apiJSON(t, http.MethodGet, base+"/api/v1/clients", wild, ""); len(listOf(body, "clients")) != 2 {
		t.Errorf("wildcard GET /clients = %v, want both clients", body)
	}
	// Every supervisor refusal above that names a token, repo or human-only
	// route is audited as denied.
	for _, want := range []struct{ target, repo string }{
		{"GET /api/v1/tokens", ""},
		{"GET /api/v1/repos/org%2Frepo-b/drains", "org/repo-b"},
		{"POST /api/v1/repos/org%2Frepo-a/release-train/open", "org/repo-a"},
	} {
		rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "api.request"})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range rows {
			if e.Target == want.target && e.HubRepoID == want.repo && e.Outcome == hubstore.AuditDenied && e.ActorRole == RoleSupervisor {
				found = true
			}
		}
		if !found {
			t.Errorf("no denied supervisor audit row for %s (repo %q) in %+v", want.target, want.repo, rows)
		}
	}
	// Admitted to its own repo's client: the client has no live connection, so
	// the handler answers with its own non-403 status.
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/clients/"+regA.GetClientId()+"/state", scoped, ""); code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Errorf("scoped supervisor on its own repo's client = %d, want it admitted", code)
	}
}

func TestSupervisorLeaseAbortIsScopedByTheLeasesRepo(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tracker := beads.NewFake()
	trackers := func(hubstore.Repo) (beads.Client, error) { return tracker, nil }
	d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: trackers, Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	leases := map[string]string{}
	for _, id := range []string{"repo-a", "repo-b"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: "org/" + id}); err != nil {
			t.Fatal(err)
		}
		l, err := st.CreateLease(ctx, hubstore.NewLease{HubRepoID: id, BeadID: "b1", WorkerClientID: "w1", Now: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		leases[id] = l.LeaseID
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Dispatcher: d, Trackers: trackers})
	scoped := mint(t, st, "sup-a", RoleSupervisor, "org/repo-a")

	// The query parameter never narrows an item route: repo-b's lease stays
	// refused even when the caller names its own repo.
	for _, q := range []string{"", "?hub_repo_id=repo-a"} {
		if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/leases/"+leases["repo-b"]+"/abort"+q, scoped, ""); code != http.StatusForbidden {
			t.Errorf("abort of another repo's lease%s = %d, want 403", q, code)
		}
	}
	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/leases/nope/abort", scoped, ""); code != http.StatusForbidden {
		t.Errorf("abort of an unknown lease = %d, want 403", code)
	}
	if l, err := st.GetLease(ctx, leases["repo-b"]); err != nil || l.State != hubstore.LeasePendingAck {
		t.Fatalf("repo-b lease = %+v, %v, want untouched", l, err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/leases/"+leases["repo-a"]+"/abort", scoped, ""); code != http.StatusOK {
		t.Fatalf("abort of its own repo's lease = %d %v, want 200", code, body)
	}
	// The bead's lease_abort budget (1 per 24h) is now spent: a re-leased b1
	// is refused to the supervisor, and only an admin override aborts it.
	again, err := st.CreateLease(ctx, hubstore.NewLease{HubRepoID: "repo-a", BeadID: "b1", WorkerClientID: "w1", Now: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	abortURL := base + "/api/v1/leases/" + again.LeaseID + "/abort"
	if code, body := apiJSON(t, http.MethodPost, abortURL, scoped, `{"reason":"again"}`); code != http.StatusConflict || body["error"] != "budget-exceeded" {
		t.Fatalf("second abort of b1 = %d %v, want 409 budget-exceeded", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, abortURL, scoped, `{"override":true}`); code != http.StatusForbidden {
		t.Fatalf("supervisor override = %d, want 403", code)
	}
	if code, body := apiJSON(t, http.MethodPost, abortURL, testToken, `{"override":true}`); code != http.StatusOK {
		t.Fatalf("admin override = %d %v, want 200", code, body)
	}
}

// @spec-drift-reviewed: lotan-tkyh
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Every audited action names its actor
func TestMintTokenRejectsReservedActorWithInvisibleChars(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

	for _, name := range []string{
		"lotan-server\u200b",
		"\ufeffadmin-token-file",
		"hubsupervisor\u200d",
		"lotan-server\ufe0f",
		"lotan-server\U000e0100",
		"lotan-server\u034f",
		"lotan-server\u180b",
		"lotan-server\u3164",
		"lotan-server\uffa0",
		"lotan-server\u115f",
		"lotan-server\u2800",
		"worker\ufe0f",
		"ｄａｓｈｂｏａｒｄ",
		"worker\x1b",
		"oidc:lotan-server",
		"OIDC:ada",
		"ｏｉｄｃ：ada",
	} {
		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken,
			`{"name":`+strconv.Quote(name)+`,"role":"supervisor","repos":["*"]}`)
		if code != http.StatusBadRequest {
			t.Fatalf("POST /api/v1/tokens name=%q = %d %v, want 400", name, code, body)
		}
		if _, _, err := MintToken(context.Background(), st, name, RoleSupervisor, []string{"*"}, time.Now()); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("MintToken(%q) err = %v, want ErrInvalidToken", name, err)
		}
	}

	toks, err := st.ListTokens(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 0 {
		t.Fatalf("refused names stored %d tokens, want 0", len(toks))
	}

	for _, name := range []string{
		"lotan-server\u200b",
		"lotan-server\ufe0f",
		"lotan-server\u2800",
		"build\u200bbot",
		"ｄａｓｈｂｏａｒｄ",
		"oidc:ada",
	} {
		cfg := writeAuthConfig(t, `
[[workers]]
name = `+strconv.Quote(name)+`
role = "supervisor"
repos = ["org/repo-a"]
token_hash = "`+hubstore.HashToken("raw-secret-0123456789abcdef0123456789abcdef")+`"
`)
		if _, err := LoadAuthConfig(cfg, nil); err == nil {
			t.Fatalf("LoadAuthConfig accepted reserved actor name %q with invisible character", name)
		}
	}
}
