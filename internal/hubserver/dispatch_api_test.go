package hubserver

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
)

func send(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var sb strings.Builder
	_, _ = bufio.NewReader(resp.Body).WriteTo(&sb)
	return resp.StatusCode, sb.String()
}

func fetch(t *testing.T, url string) (int, string) {
	t.Helper()
	return send(t, http.MethodGet, url, "")
}

// awaitEvent reads server-sent events until one named name carries hubRepoID.
func awaitEvent(t *testing.T, events sseReader, name, hubRepoID string) {
	t.Helper()
	for {
		ev, data := events.next(t)
		if ev == name && field(t, data, "hubRepoId") == hubRepoID {
			return
		}
	}
}

func TestSharedDrainsAndLeasesAreManagedThroughTheAdminAPI(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	tracker := beads.NewFake()
	tracker.ReadyBeads = []beads.Record{beads.Bead("b1", "work")}
	trackers := func(hubstore.Repo) (beads.Client, error) { return tracker, nil }
	d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: trackers, Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{AllowUnauthenticated: true, Store: st, Dispatcher: d, Trackers: trackers})
	hub := dial(t, base)
	req := registerRequest("tevel")
	req.RepoName, req.Mode = "Org/Repo", "worker"
	req.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, MaxSlots: 1}
	req.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "repo"}
	w := newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sreq, _ := http.NewRequestWithContext(sctx, http.MethodGet, base+"/api/v1/events", nil)
	resp, err := http.DefaultClient.Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events := sseReader{bufio.NewScanner(resp.Body)}

	repoURL := base + "/api/v1/repos/" + url.PathEscape("org/repo")
	if code, body := fetch(t, base+"/api/v1/repos"); code != http.StatusOK ||
		field(t, body, "repos", 0, "hubRepoId") != "org/repo" || field(t, body, "repos", 0, "doltHost") != "dolt" ||
		field(t, body, "repos", 0, "tracker", "ok") != true {
		t.Fatalf("GET /repos = %d %s, want org/repo with a healthy tracker", code, body)
	}
	if code, body := fetch(t, base+"/api/v1/repos/nope%2Fnone/drains"); code != http.StatusNotFound {
		t.Fatalf("GET drains of an unknown repo = %d %s, want 404", code, body)
	}

	// A drain is admitted once, announced on the event stream and listed.
	if code, body := send(t, http.MethodPost, repoURL+"/drains", `{"beadId":"b1","note":"go"}`); code != http.StatusCreated ||
		field(t, body, "kind") != "bead" || field(t, body, "setBy") != ActorInsecureNoAuth {
		t.Fatalf("POST drain = %d %s, want 201 bead drain", code, body)
	}
	awaitEvent(t, events, "drains", "org/repo")
	if code, body := send(t, http.MethodPost, repoURL+"/drains", `{"beadId":"b1"}`); code != http.StatusConflict {
		t.Fatalf("duplicate POST drain = %d %s, want 409", code, body)
	}
	if code, body := send(t, http.MethodPost, repoURL+"/drains", `{"beadId":"b1","ifAbsent":true}`); code != http.StatusOK {
		t.Fatalf("if_absent POST drain = %d %s, want 200", code, body)
	}
	if code, body := send(t, http.MethodPost, repoURL+"/drains", `{"beadId":"b1","maxPriority":9}`); code != http.StatusBadRequest {
		t.Fatalf("POST drain with a bad ceiling = %d %s, want 400", code, body)
	}
	if code, body := fetch(t, repoURL+"/drains"); code != http.StatusOK || field(t, body, "drains", 0, "beadId") != "b1" ||
		field(t, body, "drains", 0, "progress", "id") != "b1" {
		t.Fatalf("GET drains = %d %s, want b1 with progress", code, body)
	}

	// The dispatcher leases it to the worker; the lease is listed, announced
	// and then aborted by the operator.
	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Capacity{Capacity: &hubpb.WorkerCapacity{FreeSlots: 1}}})
	var lease *hubpb.DispatchLease
	waitFor(t, func() bool {
		if err := d.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		select {
		case m := <-w.leases:
			lease = m.GetDispatchLease()
		default:
		}
		return lease != nil
	})
	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{LeaseId: lease.GetLeaseId(), FencingToken: 1, Accepted: true}}})
	awaitEvent(t, events, "leases", "org/repo")
	waitFor(t, func() bool {
		_, body := fetch(t, base+"/api/v1/leases?hub_repo_id=org/repo")
		return field(t, body, "leases", 0, "state") == "active"
	})
	if _, body := fetch(t, base+"/api/v1/leases"); field(t, body, "leases", 0, "workerClientId") != w.id() || field(t, body, "leases", 0, "beadId") != "b1" {
		t.Fatalf("GET leases = %s, want b1 held by the worker", body)
	}
	if code, _ := fetch(t, base+"/api/v1/leases?state=bogus"); code != http.StatusBadRequest {
		t.Fatalf("GET leases?state=bogus = %d, want 400", code)
	}

	if code, body := send(t, http.MethodPost, base+"/api/v1/leases/"+lease.GetLeaseId()+"/abort", `{"reason":"stuck"}`); code != http.StatusOK ||
		field(t, body, "state") != "aborted" {
		t.Fatalf("POST abort = %d %s, want 200 aborted", code, body)
	}
	if m := recv(t, w.leases); m.GetAbortLease().GetLeaseId() != lease.GetLeaseId() {
		t.Fatalf("worker got %v, want AbortLease", m)
	}
	if code, _ := send(t, http.MethodPost, base+"/api/v1/leases/"+lease.GetLeaseId()+"/abort", ``); code != http.StatusConflict {
		t.Fatalf("second abort = %d, want 409", code)
	}
	if code, _ := send(t, http.MethodPost, base+"/api/v1/leases/nope/abort", ``); code != http.StatusNotFound {
		t.Fatalf("abort of an unknown lease = %d, want 404", code)
	}
	if _, body := fetch(t, base+"/api/v1/leases"); field(t, body, "leases", 0) != nil {
		t.Fatalf("live leases = %s, want none after the abort", body)
	}
	if _, body := fetch(t, base+"/api/v1/leases?state=all"); field(t, body, "leases", 0, "state") != "aborted" {
		t.Fatalf("all leases = %s, want the aborted one", body)
	}

	if code, _ := send(t, http.MethodDelete, repoURL+"/drains/b1", ``); code != http.StatusNoContent {
		t.Fatalf("DELETE drain = %d, want 204", code)
	}
	if code, _ := send(t, http.MethodDelete, repoURL+"/drains/b1", ``); code != http.StatusNotFound {
		t.Fatalf("second DELETE drain = %d, want 404", code)
	}
}

