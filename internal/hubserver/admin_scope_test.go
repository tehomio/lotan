package hubserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
)

// ownRepo is the repository the scoped tokens of these tests cover;
// actionRepo (org/repo) is the foreign one.
const ownRepo = "other/repo"

var ownRepoURL = "/api/v1/repos/" + url.PathEscape(ownRepo)

// scopeHub is a hub holding two repositories, a live client of each, and
// three tokens: an admin and a supervisor scoped to ownRepo, and an all-repo
// admin.
type scopeHub struct {
	srv                    *Server
	base                   string
	st                     hubstore.Store
	scoped, scopedSup, all string
	foreign, own           *fakeClient
	alerts                 *fakeAlertWebhookHandler
}

func startScopeHub(t *testing.T, writer *fakeBeadWriter) scopeHub {
	t.Helper()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: ownRepo, RepoName: ownRepo}); err != nil {
		t.Fatal(err)
	}
	if writer == nil {
		writer = newFakeBeadWriter()
	}
	defectHooks := newFakeDefectWebhooks(st)
	defectHooks.add("org-defects", "defect-secret-0123456789abcdef0123456789abcdef", defects.SourceSentry, actionRepo)
	alerts := newFakeAlertWebhookHandler(map[string]string{}, map[string][]string{"org-src": {actionRepo}, "own-src": {ownRepo}})
	srv, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: &fakePullRequests{},
		Trackers: writer.tracker, BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		NeverUnattended: func(hubstore.Repo) []string { return []string{"Secrets"} },
		Deployer: &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
			"prod": {Command: []string{"/bin/false"}, RequireApproval: true},
		}},
		DeployCommitCheck: onDefaultBranch,
		AlertWebhooks:     alerts, DefectWebhooks: defectHooks,
	})
	h := scopeHub{
		srv: srv, base: base, st: st, alerts: alerts,
		scoped:    mint(t, st, "scoped-admin", RoleAdmin, ownRepo),
		scopedSup: mint(t, st, "scoped-sup", RoleSupervisor, ownRepo),
		all:       mint(t, st, "all-admin", RoleAdmin),
	}
	workers := h.hub(t, testToken)
	h.foreign = newFakeClient(t, srv, workers, registerFor(actionRepo), digestReply)
	h.own = newFakeClient(t, srv, workers, registerFor(ownRepo), digestReply)
	return h
}

// hub dials the hub's gRPC service as tok.
func (h scopeHub) hub(t *testing.T, tok string) hubpb.HubServiceClient {
	t.Helper()
	hub, closeHub, err := dialAs(h.base, tok)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	return hub
}

// supervisor connects a managed supervisor runtime as tok.
func (h scopeHub) supervisor(t *testing.T, tok string, hello *hubpb.SupervisorHello) *fakeSupervisor {
	t.Helper()
	return newFakeSupervisor(t, h.srv, h.hub(t, tok), hello, ackAll)
}

// supervisorIDs lists the supervisor ids GET /api/v1/supervisors shows tok.
func (h scopeHub) supervisorIDs(t *testing.T, tok string) []string {
	t.Helper()
	code, body := apiJSON(t, http.MethodGet, h.base+"/api/v1/supervisors", tok, "")
	if code != http.StatusOK {
		t.Fatalf("GET /supervisors = %d %v", code, body)
	}
	var ids []string
	for _, sv := range listOf(body, "supervisors") {
		ids = append(ids, sv["supervisorId"].(string))
	}
	return ids
}

// supervisorConnectErr opens SupervisorConnect as tok, sends hello and returns
// the error the hub ends the stream with.
func supervisorConnectErr(t *testing.T, hub hubpb.HubServiceClient, hello *hubpb.SupervisorHello) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := hub.SupervisorConnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: hello}}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	_, err = stream.Recv()
	return err
}

// nothingOn fails when ch holds a value.
func nothingOn[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s received %v, want nothing", what, v)
	default:
	}
}

// openEvents opens an SSE stream at path as tok; it closes with the test.
func openEvents(t *testing.T, base, path, tok string) (sseReader, *http.Response) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
	}
	return sseReader{bufio.NewScanner(resp.Body)}, resp
}

