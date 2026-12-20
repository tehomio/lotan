package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// actionRepo is the hub repository the action tests act on.
const actionRepo = "org/repo"

var actionRepoURL = "/api/v1/repos/" + url.PathEscape(actionRepo)

// jsonOf re-encodes a decoded body for field.
func jsonOf(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// seedRepo registers actionRepo in the store.
func seedRepo(t *testing.T, st hubstore.Store) {
	t.Helper()
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: actionRepo, RepoName: actionRepo}); err != nil {
		t.Fatal(err)
	}
}

// auditRows reads the audit log through the API as tok.
func auditRows(t *testing.T, base, tok, query string) []map[string]any {
	t.Helper()
	code, body := apiJSON(t, http.MethodGet, base+"/api/v1/audit?"+query, tok, "")
	if code != http.StatusOK {
		t.Fatalf("GET /audit?%s = %d %v", query, code, body)
	}
	raw, _ := body["entries"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		m, _ := e.(map[string]any)
		out = append(out, m)
	}
	return out
}

// hasAudit reports whether rows hold one with the action, outcome and actor
// role (and target, when non-empty).
func hasAudit(rows []map[string]any, action, outcome, role, target string) bool {
	for _, r := range rows {
		if r["action"] == action && r["outcome"] == outcome && r["actorRole"] == role && (target == "" || r["target"] == target) {
			return true
		}
	}
	return false
}

