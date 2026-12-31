package oidcrp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/oidcrp"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
)

const (
	testSecret  = "client-secret-7f3a9d"
	callbackURL = "https://hub.example.test/api/v1/auth/oidc/callback"
)

// harness is a fake provider plus a Client configured for it.
type harness struct {
	idp    *oidcrptest.Provider
	client *oidcrp.Client
}

func newHarness(t *testing.T, appendTOML string) *harness {
	t.Helper()
	idp, err := oidcrptest.New("hub", testSecret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(idp.Close)
	cfg, err := oidcrp.ParseConfig(baseDoc(idp.Issuer(), writeSecret(t, testSecret)) + appendTOML)
	if err != nil {
		t.Fatal(err)
	}
	idp.SetUser(oidcrptest.User{Subject: "sub-1", Username: "ada", Groups: []string{"ops"}})
	return &harness{idp: idp, client: oidcrp.New(cfg)}
}

// signIn runs one sign-in through the fake provider as a browser would.
func (h *harness) signIn(t *testing.T) (*oidcrp.Identity, error) {
	t.Helper()
	start, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ReturnTo: "/runs"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cb, err := h.idp.Authorize(start.AuthURL)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	return h.client.Finish(context.Background(), oidcrp.FinishRequest{
		State: cb.Query().Get("state"), Code: cb.Query().Get("code"), Binding: start.Binding,
	})
}

func TestSignInMapsAVerifiedUserToTheirRole(t *testing.T) {
	h := newHarness(t, "")
	id, err := h.signIn(t)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if id.Role != oidcrp.RoleOperator || id.Subject != "sub-1" || id.Username != "ada" ||
		id.PublicURL != "https://hub.example.test" || id.ReturnTo != "/runs" || id.AuthTime.IsZero() {
		t.Fatalf("identity = %+v", id)
	}
}

func TestForgedSignInResponsesAreRefused(t *testing.T) {
	for name, f := range map[string]oidcrptest.Forgery{
		"wrong issuer":    {Issuer: "https://elsewhere.example.test"},
		"wrong audience":  {Audience: "another-client"},
		"wrong nonce":     {Nonce: "replayed-nonce"},
		"wrong signature": {ForeignKey: true},
		"expired":         {Expired: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "")
			h.idp.SetForgery(f)
			if id, err := h.signIn(t); !errors.Is(err, oidcrp.ErrInvalidToken) {
				t.Fatalf("Finish = %+v, %v; want ErrInvalidToken", id, err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestSignInStateIsSingleUseAndBoundToTheBrowser(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	// begin starts a sign-in on c and plays the browser at the provider.
	begin := func(c *oidcrp.Client) (oidcrp.Start, string) {
		t.Helper()
		start, err := c.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
		if err != nil {
			t.Fatal(err)
		}
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		return start, cb.Query().Get("code")
	}
	start, code := begin(h.client)
	other, _ := begin(h.client)
	// A restarted hub is another Client: it seals under another key.
	old, oldCode := begin(oidcrp.New(h.client.Config()))
	altered := []byte(start.Binding)
	altered[len(altered)/2] ^= 1

	for name, req := range map[string]oidcrp.FinishRequest{
		"no binding":                      {State: start.State, Code: code},
		"another browser's binding":       {State: start.State, Code: code, Binding: other.Binding},
		"an altered binding":              {State: start.State, Code: code, Binding: string(altered)},
		"another sign-in's state":         {State: other.State, Code: code, Binding: start.Binding},
		"a binding from before a restart": {State: old.State, Code: oldCode, Binding: old.Binding},
	} {
		if _, err := h.client.Finish(ctx, req); !errors.Is(err, oidcrp.ErrInvalidState) {
			t.Fatalf("%s: %v, want ErrInvalidState", name, err)
		}
	}
	// Neither those attempts nor a callback the provider refuses spends the
	// sign-in: its own browser finishes it, once.
	if _, err := h.client.Finish(ctx, oidcrp.FinishRequest{State: start.State, Code: "not-a-code", Binding: start.Binding}); !errors.Is(err, oidcrp.ErrProvider) {
		t.Fatalf("a code the provider refuses: %v, want ErrProvider", err)
	}
	own := oidcrp.FinishRequest{State: start.State, Code: code, Binding: start.Binding}
	if _, err := h.client.Finish(ctx, own); err != nil {
		t.Fatalf("the sign-in's own callback: %v", err)
	}
	if _, err := h.client.Finish(ctx, own); !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("replayed callback: %v, want ErrInvalidState", err)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestRacingCallbacksForOneSignInSignInOnce(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	start, err := h.client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	// Two codes the provider honours for the same sign-in, so only the hub
	// can refuse the second.
	errs := make(chan error, 2)
	for range 2 {
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := h.client.Finish(ctx, oidcrp.FinishRequest{State: start.State, Code: cb.Query().Get("code"), Binding: start.Binding})
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, oidcrp.ErrInvalidState) {
		t.Fatalf("racing callbacks = %v and %v, want one sign-in and one ErrInvalidState", first, second)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestSignInStartsThatNeverFinishDoNotBlockLaterSignIns(t *testing.T) {
	h := newHarness(t, "")
	// More than the 4096 unfinished sign-ins that once locked everyone out.
	for i := range 5000 {
		if _, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ReturnTo: "/runs"}); err != nil {
			t.Fatalf("Begin #%d: %v", i, err)
		}
	}
	if _, err := h.signIn(t); err != nil {
		t.Fatalf("sign-in after the unfinished ones: %v", err)
	}
}

func TestASignInExpiresTenMinutesAfterItStarts(t *testing.T) {
	h := newHarness(t, "")
	now := time.Now()
	client := oidcrp.New(h.client.Config(), oidcrp.WithClock(func() time.Time { return now }))
	for _, c := range []struct {
		wait time.Duration
		want error
	}{{10 * time.Minute, nil}, {10*time.Minute + time.Second, oidcrp.ErrInvalidState}} {
		start, err := client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL})
		if err != nil {
			t.Fatal(err)
		}
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(c.wait)
		_, err = client.Finish(context.Background(), oidcrp.FinishRequest{State: start.State, Code: cb.Query().Get("code"), Binding: start.Binding})
		if !errors.Is(err, c.want) {
			t.Fatalf("callback %v after the start: %v, want %v", c.wait, err, c.want)
		}
	}
}

// holdTokenRequest delays the token request that carries code until release
// is closed, and closes reached once that request is waiting.
type holdTokenRequest struct {
	code    string
	reached chan struct{}
	release chan struct{}
}

func (h *holdTokenRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), "code="+h.code) {
			close(h.reached)
			<-h.release
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestARacingCallbackCannotSpendAStateOnceItsUsedEntryIsSwept(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	start0 := time.Now()
	var offset atomic.Int64
	clock := func() time.Time { return start0.Add(time.Duration(offset.Load())) }
	hold := &holdTokenRequest{reached: make(chan struct{}), release: make(chan struct{})}
	client := oidcrp.New(h.client.Config(), oidcrp.WithClock(clock), oidcrp.WithHTTPClient(&http.Client{Transport: hold}))

	start, err := client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	var codes [2]string
	for i := range codes {
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		codes[i] = cb.Query().Get("code")
	}
	hold.code = codes[1]
	finish := func(code string) error {
		_, err := client.Finish(ctx, oidcrp.FinishRequest{State: start.State, Code: code, Binding: start.Binding})
		return err
	}

	// The second callback passes the expiry check just before the sign-in
	// expires and waits at the provider.
	offset.Store(int64(9*time.Minute + 55*time.Second))
	slow := make(chan error, 1)
	go func() { slow <- finish(codes[1]) }()
	<-hold.reached
	if err := finish(codes[0]); err != nil {
		t.Fatalf("first callback: %v", err)
	}

	// Once the sign-in has expired, another sign-in's spend sweeps its entry.
	offset.Store(int64(10*time.Minute + time.Second))
	other, err := client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	cb, err := h.idp.Authorize(other.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Finish(ctx, oidcrp.FinishRequest{State: other.State, Code: cb.Query().Get("code"), Binding: other.Binding}); err != nil {
		t.Fatalf("other sign-in: %v", err)
	}

	close(hold.release)
	if err := <-slow; !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("second callback after the sweep: %v, want ErrInvalidState", err)
	}
}

// A spend reads the clock under the used-state lock, so the expiry check and
// the sweep of used entries are ordered by lock acquisition. Were the time read
// before the lock, a spend that read it just before the sign-in expired could
// take the lock after another spend had swept the sign-in's used entry, and
// accept a replayed code.
//
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestASpendCannotAcceptAReplayWhileAnotherSpendSweepsItsUsedEntry(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	start0 := time.Now()
	var offset atomic.Int64
	// onReplayClock runs once, on the first clock read after it is armed: the
	// replay's read in spend. It returns the time the replay then acts on.
	var onReplayClock atomic.Pointer[func() time.Time]
	clock := func() time.Time {
		if fn := onReplayClock.Swap(nil); fn != nil {
			return (*fn)()
		}
		return start0.Add(time.Duration(offset.Load()))
	}
	hold := &holdTokenRequest{reached: make(chan struct{}), release: make(chan struct{})}
	client := oidcrp.New(h.client.Config(), oidcrp.WithClock(clock), oidcrp.WithHTTPClient(&http.Client{Transport: hold}))
	authorize := func(start oidcrp.Start) string {
		t.Helper()
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		return cb.Query().Get("code")
	}
	finish := func(start oidcrp.Start, code string) error {
		_, err := client.Finish(ctx, oidcrp.FinishRequest{State: start.State, Code: code, Binding: start.Binding})
		return err
	}

	// Sign-in S has two codes; the second is held at the provider.
	s, err := client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	sCodes := [2]string{authorize(s), authorize(s)}
	hold.code = sCodes[1]

	// Sign-in O starts just before S expires.
	offset.Store(int64(9*time.Minute + 55*time.Second))
	o, err := client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
	if err != nil {
		t.Fatal(err)
	}
	oCode := authorize(o)

	replay := make(chan error, 1)
	go func() { replay <- finish(s, sCodes[1]) }()
	select {
	case <-hold.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the held token request never reached the transport")
	}
	if err := finish(s, sCodes[0]); err != nil {
		t.Fatalf("first callback: %v", err)
	}

	// On the replay's clock read in spend, S expires and O finishes. O's spend
	// sweeps S's used entry, unless it has to wait for the replay's spend.
	oDone := make(chan error, 1)
	fn := func() time.Time {
		pre := start0.Add(time.Duration(offset.Load()))
		offset.Store(int64(10*time.Minute + time.Second))
		go func() { oDone <- finish(o, oCode) }()
		select {
		case err := <-oDone:
			oDone <- err
		case <-time.After(300 * time.Millisecond):
		}
		return pre
	}
	onReplayClock.Store(&fn)
	close(hold.release)

	if err := <-replay; !errors.Is(err, oidcrp.ErrInvalidState) {
		t.Fatalf("replayed callback: %v, want ErrInvalidState", err)
	}
	select {
	case err := <-oDone:
		if err != nil {
			t.Fatalf("other sign-in: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the other sign-in never finished")
	}
}

func TestSignInRefusesUnmappedUsersAndAMissingSecondFactor(t *testing.T) {
	t.Run("no mapped group", func(t *testing.T) {
		h := newHarness(t, "")
		h.idp.SetUser(oidcrptest.User{Subject: "sub-2", Groups: []string{"strangers"}})
		if id, err := h.signIn(t); !errors.Is(err, oidcrp.ErrNoAccess) || id == nil || id.Role != "" {
			t.Fatalf("Finish = %+v, %v; want ErrNoAccess with the identity", id, err)
		}
	})
	sf := "[second_factor]\nroles = [\"operator\"]\namr = [\"mfa\"]\n"
	t.Run("second factor missing", func(t *testing.T) {
		h := newHarness(t, sf)
		h.idp.SetUser(oidcrptest.User{Subject: "sub-3", Groups: []string{"ops"}, AMR: []string{"pwd"}})
		if _, err := h.signIn(t); !errors.Is(err, oidcrp.ErrSecondFactorRequired) {
			t.Fatalf("Finish: %v, want ErrSecondFactorRequired", err)
		}
	})
	t.Run("second factor present", func(t *testing.T) {
		h := newHarness(t, sf)
		h.idp.SetUser(oidcrptest.User{Subject: "sub-3", Groups: []string{"ops"}, AMR: []string{"pwd", "mfa"}})
		if id, err := h.signIn(t); err != nil || id.Role != oidcrp.RoleOperator || !id.SecondFactor {
			t.Fatalf("Finish = %+v, %v", id, err)
		}
	})
}

// countDiscovery counts the discovery requests that reach the provider.
type countDiscovery struct{ n atomic.Int32 }

func (c *countDiscovery) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/.well-known/openid-configuration") {
		c.n.Add(1)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestAnUnreachableProviderIsRetriedLazilyAfterABriefPause(t *testing.T) {
	h := newHarness(t, "")
	start0 := time.Now()
	var offset atomic.Int64
	clock := func() time.Time { return start0.Add(time.Duration(offset.Load())) }
	count := &countDiscovery{}
	h.client = oidcrp.New(h.client.Config(), oidcrp.WithClock(clock), oidcrp.WithHTTPClient(&http.Client{Transport: count}))
	begin := func() error {
		_, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL})
		return err
	}

	h.idp.SetDown(true)
	for i := range 3 {
		if err := begin(); !errors.Is(err, oidcrp.ErrUnavailable) {
			t.Fatalf("Begin #%d while down: %v, want ErrUnavailable", i, err)
		}
	}
	// Sign-ins queued behind a failed discovery fail at once instead of
	// each asking the provider again.
	if n := count.n.Load(); n != 1 {
		t.Fatalf("discovery requests while down = %d, want 1", n)
	}
	h.idp.SetDown(false)
	offset.Store(int64(oidcrp.DiscoveryRetryAfter - time.Millisecond))
	if err := begin(); !errors.Is(err, oidcrp.ErrUnavailable) || count.n.Load() != 1 {
		t.Fatalf("Begin within the retry pause: %v after %d discovery requests, want ErrUnavailable after 1", err, count.n.Load())
	}
	offset.Store(int64(oidcrp.DiscoveryRetryAfter))
	if _, err := h.signIn(t); err != nil {
		t.Fatalf("sign-in after recovery: %v", err)
	}
}

func TestACancelledRequestNeitherFailsNorPoisonsDiscovery(t *testing.T) {
	h := newHarness(t, "")
	now := time.Now()
	h.client = oidcrp.New(h.client.Config(), oidcrp.WithClock(func() time.Time { return now }))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	// A browser that closed its tab does not decide whether the shared
	// discovery succeeds.
	if err := h.client.Available(cancelled); err != nil {
		t.Fatalf("Available with a cancelled request: %v, want nil", err)
	}
	h.client = oidcrp.New(h.client.Config(), oidcrp.WithClock(func() time.Time { return now }))
	if _, err := h.client.Begin(cancelled, oidcrp.BeginRequest{RedirectURL: callbackURL}); err != nil {
		t.Fatalf("Begin with a cancelled request: %v, want nil", err)
	}
	// The clock has not moved, so a cached failure would still be served.
	if _, err := h.signIn(t); err != nil {
		t.Fatalf("sign-in after a cancelled request: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Dangerous actions need a recent sign-in
// @spec-drift-reviewed: supervisor-release-control
func TestReauthenticationAsksTheProviderForAFreshLogin(t *testing.T) {
	h := newHarness(t, "")
	for _, force := range []bool{false, true} {
		start, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ForceLogin: force})
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		got := q.Get("prompt") == "login" && q.Has("max_age") && q.Get("max_age") == "0"
		none := !q.Has("prompt") && !q.Has("max_age")
		if (force && !got) || (!force && !none) {
			t.Fatalf("ForceLogin=%v authorization query = %v, want prompt=login and max_age=0 only when forced", force, q)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Dangerous actions need a recent sign-in
func TestASignInWithoutAuthTimeHasNoAuthenticationTime(t *testing.T) {
	h := newHarness(t, "")
	h.idp.SetOmitAuthTime(true)
	id, err := h.signIn(t)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	// The token's issue time says nothing about when the person last
	// authenticated: a silent single sign-on issues a fresh token too.
	if !id.AuthTime.IsZero() {
		t.Fatalf("AuthTime = %v, want zero without an auth_time claim", id.AuthTime)
	}
}

// holdAllTokenRequests holds every token request until release is closed
// and sends on reached as each one starts waiting.
type holdAllTokenRequests struct {
	reached chan struct{}
	release chan struct{}
}

func (h *holdAllTokenRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/token") {
		h.reached <- struct{}{}
		<-h.release
	}
	return http.DefaultTransport.RoundTrip(req)
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Optional OpenID Connect sign-in for people
func TestCodeExchangesBeyondTheCapFailFastWithoutSpendingTheSignIn(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	hold := &holdAllTokenRequests{reached: make(chan struct{}, oidcrp.MaxExchanges+1), release: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(hold.release) }) }
	t.Cleanup(release)
	client := oidcrp.New(h.client.Config(), oidcrp.WithHTTPClient(&http.Client{Transport: hold}))
	finish := func(start oidcrp.Start, code string) error {
		_, err := client.Finish(ctx, oidcrp.FinishRequest{State: start.State, Code: code, Binding: start.Binding})
		return err
	}
	type signIn struct {
		start oidcrp.Start
		code  string
	}
	pending := make([]signIn, oidcrp.MaxExchanges+1)
	for i := range pending {
		start, err := client.Begin(ctx, oidcrp.BeginRequest{RedirectURL: callbackURL})
		if err != nil {
			t.Fatal(err)
		}
		cb, err := h.idp.Authorize(start.AuthURL)
		if err != nil {
			t.Fatal(err)
		}
		pending[i] = signIn{start, cb.Query().Get("code")}
	}

	held := make(chan error, oidcrp.MaxExchanges)
	for _, p := range pending[:oidcrp.MaxExchanges] {
		go func() { held <- finish(p.start, p.code) }()
	}
	for range oidcrp.MaxExchanges {
		<-hold.reached
	}
	extra := pending[oidcrp.MaxExchanges]
	over := make(chan error, 1)
	go func() { over <- finish(extra.start, extra.code) }()
	select {
	case err := <-over:
		if !errors.Is(err, oidcrp.ErrUnavailable) {
			t.Fatalf("exchange beyond the cap: %v, want ErrUnavailable", err)
		}
	case <-hold.reached:
		t.Fatal("an exchange beyond the cap reached the provider")
	case <-time.After(10 * time.Second):
		t.Fatal("an exchange beyond the cap waited instead of failing fast")
	}

	release()
	for range oidcrp.MaxExchanges {
		if err := <-held; err != nil {
			t.Fatalf("held exchange: %v", err)
		}
	}
	// The refused callback did not spend its sign-in: it can be retried.
	if err := finish(extra.start, extra.code); err != nil {
		t.Fatalf("retried callback after the cap freed: %v", err)
	}
}

func TestBeginRefusesACallbackOffTheConfiguredPublicURLs(t *testing.T) {
	h := newHarness(t, "")
	for _, u := range []string{"https://evil.example.test/cb", "http://hub.example.test/cb", "/relative"} {
		if _, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: u}); !errors.Is(err, oidcrp.ErrUnknownPublicURL) {
			t.Fatalf("Begin(%s): %v, want ErrUnknownPublicURL", u, err)
		}
	}
}

func TestBeginRefusesAnOverlongReturnAddress(t *testing.T) {
	h := newHarness(t, "")
	long := "/" + strings.Repeat("a", oidcrp.MaxReturnLen)
	if _, err := h.client.Begin(context.Background(), oidcrp.BeginRequest{RedirectURL: callbackURL, ReturnTo: long}); !errors.Is(err, oidcrp.ErrReturnTooLong) {
		t.Fatalf("Begin(overlong return): %v, want ErrReturnTooLong", err)
	}
}

func TestTheClientSecretNeverReachesAnErrorOrALog(t *testing.T) {
	h := newHarness(t, "")
	// A misbehaving provider echoes the client's credentials in its error.
	h.idp.SetTokenError(`{"error":"invalid_grant","error_description":"bad client ` + testSecret + `"}`)
	_, err := h.signIn(t)
	if !errors.Is(err, oidcrp.ErrProvider) {
		t.Fatalf("Finish: %v, want ErrProvider", err)
	}
	var logged strings.Builder
	slog.New(slog.NewTextHandler(&logged, nil)).Error("sign-in failed", "err", err, "config", h.client.Config())
	_, _ = fmt.Fprintf(&logged, "%v %+v %#v", err, h.client.Config(), h.client.Config())
	if strings.Contains(logged.String(), testSecret) {
		t.Fatalf("the client secret leaked: %s", logged.String())
	}
}