// TestScopedAdminIsRefusedOnForeignRoutes covers every HTTP route the scoped
// admin gate newly guards: a foreign client, repository or token route, and
// unclassified paths, are 403 without side effects, while the all-repo admin
// keeps today's answers.
func TestScopedAdminIsRefusedOnForeignRoutes(t *testing.T) {
	ctx := context.Background()
	h := startScopeHub(t, nil)
	if err := h.st.PutDrain(ctx, hubstore.Drain{HubRepoID: actionRepo, BeadID: "rp-d", Kind: "bead", SetBy: "test", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MintToken(ctx, h.st, "victim", RoleWorker, []string{actionRepo}, time.Now()); err != nil {
		t.Fatal(err)
	}
	toks, _ := h.st.ListTokens(ctx)
	victimID := toks[slices.IndexFunc(toks, func(tk hubstore.Token) bool { return tk.Name == "victim" })].TokenID

	c := "/api/v1/clients/" + h.foreign.id()
	ingestBody, err := json.Marshal(security.Batch{Schema: security.SchemaFinding, Repo: actionRepo, Findings: []security.Finding{{
		Kind: security.KindCVE, Severity: security.SeverityHigh, Title: "foreign CVE", AdvisoryID: "GHSA-aaaa-bbbb-cccc", PackageName: "example/pkg",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	routes := []struct{ method, path, body string }{
		{http.MethodGet, c + "/state", ""},
		{http.MethodDelete, c, ""},
		{http.MethodGet, c + "/backlog", ""},
		{http.MethodGet, c + "/benchmarks", ""},
		{http.MethodGet, c + "/benchmarks/runs/run-1", ""},
		{http.MethodGet, c + "/benchmarks/compare", ""},
		{http.MethodPost, c + "/answers", `{"run":"run-1","questionId":"q1","text":"yes"}`},
		{http.MethodPost, c + "/research", `{"bead":"rp-1"}`},
		{http.MethodGet, c + "/pane-digests", ""},
		{http.MethodGet, c + "/runs/run-1/pane-tail", ""},
		{http.MethodGet, c + "/runs/run-1/events", ""},
		{http.MethodGet, c + "/terminals", ""},
		{http.MethodPost, c + "/terminals", `{"machine":"local"}`},
		{http.MethodPost, c + "/terminals/kill", `{"machine":"local","terminal":"t1"}`},
		{http.MethodPost, c + "/terminals/remove", `{"machine":"local","terminal":"t1"}`},
		{http.MethodGet, c + "/terminals/attach", ""},
		{http.MethodGet, "/api/v1/clients/unknown-client/state", ""},
		{http.MethodGet, actionRepoURL + "/drains", ""},
		{http.MethodDelete, actionRepoURL + "/drains/rp-d", ""},
		{http.MethodPost, actionRepoURL + "/drains/rp-d/allow", ""},
		{http.MethodGet, actionRepoURL + "/prs", ""},
		{http.MethodGet, actionRepoURL + "/release-train", ""},
		{http.MethodGet, actionRepoURL + "/security/summary", ""},
		{http.MethodGet, actionRepoURL + "/security/findings", ""},
		{http.MethodGet, actionRepoURL + "/security/findings/f-1", ""},
		{http.MethodGet, actionRepoURL + "/security/rotations", ""},
		{http.MethodPost, actionRepoURL + "/security/rotate", `{"rule":"api-key"}`},
		{http.MethodPost, actionRepoURL + "/security/audit", ""},
		// The ingest route authenticates before the gate; its handler holds a
		// scoped admin token to its repositories.
		{http.MethodPost, "/api/v1/security/ingest/generic?hub_repo_id=" + url.QueryEscape(actionRepo), string(ingestBody)},
		{http.MethodGet, "/api/v1/tokens", ""},
		{http.MethodPost, "/api/v1/tokens", `{"name":"wild","role":"admin","repos":[]}`},
		{http.MethodDelete, "/api/v1/tokens/" + victimID, ""},
		// Gate edges and default deny.
		{http.MethodDelete, "/api/v1/supervisors/heartbeat", ""},
		{http.MethodPost, "/api/v1/approvals/x/decide/extra", `{"decision":"approve"}`},
		{http.MethodGet, "/api/v1/unclassified", ""},
		{http.MethodGet, actionRepoURL, ""},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			if code, body := apiJSON(t, rt.method, h.base+rt.path, h.scoped, rt.body); code != http.StatusForbidden || body["error"] != "forbidden" {
				t.Fatalf("scoped admin = %d %v, want 403 forbidden", code, body)
			}
		})
	}

	nothingOn(t, h.foreign.requests, "the foreign client")
	if drains, _ := h.st.ListDrains(ctx, actionRepo); len(drains) != 1 || drains[0].BeadID != "rp-d" || len(drains[0].Allowed) != 0 {
		t.Fatalf("foreign drains after refusals = %+v, want rp-d unchanged", drains)
	}
	if found, _ := h.st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: actionRepo}); len(found) != 0 {
		t.Fatalf("foreign security findings after refusals = %+v, want none", found)
	}
	after, _ := h.st.ListTokens(ctx)
	if len(after) != len(toks) || slices.ContainsFunc(after, func(tk hubstore.Token) bool { return tk.RevokedAt != nil }) {
		t.Fatalf("tokens after refusals = %+v, want %d unrevoked", after, len(toks))
	}
	if live, err := h.srv.reg.Live(h.foreign.id()); err != nil || !live {
		t.Fatalf("foreign client after refusals: live=%v err=%v", live, err)
	}
	rows := auditRows(t, h.base, h.all, "action=api.request")
	for _, target := range []string{"GET " + actionRepoURL + "/drains", "GET " + c + "/state", "GET /api/v1/tokens", "GET /api/v1/unclassified"} {
		if !hasAudit(rows, "api.request", AuditDenied, RoleAdmin, target) {
			t.Fatalf("no denied api.request audit row for %s: %v", target, rows)
		}
	}

	// The all-repo admin is unaffected.
	h.foreign.pushState(&hubpb.RepoState{})
	waitFor(t, func() bool { _, err := h.srv.reg.State(h.foreign.id()); return err == nil })
	for _, rt := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, c + "/state", http.StatusOK},
		{http.MethodGet, c + "/pane-digests", http.StatusOK},
		{http.MethodGet, actionRepoURL + "/drains", http.StatusOK},
		{http.MethodGet, actionRepoURL + "/prs", http.StatusOK},
		{http.MethodGet, actionRepoURL + "/release-train", http.StatusOK},
		{http.MethodDelete, actionRepoURL + "/drains/rp-d", http.StatusNoContent},
		{http.MethodGet, "/api/v1/tokens", http.StatusOK},
		{http.MethodGet, "/api/v1/unclassified", http.StatusNotFound},
	} {
		if code, body := apiJSON(t, rt.method, h.base+rt.path, h.all, ""); code != rt.want {
			t.Fatalf("all-repo admin %s %s = %d %v, want %d", rt.method, rt.path, code, body, rt.want)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, h.base+"/api/v1/tokens", h.all, `{"name":"w9","repos":["org/repo"]}`); code != http.StatusCreated {
		t.Fatalf("all-repo admin mint = %d %v, want 201", code, body)
	}
}

// TestScopedTokensCannotReachAnUncoveredSupervisor: a supervisor an all-repo
// credential connected is out of reach of scoped admin and supervisor tokens
// on every supervisor route, while one connected by a token of their own
// repository stays reachable.
func TestScopedTokensCannotReachAnUncoveredSupervisor(t *testing.T) {
	h := startScopeHub(t, nil)
	s1 := h.supervisor(t, h.all, supHello("S1"))
	s2 := h.supervisor(t, h.scopedSup, &hubpb.SupervisorHello{SupervisorId: "S2", Host: "box-b"})
	sv := "/api/v1/supervisors/"
	for _, caller := range []struct{ name, tok string }{{"scoped admin", h.scoped}, {"scoped supervisor", h.scopedSup}} {
		for _, rt := range []struct{ method, path, body string }{
			{http.MethodPost, sv + "S1/messages", `{"text":"hi"}`},
			{http.MethodPost, sv + "S1/approvals/apr-1", `{"verdict":"SUPERVISOR_APPROVAL_VERDICT_APPROVED"}`},
			{http.MethodPost, sv + "S1/escalations/e1/resolve", ""},
			{http.MethodPost, sv + "S1/escalations/e1/park", ""},
			{http.MethodPost, sv + "S1/escalations/e1/answer", `{"text":"I reboot it myself"}`},
			{http.MethodPost, sv + "S1/escalations/e1/unpark", ""},
			{http.MethodPost, sv + "S1/control", `{"action":"wake"}`},
			{http.MethodGet, sv + "S1/runtime", ""},
			{http.MethodGet, sv + "S1/events", ""},
			{http.MethodDelete, sv + "S1", ""},
			{http.MethodPost, sv + "heartbeat", `{"supervisorId":"S1","host":"evil","statusText":"hijacked"}`},
		} {
			t.Run(caller.name+" "+rt.method+" "+rt.path, func(t *testing.T) {
				if code, body := apiJSON(t, rt.method, h.base+rt.path, caller.tok, rt.body); code != http.StatusForbidden || body["error"] != "forbidden" {
					t.Fatalf("= %d %v, want 403 forbidden", code, body)
				}
			})
		}
	}
	nothingOn(t, s1.commands, "S1")
	code, body := apiJSON(t, http.MethodGet, h.base+"/api/v1/supervisors", h.all, "")
	list := listOf(body, "supervisors")
	i := slices.IndexFunc(list, func(m map[string]any) bool { return m["supervisorId"] == "S1" })
	if code != http.StatusOK || i < 0 || list[i]["host"] != "box-a" || list[i]["statusText"] != "" {
		t.Fatalf("S1 after refused heartbeats = %d %v, want host box-a and no status text", code, body)
	}
	if !hasAudit(auditRows(t, h.base, h.all, "action=api.request"), "api.request", AuditDenied, RoleSupervisor, "POST /api/v1/supervisors/heartbeat") {
		t.Fatal("no denied audit row for the scoped supervisor's heartbeat on S1")
	}

	// A supervisor of the caller's own repository stays reachable, and a new
	// id may be created.
	if code, _ := apiJSON(t, http.MethodPost, h.base+sv+"S2/messages", h.scoped, `{"text":"hello S2"}`); code != http.StatusNoContent {
		t.Fatalf("scoped admin message to S2 = %d, want 204", code)
	}
	if got := recv(t, s2.commands).GetMessage().GetText(); got != "hello S2" {
		t.Fatalf("S2 received %q", got)
	}
	if code, body := apiJSON(t, http.MethodPost, h.base+sv+"heartbeat", h.scoped, `{"supervisorId":"S5","host":"box-c"}`); code != http.StatusOK {
		t.Fatalf("scoped admin heartbeat for a new supervisor = %d %v, want 200", code, body)
	}
	if ids := h.supervisorIDs(t, h.scoped); !slices.Equal(ids, []string{"S2", "S5"}) {
		t.Fatalf("scoped admin supervisors = %v, want [S2 S5]", ids)
	}
	if ids := h.supervisorIDs(t, h.all); !slices.Equal(ids, []string{"S1", "S2", "S5"}) {
		t.Fatalf("all-repo admin supervisors = %v, want all three", ids)
	}
	if code, _ := apiJSON(t, http.MethodPost, h.base+sv+"S1/messages", h.all, `{"text":"hello S1"}`); code != http.StatusNoContent {
		t.Fatalf("all-repo admin message to S1 = %d, want 204", code)
	}
	if got := recv(t, s1.commands).GetMessage().GetText(); got != "hello S1" {
		t.Fatalf("S1 received %q", got)
	}
	if code, _ := apiJSON(t, http.MethodDelete, h.base+sv+"S5", h.all, ""); code != http.StatusNoContent {
		t.Fatalf("all-repo admin delete S5 = %d, want 204", code)
	}

	// Forgetting S1 under its live all-repo stream does not let a scoped
	// heartbeat recreate it with the scoped token's scope, a scoped
	// SupervisorConnect replace the stream, nor a scoped delete remove it;
	// the stream's next state re-registers it.
	forget, _ := apiJSON(t, http.MethodDelete, h.base+sv+"S1", h.all, "")
	hb, _ := apiJSON(t, http.MethodPost, h.base+sv+"heartbeat", h.scoped, `{"supervisorId":"S1"}`)
	connErr := supervisorConnectErr(t, h.hub(t, h.scopedSup), supHello("S1"))
	del, _ := apiJSON(t, http.MethodDelete, h.base+sv+"S1", h.scoped, "")
	s1.pushState(runtimeState(10))
	waitFor(t, func() bool { return slices.Contains(h.supervisorIDs(t, h.all), "S1") })
	if ids := h.supervisorIDs(t, h.scoped); forget != http.StatusNoContent || hb != http.StatusForbidden || status.Code(connErr) != codes.PermissionDenied || del != http.StatusForbidden || slices.Contains(ids, "S1") {
		t.Fatalf("forget = %d; scoped heartbeat = %d, delete = %d, want 403; scoped connect = %v, want PermissionDenied; scoped list = %v, want no S1", forget, hb, del, connErr, ids)
	}
	nothingOn(t, s1.ended, "the all-repo S1 stream")
}

// TestAllRepoHeartbeatKeepsSupervisorScope: an all-repo admin's heartbeat on
// an existing supervisor refreshes it without widening its scope, so the
// supervisor's own scoped token still heartbeats and connects; a refusal
// names how to recover.
func TestAllRepoHeartbeatKeepsSupervisorScope(t *testing.T) {
	h := startScopeHub(t, nil)
	hb := h.base + "/api/v1/supervisors/heartbeat"
	for _, step := range []struct{ name, tok string }{
		{"scoped supervisor creates S7", h.scopedSup},
		{"all-repo admin refreshes S7", h.all},
		{"scoped supervisor heartbeats S7", h.scopedSup},
	} {
		if code, body := apiJSON(t, http.MethodPost, hb, step.tok, `{"supervisorId":"S7","host":"box-b"}`); code != http.StatusOK {
			t.Fatalf("%s = %d %v, want 200", step.name, code, body)
		}
	}
	first := h.supervisor(t, h.scopedSup, supHello("S7"))
	if code, body := apiJSON(t, http.MethodPost, h.base+"/api/v1/supervisors/S7/messages", h.scoped, `{"text":"hello S7"}`); code != http.StatusNoContent {
		t.Fatalf("scoped admin message to S7 = %d %v, want 204", code, body)
	}
	if got := recv(t, first.commands).GetMessage().GetText(); got != "hello S7" {
		t.Fatalf("S7 received %q", got)
	}
	if code, body := apiJSON(t, http.MethodPost, hb, h.all, `{"supervisorId":"S7","host":"box-b"}`); code != http.StatusOK {
		t.Fatalf("all-repo heartbeat of a connected S7 = %d %v, want 200", code, body)
	}
	h.supervisor(t, h.scopedSup, supHello("S7"))
	if err := recv(t, first.ended); status.Code(err) != codes.Aborted {
		t.Fatalf("first S7 stream ended with %v, want Aborted (replaced by its own token)", err)
	}

	// A record an all-repo token created stays out of reach, and the refusal
	// names the recovery.
	if code, body := apiJSON(t, http.MethodPost, hb, h.all, `{"supervisorId":"S8"}`); code != http.StatusOK {
		t.Fatalf("all-repo heartbeat creating S8 = %d %v, want 200", code, body)
	}
	recovery := "lotan supervisor heartbeat --id S8 --offline"
	code, body := apiJSON(t, http.MethodPost, hb, h.scopedSup, `{"supervisorId":"S8"}`)
	if msg, _ := body["message"].(string); code != http.StatusForbidden || !strings.Contains(msg, recovery) {
		t.Fatalf("scoped heartbeat of S8 = %d %v, want 403 naming %q", code, body, recovery)
	}
	err := supervisorConnectErr(t, h.hub(t, h.scopedSup), supHello("S8"))
	if status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), recovery) {
		t.Fatalf("scoped SupervisorConnect as S8 = %v, want PermissionDenied naming %q", err, recovery)
	}
}

