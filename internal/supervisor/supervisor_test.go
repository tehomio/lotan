package supervisor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
)

const testHost = "box"

var testNow = time.Date(2026, 12, 16, 4, 30, 0, 0, time.UTC)

// testHome points HOME at a fresh directory (the private helpers resolve the
// private root from it) and returns it.
func testHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { // the private helpers refuse a group-writable home
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

func localEntry(id string, seen time.Time) Entry {
	return Entry{
		SupervisorID: id, Host: testHost, TerminalID: "t-" + id, TerminalMachine: LocalMachine,
		MuxBackend: "herdr-core", LastSeen: seen,
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func ids(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.SupervisorID)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRegistryUpsertLoadRemovePrivateAndPrunesStale(t *testing.T) {
	home := testHome(t)
	fresh := localEntry("box:a", testNow.Add(-time.Minute))
	stale := localEntry("box:old", testNow.Add(-StaleAfter-time.Second))
	for _, e := range []Entry{stale, fresh} {
		if err := UpsertRegistry(home, e, testNow.Add(-StaleAfter-time.Minute)); err != nil {
			t.Fatalf("UpsertRegistry %s: %v", e.SupervisorID, err)
		}
	}
	if got := mode(t, config.SupervisorDir(home)); got != 0o700 {
		t.Errorf("supervisor dir mode = %o, want 700", got)
	}
	if got := mode(t, config.SupervisorRegistryPath(home)); got != 0o600 {
		t.Errorf("registry mode = %o, want 600", got)
	}

	live, err := LoadLiveLocal(home, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(live); !equalStrings(got, []string{"box:a"}) {
		t.Errorf("live = %v, want only the fresh entry (stale filtered at read)", got)
	}

	// A write prunes the stale entry from the file itself.
	if err := UpsertRegistry(home, localEntry("box:b", time.Time{}), testNow); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(config.SupervisorRegistryPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "box:old") {
		t.Errorf("stale entry survived a write: %s", raw)
	}
	live, _ = LoadLiveLocal(home, testNow)
	if got := ids(live); !equalStrings(got, []string{"box:a", "box:b"}) {
		t.Errorf("live = %v, want [box:a box:b] (zero LastSeen stamped with now)", got)
	}

	if err := RemoveRegistry(home, "box:a", testNow); err != nil {
		t.Fatal(err)
	}
	live, _ = LoadLiveLocal(home, testNow)
	if got := ids(live); !equalStrings(got, []string{"box:b"}) {
		t.Errorf("live after remove = %v, want [box:b]", got)
	}
}

func TestRegistryRemoveWithoutRegistryCreatesNothing(t *testing.T) {
	home := testHome(t)
	if err := RemoveRegistry(home, "box:a", testNow); err != nil {
		t.Fatalf("RemoveRegistry on a fresh home: %v", err)
	}
	if _, err := os.Stat(config.SupervisorDir(home)); !os.IsNotExist(err) {
		t.Errorf("RemoveRegistry created the supervisor dir (stat err = %v)", err)
	}
	if live, err := LoadLiveLocal(home, testNow); err != nil || len(live) != 0 {
		t.Errorf("LoadLiveLocal = %v, %v; want empty", live, err)
	}
}

func TestRegistryFailsClosedOnUnsafePrivatePaths(t *testing.T) {
	t.Run("symlinked supervisor dir", func(t *testing.T) {
		home := testHome(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(config.SupervisorDir(home)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, config.SupervisorDir(home)); err != nil {
			t.Fatal(err)
		}
		err := UpsertRegistry(home, localEntry("box:a", testNow), testNow)
		if !errors.Is(err, fspath.ErrUnsafePrivatePath) {
			t.Fatalf("UpsertRegistry through a symlink = %v, want ErrUnsafePrivatePath", err)
		}
		if entries, _ := os.ReadDir(target); len(entries) != 0 {
			t.Errorf("symlink target was modified: %v", entries)
		}
		if _, err := BriefOnSkillChange(BriefOptions{Home: home, WriteChars: func(Entry, string) error { return nil }},
			[]Entry{localEntry("box:a", testNow)}, strings.Repeat("a", 64)); !errors.Is(err, fspath.ErrUnsafePrivatePath) {
			t.Errorf("BriefOnSkillChange through a symlink = %v, want ErrUnsafePrivatePath", err)
		}
	})

	t.Run("registry file too permissive", func(t *testing.T) {
		home := testHome(t)
		if err := UpsertRegistry(home, localEntry("box:a", testNow), testNow); err != nil {
			t.Fatal(err)
		}
		path := config.SupervisorRegistryPath(home)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := UpsertRegistry(home, localEntry("box:b", testNow), testNow); !errors.Is(err, fspath.ErrUnsafePrivatePath) {
			t.Fatalf("UpsertRegistry on a 0644 registry = %v, want ErrUnsafePrivatePath", err)
		}
		if _, err := LoadLiveLocal(home, testNow); !errors.Is(err, fspath.ErrUnsafePrivatePath) {
			t.Errorf("LoadLiveLocal on a 0644 registry = %v, want ErrUnsafePrivatePath", err)
		}
		after, _ := os.ReadFile(path)
		if string(after) != string(before) {
			t.Errorf("registry was modified despite the refusal")
		}
	})
}

func TestRegistryCorruptFileIsRebuiltByNextWrite(t *testing.T) {
	home := testHome(t)
	if err := UpsertRegistry(home, localEntry("box:a", testNow), testNow); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SupervisorRegistryPath(home), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLiveLocal(home, testNow); err == nil {
		t.Error("LoadLiveLocal accepted a corrupt registry")
	}
	if err := UpsertRegistry(home, localEntry("box:b", testNow), testNow); err != nil {
		t.Fatalf("UpsertRegistry over a corrupt registry: %v", err)
	}
	live, err := LoadLiveLocal(home, testNow)
	if err != nil || !equalStrings(ids(live), []string{"box:b"}) {
		t.Errorf("live = %v, %v; want [box:b]", ids(live), err)
	}
}

// hubServer serves list at GET /api/v1/supervisors and records the
// Authorization header of each request.
func hubServer(t *testing.T, status int, list *hubpb.SupervisorList) (*httptest.Server, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var calls atomic.Int32
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		auth.Store(r.Header.Get("Authorization"))
		if r.URL.Path != "/api/v1/supervisors" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "boom secret-body", status)
			return
		}
		b, err := protojson.Marshal(list)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &auth
}

func hubInfo(id, host, machine, terminal string, status hubpb.SupervisorStatus) *hubpb.SupervisorInfo {
	return &hubpb.SupervisorInfo{
		SupervisorId: id, Host: host, TerminalMachine: machine, TerminalId: terminal, Status: status,
		LastSeen: testNow.Format(time.RFC3339),
	}
}

func serverFor(t *testing.T, home string, enabled bool) (config.Server, string) {
	t.Helper()
	tokenFile := filepath.Join(home, ".lotan", "server-token")
	token, err := hubserver.LoadOrCreateToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	s := config.DefaultServer()
	s.Enabled = enabled
	s.TokenFile = tokenFile
	return s, token
}

func TestDiscoverSameHostMergesHubPreferringLocalMetadata(t *testing.T) {
	home := testHome(t)
	local := localEntry("box:both", testNow)
	local.MuxBackend, local.Session = "zellij", "main"
	stale := localEntry("box:stale", testNow.Add(-time.Hour))
	otherHost := localEntry("elsewhere:x", testNow)
	otherHost.Host = "elsewhere"
	for _, e := range []Entry{local, stale, otherHost} {
		if err := UpsertRegistry(home, e, testNow.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	live := hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE
	srv, calls, auth := hubServer(t, http.StatusOK, &hubpb.SupervisorList{Supervisors: []*hubpb.SupervisorInfo{
		hubInfo("box:both", testHost, "local", "hub-term", live), // local wins
		hubInfo("box:hubonly", testHost, "local", "t9", live),
		hubInfo("box:stale-hub", testHost, "local", "t8", hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE),
		hubInfo("box:remote", testHost, "other-machine", "t7", live),
		hubInfo("box:noterm", testHost, "local", "", live),
		hubInfo("far:x", "far", "local", "t6", live),
	}})
	server, token := serverFor(t, home, true)

	d := DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
		BoundBackend: multiplexer.BackendHerdrCore,
	})
	if len(d.Warnings) != 0 {
		t.Fatalf("warnings = %v", d.Warnings)
	}
	if got := ids(d.Entries); !equalStrings(got, []string{"box:both", "box:hubonly"}) {
		t.Fatalf("entries = %v, want [box:both box:hubonly]", got)
	}
	both, hubOnly := d.Entries[0], d.Entries[1]
	if both.MuxBackend != "zellij" || both.Session != "main" || both.TerminalID != local.TerminalID {
		t.Errorf("merged entry = %+v, want the local registry's metadata", both)
	}
	if hubOnly.MuxBackend != string(multiplexer.BackendHerdrCore) {
		t.Errorf("hub-only entry backend = %q, want the bound backend", hubOnly.MuxBackend)
	}
	if calls.Load() != 1 || auth.Load() != "Bearer "+token {
		t.Errorf("hub calls = %d, auth = %v; want one authorised call", calls.Load(), auth.Load())
	}
}

// Under strict worker auth token_file holds a worker token the Hub's
// supervisor list refuses, so discovery sends HubTokenFile's.
func TestDiscoverSameHostSendsTheHubTokenFile(t *testing.T) {
	home := testHome(t)
	srv, _, auth := hubServer(t, http.StatusOK, &hubpb.SupervisorList{})
	server, _ := serverFor(t, home, true)
	adminFile := filepath.Join(home, "admin.token")
	admin, err := hubserver.LoadOrCreateToken(adminFile)
	if err != nil {
		t.Fatal(err)
	}
	d := DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL, HubTokenFile: adminFile,
	})
	if len(d.Warnings) != 0 || auth.Load() != "Bearer "+admin {
		t.Errorf("warnings = %v, auth = %v; want the admin bearer token", d.Warnings, auth.Load())
	}
}

func TestDiscoverSameHostHeadlessBoundBackendIsNoFallback(t *testing.T) {
	home := testHome(t)
	srv, _, _ := hubServer(t, http.StatusOK, &hubpb.SupervisorList{Supervisors: []*hubpb.SupervisorInfo{
		hubInfo("box:hubonly", testHost, "local", "t9", hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE),
	}})
	server, _ := serverFor(t, home, true)
	d := DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
		BoundBackend: multiplexer.BackendHeadless,
	})
	if len(d.Entries) != 1 || d.Entries[0].MuxBackend != "" {
		t.Errorf("entries = %+v, want one entry with no backend", d.Entries)
	}
}

