package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/oidcclient"
)

// helperEnv selects the re-exec helper mode in TestMain; the test binary
// stands in for the configured command.
const helperEnv = "LOTAN_ALERTS_FEED_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "feed":
		// Echo the cursor the command saw so the test can check it.
		fmt.Printf(`{"schema":%q,"cursor":%q,"channels":[{"id":"ch-1","name":"alerts-prod"}],"messages":[{"id":"msg-1","channel_id":"ch-1","title":"lag","state":"firing"}]}`,
			AlertsFeedSchema, "after:"+os.Getenv("LOTAN_ALERTS_SINCE"))
		os.Exit(0)
	case "huge":
		// A valid feed document whose size alone exceeds the body cap.
		fmt.Printf(`{"schema":%q,"cursor":"%s"}`,
			AlertsFeedSchema, strings.Repeat("y", alertsFeedBodyCap))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const feedBody = `{"schema":"lotan.supervisor.alerts.feed/v1","cursor":"c2","channels":[{"id":"ch-1","name":"alerts-prod"}],"messages":[{"id":"msg-991","channel_id":"ch-1","title":"lag","state":"firing"}]}`

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
func TestHTTPFeedSendsBearerFromEnvAndSinceCursor(t *testing.T) {
	t.Setenv("ALERTS_TOKEN", "s3cret-token")
	var gotAuth, gotSince, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotSince = r.URL.Query().Get("since")
		_, _ = fmt.Fprint(w, feedBody)
	}))
	defer srv.Close()

	feed, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "http", Endpoint: srv.URL + "/feed", CredentialEnv: "ALERTS_TOKEN",
	}, "c1")
	if err != nil {
		t.Fatalf("PollAlertsFeed: %v", err)
	}
	if gotAuth != "Bearer s3cret-token" {
		t.Errorf("Authorization = %q, want bearer token from ALERTS_TOKEN", gotAuth)
	}
	if gotSince != "c1" {
		t.Errorf("since = %q, want c1", gotSince)
	}
	if gotAccept != "application/json" {
		t.Errorf("Accept = %q, want application/json", gotAccept)
	}
	if feed.Cursor != "c2" || len(feed.Channels) != 1 || len(feed.Messages) != 1 || feed.Messages[0].ID != "msg-991" {
		t.Errorf("feed = %+v, want normalized cursor, channel and message", feed)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
func TestHTTPFeedRejectsSchemaMismatchAndOversizeBody(t *testing.T) {
	cases := map[string]string{
		"schema": `{"schema":"other/v1","cursor":"x"}`,
		"huge":   `{"schema":"lotan.supervisor.alerts.feed/v1","cursor":"` + strings.Repeat("y", alertsFeedBodyCap) + `"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()
			_, err := PollAlertsFeed(context.Background(), config.AlertSource{
				Transport: "http", Endpoint: srv.URL,
			}, "")
			if err == nil {
				t.Fatal("PollAlertsFeed succeeded, want an error")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
func TestHTTPFeedErrorNeverCarriesToken(t *testing.T) {
	const token = "tok-must-not-leak"
	t.Setenv("ALERTS_TOKEN", token)
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "http", Endpoint: srv.URL, CredentialEnv: "ALERTS_TOKEN",
	}, "")
	if err == nil {
		t.Fatal("PollAlertsFeed succeeded on HTTP 401, want an error")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("error %q carries the token", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("feed requests = %d, want 1 (no retry for credential_env)", requests)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
func TestCommandFeedGetsSinceEnvAndParsesStdout(t *testing.T) {
	t.Setenv(helperEnv, "feed")
	feed, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "command", Command: []string{os.Args[0]},
	}, "c1")
	if err != nil {
		t.Fatalf("PollAlertsFeed: %v", err)
	}
	if feed.Cursor != "after:c1" {
		t.Errorf("cursor = %q, want after:c1 (LOTAN_ALERTS_SINCE)", feed.Cursor)
	}
	if len(feed.Channels) != 1 || feed.Channels[0].Name != "alerts-prod" || len(feed.Messages) != 1 {
		t.Errorf("feed = %+v, want one channel and one message", feed)
	}
}

func TestCommandFeedRejectsOversizeStdout(t *testing.T) {
	t.Setenv(helperEnv, "huge")
	_, err := PollAlertsFeed(context.Background(), config.AlertSource{
		Transport: "command", Command: []string{os.Args[0]},
	}, "")
	if err == nil {
		t.Fatal("PollAlertsFeed succeeded on oversize stdout, want an error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %v, want the stdout cap error (exceeds)", err)
	}
}

// bearerFeedServer serves the feed to the Bearer tokens in accept and answers
// 401 to any other; it records every Authorization header it saw.
func bearerFeedServer(t *testing.T, accept ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		if !slices.Contains(accept, strings.TrimPrefix(auth, "Bearer ")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, feedBody)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func oidcSource(endpoint string) config.AlertSource {
	return config.AlertSource{
		Transport: "http", Endpoint: endpoint,
		OIDC: &config.AlertSourceOIDC{TokenURL: "https://idp.example/token", ClientIDEnv: "FEED_CLIENT_ID", ClientSecretEnv: "FEED_CLIENT_SECRET"},
	}
}

// fakeProviderClient returns a client whose provider for every source is fake
// and a counter of how many providers it built.
func fakeProviderClient(fake *oidcclient.FakeTokenProvider) (*AlertsFeedClient, *int) {
	built := new(int)
	return &AlertsFeedClient{NewProvider: func(oidcclient.Config, oidcclient.Options) (oidcclient.TokenProvider, error) {
		*built++
		return fake, nil
	}}, built
}

func TestOIDCFeedSendsBearerAndReusesProviderAcrossPolls(t *testing.T) {
	srv, seen := bearerFeedServer(t, "tok-1")
	fake := &oidcclient.FakeTokenProvider{Current: "tok-1"}
	client, built := fakeProviderClient(fake)
	for range 2 {
		if _, err := client.Poll(context.Background(), "prod", oidcSource(srv.URL), ""); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if got := seen(); !slices.Equal(got, []string{"Bearer tok-1", "Bearer tok-1"}) {
		t.Errorf("Authorization headers = %q, want one Bearer tok-1 per poll", got)
	}
	if *built != 1 {
		t.Errorf("providers built = %d, want 1 reused across polls", *built)
	}
	if len(fake.Rejected()) != 0 {
		t.Errorf("ForceRefresh called %v on a healthy feed", fake.Rejected())
	}
}

func TestOIDCFeedRefreshesOnceAndRetriesOn401(t *testing.T) {
	srv, seen := bearerFeedServer(t, "tok-2")
	fake := &oidcclient.FakeTokenProvider{Current: "tok-1", Refreshed: []string{"tok-2"}}
	client, _ := fakeProviderClient(fake)
	feed, err := client.Poll(context.Background(), "prod", oidcSource(srv.URL), "")
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if feed.Cursor != "c2" {
		t.Errorf("cursor = %q, want the retried response's feed", feed.Cursor)
	}
	if got := seen(); !slices.Equal(got, []string{"Bearer tok-1", "Bearer tok-2"}) {
		t.Errorf("Authorization headers = %q, want the rejected then the refreshed token", got)
	}
	if got := fake.Rejected(); !slices.Equal(got, []string{"tok-1"}) {
		t.Errorf("ForceRefresh rejected = %q, want exactly [tok-1]", got)
	}
}

func TestOIDCFeedFailsSanitizedOnSecond401(t *testing.T) {
	srv, seen := bearerFeedServer(t) // accepts nothing
	fake := &oidcclient.FakeTokenProvider{Current: "tok-old-secret", Refreshed: []string{"tok-new-secret"}}
	client, _ := fakeProviderClient(fake)
	_, err := client.Poll(context.Background(), "prod", oidcSource(srv.URL), "")
	if err == nil {
		t.Fatal("Poll succeeded though both attempts got 401")
	}
	if n := len(seen()); n != 2 {
		t.Errorf("feed requests = %d, want exactly 2 (one retry)", n)
	}
	if n := len(fake.Rejected()); n != 1 {
		t.Errorf("ForceRefresh calls = %d, want exactly 1", n)
	}
	for _, want := range []string{"401", `"prod"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %s", err, want)
		}
	}
	for _, secret := range []string{"tok-old-secret", "tok-new-secret", "Bearer"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q leaks %q", err, secret)
		}
	}
}