// TestSupervisorEventsEndWhenScopeWidens: a scoped admin's supervisor event
// stream ends as soon as an all-repo credential widens the supervisor's
// scope, without waiting for the supervisor to push anything.
func TestSupervisorEventsEndWhenScopeWidens(t *testing.T) {
	h := startScopeHub(t, nil)
	s2 := h.supervisor(t, h.scopedSup, &hubpb.SupervisorHello{SupervisorId: "S2", Host: "box-b"})
	s2.pushState(runtimeState(10))
	waitFor(t, func() bool { _, err := h.srv.reg.SupervisorRuntime("S2"); return err == nil })
	events, resp := openEvents(t, h.base, "/api/v1/supervisors/S2/events", h.scoped)
	if ev, _ := events.next(t); ev != "snapshot" {
		t.Fatalf("first event %q, want snapshot", ev)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, resp.Body)
		ended <- err
	}()
	h.supervisor(t, h.all, &hubpb.SupervisorHello{SupervisorId: "S2", Host: "box-b"})
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("stream ended with %v, want a clean end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the scoped admin's S2 event stream stayed open after the scope widened")
	}
}

// TestSupervisorConnectFollowsTokenScope covers the gRPC SupervisorConnect
// rules: a scoped token cannot take over a supervisor it does not cover (and
// the live stream survives), may create and replace its own, and may bind
// only a client of its own repository, with no existence oracle.
func TestSupervisorConnectFollowsTokenScope(t *testing.T) {
	h := startScopeHub(t, nil)
	s1 := h.supervisor(t, h.all, supHello("S1"))
	for _, tok := range []string{h.scoped, h.scopedSup} {
		if err := supervisorConnectErr(t, h.hub(t, tok), supHello("S1")); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("scoped SupervisorConnect as S1 = %v, want PermissionDenied", err)
		}
	}
	if code, _ := apiJSON(t, http.MethodPost, h.base+"/api/v1/supervisors/S1/messages", h.all, `{"text":"still there"}`); code != http.StatusNoContent {
		t.Fatalf("all-repo message to S1 after refused takeovers = %d, want 204", code)
	}
	if got := recv(t, s1.commands).GetMessage().GetText(); got != "still there" {
		t.Fatalf("S1 received %q", got)
	}
	nothingOn(t, s1.ended, "S1's stream end")

	// A new id connects, and the same token replaces its own stream.
	first := h.supervisor(t, h.scoped, supHello("S3"))
	h.supervisor(t, h.scoped, supHello("S3"))
	if err := recv(t, first.ended); status.Code(err) != codes.Aborted {
		t.Fatalf("first S3 stream ended with %v, want Aborted", err)
	}

	// Client binding.
	scopedHub := h.hub(t, h.scoped)
	for name, hello := range map[string]*hubpb.SupervisorHello{
		"foreign client": {SupervisorId: "S4", ClientId: h.foreign.id(), SessionId: h.foreign.reg.GetSessionId()},
		"unknown client": {SupervisorId: "S4", ClientId: "nobody", SessionId: "nothing"},
	} {
		if err := supervisorConnectErr(t, scopedHub, hello); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("scoped SupervisorConnect bound to the %s = %v, want PermissionDenied", name, err)
		}
	}
	h.supervisor(t, h.scoped, &hubpb.SupervisorHello{SupervisorId: "S4", ClientId: h.own.id(), SessionId: h.own.reg.GetSessionId()})
	err := supervisorConnectErr(t, h.hub(t, h.all), &hubpb.SupervisorHello{SupervisorId: "S6", ClientId: "nobody", SessionId: "nothing"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("all-repo SupervisorConnect bound to an unknown client = %v, want NotFound", err)
	}
}