func TestDiscoverSameHostIncludesDegradedSupervisor(t *testing.T) {
	home := testHome(t)
	srv, _, _ := hubServer(t, http.StatusOK, &hubpb.SupervisorList{Supervisors: []*hubpb.SupervisorInfo{
		hubInfo("box:live", testHost, "local", "t1", hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE),
		hubInfo("box:degraded", testHost, "local", "t2", hubpb.SupervisorStatus_SUPERVISOR_STATUS_DEGRADED),
		hubInfo("box:stale", testHost, "local", "t3", hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE),
	}})
	server, _ := serverFor(t, home, true)
	d := DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
	})
	if len(d.Warnings) != 0 {
		t.Fatalf("warnings = %v", d.Warnings)
	}
	if got := ids(d.Entries); !equalStrings(got, []string{"box:degraded", "box:live"}) {
		t.Fatalf("entries = %v, want [box:degraded box:live] (degraded kept, stale excluded)", got)
	}
}

func TestDiscoverSameHostHubFailureIsNonFatalAndDisabledHubIsNotAsked(t *testing.T) {
	home := testHome(t)
	if err := UpsertRegistry(home, localEntry("box:a", testNow), testNow); err != nil {
		t.Fatal(err)
	}
	srv, calls, _ := hubServer(t, http.StatusInternalServerError, nil)
	server, token := serverFor(t, home, true)

	d := DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
	})
	if !equalStrings(ids(d.Entries), []string{"box:a"}) {
		t.Errorf("entries = %v, want the local entry despite the hub error", ids(d.Entries))
	}
	if len(d.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one", d.Warnings)
	}
	if msg := d.Warnings[0].Error(); strings.Contains(msg, token) || strings.Contains(msg, "secret-body") {
		t.Errorf("warning leaks the token or hub body: %q", msg)
	}

	calls.Store(0)
	server.Enabled = false
	d = DiscoverSameHost(context.Background(), DiscoverOptions{
		Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
	})
	if calls.Load() != 0 || len(d.Warnings) != 0 || len(d.Entries) != 1 {
		t.Errorf("disabled hub: calls = %d, warnings = %v, entries = %v", calls.Load(), d.Warnings, ids(d.Entries))
	}
}

