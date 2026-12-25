package hubvault

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	jwtA     = "eyJhbGciOiJSUzI1NiJ9.sa-jwt-A.sig"
	jwtB     = "eyJhbGciOiJSUzI1NiJ9.sa-jwt-B.sig"
	roleID   = "role-id-7f3c"
	secretA  = "secret-id-A-9d2e"
	secretB  = "secret-id-B-41aa"
	testRole = "lotan-server"
)

// clock is a settable test clock.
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

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// k8sClient returns a kubernetes-auth client whose JWT file holds jwtA, which
// v accepts.
func k8sClient(t *testing.T, v *fakeVault, mutate ...func(*Config)) (*Client, string, *clock) {
	t.Helper()
	jwtFile := filepath.Join(t.TempDir(), "token")
	writeFile(t, jwtFile, jwtA)
	v.set(func(v *fakeVault) { v.k8sRole, v.k8sJWT = testRole, jwtA })
	clk := &clock{t: t0}
	cfg := Config{Address: v.URL, AuthMethod: AuthMethodKubernetes, K8sRole: testRole, K8sJWTFile: jwtFile, Now: clk.now}
	for _, m := range mutate {
		m(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, jwtFile, clk
}

func mint(t *testing.T, c *Client) {
	t.Helper()
	if _, err := c.MintLeaseToken(context.Background(), MintRequest{Policy: "worker"}); err != nil {
		t.Fatalf("MintLeaseToken: %v", err)
	}
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/supervisor-server-actions/spec.md#Vault self-renewal and per-lease worker token brokering
func TestKubernetesLoginCachesTokenAndReLoginsWithRotatedJWTOn403(t *testing.T) {
	v := newFakeVault(t)
	c, jwtFile, _ := k8sClient(t, v)

	mint(t, c)
	mint(t, c)
	if len(v.logins) != 1 || v.logins[0] != jwtA {
		t.Fatalf("logins = %v, want one login with the mounted JWT", v.logins)
	}

	// The kubelet rotates the projected JWT and Vault drops the server token.
	writeFile(t, jwtFile, jwtB)
	v.set(func(v *fakeVault) { v.k8sJWT = jwtB; delete(v.valid, v.issued[0]) })
	mint(t, c)

	if len(v.logins) != 2 || v.logins[1] != jwtB {
		t.Fatalf("logins = %v, want a re-login with the rotated JWT", v.logins)
	}
	if got := v.creators; len(got) != 3 || got[2] != v.issued[1] {
		t.Fatalf("create calls used tokens %v, want the replay to use the new token %s", got, v.issued[1])
	}
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/supervisor-server-actions/spec.md#Vault self-renewal and per-lease worker token brokering
func TestAppRoleLoginRereadsSecretIDAndLogsInAgainBeforeExpiry(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	roleFile, secretFile := filepath.Join(dir, "role_id"), filepath.Join(dir, "secret_id")
	writeFile(t, roleFile, roleID)
	writeFile(t, secretFile, secretA)
	v.set(func(v *fakeVault) { v.roleID, v.secretID = roleID, secretA })
	clk := &clock{t: t0}
	c, err := New(Config{Address: v.URL, AuthMethod: AuthMethodAppRole, RoleIDFile: roleFile, SecretIDFile: secretFile, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	mint(t, c)
	writeFile(t, secretFile, secretB)
	v.set(func(v *fakeVault) { v.secretID = secretB })
	clk.advance(56 * time.Minute) // inside the 5m renewal margin of a 1h token
	mint(t, c)

	if strings.Join(v.logins, ",") != secretA+","+secretB {
		t.Fatalf("logins presented %v, want the original then the rotated secret_id", v.logins)
	}
	if got := v.creators; len(got) != 2 || got[0] != v.issued[0] || got[1] != v.issued[1] {
		t.Fatalf("create calls used tokens %v, want each fresh login token", got)
	}
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/supervisor-server-actions/spec.md#Vault self-renewal and per-lease worker token brokering
func TestRenewReLoginsSilentlyWhenTokenHitsMaxTTL(t *testing.T) {
	v := newFakeVault(t)
	c, _, _ := k8sClient(t, v)
	ctx := context.Background()

	if err := c.Renew(ctx); err != nil {
		t.Fatalf("first Renew: %v", err)
	}
	v.set(func(v *fakeVault) { v.pastMaxTTL[v.issued[0]] = true })
	if err := c.Renew(ctx); err != nil {
		t.Fatalf("Renew past max TTL = %v, want a silent re-login", err)
	}
	mint(t, c)
	if len(v.issued) != 2 || v.creators[0] != v.issued[1] {
		t.Fatalf("issued %v, creators %v: want the post-max-TTL token in use", v.issued, v.creators)
	}
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/supervisor-server-actions/spec.md#Vault self-renewal and per-lease worker token brokering
func TestRenewEscalatesErrReauthOnlyOnTheNthConsecutiveLoginFailure(t *testing.T) {
	v := newFakeVault(t)
	c, _, _ := k8sClient(t, v) // MaxReauthFailures unset: default 3
	ctx := context.Background()

	v.set(func(v *fakeVault) { v.loginDown = true })
	for i := 1; i <= 2; i++ {
		if err := c.Renew(ctx); err == nil || errors.Is(err, ErrReauth) {
			t.Fatalf("login failure %d = %v, want a transient error", i, err)
		}
	}
	if err := c.Renew(ctx); !errors.Is(err, ErrReauth) {
		t.Fatalf("login failure 3 = %v, want ErrReauth", err)
	}

	// A success resets the count: the next failure is transient again.
	v.set(func(v *fakeVault) { v.loginDown = false })
	if err := c.Renew(ctx); err != nil {
		t.Fatalf("Renew after recovery: %v", err)
	}
	v.set(func(v *fakeVault) { v.loginDown = true; delete(v.valid, v.issued[0]) })
	if err := c.Renew(ctx); err == nil || errors.Is(err, ErrReauth) {
		t.Fatalf("first failure after recovery = %v, want a transient error", err)
	}
}

func TestConcurrentCallersShareOneLogin(t *testing.T) {
	v := newFakeVault(t)
	c, _, _ := k8sClient(t, v)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := c.MintLeaseToken(context.Background(), MintRequest{Policy: "worker"})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(v.logins) != 1 {
		t.Fatalf("logins = %d, want 1 shared login", len(v.logins))
	}
}

func TestCancelledLeaderDoesNotAbortSharedLoginForLiveCaller(t *testing.T) {
	v := newFakeVault(t)
	c, _, _ := k8sClient(t, v)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release) // runs before the fake's Close, even on failure
	v.set(func(v *fakeVault) { v.loginGate, v.loginEntered = gate, entered })

	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.MintLeaseToken(leaderCtx, MintRequest{Policy: "worker"})
		leaderErr <- err
	}()
	<-entered // the shared login RPC is in flight
	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) || errors.Is(err, ErrReauth) {
		t.Fatalf("cancelled leader = %v, want its own context.Canceled", err)
	}

	waiterErr := make(chan error, 1)
	go func() {
		_, err := c.MintLeaseToken(context.Background(), MintRequest{Policy: "worker"})
		waiterErr <- err
	}()
	release()
	if err := <-waiterErr; err != nil {
		t.Fatalf("live caller after leader cancellation = %v, want a token", err)
	}
	v.set(func(v *fakeVault) {
		if len(v.logins) != 1 || len(v.creators) != 1 || v.creators[0] != v.issued[0] {
			t.Fatalf("logins %d, creators %v: want the one shared login's token used", len(v.logins), v.creators)
		}
	})
}

func TestCancelledCallerNeverGetsErrReauth(t *testing.T) {
	v := newFakeVault(t)
	c, _, _ := k8sClient(t, v, func(cfg *Config) { cfg.MaxReauthFailures = 1 })
	v.set(func(v *fakeVault) { v.loginDown = true })
	if err := c.Renew(context.Background()); !errors.Is(err, ErrReauth) {
		t.Fatalf("login failure at the threshold = %v, want ErrReauth", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Renew(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrReauth) {
		t.Fatalf("cancelled Renew past the threshold = %v, want context.Canceled, not ErrReauth", err)
	}
}

func TestLoginCredentialsAndTokensNeverEchoInErrorsOrLogs(t *testing.T) {
	v := newFakeVault(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c, _, _ := k8sClient(t, v, func(cfg *Config) { cfg.Logger = logger; cfg.MaxReauthFailures = 2 })
	ctx := context.Background()

	tok, err := c.MintLeaseToken(ctx, MintRequest{Policy: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	var errs []error
	// Vault drops the token, then login fails (Vault echoing the request
	// body) until escalation, then Vault goes away entirely.
	v.set(func(v *fakeVault) { delete(v.valid, v.issued[0]); v.loginDown = true })
	errs = append(errs, c.Renew(ctx), c.Renew(ctx), c.RevokeAccessor(ctx, tok.Accessor))
	v.Close()
	errs = append(errs, c.Renew(ctx))

	secrets := []string{jwtA, tok.Token, v.issued[0]}
	for _, err := range errs {
		if err == nil {
			t.Fatal("a failing call succeeded")
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("error leaks a secret: %v", err)
			}
		}
	}
	if !errors.Is(errs[1], ErrReauth) {
		t.Fatalf("second consecutive login failure = %v, want ErrReauth", errs[1])
	}
	if logs.Len() == 0 {
		t.Fatal("no login diagnostics logged")
	}
	for _, s := range secrets {
		if strings.Contains(logs.String(), s) {
			t.Fatalf("log output leaks a secret:\n%s", logs.String())
		}
	}
}

func TestNewValidatesAuthMethodSettings(t *testing.T) {
	const addr = "https://vault.example.com"
	for name, tc := range map[string]struct {
		cfg     Config
		wantKey string
	}{
		"unknown method":        {Config{Address: addr, AuthMethod: "ldap"}, "vault.auth_method"},
		"k8s without role":      {Config{Address: addr, AuthMethod: AuthMethodKubernetes}, "vault.k8s_role"},
		"approle no role_id":    {Config{Address: addr, AuthMethod: AuthMethodAppRole, SecretIDFile: "/s"}, "vault.role_id_file"},
		"approle no secret_id":  {Config{Address: addr, AuthMethod: AuthMethodAppRole, RoleIDFile: "/r"}, "vault.secret_id_file"},
		"approle + token_file":  {Config{Address: addr, AuthMethod: AuthMethodAppRole, TokenFile: "/t", RoleIDFile: "/r", SecretIDFile: "/s"}, "vault.token_file"},
		"token + k8s role":      {Config{Address: addr, Token: "t", K8sRole: "r"}, "vault.k8s_role"},
		"k8s + secret_id_file":  {Config{Address: addr, AuthMethod: AuthMethodKubernetes, K8sRole: "r", SecretIDFile: "/s"}, "vault.secret_id_file"},
		"bad mount":             {Config{Address: addr, AuthMethod: AuthMethodKubernetes, K8sRole: "r", K8sMount: "../sys"}, "vault.k8s_mount"},
		"max failures too high": {Config{Address: addr, Token: "t", MaxReauthFailures: 21}, "vault.max_reauth_failures"},
		"max failures negative": {Config{Address: addr, Token: "t", MaxReauthFailures: -1}, "vault.max_reauth_failures"},
	} {
		_, err := New(tc.cfg)
		if err == nil || !strings.Contains(err.Error(), tc.wantKey) {
			t.Errorf("%s: New = %v, want an error naming %s", name, err, tc.wantKey)
		}
	}
	for name, cfg := range map[string]Config{
		"k8s defaults":   {Address: addr, AuthMethod: AuthMethodKubernetes, K8sRole: "r"},
		"nested mount":   {Address: addr, AuthMethod: AuthMethodKubernetes, K8sRole: "r", K8sMount: "k8s/prod", MaxReauthFailures: 20},
		"approle":        {Address: addr, AuthMethod: AuthMethodAppRole, RoleIDFile: "/r", SecretIDFile: "/s", MaxReauthFailures: 1},
		"explicit token": {Address: addr, AuthMethod: AuthMethodToken, TokenFile: "/t"},
	} {
		if _, err := New(cfg); err != nil {
			t.Errorf("%s: New = %v, want success", name, err)
		}
	}
}