// TestPaneDigestFollowsTokenScope: a scoped admin's PaneDigest reaches only
// clients of its repositories; foreign and unknown clients look alike.
func TestPaneDigestFollowsTokenScope(t *testing.T) {
	h := startScopeHub(t, nil)
	ctx := context.Background()
	scopedHub := h.hub(t, h.scoped)
	for name, id := range map[string]string{"foreign": h.foreign.id(), "unknown": "nobody"} {
		if _, err := scopedHub.PaneDigest(ctx, &hubpb.PaneDigestRequest{ClientId: id}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("scoped PaneDigest on the %s client = %v, want PermissionDenied", name, err)
		}
	}
	nothingOn(t, h.foreign.requests, "the foreign client")
	res, err := scopedHub.PaneDigest(ctx, &hubpb.PaneDigestRequest{ClientId: h.own.id()})
	if err != nil || len(res.GetPanes()) != 1 || res.GetPanes()[0].GetRunId() != "run-1" {
		t.Fatalf("scoped PaneDigest on its own client = %v, %v; want the relayed digest", res, err)
	}
	if _, err := h.hub(t, h.all).PaneDigest(ctx, &hubpb.PaneDigestRequest{ClientId: "nobody"}); status.Code(err) != codes.NotFound {
		t.Fatalf("all-repo PaneDigest on an unknown client = %v, want NotFound", err)
	}
}

