package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var t0 = time.Date(2025, 10, 9, 9, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// reply is one canned response.
type reply struct {
	status int
	header map[string]string
	body   string
	hang   bool
}

type seenRequest struct {
	url    string
	host   string
	token  string
	header http.Header
}

// fakeNet is the controlled transport: it answers by the bearer token, records
// every request in arrival order and the peak concurrency per host.
type fakeNet struct {
	mu       sync.Mutex
	replies  map[string][]reply
	seen     []seenRequest
	inflight map[string]int
	peak     map[string]int
	delay    time.Duration
}

func newFakeNet() *fakeNet {
	return &fakeNet{replies: map[string][]reply{}, inflight: map[string]int{}, peak: map[string]int{}}
}

// on queues replies for a token; the last one repeats.
func (f *fakeNet) on(token string, rs ...reply) { f.replies[token] = rs }

func (f *fakeNet) RoundTrip(req *http.Request) (*http.Response, error) {
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	f.seen = append(f.seen, seenRequest{url: req.URL.String(), host: req.URL.Host, token: token, header: req.Header.Clone()})
	rs := f.replies[token]
	r := reply{status: 500}
	if len(rs) > 0 {
		r = rs[0]
		if len(rs) > 1 {
			f.replies[token] = rs[1:]
		}
	}
	f.inflight[req.URL.Host]++
	f.peak[req.URL.Host] = max(f.peak[req.URL.Host], f.inflight[req.URL.Host])
	delay := f.delay
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight[req.URL.Host]--
		f.mu.Unlock()
	}()
	if delay > 0 {
		time.Sleep(delay)
	}
	if r.hang {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	h := http.Header{}
	for k, v := range r.header {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: r.status, Header: h, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

func (f *fakeNet) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.seen {
		out = append(out, s.token)
	}
	return out
}

func (f *fakeNet) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = nil
}

func ok(body string) reply { return reply{status: 200, body: body} }

func fakeJWT(accountID string) string {
	payload, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": accountID}})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func oauth(token string, expires time.Time, extra map[string]any) map[string]any {
	e := map[string]any{"type": "oauth", "access": token, "refresh": "refresh-secret-" + token, "expires": expires.UnixMilli()}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func writeAuthStore(t *testing.T, entries map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return writeAuthBytes(t, dir, raw, 0o600)
}

func writeAuthBytes(t *testing.T, dir string, raw []byte, mode os.FileMode) string {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(path, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestSampler(auth string, clock *fakeClock, net *fakeNet) *Sampler {
	return &Sampler{authFile: auth, clock: clock.Now, readAuth: readAuthCredentials, transport: net, pass: passTimeout, attempt: attemptTimeout}
}

func rots(claude, codex []string) Rotations {
	return Rotations{
		{Provider: Anthropic, Members: ids(claude...)},
		{Provider: Codex, Members: ids(codex...)},
	}
}

func claudeBody(five, seven string) string {
	parts := []string{}
	if five != "" {
		parts = append(parts, `"five_hour":`+five)
	}
	if seven != "" {
		parts = append(parts, `"seven_day":`+seven)
	}
	parts = append(parts, `"extra_usage":{"is_enabled":true},"limits":[{"kind":"weekly_scoped","percent":99}]`)
	return "{" + strings.Join(parts, ",") + "}"
}

func cWin(util string, reset time.Time) string {
	if reset.IsZero() {
		return fmt.Sprintf(`{"utilization":%s}`, util)
	}
	return fmt.Sprintf(`{"utilization":%s,"resets_at":%q}`, util, reset.Format(time.RFC3339Nano))
}

func xWin(used string, secs int, reset time.Time) string {
	if reset.IsZero() {
		return fmt.Sprintf(`{"used_percent":%s,"limit_window_seconds":%d}`, used, secs)
	}
	return fmt.Sprintf(`{"used_percent":%s,"limit_window_seconds":%d,"reset_at":%d}`, used, secs, reset.Unix())
}

func codexBody(primary, secondary string) string {
	return `{"plan_type":"plus","email":"private@example.invalid","rate_limit":{"primary_window":` + orNull(primary) + `,"secondary_window":` + orNull(secondary) + `}}`
}

func orNull(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

func member(t *testing.T, s Snapshot, p Provider, label string) Observation {
	t.Helper()
	for _, rot := range s.Rotations {
		if rot.Provider == p {
			for _, o := range rot.Members {
				if o.Member.AccountID == label {
					return o
				}
			}
		}
	}
	t.Fatalf("no member %s/%s in %+v", p, label, s)
	return Observation{}
}

func TestPollSamplesBothFamiliesWithTheProvenRequestsAndOnlyForSelectedMembers(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(time.Hour)
	auth := writeAuthStore(t, map[string]any{
		"anthropic":      oauth("tok-claude-1", exp, nil),
		"anthropic-2":    oauth("tok-claude-2", exp, nil),
		"anthropic-9":    oauth("TRAP-excluded-claude", exp, nil),
		"openai-codex":   oauth(fakeJWT("acct-from-claim"), exp, nil),
		"openai-codex-2": oauth("tok-codex-2", exp, map[string]any{"accountId": "acct-from-entry"}),
		"openai-codex-3": oauth("TRAP-excluded-codex", exp, nil),
	})
	net.on("tok-claude-1", ok(claudeBody(cWin("42.5", t0.Add(3*time.Hour+250*time.Millisecond)), cWin("17", t0.Add(48*time.Hour)))))
	net.on("tok-claude-2", ok(claudeBody("", cWin("63", time.Time{}))))
	// Codex answers by duration, not by slot: the primary slot carries 7 days.
	net.on(fakeJWT("acct-from-claim"), ok(codexBody(xWin("9", 604800, t0.Add(5*24*time.Hour)), xWin("88.25", 18000, t0.Add(30*time.Minute)))))
	net.on("tok-codex-2", ok(codexBody(xWin("71.5", 604800, time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	snap, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex", "openai-codex-2"}), nil, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	for _, tok := range net.tokens() {
		if strings.Contains(tok, "TRAP") {
			t.Fatalf("a credential of an excluded member was used: %q", tok)
		}
	}
	if got := len(net.seen); got != 4 {
		t.Fatalf("%d requests, want one per selected member", got)
	}
	byToken := map[string]seenRequest{}
	for _, r := range net.seen {
		byToken[r.token] = r
	}
	c1 := byToken["tok-claude-1"]
	if c1.url != "https://api.anthropic.com/api/oauth/usage" || c1.header.Get("anthropic-beta") != "oauth-2025-04-20" || c1.header.Get("Accept") != "application/json" {
		t.Errorf("claude request = %+v", c1)
	}
	x1 := byToken[fakeJWT("acct-from-claim")]
	if x1.url != "https://chatgpt.com/backend-api/wham/usage" || x1.header.Get("chatgpt-account-id") != "acct-from-claim" || x1.header.Get("User-Agent") != "pi-multi-pass" {
		t.Errorf("codex request (account from the token claim) = %+v", x1)
	}
	if got := byToken["tok-codex-2"].header.Get("chatgpt-account-id"); got != "acct-from-entry" {
		t.Errorf("account id from the stored entry = %q", got)
	}
	if c1.header.Get("chatgpt-account-id") != "" {
		t.Error("the Claude request carries a Codex header")
	}

	if !snap.PublishedAt.Equal(t0) || snap.FreshFor != 15*time.Minute {
		t.Fatalf("header = %v %v", snap.PublishedAt, snap.FreshFor)
	}
	a1 := member(t, snap, Anthropic, "anthropic")
	if a1.Status != StatusFresh || !a1.Sample.ObservedAt.Equal(t0) {
		t.Fatalf("claude 1 = %+v", a1)
	}
	if w := a1.Sample.FiveHour; !w.Present || w.Utilization != 42.5 || w.NominalReset || w.ResetsAt.UnixMilli() != t0.Add(3*time.Hour+250*time.Millisecond).UnixMilli() {
		t.Errorf("claude 5h = %+v", w)
	}
	if w := a1.Sample.SevenDay; !w.Present || w.Utilization != 17 || w.NominalReset {
		t.Errorf("claude 7d = %+v", w)
	}
	a2 := member(t, snap, Anthropic, "anthropic-2")
	if a2.Sample.FiveHour.Present || !a2.Sample.SevenDay.Present || !a2.Sample.SevenDay.NominalReset || !a2.Sample.SevenDay.ResetsAt.Equal(t0.Add(SevenDay)) {
		t.Errorf("a missing reset is nominal at observed+7d: %+v", a2.Sample)
	}
	x := member(t, snap, Codex, "openai-codex")
	if w := x.Sample.FiveHour; !w.Present || w.Utilization != 88.25 || !w.ResetsAt.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("codex 5h from the secondary slot = %+v", w)
	}
	if w := x.Sample.SevenDay; !w.Present || w.Utilization != 9 {
		t.Errorf("codex 7d from the primary slot = %+v", w)
	}
	x2 := member(t, snap, Codex, "openai-codex-2")
	if x2.Sample.FiveHour.Present || !x2.Sample.SevenDay.Present {
		t.Errorf("a 7d-only response must not invent a 5h window: %+v", x2.Sample)
	}

	raw, err := EncodeSnapshot(snap, t0)
	if err != nil {
		t.Fatalf("the sampled snapshot must be publishable: %v", err)
	}
	if err := snap.Match(rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex", "openai-codex-2"})); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"tok-claude", "TRAP", "refresh-secret", "acct-from", "private@example", "plus"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the snapshot carries %q", secret)
		}
	}
	for _, h := range s.Health() {
		if h.Class != "ok" || !h.Until.IsZero() {
			t.Errorf("health = %+v", h)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Credentials stay read-only
func TestPollNeverWritesOrRefreshesTheAuthStore(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("tok", t0.Add(time.Hour), nil), "openai-codex": map[string]any{"type": "api_key", "key": "sk-live"}})
	before, _ := os.ReadFile(auth)
	infoBefore, _ := os.Stat(auth)
	net.on("tok", ok(claudeBody(cWin("1", time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	if _, err := s.Poll(context.Background(), rots([]string{"anthropic"}, []string{"openai-codex"}), nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(auth)
	infoAfter, _ := os.Stat(auth)
	if !reflect.DeepEqual(before, after) || !infoBefore.ModTime().Equal(infoAfter.ModTime()) || infoAfter.Mode() != infoBefore.Mode() {
		t.Fatal("the poller changed the auth store")
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"tok"}) {
		t.Fatalf("an API-key entry must send no request: %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Credentials stay read-only
func TestPollUnusableCredentialsSendNothingAndAreUnavailable(t *testing.T) {
	clock := &fakeClock{t: t0}
	good := t0.Add(time.Hour)
	cases := map[string]map[string]any{
		"missing":             {},
		"expired":             {"anthropic": oauth("tok", t0.Add(-time.Second), nil)},
		"inside the skew":     {"anthropic": oauth("tok", t0.Add(30*time.Second), nil)},
		"api key":             {"anthropic": map[string]any{"type": "api_key", "key": "tok"}},
		"no expiry":           {"anthropic": map[string]any{"type": "oauth", "access": "tok"}},
		"expiry not a number": {"anthropic": map[string]any{"type": "oauth", "access": "tok", "expires": "soon"}},
		"empty token":         {"anthropic": oauth("", good, nil)},
		"token with space":    {"anthropic": oauth("a b", good, nil)},
		"token with newline":  {"anthropic": oauth("a\nb", good, nil)},
		"entry not object":    {"anthropic": "tok"},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			net := newFakeNet()
			s := newTestSampler(writeAuthStore(t, entries), clock, net)
			snap, err := s.Poll(context.Background(), rots([]string{"anthropic"}, nil), nil, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if len(net.seen) != 0 {
				t.Fatalf("requests were sent on behalf of an unusable credential: %v", net.tokens())
			}
			if o := member(t, snap, Anthropic, "anthropic"); o.Status != StatusUnavailable || o.Sample != nil {
				t.Fatalf("member = %+v", o)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Subscription accounts come from effective stock rotations
func TestPollBaseLoginOnlyRotationsWithNoCredentialAreUnavailableAndSendNothing(t *testing.T) {
	clock := &fakeClock{t: t0}
	base := rots([]string{"anthropic"}, []string{"openai-codex"})
	stores := map[string]func(t *testing.T) string{
		"a store holding neither key": func(t *testing.T) string {
			return writeAuthStore(t, map[string]any{"anthropic-2": oauth("other", t0.Add(time.Hour), nil)})
		},
		"an absent store": func(t *testing.T) string { return filepath.Join(t.TempDir(), "auth.json") },
	}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			auth := store(t)
			net := newFakeNet()
			s := newTestSampler(auth, clock, net)
			snap, err := s.Poll(context.Background(), base, nil, 10*time.Minute)
			if err != nil {
				t.Fatalf("a missing login is not a poll error: %v", err)
			}
			if len(net.seen) != 0 {
				t.Fatalf("requests were sent for a missing login: %v", net.tokens())
			}
			for _, m := range []struct {
				fam   Provider
				label string
			}{{Anthropic, "anthropic"}, {Codex, "openai-codex"}} {
				if o := member(t, snap, m.fam, m.label); o.Status != StatusUnavailable || o.Sample != nil {
					t.Fatalf("%s member = %+v", m.fam, o)
				}
			}
			if got := len(snap.Rotations[0].Members) + len(snap.Rotations[1].Members); got != 2 {
				t.Fatalf("both base logins are published as members, got %d: %+v", got, snap.Rotations)
			}
			if _, err := EncodeSnapshot(snap, clock.Now()); err != nil {
				t.Fatalf("an all-unavailable snapshot must publish: %v", err)
			}
		})
	}

	t.Run("a valid prior sample of the same member is carried stale", func(t *testing.T) {
		net := newFakeNet()
		exp := t0.Add(24 * time.Hour)
		net.on("c1", ok(claudeBody(cWin("40", t0.Add(time.Hour)), "")))
		net.on("x1", ok(codexBody(xWin("30", 18000, t0.Add(2*time.Hour)), "")))
		s := newTestSampler(writeAuthStore(t, map[string]any{"anthropic": oauth("c1", exp, nil), "openai-codex": oauth("x1", exp, nil)}), clock, net)
		first, err := s.Poll(context.Background(), base, nil, 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		original := member(t, first, Anthropic, "anthropic").Sample
		if original == nil {
			t.Fatal("the first pass must read the member")
		}
		net.reset()
		clock.Advance(time.Minute)
		s.authFile = filepath.Join(t.TempDir(), "auth.json") // the login is gone
		second, err := s.Poll(context.Background(), base, &first, 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if len(net.seen) != 0 {
			t.Fatalf("requests = %v", net.tokens())
		}
		for _, m := range []struct {
			fam   Provider
			label string
		}{{Anthropic, "anthropic"}, {Codex, "openai-codex"}} {
			o := member(t, second, m.fam, m.label)
			want := member(t, first, m.fam, m.label).Sample
			if o.Status != StatusStale || !reflect.DeepEqual(o.Sample, want) {
				t.Fatalf("%s carried member = %+v, want stale with %+v", m.fam, o, want)
			}
		}
	})
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Credentials stay read-only
func TestPollRefusesAmbiguousAndUnsafeAuthStores(t *testing.T) {
	clock := &fakeClock{t: t0}
	exp := t0.Add(time.Hour)
	entry := fmt.Sprintf(`{"type":"oauth","access":"tok","refresh":"r","expires":%d}`, exp.UnixMilli())
	good := `{"anthropic":` + entry + `}`
	run := func(t *testing.T, path string) (Snapshot, *fakeNet) {
		net := newFakeNet()
		net.on("tok", ok(claudeBody(cWin("1", time.Time{}), "")))
		snap, err := newTestSampler(path, clock, net).Poll(context.Background(), rots([]string{"anthropic"}, nil), nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return snap, net
	}
	unavailable := func(t *testing.T, path string) {
		t.Helper()
		snap, net := run(t, path)
		if len(net.seen) != 0 || member(t, snap, Anthropic, "anthropic").Status != StatusUnavailable {
			t.Fatalf("requests=%v status=%v", net.tokens(), member(t, snap, Anthropic, "anthropic").Status)
		}
	}
	t.Run("sanity: the same store is read when safe", func(t *testing.T) {
		snap, net := run(t, writeAuthBytes(t, t.TempDir(), []byte(good), 0o600))
		if len(net.seen) != 1 || member(t, snap, Anthropic, "anthropic").Status != StatusFresh {
			t.Fatal("setup does not produce a fresh reading")
		}
	})
	t.Run("repeated key", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(`{"anthropic":`+entry+`,"anthropic":`+entry+`}`), 0o600))
	})
	t.Run("not an object", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(`[`+entry+`]`), 0o600))
	})
	t.Run("trailing value", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(good+good), 0o600))
	})
	t.Run("not json", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(`{`), 0o600))
	})
	t.Run("group readable", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(good), 0o640))
	})
	t.Run("world readable", func(t *testing.T) {
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(good), 0o644))
	})
	t.Run("directory writable by others", func(t *testing.T) {
		dir := t.TempDir()
		path := writeAuthBytes(t, dir, []byte(good), 0o600)
		if err := os.Chmod(dir, 0o770); err != nil {
			t.Fatal(err)
		}
		unavailable(t, path)
	})
	t.Run("oversize", func(t *testing.T) {
		pad := strings.Repeat(" ", maxAuthStoreBytes)
		unavailable(t, writeAuthBytes(t, t.TempDir(), []byte(good+pad), 0o600))
	})
	t.Run("just under the cap is read", func(t *testing.T) {
		pad := strings.Repeat(" ", maxAuthStoreBytes-len(good))
		snap, _ := run(t, writeAuthBytes(t, t.TempDir(), []byte(good+pad), 0o600))
		if member(t, snap, Anthropic, "anthropic").Status != StatusFresh {
			t.Fatal("a store of exactly 64 KiB is within the cap")
		}
	})
	t.Run("missing store", func(t *testing.T) {
		unavailable(t, filepath.Join(t.TempDir(), "auth.json"))
	})
	t.Run("symlinked store", func(t *testing.T) {
		dir := t.TempDir()
		real := writeAuthBytes(t, t.TempDir(), []byte(good), 0o600)
		link := filepath.Join(dir, "auth.json")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		unavailable(t, link)
	})
	t.Run("fifo does not block", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		unavailable(t, path)
	})
	t.Run("a directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		unavailable(t, path)
	})
}

