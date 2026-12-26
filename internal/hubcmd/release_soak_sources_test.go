package hubcmd

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasesoak"
)

func TestHubProcessReadsItsOwnVersionAndHealth(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(srv.Close)
	started := time.Now()
	p := &hubProcess{version: "v0.17.0", bootID: "boot-1", startedAt: started, healthURL: func() string { return srv.URL }}

	rt, err := p.ReadRuntime(context.Background())
	if err != nil || rt.Version != "0.17.0" || !rt.Healthy || rt.BootID != "boot-1" || !rt.StartedAt.Equal(started) {
		t.Fatalf("ReadRuntime = %+v, %v, want the running version, healthy, with its boot", rt, err)
	}
	if proc, err := p.ReadProcess(context.Background()); err != nil || proc.BootID != "boot-1" {
		t.Fatalf("ReadProcess = %+v, %v", proc, err)
	}

	status = http.StatusInternalServerError
	if h, err := p.CheckHealth(context.Background()); err != nil || h.Healthy {
		t.Fatalf("CheckHealth on a 500 = %+v, %v, want unhealthy", h, err)
	}
	srv.Close()
	if h, err := p.CheckHealth(context.Background()); err != nil || h.Healthy {
		t.Fatalf("CheckHealth with no listener = %+v, %v, want an unhealthy reading", h, err)
	}
	// Before the listener is bound nothing can be read: missing data, not a pass.
	if _, err := (&hubProcess{}).CheckHealth(context.Background()); err == nil {
		t.Fatal("CheckHealth without an address succeeded")
	}
}

// soakFixture is the soak readers over a real client registry and a real
// SQLite hub store, on a clock the test moves.
type soakFixture struct {
	t     *testing.T
	ctx   context.Context
	clock time.Time
	reg   *hubserver.Registry
	store hubstore.Store
	flaky *flakyLeases
}

// flakyLeases is the real store, failing the lease listing of one repository
// on demand.
type flakyLeases struct {
	hubstore.Store
	failRepo string
}

func (f *flakyLeases) ListLeases(ctx context.Context, flt hubstore.LeaseFilter) ([]hubstore.Lease, error) {
	if f.failRepo != "" && flt.HubRepoID == f.failRepo {
		return nil, errors.New("lease listing failed")
	}
	return f.Store.ListLeases(ctx, flt)
}