func TestOIDCFeedRefreshFailureIsSanitizedAndNotRetried(t *testing.T) {
	srv, seen := bearerFeedServer(t)
	fake := &oidcclient.FakeTokenProvider{Current: "tok-1"}
	// The initial token is sent and rejected with 401; the forced refresh fails.
	failing := &failingRefresh{FakeTokenProvider: fake}
	client := &AlertsFeedClient{NewProvider: func(oidcclient.Config, oidcclient.Options) (oidcclient.TokenProvider, error) { return failing, nil }}
	_, err := client.Poll(context.Background(), "prod", oidcSource(srv.URL), "")
	if err == nil {
		t.Fatal("Poll succeeded though the refresh failed")
	}
	if n := len(seen()); n != 1 {
		t.Errorf("feed requests = %d, want 1 (no retry without a fresh token)", n)
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), `"prod"`) || strings.Contains(err.Error(), "tok-1") {
		t.Errorf("error %q, want status and source name without the token", err)
	}
}

// failingRefresh serves Token from the fake but fails every ForceRefresh.
type failingRefresh struct{ *oidcclient.FakeTokenProvider }

func (f *failingRefresh) ForceRefresh(context.Context, string) (string, error) {
	return "", errors.New("oidc: token endpoint returned HTTP 503")
}