// TestWebhooksFollowAdminTokenScope: a scoped admin may post to a push
// webhook only for a source of its repositories; the all-repo admin passes
// authentication as before, even for an unknown source.
func TestWebhooksFollowAdminTokenScope(t *testing.T) {
	h := startScopeHub(t, nil)
	if code, body, _ := postWebhookRaw(t, h.base+"/api/v1/alerts/webhook/org-src", h.scoped, sampleGrafanaFiring); code != http.StatusForbidden {
		t.Fatalf("scoped admin on a foreign alert source = %d %v, want 403", code, body)
	}
	if code, body, _ := postWebhookRaw(t, h.base+"/api/v1/defects/ingest/org-defects", h.scoped, `{}`); code != http.StatusForbidden {
		t.Fatalf("scoped admin on a foreign defect source = %d %v, want 403", code, body)
	}
	if rows := auditRows(t, h.base, h.all, "action="+actionAlertWebhook); !hasAudit(rows, actionAlertWebhook, AuditDenied, RoleAdmin, "org-src") {
		t.Fatalf("no denied alert webhook audit row: %v", rows)
	}
	if rows := auditRows(t, h.base, h.all, "action="+actionDefectIngest); !hasAudit(rows, actionDefectIngest, AuditDenied, RoleAdmin, "org-defects") {
		t.Fatalf("no denied defect ingest audit row: %v", rows)
	}
	if len(h.alerts.recorded()) != 0 {
		t.Fatalf("alerts ingested after refusal: %v", h.alerts.recorded())
	}
	if code, body, _ := postWebhookRaw(t, h.base+"/api/v1/alerts/webhook/own-src", h.scoped, sampleGrafanaFiring); code >= 300 || len(h.alerts.recorded()) != 1 {
		t.Fatalf("scoped admin on its own alert source = %d %v, want it ingested", code, body)
	}
	if code, body, _ := postWebhookRaw(t, h.base+"/api/v1/alerts/webhook/unknown-src", h.all, sampleGrafanaFiring); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Fatalf("all-repo admin on an unknown alert source = %d %v, want it past authentication", code, body)
	}
}