func TestHubDrainListCarriesPostMergeWedgedAndCloseout(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/repo", RepoName: "org/repo"}); err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records["E"] = beads.Bead("E", "two-phase epic", beads.WithField("issue_type", "epic"))
	tracker.ChildrenByParent["E"] = []beads.Record{
		beads.Bead("pre", "pre-merge", beads.WithStatus("blocked"), beads.WithLabels([]string{"needs-human"})),
		beads.Bead("pm", "post-merge", beads.WithLabels([]string{"post-merge"})),
	}
	tracker.Statuses["pre"] = "blocked"
	var down atomic.Bool
	trackers := func(hubstore.Repo) (beads.Client, error) {
		if down.Load() {
			return nil, beads.ErrUnreachable
		}
		return tracker, nil
	}
	_, base := startServer(t, Options{AllowUnauthenticated: true, Store: st, Trackers: trackers})
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/repo", BeadID: "E", Kind: "epic", SetBy: "test"}); err != nil {
		t.Fatal(err)
	}
	listURL := base + "/api/v1/repos/" + url.PathEscape("org/repo") + "/drains"

	// Before the epic lands, the held pre-merge bead and the withheld
	// post-merge bead leave nothing workable: the drain is wedged.
	code, body := fetch(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET drains = %d %s, want 200", code, body)
	}
	if got := field(t, body, "drains", 0, "progress", "postMerge", 0); got != "pm" {
		t.Errorf("progress.postMerge[0] = %v, want pm: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "wedged"); got != true {
		t.Errorf("progress.wedged = %v, want true: %s", got, body)
	}
	if got, _ := field(t, body, "drains", 0, "progress", "wedgedReason").(string); !strings.Contains(got, "post-merge: pm") {
		t.Errorf("progress.wedgedReason = %q, want it to name post-merge: pm", got)
	}

	// Once the epic lands the drain stays active in its post-merge closeout,
	// the post-merge bead is released to work and the drain is no longer wedged.
	closeout := &model.EpicCloseout{Epic: "E", Stage: model.CloseoutPostMerge, PRNumber: 7, PRURL: "https://gh/pr/7"}
	if err := st.SetDrainCloseout(ctx, "org/repo", "E", closeout, 0); err != nil {
		t.Fatal(err)
	}
	_, body = fetch(t, listURL)
	if got := field(t, body, "drains", 0, "closeout", "stage"); got != "post-merge" {
		t.Errorf("closeout.stage = %v, want post-merge: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "postMerge", 0); got != "pm" {
		t.Errorf("progress.postMerge[0] = %v during post-merge closeout, want pm: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "wedged"); got != false {
		t.Errorf("progress.wedged = %v during post-merge closeout, want false: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "done"); got == true {
		t.Errorf("progress.done = true during post-merge closeout: %s", body)
	}

	// Unreachable tracker: no progress, but the stored closeout still shows.
	down.Store(true)
	code, body = fetch(t, listURL)
	if code != http.StatusOK {
		t.Fatalf("GET drains with the tracker down = %d %s, want 200", code, body)
	}
	if got := field(t, body, "drains", 0, "progress"); got != nil {
		t.Errorf("progress = %v with the tracker down, want null: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "closeout", "stage"); got != "post-merge" {
		t.Errorf("closeout.stage = %v with the tracker down, want post-merge: %s", got, body)
	}
}

func TestHubDrainListShowsABlockedEpicAsWaitingNotWedged(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/repo", RepoName: "org/repo"}); err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records["E"] = beads.Bead("E", "blocked epic", beads.WithField("issue_type", "epic"), beads.WithBlockedBy("X"))
	tracker.Records["X"] = beads.Bead("X", "Release pipeline", beads.WithPriority(1))
	tracker.ChildrenByParent["E"] = []beads.Record{beads.Bead("c1", "child", beads.WithPriority(1))}
	_, base := startServer(t, Options{AllowUnauthenticated: true, Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }})
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/repo", BeadID: "E", Kind: "epic", SetBy: "test"}); err != nil {
		t.Fatal(err)
	}

	code, body := fetch(t, base+"/api/v1/repos/"+url.PathEscape("org/repo")+"/drains")
	if code != http.StatusOK {
		t.Fatalf("GET drains = %d %s, want 200", code, body)
	}
	if got := field(t, body, "drains", 0, "progress", "workable"); got != float64(0) {
		t.Errorf("progress.workable = %v, want 0: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "waitingOn", 0, "id"); got != "X" {
		t.Errorf("progress.waitingOn[0].id = %v, want X: %s", got, body)
	}
	if got := field(t, body, "drains", 0, "progress", "waitingOn", 0, "title"); got != "Release pipeline" {
		t.Errorf("progress.waitingOn[0].title = %v, want Release pipeline: %s", got, body)
	}
	// The hub emits unpopulated fields, so a waiting drain reads wedged == false.
	if got := field(t, body, "drains", 0, "progress", "wedged"); got != false {
		t.Errorf("progress.wedged = %v, want false: %s", got, body)
	}
}

func TestHubDrainListIsInDispatchOrder(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/repo", RepoName: "org/repo"}); err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records["old"] = beads.Bead("old", "added first", beads.WithPriority(2))
	tracker.Records["new"] = beads.Bead("new", "added later", beads.WithPriority(0))
	var down atomic.Bool
	trackers := func(hubstore.Repo) (beads.Client, error) {
		if down.Load() {
			return nil, beads.ErrUnreachable
		}
		return tracker, nil
	}
	_, base := startServer(t, Options{AllowUnauthenticated: true, Store: st, Trackers: trackers})
	for i, id := range []string{"old", "new"} {
		if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: "org/repo", BeadID: id, Kind: "bead", Rank: i, SetBy: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	listURL := base + "/api/v1/repos/" + url.PathEscape("org/repo") + "/drains"

	// The P0 drain is dispatched first whatever its rank, and the list says so.
	_, body := fetch(t, listURL)
	for i, want := range []struct {
		id             string
		rank, progress float64
	}{{"new", 0, 1}, {"old", 1, 2}} {
		if got := field(t, body, "drains", i, "beadId"); got != want.id {
			t.Fatalf("drains[%d] = %v, want %s: %s", i, got, want.id, body)
		}
		if got, _ := field(t, body, "drains", i, "rank").(float64); got != want.rank {
			t.Errorf("drains[%d].rank = %v, want %v: %s", i, got, want.rank, body)
		}
		if got := field(t, body, "drains", i, "progress", "rank"); got != want.progress {
			t.Errorf("drains[%d].progress.rank = %v, want %v: %s", i, got, want.progress, body)
		}
	}

	// Unmeasured, the list falls back to rank order.
	down.Store(true)
	_, body = fetch(t, listURL)
	if a, b := field(t, body, "drains", 0, "beadId"), field(t, body, "drains", 1, "beadId"); a != "old" || b != "new" {
		t.Fatalf("drains with the tracker down = %v, %v, want old, new: %s", a, b, body)
	}
}

func TestAdminAPIOfAHubWithoutAStoreIsUnavailable(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true})
	for _, p := range []string{"/api/v1/repos", "/api/v1/leases", "/api/v1/repos/x/drains"} {
		if code, body := fetch(t, base+p); code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s without a store = %d %s, want 503", p, code, body)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Open fix-bead deduplication and server-side drain guardrails
// Drain admission reads the same never_unattended tokens as bead unblock and
// the blanket deploy guardrail, Options.NeverUnattended included.
func TestHubDrainAddRefusesABeadCarryingAnOptionsNeverUnattendedToken(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/repo", RepoName: "org/repo"}); err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records = map[string]beads.Record{"b-pci": {ID: "b-pci", Title: "Card data", Labels: []string{"zone:pci"}}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st,
		Trackers:        func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		NeverUnattended: func(hubstore.Repo) []string { return []string{"PCI"} }})
	sup := mint(t, st, "sup", RoleSupervisor, "org/repo")
	drainsURL := base + "/api/v1/repos/" + url.PathEscape("org/repo") + "/drains"
	if code, body := apiJSON(t, http.MethodPost, drainsURL, sup, `{"beadId":"b-pci"}`); code != http.StatusConflict || body["error"] != "guardrail-blocked" {
		t.Fatalf("drain b-pci = %d %v, want 409 guardrail-blocked", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Open fix-bead deduplication and server-side drain guardrails
// @spec-drift-reviewed: lotan-r8fj3
func TestHubDrainAddRefusesGuardedBeadsAndAuditsEveryOutcome(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/repo", RepoName: "org/repo"}); err != nil {
		t.Fatal(err)
	}
	tracker := beads.NewFake()
	tracker.Records = map[string]beads.Record{
		"b-human":  {ID: "b-human", Title: "Decide", Labels: []string{"needs-human"}},
		"b-secret": {ID: "b-secret", Title: "Rotate", Labels: []string{"area:secrets"}},
		"b-ok":     {ID: "b-ok", Title: "Fix", Labels: []string{"bug"}},
	}
	trackers := func(hubstore.Repo) (beads.Client, error) { return tracker, nil }
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Trackers: trackers,
		Guardrails: config.Guardrails{NeverUnattended: []string{"secrets"}}})
	sup := mint(t, st, "sup", RoleSupervisor, "org/repo")
	drainsURL := base + "/api/v1/repos/" + url.PathEscape("org/repo") + "/drains"

	for _, id := range []string{"b-human", "b-secret"} {
		if code, body := apiJSON(t, http.MethodPost, drainsURL, sup, `{"beadId":"`+id+`"}`); code != http.StatusConflict || body["error"] != "guardrail-blocked" {
			t.Fatalf("drain %s = %d %v, want 409 guardrail-blocked", id, code, body)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, drainsURL, sup, `{"beadId":"b-ok","note":"token=abcdef123456"}`); code != http.StatusCreated ||
		body["setBy"] != "sup" || strings.Contains(fmt.Sprint(body["note"]), "abcdef123456") {
		t.Fatalf("drain b-ok = %d %v, want 201 set by sup with a scrubbed note", code, body)
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "drain.add"})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, e := range rows {
		outcomes[e.Target] = e.Outcome
	}
	if outcomes["b-human"] != hubstore.AuditDenied || outcomes["b-secret"] != hubstore.AuditDenied || outcomes["b-ok"] != hubstore.AuditOK {
		t.Fatalf("drain.add audit = %v, want b-human and b-secret denied, b-ok ok", outcomes)
	}
}

// Operator drain hold state and removal suppression memory
// (supervisor-vault-and-ops-autonomy): only an admin holds or releases a
// drain or adds one held (a supervisor is refused 403 with a denied audit
// row); a person's drain removal is remembered in unblock-suppress until a
// person drains the bead again.
func TestDrainHoldIsAdminOnlyAndRemovalSuppressesReadmission(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	tracker := beads.NewFake()
	tracker.Records = map[string]beads.Record{"e1": beads.Bead("e1", "epic one"), "e2": beads.Bead("e2", "epic two")}
	trackers := func(hubstore.Repo) (beads.Client, error) { return tracker, nil }
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Trackers: trackers})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	worker := mint(t, st, "w", RoleWorker, actionRepo)
	drains := base + actionRepoURL + "/drains"

	if code, body := apiJSON(t, http.MethodPost, drains, sup, `{"beadId":"e2","holdCloseout":true,"holdReason":"cutover"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor adding a held drain = %d %v, want 403", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, drains, testToken, `{"beadId":"e2","holdCloseout":true,"holdReason":"cutover"}`); code != http.StatusCreated ||
		body["holdCloseout"] != true || body["holdReason"] != "cutover" || body["heldBy"] == "" {
		t.Fatalf("admin adding a held drain = %d %v, want 201 held", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, drains, sup, `{"beadId":"e1"}`); code != http.StatusCreated || body["holdCloseout"] == true {
		t.Fatalf("supervisor adding an unheld drain = %d %v, want 201", code, body)
	}

	hold := drains + "/e1/hold"
	for name, tok := range map[string]string{"supervisor": sup, "worker": worker} {
		if code, body := apiJSON(t, http.MethodPut, hold, tok, `{"holdCloseout":true,"reason":"mine"}`); code != http.StatusForbidden {
			t.Fatalf("%s PUT hold = %d %v, want 403", name, code, body)
		}
	}
	events, _ := openEvents(t, base, "/api/v1/events", testToken)
	if code, body := apiJSON(t, http.MethodPut, hold, testToken, `{"holdCloseout":true,"reason":"manual-only"}`); code != http.StatusOK ||
		body["holdCloseout"] != true || body["holdReason"] != "manual-only" {
		t.Fatalf("admin PUT hold = %d %v, want 200 held", code, body)
	}
	awaitEvent(t, events, "drains", actionRepo)
	if code, body := apiJSON(t, http.MethodGet, drains, sup, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "drains", 1, "holdCloseout") != true || field(t, jsonOf(t, body), "drains", 1, "holdReason") != "manual-only" ||
		field(t, jsonOf(t, body), "drains", 1, "progress", "holdCloseout") != true ||
		field(t, jsonOf(t, body), "drains", 1, "progress", "holdReason") != "manual-only" {
		t.Fatalf("GET drains = %d %v, want e1 and its progress shown held", code, body)
	}
	if code, body := apiJSON(t, http.MethodPut, drains+"/e2/hold", testToken, `{"holdCloseout":false}`); code != http.StatusOK || body["holdCloseout"] == true {
		t.Fatalf("admin release = %d %v, want 200 unheld", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPut, drains+"/nope/hold", testToken, `{"holdCloseout":true}`); code != http.StatusNotFound {
		t.Fatalf("hold of a bead that is not drained = %d, want 404", code)
	}
	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, "api.request", AuditDenied, RoleSupervisor, "PUT "+actionRepoURL+"/drains/e1/hold") ||
		!hasAudit(rows, actionDrainAdd, AuditDenied, RoleSupervisor, "e2") ||
		!hasAudit(rows, actionDrainHold, AuditOK, RoleAdmin, "e1") || !hasAudit(rows, actionDrainUnhold, AuditOK, RoleAdmin, "e2") {
		t.Fatalf("audit = %v, want the supervisor's denied hold and held add and the admin's hold and release", rows)
	}

	// A held drain is the admin's to remove: a supervisor cannot clear the
	// hold by removing and re-adding it.
	if code, body := apiJSON(t, http.MethodDelete, drains+"/e1", sup, ""); code != http.StatusForbidden {
		t.Fatalf("supervisor DELETE of a held drain = %d %v, want 403", code, body)
	}
	if code, body := apiJSON(t, http.MethodGet, drains, sup, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "drains", 1, "holdCloseout") != true {
		t.Fatalf("GET drains after a refused removal = %d %v, want e1 still held", code, body)
	}
	if !hasAudit(auditRows(t, base, testToken, "action=drain.remove"), actionDrainRemove, AuditDenied, RoleSupervisor, "e1") {
		t.Fatal("supervisor removal of a held drain was not audited as denied drain.remove")
	}
	if code, _ := apiJSON(t, http.MethodPut, hold, testToken, `{"holdCloseout":false}`); code != http.StatusOK {
		t.Fatalf("admin release of e1 = %d, want 200", code)
	}

	// A supervisor's removal is not remembered; an admin's is, until an
	// admin drains the bead again.
	if code, _ := apiJSON(t, http.MethodDelete, drains+"/e1", sup, ""); code != http.StatusNoContent {
		t.Fatalf("supervisor DELETE drain = %d, want 204", code)
	}
	if got, err := UnblockSuppressions(ctx, st, actionRepo); err != nil || len(got) != 0 {
		t.Fatalf("suppressions after a supervisor removal = %v %v, want none", got, err)
	}
	if code, _ := apiJSON(t, http.MethodDelete, drains+"/e2", testToken, ""); code != http.StatusNoContent {
		t.Fatalf("admin DELETE drain = %d, want 204", code)
	}
	if got, err := UnblockSuppressions(ctx, st, actionRepo); err != nil || got["e2"].RemovedBy == "" {
		t.Fatalf("suppressions after an admin removal = %v %v, want e2 remembered", got, err)
	}
	if !hasAudit(auditRows(t, base, testToken, "action=drain.remove"), actionDrainRemove, AuditOK, RoleAdmin, "e2") {
		t.Fatal("admin drain removal was not audited as drain.remove")
	}
	if code, _ := apiJSON(t, http.MethodPost, drains, sup, `{"beadId":"e2"}`); code != http.StatusCreated {
		t.Fatalf("supervisor re-adding = %d, want 201", code)
	}
	if got, _ := UnblockSuppressions(ctx, st, actionRepo); got["e2"].RemovedBy == "" {
		t.Fatalf("suppressions after a supervisor re-add = %v, want e2 still remembered", got)
	}
	if code, _ := apiJSON(t, http.MethodDelete, drains+"/e2", sup, ""); code != http.StatusNoContent {
		t.Fatalf("supervisor DELETE drain = %d, want 204", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, drains, testToken, `{"beadId":"e2"}`); code != http.StatusCreated {
		t.Fatalf("admin re-adding = %d, want 201", code)
	}
	if got, err := UnblockSuppressions(ctx, st, actionRepo); err != nil || len(got) != 0 {
		t.Fatalf("suppressions after an admin re-add = %v %v, want cleared", got, err)
	}
}
