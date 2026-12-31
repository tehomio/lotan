package hubserver

import (
	"bufio"
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// otherRepo is a second hub repository, for cross-repo denials.
const otherRepo = "org/other"

// testClock is a settable clock for Options.Now.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func deployAuthURL(base, repo string) string {
	return base + "/api/v1/repos/" + url.PathEscape(repo) + "/deploy-auth"
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push
// @spec-drift-reviewed: lotan-cxpa7.19
func TestDeployAuthRBACAdminGrantsSupervisorAndWorkerReadOnlyWithinScope(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	worker := mint(t, st, "worker", RoleWorker, actionRepo)
	supOther := mint(t, st, "sup-other", RoleSupervisor, otherRepo)
	workerOther := mint(t, st, "worker-other", RoleWorker, otherRepo)
	da := deployAuthURL(base, actionRepo)

	// Neither a supervisor nor a worker may grant or revoke, and nothing is
	// written when they try.
	for _, tok := range []string{sup, worker} {
		if code, body := apiJSON(t, http.MethodPut, da, tok, `{"duration":"1h"}`); code != http.StatusForbidden {
			t.Fatalf("non-admin PUT = %d %v, want 403", code, body)
		}
		if code, body := apiJSON(t, http.MethodDelete, da, tok, ""); code != http.StatusForbidden {
			t.Fatalf("non-admin DELETE = %d %v, want 403", code, body)
		}
	}
	if _, err := st.GetDeployAuth(context.Background(), actionRepo); err == nil {
		t.Fatal("a refused PUT wrote a grant")
	}
	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=api.request")
	if !hasAudit(rows, "api.request", "denied", RoleSupervisor, "PUT /api/v1/repos/org%2Frepo/deploy-auth") ||
		!hasAudit(rows, "api.request", "denied", RoleSupervisor, "DELETE /api/v1/repos/org%2Frepo/deploy-auth") {
		t.Fatalf("audit = %v, want the supervisor's PUT and DELETE denied", rows)
	}

	if code, body := apiJSON(t, http.MethodPut, da, testToken, `{"duration":"1h","note":"release week"}`); code != http.StatusOK ||
		body["status"] != "active" || body["effective"] != true {
		t.Fatalf("admin PUT = %d %v, want an active grant", code, body)
	}

	// Reads: admin everywhere, supervisor and worker only within scope.
	for _, c := range []struct {
		name, tok, repo string
		want            int
	}{
		{"admin", testToken, actionRepo, http.StatusOK},
		{"scoped supervisor", sup, actionRepo, http.StatusOK},
		{"scoped worker", worker, actionRepo, http.StatusOK},
		{"cross-repo supervisor", supOther, actionRepo, http.StatusForbidden},
		{"cross-repo worker", workerOther, actionRepo, http.StatusForbidden},
		{"worker on an unknown repo", worker, "nope/none", http.StatusForbidden},
		{"admin on the other repo", testToken, otherRepo, http.StatusOK},
	} {
		code, body := apiJSON(t, http.MethodGet, deployAuthURL(base, c.repo), c.tok, "")
		if code != c.want {
			t.Fatalf("%s GET %s = %d %v, want %d", c.name, c.repo, code, body, c.want)
		}
		if code == http.StatusOK && c.repo == actionRepo && (body["status"] != "active" || field(t, jsonOf(t, body), "grant", "note") != "release week") {
			t.Fatalf("%s GET = %v, want the active grant", c.name, body)
		}
	}

	// The worker exception is exactly the deploy-auth read.
	if code, _ := apiJSON(t, http.MethodGet, base+actionRepoURL+"/drains", worker, ""); code != http.StatusForbidden {
		t.Fatalf("worker GET drains = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/repos", worker, ""); code != http.StatusForbidden {
		t.Fatalf("worker GET repos = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, da+"/", worker, ""); code != http.StatusForbidden {
		t.Fatalf("worker GET non-canonical deploy-auth path = %d, want 403", code)
	}
}

func TestDeployAuthGrantValidatesTTLReplacesRevokesIdempotentlyAndAudits(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Now: clock.Now})
	da := deployAuthURL(base, actionRepo)

	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["status"] != "none" || body["active"] != false {
		t.Fatalf("GET before any grant = %d %v, want status none", code, body)
	}
	for _, bad := range []string{
		`{}`,
		`{"duration":"0s"}`,
		`{"duration":"-1h"}`,
		`{"duration":"soon"}`,
		`{"expiresAt":"2030-01-02T03:04:05Z"}`,
		`{"expiresAt":"2029-12-31T00:00:00Z"}`,
		`{"expiresAt":"tomorrow"}`,
		`{"duration":"1h","noExpiry":true}`,
		`{"duration":"1h","expiresAt":"2030-02-01T00:00:00Z"}`,
		`{"expiresAt":"2030-02-01T00:00:00Z","noExpiry":true}`,
		`{"noExpiry":true,"note":"` + strings.Repeat("x", 257) + `"}`,
	} {
		if code, body := apiJSON(t, http.MethodPut, da, testToken, bad); code != http.StatusBadRequest {
			t.Fatalf("PUT %s = %d %v, want 400", bad, code, body)
		}
	}
	if _, err := st.GetDeployAuth(context.Background(), actionRepo); err == nil {
		t.Fatal("an invalid PUT wrote a grant")
	}

	code, first := apiJSON(t, http.MethodPut, da, testToken, `{"duration":"2h"}`)
	firstID, _ := field(t, jsonOf(t, first), "grant", "grantId").(string)
	if code != http.StatusOK || firstID == "" || field(t, jsonOf(t, first), "grant", "expiresAt") != "2030-01-02T05:04:05Z" ||
		field(t, jsonOf(t, first), "grant", "grantedBy") != ActorAdminTokenFile {
		t.Fatalf("PUT 2h = %d %v, want a grant expiring at 05:04:05", code, first)
	}
	code, second := apiJSON(t, http.MethodPut, da, testToken, `{"expiresAt":"2030-01-03T00:00:00Z","note":"extend"}`)
	secondID, _ := field(t, jsonOf(t, second), "grant", "grantId").(string)
	if code != http.StatusOK || secondID == "" || secondID == firstID || second["status"] != "active" {
		t.Fatalf("replacing PUT = %d %v, want a new active grant id", code, second)
	}

	// deploy_hold is joined live: the grant stays active but not effective.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true,"reason":"incident"}`); code != http.StatusOK {
		t.Fatalf("hold = %d", code)
	}
	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["active"] != true || body["effective"] != false ||
		body["deployHold"] != true || body["holdReason"] != "incident" {
		t.Fatalf("GET under deploy_hold = %d %v, want active, not effective, held", code, body)
	}
	if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/repos", testToken, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "repos", 0, "deployAuth", "deployHold") != true ||
		field(t, jsonOf(t, body), "repos", 0, "deployAuth", "grant", "grantId") != secondID {
		t.Fatalf("GET /repos = %d %v, want deployAuth on the repo", code, body)
	}
	if code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/drains", testToken, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "deployAuth", "status") != "active" {
		t.Fatalf("GET drains = %d %v, want deployAuth on the drain list", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("clear hold = %d", code)
	}

	clock.advance(24 * time.Hour)
	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["status"] != "expired" || body["effective"] != false {
		t.Fatalf("GET after expiry = %d %v, want expired", code, body)
	}
	if code, body := apiJSON(t, http.MethodPut, da, testToken, `{"noExpiry":true}`); code != http.StatusOK ||
		field(t, jsonOf(t, body), "grant", "noExpiry") != true || field(t, jsonOf(t, body), "grant", "expiresAt") != "" || body["effective"] != true {
		t.Fatalf("PUT no_expiry = %d %v, want an effective grant without expiry", code, body)
	}
	if code, body := apiJSON(t, http.MethodDelete, da, testToken, `{"note":"done"}`); code != http.StatusOK || body["status"] != "revoked" ||
		body["revokedBy"] != ActorAdminTokenFile || body["revokeNote"] != "done" || body["effective"] != false {
		t.Fatalf("DELETE = %d %v, want revoked", code, body)
	}
	if code, body := apiJSON(t, http.MethodDelete, da, testToken, ""); code != http.StatusOK || body["status"] != "revoked" || body["revokeNote"] != "done" {
		t.Fatalf("second DELETE = %d %v, want an idempotent 200 keeping the first revocation", code, body)
	}
	if code, body := apiJSON(t, http.MethodDelete, da, testToken, `{"note":"`+strings.Repeat("x", 257)+`"}`); code != http.StatusBadRequest {
		t.Fatalf("DELETE with an oversized note = %d %v, want 400", code, body)
	}

	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	grants, revokes := 0, map[bool]int{}
	for _, r := range rows {
		switch {
		case r["action"] == actionDeployAuthGrant && r["outcome"] == AuditOK && r["actorRole"] == RoleAdmin:
			grants++
		case r["action"] == actionDeployAuthRevoke && r["outcome"] == AuditOK:
			revoked, _ := field(t, jsonOf(t, r), "detail", "revoked").(bool)
			revokes[revoked]++
		}
	}
	if grants != 3 || revokes[true] != 1 || revokes[false] != 1 {
		t.Fatalf("audit = %v, want 3 grants and one effective plus one no-op revocation", rows)
	}
}

