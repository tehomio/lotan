package hubforge

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	keyOnce sync.Once
	keyA    *rsa.PrivateKey
	keyB    *rsa.PrivateKey
)

// testKeys are two distinct 2048-bit RSA keys, generated once.
func testKeys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if keyA, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if keyB, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return keyA, keyB
}

func pkcs1PEM(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func pkcs8PEM(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClock() *clock { return &clock{t: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)} }

// mintCall is what the fake GitHub saw on one installation-token request.
type mintCall struct {
	auth string
	body string
	path string
}

// fakeMint is a fake GitHub that answers installation token mints. token(n)
// names the token for the n-th mint (1-based); status(n) its HTTP status.
type fakeMint struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []mintCall
	ttl    time.Duration
	clk    *clock
	token  func(n int) string
	status func(n int) int
}

func newFakeMint(t *testing.T, clk *clock) *fakeMint {
	t.Helper()
	f := &fakeMint{clk: clk, ttl: time.Hour}
	f.token = func(n int) string { return "ghs_" + strings.Repeat("a", 30) + string(rune('0'+n)) }
	f.status = func(int) int { return http.StatusCreated }
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, mintCall{auth: r.Header.Get("Authorization"), body: string(body), path: r.Method + " " + r.URL.Path})
		n := len(f.calls)
		f.mu.Unlock()
		if st := f.status(n); st != http.StatusCreated {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"message":"Bad credentials `+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+`"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token": f.token(n), "expires_at": f.clk.Now().Add(f.ttl).Format(time.RFC3339),
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMint) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeMint) call(i int) mintCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func newApp(t *testing.T, f *fakeMint, clk *clock, keyFile string, repos ...string) *AppTokenSource {
	t.Helper()
	app, err := NewAppTokenSource(AppTokenSourceConfig{
		AppID: 123, InstallationID: 42, PrivateKeyFile: keyFile, Repositories: repos,
		APIURL: f.srv.URL, HTTPClient: f.srv.Client(), Now: clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

type jwtParts struct {
	header map[string]string
	claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
}

// verifyJWT checks the compact JWT's RS256 signature against pub and returns
// its decoded header and claims.
func verifyJWT(t *testing.T, bearer string, pub *rsa.PublicKey) jwtParts {
	t.Helper()
	tok := strings.TrimPrefix(bearer, "Bearer ")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT %q does not have three parts", tok)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("JWT signature does not verify: %v", err)
	}
	var out jwtParts
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(hb, &out.header); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cb, &out.claims); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAppTokenSourceSignsRS256JWTAndMintsScopedInstallationToken(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	app := newApp(t, f, clk, keyFile, "lotan", "tevel")

	tok, err := app.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok != f.token(1) {
		t.Fatalf("Token = %q, want the minted installation token", tok)
	}
	c := f.call(0)
	if c.path != "POST /app/installations/42/access_tokens" {
		t.Errorf("mint request = %q", c.path)
	}
	if c.body != `{"repositories":["lotan","tevel"]}` {
		t.Errorf("mint body = %s", c.body)
	}
	j := verifyJWT(t, c.auth, &a.PublicKey)
	if j.header["alg"] != "RS256" || j.header["typ"] != "JWT" {
		t.Errorf("JWT header = %v", j.header)
	}
	if j.claims.Iss != "123" {
		t.Errorf("iss = %q, want the app id", j.claims.Iss)
	}
	if want := clk.Now().Add(-60 * time.Second).Unix(); j.claims.Iat != want {
		t.Errorf("iat = %d, want now-60s (%d)", j.claims.Iat, want)
	}
	if want := clk.Now().Add(540 * time.Second).Unix(); j.claims.Exp != want {
		t.Errorf("exp = %d, want now+540s (%d)", j.claims.Exp, want)
	}
}

func TestAppTokenSourceWithoutAllowlistMintsUnscopedToken(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	if _, err := newApp(t, f, clk, keyFile).Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.call(0).body; got != `{}` {
		t.Errorf("mint body = %s, want {}", got)
	}
}

func TestAppTokenSourceCachesUntilFiveMinutesBeforeExpiry(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk) // each token lives one hour
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	app := newApp(t, f, clk, keyFile)
	ctx := context.Background()

	first, err := app.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(54 * time.Minute) // 6m left: still cached
	if again, _ := app.Token(ctx); again != first || f.count() != 1 {
		t.Fatalf("a token with 6m left was re-minted (%d mints)", f.count())
	}
	clk.Advance(2 * time.Minute) // 4m left: refresh
	second, err := app.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second == first || f.count() != 2 {
		t.Fatalf("a token with 4m left was not refreshed (%d mints, same=%v)", f.count(), second == first)
	}
}

func TestAppTokenSourceInvalidateDropsOnlyTheStaleToken(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	app := newApp(t, f, clk, keyFile)
	ctx := context.Background()

	first, _ := app.Token(ctx)
	app.Invalidate("some-other-token")
	if again, _ := app.Token(ctx); again != first || f.count() != 1 {
		t.Fatal("Invalidate of a token that is not cached dropped the cache")
	}
	app.Invalidate(first)
	second, _ := app.Token(ctx)
	if second == first || f.count() != 2 {
		t.Fatal("Invalidate of the cached token did not force a re-mint")
	}
}

func TestAppTokenSourceRereadsRotatedKeyThroughSymlink(t *testing.T) {
	a, b := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "key-a.pem"), pkcs1PEM(a))
	writeFile(t, filepath.Join(dir, "key-b.pem"), pkcs8PEM(t, b))
	link := filepath.Join(dir, "private-key.pem")
	if err := os.Symlink("key-a.pem", link); err != nil {
		t.Fatal(err)
	}
	app := newApp(t, f, clk, link)
	ctx := context.Background()

	if _, err := app.Token(ctx); err != nil {
		t.Fatal(err)
	}
	verifyJWT(t, f.call(0).auth, &a.PublicKey)

	// A Kubernetes Secret rotation swaps the link target.
	tmp := filepath.Join(dir, "swap")
	if err := os.Symlink("key-b.pem", tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
	clk.Advance(2 * time.Hour)
	if _, err := app.Token(ctx); err != nil {
		t.Fatal(err)
	}
	verifyJWT(t, f.call(1).auth, &b.PublicKey) // PKCS#8 key, read fresh
}

