package oidcclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testID     = "my client"
	testSecret = "s3cr3t/+&value"
)

type idp struct {
	srv       *httptest.Server
	mints     atomic.Int32
	discovers atomic.Int32
	mu        sync.Mutex
	last      *http.Request
	lastForm  url.Values
	// reply builds the token response for the nth (1-based) mint.
	reply func(n int) (int, string)
}

func newIDP(t *testing.T, reply func(n int) (int, string)) *idp {
	t.Helper()
	i := &idp{reply: reply}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		i.mu.Lock()
		i.last, i.lastForm = r, r.PostForm
		i.mu.Unlock()
		code, body := i.reply(int(i.mints.Add(1)))
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		i.discovers.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": i.srv.URL, "token_endpoint": i.srv.URL + "/token"})
	})
	i.srv = httptest.NewServer(mux)
	t.Cleanup(i.srv.Close)
	return i
}

func tokenBody(n int, expiresIn int) (int, string) {
	return 200, fmt.Sprintf(`{"access_token":"tok-%d","token_type":"bearer","expires_in":%d}`, n, expiresIn)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func testEnv(name string) (string, bool) {
	switch name {
	case "CID":
		return testID, true
	case "CSEC":
		return testSecret, true
	}
	return "", false
}

func newTestProvider(t *testing.T, cfg Config, opts Options) *Provider {
	t.Helper()
	cfg.ClientIDEnv, cfg.ClientSecretEnv = "CID", "CSEC"
	if opts.LookupEnv == nil {
		opts.LookupEnv = testEnv
	}
	p, err := NewProvider(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientSecretBasicEncodesCredentialsAndForwardsScopesAndAudience(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
	p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token", Scopes: []string{"a", "b"}, Audience: "api://x"}, Options{})
	tok, err := p.Token(context.Background())
	if err != nil || tok != "tok-1" {
		t.Fatalf("Token = %q, %v", tok, err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("my+client:s3cr3t%2F%2B%26value"))
	if got := i.last.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	f := i.lastForm
	if f.Get("grant_type") != "client_credentials" || f.Get("scope") != "a b" || f.Get("audience") != "api://x" {
		t.Errorf("form = %v", f)
	}
	if f.Has("client_id") || f.Has("client_secret") {
		t.Errorf("basic auth leaked credentials into the body: %v", f)
	}
}

func TestClientSecretPostSendsBodyCredentialsAndOmitsEmptyScopeAudience(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
	p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token", TokenAuthMethod: "client_secret_post"}, Options{})
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	f := i.lastForm
	if f.Get("client_id") != testID || f.Get("client_secret") != testSecret {
		t.Errorf("form = %v", f)
	}
	if f.Has("scope") || f.Has("audience") || i.last.Header.Get("Authorization") != "" {
		t.Errorf("unexpected scope/audience/Authorization: %v %q", f, i.last.Header.Get("Authorization"))
	}
}

func TestIssuerDiscoveryIsCachedInMemory(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 0) })
	p := newTestProvider(t, Config{Issuer: i.srv.URL + "/"}, Options{})
	for range 2 {
		if _, err := p.Token(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if i.mints.Load() != 2 || i.discovers.Load() != 1 {
		t.Errorf("mints=%d discoveries=%d, want 2 and 1", i.mints.Load(), i.discovers.Load())
	}
}

func TestDiscoveryRefusesMismatchedIssuerAndUnsafeTokenEndpoint(t *testing.T) {
	// Each discovery document steers the client at a live token server; the
	// admission checks must refuse before any request reaches it.
	for name, doc := range map[string]string{
		"issuer mismatch":   `{"issuer":"https://evil.example","token_endpoint":"%[2]s/token"}`,
		"userinfo endpoint": `{"issuer":"%[1]s","token_endpoint":"http://u:p@%[3]s/token"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var tokenHits atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { tokenHits.Add(1) }))
			defer tokenSrv.Close()
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, doc, srv.URL, tokenSrv.URL, strings.TrimPrefix(tokenSrv.URL, "http://"))
			}))
			defer srv.Close()
			p := newTestProvider(t, Config{Issuer: srv.URL}, Options{})
			if _, err := p.Token(context.Background()); err == nil {
				t.Fatal("want error")
			}
			if n := tokenHits.Load(); n != 0 {
				t.Errorf("token server received %d requests, want 0", n)
			}
		})
	}
}

func TestNewProviderRejectsUnsafeOrAmbiguousConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"neither":          {},
		"both":             {Issuer: "https://a.example", TokenURL: "https://a.example/t"},
		"unsafe token url": {TokenURL: "https://u:p@a.example/t"},
		"bad auth":         {TokenURL: "https://a.example/t", TokenAuthMethod: "private_key_jwt"},
		"missing envs":     {TokenURL: "https://a.example/t"},
		"unsafe issuer":    {Issuer: "http://idp.example"},
	} {
		t.Run(name, func(t *testing.T) {
			if name != "missing envs" {
				cfg.ClientIDEnv, cfg.ClientSecretEnv = "CID", "CSEC"
			}
			if _, err := NewProvider(cfg, Options{}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestTokenIsCachedUntilRefreshSkew(t *testing.T) {
	for _, tc := range []struct {
		ttl     int
		fresh   time.Duration // still cached here
		expired time.Duration // minted again here
	}{
		{ttl: 300, fresh: 239 * time.Second, expired: 241 * time.Second}, // skew 60s
		{ttl: 100, fresh: 49 * time.Second, expired: 51 * time.Second},   // skew ttl/2
	} {
		t.Run(fmt.Sprint(tc.ttl), func(t *testing.T) {
			i := newIDP(t, func(n int) (int, string) { return tokenBody(n, tc.ttl) })
			clk := &clock{t: time.Unix(1_700_000_000, 0)}
			p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{Clock: clk.now})
			ctx := context.Background()
			first, _ := p.Token(ctx)
			clk.advance(tc.fresh)
			if got, _ := p.Token(ctx); got != first || i.mints.Load() != 1 {
				t.Fatalf("token re-minted before skew: %q mints=%d", got, i.mints.Load())
			}
			clk.advance(tc.expired - tc.fresh)
			if got, _ := p.Token(ctx); got == first || i.mints.Load() != 2 {
				t.Fatalf("token not refreshed inside skew: %q mints=%d", got, i.mints.Load())
			}
		})
	}
}

func TestConcurrentTokenCallsMintOnce(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { time.Sleep(50 * time.Millisecond); return tokenBody(n, 300) })
	p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tok, err := p.Token(context.Background()); err != nil || tok != "tok-1" {
				t.Errorf("Token = %q, %v", tok, err)
			}
		}()
	}
	wg.Wait()
	if i.mints.Load() != 1 {
		t.Errorf("mints = %d, want 1", i.mints.Load())
	}
}

func TestForceRefreshMintsOnlyWhenRejectedTokenIsCurrent(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 300) })
	p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{})
	ctx := context.Background()
	old, _ := p.Token(ctx)
	fresh, err := p.ForceRefresh(ctx, old)
	if err != nil || fresh == old || i.mints.Load() != 2 {
		t.Fatalf("ForceRefresh(current) = %q, %v mints=%d", fresh, err, i.mints.Load())
	}
	// A second caller that still holds the old token gets the newer one.
	if got, _ := p.ForceRefresh(ctx, old); got != fresh || i.mints.Load() != 2 {
		t.Fatalf("ForceRefresh(stale) = %q mints=%d", got, i.mints.Load())
	}
	if got, _ := p.ForceRefresh(ctx, ""); got == fresh || i.mints.Load() != 3 {
		t.Fatalf("ForceRefresh(\"\") = %q mints=%d", got, i.mints.Load())
	}
}

func TestMissingEnvFailsClosedNamingOnlyTheVariable(t *testing.T) {
	p := newTestProvider(t, Config{TokenURL: "https://idp.example/token"}, Options{LookupEnv: func(n string) (string, bool) {
		if n == "CID" {
			return testID, true
		}
		return "", false
	}})
	_, err := p.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "CSEC") || strings.Contains(err.Error(), testID) {
		t.Fatalf("err = %v", err)
	}
}

func TestBadTokenResponsesAreRefusedWithoutLeakingSecrets(t *testing.T) {
	// A valid token response padded past the cap: only the cap can reject it.
	big := `{"access_token":"abc","token_type":"Bearer","expires_in":60,"pad":"` + strings.Repeat("x", responseCap+1) + `"}`
	for name, tc := range map[string]struct {
		code int
		body string
	}{
		"crlf token":       {200, `{"access_token":"a\r\nX-Evil: 1","expires_in":60}`},
		"space token":      {200, `{"access_token":"a b","expires_in":60}`},
		"empty token":      {200, `{"expires_in":60}`},
		"mac type":         {200, `{"access_token":"abc","token_type":"mac","expires_in":60}`},
		"negative expires": {200, `{"access_token":"abc","expires_in":-1}`},
		"oversized":        {200, big},
		"oauth error":      {400, `{"error":"invalid_client","error_description":"bad secret ` + testSecret + `"}`},
		"raw body":         {500, `internal: ` + testSecret},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIDP(t, func(int) (int, string) { return tc.code, tc.body })
			p := newTestProvider(t, Config{TokenURL: i.srv.URL + "/token"}, Options{})
			_, err := p.Token(context.Background())
			if err == nil {
				t.Fatal("want error")
			}
			for _, secret := range []string{testSecret, "X-Evil", "bad secret", "internal:"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks %q: %v", secret, err)
				}
			}
			if name == "oauth error" && !strings.Contains(err.Error(), "400") || name == "oauth error" && !strings.Contains(err.Error(), "invalid_client") {
				t.Errorf("error should carry status and OAuth error code: %v", err)
			}
		})
	}
}

func TestRedirectFromTokenEndpointIsNotFollowed(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer target.Close()
	srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer srv.Close()
	p := newTestProvider(t, Config{TokenURL: srv.URL}, Options{})
	if _, err := p.Token(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if followed.Load() {
		t.Fatal("redirect was followed")
	}
}

// secretFiles is a ReadFile seam over an in-memory, swappable file set.
type secretFiles struct {
	mu    sync.Mutex
	files map[string][]byte
}

func (s *secretFiles) set(path string, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = []byte(data)
}

func (s *secretFiles) read(path string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.files[path]
	if !ok {
		return nil, fmt.Errorf("open %s: no such file", path)
	}
	return data, nil
}

func TestNewProviderRequiresExactlyOneSourcePerClientCredential(t *testing.T) {
	base := Config{TokenURL: "https://idp.example/token"}
	for name, mut := range map[string]func(*Config){
		"id neither":     func(c *Config) { c.ClientSecretEnv = "S" },
		"id both":        func(c *Config) { c.ClientIDEnv, c.ClientIDFile, c.ClientSecretEnv = "I", "/i", "S" },
		"secret neither": func(c *Config) { c.ClientIDEnv = "I" },
		"secret both":    func(c *Config) { c.ClientIDEnv, c.ClientSecretEnv, c.ClientSecretFile = "I", "S", "/s" },
	} {
		cfg := base
		mut(&cfg)
		if _, err := NewProvider(cfg, Options{}); err == nil {
			t.Errorf("%s: NewProvider accepted the config", name)
		}
	}
	if _, err := NewProvider(Config{TokenURL: base.TokenURL, ClientIDEnv: "I", ClientSecretFile: "/s"}, Options{}); err != nil {
		t.Errorf("mixed env id and file secret refused: %v", err)
	}
}

func TestFileCredentialsAreReadOnEveryMintSoRotationAppliesLive(t *testing.T) {
	i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 3600) })
	files := &secretFiles{files: map[string][]byte{}}
	files.set("/run/id", "client-a\n")
	files.set("/run/secret", "  secret-one \n")
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	p, err := NewProvider(Config{
		TokenURL: i.srv.URL + "/token", ClientIDFile: "/run/id", ClientSecretFile: "/run/secret", TokenAuthMethod: authPost,
	}, Options{ReadFile: files.read, Clock: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if got := i.lastForm.Get("client_id") + "|" + i.lastForm.Get("client_secret"); got != "client-a|secret-one" {
		t.Fatalf("first mint sent %q, want trimmed file values", got)
	}
	files.set("/run/secret", "secret-two")
	if _, err := p.ForceRefresh(context.Background(), ""); err != nil {
		t.Fatalf("ForceRefresh: %v", err)
	}
	if got := i.lastForm.Get("client_secret"); got != "secret-two" {
		t.Errorf("mint after rotation sent %q, want secret-two", got)
	}
	// A rotated client ID re-keys the cache: a fresh token is minted.
	files.set("/run/id", "client-b")
	before := i.mints.Load()
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if i.mints.Load() != before+1 || i.lastForm.Get("client_id") != "client-b" {
		t.Errorf("mints %d->%d, client_id %q; want a new mint for the rotated id", before, i.mints.Load(), i.lastForm.Get("client_id"))
	}
}

func TestFileCredentialsFailClosedWithoutLeakingContentsOrPaths(t *testing.T) {
	const leak = "super-secret-value"
	for name, tc := range map[string]struct {
		secret string // contents of the secret file; "" means absent
		want   string
	}{
		"missing":   {"", "client_secret_file could not be read"},
		"empty":     {" \n", "client_secret_file is empty"},
		"oversized": {leak + strings.Repeat("x", maxSecretFileBytes), "larger than 4096 bytes"},
		"inner ws":  {leak + " tail", "whitespace or control"},
	} {
		t.Run(name, func(t *testing.T) {
			files := &secretFiles{files: map[string][]byte{}}
			files.set("/run/id", "client-a")
			if tc.secret != "" {
				files.set("/run/secret", tc.secret)
			}
			i := newIDP(t, func(n int) (int, string) { return tokenBody(n, 60) })
			p, err := NewProvider(Config{TokenURL: i.srv.URL + "/token", ClientIDFile: "/run/id", ClientSecretFile: "/run/secret"}, Options{ReadFile: files.read})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.Token(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), leak) || strings.Contains(err.Error(), "/run/secret") {
				t.Errorf("error leaks contents or path: %v", err)
			}
			if i.mints.Load() != 0 {
				t.Errorf("mints = %d, want none after a failed credential read", i.mints.Load())
			}
		})
	}
}

func TestReadSecretFileFollowsSymlinkSwapsAndCapsSize(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("v1", "tok-one\n")
	write("v2", "tok-two\n")
	link := filepath.Join(dir, "current")
	if err := os.Symlink("v1", link); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile("credential_file", link); err != nil || got != "tok-one" {
		t.Fatalf("ReadSecretFile = %q, %v", got, err)
	}
	// Atomic swap, as a Kubernetes Secret volume does.
	tmp := filepath.Join(dir, "current.tmp")
	if err := os.Symlink("v2", tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile("credential_file", link); err != nil || got != "tok-two" {
		t.Fatalf("after swap ReadSecretFile = %q, %v", got, err)
	}
	write("big", strings.Repeat("a", maxSecretFileBytes+1))
	if _, err := ReadSecretFile("credential_file", filepath.Join(dir, "big")); err == nil || strings.Contains(err.Error(), dir) {
		t.Errorf("oversized err = %v, want a path-free refusal", err)
	}
	write("exact", strings.Repeat("a", maxSecretFileBytes))
	if _, err := ReadSecretFile("credential_file", filepath.Join(dir, "exact")); err != nil {
		t.Errorf("a file of exactly 4 KiB was refused: %v", err)
	}
}