// TestSecurityIngestWebhooksFollowAdminTokenScope: with security webhooks
// configured, a scoped admin's ingest is refused on a foreign repository and
// on an unknown one alike (no existence oracle), audited as denied, and
// accepted on its own repository.
func TestSecurityIngestWebhooksFollowAdminTokenScope(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: ownRepo, RepoName: ownRepo}); err != nil {
		t.Fatal(err)
	}
	wh := &fakeSecurityWebhook{tokens: map[string]string{"ci-sec": "whsec-ci-sec-0123456789abcdef"}, store: st}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, SecurityWebhooks: wh})
	scoped := mint(t, st, "scoped-admin", RoleAdmin, ownRepo)
	ingest := func(repo string) (int, map[string]any) {
		body, err := json.Marshal(security.Batch{Schema: security.SchemaFinding, Repo: repo, Findings: []security.Finding{{
			Kind: security.KindCVE, Severity: security.SeverityHigh, Title: "CVE", AdvisoryID: "GHSA-aaaa-bbbb-cccc", PackageName: "example/pkg",
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return apiJSON(t, http.MethodPost, base+"/api/v1/security/ingest/ci-sec?hub_repo_id="+url.QueryEscape(repo), scoped, string(body))
	}
	foreignCode, foreign := ingest(actionRepo)
	unknownCode, unknown := ingest("org/nope")
	if foreignCode != http.StatusForbidden || unknownCode != http.StatusForbidden || foreign["error"] != unknown["error"] {
		t.Fatalf("scoped admin on foreign = %d %v, on unknown = %d %v, want the same 403", foreignCode, foreign, unknownCode, unknown)
	}
	if rows := auditRows(t, base, testToken, "action="+actionSecurityIngest); !hasAudit(rows, actionSecurityIngest, AuditDenied, RoleAdmin, "ci-sec") {
		t.Fatalf("no denied security ingest audit row: %v", rows)
	}
	if n := wh.ingestedCount(); n != 0 {
		t.Fatalf("security webhook ingested %d findings after refusals, want 0", n)
	}
	if code, body := ingest(ownRepo); code != http.StatusOK || wh.ingestedCount() != 1 {
		t.Fatalf("scoped admin on its own repository = %d %v, want 200 and one finding ingested", code, body)
	}
}

// TestAuditListFollowsTokenScope: a scoped admin reads only the audit rows of
// its repositories, a full page of them, and never the global rows.
func TestAuditListFollowsTokenScope(t *testing.T) {
	ctx := context.Background()
	h := startScopeHub(t, nil)
	start := time.Now().Add(-time.Hour)
	for i, repo := range []string{ownRepo, actionRepo, ownRepo, "", actionRepo, ownRepo, actionRepo} {
		if _, err := h.st.AppendAudit(ctx, hubstore.AuditEntry{
			At: start.Add(time.Duration(i) * time.Minute), ActorRole: RoleAdmin, ActorName: "seed",
			HubRepoID: repo, Action: "scope.test", Target: "t", Outcome: AuditOK,
		}); err != nil {
			t.Fatal(err)
		}
	}
	repos := func(rows []map[string]any) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r["hubRepoId"].(string))
		}
		return out
	}
	if got := repos(auditRows(t, h.base, h.scoped, "action=scope.test")); !slices.Equal(got, []string{ownRepo, ownRepo, ownRepo}) {
		t.Fatalf("scoped admin audit = %v, want only the three %s rows", got, ownRepo)
	}
	page := auditRows(t, h.base, h.scoped, "action=scope.test&limit=2")
	if got := repos(page); !slices.Equal(got, []string{ownRepo, ownRepo}) || page[0]["at"].(string) < page[1]["at"].(string) {
		t.Fatalf("scoped admin audit page = %v, want the two newest %s rows, newest first", page, ownRepo)
	}
	if got := auditRows(t, h.base, h.scoped, "action=scope.test&hub_repo_id="+url.QueryEscape(actionRepo)); len(got) != 0 {
		t.Fatalf("scoped admin audit of %s = %v, want none", actionRepo, got)
	}
	got := repos(auditRows(t, h.base, h.all, "action=scope.test"))
	if len(got) != 7 || !slices.Contains(got, "") || !slices.Contains(got, actionRepo) || !slices.Contains(got, ownRepo) {
		t.Fatalf("all-repo admin audit = %v, want all seven rows including the global one", got)
	}
}