func TestAppTokenSourceRefusesUnusableKeys(t *testing.T) {
	a, _ := testKeys(t)
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"1024-bit PKCS#1", pkcs1PEM(small), "1024-bit"},
		{"1024-bit PKCS#8", pkcs8PEM(t, small), "1024-bit"},
		{"ECDSA PKCS#8", pkcs8PEM(t, ecKey), "non-RSA"},
		{"EC PRIVATE KEY", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER}), "RSA private key"},
		{"no PEM", []byte("not a key"), "no PEM block"},
		{"truncated key", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(a)[:200]}), "unparseable PKCS#1"},
		{"oversized file", append(pkcs1PEM(a), make([]byte, 70<<10)...), "larger than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newClock()
			f := newFakeMint(t, clk)
			keyFile := filepath.Join(t.TempDir(), "key.pem")
			writeFile(t, keyFile, tc.data)
			_, err := newApp(t, f, clk, keyFile).Token(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.want)
			}
			if f.count() != 0 {
				t.Error("a request was made with an unusable key")
			}
			if strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString(a.D.Bytes())[:20]) {
				t.Errorf("error leaks key material: %v", err)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		clk := newClock()
		f := newFakeMint(t, clk)
		_, err := newApp(t, f, clk, filepath.Join(t.TempDir(), "nope.pem")).Token(context.Background())
		if err == nil {
			t.Fatal("a missing key file minted a token")
		}
	})
}

func TestAppTokenSourceMintErrorsNeverEchoTheJWT(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	f.status = func(int) int { return http.StatusUnauthorized }
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))

	_, err := newApp(t, f, clk, keyFile).Token(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Fatalf("err = %v, want a 401 *APIError", err)
	}
	jwt := strings.TrimPrefix(f.call(0).auth, "Bearer ")
	if strings.Contains(err.Error(), jwt) || strings.Contains(err.Error(), "eyJ") {
		t.Errorf("error echoes the JWT the fake server reflected: %v", err)
	}
}