func TestPollAlertsFeedRefusesOIDCSource(t *testing.T) {
	t.Setenv("FEED_CLIENT_ID", "cid")
	t.Setenv("FEED_CLIENT_SECRET", "csecret")
	var mu sync.Mutex
	hits := 0
	count := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_, _ = fmt.Fprint(w, `{"access_token":"jwt","token_type":"Bearer","expires_in":3600}`)
	})
	feed := httptest.NewServer(count)
	defer feed.Close()
	idp := httptest.NewServer(count)
	defer idp.Close()

	src := config.AlertSource{
		Transport: "http", Endpoint: feed.URL,
		OIDC: &config.AlertSourceOIDC{TokenURL: idp.URL, ClientIDEnv: "FEED_CLIENT_ID", ClientSecretEnv: "FEED_CLIENT_SECRET"},
	}
	if _, err := PollAlertsFeed(context.Background(), src, ""); err == nil {
		t.Fatal("PollAlertsFeed accepted an OIDC source without a provider-owning client")
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("feed/IdP requests = %d, want 0 (refused before any network call)", hits)
	}
}

func TestOIDCFeedWithRealProviderRefreshesOnceAndReusesToken(t *testing.T) {
	t.Setenv("FEED_CLIENT_ID", "cid")
	t.Setenv("FEED_CLIENT_SECRET", "csecret")
	var mu sync.Mutex
	mints := 0
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		mints++
		n := mints
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"access_token":"jwt-%d","token_type":"Bearer","expires_in":3600}`, n)
	}))
	defer idp.Close()
	// The feed only honours the second minted token, as after server-side revocation.
	feed, seen := bearerFeedServer(t, "jwt-2")

	src := config.AlertSource{
		Transport: "http", Endpoint: feed.URL,
		OIDC: &config.AlertSourceOIDC{TokenURL: idp.URL, ClientIDEnv: "FEED_CLIENT_ID", ClientSecretEnv: "FEED_CLIENT_SECRET"},
	}
	home := t.TempDir()
	client := &AlertsFeedClient{Home: home}
	for range 2 {
		if _, err := client.Poll(context.Background(), "prod", src, ""); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	if got := seen(); !slices.Equal(got, []string{"Bearer jwt-1", "Bearer jwt-2", "Bearer jwt-2"}) {
		t.Errorf("Authorization headers = %q, want jwt-1 rejected, then jwt-2 reused", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if mints != 2 {
		t.Errorf("token mints = %d, want 2 (initial + one forced refresh)", mints)
	}
}

func TestHTTPFeedCredentialFileRotatesLiveThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"v1": "tok-one\n", "v2": "tok-two\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "token")
	if err := os.Symlink("v1", link); err != nil {
		t.Fatal(err)
	}
	srv, seen := bearerFeedServer(t, "tok-one", "tok-two")
	src := config.AlertSource{Transport: "http", Endpoint: srv.URL, CredentialFile: link}
	client := &AlertsFeedClient{}
	if _, err := client.Poll(context.Background(), "prod", src, ""); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	swap := filepath.Join(dir, "token.tmp")
	if err := os.Symlink("v2", swap); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(swap, link); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Poll(context.Background(), "prod", src, ""); err != nil {
		t.Fatalf("Poll after swap: %v", err)
	}
	if got := seen(); !slices.Equal(got, []string{"Bearer tok-one", "Bearer tok-two"}) {
		t.Errorf("Authorization headers = %q, want the rotated token on the second poll", got)
	}
}

func TestHTTPFeedCredentialFileFailsClosedWithoutPollingOrLeaking(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const leak = "leaky-token"
	for name, path := range map[string]string{
		"missing":   filepath.Join(dir, "absent"),
		"empty":     write("empty", " \n"),
		"oversized": write("big", leak+strings.Repeat("x", 4<<10)),
	} {
		t.Run(name, func(t *testing.T) {
			srv, seen := bearerFeedServer(t) // would answer 401, but must not be reached
			src := config.AlertSource{Transport: "http", Endpoint: srv.URL, CredentialFile: path}
			_, err := (&AlertsFeedClient{}).Poll(context.Background(), "prod", src, "")
			if err == nil {
				t.Fatal("Poll succeeded with an unusable credential_file")
			}
			if strings.Contains(err.Error(), leak) || strings.Contains(err.Error(), dir) {
				t.Errorf("error leaks contents or path: %v", err)
			}
			if got := seen(); len(got) != 0 {
				t.Errorf("feed saw requests %q, want none (fail closed)", got)
			}
		})
	}
}

func TestOIDCFeedClientCredentialFilesAreForwardedToTheProvider(t *testing.T) {
	var got oidcclient.Config
	client := &AlertsFeedClient{NewProvider: func(cfg oidcclient.Config, _ oidcclient.Options) (oidcclient.TokenProvider, error) {
		got = cfg
		return &oidcclient.FakeTokenProvider{Current: "tok"}, nil
	}}
	srv, _ := bearerFeedServer(t, "tok")
	src := config.AlertSource{
		Transport: "http", Endpoint: srv.URL,
		OIDC: &config.AlertSourceOIDC{TokenURL: "https://idp.example/token", ClientIDFile: "/run/id", ClientSecretFile: "/run/secret"},
	}
	if _, err := client.Poll(context.Background(), "prod", src, ""); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if got.ClientIDFile != "/run/id" || got.ClientSecretFile != "/run/secret" || got.ClientIDEnv != "" || got.ClientSecretEnv != "" {
		t.Errorf("provider config = %+v, want the *_file credentials and no env names", got)
	}
}