func TestDeployAuthChangesAreStreamedAsSSE(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events := sseReader{bufio.NewScanner(resp.Body)}
	da := deployAuthURL(base, actionRepo)

	if code, _ := apiJSON(t, http.MethodPut, da, testToken, `{"duration":"1h"}`); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
	awaitEvent(t, events, "deploy-auth", actionRepo)
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true}`); code != http.StatusOK {
		t.Fatalf("hold = %d", code)
	}
	awaitEvent(t, events, "deploy-auth", actionRepo)
	if code, _ := apiJSON(t, http.MethodDelete, da, testToken, ""); code != http.StatusOK {
		t.Fatalf("DELETE = %d", code)
	}
	awaitEvent(t, events, "deploy-auth", actionRepo)
}

func TestDeployAuthStateIsPushedToConnectedWorkersOnConnectGrantHoldAndRevoke(t *testing.T) {
	st := openTestStore(t)
	tracker := beads.NewFake()
	trackers := func(hubstore.Repo) (beads.Client, error) { return tracker, nil }
	d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: trackers, Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Dispatcher: d})
	connectWorker := func(repoName, key string) *fakeClient {
		tok := mint(t, st, "worker-"+key, RoleWorker, repoName)
		hub, closeHub, err := dialAs(base, tok)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		req := registerRequest(key)
		req.RepoName, req.Mode = repoName, "worker"
		req.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, MaxSlots: 1}
		req.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: strings.ReplaceAll(repoName, "/", "-")}
		return newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })
	}
	w := connectWorker(actionRepo, "a")
	hubRepoID := w.reg.GetHubRepoId()
	other := connectWorker(otherRepo, "b")

	if got := recv(t, w.deployAuth); got.GetHubRepoId() != hubRepoID || got.GetStatus() != "none" || got.GetEffective() {
		t.Fatalf("push on connect = %v, want status none for %s", got, hubRepoID)
	}
	if got := recv(t, other.deployAuth); got.GetStatus() != "none" {
		t.Fatalf("other worker's push on connect = %v, want none", got)
	}

	da := deployAuthURL(base, hubRepoID)
	code, body := apiJSON(t, http.MethodPut, da, testToken, `{"duration":"1h","note":"ship it"}`)
	grantID, _ := field(t, jsonOf(t, body), "grant", "grantId").(string)
	if code != http.StatusOK {
		t.Fatalf("PUT = %d %v", code, body)
	}
	if got := recv(t, w.deployAuth); got.GetGrantId() != grantID || !got.GetEffective() || got.GetNote() != "ship it" || got.GetExpiresAt() == "" {
		t.Fatalf("push on grant = %v, want effective grant %s", got, grantID)
	}

	holds := base + "/api/v1/repos/" + url.PathEscape(hubRepoID) + "/release-train/holds"
	if code, _ := apiJSON(t, http.MethodPost, holds, testToken, `{"deployHold":true,"reason":"freeze"}`); code != http.StatusOK {
		t.Fatalf("hold = %d", code)
	}
	if got := recv(t, w.deployAuth); !got.GetDeployHold() || got.GetEffective() || !got.GetActive() || got.GetHoldReason() != "freeze" {
		t.Fatalf("push on deploy_hold = %v, want held, active, not effective", got)
	}
	if code, _ := apiJSON(t, http.MethodPost, holds, testToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("clear hold = %d", code)
	}
	if got := recv(t, w.deployAuth); got.GetDeployHold() || !got.GetEffective() {
		t.Fatalf("push on deploy_hold clear = %v, want effective again", got)
	}

	w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseRenew{LeaseRenew: &hubpb.LeaseRenew{LeaseIds: []string{"none"}}}})
	if got := recv(t, w.deployAuth); got.GetGrantId() != grantID || !got.GetEffective() {
		t.Fatalf("push on LeaseRenew = %v, want the current grant", got)
	}

	if code, _ := apiJSON(t, http.MethodDelete, da, testToken, ""); code != http.StatusOK {
		t.Fatalf("DELETE = %d", code)
	}
	if got := recv(t, w.deployAuth); got.GetStatus() != "revoked" || got.GetEffective() || got.GetRevokedAt() == "" {
		t.Fatalf("push on revoke = %v, want revoked", got)
	}

	select {
	case got := <-other.deployAuth:
		t.Fatalf("a worker of another repository was pushed %v", got)
	default:
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push
// effective follows an admin's release ownership: taking it turns an active
// grant ineffective and returning it restores it, each pushed to the
// repository's connected workers; an owner record that cannot be read counts
// as owned.
func TestDeployAuthIsNotEffectiveWhileAnAdminOwnsTheRelease(t *testing.T) {
	st := openTestStore(t)
	tracker := beads.NewFake()
	d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Dispatcher: d})
	hub, closeHub, err := dialAs(base, mint(t, st, "worker-a", RoleWorker, actionRepo))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	req := registerRequest("a")
	req.RepoName, req.Mode = actionRepo, "worker"
	req.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, MaxSlots: 1}
	req.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "org-repo"}
	w := newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })
	hubRepoID := w.reg.GetHubRepoId()
	recv(t, w.deployAuth) // the push on connect

	da := deployAuthURL(base, hubRepoID)
	if code, body := apiJSON(t, http.MethodPut, da, testToken, `{"noExpiry":true}`); code != http.StatusOK {
		t.Fatalf("PUT deploy-auth = %d %v", code, body)
	}
	if got := recv(t, w.deployAuth); !got.GetEffective() {
		t.Fatalf("push on grant = %v, want effective", got)
	}
	owner := base + "/api/v1/repos/" + url.PathEscape(hubRepoID) + "/release-owner"
	if code, body := apiJSON(t, http.MethodPut, owner, testToken, `{"note":"cutting the release"}`); code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}
	if got := recv(t, w.deployAuth); !got.GetActive() || got.GetEffective() {
		t.Fatalf("push on release ownership taken = %v, want active but not effective", got)
	}
	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["active"] != true || body["effective"] == true {
		t.Fatalf("GET deploy-auth while an admin owns the release = %d %v, want active and not effective", code, body)
	}
	if code, body := apiJSON(t, http.MethodDelete, owner, testToken, ""); code != http.StatusOK {
		t.Fatalf("DELETE release-owner = %d %v", code, body)
	}
	if got := recv(t, w.deployAuth); !got.GetEffective() {
		t.Fatalf("push on release ownership returned = %v, want effective again", got)
	}

	if err := st.PutFlowState(t.Context(), hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: hubRepoID, StateJSON: "{corrupt", UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["active"] != true || body["effective"] == true {
		t.Fatalf("GET deploy-auth with an unreadable owner record = %d %v, want active and not effective", code, body)
	}
}