func TestAppTokenSourceMintHonorsContextCancellation(t *testing.T) {
	a, _ := testKeys(t)
	clk := newClock()
	f := newFakeMint(t, clk)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	writeFile(t, keyFile, pkcs1PEM(a))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newApp(t, f, clk, keyFile).Token(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFileTokenSourceRereadsRotatedSecretOnEveryCall(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "v1"), []byte("  tok-one\n"))
	writeFile(t, filepath.Join(dir, "v2"), []byte("tok-two"))
	link := filepath.Join(dir, "token")
	if err := os.Symlink("v1", link); err != nil {
		t.Fatal(err)
	}
	src := FileTokenSource{Path: link}
	ctx := context.Background()

	if tok, err := src.Token(ctx); err != nil || tok != "tok-one" {
		t.Fatalf("Token = %q, %v; want the trimmed first token", tok, err)
	}
	swap := filepath.Join(dir, "swap")
	if err := os.Symlink("v2", swap); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(swap, link); err != nil {
		t.Fatal(err)
	}
	if tok, err := src.Token(ctx); err != nil || tok != "tok-two" {
		t.Fatalf("Token after rotation = %q, %v; want tok-two", tok, err)
	}
}

func TestFileTokenSourceRefusesBadFilesWithoutEchoingContents(t *testing.T) {
	dir := t.TempDir()
	secret := "ghp_" + strings.Repeat("S", 30)
	for name, data := range map[string]string{
		"empty":     "  \n",
		"oversized": secret + strings.Repeat("x", 5000),
		"multiline": secret + "\nsecond-line",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, name)
			writeFile(t, p, []byte(data))
			tok, err := FileTokenSource{Path: p}.Token(context.Background())
			if err == nil || tok != "" {
				t.Fatalf("Token = %q, %v; want an error", tok, err)
			}
			if strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "second-line") {
				t.Errorf("error echoes file contents: %v", err)
			}
		})
	}
	if _, err := (FileTokenSource{Path: filepath.Join(dir, "missing")}).Token(context.Background()); err == nil {
		t.Error("a missing token file yielded a token")
	}
}

func TestEnvTokenSourceReadsTheVariableOnEveryCall(t *testing.T) {
	const name = "HUBFORGE_TEST_TOKEN"
	src := EnvTokenSource{Name: name}
	ctx := context.Background()
	if _, err := src.Token(ctx); err == nil {
		t.Fatal("an unset variable yielded a token")
	}
	t.Setenv(name, " first \n")
	if tok, err := src.Token(ctx); err != nil || tok != "first" {
		t.Fatalf("Token = %q, %v", tok, err)
	}
	t.Setenv(name, "second")
	if tok, _ := src.Token(ctx); tok != "second" {
		t.Fatalf("Token after change = %q; the variable is not re-read", tok)
	}
	t.Setenv(name, "")
	if _, err := src.Token(ctx); err == nil {
		t.Fatal("an empty variable yielded a token")
	}
}