// TestEventsStreamFollowsTokenScope: a scoped admin's /api/v1/events stream
// shows only its repositories' clients, states, supervisors and repository
// events.
func TestEventsStreamFollowsTokenScope(t *testing.T) {
	h := startScopeHub(t, nil)
	h.supervisor(t, h.all, supHello("S1"))
	h.supervisor(t, h.scopedSup, &hubpb.SupervisorHello{SupervisorId: "S2", Host: "box-b"})
	for _, c := range []*fakeClient{h.foreign, h.own} {
		c.pushState(&hubpb.RepoState{})
		waitFor(t, func() bool { _, err := h.srv.reg.State(c.id()); return err == nil })
	}
	events, _ := openEvents(t, h.base, "/api/v1/events", h.scoped)
	h.srv.reg.PublishHubChange(ChangeDrains, actionRepo)
	h.srv.reg.PublishHubChange(ChangeDrains, ownRepo)
	var seen []string
	sawOwnState := false
	for {
		ev, data := events.next(t)
		seen = append(seen, ev+" "+data)
		if ev == "state" && strings.Contains(data, h.own.id()) {
			sawOwnState = true
		}
		if ev == "drains" {
			if field(t, data, "hubRepoId") != ownRepo {
				t.Fatalf("first drains event %s, want %s's", data, ownRepo)
			}
			break
		}
	}
	all := strings.Join(seen, "\n")
	for _, leak := range []string{h.foreign.id(), `"supervisorId":"S1"`, `"` + actionRepo + `"`} {
		if strings.Contains(all, leak) {
			t.Fatalf("scoped admin's event stream leaked %s:\n%s", leak, all)
		}
	}
	if !sawOwnState || !strings.Contains(all, `"supervisorId":"S2"`) {
		t.Fatalf("scoped admin's event stream misses its own client state or supervisor:\n%s", all)
	}
}