func TestPollRereadsTheStoreToSeeAStockKeeperRefresh(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	dir := t.TempDir()
	write := func(token string, exp time.Time) {
		raw, _ := json.Marshal(map[string]any{"anthropic": oauth(token, exp, nil)})
		writeAuthBytes(t, dir, raw, 0o600)
	}
	write("tok-old", t0.Add(-time.Hour))
	net.on("tok-new", ok(claudeBody(cWin("5", time.Time{}), "")))
	s := newTestSampler(filepath.Join(dir, "auth.json"), clock, net)
	r := rots([]string{"anthropic"}, nil)
	first, err := s.Poll(context.Background(), r, nil, time.Minute)
	if err != nil || member(t, first, Anthropic, "anthropic").Status != StatusUnavailable || len(net.seen) != 0 {
		t.Fatalf("expired credential: %v %v", err, net.tokens())
	}
	write("tok-new", t0.Add(time.Hour))
	clock.Advance(time.Minute)
	second, err := s.Poll(context.Background(), r, &first, time.Minute)
	if err != nil || member(t, second, Anthropic, "anthropic").Status != StatusFresh || !reflect.DeepEqual(net.tokens(), []string{"tok-new"}) {
		t.Fatalf("refreshed credential: %v %v", err, net.tokens())
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readings identify their windows by length
func TestClaudeWindowNormalization(t *testing.T) {
	good5, good7 := cWin("40", t0.Add(time.Hour)), cWin("12.5", t0.Add(24*time.Hour))
	ok := map[string]string{
		"both":                         claudeBody(good5, good7),
		"five hour only":               claudeBody(good5, ""),
		"seven day only":               claudeBody("", good7),
		"bounds are inclusive":         claudeBody(cWin("0", t0.Add(time.Hour)), cWin("100", t0.Add(time.Hour))),
		"reset in the past":            claudeBody(cWin("40", t0.Add(-time.Hour)), ""),
		"reset at the window length":   claudeBody(cWin("40", t0.Add(FiveHour)), ""),
		"null window next to a good":   `{"five_hour":null,"seven_day":` + good7 + `}`,
		"window without a utilization": `{"five_hour":{"resets_at":"` + t0.Add(time.Hour).Format(time.RFC3339) + `"},"seven_day":` + good7 + `}`,
		"window with null utilization": `{"five_hour":{"utilization":null},"seven_day":` + good7 + `}`,
	}
	for name, body := range ok {
		t.Run("accepts "+name, func(t *testing.T) {
			s, err := claudeAdapter{}.parse([]byte(body), t0)
			if err != nil || (!s.FiveHour.Present && !s.SevenDay.Present) {
				t.Fatalf("parse = %+v, %v", s, err)
			}
		})
	}
	bad := map[string]string{
		"empty object":             `{}`,
		"both windows null":        `{"five_hour":null,"seven_day":null}`,
		"only unknown windows":     `{"seven_day_opus":` + good7 + `}`,
		"percent over 100":         claudeBody(cWin("100.01", t0.Add(time.Hour)), ""),
		"negative percent":         claudeBody(cWin("-0.1", t0.Add(time.Hour)), ""),
		"percent overflows":        claudeBody(cWin("1e999", t0.Add(time.Hour)), ""),
		"one window bad, one good": claudeBody(cWin("101", t0.Add(time.Hour)), good7),
		"reset not a timestamp":    `{"five_hour":{"utilization":1,"resets_at":"soon"}}`,
		"reset a number":           `{"five_hour":{"utilization":1,"resets_at":1760000000}}`,
		"reset at the epoch":       `{"five_hour":{"utilization":1,"resets_at":"1970-01-01T00:00:00Z"}}`,
		"reset later than window":  claudeBody(cWin("1", t0.Add(FiveHour+time.Millisecond)), ""),
		"seven day reset too late": claudeBody("", cWin("1", t0.Add(SevenDay+time.Second))),
		"window not an object":     `{"five_hour":12}`,
		"body an array":            `[]`,
		"body not json":            `<html>`,
		"body null":                `null`,
	}
	for name, body := range bad {
		t.Run("rejects "+name, func(t *testing.T) {
			if s, err := (claudeAdapter{}).parse([]byte(body), t0); err == nil {
				t.Fatalf("accepted: %+v", s)
			}
		})
	}
}

func TestClaudeUsesObservedPlusLengthForAMissingReset(t *testing.T) {
	s, err := claudeAdapter{}.parse([]byte(claudeBody(cWin("3", time.Time{}), cWin("4", time.Time{}))), t0)
	if err != nil {
		t.Fatal(err)
	}
	if !s.FiveHour.NominalReset || !s.FiveHour.ResetsAt.Equal(t0.Add(FiveHour)) || !s.SevenDay.NominalReset || !s.SevenDay.ResetsAt.Equal(t0.Add(SevenDay)) {
		t.Fatalf("sample = %+v", s)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readings identify their windows by length
func TestCodexWindowNormalization(t *testing.T) {
	five, seven := xWin("40", 18000, t0.Add(time.Hour)), xWin("12", 604800, t0.Add(24*time.Hour))
	okBodies := map[string]string{
		"five then seven":        codexBody(five, seven),
		"seven then five":        codexBody(seven, five),
		"seven only":             codexBody(seven, ""),
		"five only in secondary": codexBody("", five),
		"unknown length ignored": codexBody(xWin("99", 3600, t0.Add(time.Minute)), seven),
		"missing reset":          codexBody(xWin("40", 18000, time.Time{}), ""),
		"reset in the past":      codexBody(xWin("40", 18000, t0.Add(-time.Hour)), ""),
		"bounds inclusive":       codexBody(xWin("0", 18000, t0.Add(time.Hour)), xWin("100", 604800, t0.Add(time.Hour))),
	}
	for name, body := range okBodies {
		t.Run("accepts "+name, func(t *testing.T) {
			s, err := codexAdapter{}.parse([]byte(body), t0)
			if err != nil || (!s.FiveHour.Present && !s.SevenDay.Present) {
				t.Fatalf("parse = %+v, %v", s, err)
			}
		})
	}
	s, _ := codexAdapter{}.parse([]byte(codexBody(seven, five)), t0)
	if s.FiveHour.Utilization != 40 || s.SevenDay.Utilization != 12 {
		t.Fatalf("windows are classified by length, not slot: %+v", s)
	}
	bad := map[string]string{
		"empty object":                 `{}`,
		"rate limit null":              `{"rate_limit":null}`,
		"no windows":                   codexBody("", ""),
		"unknown length only":          codexBody(xWin("40", 86400, t0.Add(time.Hour)), ""),
		"stock tolerance is not exact": codexBody(xWin("40", 18060, t0.Add(time.Hour)), ""),
		"fractional length":            codexBody(`{"used_percent":4,"limit_window_seconds":18000.5}`, ""),
		"no length":                    codexBody(`{"used_percent":4,"reset_at":1}`, ""),
		"two five hour windows":        codexBody(five, xWin("41", 18000, t0.Add(time.Hour))),
		"used percent missing":         codexBody(`{"limit_window_seconds":18000}`, ""),
		"used percent string":          codexBody(`{"used_percent":"4","limit_window_seconds":18000}`, ""),
		"used percent over 100":        codexBody(xWin("100.5", 18000, t0.Add(time.Hour)), ""),
		"used percent negative":        codexBody(xWin("-1", 18000, t0.Add(time.Hour)), ""),
		"used percent overflows":       codexBody(xWin("1e999", 18000, t0.Add(time.Hour)), ""),
		"one known window bad":         codexBody(xWin("101", 18000, t0.Add(time.Hour)), seven),
		"reset a string":               codexBody(`{"used_percent":4,"limit_window_seconds":18000,"reset_at":"1760000000"}`, ""),
		"reset negative":               codexBody(`{"used_percent":4,"limit_window_seconds":18000,"reset_at":-5}`, ""),
		"reset zero":                   codexBody(`{"used_percent":4,"limit_window_seconds":18000,"reset_at":0}`, ""),
		"reset later than window":      codexBody(xWin("4", 18000, t0.Add(FiveHour+time.Second)), ""),
		"body array":                   `[]`,
		"body not json":                `nope`,
	}
	for name, body := range bad {
		t.Run("rejects "+name, func(t *testing.T) {
			if s, err := (codexAdapter{}).parse([]byte(body), t0); err == nil {
				t.Fatalf("accepted: %+v", s)
			}
		})
	}
}

func TestCodexAccountClaimReadsOnlyTheDocumentedClaim(t *testing.T) {
	if got := codexAccountClaim(fakeJWT("acct-1")); got != "acct-1" {
		t.Fatalf("claim = %q", got)
	}
	for _, tok := range []string{"", "plain-token", "a.b", "a.!!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte(`{"chatgpt_account_id":"top-level"}`)) + ".c", "a." + base64.RawURLEncoding.EncodeToString([]byte(`[]`)) + ".c"} {
		if got := codexAccountClaim(tok); got != "" {
			t.Errorf("%q: claim = %q", tok, got)
		}
	}
}

func TestPollRequestsAreSequentialPerFamilyAndRespectTheTransportBounds(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	net.delay = 2 * time.Millisecond
	exp := t0.Add(time.Hour)
	entries := map[string]any{}
	var claude, codex []string
	for i := range 6 {
		c, x := fmt.Sprintf("anthropic-%d", i+2), fmt.Sprintf("openai-codex-%d", i+2)
		entries[c], entries[x] = oauth("tc"+c, exp, nil), oauth("tx"+x, exp, nil)
		net.on("tc"+c, ok(claudeBody(cWin("1", time.Time{}), "")))
		net.on("tx"+x, ok(codexBody(xWin("1", 18000, time.Time{}), "")))
		claude, codex = append(claude, c), append(codex, x)
	}
	s := newTestSampler(writeAuthStore(t, entries), clock, net)
	snap, err := s.Poll(context.Background(), rots(claude, codex), nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for host, peak := range net.peak {
		if peak != 1 {
			t.Errorf("%s had %d requests in flight", host, peak)
		}
	}
	var order []string
	for _, r := range net.seen {
		if r.host == "api.anthropic.com" {
			order = append(order, strings.TrimPrefix(r.token, "tc"))
		}
	}
	if !reflect.DeepEqual(order, claude) {
		t.Errorf("claude order = %v, want rotation order %v", order, claude)
	}
	if len(net.seen) != 12 {
		t.Errorf("one attempt per member: %d requests", len(net.seen))
	}
	for _, rot := range snap.Rotations {
		for _, o := range rot.Members {
			if o.Status != StatusFresh {
				t.Errorf("%s = %v", o.Member.AccountID, o.Status)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestPollPerFamilyCooldownOnRetryAfter(t *testing.T) {
	exp := t0.Add(72 * time.Hour)
	setup := func(t *testing.T) (*Sampler, *fakeNet, *fakeClock, string) {
		clock := &fakeClock{t: t0}
		net := newFakeNet()
		auth := writeAuthStore(t, map[string]any{
			"anthropic": oauth("c1", exp, nil), "anthropic-2": oauth("c2", exp, nil),
			"openai-codex": oauth("x1", exp, nil), "openai-codex-2": oauth("x2", exp, nil),
		})
		net.on("x1", ok(codexBody(xWin("2", 18000, time.Time{}), "")))
		net.on("x2", ok(codexBody(xWin("3", 18000, time.Time{}), "")))
		net.on("c2", ok(claudeBody(cWin("4", time.Time{}), "")))
		return newTestSampler(auth, clock, net), net, clock, auth
	}
	r := rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex", "openai-codex-2"})
	for _, tc := range []struct {
		name   string
		status int
		header func(now time.Time) string
		until  func(now time.Time) time.Time
		class  string
	}{
		{"429 integer seconds", 429, func(time.Time) string { return "120" }, func(n time.Time) time.Time { return n.Add(120 * time.Second) }, "throttled"},
		{"503 integer seconds", 503, func(time.Time) string { return "45" }, func(n time.Time) time.Time { return n.Add(45 * time.Second) }, "throttled"},
		{"429 http date", 429, func(n time.Time) string { return n.Add(10 * time.Minute).UTC().Format(http.TimeFormat) }, func(n time.Time) time.Time { return n.Add(10 * time.Minute) }, "throttled"},
		{"a long delay is honored", 429, func(time.Time) string { return "86400" }, func(n time.Time) time.Time { return n.Add(24 * time.Hour) }, "throttled"},
		{"no header uses failure backoff", 429, func(time.Time) string { return "" }, func(n time.Time) time.Time { return n.Add(30 * time.Second) }, "throttled"},
		{"malformed header uses failure backoff", 503, func(time.Time) string { return "soon" }, func(n time.Time) time.Time { return n.Add(30 * time.Second) }, "throttled"},
		{"negative seconds are not a delay", 429, func(time.Time) string { return "-1" }, func(n time.Time) time.Time { return n.Add(30 * time.Second) }, "throttled"},
		{"unrepresentable delay suppresses at the longest backoff", 429, func(time.Time) string { return "99999999999999999999" }, func(n time.Time) time.Time { return n.Add(backoffCap) }, "suppressed"},
		{"a delay past the interchange range suppresses", 429, func(time.Time) string { return "400000000000" }, func(n time.Time) time.Time { return n.Add(backoffCap) }, "suppressed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, net, clock, _ := setup(t)
			hdr := map[string]string{}
			if h := tc.header(t0); h != "" {
				hdr["Retry-After"] = h
			}
			net.on("c1", reply{status: tc.status, header: hdr, body: "denied: secret-detail"})
			snap, err := s.Poll(context.Background(), r, nil, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if got := net.tokens(); !reflect.DeepEqual(sorted(got), []string{"c1", "x1", "x2"}) {
				t.Fatalf("requests = %v: the throttled family stops, the other continues", got)
			}
			h := s.Health()
			if h[0].Class != tc.class || !h[0].Until.Equal(tc.until(t0)) || h[1].Class != "ok" || !h[1].Until.IsZero() {
				t.Fatalf("health = %+v", h)
			}
			if o := member(t, snap, Anthropic, "anthropic-2"); o.Status != StatusUnavailable {
				t.Fatalf("the unattempted member = %+v", o)
			}
			if strings.Contains(fmt.Sprint(h), "secret-detail") {
				t.Fatal("health carries a response body")
			}

			// Still cooling: no request for the family on later passes, however
			// the rotation changed; the other family is unaffected.
			net.reset()
			clock.Advance(time.Second)
			grown := rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex"})
			if _, err := s.Poll(context.Background(), grown, &snap, time.Minute); err != nil {
				t.Fatal(err)
			}
			if got := net.tokens(); !reflect.DeepEqual(got, []string{"x1"}) {
				t.Fatalf("requests while cooling = %v", got)
			}
			if s.Health()[0].Class != "cooldown" {
				t.Fatalf("class = %q", s.Health()[0].Class)
			}

			// At the instant the family is asked again, starting with the first
			// unattempted member after the failed one.
			net.reset()
			net.on("c1", ok(claudeBody(cWin("9", time.Time{}), "")))
			clock.Advance(tc.until(t0).Sub(clock.Now()))
			if _, err := s.Poll(context.Background(), r, &snap, time.Minute); err != nil {
				t.Fatal(err)
			}
			if got := net.tokens(); len(got) != 4 || sorted(got)[0] != "c1" {
				t.Fatalf("requests after the cooldown = %v", got)
			}
		})
	}
}

func sorted(in []string) []string {
	out := append([]string{}, in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestPollFailureBackoffDoublesToTheCapAndResetsOnSuccess(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(48*time.Hour), nil)})
	s := newTestSampler(auth, clock, net)
	r := rots([]string{"anthropic"}, nil)
	net.on("c1", reply{status: 500, body: "boom"})
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	var prev *Snapshot
	for i, d := range want {
		snap, err := s.Poll(context.Background(), r, prev, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		prev = &snap
		if h := s.Health()[0]; h.Class != "backoff" || !h.Until.Equal(clock.Now().Add(d)) {
			t.Fatalf("failure %d: health = %+v, want until now+%v", i+1, h, d)
		}
		clock.Advance(d - time.Nanosecond)
		net.reset()
		if _, err := s.Poll(context.Background(), r, prev, time.Minute); err != nil || len(net.seen) != 0 {
			t.Fatalf("failure %d: a request was sent a nanosecond early", i+1)
		}
		clock.Advance(time.Nanosecond)
	}
	net.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	if _, err := s.Poll(context.Background(), r, prev, time.Minute); err != nil {
		t.Fatal(err)
	}
	if h := s.Health()[0]; h.Class != "ok" || !h.Until.IsZero() {
		t.Fatalf("after success: %+v", h)
	}
	net.on("c1", reply{status: 500})
	if _, err := s.Poll(context.Background(), r, prev, time.Minute); err != nil {
		t.Fatal(err)
	}
	if h := s.Health()[0]; !h.Until.Equal(clock.Now().Add(30 * time.Second)) {
		t.Fatalf("success must reset the failure count: %+v", h)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestPollFailureKindsNeverBecomeFreshReadings(t *testing.T) {
	big := `{"five_hour":{"utilization":1},"pad":"` + strings.Repeat("x", maxResponseBytes) + `"}`
	cases := map[string]reply{
		"server error":      {status: 500, body: "x"},
		"redirect":          {status: 302, header: map[string]string{"Location": "https://elsewhere.invalid/"}},
		"not found":         {status: 404},
		"empty success":     {status: 200},
		"no window":         ok(`{}`),
		"invalid percent":   ok(claudeBody(cWin("120", time.Time{}), "")),
		"not json":          ok(`<html>`),
		"oversize response": ok(big),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{t: t0}
			net := newFakeNet()
			auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil), "anthropic-2": oauth("c2", t0.Add(time.Hour), nil)})
			net.on("c1", r)
			s := newTestSampler(auth, clock, net)
			snap, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-2"}, nil), nil, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if got := net.tokens(); !reflect.DeepEqual(got, []string{"c1"}) {
				t.Fatalf("requests = %v: no redirect is followed, no retry, and the family stops", got)
			}
			for _, o := range snap.Rotations[0].Members {
				if o.Status != StatusUnavailable || o.Sample != nil {
					t.Fatalf("%s = %+v", o.Member.AccountID, o)
				}
			}
			if h := s.Health()[0]; h.Class != "backoff" || !h.Until.Equal(t0.Add(30*time.Second)) {
				t.Fatalf("health = %+v", h)
			}
		})
	}
}

func TestPollRejectedCredentialOnlyAffectsThatMember(t *testing.T) {
	for _, status := range []int{401, 403} {
		clock := &fakeClock{t: t0}
		net := newFakeNet()
		auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil), "anthropic-2": oauth("c2", t0.Add(time.Hour), nil)})
		net.on("c1", reply{status: status})
		net.on("c2", ok(claudeBody(cWin("7", time.Time{}), "")))
		s := newTestSampler(auth, clock, net)
		snap, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-2"}, nil), nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if member(t, snap, Anthropic, "anthropic").Status != StatusUnavailable || member(t, snap, Anthropic, "anthropic-2").Status != StatusFresh {
			t.Fatalf("status %d: %+v", status, snap.Rotations[0])
		}
		if h := s.Health()[0]; h.Class != "rejected" || !h.Until.IsZero() {
			t.Fatalf("a rejected token is not a provider outage: %+v", h)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery follows login and logout
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Each polled account is in exactly one state each poll
func TestPollCarriesOnlyTheExactSameMembersLastValidSampleAsStale(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{
		"anthropic":      oauth("c1", t0.Add(24*time.Hour), nil),
		"anthropic-2":    oauth("c2", t0.Add(24*time.Hour), nil),
		"openai-codex":   oauth("x1", t0.Add(24*time.Hour), nil),
		"openai-codex-2": oauth("x2", t0.Add(24*time.Hour), nil),
	})
	net.on("c1", ok(claudeBody(cWin("40", t0.Add(time.Hour)), cWin("10", t0.Add(48*time.Hour)))))
	net.on("c2", ok(claudeBody("", cWin("20", t0.Add(24*time.Hour)))))
	net.on("x1", ok(codexBody(xWin("30", 18000, t0.Add(2*time.Hour)), "")))
	net.on("x2", ok(codexBody(xWin("50", 18000, t0.Add(2*time.Hour)), "")))
	s := newTestSampler(auth, clock, net)
	r := rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex", "openai-codex-2"})
	first, err := s.Poll(context.Background(), r, nil, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	original := member(t, first, Anthropic, "anthropic").Sample
	clock.Advance(5 * time.Minute)
	net.on("c1", reply{status: 401})
	net.on("c2", ok(claudeBody(cWin("21", t0.Add(4*time.Hour)), ""))) // a later success replaces the whole sample
	net.on("x1", reply{status: 500})
	net.on("x2", ok(codexBody(xWin("51", 18000, t0.Add(3*time.Hour)), "")))
	second, err := s.Poll(context.Background(), r, &first, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c1 := member(t, second, Anthropic, "anthropic")
	if c1.Status != StatusStale || !reflect.DeepEqual(c1.Sample, original) {
		t.Fatalf("a failed member keeps its original sample, reset and timestamps: %+v", c1)
	}
	c2 := member(t, second, Anthropic, "anthropic-2")
	if c2.Status != StatusFresh || c2.Sample.SevenDay.Present || c2.Sample.FiveHour.Utilization != 21 || !c2.Sample.ObservedAt.Equal(clock.Now()) {
		t.Fatalf("a later success replaces the entire sample: %+v", c2)
	}
	if x1 := member(t, second, Codex, "openai-codex"); x1.Status != StatusStale || x1.Sample.ObservedAt.Equal(clock.Now()) {
		t.Fatalf("codex carry = %+v", x1)
	}

	// Equal labels in different families, and a member whose selector changed,
	// never inherit a reading.
	clock.Advance(time.Minute)
	net.on("c1", reply{status: 500})
	net.on("x1", reply{status: 500})
	swapped := Rotations{
		{Provider: Anthropic, Members: []MemberID{{"anthropic", "anthropic-renamed"}, {"anthropic-2", "anthropic-2"}}},
		{Provider: Codex, Members: []MemberID{{"anthropic", "openai-codex"}, {"openai-codex-2", "openai-codex-2"}}},
	}
	third, err := s.Poll(context.Background(), swapped, &second, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if o := third.Rotations[0].Members[0]; o.Status != StatusUnavailable || o.Sample != nil {
		t.Fatalf("same account id with another selector inherited a sample: %+v", o)
	}
	if o := third.Rotations[1].Members[0]; o.Status != StatusUnavailable || o.Sample != nil {
		t.Fatalf("a member relabeled within its family inherited a sample: %+v", o)
	}
	raw, err := EncodeSnapshot(third, clock.Now())
	if err != nil {
		t.Fatalf("a snapshot built from carried samples must publish: %v", err)
	}
	if strings.Contains(string(raw), "secret") {
		t.Fatal("secret in the snapshot")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#An unusable or unmatched snapshot yields no fresh readings
func TestPollCarryIgnoresAPreviousSnapshotItCannotTrust(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil)})
	net.on("c1", reply{status: 500})
	s := newTestSampler(auth, clock, net)
	bad := Snapshot{Rotations: []RotationObservation{{Provider: Anthropic, Members: []Observation{{
		Member: MemberID{"anthropic", "anthropic"}, Status: StatusFresh,
		Sample: &Sample{ObservedAt: t0.Add(time.Hour), FiveHour: Window{Utilization: 500, Present: true, ResetsAt: t0}},
	}}}}}
	snap, err := s.Poll(context.Background(), rots([]string{"anthropic"}, nil), &bad, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if o := member(t, snap, Anthropic, "anthropic"); o.Status != StatusUnavailable || o.Sample != nil {
		t.Fatalf("an invalid previous sample was carried: %+v", o)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery follows login and logout
func TestPollMembershipLifecycleOverFakeClockPasses(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(24 * time.Hour)
	auth := writeAuthStore(t, map[string]any{
		"anthropic": oauth("c1", exp, nil), "anthropic-2": oauth("c2", exp, nil),
		"openai-codex": oauth("x1", exp, nil),
	})
	net.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	net.on("c2", ok(claudeBody(cWin("2", time.Time{}), "")))
	net.on("x1", ok(codexBody(xWin("3", 18000, time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	pass := func(r Rotations, prev *Snapshot) Snapshot {
		t.Helper()
		net.reset()
		clock.Advance(5 * time.Minute)
		snap, err := s.Poll(context.Background(), r, prev, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	one := pass(rots([]string{"anthropic"}, []string{"openai-codex"}), nil)
	if got := len(one.Rotations[0].Members); got != 1 || sorted(net.tokens())[0] != "c1" {
		t.Fatalf("before the login: %+v %v", one.Rotations[0], net.tokens())
	}
	two := pass(rots([]string{"anthropic", "anthropic-2"}, []string{"openai-codex"}), &one)
	if got := two.Rotations[0].Members; len(got) != 2 || got[1].Member.AccountID != "anthropic-2" || got[1].Status != StatusFresh {
		t.Fatalf("next pass after the login: %+v", got)
	}
	three := pass(rots([]string{"anthropic"}, []string{"openai-codex"}), &two)
	if got := three.Rotations[0].Members; len(got) != 1 {
		t.Fatalf("after the logout the member is gone from the snapshot: %+v", got)
	}
	for _, tok := range net.tokens() {
		if tok == "c2" {
			t.Fatal("a logged-out member was still requested although its credential is in the store")
		}
	}
	// An empty rotation is published as an empty array and sends nothing.
	empty := pass(rots(nil, nil), &three)
	if len(net.seen) != 0 || empty.Rotations[0].Members == nil || len(empty.Rotations[1].Members) != 0 {
		t.Fatalf("empty rotations: %+v requests=%v", empty, net.tokens())
	}
	if _, err := EncodeSnapshot(empty, clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestPollKeepsEqualLabelsOfTheTwoFamiliesApart(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(time.Hour)
	auth := writeAuthStore(t, map[string]any{"slot-a": oauth("c1", exp, nil), "slot-x": oauth("x1", exp, nil)})
	net.on("c1", ok(claudeBody(cWin("11", time.Time{}), "")))
	net.on("x1", reply{status: 500})
	s := newTestSampler(auth, clock, net)
	r := Rotations{
		{Provider: Anthropic, Members: []MemberID{{"primary", "slot-a"}}},
		{Provider: Codex, Members: []MemberID{{"primary", "slot-x"}}},
	}
	snap, err := s.Poll(context.Background(), r, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a, x := snap.Rotations[0].Members[0], snap.Rotations[1].Members[0]
	if a.Status != StatusFresh || x.Status != StatusUnavailable {
		t.Fatalf("a=%+v x=%+v", a, x)
	}
}

func TestPollPassDeadlineLeavesACursorAtTheFirstUnattemptedMember(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(time.Hour)
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", exp, nil), "anthropic-2": oauth("c2", exp, nil), "anthropic-3": oauth("c3", exp, nil)})
	net.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	net.on("c2", reply{hang: true}, ok(claudeBody(cWin("2", time.Time{}), "")))
	net.on("c3", ok(claudeBody(cWin("3", time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	s.pass = 80 * time.Millisecond
	r := rots([]string{"anthropic", "anthropic-2", "anthropic-3"}, nil)
	snap, err := s.Poll(context.Background(), r, nil, time.Hour)
	if err != nil {
		t.Fatalf("an internal timeout still yields a snapshot: %v", err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c1", "c2"}) {
		t.Fatalf("requests = %v", got)
	}
	statuses := []Status{member(t, snap, Anthropic, "anthropic").Status, member(t, snap, Anthropic, "anthropic-2").Status, member(t, snap, Anthropic, "anthropic-3").Status}
	if !reflect.DeepEqual(statuses, []Status{StatusFresh, StatusUnavailable, StatusUnavailable}) {
		t.Fatalf("statuses = %v: unfinished members are unreadable, never fresh", statuses)
	}
	if h := s.Health()[0]; h.Class != "deadline" || !h.Until.IsZero() {
		t.Fatalf("an internal timeout is not a provider failure: %+v", h)
	}
	net.reset()
	s.pass = passTimeout
	clock.Advance(time.Minute)
	if _, err := s.Poll(context.Background(), r, &snap, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c2", "c3", "c1"}) {
		t.Fatalf("the next pass must restart at the first unattempted member: %v", got)
	}
	net.reset()
	clock.Advance(time.Minute)
	if _, err := s.Poll(context.Background(), r, &snap, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c1", "c2", "c3"}) {
		t.Fatalf("a completed pass returns to rotation order: %v", got)
	}
}

func TestPollCursorSkipsAMemberThatLeftTheRotation(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(time.Hour)
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", exp, nil), "anthropic-2": oauth("c2", exp, nil), "anthropic-3": oauth("c3", exp, nil)})
	net.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	net.on("c2", reply{hang: true})
	net.on("c3", ok(claudeBody(cWin("3", time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	s.pass = 60 * time.Millisecond
	if _, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-2", "anthropic-3"}, nil), nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	net.reset()
	s.pass = passTimeout
	if _, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-3"}, nil), nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c3", "c1"}) {
		t.Fatalf("the cursor moves to the next unattempted member still in the rotation: %v", got)
	}
}

func TestPollAttemptTimeoutIsAProviderFailure(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil), "anthropic-2": oauth("c2", t0.Add(time.Hour), nil)})
	net.on("c1", reply{hang: true})
	s := newTestSampler(auth, clock, net)
	s.attempt = 30 * time.Millisecond
	snap, err := s.Poll(context.Background(), rots([]string{"anthropic", "anthropic-2"}, nil), nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c1"}) {
		t.Fatalf("requests = %v", got)
	}
	if h := s.Health()[0]; h.Class != "backoff" || !h.Until.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("health = %+v", h)
	}
	if member(t, snap, Anthropic, "anthropic").Status != StatusUnavailable {
		t.Fatal("a timed-out request produced a reading")
	}
}

func TestPollCancellationEndsThePassWithoutASnapshot(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil)})
	net.on("c1", reply{hang: true})
	s := newTestSampler(auth, clock, net)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			net.mu.Lock()
			n := len(net.seen)
			net.mu.Unlock()
			if n > 0 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	snap, err := s.Poll(ctx, rots([]string{"anthropic"}, nil), nil, time.Hour)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(snap, Snapshot{}) {
		t.Fatalf("Poll = %+v, %v", snap, err)
	}
	if h := s.Health()[0]; !h.Until.IsZero() {
		t.Fatalf("a cancellation must not start a cooldown: %+v", h)
	}
	pre, cancel2 := context.WithCancel(context.Background())
	cancel2()
	net.reset()
	if _, err := s.Poll(pre, rots([]string{"anthropic"}, nil), nil, time.Hour); !errors.Is(err, context.Canceled) || len(net.seen) != 0 {
		t.Fatalf("an already canceled pass sends nothing: %v %v", err, net.tokens())
	}
}

func TestPollCallerDeadlineIsAnInternalTimeoutNotACancellation(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil)})
	net.on("c1", reply{hang: true})
	s := newTestSampler(auth, clock, net)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	snap, err := s.Poll(ctx, rots([]string{"anthropic"}, nil), nil, time.Hour)
	if err != nil || member(t, snap, Anthropic, "anthropic").Status != StatusUnavailable {
		t.Fatalf("Poll = %+v, %v", snap, err)
	}
}

func TestPollRejectsArgumentsItCannotPublish(t *testing.T) {
	clock := &fakeClock{t: t0}
	s := newTestSampler(writeAuthStore(t, nil), clock, newFakeNet())
	dup := rots([]string{"a", "b"}, nil)
	dup[0].Members[1].PiProvider = "a"
	over := rots(nil, nil)
	for i := range 17 {
		over[0].Members = append(over[0].Members, MemberID{fmt.Sprintf("m%d", i), fmt.Sprintf("m%d", i)})
	}
	repeated := append(rots(nil, nil), Rotation{Provider: Anthropic, Members: []MemberID{}})
	unpolled := Rotations{{Provider: ProviderGoogleAIUltra, Members: []MemberID{}}}
	cases := map[string]struct {
		r     Rotations
		stale time.Duration
	}{
		"zero rotations":      {Rotations{}, time.Minute},
		"duplicate selector":  {dup, time.Minute},
		"over the limit":      {over, time.Minute},
		"repeated family":     {repeated, time.Minute},
		"family not polled":   {unpolled, time.Minute},
		"negative staleAfter": {rots(nil, nil), -time.Second},
		"staleAfter too big":  {rots(nil, nil), MaxFreshFor + time.Millisecond},
	}
	for name, c := range cases {
		snap, err := s.Poll(context.Background(), c.r, nil, c.stale)
		if err != ErrPollInvalid || !reflect.DeepEqual(snap, Snapshot{}) {
			t.Errorf("%s: %+v, %v", name, snap, err)
		}
	}
	if snap, err := s.Poll(context.Background(), rots(nil, nil), nil, MaxFreshFor); err != nil || snap.FreshFor != MaxFreshFor {
		t.Errorf("the largest bound is accepted: %v %v", snap.FreshFor, err)
	}
}

func TestPollAgesAReadingOlderThanTheBoundAtPublication(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil)})
	net.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	// The clock moves during the pass: the sample is stamped at completion.
	s := newTestSampler(auth, clock, net)
	calls := 0
	s.clock = func() time.Time {
		calls++
		return t0.Add(time.Duration(calls) * time.Second)
	}
	snap, err := s.Poll(context.Background(), rots([]string{"anthropic"}, nil), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	o := member(t, snap, Anthropic, "anthropic")
	if o.Status != StatusStale || o.Sample == nil || snap.FreshFor != 0 {
		t.Fatalf("with a zero bound nothing is fresh: %+v", o)
	}
	if o.Sample.ObservedAt.After(snap.PublishedAt) {
		t.Fatal("published before it was sampled")
	}
	if _, err := EncodeSnapshot(snap, snap.PublishedAt); err != nil {
		t.Fatal(err)
	}
}

func TestProviderSamplerUsesTheHardWiredProductionTransportAndTheEnvironmentProxy(t *testing.T) {
	connects := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connects <- r.Host
		}
		http.Error(w, "no tunnel", http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	s := NewSampler("~/.pi/agent/auth.json")
	tr, ok := s.transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T", s.transport)
	}
	if !tr.DisableKeepAlives {
		t.Fatal("idle connections must not outlive a pass")
	}
	req, err := http.NewRequest(http.MethodGet, claudeUsageURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := tr.RoundTrip(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("the proxy refused the tunnel, yet the request succeeded")
	}
	select {
	case host := <-connects:
		if host != "api.anthropic.com:443" {
			t.Fatalf("proxy was asked to tunnel to %q", host)
		}
	default:
		t.Fatal("the usage transport must route through the environment's proxy")
	}
	if s.pass != 15*time.Second || s.attempt != 4*time.Second {
		t.Fatalf("deadlines = %v %v", s.pass, s.attempt)
	}
	if claudeUsageURL != "https://api.anthropic.com/api/oauth/usage" || codexUsageURL != "https://chatgpt.com/backend-api/wham/usage" {
		t.Fatal("the origins are hard-wired to the proven stock endpoints")
	}
}

func TestReadAuthCredentialsExpandsTheHomeDirectory(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"anthropic": oauth("tok", t0.Add(time.Hour), nil)})
	writeAuthBytes(t, filepath.Join(home, ".pi", "agent"), raw, 0o600)
	got, err := readAuthCredentials(DefaultAuthFile, []string{"anthropic", "openai-codex"}, t0)
	if err != nil || len(got) != 1 || got["anthropic"].access != "tok" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestPollResumesAfterACooldownAtTheFirstUnattemptedMember(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	exp := t0.Add(time.Hour)
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", exp, nil), "anthropic-2": oauth("c2", exp, nil), "anthropic-3": oauth("c3", exp, nil)})
	net.on("c1", reply{status: 500}, ok(claudeBody(cWin("1", time.Time{}), "")))
	net.on("c2", ok(claudeBody(cWin("2", time.Time{}), "")))
	net.on("c3", ok(claudeBody(cWin("3", time.Time{}), "")))
	s := newTestSampler(auth, clock, net)
	r := rots([]string{"anthropic", "anthropic-2", "anthropic-3"}, nil)
	first, err := s.Poll(context.Background(), r, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	net.reset()
	clock.Advance(30 * time.Second)
	if _, err := s.Poll(context.Background(), r, &first, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := net.tokens(); !reflect.DeepEqual(got, []string{"c2", "c3", "c1"}) {
		t.Fatalf("the tail is not starved by a failing head: %v", got)
	}
}

func TestPollPublishesOnlyTheRotationsItIsGiven(t *testing.T) {
	clock := &fakeClock{t: t0}
	net := newFakeNet()
	auth := writeAuthStore(t, map[string]any{"openai-codex": oauth("c1", t0.Add(time.Hour), nil)})
	net.on("c1", ok(`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_after_seconds":60}}}`))
	s := newTestSampler(auth, clock, net)
	only := Rotations{{Provider: Codex, Members: ids("openai-codex")}}
	snap, err := s.Poll(context.Background(), only, nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Rotations) != 1 || snap.Rotations[0].Provider != Codex || snap.Rotations[0].Members[0].Status != StatusFresh {
		t.Fatalf("snapshot = %+v", snap.Rotations)
	}
	if h := s.Health(); len(h) != 1 || h[0].Provider != Codex || h[0].Class != "ok" {
		t.Fatalf("health = %+v", h)
	}
}