func TestBeadCreateTargetsAHostAndDrainsForDispatch(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	writer := newFakeBeadWriter()
	d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: writer.tracker, Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{
		AuthToken: testToken, Store: st, Dispatcher: d, Trackers: writer.tracker,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	hub, closeHub, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHub()
	workers := map[string]*fakeClient{}
	for _, host := range []string{"laptop", "gpu-box"} {
		req := registerRequest("tevel")
		req.Host, req.RepoName, req.Mode = host, actionRepo, "worker"
		req.Capabilities = &hubpb.WorkerCapabilities{Harnesses: []string{"claude"}, MaxSlots: 1}
		req.Tracker = &hubpb.RepoTrackerInfo{DoltHost: "dolt", DoltDatabase: "repo"}
		w := newFakeClient(t, srv, hub, req, func(*hubpb.Request) *hubpb.Reply { return nil })
		w.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Capacity{Capacity: &hubpb.WorkerCapacity{FreeSlots: 1}}})
		workers[host] = w
	}
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", sup,
		`{"title":"retrain","targetHost":"GPU-Box","targetTags":["cuda"],"drain":true,"drainNote":"now"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST beads = %d %v, want 201", code, body)
	}
	bead, _ := body["bead"].(map[string]any)
	id, _ := bead["id"].(string)
	if drain, _ := body["drain"].(map[string]any); drain["beadId"] != id || drain["setBy"] != "sup" {
		t.Fatalf("POST beads drain = %v, want %s drained by sup", body["drain"], id)
	}
	rec, err := writer.Show(id)
	if err != nil || !strings.Contains(strings.Join(rec.Labels, ","), "host:GPU-Box") || !strings.Contains(strings.Join(rec.Labels, ","), "worker-tag:cuda") {
		t.Fatalf("created bead = %+v, %v; want host and tag labels", rec, err)
	}
	if code, body := apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/"+id, sup, `{"removeLabels":["worker-tag:cuda"],"note":"any gpu box"}`); code != http.StatusOK {
		t.Fatalf("PATCH bead = %d %v, want 200", code, body)
	}

	// The drained bead goes to the named host only.
	var lease *hubpb.DispatchLease
	waitFor(t, func() bool {
		if err := d.Tick(ctx); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		select {
		case m := <-workers["gpu-box"].leases:
			lease = m.GetDispatchLease()
		default:
		}
		return lease != nil
	})
	if lease.GetBeadId() != id {
		t.Fatalf("gpu-box leased %v, want %s", lease, id)
	}
	select {
	case m := <-workers["laptop"].leases:
		t.Fatalf("laptop was leased %v; the bead targets gpu-box", m)
	default:
	}

	// A missing parent fails the create and nothing is written or drained.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", sup, `{"title":"orphan","parent":"rp-404","drain":true}`); code != http.StatusNotFound {
		t.Fatalf("POST beads with a missing parent = %d, want 404", code)
	}
	if drains, _ := st.ListDrains(ctx, actionRepo); len(drains) != 1 {
		t.Fatalf("drains = %+v, want only the created bead", drains)
	}

	rows := auditRows(t, base, sup, "hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, "bead.create_drain", "ok", RoleSupervisor, id) || !hasAudit(rows, "bead.update", "ok", RoleSupervisor, id) ||
		!hasAudit(rows, "bead.create_drain", "failed", RoleSupervisor, "") {
		t.Fatalf("audit = %v, want the create, update and failed create", rows)
	}
}

func TestPRMergeIsHeldInPatchOnlyUntilAnAdminOpensTheWindow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	prompt, err := st.PutApproval(ctx, hubstore.Approval{HubRepoID: actionRepo, Kind: "release-train", TargetRef: "v1.4.0", Summary: "open?", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, LastMajorTag: "v1.4.0", PromptApprovalID: prompt.ApprovalID, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 7, Title: "feat: new capability", HeadSHA: "aaa111"},
		{Number: 8, Title: "fix: crash", HeadSHA: "bbb222"},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	if code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/prs", sup, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "prs", 0, "classification") != "capability" || field(t, jsonOf(t, body), "prs", 0, "mergeAllowed") != false ||
		field(t, jsonOf(t, body), "prs", 1, "mergeAllowed") != true {
		t.Fatalf("GET prs = %d %v, want #7 held and #8 mergeable", code, body)
	}
	merge := func(tok string, n, sha string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/"+n+"/merge", tok, `{"headSha":"`+sha+`"}`)
	}
	if code, body := merge(sup, "7", "aaa111"); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("merge of a capability in patch-only = %d %v, want 409", code, body)
	}
	if code, _ := merge(sup, "8", "bbb222"); code != http.StatusOK {
		t.Fatalf("merge of a fix in patch-only = %d, want 200", code)
	}
	if code, body := merge(sup, "7", "stale"); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("merge at a stale head = %d %v, want 409 head-moved", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/open", sup, ""); code != http.StatusForbidden {
		t.Fatalf("supervisor release-train open = %d, want 403", code)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/open", testToken, `{"note":"go"}`); code != http.StatusOK ||
		body["mode"] != "accepting-capabilities" {
		t.Fatalf("admin release-train open = %d %v, want accepting-capabilities", code, body)
	}
	if a, err := st.GetApproval(ctx, prompt.ApprovalID); err != nil || a.Status != hubstore.ApprovalApproved {
		t.Fatalf("capability prompt = %+v, %v; want approved by the open", a, err)
	}
	if code, body := merge(sup, "7", "aaa111"); code != http.StatusOK || body["merged"] != true {
		t.Fatalf("merge after the window opened = %d %v, want 200", code, body)
	}
	// A release hold blocks every merge, even a fix.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"incident"}`); code != http.StatusOK {
		t.Fatalf("admin release hold = %d, want 200", code)
	}
	if code, body := merge(sup, "8", "bbb222"); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("merge under release_hold = %d %v, want 409", code, body)
	}
	got := prs.merges()
	if len(got) != 2 || got[0].Number != 8 || got[1].Number != 7 || got[1].HeadSHA != "aaa111" || got[1].Method != supervisorforge.MergeSquash {
		t.Fatalf("merges = %+v, want #8 then #7 at its reviewed head", got)
	}

	rows := auditRows(t, base, sup, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=pr.merge")
	if !hasAudit(rows, "pr.merge", "denied", RoleSupervisor, "#7") || !hasAudit(rows, "pr.merge", "ok", RoleSupervisor, "#7") {
		t.Fatalf("pr.merge audit = %v, want the denied and the merged #7", rows)
	}
	if rows := auditRows(t, base, testToken, "action=release_train.open"); !hasAudit(rows, "release_train.open", "ok", RoleAdmin, "") ||
		!hasAudit(auditRows(t, base, testToken, "action=api.request"), "api.request", "denied", RoleSupervisor, "") {
		t.Fatalf("release-train audit = %v, want the admin open and the denied supervisor attempt", rows)
	}
}

func TestReleaseTrainReadsTheForgeOnlyWhenPRsCanBeHeldAndBoundsTheLookup(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 7, Title: "feat: new capability"},
		{Number: 8, Title: "fix: crash"},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})
	get := func() map[string]any {
		t.Helper()
		code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-train", testToken, "")
		if code != http.StatusOK {
			t.Fatalf("GET release-train = %d %v, want 200", code, body)
		}
		return body
	}

	if body := get(); body["heldPrs"] != nil {
		t.Fatalf("open window held %v, want none", body["heldPrs"])
	}
	if full, summary := prs.listCalls(); full+summary != 0 {
		t.Fatalf("forge lists = %d full, %d summary; want none while accepting capabilities", full, summary)
	}

	rt := hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, UpdatedAt: time.Now()}
	if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
		t.Fatal(err)
	}
	body := get()
	if field(t, jsonOf(t, body), "heldPrs", 0, "number") != float64(7) || len(body["heldPrs"].([]any)) != 1 {
		t.Fatalf("patch-only heldPrs = %v, want only #7", body["heldPrs"])
	}
	if full, summary := prs.listCalls(); full != 0 || summary != 1 {
		t.Fatalf("forge lists = %d full, %d summary; want one summary list", full, summary)
	}

	// A slow forge answers 200 with prsError once the lookup bound expires.
	_, base = startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: &hangingPullRequests{}, ReleaseTrainPRTimeout: time.Millisecond})
	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-train", testToken, "")
	if code != http.StatusOK || body["prsError"] == nil || body["prsError"] == "" {
		t.Fatalf("GET release-train on a hung forge = %d %v, want 200 with prsError", code, body)
	}
}