var soakT0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func newSoakFixture(t *testing.T) *soakFixture {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &soakFixture{t: t, ctx: ctx, clock: soakT0, store: st, flaky: &flakyLeases{Store: st}}
	f.reg = hubserver.NewRegistry(10*time.Minute, 0, func() time.Time { return f.clock })
	f.reg.SetSupervisorTimeouts(10*time.Minute, 0)
	for _, id := range []string{"org/app", "org/other"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: id, DoltHost: "h", DoltPort: 3307, DoltDatabase: "d", UpdatedAt: soakT0}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// register adds a live dispatched client of hubRepoID with the board state st
// (none when nil).
func (f *soakFixture) register(name, hubRepoID string, st *hubpb.RepoState) (id, session string) {
	f.t.Helper()
	id, session = f.reg.RegisterDispatched(&hubpb.RegisterRequest{MachineId: name, Host: "h", RepoKey: name, StateDir: "/s/" + name}, hubRepoID)
	if st != nil {
		f.setState(id, session, st)
	}
	return id, session
}

func (f *soakFixture) setState(id, sess string, st *hubpb.RepoState) {
	f.t.Helper()
	if err := f.reg.SetState(id, sess, st); err != nil {
		f.t.Fatal(err)
	}
}

func TestSoakClientReaderExcludesDegradedSupervisor(t *testing.T) {
	f := newSoakFixture(t)
	f.reg.ConnectSupervisorAs("sup-live", "h", "supervisor", nil, nil)
	if err := f.reg.SetSupervisorRuntime("sup-live", &hubpb.SupervisorRuntimeState{SupervisorId: "sup-live"}); err != nil {
		t.Fatal(err)
	}
	f.reg.ConnectSupervisorAs("sup-degraded", "h", "supervisor", nil, nil)
	if err := f.reg.SetSupervisorRuntime("sup-degraded", &hubpb.SupervisorRuntimeState{
		SupervisorId:   "sup-degraded",
		Degraded:       true,
		DegradedReason: "session recycle loop",
	}); err != nil {
		t.Fatal(err)
	}

	got, err := (clientReader{registry: f.reg}).ReadClients(f.ctx)
	if err != nil {
		t.Fatalf("ReadClients = %v", err)
	}
	want := []string{"supervisor:sup-live"}
	if !slices.Equal(got.Live, want) {
		t.Fatalf("ReadClients().Live = %v, want %v (degraded supervisor must be excluded)", got.Live, want)
	}
}

// lease creates a lease of bead in repo, pending its acknowledgement.
func (f *soakFixture) lease(repo, bead, workflow string, expires time.Duration) string {
	f.t.Helper()
	l, err := f.store.CreateLease(f.ctx, hubstore.NewLease{
		HubRepoID: repo, BeadID: bead, WorkerClientID: "w", WorkerSessionID: "s", Workflow: workflow, Now: f.clock, ExpiresAt: f.clock.Add(expires),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return l.LeaseID
}

// activate acknowledges the lease; it expires after expires.
func (f *soakFixture) activate(id string, expires time.Duration) {
	f.t.Helper()
	at := f.clock.Add(expires)
	err := f.store.TransitionLease(f.ctx, hubstore.LeaseTransition{
		LeaseID: id, Fencing: 1, From: []hubstore.LeaseState{hubstore.LeasePendingAck}, To: hubstore.LeaseActive, Now: f.clock, ExpiresAt: &at,
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// finish ends the lease the way the hub does: the worker's report, then the
// release, both at the fixture's time.
func (f *soakFixture) finish(id, outcome string) {
	f.t.Helper()
	f.activate(id, time.Hour)
	for _, tr := range []hubstore.LeaseTransition{
		{From: []hubstore.LeaseState{hubstore.LeaseActive}, To: hubstore.LeaseCompleting, Report: &hubstore.LeaseReport{Outcome: outcome}},
		{From: []hubstore.LeaseState{hubstore.LeaseCompleting}, To: hubstore.LeaseReleased, Reason: outcome},
	} {
		tr.LeaseID, tr.Fencing, tr.Now = id, 1, f.clock
		if err := f.store.TransitionLease(f.ctx, tr); err != nil {
			f.t.Fatal(err)
		}
	}
}

func drainBoard(drains ...*hubpb.DrainView) *hubpb.RepoState {
	return &hubpb.RepoState{Board: &hubpb.BoardView{Drains: drains}}
}

// TestSoakReadersReportLiveClientsStuckWorkAlertsAndDrainProgress runs the
// readers against a real client registry and SQLite store.
func TestSoakReadersReportLiveClientsStuckWorkAlertsAndDrainProgress(t *testing.T) {
	f := newSoakFixture(t)
	ctx := f.ctx

	// Before the soak: a client and a supervisor that go stale, a lease that
	// completed long ago, one overdue build lease, one overdue acceptance
	// lease and one still within its time.
	f.register("stale", "org/app", nil)
	f.reg.HeartbeatSupervisor(&hubpb.SupervisorHeartbeat{SupervisorId: "s2", Host: "h"})
	f.lease("org/app", "b-overdue", "build", 10*time.Minute)
	f.lease("org/app", "b-overdue-acc", events.WorkflowAcceptance, 10*time.Minute)
	f.lease("org/app", "b-fresh", "build", 2*time.Hour)
	f.clock = soakT0.Add(5 * time.Minute)
	f.finish(f.lease("org/app", "b-old", "build", time.Hour), hubdispatch.OutcomeCompleted)

	// The soak starts: the live clients report their boards.
	f.clock = soakT0.Add(20 * time.Minute)
	f.reg.HeartbeatSupervisor(&hubpb.SupervisorHeartbeat{SupervisorId: "s1", Host: "h"})
	run := func(name, stage string) *hubpb.RunView { return &hubpb.RunView{Run: name, Stage: stage} }
	stuckBoard := drainBoard(&hubpb.DrainView{Id: "e-1", Workable: 3, Closed: 5})
	// The same run on both lists counts once.
	stuckBoard.Board.Fleet = &hubpb.FleetView{
		InProgress: []*hubpb.RunView{run("r1", "stalled"), run("r2", "building")},
		Attention:  []*hubpb.RunView{run("r1", "stalled"), run("r3", "exhausted")},
	}
	w1, w1Session := f.register("w1", "org/app", stuckBoard)
	// A second worker of the repository shows the same drain, and one more.
	f.register("w2", "org/app", drainBoard(&hubpb.DrainView{Id: "e-1", Workable: 4, Closed: 4}, &hubpb.DrainView{Id: "e-2", Workable: 1}))
	f.register("nostate", "org/app", nil)
	f.register("w3", "org/other", drainBoard(&hubpb.DrainView{Id: "e-9", Workable: 2, Closed: 1}))

	for i, d := range []hubstore.Defect{
		{DefectID: "d1", Fingerprint: "f1", Severity: "p2", Status: "open", Title: "boom", Service: "lotan"},
		{DefectID: "d2", Fingerprint: "f2", Severity: "p2", Status: "resolved"},
		{DefectID: "d3", Fingerprint: "f3", Severity: "p2", Status: "suppressed"},
		{DefectID: "d4", HubRepoID: "org/other", Fingerprint: "f4", Severity: "p2", Status: "open"},
	} {
		if d.HubRepoID == "" {
			d.HubRepoID = "org/app"
		}
		d.FirstSeenAt, d.LastSeenAt = soakT0.Add(time.Duration(i)*time.Minute), soakT0.Add(time.Duration(i)*time.Minute)
		if _, err := f.store.UpsertDefect(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	r := &soakReaders{registry: f.reg, store: f.flaky, now: func() time.Time { return f.clock }}
	src := r.sources(hubstore.Repo{HubRepoID: "org/app"}, hubsupervisor.ReleaseControlRepoPolicy{})
	if src.Probes != nil {
		t.Fatal("sources() wired Probes without configured or required probes")
	}

	clients, err := src.Clients.ReadClients(ctx)
	if want := []string{"supervisor:s1", "worker:" + w1, "worker:" + clientIDOf(f, "nostate"), "worker:" + clientIDOf(f, "w2"), "worker:" + clientIDOf(f, "w3")}; err != nil || !sameStrings(clients.Live, want) {
		t.Fatalf("ReadClients = %+v, %v, want only the live clients %v", clients, err, want)
	}
	stuck, err := src.StuckWork.ReadStuckWork(ctx)
	if want := (releasesoak.StuckWorkReading{Stalled: 1, Exhausted: 1, Overdue: 1, OverdueAcceptance: 1}); err != nil || stuck != want {
		t.Fatalf("ReadStuckWork = %+v, %v, want %+v", stuck, err, want)
	}
	alerts, err := src.Alerts.ReadAlerts(ctx)
	if want := []releasesoak.AlertReading{{ID: "d1", Title: "boom", Service: "lotan"}}; err != nil || !reflect.DeepEqual(alerts, want) {
		t.Fatalf("ReadAlerts = %+v, %v, want only the repository's active defects", alerts, err)
	}

	// Leases end after the soak started: the completed one counts, a failed
	// run's released lease does not, and nor does another repository's for
	// this one.
	f.clock = soakT0.Add(22 * time.Minute)
	f.finish(f.lease("org/app", "b-done", "build", time.Hour), hubdispatch.OutcomeCompleted)
	f.finish(f.lease("org/app", "b-failed", "build", time.Hour), hubdispatch.OutcomeFailed)
	f.finish(f.lease("org/other", "b-other", "build", time.Hour), hubdispatch.OutcomeCompleted)

	// The first read has no earlier board to compare with. Each drain counts
	// once however many workers show it, at the highest value they report.
	f.clock = soakT0.Add(25 * time.Minute)
	want := []releasesoak.RepoDrainReading{
		{Repo: "org/app", WorkableBeads: 5, LeasesCompleted: 1},
		{Repo: "org/other", WorkableBeads: 2, LeasesCompleted: 1},
	}
	if got, err := src.Drains.ReadDrains(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("first ReadDrains = %+v, %v, want %+v", got, err, want)
	}

	// A bead the board shows closed since the previous read.
	f.clock = soakT0.Add(26 * time.Minute)
	f.setState(w1, w1Session, drainBoard(&hubpb.DrainView{Id: "e-1", Workable: 3, Closed: 7}))
	want = []releasesoak.RepoDrainReading{
		{Repo: "org/app", WorkableBeads: 5, BeadsClosed: 2},
		{Repo: "org/other", WorkableBeads: 2},
	}
	if got, err := src.Drains.ReadDrains(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("second ReadDrains = %+v, %v, want %+v", got, err, want)
	}

	// A read that fails midway commits nothing: what moved is counted by the
	// next read that succeeds, whichever repository the failed one reached first.
	f.clock = soakT0.Add(27 * time.Minute)
	f.setState(w1, w1Session, drainBoard(&hubpb.DrainView{Id: "e-1", Workable: 3, Closed: 9}))
	f.finish(f.lease("org/app", "b-done-2", "build", time.Hour), hubdispatch.OutcomeCompleted)
	f.flaky.failRepo = "org/other"
	f.clock = soakT0.Add(28 * time.Minute)
	for range 8 {
		if got, err := src.Drains.ReadDrains(ctx); err == nil {
			t.Fatalf("ReadDrains with a failing lease listing = %+v, want an error", got)
		}
	}
	f.flaky.failRepo = ""
	f.clock = soakT0.Add(29 * time.Minute)
	want = []releasesoak.RepoDrainReading{
		{Repo: "org/app", WorkableBeads: 5, LeasesCompleted: 1, BeadsClosed: 2},
		{Repo: "org/other", WorkableBeads: 2},
	}
	if got, err := src.Drains.ReadDrains(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadDrains after the failures = %+v, %v, want %+v", got, err, want)
	}
}

func clientIDOf(f *soakFixture, name string) string {
	f.t.Helper()
	return hubserver.ClientID(name, "h", name, "/s/"+name)
}

func sameStrings(got, want []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)))
}

func TestHubProcessProbesItsOwnListenerAddress(t *testing.T) {
	for _, tc := range []struct {
		addr *net.TCPAddr
		want string
	}{
		{&net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 8080}, "http://10.1.2.3:8080/healthz"},
		{&net.TCPAddr{IP: net.ParseIP("::1"), Port: 8080}, "http://[::1]:8080/healthz"},
		{&net.TCPAddr{IP: net.IPv4zero, Port: 8080}, "http://127.0.0.1:8080/healthz"},
		{&net.TCPAddr{IP: net.IPv6unspecified, Port: 8080}, "http://[::1]:8080/healthz"},
		{&net.TCPAddr{Port: 8080}, "http://127.0.0.1:8080/healthz"},
	} {
		p, err := newHubProcess("v1", tc.addr, time.Now)
		if err != nil || p.healthURL() != tc.want {
			t.Errorf("newHubProcess(%v) probes %q, %v, want %q", tc.addr, p.healthURL(), err, tc.want)
		}
	}
}

func TestSoakProbeReaderRunsConfiguredURLAndWorkflowProbes(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: "tehomio/zaphon", RepoName: "tehomio/zaphon", DefaultBranch: "main"}

	urlStatus := http.StatusOK
	urlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(urlStatus)
	}))
	t.Cleanup(urlSrv.Close)

	wfStatus := http.StatusOK
	wfRuns := []map[string]any{{"id": 42, "status": "completed", "conclusion": "success"}}
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/tehomio/tevel/actions/workflows/soak_probe.yml/runs" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("branch") != "main" {
			http.Error(w, "wrong branch", http.StatusBadRequest)
			return
		}
		if wfStatus != http.StatusOK {
			http.Error(w, `{"message":"boom"}`, wfStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": wfRuns})
	}))
	t.Cleanup(forgeSrv.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("ghs_"+strings.Repeat("a", 30)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	forge, err := hubforge.New(hubforge.Config{TokenFile: tokenFile, APIURL: forgeSrv.URL})
	if err != nil {
		t.Fatal(err)
	}

	readers := &soakReaders{forge: forge, httpClient: urlSrv.Client()}

	// Required probes with none configured: reader is wired and returns an error (missing data, never a pass).
	missingSrc := readers.sources(repo, hubsupervisor.ReleaseControlRepoPolicy{RequireProbes: new(true)})
	if missingSrc.Probes == nil {
		t.Fatal("sources() did not wire Probes when RequireProbes is true")
	}
	if _, err := missingSrc.Probes.RunProbes(ctx); err == nil {
		t.Fatal("RunProbes succeeded when RequireProbes is true with no configured probes")
	}

	pol := hubsupervisor.ReleaseControlRepoPolicy{
		RequireProbes: new(true),
		Probes: map[string]hubsupervisor.ReleaseProbe{
			"asherah": {URL: urlSrv.URL + "/healthz"},
			"smoke":   {Workflow: "soak_probe.yml", Repo: "tehomio/tevel", Ref: "main"},
		},
	}
	src := readers.sources(repo, pol)
	if src.Probes == nil {
		t.Fatal("sources() did not wire Probes for configured probes")
	}

	// Both URL and workflow probes pass.
	got, err := src.Probes.RunProbes(ctx)
	if err != nil {
		t.Fatalf("RunProbes (both healthy) = %v", err)
	}
	if len(got) != 2 || got[0].Name != "asherah" || !got[0].OK || got[1].Name != "smoke" || !got[1].OK {
		t.Fatalf("RunProbes = %+v, want both probes OK in sorted order", got)
	}

	// URL probe returning 503 reports OK=false (soak failure).
	urlStatus = http.StatusServiceUnavailable
	got, err = src.Probes.RunProbes(ctx)
	if err != nil || len(got) != 2 || got[0].OK || !got[1].OK {
		t.Fatalf("RunProbes (URL 503) = %+v, %v, want asherah failed and smoke OK", got, err)
	}
	urlStatus = http.StatusOK

	// Workflow probe concluded failure reports OK=false (soak failure).
	wfRuns = []map[string]any{{"id": 43, "status": "completed", "conclusion": "failure"}}
	got, err = src.Probes.RunProbes(ctx)
	if err != nil || len(got) != 2 || !got[0].OK || got[1].OK {
		t.Fatalf("RunProbes (workflow failure) = %+v, %v, want asherah OK and smoke failed", got, err)
	}

	// Workflow probe still in progress returns an error (missing data, never a pass).
	wfRuns = []map[string]any{{"id": 44, "status": "in_progress"}}
	if _, err := src.Probes.RunProbes(ctx); err == nil {
		t.Fatal("RunProbes succeeded while workflow probe was in_progress")
	}

	// Workflow probe with no runs returns an error (missing data, never a pass).
	wfRuns = nil
	if _, err := src.Probes.RunProbes(ctx); err == nil {
		t.Fatal("RunProbes succeeded when workflow probe had no runs")
	}

	// Forge API error returns an error (missing data, never a pass).
	wfStatus = http.StatusBadGateway
	if _, err := src.Probes.RunProbes(ctx); err == nil {
		t.Fatal("RunProbes succeeded on forge 502")
	}
}

func TestSoakProbeReaderDoesNotFollowRedirects(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: "tehomio/zaphon", RepoName: "tehomio/zaphon", DefaultBranch: "main"}

	loginHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			loginHits++
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	// Default httpClient (nil) must refuse redirects via netutil.NewHTTPClient(..., true).
	readers := &soakReaders{}
	pol := hubsupervisor.ReleaseControlRepoPolicy{
		Probes: map[string]hubsupervisor.ReleaseProbe{
			"asherah": {URL: srv.URL + "/healthz"},
		},
	}
	src := readers.sources(repo, pol)
	got, err := src.Probes.RunProbes(ctx)
	if err != nil {
		t.Fatalf("RunProbes = %v", err)
	}
	if len(got) != 1 || got[0].OK || !strings.Contains(got[0].Detail, "302") {
		t.Fatalf("RunProbes(redirect) = %+v, want OK=false with HTTP 302", got)
	}
	if loginHits != 0 {
		t.Fatalf("redirect target /login was hit %d times, want 0", loginHits)
	}
}

