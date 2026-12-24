//go:build integration

package itest_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/update"
)

// The seam server's environment (internal/itest/seamserver).
const (
	seamEnvVersion  = "LOTAN_SEAM_VERSION"
	seamEnvClock    = "LOTAN_SEAM_CLOCK_OFFSET_FILE"
	seamEnvInterval = "LOTAN_SEAM_RELEASE_CONTROL_INTERVAL"
	seamEnvJWKS     = "LOTAN_SEAM_OIDC_JWKS_URL"
)

// seamOIDC is a loopback JWKS serving one RSA key, and tokens signed by it.
type seamOIDC struct {
	URL  string
	key  *rsa.PrivateKey
	hits atomic.Int64
}

const seamOIDCKid = "itest-seam-key"

func newSeamOIDC(t testing.TB) *seamOIDC {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	o := &seamOIDC{key: key}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		o.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": seamOIDCKid, "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(srv.Close)
	o.URL = srv.URL
	return o
}

// token is a GitHub Actions OIDC token for the hub signed by the seam key.
func (o *seamOIDC) token(t testing.TB) string {
	t.Helper()
	return o.sign(t, nil)
}

// sign is a GitHub Actions OIDC token for the hub, of a run of hubRepoName on
// main, with the claims of extra added, signed by the seam key.
func (o *seamOIDC) sign(t testing.TB, extra map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	now := time.Now()
	claims := map[string]any{
		"iss": hubserver.GitHubOIDCIssuer, "aud": hubserver.ReleaseOIDCAudience, "sub": "repo:" + hubRepoName + ":ref:refs/heads/main",
		"repository": hubRepoName, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
	maps.Copy(claims, extra)
	signing := enc(map[string]string{"alg": "RS256", "kid": seamOIDCKid, "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, o.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// seedLiveRun stores hubRepoName and a live release run without a control
// document in the hub store StartServer will open, so every release
// controller pass fails reading it and the host logs it ("flow=release-run").
func seedLiveRun(ctx context.Context, t testing.TB, e *Env) hubstore.ReleaseRun {
	t.Helper()
	dir := filepath.Join(e.Root, "hub")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: filepath.Join(dir, "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: hubRepoName, RepoName: hubRepoName, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{PlanID: "plan-seam", HubRepoID: hubRepoName, State: hubstore.ReleaseRunNeedsHuman})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// TestHarnessReleaseServerHasNoSeamSwitch is the no-switch proof of hubcmd's
// test seams (lotan-cxpa7.16): a lotan-server built exactly as the release
// builds it, started with every seam variable set, ignores them all (reported version,
// release controller cadence and clock, claim route key source), while the
// seam server, under the same environment and configuration, obeys each one
// (so the comparison is not vacuous). It is harness coverage, not a scenario.
func TestHarnessReleaseServerHasNoSeamSwitch(t *testing.T) {
	t.Parallel()
	ctx := harnessContext(t)

	oidc := newSeamOIDC(t)
	const seamVersion = "9.9.9-seam"
	const offset = 48 * time.Hour
	keyPath, pub := writeForgeKey(t, t.TempDir())
	gh := newFakeGitHub(t, pub, nil)
	world := func() (*Env, string, hubstore.ReleaseRun) {
		e := NewEnv(t)
		e.InstallShim("gh", &GhState{}) // poisoned: the hub never runs gh
		clockFile := filepath.Join(e.Root, "seam-clock")
		writeFile(t, clockFile, offset.String(), 0o600)
		e.Setenv(seamEnvVersion, seamVersion)
		e.Setenv(seamEnvClock, clockFile)
		e.Setenv(seamEnvInterval, "50ms")
		e.Setenv(seamEnvJWKS, oidc.URL)
		// GitHub's JWKS, which the release binary must keep using, stays
		// unreachable: the suite never touches the network.
		e.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
		cfg := filepath.Join(e.Root, "supervisor.toml")
		writeFile(t, cfg, fmt.Sprintf("[forge]\napp_id = %d\ninstallation_id = %d\nprivate_key_file = %q\napi_url = %q\n\n[release_pipeline]\nenabled = true\n\n[repos.%q.release_control]\nenabled = true\n",
			forgeAppID, forgeInstallationID, keyPath, gh.URL, hubRepoName), 0o600)
		return e, cfg, seedLiveRun(ctx, t, e)
	}

	relEnv, relCfg, relRun := world()
	seamEnv, seamCfg, seamRun := world()
	rel := relEnv.startServerBinary(bins.ReleaseServer, "--supervisor-config", relCfg)
	seam := seamEnv.StartSeamServer("--supervisor-config", seamCfg)

	version := func(s *Server) string {
		code, body := s.Get(t, "/api/v1/hub", true)
		var info hubpb.HubInfo
		if code != http.StatusOK || protojson.Unmarshal([]byte(body), &info) != nil {
			t.Fatalf("GET /api/v1/hub = %d %s", code, body)
		}
		return info.GetServerVersion()
	}
	if got := version(rel); got != releaseServerVersion {
		t.Errorf("release lotan-server reports version %q with %s set, want %q", got, seamEnvVersion, releaseServerVersion)
	}
	if got := version(seam); got != seamVersion {
		t.Errorf("seam server reports version %q, want %q", got, seamVersion)
	}

	// The cadence: the seam server runs the controller every 50ms; the
	// release keeps the one-minute default, so by then it has not run it.
	WaitFor(t, raceScale(5*time.Second), "a release controller pass on the seam server", func() bool {
		return strings.Contains(seam.Output(), "flow=release-run")
	})
	if strings.Contains(rel.Output(), "flow=release-run") {
		t.Errorf("release lotan-server ran its release controller on the seam interval:\n%s", rel.Output())
	}

	// The clock: the controller stamps a cancelled run with it.
	cancelledAt := func(s *Server, run hubstore.ReleaseRun) time.Time {
		path := "/api/v1/repos/" + strings.ReplaceAll(hubRepoName, "/", "%2F") + "/release-runs/" + run.RunID
		if code, body := hubCall(t, s, http.MethodPost, path+"/cancel", s.Token, map[string]any{"reason": "no-switch proof"}); code != http.StatusOK {
			t.Fatalf("cancel %s = %d %s", run.RunID, code, body)
		}
		var view struct {
			UpdatedAt time.Time `json:"updatedAt"`
		}
		if code, body := hubCall(t, s, http.MethodGet, path, s.Token, nil); code != http.StatusOK || json.Unmarshal(body, &view) != nil {
			t.Fatalf("GET %s = %d %s", run.RunID, code, body)
		}
		return view.UpdatedAt
	}
	if at := cancelledAt(rel, relRun); at.After(time.Now().Add(time.Hour)) {
		t.Errorf("release lotan-server stamped the cancelled run %s, on the seam clock", at)
	}
	if at := cancelledAt(seam, seamRun); at.Before(time.Now().Add(offset - time.Hour)) {
		t.Errorf("seam server stamped the cancelled run %s, want the seam clock (%s ahead)", at, offset)
	}

	// The key source: a token signed by the seam key passes the seam
	// server's OIDC tier and is refused by the release, which never asks the
	// seam JWKS.
	claim := func(s *Server) int {
		code, _ := hubCall(t, s, http.MethodPost, "/api/v1/release-steps/nope/claim", oidc.token(t), map[string]string{"nonce": "n"})
		return code
	}
	if code := claim(rel); code != http.StatusUnauthorized {
		t.Errorf("release lotan-server claim with the seam-signed token = %d, want 401", code)
	}
	if n := oidc.hits.Load(); n != 0 {
		t.Errorf("release lotan-server fetched the seam JWKS %d times", n)
	}
	if code := claim(seam); code == http.StatusUnauthorized || code == http.StatusServiceUnavailable {
		t.Errorf("seam server claim with the seam-signed token = %d, want it past the OIDC tier", code)
	}
	if oidc.hits.Load() == 0 {
		t.Error("seam server never fetched the seam JWKS")
	}
}

// seamEnvFollowInterval is the seam lotan's environment
// (internal/itest/seamlotan): the hub follow's step cadence.
const seamEnvFollowInterval = "LOTAN_SEAM_FOLLOW_INTERVAL"

// TestHarnessReleaseLotanHasNoSeamSwitch is the no-switch proof of the
// lotan CLI's test seam (lotan-cxpa7.16): a lotan built exactly as the
// release builds it, run as a hub-following loop with the seam variable
// set, keeps the hub follow on update.FollowInterval, while the seam lotan,
// under the same environment and configuration, follows on the seam's
// cadence (so the comparison is not vacuous). Each loop's host holds a
// stored fleet target for a release gh does not publish: a loop acts on it,
// recording the update failed, only at its second follow step, after one
// step of draining. It is harness coverage, not a scenario.
func TestHarnessReleaseLotanHasNoSeamSwitch(t *testing.T) {
	t.Parallel()
	harnessContext(t)
	loop := func(bin string) *Env {
		e := NewEnv(t)
		e.InstallShim("bd", &BdState{Actor: "itest"})
		e.InstallShim("gh", &GhState{})
		e.Setenv(seamEnvFollowInterval, "50ms")
		writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), "[multiplexer]\nbackend = \"headless\"\n\n[update]\nfollow = \"hub\"\n", 0o600)
		writeFile(t, filepath.Join(e.Home, ".lotan", update.FleetTargetFile), fmt.Sprintf(`{"schema": %q, "target": {"version": "9.9.9", "generation": 1}}`, update.FollowStateSchema), 0o600)
		if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
			t.Fatal(err)
		}
		e.Start("lotan loop", e.Repo, bin, "loop", "--interval", "0.2")
		return e
	}
	// failed reads the generation the host recorded its update failed for.
	failed := func(e *Env) (uint32, string) {
		var st update.FollowState
		b, err := os.ReadFile(filepath.Join(e.Home, ".lotan", update.FleetTargetFile))
		if err == nil {
			err = json.Unmarshal(b, &st)
		}
		if err != nil {
			t.Fatalf("read the host's fleet target: %v", err)
		}
		return st.Failed, st.Failure
	}
	// markers is the follow markers of the host's loops: a following loop
	// writes its own at every follow step.
	markers := func(e *Env) []update.FollowMarker {
		paths, _ := filepath.Glob(filepath.Join(e.Home, ".lotan", "fleet-loops", "*.json"))
		var out []update.FollowMarker
		for _, p := range paths {
			var m update.FollowMarker
			if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &m) == nil {
				out = append(out, m)
			}
		}
		return out
	}
	start := time.Now()
	rel := loop(bins.ReleaseLotan)
	seam := loop(bins.SeamLotan)
	// The release loop follows the hub: its first step drains it for the
	// stored target.
	WaitFor(t, raceScale(5*time.Second), "the release lotan's first follow step", func() bool {
		m := markers(rel)
		return len(m) == 1 && m[0].Generation == 1 && m[0].Version == releaseLotanVersion
	})
	WaitFor(t, raceScale(5*time.Second), "the seam lotan's second follow step to try the target", func() bool {
		gen, _ := failed(seam)
		return gen == 1
	})
	if _, why := failed(seam); !strings.Contains(why, "9.9.9") {
		t.Errorf("seam lotan update failure %q; want it to name the unpublished 9.9.9", why)
	}
	// The release loop started first: until update.FollowInterval has
	// passed since, it cannot have taken its second step.
	if elapsed := time.Since(start); elapsed >= update.FollowInterval {
		t.Fatalf("the seam lotan took %s, past the release lotan's follow interval; nothing to compare", elapsed)
	}
	if gen, why := failed(rel); gen != 0 {
		t.Errorf("release lotan acted on the fleet target (failed generation %d: %s) before update.FollowInterval passed; it followed the seam cadence", gen, why)
	}
	var gh GhState
	rel.ReadShimState("gh", &gh)
	if len(gh.Calls) != 0 {
		t.Errorf("release lotan ran gh %v before update.FollowInterval passed", gh.Calls)
	}
	if m := markers(rel); len(m) != 1 || m[0].Drained {
		t.Errorf("release lotan follow markers %+v; want one, not yet drained (a second step drains it)", m)
	}
}