func TestScrubTextRemovesCredentialsAndControlSequences(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiIxIn0.c2ln"
	exact := "opaque-secret-value"
	in := strings.Join([]string{
		"token ghp_" + strings.Repeat("A", 25),
		"github_pat_" + strings.Repeat("B", 30),
		"Authorization: Bearer " + exact,
		"Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+exact)),
		jwt,
		"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\n-----END PRIVATE KEY-----",
		"\x1b[31mred\x1b[0m",
		"exact " + exact,
	}, " | ")
	out := scrubText(in, exact)
	for _, leak := range []string{"ghp_", "github_pat_", exact, jwt, "MIIEvQ", "\x1b", "x-access-token"} {
		if strings.Contains(out, leak) {
			t.Errorf("scrubbed text still holds %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, "red") {
		t.Errorf("scrubbing removed ordinary text: %s", out)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	dir := t.TempDir()
	app := Config{AppID: 1, InstallationID: 2, PrivateKeyFile: filepath.Join(dir, "k.pem")}
	with := func(c Config, mod func(*Config)) Config { mod(&c); return c }
	for _, tc := range []struct {
		name string
		cfg  Config
		want string // substring of the error; "" means valid
	}{
		{"app mode", app, ""},
		{"token file mode", Config{TokenFile: filepath.Join(dir, "t")}, ""},
		{"token env mode", Config{TokenEnv: "GH_TOKEN"}, ""},
		{"no credential", Config{Host: "github.com"}, "no credential mode"},
		{"app and token file", with(app, func(c *Config) { c.TokenFile = "/t" }), "mutually exclusive"},
		{"app and token env", with(app, func(c *Config) { c.TokenEnv = "X" }), "mutually exclusive"},
		{"token file and env", Config{TokenFile: "/t", TokenEnv: "X"}, "mutually exclusive"},
		{"app missing key", Config{AppID: 1, InstallationID: 2}, "private_key_file"},
		{"app missing installation", Config{AppID: 1, PrivateKeyFile: "/k"}, "installation_id"},
		{"repositories without app", Config{Repositories: []string{"lotan"}}, "app_id"},
		{"bad token env", Config{TokenEnv: "1BAD"}, "token_env"},
		{"bad host scheme", Config{TokenEnv: "X", Host: "https://github.com"}, "host"},
		{"bad host path", Config{TokenEnv: "X", Host: "a.com/x"}, "host"},
		{"bad host userinfo", Config{TokenEnv: "X", Host: "u@a.com"}, "host"},
		{"ghes host with port", Config{TokenEnv: "X", Host: "ghe.example.com:8443"}, ""},
		{"http api_url remote", Config{TokenEnv: "X", APIURL: "http://ghe.example.com/api/v3"}, "api_url"},
		{"api_url userinfo", Config{TokenEnv: "X", APIURL: "https://u:p@ghe.example.com"}, "api_url"},
		{"api_url loopback http", Config{TokenEnv: "X", APIURL: "http://127.0.0.1:1234"}, ""},
		{"api_url query", Config{TokenEnv: "X", APIURL: "https://ghe.example.com/api/v3?x=1"}, "query"},
		{"negative timeout", Config{TokenEnv: "X", Timeout: -time.Second}, "timeout"},
		{"control char in path", Config{TokenFile: "/t\x07"}, "control"},
		{"repo with slash x2", with(app, func(c *Config) { c.Repositories = []string{"a/b/c"} }), "repositories"},
		{"repo leading dash", with(app, func(c *Config) { c.Repositories = []string{"-x"} }), "repositories"},
		{"repo space", with(app, func(c *Config) { c.Repositories = []string{"a b"} }), "repositories"},
		{"repo empty", with(app, func(c *Config) { c.Repositories = []string{""} }), "repositories"},
		{"repo dotdot", with(app, func(c *Config) { c.Repositories = []string{"o/.."} }), "repositories"},
		{"missing ca_cert", Config{TokenEnv: "X", CACert: filepath.Join(dir, "none.pem")}, "CA bundle"},
		{"missing ca_path", Config{TokenEnv: "X", CAPath: filepath.Join(dir, "none")}, "ca_path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(tc.cfg)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("New: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("New err = %v, want one mentioning %q", err, tc.want)
			case tc.want == "" && c == nil:
				t.Fatal("New returned a nil Client")
			}
		})
	}
}

func TestNewDerivesDefaultHostAndAPIURL(t *testing.T) {
	c, err := New(Config{TokenEnv: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Host() != "github.com" || c.apiURL != "https://api.github.com" {
		t.Errorf("defaults host=%q api=%q", c.Host(), c.apiURL)
	}
	ghes, err := New(Config{TokenEnv: "X", Host: "ghe.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if ghes.apiURL != "https://ghe.example.com/api/v3" {
		t.Errorf("GHES api url = %q", ghes.apiURL)
	}
}

func TestNewNormalizesRepositoriesForMintAndAllowlist(t *testing.T) {
	g := newFakeGitHub(t)
	mint, _ := mintHandler("ghs_" + strings.Repeat("1", 30))
	g.handle("POST /app/installations/99/access_tokens", mint)
	g.handle("GET /repos/tehomio/lotan/pulls/5/files", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]string{{"filename": "a.go"}})
	})
	c := newAppClient(t, g, "lotan", "tehomio/lotan", "Tevel", "other/tevel", "lotan")
	sc, err := c.SupervisorClient(repoLotan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sc.PRFiles(context.Background(), "", 5); err != nil {
		t.Fatal(err)
	}
	reqs := g.find("POST /app/installations/99/access_tokens")
	if len(reqs) != 1 {
		t.Fatalf("mint requests = %d, want 1", len(reqs))
	}
	if reqs[0].body != `{"repositories":["lotan","Tevel"]}` {
		t.Errorf("mint body = %s, want deduplicated bare names", reqs[0].body)
	}
}