func TestSoakProbeReaderDropsURLFromErrors(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: "tehomio/zaphon", RepoName: "tehomio/zaphon", DefaultBranch: "main"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	closedURL := srv.URL + "/secret-path?token=leaked-value"
	srv.Close()

	readers := &soakReaders{}
	pol := hubsupervisor.ReleaseControlRepoPolicy{
		Probes: map[string]hubsupervisor.ReleaseProbe{
			"asherah": {URL: closedURL},
		},
	}
	src := readers.sources(repo, pol)
	got, err := src.Probes.RunProbes(ctx)
	if err != nil {
		t.Fatalf("RunProbes = %v", err)
	}
	if len(got) != 1 || got[0].OK {
		t.Fatalf("RunProbes(closed server) = %+v, want OK=false", got)
	}
	if strings.Contains(got[0].Detail, "secret-path") || strings.Contains(got[0].Detail, "leaked-value") || strings.Contains(got[0].Detail, "http://") {
		t.Fatalf("probe error leaked URL: %q", got[0].Detail)
	}
}

func TestSoakProbeReaderUnreadableProbeDoesNotHideFailure(t *testing.T) {
	ctx := context.Background()
	repo := hubstore.Repo{HubRepoID: "tehomio/zaphon", RepoName: "tehomio/zaphon", DefaultBranch: "main"}

	urlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(urlSrv.Close)

	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusBadGateway)
	}))
	t.Cleanup(forgeSrv.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("ghs_"+strings.Repeat("a", 30)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	forge, err := hubforge.New(hubforge.Config{TokenFile: tokenFile, APIURL: forgeSrv.URL})
	if err != nil {
		t.Fatal(err)
	}

	readers := &soakReaders{forge: forge}
	// "a-smoke" sorts before "b-health": unreadable workflow must not hide the failed URL probe.
	pol := hubsupervisor.ReleaseControlRepoPolicy{
		Probes: map[string]hubsupervisor.ReleaseProbe{
			"a-smoke":  {Workflow: "soak_probe.yml", Repo: "tehomio/tevel", Ref: "main"},
			"b-health": {URL: urlSrv.URL + "/healthz"},
		},
	}
	src := readers.sources(repo, pol)
	got, err := src.Probes.RunProbes(ctx)
	if err == nil {
		t.Fatal("RunProbes returned nil error despite unreadable workflow probe")
	}
	if len(got) != 1 || got[0].Name != "b-health" || got[0].OK {
		t.Fatalf("RunProbes = %+v, err=%v; want failed b-health reading alongside error", got, err)
	}
}

func TestSoakProbeReaderWorkflowRequiresRunCreatedAfterMerge(t *testing.T) {
	repo := hubstore.Repo{HubRepoID: "tehomio/tevel", RepoName: "tehomio/tevel", DefaultBranch: "main"}
	mergedAt := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	var gotCreatedQuery string
	wfRuns := []map[string]any{
		{"id": 10, "status": "completed", "conclusion": "success", "created_at": mergedAt.Add(-5 * time.Minute).Format(time.RFC3339)},
	}
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCreatedQuery = r.URL.Query().Get("created")
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": wfRuns})
	}))
	t.Cleanup(forgeSrv.Close)

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("ghs_"+strings.Repeat("a", 30)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	forge, err := hubforge.New(hubforge.Config{TokenFile: tokenFile, APIURL: forgeSrv.URL})
	if err != nil {
		t.Fatal(err)
	}

	readers := &soakReaders{forge: forge}
	src := readers.sources(repo, hubsupervisor.ReleaseControlRepoPolicy{
		Probes: map[string]hubsupervisor.ReleaseProbe{
			"smoke": {Workflow: "soak_probe.yml", Repo: "tehomio/tevel", Ref: "main"},
		},
	})
	ctx := releasesoak.WithProbeMinCreatedAt(context.Background(), mergedAt)

	// Run created before rollout merge must be treated as missing (error).
	if got, err := src.Probes.RunProbes(ctx); err == nil {
		t.Fatalf("RunProbes accepted pre-merge workflow run: %+v", got)
	}
	if !strings.HasPrefix(gotCreatedQuery, ">="+mergedAt.Format(time.RFC3339)) {
		t.Fatalf("forge created query = %q, want >=%s", gotCreatedQuery, mergedAt.Format(time.RFC3339))
	}

	// Run created after rollout merge passes.
	wfRuns = []map[string]any{
		{"id": 11, "status": "completed", "conclusion": "success", "created_at": mergedAt.Add(30 * time.Second).Format(time.RFC3339)},
	}
	got, err := src.Probes.RunProbes(ctx)
	if err != nil || len(got) != 1 || !got[0].OK {
		t.Fatalf("RunProbes(post-merge) = %+v, %v; want OK", got, err)
	}
}
