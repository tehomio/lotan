package hubcmd

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// staticOIDCKeys is an OIDCKeySource over fixed keys.
type staticOIDCKeys map[string]*rsa.PublicKey

func (k staticOIDCKeys) PublicKey(_ context.Context, kid string) (*rsa.PublicKey, error) {
	if key := k[kid]; key != nil {
		return key, nil
	}
	return nil, errors.New("unknown key id")
}

// signOIDC is a GitHub Actions OIDC token for the hub, signed RS256 by key.
func signOIDC(t *testing.T, key *rsa.PrivateKey, kid string) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	now := time.Now()
	signing := enc(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"}) + "." + enc(map[string]any{
		"iss": hubserver.GitHubOIDCIssuer, "aud": hubserver.ReleaseOIDCAudience, "sub": "repo:org/app:ref:refs/heads/main",
		"repository": "org/app", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// Each test seam of Main reaches its consumer in a serving hub with release
// control: the clock stamps what the release controller writes, the interval
// drives the host's controller cadence, and the key source verifies the claim
// route's OIDC tokens. Without them (TestServeWiresReleaseControlForTheEnabledRepositoryOnly)
// the defaults stand.
func TestServeSeamsReachTheReleaseControllerAndTheClaimRoute(t *testing.T) {
	privateHome(t)
	clearForgeEnv(t)
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	// No control document: every controller pass fails reading it, and the
	// host logs that failure, which makes each pass visible.
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{PlanID: "plan-1", HubRepoID: "org/app", State: hubstore.ReleaseRunNeedsHuman})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	fakeGH := newFakeGitHub(t, "release-please--branches--main", "1111111111111111111111111111111111111111")
	tok := writeFile(t, filepath.Join(t.TempDir(), "forge-tok"), "ghs_"+strings.Repeat("a", 30)+"\n")
	cfgPath := writeSupervisorConfig(t, fmt.Sprintf(`
[forge]
token_file = %q
api_url = %q

[release_pipeline]
enabled = true

[repos."org/app".release_control]
enabled = true
`, tok, fakeGH.srv.URL))

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	seamNow := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	var stderr lockedBuffer
	addr := serveWithSeams(t, &stderr, []Option{
		WithClock(func() time.Time { return seamNow }),
		WithReleaseControlInterval(20 * time.Millisecond),
		WithReleaseOIDCKeys(staticOIDCKeys{"seam-kid": &key.PublicKey}),
	}, "--db-dsn", dbPath, "--supervisor-config", cfgPath)
	admin, err := hubserver.ReadToken(config.DefaultServerTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr + "/api/v1"

	// The interval: the default minute would not pass before this deadline.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "flow=release-run") {
		if time.Now().After(deadline) {
			t.Fatalf("no release controller pass within 5s under a 20ms interval; stderr:\n%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The clock: the controller stamps the cancelled run with it.
	code, body := api(t, http.MethodPost, base+"/repos/org%2Fapp/release-runs/"+run.RunID+"/cancel", admin, `{"reason":"test"}`)
	if code != http.StatusOK {
		t.Fatalf("POST cancel = %d (%s), want 200", code, body)
	}
	var view struct {
		UpdatedAt string `json:"updatedAt"`
	}
	code, body = api(t, http.MethodGet, base+"/repos/org%2Fapp/release-runs/"+run.RunID, admin, "")
	if code != http.StatusOK || json.Unmarshal([]byte(body), &view) != nil {
		t.Fatalf("GET run = %d (%s)", code, body)
	}
	if got := view.UpdatedAt; got != seamNow.Format(time.RFC3339) {
		t.Fatalf("cancelled run updatedAt = %q, want the seam clock %s (%s)", got, seamNow.Format(time.RFC3339), body)
	}

	// The key source: a token signed by the seam key passes the OIDC tier
	// (the unknown step is then not found), one signed by another key not.
	claim := func(token string) int {
		req, err := http.NewRequest(http.MethodPost, base+"/release-steps/nope/claim", strings.NewReader(`{"nonce":"n"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := claim(signOIDC(t, key, "seam-kid")); code == http.StatusUnauthorized || code == http.StatusServiceUnavailable {
		t.Fatalf("claim with a token signed by the seam key = %d, want it past the OIDC tier", code)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if code := claim(signOIDC(t, other, "seam-kid")); code != http.StatusUnauthorized {
		t.Fatalf("claim with a token signed by another key = %d, want 401", code)
	}
}

// The process start time the soak's restart signal reads comes from the
// release control clock.
func TestHubProcessStartsOnTheReleaseControlClock(t *testing.T) {
	at := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	p, err := newHubProcess("v1", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.ReadProcess(context.Background())
	if err != nil || !got.StartedAt.Equal(at) {
		t.Fatalf("ReadProcess = %+v, %v; want StartedAt %s", got, err, at)
	}
}