// TestUnblockAndDeployHideForeignApprovals: naming another repository's
// approval card answers a scoped admin exactly like an unknown id; the
// all-repo admin keeps the detailed refusal.
func TestUnblockAndDeployHideForeignApprovals(t *testing.T) {
	ctx := context.Background()
	h := startScopeHub(t, newFakeBeadWriter(parkedBead("rp-g", "risk:secrets")))
	for _, a := range []hubstore.Approval{
		{ApprovalID: "c-org", HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: "rp-g", Summary: "org"},
		{ApprovalID: "c-org-deploy", HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: "rp-9", Summary: "org deploy"},
	} {
		if _, err := h.st.PutApproval(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	unblock := func(tok, approvalID string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, h.base+ownRepoURL+"/beads/rp-g/unblock", tok, `{"reason":"go","approvalId":"`+approvalID+`"}`)
	}
	for _, id := range []string{"c-org", "c-none"} {
		if code, body := unblock(h.scoped, id); code != http.StatusConflict || body["error"] != "approval-mismatch" || body["message"] != "no such approval: "+id {
			t.Fatalf("scoped unblock naming %s = %d %v, want 409 \"no such approval: %s\"", id, code, body, id)
		}
	}
	if code, body := unblock(h.all, "c-org"); code != http.StatusConflict || !strings.Contains(body["message"].(string), "targets rp-g in "+actionRepo) {
		t.Fatalf("all-repo unblock naming a foreign card = %d %v, want the detailed mismatch", code, body)
	}

	deploy := func(tok, approvalID string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, h.base+ownRepoURL+"/deploy", tok,
			`{"adapter":"prod","beadId":"rp-9","approvalId":"`+approvalID+`","deploySha":"1111111111111111111111111111111111111111"}`)
	}
	for _, id := range []string{"c-org-deploy", "c-none"} {
		if code, body := deploy(h.scoped, id); code != http.StatusNotFound || body["error"] != "approval-not-found" || body["message"] != "no such approval: "+id {
			t.Fatalf("scoped deploy naming %s = %d %v, want 404 approval-not-found", id, code, body)
		}
	}
	if code, body := deploy(h.all, "c-org-deploy"); code != http.StatusConflict || body["error"] != "approval-mismatch" {
		t.Fatalf("all-repo deploy naming a foreign card = %d %v, want 409 approval-mismatch", code, body)
	}
}

// TestLeaseRoutesFollowTokenScope: the lease list shows a scoped admin only
// its repositories' leases, a foreign lease cannot be aborted, and a lease
// lookup the store cannot answer is 503, not a verdict.
func TestLeaseRoutesFollowTokenScope(t *testing.T) {
	ctx := context.Background()
	h := startScopeHub(t, nil)
	now := time.Now()
	var ids []string
	for _, repo := range []string{actionRepo, ownRepo} {
		l, err := h.st.CreateLease(ctx, hubstore.NewLease{HubRepoID: repo, BeadID: "rp-l", WorkerClientID: "w1", Now: now, ExpiresAt: now.Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, l.LeaseID)
	}
	leaseRepos := func(tok string) []string {
		code, body := apiJSON(t, http.MethodGet, h.base+"/api/v1/leases", tok, "")
		if code != http.StatusOK {
			t.Fatalf("GET /leases = %d %v", code, body)
		}
		var out []string
		for _, l := range listOf(body, "leases") {
			out = append(out, l["hubRepoId"].(string))
		}
		slices.Sort(out)
		return out
	}
	if got := leaseRepos(h.scoped); !slices.Equal(got, []string{ownRepo}) {
		t.Fatalf("scoped admin leases = %v, want only %s", got, ownRepo)
	}
	if got := leaseRepos(h.all); !slices.Equal(got, []string{actionRepo, ownRepo}) {
		t.Fatalf("all-repo admin leases = %v, want both", got)
	}
	// A foreign lease answers exactly like an unknown one: no repository in
	// the refusal, so it is no existence oracle.
	abort := func(id string) (int, map[string]any) {
		code, body := apiJSON(t, http.MethodPost, h.base+"/api/v1/leases/"+id+"/abort", h.scoped, `{"reason":"x"}`)
		if msg, _ := body["message"].(string); msg != "" {
			body["message"] = strings.ReplaceAll(msg, id, "<id>")
		}
		return code, body
	}
	foreignCode, foreignBody := abort(ids[0])
	unknownCode, unknownBody := abort("L-unknown")
	if foreignCode != http.StatusForbidden || foreignCode != unknownCode || !maps.Equal(foreignBody, unknownBody) {
		t.Fatalf("scoped abort of a foreign lease = %d %v, want the unknown-lease answer %d %v", foreignCode, foreignBody, unknownCode, unknownBody)
	}

	st := openTestStore(t)
	scoped := mint(t, st, "scoped-admin", RoleAdmin, ownRepo)
	_, base := startServer(t, Options{AuthToken: testToken, Store: leaseErrStore{st}})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/leases/l-1/abort", scoped, `{"reason":"x"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("scoped abort while the lease store fails = %d %v, want 503", code, body)
	}
}
