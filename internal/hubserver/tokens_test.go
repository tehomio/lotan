package hubserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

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
	if err := stream.Send(hello); err != nil {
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
	if err := connectErr(t, hub, scoped, regB); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Connect to another repo's session = %v, want PermissionDenied", err)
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
	for _, strict := range []bool{false, true} {
		st := openTestStore(t)
		_, base := startServer(t, Options{AuthToken: testToken, Store: st, StrictWorkerAuth: strict})
		hub := dial(t, base)
		worker := mint(t, st, "w", "worker", "org/repo-a")

		_, err := hub.Register(withBearer(testToken), registerFor("org/repo-a"))
		if strict && status.Code(err) != codes.PermissionDenied {
			t.Fatalf("strict: admin token Register = %v, want PermissionDenied", err)
		}
		if !strict && err != nil {
			t.Fatalf("legacy: admin token Register = %v, want success", err)
		}
		if _, err := hub.Register(withBearer(worker), registerFor("org/repo-a")); err != nil {
			t.Fatalf("strict=%v: worker token Register = %v", strict, err)
		}
		if r := doReq(t, http.DefaultClient, http.MethodGet, base+"/api/v1/hub", "", map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusOK {
			t.Fatalf("strict=%v: admin token on HTTP = %d, want 200", strict, r.StatusCode)
		}
	}
}

func TestWorkerTokensAreForbiddenOnHTTPAPI(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	worker := mint(t, st, "w", "worker", "*")
	auth := map[string]string{"Authorization": "Bearer " + worker}
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},
		{http.MethodGet, "/api/v1/hub"},
		{http.MethodPost, "/api/v1/repos/r1/drains"},
	} {
		if r := doReq(t, http.DefaultClient, route.method, base+route.path, "{}", auth); r.StatusCode != http.StatusForbidden {
			t.Errorf("worker token %s %s = %d, want 403", route.method, route.path, r.StatusCode)
		}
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
	dbTok := mint(t, st, "from-db", "worker", "org/db")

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
	for range 2 { // idempotent
		if n, err := SyncAuthConfig(ctx, st, cfg, env, time.Now()); err != nil || n != 2 {
			t.Fatalf("SyncAuthConfig = %d, %v", n, err)
		}
	}
	if _, err := hub.Register(withBearer(envSecret), registerFor("org/repo-b")); err != nil {
		t.Fatalf("token_env worker Register: %v", err)
	}
	if _, err := hub.Register(withBearer(envSecret), registerFor("org/repo-a")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("token_env worker for another repo = %v, want PermissionDenied", err)
	}
	if _, err := hub.Register(withBearer("raw-a-secret-0123456789abcdef0123456789"), registerFor("org/repo-a")); err != nil {
		t.Fatalf("token_hash worker Register: %v", err)
	}

	// Dropping "b" revokes it; db tokens are untouched.
	cfg = writeAuthConfig(t, `
[[workers]]
name = "a"
repos = ["org/repo-a"]
token_hash = "`+hubstore.HashToken("raw-a-secret-0123456789abcdef0123456789")+`"
`)
	if _, err := SyncAuthConfig(ctx, st, cfg, env, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Register(withBearer(envSecret), registerFor("org/repo-b")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("removed config worker = %v, want Unauthenticated", err)
	}
	if _, err := hub.Register(withBearer(dbTok), registerFor("org/db")); err != nil {
		t.Fatalf("db token after sync: %v", err)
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
		"unknown key":    `[[workers]]` + "\n" + `name="w"` + "\n" + `repos=["o/r"]` + "\n" + `token_hash="` + good + `"` + "\n" + `role="admin"`,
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