// A token the Hub refuses the supervisor list (403) is never sent there
// again by the same process: the refusal stays a warning on every call, and
// a different token is asked afresh (lotan-ha3b9).
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#The supervisor's own token answers every read its skills name
func TestDiscoverSameHostAsksOnceWithATokenTheHubRefuses(t *testing.T) {
	home := testHome(t)
	srv, calls, _ := hubServer(t, http.StatusForbidden, nil)
	server, _ := serverFor(t, home, true)
	discover := func() Discovery {
		return DiscoverSameHost(context.Background(), DiscoverOptions{
			Home: home, LocalHost: testHost, Now: testNow, Server: server, HubURL: srv.URL,
		})
	}
	for i := range 3 {
		d := discover()
		if len(d.Warnings) != 1 || !strings.Contains(d.Warnings[0].Error(), "403") {
			t.Fatalf("call %d: warnings = %v, want the 403 refusal", i+1, d.Warnings)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("hub asked %d times with the refused token, want once", n)
	}
	other := filepath.Join(home, "other.token")
	if _, err := hubserver.LoadOrCreateToken(other); err != nil {
		t.Fatal(err)
	}
	server.TokenFile = other
	discover()
	if n := calls.Load(); n != 2 {
		t.Errorf("hub asked %d times after the token changed, want a second ask", n)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Generalized soft-refresh pane brief wording
func TestNoticeCarriesOnlyTheDigestPrefix(t *testing.T) {
	got, err := Notice(strings.ToUpper("0123456789abcdef") + strings.Repeat("f", 48))
	if err != nil {
		t.Fatal(err)
	}
	want := "lotan: supervisor skill updated (0123456789ab) — soft refresh in place: re-read .lotan/skills/lotan-supervisor.md and re-run lotan supervisor plugins --json (do not reset context)"
	if got != want {
		t.Errorf("notice = %q, want %q", got, want)
	}
	if strings.ContainsAny(got, "\n\r") {
		t.Errorf("notice is not one line: %q", got)
	}
	for _, bad := range []string{"", "abc", "0123456789a\nrm -rf ~", "zzzzzzzzzzzzzzzz", "0123456789ab; reboot"} {
		if _, err := Notice(bad); err == nil {
			t.Errorf("Notice(%q) accepted a non-hex or short digest", bad)
		}
	}
}

func TestBriefOnSkillChangeDedupsAcrossConcurrentConductors(t *testing.T) {
	home := testHome(t)
	digest := strings.Repeat("ab", 32)
	entry := localEntry("box:a", testNow)

	var writes atomic.Int32
	var wg sync.WaitGroup
	results := make([]BriefResult, 12)
	errList := make([]error, len(results))
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errList[i] = BriefOnSkillChange(BriefOptions{
				Home: home, Now: testNow,
				WriteChars: func(Entry, string) error {
					writes.Add(1)
					time.Sleep(20 * time.Millisecond) // widen the race window
					return nil
				},
			}, []Entry{entry}, digest)
		}()
	}
	close(start)
	wg.Wait()

	if got := writes.Load(); got != 1 {
		t.Fatalf("WriteChars ran %d times for %d conductors, want exactly 1", got, len(results))
	}
	briefed, skipped := 0, 0
	for i, r := range results {
		if errList[i] != nil {
			t.Errorf("conductor %d: %v", i, errList[i])
		}
		briefed += len(r.Briefed)
		skipped += len(r.Skipped)
	}
	if briefed != 1 || skipped != len(results)-1 {
		t.Errorf("briefed = %d, skipped = %d; want 1 and %d", briefed, skipped, len(results)-1)
	}
	if got := mode(t, config.SupervisorBriefStatePath(home)); got != 0o600 {
		t.Errorf("brief state mode = %o, want 600", got)
	}

	// A new digest is briefed again; the same digest still is not.
	var sent []string
	opts := BriefOptions{Home: home, Now: testNow, WriteChars: func(_ Entry, text string) error {
		sent = append(sent, text)
		return nil
	}}
	if _, err := BriefOnSkillChange(opts, []Entry{entry}, digest); err != nil || len(sent) != 0 {
		t.Errorf("repeat digest: sent = %v, err = %v; want no write", sent, err)
	}
	if res, err := BriefOnSkillChange(opts, []Entry{entry}, strings.Repeat("cd", 32)); err != nil || len(sent) != 1 || len(res.Briefed) != 1 {
		t.Errorf("new digest: sent = %v, res = %+v, err = %v; want one write", sent, res, err)
	}
}

func TestBriefOnSkillChangeFailedWriteIsNonFatalAndRetried(t *testing.T) {
	home := testHome(t)
	digest := strings.Repeat("0f", 32)
	good, bad := localEntry("box:good", testNow), localEntry("box:bad", testNow)

	pane := errors.New("pane gone")
	var failing atomic.Bool
	failing.Store(true)
	var sentTo []string
	opts := BriefOptions{Home: home, Now: testNow, WriteChars: func(e Entry, _ string) error {
		if e.SupervisorID == "box:bad" && failing.Load() {
			return pane
		}
		sentTo = append(sentTo, e.SupervisorID)
		return nil
	}}

	res, err := BriefOnSkillChange(opts, []Entry{bad, good}, digest)
	if !errors.Is(err, pane) {
		t.Fatalf("err = %v, want the write failure", err)
	}
	if !equalStrings(res.Briefed, []string{"box:good"}) {
		t.Errorf("briefed = %v, want the supervisor whose write succeeded", res.Briefed)
	}

	failing.Store(false)
	res, err = BriefOnSkillChange(opts, []Entry{bad, good}, digest)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !equalStrings(res.Briefed, []string{"box:bad"}) || !equalStrings(res.Skipped, []string{"box:good"}) {
		t.Errorf("retry result = %+v, want bad briefed and good skipped", res)
	}
	if !equalStrings(sentTo, []string{"box:good", "box:bad"}) {
		t.Errorf("writes = %v, want one per supervisor", sentTo)
	}
}