func TestDeployIsRefusedOnHoldOrWithoutApprovalAndRunsOnceApproved(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	marker := filepath.Join(t.TempDir(), "deployed")
	prog := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"prod":    {Command: []string{prog}, RequireApproval: true},
		"staging": {Command: []string{prog}, RequireApproval: true},
	}}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Deployer: executor})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	other := mint(t, st, "sup-other", RoleSupervisor, "org/other")

	// Connected supervisors: the one scoped to the repo hears the decision,
	// the one scoped elsewhere does not.
	supHub, closeSup, err := dialAs(base, sup)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSup()
	watcher := newFakeSupervisor(t, srv, supHub, supHello("watcher"), ackAll)
	otherHub, closeOther, err := dialAs(base, other)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOther()
	outsider := newFakeSupervisor(t, srv, otherHub, supHello("outsider"), ackAll)

	deploy := func() (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"rp-9"}`)
	}
	ran := func() bool { _, err := os.Stat(marker); return err == nil }

	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", sup, `{"deployHold":true}`); code != http.StatusForbidden {
		t.Fatalf("supervisor hold = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true,"reason":"freeze"}`); code != http.StatusOK {
		t.Fatalf("admin hold = %d, want 200", code)
	}
	if code, body := deploy(); code != http.StatusConflict || body["error"] != "deploy-hold" || ran() {
		t.Fatalf("deploy under deploy_hold = %d %v (ran=%v), want 409 without running", code, body, ran())
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("admin clear hold = %d, want 200", code)
	}
	code, body := deploy()
	approvalID, _ := body["approvalId"].(string)
	if code != http.StatusConflict || body["error"] != "approval-required" || approvalID == "" || ran() {
		t.Fatalf("unapproved deploy = %d %v (ran=%v), want 409 opening an approval card", code, body, ran())
	}
	if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/approvals?status=pending&hub_repo_id="+url.QueryEscape(actionRepo), sup, ""); code != http.StatusOK ||
		field(t, jsonOf(t, body), "approvals", 0, "approvalId") != approvalID {
		t.Fatalf("pending approvals = %d %v, want the deploy card", code, body)
	}
	if code, _ := deploy(); code != http.StatusConflict || ran() {
		t.Fatalf("deploy while the card is pending = %d (ran=%v), want 409", code, ran())
	}
	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+approvalID+"/decide", sup, `{"decision":"approve"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor decide = %d, want 403", code)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+approvalID+"/decide", testToken, `{"decision":"approve","note":"ok"}`); code != http.StatusOK ||
		body["status"] != "approved" {
		t.Fatalf("admin decide = %d %v, want approved", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+approvalID+"/decide", testToken, `{"decision":"reject"}`); code != http.StatusConflict {
		t.Fatalf("second decide = %d, want 409", code)
	}
	wake := recv(t, watcher.commands).GetWake()
	if wake.GetFlow() != "deploy" || wake.GetKind() != "approval-decided" || wake.GetTarget() != approvalID || wake.GetHubRepoId() != actionRepo {
		t.Fatalf("supervisor wake = %v, want the deploy approval decision", wake)
	}
	select {
	case cmd := <-outsider.commands:
		t.Fatalf("a supervisor scoped to another repo was woken with %v", cmd)
	case <-time.After(100 * time.Millisecond):
	}

	// The approved card authorizes only its own target and adapter.
	for _, req := range []string{
		`{"adapter":"prod","beadId":"rp-10","approvalId":"` + approvalID + `"}`,
		`{"adapter":"staging","beadId":"rp-9","approvalId":"` + approvalID + `"}`,
	} {
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, req); code != http.StatusConflict || body["error"] != "approval-mismatch" || ran() {
			t.Fatalf("deploy %s reusing another approval = %d %v (ran=%v), want 409 approval-mismatch", req, code, body, ran())
		}
	}

	if code, body := deploy(); code != http.StatusOK || !ran() || !strings.Contains(body["stdout"].(string), "shipped") || body["approvalId"] != approvalID {
		t.Fatalf("approved deploy = %d %v (ran=%v), want it run", code, body, ran())
	}

	rows := auditRows(t, base, sup, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=deploy.exec")
	denied := 0
	for _, r := range rows {
		if r["outcome"] == "denied" {
			denied++
		}
	}
	if denied != 5 || !hasAudit(rows, "deploy.exec", "ok", RoleSupervisor, "rp-9") {
		t.Fatalf("deploy audit = %v, want 5 denials and the run", rows)
	}
	if rows := auditRows(t, base, testToken, "action=approval.decide"); !hasAudit(rows, "approval.decide", "ok", RoleAdmin, approvalID) {
		t.Fatalf("decide audit = %v, want the admin approval", rows)
	}
}

func TestResetBranchRelaysToTheClientWithinItsCap(t *testing.T) {
	st := openTestStore(t)
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub, closeHub, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHub()
	c := newFakeClient(t, srv, hub, registerFor(actionRepo), func(req *hubpb.Request) *hubpb.Reply {
		if req.GetResetBranch() == nil {
			return nil
		}
		return &hubpb.Reply{Result: &hubpb.Reply_ResetBranch{ResetBranch: &hubpb.ResetBranchResult{Reset_: true, HeadSha: "deadbeef"}}}
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	resetURL := base + "/api/v1/clients/" + c.id() + "/reset-branch"

	code, body := apiJSON(t, http.MethodPost, resetURL, sup, `{"branch":"lotan/fix-1","reason":"wedged"}`)
	if code != http.StatusOK || body["headSha"] != "deadbeef" || body["resets"] != float64(1) {
		t.Fatalf("reset = %d %v, want 200 at deadbeef", code, body)
	}
	got := recv(t, c.requests).GetResetBranch()
	if got.GetBranch() != "lotan/fix-1" || got.GetBaseRef() != "origin/main" || got.GetReason() != "wedged" {
		t.Fatalf("client got %v, want lotan/fix-1 reset to origin/main", got)
	}
	if code, body := apiJSON(t, http.MethodPost, resetURL, sup, `{"branch":"lotan/fix-1","reason":"again"}`); code != http.StatusConflict || body["error"] != "reset-cap-reached" {
		t.Fatalf("reset past the cap = %d %v, want 409", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, resetURL, sup, `{"branch":"lotan/fix-1","reason":"again","override":true}`); code != http.StatusForbidden {
		t.Fatalf("supervisor override = %d, want 403", code)
	}
	select {
	case req := <-c.requests:
		t.Fatalf("client got %v after the cap", req)
	default:
	}
	if code, body := apiJSON(t, http.MethodPost, resetURL, testToken, `{"branch":"lotan/fix-1","baseRef":"origin/dev","reason":"human says","override":true}`); code != http.StatusOK ||
		body["resets"] != float64(2) {
		t.Fatalf("admin override = %d %v, want the second reset", code, body)
	}
	if got := recv(t, c.requests).GetResetBranch(); got.GetBaseRef() != "origin/dev" {
		t.Fatalf("client got %v, want the admin's base ref", got)
	}

	rows := auditRows(t, base, testToken, "action=branch.reset")
	if !hasAudit(rows, "branch.reset", "ok", RoleSupervisor, "lotan/fix-1") || !hasAudit(rows, "branch.reset", "denied", RoleSupervisor, "lotan/fix-1") ||
		!hasAudit(rows, "branch.reset", "ok", RoleAdmin, "lotan/fix-1") {
		t.Fatalf("branch.reset audit = %v, want supervisor ok and denied, admin ok", rows)
	}
}

func TestActionRoutesWithoutTheirBackendAreUnavailable(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	_, base := startServer(t, Options{AllowUnauthenticated: true, Store: st})
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, actionRepoURL + "/beads", `{"title":"x"}`},
		{http.MethodPost, actionRepoURL + "/beads/b1/close", `{"reason":"done"}`},
		{http.MethodGet, actionRepoURL + "/prs", ``},
		{http.MethodPost, actionRepoURL + "/prs/1/merge", `{"headSha":"abc"}`},
		{http.MethodPost, actionRepoURL + "/prs/1/closeout", ``},
		{http.MethodPost, actionRepoURL + "/deploy", `{"adapter":"prod"}`},
	} {
		if code, body := send(t, tc.method, base+tc.path, tc.body); code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without a backend = %d %s, want 503", tc.method, tc.path, code, body)
		}
	}
	_, bare := startServer(t, Options{AllowUnauthenticated: true})
	for _, p := range []string{"/api/v1/approvals", "/api/v1/audit", actionRepoURL + "/release-train"} {
		if code, _ := fetch(t, bare+p); code != http.StatusServiceUnavailable {
			t.Errorf("GET %s without a store = %d, want 503", p, code)
		}
	}
}
