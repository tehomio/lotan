package hubserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Host-targeted dispatch and atomic create-target-drain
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Configurable pending dependency-update pull request view
func TestReleaseTrainDefaultsToPatchOnlyHydratesHeldAndDepsAndBoundsTheLookup(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)

	// Without a forge, a fresh repo defaults to patch-only with forgeConfigured=false.
	_, bareBase := startServer(t, Options{AuthToken: testToken, Store: st})
	if code, body := apiJSON(t, http.MethodGet, bareBase+actionRepoURL+"/release-train", testToken, ""); code != http.StatusOK ||
		body["mode"] != hubstore.ModePatchOnly || body["forgeConfigured"] != false {
		t.Fatalf("GET release-train without forge = %d %v, want patch-only with forgeConfigured=false", code, body)
	}

	syncedAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertPRSyncState(ctx, hubstore.PRSyncState{
		HubRepoID: actionRepo, PRNumber: 7, HeadSHA: "aaa111", BaseSHA: "base00",
		Status: hubstore.PRSyncConflict, ErrorMessage: "merge conflict", LastAttemptAt: syncedAt, LastSyncedAt: &syncedAt,
	}); err != nil {
		t.Fatal(err)
	}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 7, Title: "feat: new capability", HeadSHA: "aaa111", BaseSHA: "base00", ChecksState: "SUCCESS", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"},
		{Number: 8, Title: "fix: crash", HeadSHA: "bbb222", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 9, Title: "chore(main): release 1.0.0", HeadRef: "release-please--branches--main", HeadSHA: "ccc333", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 10, Title: "chore(main): release 0.14.1", HeadRef: "release-please--branches--main", HeadSHA: "ddd444", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 11, Title: "chore(deps): update foo 1.2.3 -> 2.0.0", Author: "renovate[bot]", HeadSHA: "eee555", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 12, Title: "chore(deps): bump bar from 1.0.0 to 1.0.1", Author: "dependabot[bot]", HeadSHA: "fff666", ChecksState: "PENDING", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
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

	// Patch-only default: #7 (feat:) and #9 (major Release Please) are held;
	// #8 (fix:) and #10 (patch Release Please) are allowed; #11 and #12 are deps.
	body := get()
	if body["mode"] != hubstore.ModePatchOnly || body["forgeConfigured"] != true {
		t.Fatalf("GET release-train = %v, want patch-only + forgeConfigured=true", body)
	}
	held, _ := body["heldPrs"].([]any)
	deps, _ := body["dependencyPrs"].([]any)
	if len(held) != 2 || field(t, jsonOf(t, body), "heldPrs", 0, "number") != float64(7) ||
		field(t, jsonOf(t, body), "heldPrs", 0, "syncStatus") != "conflict" ||
		field(t, jsonOf(t, body), "heldPrs", 0, "syncError") != "merge conflict" ||
		field(t, jsonOf(t, body), "heldPrs", 0, "baseSha") != "base00" ||
		field(t, jsonOf(t, body), "heldPrs", 0, "readyToMerge") != false ||
		field(t, jsonOf(t, body), "heldPrs", 1, "number") != float64(9) ||
		field(t, jsonOf(t, body), "heldPrs", 1, "classification") != "release-major" ||
		field(t, jsonOf(t, body), "heldPrs", 1, "readyToMerge") != true {
		t.Fatalf("patch-only heldPrs = %v, want #7 (conflict) and #9 (release-major)", body["heldPrs"])
	}
	if len(deps) != 2 || field(t, jsonOf(t, body), "dependencyPrs", 0, "number") != float64(11) ||
		field(t, jsonOf(t, body), "dependencyPrs", 0, "depBumpKind") != "major" ||
		field(t, jsonOf(t, body), "dependencyPrs", 0, "isDependency") != true ||
		field(t, jsonOf(t, body), "dependencyPrs", 1, "number") != float64(12) ||
		field(t, jsonOf(t, body), "dependencyPrs", 1, "depBumpKind") != "patch" {
		t.Fatalf("dependencyPrs = %v, want #11 (major) and #12 (patch)", body["dependencyPrs"])
	}

	// In accepting-capabilities, #7 is no longer held, #9 (major Release Please) stays held,
	// and dependencyPrs are still hydrated.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	body = get()
	held, _ = body["heldPrs"].([]any)
	deps, _ = body["dependencyPrs"].([]any)
	if len(held) != 1 || field(t, jsonOf(t, body), "heldPrs", 0, "number") != float64(9) || len(deps) != 2 {
		t.Fatalf("accepting-capabilities heldPrs=%v dependencyPrs=%v, want only #9 held and 2 deps", held, deps)
	}

	// GET /prs?kind=held|dependencies and invalid kind -> 400.
	if code, b := apiJSON(t, http.MethodGet, base+actionRepoURL+"/prs?kind=held", testToken, ""); code != http.StatusOK ||
		len(b["prs"].([]any)) != 1 || field(t, jsonOf(t, b), "prs", 0, "number") != float64(9) {
		t.Fatalf("GET prs?kind=held = %d %v, want only #9", code, b)
	}
	if code, b := apiJSON(t, http.MethodGet, base+actionRepoURL+"/prs?kind=dependencies", testToken, ""); code != http.StatusOK ||
		len(b["prs"].([]any)) != 2 || field(t, jsonOf(t, b), "prs", 0, "depBumpKind") != "major" {
		t.Fatalf("GET prs?kind=dependencies = %d %v, want 2 dependency PRs", code, b)
	}
	if code, b := apiJSON(t, http.MethodGet, base+actionRepoURL+"/prs?kind=bogus", testToken, ""); code != http.StatusBadRequest || b["error"] != "bad-request" {
		t.Fatalf("GET prs?kind=bogus = %d %v, want 400 bad-request", code, b)
	}

	// An explicit empty DepMatcher disables default bot matching.
	emptyDeps := releasetrain.DepMatcher{}
	_, emptyDepBase := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs, Dependencies: &emptyDeps})
	if code, b := apiJSON(t, http.MethodGet, emptyDepBase+actionRepoURL+"/prs?kind=dependencies", testToken, ""); code != http.StatusOK || len(b["prs"].([]any)) != 0 {
		t.Fatalf("GET prs?kind=dependencies with empty matcher = %d %v, want 0 PRs", code, b)
	}

	// A slow forge answers 200 with prsError once the lookup bound expires.
	_, base = startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: &hangingPullRequests{}, ReleaseTrainPRTimeout: time.Millisecond})
	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-train", testToken, "")
	if code != http.StatusOK || body["prsError"] == nil || body["prsError"] == "" {
		t.Fatalf("GET release-train on a hung forge = %d %v, want 200 with prsError", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Server-side async PR closeout worker over detached mirror worktrees
func TestPRMergeOverrideAndCloseoutInPatchOnly(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 1, Title: "feat: held capability", HeadSHA: "aaa111", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 2, Title: "feat: draft pr", HeadSHA: "bbb222", Draft: true, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 3, Title: "feat: pending ci", HeadSHA: "ccc333", ChecksState: "PENDING", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 4, Title: "feat: behind base", HeadSHA: "ddd444", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND"},
		{Number: 5, Title: "chore(main): release 1.0.0", HeadRef: "release-please--branches--main", HeadSHA: "eee555", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 7, Title: "feat: dirty pr", HeadSHA: "ggg777", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "DIRTY"},
	}}
	closeout := &fakeCloseoutTrigger{}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs, Closeout: closeout})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	// Closeout prepares a held capability PR in patch-only without merging.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/1/closeout", sup, `{"headSha":"aaa111"}`); code != http.StatusAccepted || body["accepted"] != true {
		t.Fatalf("POST closeout on held PR in patch-only = %d %v, want 202", code, body)
	}
	if calls := closeout.calls(); len(calls) != 1 || calls[0].Number != 1 {
		t.Fatalf("closeout calls = %+v, want #1", calls)
	}

	// Supervisor cannot use override:true (403 + denied audit).
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/1/merge", sup, `{"headSha":"aaa111","override":true}`); code != http.StatusForbidden || body["error"] != "forbidden" {
		t.Fatalf("supervisor override merge = %d %v, want 403 forbidden", code, body)
	}
	if rows := auditRows(t, base, testToken, "action=pr.merge"); !hasAudit(rows, "pr.merge", "denied", RoleSupervisor, "#1") {
		t.Fatalf("pr.merge audit = %v, want supervisor override denial", rows)
	}

	// Admin override enforces readiness preconditions with exact codes.
	for _, tc := range []struct {
		num, sha, wantCode string
	}{
		{"2", "bbb222", "pr-draft"},
		{"3", "ccc333", "ci-pending"},
		{"7", "ggg777", "pr-conflicting"},
	} {
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/"+tc.num+"/merge", testToken, `{"headSha":"`+tc.sha+`","override":true}`); code != http.StatusConflict || body["error"] != tc.wantCode {
			t.Fatalf("override merge #%s = %d %v, want 409 %s", tc.num, code, body, tc.wantCode)
		}
	}

	// Admin override lands a green, MERGEABLE/BEHIND held PR while keeping
	// the repo in patch-only.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/4/merge", testToken, `{"headSha":"ddd444","override":true}`); code != http.StatusOK ||
		body["merged"] != true || body["classification"] != "capability" || body["override"] != true {
		t.Fatalf("admin override merge of behind held PR = %d %v, want 200", code, body)
	}
	if rt, err := releaseTrain(ctx, st, actionRepo); err != nil || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after behind override merge = %+v, %v; want patch-only unchanged", rt, err)
	}

	// Admin override lands a green, clean held PR while keeping repo in patch-only
	// and publishing ChangeReleaseTrain SSE.
	events, cancel := srv.Registry().Subscribe()
	defer cancel()
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/5/merge", testToken, `{"headSha":"eee555","override":true}`); code != http.StatusOK ||
		body["merged"] != true || body["classification"] != "release-major" || body["override"] != true {
		t.Fatalf("admin override merge of major release = %d %v, want 200", code, body)
	}
	select {
	case ev := <-events:
		if ev.Kind != ChangeReleaseTrain || ev.HubRepoID != actionRepo {
			t.Fatalf("SSE event = %+v, want ChangeReleaseTrain for %s", ev, actionRepo)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ChangeReleaseTrain SSE after merge")
	}
	if rt, err := releaseTrain(ctx, st, actionRepo); err != nil || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train after override merge = %+v, %v; want patch-only unchanged", rt, err)
	}

	// Under releaseHold, even admin override is refused 409 release-train-blocked.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"freeze"}`); code != http.StatusOK {
		t.Fatalf("set releaseHold = %d, want 200", code)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/1/merge", testToken, `{"headSha":"aaa111","override":true}`); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("admin override under releaseHold = %d %v, want 409 release-train-blocked", code, body)
	}
}

// An admin override of a pull request GitHub reports blocked is refused with
// GitHub's raw mergeable_state and what GitHub says is unmet for the hub's
// App, in the answer and in the audit row; without anything unmet the refusal
// says so and points at the way out.
func TestPRMergeOverrideBlockedNamesWhatGitHubReports(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 8, Title: "feat: epic", HeadSHA: "hhh888", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED"},
		},
		blockers: []string{`ruleset 1 (o/r): required check "ci" is in_progress on hhh888`},
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/8/merge", testToken, `{"headSha":"hhh888","override":true}`)
	msg, _ := body["message"].(string)
	if code != http.StatusConflict || body["error"] != "pr-blocked" ||
		!strings.Contains(msg, "mergeable_state=blocked") || !strings.Contains(msg, `required check "ci" is in_progress`) {
		t.Fatalf("override merge of a blocked PR = %d %v, want 409 pr-blocked naming the state and the unmet check", code, body)
	}
	if prs.mergeAttempts() != 0 {
		t.Fatalf("MergePR called %d times for a refused merge", prs.mergeAttempts())
	}
	rows := auditRows(t, base, testToken, "action=pr.merge")
	if len(rows) == 0 {
		t.Fatal("no pr.merge audit row")
	}
	detail, _ := rows[0]["detail"].(map[string]any)
	if blockers, _ := detail["blockers"].([]any); detail["mergeableState"] != "blocked" || len(blockers) != 1 {
		t.Fatalf("audit detail = %v, want mergeableState blocked and the blocker", detail)
	}

	prs.mu.Lock()
	prs.blockers = nil
	prs.mu.Unlock()
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/8/merge", testToken, `{"headSha":"hhh888","override":true}`)
	if msg, _ := body["message"].(string); code != http.StatusConflict || !strings.Contains(msg, "blocks this merge for the hub alone") || !strings.Contains(msg, "Merge refusals") {
		t.Fatalf("override merge with nothing unmet = %d %v, want 409 saying nothing readable is unmet and the way out", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side continuous branch sync for held pull requests
// @spec-drift-reviewed: lotan-x98c4
func TestPRUpdateBranchPersistsSyncStateAndMapsForgeErrors(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 14, Title: "feat: behind", HeadSHA: "head111", BaseRef: "main", BaseSHA: "base111"},
	}}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	updateURL := base + actionRepoURL + "/prs/14/update-branch"

	// Head mismatch check before calling forge.
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, `{"headSha":"stale"}`); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("stale headSha update-branch = %d %v, want 409 head-moved", code, body)
	}
	if len(prs.updates()) != 0 {
		t.Fatalf("forge UpdateBranch called on stale headSha: %+v", prs.updates())
	}

	// Conflict preserves ConflictNotified when (headSha, baseSha) is unchanged.
	if err := st.UpsertPRSyncState(ctx, hubstore.PRSyncState{
		HubRepoID: actionRepo, PRNumber: 14, HeadSHA: "head111", BaseSHA: "base111",
		Status: hubstore.PRSyncConflict, ConflictNotified: "head111:base111", LastAttemptAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	prs.updateErr = supervisorforge.ErrUpdateBranchConflict
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, `{"headSha":"head111"}`); code != http.StatusConflict || body["error"] != "merge-conflict" {
		t.Fatalf("conflict update-branch = %d %v, want 409 merge-conflict", code, body)
	}
	row, err := st.GetPRSyncState(ctx, actionRepo, 14)
	if err != nil || row.Status != hubstore.PRSyncConflict || row.ConflictNotified != "head111:base111" {
		t.Fatalf("sync state after conflict retry = %+v, %v; want conflict with ConflictNotified preserved", row, err)
	}

	// Forge head-mismatch -> 409 head-moved; rate limit -> 429 rate-limited; generic -> 502 forge-error.
	prs.updateErr = supervisorforge.ErrUpdateBranchHeadMismatch
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, ``); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("head-mismatch update-branch = %d %v, want 409 head-moved", code, body)
	}
	prs.updateErr = &supervisorforge.RateLimitError{RetryAfter: 30 * time.Second, Err: errors.New("quota")}
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, ``); code != http.StatusTooManyRequests || body["error"] != "rate-limited" {
		t.Fatalf("rate-limited update-branch = %d %v, want 429 rate-limited", code, body)
	}
	prs.updateErr = errors.New("upstream 500")
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, ``); code != http.StatusBadGateway || body["error"] != "forge-error" {
		t.Fatalf("forge error update-branch = %d %v, want 502 forge-error", code, body)
	}

	// Success with empty body pins the PR's current head -> 202 Accepted, synced state persisted, audit ok, SSE ChangeReleaseTrain.
	prs.updateErr = nil
	events, cancel := srv.Registry().Subscribe()
	defer cancel()
	if code, body := apiJSON(t, http.MethodPost, updateURL, sup, ``); code != http.StatusAccepted ||
		body["updated"] != true || body["number"] != float64(14) || body["headSha"] != "head111" {
		t.Fatalf("ok update-branch = %d %v, want 202 accepted", code, body)
	}
	if updates := prs.updates(); len(updates) == 0 || updates[len(updates)-1] != (fakeUpdateBranchCall{Number: 14, ExpectedHeadSHA: "head111"}) {
		t.Fatalf("forge UpdateBranch calls = %+v, want last call {Number: 14, ExpectedHeadSHA: head111}", updates)
	}
	select {
	case ev := <-events:
		if ev.Kind != ChangeReleaseTrain || ev.HubRepoID != actionRepo {
			t.Fatalf("SSE event = %+v, want ChangeReleaseTrain for %s", ev, actionRepo)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ChangeReleaseTrain SSE after update-branch")
	}
	row, err = st.GetPRSyncState(ctx, actionRepo, 14)
	if err != nil || row.Status != hubstore.PRSyncSynced || row.LastSyncedAt == nil || row.ConflictNotified != "" {
		t.Fatalf("sync state after success = %+v, %v; want synced with LastSyncedAt", row, err)
	}
	rows := auditRows(t, base, testToken, "action=pr.update_branch")
	if !hasAudit(rows, "pr.update_branch", "ok", RoleSupervisor, "#14") || !hasAudit(rows, "pr.update_branch", "failed", RoleSupervisor, "#14") {
		t.Fatalf("pr.update_branch audit = %v, want ok and failed rows", rows)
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
	srv, base := startServer(t, Options{
		AuthToken:         testToken,
		Store:             st,
		Deployer:          executor,
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
	})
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

	const deployCommit = "1111111111111111111111111111111111111111"
	deploy := func() (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"rp-9","deploySha":"`+deployCommit+`"}`)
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
	var decided struct{ Severity, Status string }
	if err := json.Unmarshal([]byte(wake.GetDetailsJson()), &decided); err != nil || decided.Severity != "actionable" || decided.Status != "approved" {
		t.Fatalf("decision wake details = %s, want an actionable approved decision (the operator already acted)", wake.GetDetailsJson())
	}
	select {
	case cmd := <-outsider.commands:
		t.Fatalf("a supervisor scoped to another repo was woken with %v", cmd)
	case <-time.After(100 * time.Millisecond):
	}

	// The approved card authorizes only its own target and adapter.
	for _, req := range []string{
		`{"adapter":"prod","beadId":"rp-10","approvalId":"` + approvalID + `","deploySha":"` + deployCommit + `"}`,
		`{"adapter":"staging","beadId":"rp-9","approvalId":"` + approvalID + `","deploySha":"` + deployCommit + `"}`,
		`{"adapter":"prod","beadId":"rp-9","approvalId":"` + approvalID + `","deploySha":"2222222222222222222222222222222222222222"}`,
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
	if denied != 6 || !hasAudit(rows, "deploy.exec", "ok", RoleSupervisor, "rp-9") {
		t.Fatalf("deploy audit = %v, want 6 denials and the run", rows)
	}
	if rows := auditRows(t, base, testToken, "action=approval.decide"); !hasAudit(rows, "approval.decide", "ok", RoleAdmin, approvalID) {
		t.Fatalf("decide audit = %v, want the admin approval", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// (scenario "A blanket deploy grant does not deploy around the freeze": the
// release_hold block below.)
func TestDeployRunsUnderALiveBlanketGrantButNeverUnderHoldOrOverARejection(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	marker := filepath.Join(t.TempDir(), "deploys")
	prog := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped >> "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	runs := func() int {
		b, _ := os.ReadFile(marker)
		return strings.Count(string(b), "shipped")
	}
	deployLabel := beads.WithLabels([]string{"deploy"})
	writer := newFakeBeadWriter(beads.Bead("rp-1", "deploy", deployLabel), beads.Bead("rp-2", "deploy", deployLabel),
		beads.Bead("rp-3", "deploy", deployLabel), beads.Bead("rp-4", "deploy", deployLabel),
		beads.Bead("rp-5", "deploy", beads.WithLabels([]string{"deploy", "destructive"})),
		beads.Bead("rp-6", "deploy", beads.WithLabels([]string{"deploy", "needs-human"})))
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"prod": {Command: []string{prog}, RequireApproval: true},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Deployer: executor,
		Guardrails:        config.Guardrails{NeverUnattended: []string{"destructive"}},
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
		BeadWriters:       func(hubstore.Repo) (BeadWriter, error) { return writer, nil }})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	// Each bead ships its own commit, so no other bead's card shares it.
	commits := map[string]string{"rp-1": "abc1234", "rp-2": "bbb2222", "rp-3": "ccc3333", "rp-4": "ddd4444", "rp-5": "eee5555", "rp-6": "fff6666"}
	deploy := func(bead string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"`+bead+`","deploySha":"`+commits[bead]+`","changedFiles":["svc/main.go"]}`)
	}
	da := base + actionRepoURL + "/deploy-auth"

	// A card an operator rejected stays rejected under a later grant.
	code, body := deploy("rp-2")
	rejectedID, _ := body["approvalId"].(string)
	if code != http.StatusConflict || rejectedID == "" {
		t.Fatalf("ungranted deploy = %d %v, want 409 approval-required", code, body)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+rejectedID+"/decide", testToken, `{"decision":"reject"}`); code != http.StatusOK {
		t.Fatalf("reject = %d", code)
	}
	// So does one whose bead an earlier, since-withdrawn card still names.
	_, body = deploy("rp-4")
	withdrawnID, _ := body["approvalId"].(string)
	if err := st.WithdrawApproval(t.Context(), withdrawnID, "sup", "superseded", time.Now()); err != nil {
		t.Fatalf("withdraw %s: %v", withdrawnID, err)
	}
	code, body = deploy("rp-4")
	if newer, _ := body["approvalId"].(string); code != http.StatusConflict || newer == "" || newer == withdrawnID {
		t.Fatalf("deploy after withdrawal = %d %v, want 409 opening a fresh card", code, body)
	} else if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+newer+"/decide", testToken, `{"decision":"reject"}`); code != http.StatusOK {
		t.Fatalf("reject = %d", code)
	}
	code, body = apiJSON(t, http.MethodPut, da, testToken, `{"duration":"1h","note":"release week"}`)
	grantID, _ := field(t, jsonOf(t, body), "grant", "grantId").(string)
	if code != http.StatusOK || grantID == "" {
		t.Fatalf("grant = %d %v", code, body)
	}
	if code, body := deploy("rp-2"); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 0 {
		t.Fatalf("deploy of a rejected card under a grant = %d %v (runs=%d), want 409", code, body, runs())
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
		`{"adapter":"prod","beadId":"rp-4","approvalId":"`+withdrawnID+`"}`); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 0 {
		t.Fatalf("deploy citing a withdrawn card over a newer rejection under a grant = %d %v (runs=%d), want 409", code, body, runs())
	}

	// The grant authorizes a deploy with no approved card, attested as blanket.
	if code, body := deploy("rp-1"); code != http.StatusOK || runs() != 1 {
		t.Fatalf("deploy under the grant = %d %v (runs=%d), want it run", code, body, runs())
	}
	rec, _ := writer.Show("rp-1")
	var meta map[string]supervisorflows.DeployAttestation
	if err := json.Unmarshal(rec.Metadata, &meta); err != nil {
		t.Fatalf("rp-1 metadata %s: %v", rec.Metadata, err)
	}
	if att := meta[supervisorflows.DeployAttestationMetadataKey]; att.DecidedBy != supervisorflows.DeployDecidedByBlanket || att.GrantID != grantID ||
		att.GrantedBy != ActorAdminTokenFile || att.Note != "release week" || att.Scope.Commit != "abc1234" || att.Verdict != "approved" {
		t.Fatalf("rp-1 attestation = %+v, want a blanket approval naming grant %s", att, grantID)
	}
	writer.mu.Lock()
	notes := slices.Clone(writer.notes["rp-1"])
	writer.mu.Unlock()
	if len(notes) != 1 || !strings.Contains(notes[0], "blanket deploy authorization (grant "+grantID+")") {
		t.Fatalf("rp-1 notes = %v, want the blanket deploy note", notes)
	}

	// Nor does it stand in for a person on a never_unattended or needs-human bead.
	for _, bead := range []string{"rp-5", "rp-6"} {
		if code, body := deploy(bead); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 1 {
			t.Fatalf("deploy of guarded %s under the grant = %d %v (runs=%d), want 409 approval-required", bead, code, body, runs())
		}
	}

	// Nor on a deploy naming no bead: there are no labels to check (fail closed).
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
		`{"adapter":"prod","deploySha":"abc1234","changedFiles":["svc/main.go"]}`); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 1 {
		t.Fatalf("deploy naming no bead under the grant = %d %v (runs=%d), want 409 approval-required", code, body, runs())
	}
	beadless := 0
	for _, r := range auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=deploy.exec") {
		if r["target"] != "prod" {
			continue
		}
		beadless++
		if refused, _ := field(t, jsonOf(t, r), "detail", "blanketRefused").(string); refused == "" ||
			field(t, jsonOf(t, r), "detail", "decidedBy") == supervisorflows.DeployDecidedByBlanket {
			t.Fatalf("beadless deploy audit = %v, want blanketRefused and no blanket decidedBy", r)
		}
	}
	if beadless != 1 {
		t.Fatalf("beadless deploy audit rows = %d, want 1", beadless)
	}

	// deploy_hold wins over the grant.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true,"reason":"incident"}`); code != http.StatusOK {
		t.Fatalf("hold = %d", code)
	}
	if code, body := deploy("rp-3"); code != http.StatusConflict || body["error"] != "deploy-hold" || runs() != 1 {
		t.Fatalf("deploy under deploy_hold with a grant = %d %v (runs=%d), want 409 deploy-hold", code, body, runs())
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("clear hold = %d", code)
	}

	// So does a frozen release train: under release_hold (a person's, or a
	// release run's freeze) the grant is not in effect and deploys nothing.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"soak failed"}`); code != http.StatusOK {
		t.Fatalf("release hold = %d", code)
	}
	if code, body := apiJSON(t, http.MethodGet, da, testToken, ""); code != http.StatusOK || body["active"] != true || body["effective"] == true {
		t.Fatalf("GET deploy-auth under release_hold = %d %v, want active and not effective", code, body)
	}
	if code, body := deploy("rp-3"); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 1 {
		t.Fatalf("deploy under release_hold with a grant = %d %v (runs=%d), want 409 approval-required", code, body, runs())
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":false}`); code != http.StatusOK {
		t.Fatalf("clear release hold = %d", code)
	}

	// Revoked, the grant authorizes nothing.
	if code, _ := apiJSON(t, http.MethodDelete, da, testToken, ""); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	if code, body := deploy("rp-3"); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 1 {
		t.Fatalf("deploy after revocation = %d %v (runs=%d), want 409 approval-required", code, body, runs())
	}

	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=deploy.exec")
	blanket := 0
	for _, r := range rows {
		if r["outcome"] == AuditOK && field(t, jsonOf(t, r), "detail", "decidedBy") == supervisorflows.DeployDecidedByBlanket &&
			field(t, jsonOf(t, r), "detail", "grantId") == grantID {
			blanket++
		}
	}
	if blanket != 1 {
		t.Fatalf("deploy audit = %v, want one ok row decided by the blanket grant", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A card the deploy flow settled under a blanket grant is no person's
// approval: the deploy route re-checks the live grant and the bead's label
// guardrail before running it.
func TestDeployOfABlanketSettledCardRechecksTheGrantAndLabelGuardrail(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	marker := filepath.Join(t.TempDir(), "deploys")
	prog := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped >> "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	runs := func() int {
		b, _ := os.ReadFile(marker)
		return strings.Count(string(b), "shipped")
	}
	writer := newFakeBeadWriter(beads.Bead("rp-1", "deploy", beads.WithLabels([]string{"deploy"})),
		beads.Bead("rp-2", "deploy", beads.WithLabels([]string{"deploy", "needs-human"})))
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"prod": {Command: []string{prog}, RequireApproval: true},
	}}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Deployer: executor,
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
		BeadWriters:       func(hubstore.Repo) (BeadWriter, error) { return writer, nil }})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	da := base + actionRepoURL + "/deploy-auth"
	if code, body := apiJSON(t, http.MethodPut, da, testToken, `{"duration":"1h"}`); code != http.StatusOK {
		t.Fatalf("grant = %d %v", code, body)
	}
	// Settle a card per bead the way the deploy flow does under the grant,
	// each at its own commit so neither bead's card holds back the other.
	commits := map[string]string{"rp-1": "abc1234", "rp-2": "bbb2222"}
	for _, bead := range []string{"rp-1", "rp-2"} {
		card, err := st.PutApproval(t.Context(), hubstore.Approval{
			HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: bead, Summary: "Deploy " + bead,
			DetailsJSON: `{"adapter":"prod","commit":"` + commits[bead] + `"}`, CreatedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.ResolveApproval(t.Context(), hubstore.ApprovalDecision{
			ApprovalID: card.ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: ActorHubSupervisor,
			Note: "approved under blanket deploy authorization (grant g)", Now: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	deploy := func(bead string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"`+bead+`","deploySha":"`+commits[bead]+`"}`)
	}

	if code, body := deploy("rp-2"); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 0 {
		t.Fatalf("deploy of a blanket-settled needs-human card = %d %v (runs=%d), want 409 approval-required", code, body, runs())
	}
	if code, body := deploy("rp-1"); code != http.StatusOK || runs() != 1 {
		t.Fatalf("deploy of a blanket-settled card under the live grant = %d %v (runs=%d), want it run", code, body, runs())
	}
	if code, _ := apiJSON(t, http.MethodDelete, da, testToken, ""); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	if code, body := deploy("rp-1"); code != http.StatusConflict || body["error"] != "approval-required" || runs() != 1 {
		t.Fatalf("deploy of a blanket-settled card after revocation = %d %v (runs=%d), want 409 approval-required", code, body, runs())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A blanket deploy grant authorizes deploys only: citing a release pipeline,
// release-pr-merge, CVE fast-track or credential rotation card on the deploy
// route is refused, runs nothing, and leaves those cards pending for the
// person who must decide them.
func TestBlanketGrantNeverStandsInForReleaseApprovalCards(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	marker := filepath.Join(t.TempDir(), "deploys")
	prog := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped >> "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st,
		Deployer:          &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{"prod": {Command: []string{prog}, RequireApproval: true}}},
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil }})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/deploy-auth", testToken, `{"noExpiry":true}`); code != http.StatusOK {
		t.Fatalf("grant = %d %v", code, body)
	}
	for _, kind := range []string{supervisorflows.ReleasePRMergeApprovalKind, releaseplan.PlanApproveKind, releaseplan.PromoteKind,
		security.SecurityCVEMergeApprovalKind, supervisorflows.SecurityRotateApprovalKind} {
		card, err := st.PutApproval(t.Context(), hubstore.Approval{
			HubRepoID: actionRepo, Kind: kind, TargetRef: "rel-1", Summary: kind, DetailsJSON: `{}`, CreatedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rel-1","deploySha":"abc1234","approvalId":"`+card.ApprovalID+`"}`)
		if _, err := os.Stat(marker); code != http.StatusConflict || body["error"] != "approval-mismatch" || err == nil {
			t.Fatalf("deploy citing a %s card under a grant = %d %v (ran=%v), want 409 approval-mismatch and no run", kind, code, body, err == nil)
		}
		if got, err := st.GetApproval(t.Context(), card.ApprovalID); err != nil || got.Status != hubstore.ApprovalPending {
			t.Fatalf("%s card after a blanket deploy attempt = %q, %v; want pending", kind, got.Status, err)
		}
	}
}

// blanketRoute is a deploy route under a live, no-expiry blanket grant with
// deploy_hold false: one "prod" adapter that requires approval and counts its
// runs, over a fake tracker holding beads.
type blanketRoute struct {
	t      *testing.T
	st     hubstore.Store
	base   string
	sup    string
	marker string
	writer *fakeBeadWriter
}

func newBlanketRoute(t *testing.T, st hubstore.Store, records ...beads.Record) *blanketRoute {
	t.Helper()
	return newBlanketRouteChecking(t, st, func(context.Context, hubstore.Repo, string) error { return nil }, records...)
}

// newBlanketRouteChecking is newBlanketRoute with commitCheck as the route's
// DeployCommitCheck.
func newBlanketRouteChecking(t *testing.T, st hubstore.Store, commitCheck func(context.Context, hubstore.Repo, string) error, records ...beads.Record) *blanketRoute {
	t.Helper()
	seedRepo(t, st)
	marker := filepath.Join(t.TempDir(), "deploys")
	prog := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped >> "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	writer := newFakeBeadWriter(records...)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st,
		Deployer:          &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{"prod": {Command: []string{prog}, RequireApproval: true}}},
		DeployCommitCheck: commitCheck,
		BeadWriters:       func(hubstore.Repo) (BeadWriter, error) { return writer, nil }})
	b := &blanketRoute{t: t, st: st, base: base, sup: mint(t, st, "sup", RoleSupervisor, actionRepo), marker: marker, writer: writer}
	b.grant(true)
	return b
}

// grant grants (on) or revokes the repository's blanket deploy authorization.
func (b *blanketRoute) grant(on bool) {
	b.t.Helper()
	method, body := http.MethodPut, `{"noExpiry":true}`
	if !on {
		method, body = http.MethodDelete, ""
	}
	if code, out := apiJSON(b.t, method, b.base+actionRepoURL+"/deploy-auth", testToken, body); code != http.StatusOK {
		b.t.Fatalf("%s deploy-auth = %d %v", method, code, out)
	}
}

// deploy POSTs a supervisor deploy of bead at commit, citing approvalID when set.
func (b *blanketRoute) deploy(bead, commit, approvalID string) (int, map[string]any) {
	b.t.Helper()
	req := `{"adapter":"prod","beadId":"` + bead + `","deploySha":"` + commit + `"`
	if approvalID != "" {
		req += `,"approvalId":"` + approvalID + `"`
	}
	return apiJSON(b.t, http.MethodPost, b.base+actionRepoURL+"/deploy", b.sup, req+"}")
}

func (b *blanketRoute) runs() int {
	out, _ := os.ReadFile(b.marker)
	return strings.Count(string(out), "shipped")
}

// card files a deploy card for bead at commit and, unless status is pending,
// decides it as decidedBy with note.
func (b *blanketRoute) card(bead, commit, status, decidedBy, note string) hubstore.Approval {
	b.t.Helper()
	card, err := b.st.PutApproval(b.t.Context(), hubstore.Approval{
		HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: bead, Summary: "Deploy " + bead,
		DetailsJSON: `{"adapter":"prod","commit":"` + commit + `"}`, CreatedAt: time.Now(),
	})
	if err != nil {
		b.t.Fatal(err)
	}
	if status != hubstore.ApprovalPending {
		if err := b.st.ResolveApproval(b.t.Context(), hubstore.ApprovalDecision{
			ApprovalID: card.ApprovalID, Status: status, DecidedBy: decidedBy, Note: note, Now: time.Now(),
		}); err != nil {
			b.t.Fatal(err)
		}
	}
	return card
}

// refusedFor returns the blanketRefused reason of the newest deploy.exec
// audit row of bead.
func (b *blanketRoute) refusedFor(bead string) string {
	b.t.Helper()
	why := ""
	for _, r := range auditRows(b.t, b.base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=deploy.exec") {
		if r["target"] == bead {
			if s, ok := field(b.t, jsonOf(b.t, r), "detail", "blanketRefused").(string); ok && why == "" {
				why = s
			}
		}
	}
	return why
}

// deployBead is an open, unblocked, deploy-labelled bead with no guardrail
// label, plus opts.
func deployBead(id string, opts ...beads.BeadOption) beads.Record {
	return beads.Bead(id, "Deploy "+id, append([]beads.BeadOption{beads.WithLabels([]string{"deploy"})}, opts...)...)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// An admin taking release ownership while the route waits on git stops the
// supervisor's deploy: the grant never runs a deploy the release owner holds.
func TestBlanketDeployRouteRefusesReleaseOwnershipTakenDuringCommitCheck(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	b := newBlanketRouteChecking(t, openTestStore(t), func(context.Context, hubstore.Repo, string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return nil
	}, deployBead("x-1"))
	type reply struct {
		code int
		body map[string]any
		err  error
	}
	done := make(chan reply, 1)
	go func() {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, b.base+actionRepoURL+"/deploy",
			strings.NewReader(`{"adapter":"prod","beadId":"x-1","deploySha":"1234567"}`))
		if err != nil {
			done <- reply{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+b.sup)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- reply{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		err = json.NewDecoder(resp.Body).Decode(&out)
		done <- reply{resp.StatusCode, out, err}
	}()
	select {
	case <-entered:
	case got := <-done:
		t.Fatalf("deploy answered before its commit check: %d %v %v", got.code, got.body, got.err)
	}
	code, body := apiJSON(t, http.MethodPut, b.base+actionRepoURL+"/release-owner", testToken, `{"note":"manual release"}`)
	close(release)
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if code != http.StatusOK {
		t.Fatalf("PUT release-owner = %d %v", code, body)
	}
	if got.code != http.StatusConflict || got.body["error"] != codeReleaseOwnedByOther || b.runs() != 0 {
		t.Fatalf("deploy after release ownership was taken mid-check = %d %v (runs=%d), want 409 %s and no run", got.code, got.body, b.runs(), codeReleaseOwnedByOther)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The route's blanket grant binds to the bead the request names: it must be
// an open, deploy-labelled bead with no open blocker, or the deploy is
// decided as with no grant.
func TestBlanketDeployRouteRequiresAnOpenUnblockedDeployBead(t *testing.T) {
	b := newBlanketRoute(t, openTestStore(t),
		deployBead("x-closed", beads.WithStatus(beads.StatusClosed)),
		beads.Bead("x-plain", "Fix a bug", beads.WithLabels([]string{"bug"})),
		deployBead("x-blocked", beads.WithField("dependencies", []beads.Dependency{{ID: "b-1", DependencyType: beads.BlockingDependency, Status: beads.StatusOpen}})),
		deployBead("x-clean"))
	for _, tc := range []struct{ bead, commit, why string }{
		{"x-closed", "1111111", "is closed"},
		{"x-plain", "2222222", "is not a deploy bead"},
		{"x-blocked", "3333333", "has open blockers b-1"},
	} {
		if code, body := b.deploy(tc.bead, tc.commit, ""); code != http.StatusConflict || body["error"] != "approval-required" || b.runs() != 0 {
			t.Fatalf("deploy of %s under the grant = %d %v (runs=%d), want 409 approval-required and no run", tc.bead, code, body, b.runs())
		}
		if got := b.refusedFor(tc.bead); got != tc.why {
			t.Fatalf("blanketRefused for %s = %q, want %q", tc.bead, got, tc.why)
		}
	}
	if code, body := b.deploy("x-clean", "4444444", ""); code != http.StatusOK || b.runs() != 1 {
		t.Fatalf("deploy of a clean deploy bead under the grant = %d %v (runs=%d), want it run once", code, body, b.runs())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A supervisor refused for one bead cannot ship the same adapter and commit
// under the grant by naming another clean bead: a guarded bead's card or a
// person's rejection at that commit refuses the grant, while a person's
// approval does not.
func TestBlanketDeployRouteRefusesTheGrantWhileAnotherBeadsCardHoldsTheCommit(t *testing.T) {
	b := newBlanketRoute(t, openTestStore(t),
		deployBead("d-guarded", beads.WithLabels([]string{"deploy", "needs-human"})),
		deployBead("d-rejected"), deployBead("d-approved", beads.WithLabels([]string{"deploy", "needs-human"})),
		deployBead("x-1"), deployBead("x-2"), deployBead("x-3"), deployBead("x-4"), deployBead("x-5"), deployBead("x-6"))
	const guarded, rejected, approved = "aaaa111", "bbbb222", "cccc333"

	// A guarded bead's refused deploy opens its card; a clean bead at the
	// same adapter and commit is held back by it.
	code, body := b.deploy("d-guarded", guarded, "")
	guardedCard, _ := body["approvalId"].(string)
	if code != http.StatusConflict || guardedCard == "" || b.runs() != 0 {
		t.Fatalf("deploy of a needs-human bead under the grant = %d %v (runs=%d), want 409 opening its card", code, body, b.runs())
	}
	if code, body := b.deploy("x-1", guarded, ""); code != http.StatusConflict || body["error"] != "approval-required" || b.runs() != 0 {
		t.Fatalf("deploy of clean x-1 at the guarded bead's commit = %d %v (runs=%d), want 409 approval-required", code, body, b.runs())
	}
	if got := b.refusedFor("x-1"); !strings.Contains(got, guardedCard) || !strings.Contains(got, "guarded bead") {
		t.Fatalf("blanketRefused for x-1 = %q, want it to name the guarded card %s", got, guardedCard)
	}
	if code, body := b.deploy("x-2", "dddd444", ""); code != http.StatusOK || b.runs() != 1 {
		t.Fatalf("deploy of clean x-2 at a commit no other card names = %d %v (runs=%d), want it run", code, body, b.runs())
	}

	// A person's rejection holds the commit even though its bead is clean.
	b.card("d-rejected", rejected, hubstore.ApprovalRejected, ActorAdminTokenFile, "not this build")
	if code, body := b.deploy("x-3", rejected, ""); code != http.StatusConflict || body["error"] != "approval-required" || b.runs() != 1 {
		t.Fatalf("deploy of clean x-3 at a rejected commit = %d %v (runs=%d), want 409 approval-required", code, body, b.runs())
	}
	if got := b.refusedFor("x-3"); !strings.Contains(got, "rejected by a person") {
		t.Fatalf("blanketRefused for x-3 = %q, want the rejection named", got)
	}
	if code, body := b.deploy("x-4", "eeee555", ""); code != http.StatusOK || b.runs() != 2 {
		t.Fatalf("deploy of clean x-4 at another commit = %d %v (runs=%d), want it run", code, body, b.runs())
	}

	// A person who approved a guarded bead's deploy chose that commit.
	b.card("d-approved", approved, hubstore.ApprovalApproved, ActorAdminTokenFile, "ship it")
	if code, body := b.deploy("x-5", approved, ""); code != http.StatusOK || b.runs() != 3 {
		t.Fatalf("deploy of clean x-5 at a person-approved commit = %d %v (runs=%d), want it run", code, body, b.runs())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The route reads the hold and the grant last, after the blanket grant's
// tracker reads: a hold or a revocation set while the tracker is slow still
// stops the deploy.
func TestBlanketDeployRouteReadsHoldAndGrantAfterTheTrackerReads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(b *blanketRoute)
		want   string
	}{
		{name: "deploy_hold set", want: "deploy-hold", during: func(b *blanketRoute) {
			if err := b.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{
				HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "incident",
			}); err != nil {
				b.t.Error(err)
			}
		}},
		{name: "grant revoked", want: "approval-required", during: func(b *blanketRoute) {
			if _, _, err := b.st.RevokeDeployAuth(context.Background(), actionRepo, "alice", "stop", time.Now()); err != nil {
				b.t.Error(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBlanketRoute(t, openTestStore(t), deployBead("x-1"))
			var once atomic.Bool
			b.writer.setOnShow(func(string) {
				if once.CompareAndSwap(false, true) {
					tc.during(b)
				}
			})
			code, body := b.deploy("x-1", "1234567", "")
			if !once.Load() {
				t.Fatal("the route never read the bead from the tracker")
			}
			if code != http.StatusConflict || body["error"] != tc.want || b.runs() != 0 {
				t.Fatalf("deploy with %s during the tracker reads = %d %v (runs=%d), want 409 %s and no run", tc.name, code, body, b.runs(), tc.want)
			}
		})
	}
}

// holdLiftStore lifts the repository's deploy_hold right after the first
// release-train read once armed, as if an admin cleared it mid-request.
type holdLiftStore struct {
	hubstore.Store
	armed  atomic.Bool
	lifted atomic.Bool
	// rereads counts the release-train reads after the hold was lifted.
	rereads atomic.Int32
}

func (s *holdLiftStore) GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error) {
	rt, err := s.Store.GetReleaseTrain(ctx, hubRepoID)
	if s.lifted.Load() {
		s.rereads.Add(1)
	}
	if err == nil && s.armed.CompareAndSwap(true, false) {
		cleared := rt
		cleared.DeployHold, cleared.HoldReason = false, ""
		if err := s.UpsertReleaseTrain(ctx, cleared); err != nil {
			return rt, err
		}
		s.lifted.Store(true)
	}
	return rt, err
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A hold on the route's first release-train read skips the commit check, so
// the deploy stays refused with deploy-hold even when the hold is lifted
// before the last read: a commit nobody verified never runs.
func TestDeployRouteHoldLiftedAfterTheFirstReadStaysRefused(t *testing.T) {
	st := &holdLiftStore{Store: openTestStore(t)}
	var checks atomic.Int32
	b := newBlanketRouteChecking(t, st, func(context.Context, hubstore.Repo, string) error {
		checks.Add(1)
		return hubdeploy.ErrCommitNotOnDefaultBranch
	}, deployBead("x-1"))
	const commit = "abcdef1"
	card := b.card("x-1", commit, hubstore.ApprovalApproved, ActorAdminTokenFile, "ship it")
	if err := st.UpsertReleaseTrain(t.Context(), hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModePatchOnly, DeployHold: true, HoldReason: "incident",
	}); err != nil {
		t.Fatal(err)
	}
	st.armed.Store(true)
	code, body := b.deploy("x-1", commit, card.ApprovalID)
	if !st.lifted.Load() || st.rereads.Load() < 1 {
		t.Fatalf("release-train reads after the hold was lifted = %d, want the hold re-read before the command", st.rereads.Load())
	}
	if code != http.StatusConflict || body["error"] != "deploy-hold" || b.runs() != 0 || checks.Load() != 0 {
		t.Fatalf("deploy with the hold lifted after the first read = %d %v (runs=%d, commit checks=%d), want 409 deploy-hold, no run and no commit check",
			code, body, b.runs(), checks.Load())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A deploy a person approved needs no blanket grant, so the route does none
// of the grant's tracker reads before it runs.
func TestPersonApprovedDeploySkipsTheBlanketTrackerReads(t *testing.T) {
	b := newBlanketRoute(t, openTestStore(t), deployBead("x-1"), deployBead("x-2"))
	const commit = "abcdef1"
	b.card("x-2", commit, hubstore.ApprovalRejected, ActorAdminTokenFile, "not x-2")
	card := b.card("x-1", commit, hubstore.ApprovalApproved, ActorAdminTokenFile, "ship it")
	if code, body := b.deploy("x-1", commit, card.ApprovalID); code != http.StatusOK || b.runs() != 1 {
		t.Fatalf("person-approved deploy = %d %v (runs=%d), want it run", code, body, b.runs())
	}
	if n := b.writer.showCount(); n != 0 {
		t.Fatalf("tracker reads before a person-approved deploy = %d, want 0", n)
	}
}

// listFailStore fails ListApprovals once it is armed and the request has
// read the blanket grant.
type listFailStore struct {
	hubstore.Store
	armed, tripped atomic.Bool
}

func (s *listFailStore) GetDeployAuth(ctx context.Context, hubRepoID string) (hubstore.DeployAuth, error) {
	if s.armed.Load() {
		s.tripped.Store(true)
	}
	return s.Store.GetDeployAuth(ctx, hubRepoID)
}

func (s *listFailStore) ListApprovals(ctx context.Context, f hubstore.ApprovalFilter) ([]hubstore.Approval, error) {
	if s.tripped.Load() {
		return nil, errors.New("approvals table unreadable")
	}
	return s.Store.ListApprovals(ctx, f)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// The grant's card check fails closed: an approval store that cannot be
// listed answers 500 and runs nothing.
func TestBlanketDeployRouteFailsClosedWhenTheCardsCannotBeListed(t *testing.T) {
	st := &listFailStore{Store: openTestStore(t)}
	b := newBlanketRoute(t, st, deployBead("x-1"))
	st.armed.Store(true)
	if code, body := b.deploy("x-1", "1111111", ""); code != http.StatusInternalServerError || b.runs() != 0 {
		t.Fatalf("deploy while the approvals cannot be listed = %d %v (runs=%d), want 500 and no run", code, body, b.runs())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// A card settled under a grant that has since ended is no dead end: the
// refusal opens one fresh card for a person, retries citing the settled card
// reuse it, and its approval lets the deploy run.
func TestBlanketSettledCardWhoseGrantEndedOpensOneFreshCardForAPerson(t *testing.T) {
	b := newBlanketRoute(t, openTestStore(t), deployBead("x-1"))
	const commit = "abcdef1"
	settled := b.card("x-1", commit, hubstore.ApprovalApproved, ActorHubSupervisor, "approved under blanket deploy authorization (grant g)")
	b.grant(false)

	code, body := b.deploy("x-1", commit, "")
	fresh, _ := body["approvalId"].(string)
	if code != http.StatusConflict || body["error"] != "approval-required" || fresh == "" || fresh == settled.ApprovalID || body["approval"] != hubstore.ApprovalPending {
		t.Fatalf("deploy of a blanket-settled card after revocation = %d %v, want 409 naming a new pending card", code, body)
	}
	if code, body := b.deploy("x-1", commit, settled.ApprovalID); code != http.StatusConflict || body["approvalId"] != fresh {
		t.Fatalf("retry citing the settled card = %d %v, want 409 naming %s", code, body, fresh)
	}
	if cards, err := b.st.ListApprovals(t.Context(), hubstore.ApprovalFilter{HubRepoID: actionRepo, Kind: approvalKindDeploy}); err != nil || len(cards) != 2 {
		t.Fatalf("deploy cards = %d, %v; want the settled card and one fresh card", len(cards), err)
	}
	if code, body := apiJSON(t, http.MethodPost, b.base+"/api/v1/approvals/"+fresh+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK {
		t.Fatalf("approve %s = %d %v", fresh, code, body)
	}
	if code, body := b.deploy("x-1", commit, settled.ApprovalID); code != http.StatusOK || b.runs() != 1 {
		t.Fatalf("deploy citing the settled card once the fresh one is approved = %d %v (runs=%d), want it run", code, body, b.runs())
	}
	if code, body := b.deploy("x-1", commit, ""); code != http.StatusOK || b.runs() != 2 {
		t.Fatalf("deploy citing no card once the fresh one is approved = %d %v (runs=%d), want it run", code, body, b.runs())
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestDeployAndApprovalRefuseCommitNotOnDefaultBranch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bare := filepath.Join(root, "upstream.git")
	work := filepath.Join(root, "work")
	runGit(t, root, "init", "--bare", "--initial-branch=main", bare)
	runGit(t, root, "clone", bare, work)
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, work, "add", "a.txt")
	runGit(t, work, "commit", "-m", "initial")
	runGit(t, work, "push", "-u", "origin", "main")
	mainFirst := runGit(t, work, "rev-parse", "HEAD")

	runGit(t, work, "checkout", "-b", "epic/e1", "main")
	if err := os.WriteFile(filepath.Join(work, "epic.txt"), []byte("branch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, work, "add", "epic.txt")
	runGit(t, work, "commit", "-m", "epic commit")
	runGit(t, work, "push", "-u", "origin", "epic/e1")
	epicSHA := runGit(t, work, "rev-parse", "HEAD")

	st := openTestStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: actionRepo, RepoName: actionRepo, DefaultBranch: "main", GitRemoteURL: "file://" + bare,
	}); err != nil {
		t.Fatal(err)
	}
	mirrors := &hubcloseout.Mirrors{Dir: filepath.Join(root, "mirrors")}

	marker := filepath.Join(root, "deployed")
	prog := filepath.Join(root, "deploy.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	ran := func() bool { _, err := os.Stat(marker); return err == nil }

	var decidedWakes []string
	_, base := startServer(t, Options{
		AuthToken: testToken,
		Store:     st,
		Deployer: &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
			"prod": {Command: []string{prog}, RequireApproval: true},
		}},
		DeployCommitCheck: mirrors.VerifyCommitOnDefaultBranch,
		ApprovalDecided: func(_ context.Context, a hubstore.Approval) {
			decidedWakes = append(decidedWakes, a.ApprovalID)
		},
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	// (a) POST .../deploy with an epic/e1 commit or empty commit returns 409 commit-not-on-default-branch,
	// opens no approval card, runs no adapter, and audits denied. Invalid hex returns 400.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"b-bad","deploySha":"not-a-sha"}`); code != http.StatusBadRequest || body["error"] != "bad-request" {
		t.Fatalf("invalid deploySha = %d %v, want 400 bad-request", code, body)
	}
	for name, payload := range map[string]string{
		"epic commit":  `{"adapter":"prod","beadId":"b-epic","deploySha":"` + epicSHA + `"}`,
		"empty commit": `{"adapter":"prod","beadId":"b-empty"}`,
	} {
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, payload)
		if code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" || ran() {
			t.Fatalf("%s deploy = %d %v (ran=%v), want 409 commit-not-on-default-branch", name, code, body, ran())
		}
	}
	if cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: actionRepo, Kind: approvalKindDeploy}); err != nil || len(cards) != 0 {
		t.Fatalf("refused deploys opened cards = %v, %v; want none", cards, err)
	}
	if rows := auditRows(t, base, sup, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=deploy.exec"); !hasAudit(rows, "deploy.exec", "denied", RoleSupervisor, "b-epic") || !hasAudit(rows, "deploy.exec", "denied", RoleSupervisor, "b-empty") {
		t.Fatalf("deploy audit = %v, want denied rows for b-epic and b-empty", rows)
	}

	// (b) POST .../approvals/{id}/decide with approve on a deploy card carrying an epic/e1 commit or missing commit
	// returns 409 commit-not-on-default-branch, leaves card pending, does not wake ApprovalDecided, while reject returns 200.
	epicCard, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: "b-card-epic", Summary: "Deploy epic",
		DetailsJSON: `{"adapter":"prod","commit":"` + epicSHA + `"}`, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyCard, err := st.PutApproval(ctx, hubstore.Approval{
		HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: "b-card-legacy", Summary: "Legacy deploy",
		DetailsJSON: `{"adapter":"prod"}`, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, card := range map[string]hubstore.Approval{"epic": epicCard, "legacy missing commit": legacyCard} {
		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+card.ApprovalID+"/decide", testToken, `{"decision":"approve"}`)
		if code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" {
			t.Fatalf("approve %s card = %d %v, want 409 commit-not-on-default-branch", name, code, body)
		}
		got, err := st.GetApproval(ctx, card.ApprovalID)
		if err != nil || got.Status != hubstore.ApprovalPending {
			t.Fatalf("%s card status = %q, %v; want pending", name, got.Status, err)
		}
	}
	if len(decidedWakes) != 0 {
		t.Fatalf("ApprovalDecided fired on refused approvals: %v", decidedWakes)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+legacyCard.ApprovalID+"/decide", testToken, `{"decision":"reject"}`); code != http.StatusOK || body["status"] != hubstore.ApprovalRejected {
		t.Fatalf("reject legacy card = %d %v, want 200 rejected", code, body)
	}

	// (c) POST .../deploy referencing an already-approved card whose commit is not on origin/main still returns 409.
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: epicCard.ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "admin", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"b-card-epic","approvalId":"`+epicCard.ApprovalID+`"}`); code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" || ran() {
		t.Fatalf("deploy with approved epic card = %d %v (ran=%v), want 409 commit-not-on-default-branch", code, body, ran())
	}

	// (d) POST .../deploy and decide succeed for a commit that is an ancestor of origin/main
	// (with case-insensitive prefix matching).
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"b-main","deploySha":"`+mainFirst+`"}`)
	mainCardID, _ := body["approvalId"].(string)
	if code != http.StatusConflict || body["error"] != "approval-required" || mainCardID == "" {
		t.Fatalf("unapproved main deploy = %d %v, want 409 approval-required", code, body)
	}

	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+mainCardID+"/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve main card = %d %v, want 200 approved", code, body)
	}
	shortUpper := strings.ToUpper(mainFirst[:10])
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup, `{"adapter":"prod","beadId":"b-main","approvalId":"`+mainCardID+`","deploySha":"`+shortUpper+`"}`); code != http.StatusOK || !ran() {
		t.Fatalf("approved main deploy (short uppercase prefix) = %d %v (ran=%v), want 200", code, body, ran())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Remote `ResetBranch` relay with server-side reset counters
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
		{http.MethodPost, actionRepoURL + "/prs/1/update-branch", ``},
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

func TestRenovateMergeApprovalDecideExecutesPinnedMergeAndRetriesNotReady(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)

	putCard := func(id, repo, target string, details any) {
		t.Helper()
		raw, err := json.Marshal(details)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: id, HubRepoID: repo, Kind: supervisorflows.RenovateMergeApprovalKind,
			TargetRef: target, Summary: "Merge Renovate " + target, DetailsJSON: string(raw), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Without a forge, approving a renovate-merge card answers 503 and leaves
	// the card pending.
	putCard("ren-no-forge", actionRepo, "#42", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 42, HeadSHA: "sha42", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeGuardrail, Reason: "secrets path",
	})
	_, noForgeBase := startServer(t, Options{AuthToken: testToken, Store: st})
	if code, body := apiJSON(t, http.MethodPost, noForgeBase+"/api/v1/approvals/ren-no-forge/decide", testToken, `{"decision":"approve"}`); code != http.StatusServiceUnavailable || body["error"] != "unavailable" {
		t.Fatalf("approve without forge = %d %v, want 503 unavailable", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-no-forge"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after 503 = %+v, %v; want pending", a, err)
	}

	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{
			Number: 42, Title: "chore(deps): update foo to 2.0.0", HeadRef: "renovate/foo",
			HeadSHA: "sha42", Author: "renovate[bot]",
			ChecksState: "PENDING", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		},
		{
			Number: 43, Title: "chore(deps): update bar to 3.0.0", HeadRef: "renovate/bar",
			HeadSHA: "sha43", Author: "renovate[bot]",
			ChecksState: "PENDING", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		},
		{
			Number: 44, Title: "chore(deps): update baz to 4.0.0", HeadRef: "renovate/baz",
			HeadSHA: "sha44", Author: "renovate[bot]",
			ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		},
		{
			Number: 45, Title: "chore(deps): update qux to 5.0.0", HeadRef: "renovate/qux",
			HeadSHA: "sha45", Author: "renovate[bot]",
			ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		},
	}}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})

	// Mismatched details payload -> 409 approval-mismatch, card stays pending.
	putCard("ren-bad", actionRepo, "#42", supervisorflows.RenovateApprovalDetails{
		Repo: "org/other", PRNumber: 42, HeadSHA: "sha42", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeGuardrail, Reason: "secrets path",
	})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-bad/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "approval-mismatch" {
		t.Fatalf("approve mismatched card = %d %v, want 409 approval-mismatch", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-bad"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("mismatched card status = %+v, %v; want pending", a, err)
	}

	// Approve while PR #42 checks are still pending -> 409 ci-pending, card stays pending.
	putCard("ren-42", actionRepo, "#42", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 42, HeadSHA: "sha42", MergeMethod: "rebase",
		Gate: supervisorflows.RenovateWakeMajorApproval, Reason: "major",
	})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-42/decide", testToken, `{"decision":"approve","note":"try now"}`); code != http.StatusConflict || body["error"] != "ci-pending" {
		t.Fatalf("approve while ci-pending = %d %v, want 409 ci-pending", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-42"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after ci-pending = %+v, %v; want pending (retryable)", a, err)
	}
	if len(prs.merges()) != 0 {
		t.Fatalf("merges after ci-pending = %+v, want none", prs.merges())
	}

	// PR not open -> 404 pr-not-found, card stays pending.
	putCard("ren-missing", actionRepo, "#99", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 99, HeadSHA: "sha99", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeGuardrail, Reason: "secrets path",
	})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-missing/decide", testToken, `{"decision":"approve"}`); code != http.StatusNotFound || body["error"] != "pr-not-found" {
		t.Fatalf("approve missing PR = %d %v, want 404 pr-not-found", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-missing"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after pr-not-found = %+v, %v; want pending", a, err)
	}

	// Head moved -> 409 head-moved, card stays pending.
	prs.updatePR(42, func(pr *supervisorforge.PRSummary) {
		pr.ChecksState = "SUCCESS"
		pr.HeadSHA = "sha42-new"
	})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-42/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("approve after head moved = %d %v, want 409 head-moved", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-42"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after head-moved = %+v, %v; want pending", a, err)
	}

	// Release hold active -> 409 release-train-blocked, card stays pending.
	prs.updatePR(42, func(pr *supervisorforge.PRSummary) {
		pr.HeadSHA = "sha42"
	})
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"freeze"}`); code != http.StatusOK {
		t.Fatalf("set releaseHold = %d, want 200", code)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-42/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("approve under release_hold = %d %v, want 409 release-train-blocked", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-42"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after release_hold = %+v, %v; want pending", a, err)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":false}`); code != http.StatusOK {
		t.Fatalf("clear releaseHold = %d, want 200", code)
	}

	// Once green and unheld, approving the same card succeeds and merges PR #42
	// pinned to sha42 and rebase method.
	events, cancel := srv.Registry().Subscribe()
	defer cancel()
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-42/decide", testToken, `{"decision":"approve","note":"ship it"}`); code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve once green = %d %v, want 200 approved", code, body)
	}
	gotMerges := prs.merges()
	if len(gotMerges) != 1 || gotMerges[0].Number != 42 || gotMerges[0].HeadSHA != "sha42" || gotMerges[0].Method != supervisorforge.MergeRebase || !gotMerges[0].HumanOverride {
		t.Fatalf("merges = %+v, want #42 at sha42 rebase with HumanOverride", gotMerges)
	}
	// Expect both ChangeApprovals and ChangeReleaseTrain SSE events.
	seen := map[ChangeKind]bool{}
	for range 2 {
		select {
		case ev := <-events:
			seen[ev.Kind] = true
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE events; saw %v", seen)
		}
	}
	if !seen[ChangeApprovals] || !seen[ChangeReleaseTrain] {
		t.Fatalf("SSE events = %v, want ChangeApprovals and ChangeReleaseTrain", seen)
	}

	// Second approve on already-approved card -> 409 already-decided, no second merge.
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-42/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "already-decided" {
		t.Fatalf("second approve = %d %v, want 409 already-decided", code, body)
	}
	if len(prs.merges()) != 1 {
		t.Fatalf("merges after second approve = %+v, want still 1", prs.merges())
	}

	// Reject skips pre-checks (even while PR #43 is ci-pending) and never merges.
	putCard("ren-43", actionRepo, "#43", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 43, HeadSHA: "sha43", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeGuardrail, Reason: "secrets path",
	})
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-43/decide", testToken, `{"decision":"reject","note":"nope"}`); code != http.StatusOK || body["status"] != hubstore.ApprovalRejected {
		t.Fatalf("reject card = %d %v, want 200 rejected", code, body)
	}
	if len(prs.merges()) != 1 {
		t.Fatalf("merges after reject = %+v, want still 1", prs.merges())
	}

	// MergePR failure after ResolveApproval: generic forge error -> 502 forge-error,
	// ErrMergeBlocked -> 409 release-train-blocked; card stays approved in both cases.
	putCard("ren-44", actionRepo, "#44", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 44, HeadSHA: "sha44", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeMajorApproval, Reason: "major",
	})
	prs.setMergeErr(errors.New("github 500"))
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-44/decide", testToken, `{"decision":"approve"}`); code != http.StatusBadGateway || body["error"] != "forge-error" {
		t.Fatalf("approve with forge MergePR error = %d %v, want 502 forge-error", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-44"); err != nil || a.Status != hubstore.ApprovalApproved {
		t.Fatalf("card after forge MergePR error = %+v, %v; want approved", a, err)
	}

	putCard("ren-45", actionRepo, "#45", supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 45, HeadSHA: "sha45", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeMajorApproval, Reason: "major",
	})
	prs.setMergeErr(fmt.Errorf("%w: blocked by branch protection", hubcloseout.ErrMergeBlocked))
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-45/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("approve with ErrMergeBlocked = %d %v, want 409 release-train-blocked", code, body)
	}
	if a, err := st.GetApproval(ctx, "ren-45"); err != nil || a.Status != hubstore.ApprovalApproved {
		t.Fatalf("card after ErrMergeBlocked = %+v, %v; want approved", a, err)
	}
	prs.setMergeErr(nil)

	// Audit rows record both approval.decide and pr.merge (denied retries, ok merge, failed forge merge).
	decideRows := auditRows(t, base, testToken, "action=approval.decide")
	if !hasAudit(decideRows, "approval.decide", "ok", RoleAdmin, "ren-42") || !hasAudit(decideRows, "approval.decide", "ok", RoleAdmin, "ren-43") {
		t.Fatalf("approval.decide audit = %v, want ok rows for ren-42 and ren-43", decideRows)
	}
	mergeRows := auditRows(t, base, testToken, "action=pr.merge")
	if !hasAudit(mergeRows, "pr.merge", "denied", RoleAdmin, "#42") || !hasAudit(mergeRows, "pr.merge", "ok", RoleAdmin, "#42") ||
		!hasAudit(mergeRows, "pr.merge", "failed", RoleAdmin, "#44") || !hasAudit(mergeRows, "pr.merge", "denied", RoleAdmin, "#45") {
		t.Fatalf("pr.merge audit = %v, want denied+ok for #42, failed for #44, denied for #45", mergeRows)
	}
}

func TestApprovalDecideSecurityCVEMergeAndRotate(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	prs := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{
				Number: 77, Title: "fix(deps): update golang.org/x/net to v0.38.0", HeadRef: "renovate/x-net",
				HeadSHA: "sha77", ChecksState: "success", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
			},
		},
	}
	rot := &fakeSecurityRotator{}
	_, base := startServer(t, Options{
		AuthToken:       testToken,
		Store:           st,
		PullRequests:    prs,
		SecurityRotator: rot,
	})
	supTok := mint(t, st, "sup", RoleSupervisor, actionRepo)

	// 1. security-cve-merge: head moved -> 409 head-moved, card stays pending.
	staleDetails, err := security.SecurityCVEMergeApprovalDetails{
		Repo: actionRepo, PRNumber: 77, HeadSHA: "oldsha", MergeMethod: "squash",
		Gate: security.GateMajor, AdvisoryID: "CVE-2026-0001",
	}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "sec-cve-stale", HubRepoID: actionRepo, Kind: approvalKindSecurityCVEMerge,
		TargetRef: "#77", Summary: "Merge CVE fix #77", DetailsJSON: staleDetails, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-cve-stale/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("stale security-cve-merge = %d %v, want 409 head-moved", code, body)
	}
	if a, err := st.GetApproval(ctx, "sec-cve-stale"); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("stale card status = %v, %v; want pending", a.Status, err)
	}

	// 2. security-cve-merge: pinned head matches -> merges PR, audits approval.decide + pr.merge.
	okDetails, err := security.SecurityCVEMergeApprovalDetails{
		Repo: actionRepo, PRNumber: 77, HeadSHA: "sha77", MergeMethod: "squash",
		Gate: security.GateMajor, AdvisoryID: "CVE-2026-0001",
	}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "sec-cve-77", HubRepoID: actionRepo, Kind: approvalKindSecurityCVEMerge,
		TargetRef: "#77", Summary: "Merge CVE fix #77", DetailsJSON: okDetails, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-cve-77/decide", testToken, `{"decision":"approve","note":"ship CVE fix"}`); code != http.StatusOK {
		t.Fatalf("approve security-cve-merge = %d %v, want 200", code, body)
	}
	if merges := prs.merges(); len(merges) != 1 || merges[0].Number != 77 || merges[0].HeadSHA != "sha77" {
		t.Fatalf("merges = %+v, want #77 @ sha77", merges)
	}

	// 3. security-rotate: supervisor refused 403; admin approve executes rotation and audits both.
	if _, err := st.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
		RotationID: "rot-1", HubRepoID: actionRepo, RuleName: "api-key", TriggerKind: security.RotationTriggerSecretLeak,
		ApprovalID: "sec-rot-1", Backend: security.RotationBackendAdapter, Status: security.RotationPendingApproval,
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rotDetails, _ := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
		Repo: actionRepo, HubRepoID: actionRepo, Rule: "api-key", RotationID: "rot-1",
		Trigger: security.RotationTriggerSecretLeak, Backend: security.RotationBackendAdapter,
	})
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "sec-rot-1", HubRepoID: actionRepo, Kind: approvalKindSecurityRotate,
		TargetRef: "api-key", Summary: "Rotate api-key", DetailsJSON: string(rotDetails), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	if code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-rot-1/decide", supTok, `{"decision":"approve"}`); code != http.StatusForbidden {
		t.Fatalf("supervisor decide security-rotate = %d, want 403", code)
	}
	if len(rot.calls()) != 0 {
		t.Fatalf("rotator called on supervisor 403")
	}

	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-rot-1/decide", testToken, `{"decision":"approve","note":"rotate now"}`); code != http.StatusOK {
		t.Fatalf("admin approve security-rotate = %d %v, want 200", code, body)
	}
	if calls := rot.calls(); len(calls) != 1 || calls[0].Rule != "api-key" || calls[0].Approval != hubrotate.ApprovalApproved {
		t.Fatalf("rotator calls = %+v", calls)
	}
	storedRot, err := st.GetSecurityRotation(ctx, actionRepo, "rot-1")
	if err != nil || storedRot.Status != security.RotationSucceeded {
		t.Fatalf("stored rotation = %+v, %v; want succeeded", storedRot, err)
	}

	// 4. Rejecting a security-rotate card marks the rotation row rejected.
	if _, err := st.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
		RotationID: "rot-2", HubRepoID: actionRepo, RuleName: "api-key", TriggerKind: security.RotationTriggerScheduled,
		ApprovalID: "sec-rot-2", Backend: security.RotationBackendAdapter, Status: security.RotationPendingApproval,
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rotDetails2, _ := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
		Repo: actionRepo, HubRepoID: actionRepo, Rule: "api-key", RotationID: "rot-2",
		Trigger: security.RotationTriggerScheduled, Backend: security.RotationBackendAdapter,
	})
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "sec-rot-2", HubRepoID: actionRepo, Kind: approvalKindSecurityRotate,
		TargetRef: "api-key", Summary: "Rotate api-key", DetailsJSON: string(rotDetails2), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/sec-rot-2/decide", testToken, `{"decision":"reject","note":"defer"}`); code != http.StatusOK {
		t.Fatalf("reject security-rotate = %d %v, want 200", code, body)
	}
	storedRot2, err := st.GetSecurityRotation(ctx, actionRepo, "rot-2")
	if err != nil || storedRot2.Status != security.RotationRejected {
		t.Fatalf("rejected rotation = %+v, %v; want rejected", storedRot2, err)
	}

	decideRows := auditRows(t, base, testToken, "action=approval.decide")
	if !hasAudit(decideRows, "approval.decide", "ok", RoleAdmin, "sec-cve-77") ||
		!hasAudit(decideRows, "approval.decide", "ok", RoleAdmin, "sec-rot-1") {
		t.Fatalf("approval.decide audit missing security cards: %v", decideRows)
	}
	mergeRows := auditRows(t, base, testToken, "action=pr.merge")
	if !hasAudit(mergeRows, "pr.merge", AuditOK, RoleAdmin, "#77") {
		t.Fatalf("pr.merge audit missing security-cve-merge #77: %v", mergeRows)
	}
	rotRows := auditRows(t, base, testToken, "action=security.rotate")
	if !hasAudit(rotRows, actionSecurityRotate, AuditOK, RoleAdmin, "api-key") {
		t.Fatalf("security.rotate audit missing: %v", rotRows)
	}
}

// governedClient registers a standalone conductor of actionRepo that answers
// ClearExhausted and KillPane, and returns its id.
func governedClient(t *testing.T, srv *Server, base string) string {
	t.Helper()
	hub, closeHub, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, srv, hub, registerFor(actionRepo), func(req *hubpb.Request) *hubpb.Reply {
		switch {
		case req.GetClearExhausted() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_ClearExhausted{ClearExhausted: &hubpb.ClearExhaustedResult{Cleared: true}}}
		case req.GetKillPane() != nil:
			return &hubpb.Reply{Result: &hubpb.Reply_KillPane{KillPane: &hubpb.KillPaneResult{Killed: true}}}
		}
		return nil
	})
	return fc.id()
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Rolling 24h supervisor budgets and audited remediation verbs
func TestClearExhaustedAndKillPaneSpendRollingBudgets(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, RelayTimeout: 2 * time.Second})
	client := base + "/api/v1/clients/" + governedClient(t, srv, base)
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	for _, route := range []string{"/clear-exhausted", "/kill-pane"} {
		if code, body := apiJSON(t, http.MethodPost, client+route, sup, `{"runId":"r1","reason":"stuck"}`); code != http.StatusOK {
			t.Fatalf("first %s = %d %v, want 200", route, code, body)
		}
		code, body := apiJSON(t, http.MethodPost, client+route, sup, `{"runId":"r1","reason":"again"}`)
		if code != http.StatusConflict || body["error"] != "budget-exceeded" || body["used"] != float64(1) ||
			body["limit"] != float64(1) || body["windowHours"] != float64(24) || body["target"] != "r1" {
			t.Fatalf("second %s = %d %v, want 409 budget-exceeded 1 of 1 in 24h", route, code, body)
		}
		if code, _ := apiJSON(t, http.MethodPost, client+route, sup, `{"runId":"r2"}`); code != http.StatusOK {
			t.Fatalf("%s for another run = %d, want 200 (budgets count per run)", route, code)
		}
		if code, body := apiJSON(t, http.MethodPost, client+route, sup, `{"runId":"r1","override":true}`); code != http.StatusForbidden {
			t.Fatalf("supervisor override of %s = %d %v, want 403", route, code, body)
		}
		if code, body := apiJSON(t, http.MethodPost, client+route, testToken, `{"runId":"r1","override":true}`); code != http.StatusOK {
			t.Fatalf("admin override of %s = %d %v, want 200", route, code, body)
		}
	}
	rows, err := st.ListAudit(ctx, hubstore.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var denied, ok int
	for _, e := range rows {
		if e.Action == "run.clear_exhausted" || e.Action == "pane.kill" {
			switch e.Outcome {
			case hubstore.AuditDenied:
				denied++
			case hubstore.AuditOK:
				ok++
			}
		}
	}
	if denied != 4 || ok != 6 {
		t.Fatalf("clear-exhausted/kill-pane audit = %d denied, %d ok; want 4 and 6", denied, ok)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Open fix-bead deduplication and server-side drain guardrails
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Rolling 24h supervisor budgets and audited remediation verbs
func TestBeadCreateDedupFixBudgetAndAutoDrainGuardrails(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	writer := readingBeadWriter{fakeBeadWriter: newFakeBeadWriter()}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		Budgets:     &Budgets{MaxFixBeadsPer24h: 2},
		Guardrails:  config.Guardrails{NeverUnattended: []string{"secrets"}},
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	beadsURL := base + actionRepoURL + "/beads"
	create := func(tok, body string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, beadsURL, tok, body)
	}

	code, body := create(sup, `{"title":"Fix rffmpeg argv (Bearer abc123def)","issueType":"bug","labels":["bug"],"dedupKey":"fix-for:tevel-1:rffmpeg-argv","fixesBead":"tevel-1","drain":true}`)
	if code != http.StatusCreated {
		t.Fatalf("fix bead = %d %v, want 201", code, body)
	}
	first, _ := body["bead"].(map[string]any)["id"].(string)
	rec, _ := writer.Show(first)
	if !slices.Contains(rec.Labels, "dedup:fix-for:tevel-1:rffmpeg-argv") || strings.Contains(rec.Title, "abc123def") {
		t.Fatalf("fix bead = %+v, want the dedup label and a scrubbed title", rec)
	}

	// The same dedup key while the first is open: 409 with its id, nothing filed.
	code, body = create(sup, `{"title":"Fix it again","dedupKey":"fix-for:tevel-1:rffmpeg-argv","fixesBead":"tevel-1"}`)
	if code != http.StatusConflict || body["error"] != "duplicate-fix-bead" || body["existingBeadId"] != first {
		t.Fatalf("duplicate fix bead = %d %v, want 409 duplicate-fix-bead naming %s", code, body, first)
	}
	// Once the first closes the key is free, and the second spends the cap of 2.
	if err := writer.Close(first, "done"); err != nil {
		t.Fatal(err)
	}
	if code, body := create(sup, `{"title":"Fix it again","dedupKey":"fix-for:tevel-1:rffmpeg-argv","fixesBead":"tevel-1"}`); code != http.StatusCreated {
		t.Fatalf("fix bead after the first closed = %d %v, want 201", code, body)
	}
	code, body = create(sup, `{"title":"Third fix","dedupKey":"fix-for:tevel-1:other","fixesBead":"tevel-1"}`)
	if code != http.StatusConflict || body["error"] != "budget-exceeded" || body["action"] != "fix_bead" || body["target"] != "tevel-1" {
		t.Fatalf("third fix bead = %d %v, want 409 budget-exceeded on tevel-1", code, body)
	}
	if code, _ := create(sup, `{"title":"Third fix","fixesBead":"tevel-1","override":true}`); code != http.StatusForbidden {
		t.Fatalf("supervisor override = %d, want 403", code)
	}
	if code, body := create(testToken, `{"title":"Third fix","fixesBead":"tevel-1","override":true}`); code != http.StatusCreated {
		t.Fatalf("admin override = %d %v, want 201", code, body)
	}

	// Auto-drain refuses a guarded bead; without drain it may be filed.
	for _, labels := range []string{`["needs-human"]`, `["area:secrets"]`} {
		if code, body := create(sup, `{"title":"guarded","labels":`+labels+`,"drain":true}`); code != http.StatusConflict || body["error"] != "guardrail-blocked" {
			t.Fatalf("auto-drained %s bead = %d %v, want 409 guardrail-blocked", labels, code, body)
		}
	}
	if code, _ := create(sup, `{"title":"guarded","labels":["needs-human"]}`); code != http.StatusCreated {
		t.Fatalf("undrained needs-human bead = %d, want 201", code)
	}
	rows := auditRows(t, base, sup, "hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, "bead.create", "denied", RoleSupervisor, first) || !hasAudit(rows, "bead.create_drain", "denied", RoleSupervisor, "") {
		t.Fatalf("audit = %v, want the denied duplicate and guarded drain", rows)
	}
	for _, r := range rows {
		if strings.Contains(jsonOf(t, r), "abc123def") {
			t.Fatalf("audit row leaks a secret: %v", r)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Scoped `RoleSupervisor` discovery and read-only bead inspection
func TestBeadListAndShowReturnScrubbedRecordsAndOrderedComments(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	writer := readingBeadWriter{
		fakeBeadWriter: newFakeBeadWriter(beads.Record{ID: "rp-1", Title: "Deploy fails", Status: "open", Labels: []string{"bug"},
			Description: "password=hunter2-hunter2", Metadata: json.RawMessage(`{"token":"sk-ABCDEFGHIJKL"}`),
			Dependencies: []beads.Dependency{{ID: "rp-0", DependencyType: "blocks", Status: "open"}}},
			beads.Record{ID: "rp-2", Title: "Docs", Status: "open"}),
		comments: map[string][]doltbeads.Comment{"rp-1": {
			{ID: "1", Author: "worker", Text: "first: vault says hvs.ABCDEFGHIJKLMN is unknown", CreatedAt: "2026-05-01T10:00:00Z"},
			{ID: "2", Author: "supervisor", Text: "second", CreatedAt: "2026-05-01T11:00:00Z"},
		}},
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil }})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/beads?label=bug&limit=10", sup, "")
	if list := listOf(body, "beads"); code != http.StatusOK || len(list) != 1 || list[0]["id"] != "rp-1" {
		t.Fatalf("GET beads?label=bug = %d %v, want rp-1 only", code, body)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+actionRepoURL+"/beads?limit=501", sup, ""); code != http.StatusBadRequest {
		t.Fatalf("GET beads?limit=501 = %d, want 400", code)
	}
	code, body = apiJSON(t, http.MethodGet, base+actionRepoURL+"/beads/rp-1", sup, "")
	comments := listOf(body, "comments")
	if code != http.StatusOK || len(comments) != 2 || comments[0]["text"] == "second" || comments[1]["text"] != "second" ||
		len(listOf(body, "dependencies")) != 1 || listOf(body, "dependencies")[0]["id"] != "rp-0" {
		t.Fatalf("GET bead = %d %v, want rp-1 with its blocker and both comments in order", code, body)
	}
	if out := jsonOf(t, body); strings.Contains(out, "hvs.ABCDEFGHIJKLMN") || strings.Contains(out, "hunter2") || strings.Contains(out, "sk-ABCDEFGHIJKL") {
		t.Fatalf("GET bead leaks a secret: %s", out)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+actionRepoURL+"/beads/rp-404", sup, ""); code != http.StatusNotFound {
		t.Fatalf("GET unknown bead = %d, want 404", code)
	}

	// A tracker without the read surface answers 503.
	_, plain := startServer(t, Options{AuthToken: testToken, Store: st, BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return newFakeBeadWriter(), nil }})
	if code, _ := apiJSON(t, http.MethodGet, plain+actionRepoURL+"/beads", testToken, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("GET beads without a BeadReader = %d, want 503", code)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Open fix-bead deduplication and server-side drain guardrails
// A supervisor cannot strip a guardrail label with a plain bead update:
// needs-human, needs-spec and every never_unattended token (server,
// repository and per-repo NeverUnattended config, in their prefixed and
// dimension forms) are refused 409 guardrail-label, audited denied, and left
// on the bead; other labels are removed, guardrail labels may be added, and
// a person (admin) may still remove one.
func TestBeadUpdateRefusesASupervisorRemovingAGuardrailLabel(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	guarded := []string{"needs-human", "needs-human:deploy", "needs-spec", "needs-spec:api", "secrets", "area:prod", "pci"}
	writer := newFakeBeadWriter(beads.Bead("g-1", "guarded", beads.WithLabels(append([]string{"domain:lotan"}, guarded...))))
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, Trackers: writer.tracker,
		BeadWriters:       func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		Guardrails:        config.Guardrails{NeverUnattended: []string{"secrets"}},
		GuardrailsForRepo: func(hubstore.Repo) config.Guardrails { return config.Guardrails{NeverUnattended: []string{"prod"}} },
		NeverUnattended:   func(hubstore.Repo) []string { return []string{"pci"} },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	labels := func() []string {
		rec, err := writer.Show("g-1")
		if err != nil {
			t.Fatal(err)
		}
		return rec.Labels
	}
	for _, l := range guarded {
		code, body := apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/g-1", sup,
			`{"removeLabels":["domain:lotan",`+strconv.Quote(l)+`],"note":"cleared"}`)
		if code != http.StatusConflict || body["error"] != "guardrail-label" {
			t.Fatalf("supervisor removing %q = %d %v, want 409 guardrail-label", l, code, body)
		}
		if got := labels(); !slices.Contains(got, l) || !slices.Contains(got, "domain:lotan") {
			t.Fatalf("labels after a refused removal of %q = %v, want nothing removed", l, got)
		}
	}
	denied := 0
	for _, r := range auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=bead.update") {
		if r["target"] == "g-1" && r["outcome"] == "denied" {
			denied++
		}
	}
	if denied != len(guarded) {
		t.Fatalf("denied bead.update audit rows = %d, want %d", denied, len(guarded))
	}
	if code, body := apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/g-1", sup,
		`{"addLabels":["needs-human:review"],"removeLabels":["domain:lotan"]}`); code != http.StatusOK {
		t.Fatalf("supervisor adding a guardrail label and removing a plain one = %d %v, want 200", code, body)
	}
	if got := labels(); slices.Contains(got, "domain:lotan") || !slices.Contains(got, "needs-human:review") {
		t.Fatalf("labels = %v, want domain:lotan removed and needs-human:review added", got)
	}
	if code, body := apiJSON(t, http.MethodPatch, base+actionRepoURL+"/beads/g-1", testToken,
		`{"removeLabels":["needs-human"]}`); code != http.StatusOK || slices.Contains(labels(), "needs-human") {
		t.Fatalf("admin removing needs-human = %d %v (labels %v), want 200 and removed", code, body, labels())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Open fix-bead deduplication and server-side drain guardrails
// A supervisor cannot drop the deploy gate with a plain bead update: removing
// the deploy label in any form the deploy-bead matcher recognises (bare,
// any case, either half of a dimension:value label) is refused 409
// guardrail-label, audited denied, and nothing of the update is applied, so
// the governed unblock route stays gated and needs-human stays on the bead.
func TestBeadUpdateRefusesASupervisorRemovingTheDeployLabel(t *testing.T) {
	forms := []string{"deploy", "Deploy", "kind:deploy", "deploy:prod"}
	writer := newFakeBeadWriter(parkedBead("d-1", forms...))
	h := startUnblockHub(t, writer, true)
	for _, l := range forms {
		code, body := apiJSON(t, http.MethodPatch, h.base+actionRepoURL+"/beads/d-1", h.sup,
			`{"removeLabels":["domain:lotan",`+strconv.Quote(l)+`]}`)
		if code != http.StatusConflict || body["error"] != "guardrail-label" {
			t.Fatalf("supervisor removing %q = %d %v, want 409 guardrail-label", l, code, body)
		}
		if rec, _ := writer.Show("d-1"); !slices.Contains(rec.Labels, l) || !slices.Contains(rec.Labels, "domain:lotan") {
			t.Fatalf("labels after a refused removal of %q = %v, want nothing removed", l, rec.Labels)
		}
	}
	if !hasAudit(auditRows(t, h.base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=bead.update"),
		"bead.update", "denied", RoleSupervisor, "d-1") {
		t.Fatal("want a denied bead.update audit row for d-1")
	}
	if code, body := h.unblock(t, h.sup, "d-1", `{"reason":"go"}`); code != http.StatusConflict || body["error"] != "approval-required" {
		t.Fatalf("unblock after the refused removals = %d %v, want 409 approval-required", code, body)
	}
	if rec, _ := writer.Show("d-1"); !slices.Contains(rec.Labels, "needs-human") {
		t.Fatalf("labels = %v, want needs-human kept", rec.Labels)
	}
}

// unblockHub is a hub with a real store and dispatcher over writer, whose
// supervisor token is scoped to actionRepo.
type unblockHub struct {
	srv  *Server
	base string
	st   hubstore.Store
	sup  string
}

func startUnblockHub(t *testing.T, writer *fakeBeadWriter, withDispatcher bool, neverUnattended ...string) unblockHub {
	t.Helper()
	st := openTestStore(t)
	seedRepo(t, st)
	opts := Options{
		AuthToken: testToken, Store: st, Trackers: writer.tracker,
		BeadWriters:     func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		NeverUnattended: func(hubstore.Repo) []string { return neverUnattended },
	}
	if withDispatcher {
		d, err := hubdispatch.New(hubdispatch.Options{Store: st, Trackers: writer.tracker, Repos: hubdispatch.DefaultReposConfig(), LeaseTTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		opts.Dispatcher = d
	}
	srv, base := startServer(t, opts)
	return unblockHub{srv: srv, base: base, st: st, sup: mint(t, st, "sup", RoleSupervisor, actionRepo)}
}

func (h unblockHub) unblock(t *testing.T, tok, bead, body string) (int, map[string]any) {
	t.Helper()
	return apiJSON(t, http.MethodPost, h.base+actionRepoURL+"/beads/"+bead+"/unblock", tok, body)
}

func (h unblockHub) lease(t *testing.T, bead string) hubstore.Lease {
	t.Helper()
	l, err := h.st.CreateLease(context.Background(), hubstore.NewLease{HubRepoID: actionRepo, BeadID: bead, WorkerClientID: "w1", Now: time.Now(), ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// parkedBead is a blocked bead held by both labels whose blocks dep closed.
func parkedBead(id string, labels ...string) beads.Record {
	rec := beads.Bead(id, "parked "+id)
	rec.Status = beads.StatusBlocked
	rec.Labels = append([]string{"needs-human", "claim-replication-halted", "domain:lotan"}, labels...)
	rec.Dependencies = []beads.Dependency{{ID: "rp-dep", DependencyType: "blocks", Status: beads.StatusClosed}}
	return rec
}

func TestBeadUnblockReopensAParkedBeadAbortsItsLeaseAndResolvesItsEscalation(t *testing.T) {
	writer := newFakeBeadWriter(parkedBead("rp-1"))
	h := startUnblockHub(t, writer, true)
	l := h.lease(t, "rp-1")
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHub()
	sup := newFakeSupervisor(t, h.srv, hub, supHello("sup-1"), ackAll)
	sup.pushState(&hubpb.SupervisorRuntimeState{Escalations: []*hubpb.SupervisorEscalation{
		{Id: "esc-1", Kind: "waiting", Repo: actionRepo, BeadId: "rp-1", Summary: "waiting on #3553"},
		{Id: "esc-other", Kind: "waiting", Repo: actionRepo, BeadId: "rp-9", Summary: "another bead"},
	}})
	waitFor(t, func() bool { _, err := h.srv.reg.SupervisorRuntime("sup-1"); return err == nil })

	code, body := h.unblock(t, h.sup, "rp-1", `{"reason":"tevel#3553 merged"}`)
	if code != http.StatusOK || body["status"] != "open" || body["previousStatus"] != "blocked" ||
		body["abortedLease"] != l.LeaseID || body["escalationsResolved"] != float64(1) {
		t.Fatalf("unblock = %d %v, want 200 open with the lease aborted and one escalation resolved", code, body)
	}
	rec, _ := writer.Show("rp-1")
	if rec.Status != "open" || strings.Join(rec.Labels, ",") != "domain:lotan" {
		t.Fatalf("bead = %+v, want open with only domain:lotan left", rec)
	}
	if got, err := h.st.GetLease(context.Background(), l.LeaseID); err != nil || got.State != hubstore.LeaseAborted {
		t.Fatalf("lease = %+v, %v; want aborted", got, err)
	}
	select {
	case cmd := <-sup.commands:
		if cmd.GetEscalation().GetEscalationId() != "esc-1" {
			t.Fatalf("supervisor command = %v, want resolve esc-1", cmd)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor received no resolve command")
	}
	rows := auditRows(t, h.base, h.sup, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=bead.unblock")
	if len(rows) != 1 || rows[0]["outcome"] != "ok" || rows[0]["reason"] != "tevel#3553 merged" || rows[0]["target"] != "rp-1" {
		t.Fatalf("audit = %v, want one ok bead.unblock row with the reason", rows)
	}
}

func TestBeadUnblockRefusesWhatItMustNotUnpark(t *testing.T) {
	blocked := parkedBead("rp-blocked")
	blocked.Dependencies = append(blocked.Dependencies, beads.Dependency{ID: "rp-open", DependencyType: "blocks", Status: "open"})
	working := beads.Bead("rp-working", "busy")
	working.Status = beads.StatusInProgress
	closed := parkedBead("rp-closed")
	closed.Status = beads.StatusClosed
	writer := newFakeBeadWriter(blocked, working, closed)
	h := startUnblockHub(t, writer, true)
	l := h.lease(t, "rp-working")
	other := mint(t, h.st, "other", RoleSupervisor, "org/other")

	for _, tc := range []struct {
		name, tok, bead, body string
		code                  int
		errCode               string
	}{
		{"open blocks dep", h.sup, "rp-blocked", `{"reason":"go"}`, http.StatusConflict, "open-blockers"},
		{"not parked", h.sup, "rp-working", `{"reason":"go"}`, http.StatusConflict, "not-parked"},
		{"closed", h.sup, "rp-closed", `{"reason":"go"}`, http.StatusConflict, "bead-closed"},
		{"missing reason", h.sup, "rp-blocked", `{}`, http.StatusBadRequest, "bad-request"},
		{"unknown bead", h.sup, "rp-404", `{"reason":"go"}`, http.StatusNotFound, "bead-not-found"},
		{"other repo token", other, "rp-blocked", `{"reason":"go"}`, http.StatusForbidden, "forbidden"},
	} {
		if code, body := h.unblock(t, tc.tok, tc.bead, tc.body); code != tc.code || body["error"] != tc.errCode {
			t.Errorf("%s: unblock = %d %v, want %d %s", tc.name, code, body, tc.code, tc.errCode)
		}
	}
	if rec, _ := writer.Show("rp-blocked"); rec.Status != beads.StatusBlocked || len(rec.Labels) != 3 {
		t.Errorf("refused bead = %+v, want unchanged", rec)
	}
	if got, _ := h.st.GetLease(context.Background(), l.LeaseID); got.State == hubstore.LeaseAborted {
		t.Errorf("lease of an unparked bead = %s, want untouched", got.State)
	}
	rows := auditRows(t, h.base, h.sup, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action=bead.unblock")
	if !hasAudit(rows, "bead.unblock", "denied", RoleSupervisor, "rp-blocked") {
		t.Errorf("audit = %v, want a denied row for rp-blocked", rows)
	}
}

func TestBeadUnblockOfALeasedBeadNeedsADispatcher(t *testing.T) {
	writer := newFakeBeadWriter(parkedBead("rp-1"))
	h := startUnblockHub(t, writer, false)
	h.lease(t, "rp-1")
	if code, body := h.unblock(t, h.sup, "rp-1", `{"reason":"go"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("unblock = %d %v, want 503", code, body)
	}
	if rec, _ := writer.Show("rp-1"); rec.Status != beads.StatusBlocked || len(rec.Labels) != 3 {
		t.Fatalf("bead = %+v, want unchanged", rec)
	}
}

func TestBeadUnblockOfAGatedBeadNeedsAnApprovedDecision(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, label string }{{"deploy", "deploy"}, {"never_unattended", "risk:secrets"}} {
		t.Run(tc.name, func(t *testing.T) {
			writer := newFakeBeadWriter(parkedBead("rp-1", tc.label))
			h := startUnblockHub(t, writer, true, "Secrets")
			card := func(target, status string) string {
				a, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: actionRepo, Kind: "unblock", TargetRef: target, Summary: "unblock?", CreatedAt: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
				if status != hubstore.ApprovalPending {
					if err := h.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: a.ApprovalID, Status: status, DecidedBy: "ops", Now: time.Now()}); err != nil {
						t.Fatal(err)
					}
				}
				return a.ApprovalID
			}
			with := func(id string) string { return `{"reason":"go","approvalId":"` + id + `"}` }
			if code, body := h.unblock(t, h.sup, "rp-1", `{"reason":"go"}`); code != http.StatusConflict || body["error"] != "approval-required" {
				t.Fatalf("no approval = %d %v, want 409 approval-required", code, body)
			}
			for _, refused := range []string{card("rp-1", hubstore.ApprovalPending), card("rp-1", hubstore.ApprovalRejected), card("rp-2", hubstore.ApprovalApproved)} {
				if code, body := h.unblock(t, h.sup, "rp-1", with(refused)); code != http.StatusConflict {
					t.Fatalf("approval %s = %d %v, want 409", refused, code, body)
				}
			}
			if code, body := h.unblock(t, h.sup, "rp-1", `{"reason":"go"}`); code != http.StatusConflict || body["error"] != "approval-required" {
				t.Fatalf("only other-target approvals = %d %v, want 409 approval-required", code, body)
			}
			if code, body := h.unblock(t, h.sup, "rp-1", with(card("rp-1", hubstore.ApprovalApproved))); code != http.StatusOK || body["status"] != "open" {
				t.Fatalf("approved = %d %v, want 200 open", code, body)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Open fix-bead deduplication and server-side drain guardrails
// Only a person's approval unblocks a gated bead: a card the deploy flow
// settled under a blanket grant is refused 409 approval-required, named or
// found by the bead, and the bead keeps needs-human.
func TestBeadUnblockRefusesACardSettledUnderTheBlanketGrant(t *testing.T) {
	ctx := context.Background()
	writer := newFakeBeadWriter(parkedBead("rp-1", "deploy"))
	h := startUnblockHub(t, writer, true)
	a, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: actionRepo, Kind: "deploy", TargetRef: "rp-1", Summary: "deploy?", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: a.ApprovalID, Status: hubstore.ApprovalApproved,
		DecidedBy: ActorHubSupervisor, Note: "approved under blanket deploy authorization (grant g)", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"reason":"go"}`, `{"reason":"go","approvalId":"` + a.ApprovalID + `"}`} {
		if code, resp := h.unblock(t, h.sup, "rp-1", body); code != http.StatusConflict || resp["error"] != "approval-required" {
			t.Fatalf("unblock %s with only a blanket-settled card = %d %v, want 409 approval-required", body, code, resp)
		}
	}
	if rec, _ := writer.Show("rp-1"); rec.Status != beads.StatusBlocked || !slices.Contains(rec.Labels, "needs-human") {
		t.Fatalf("bead = %+v, want still blocked with needs-human", rec)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Open fix-bead deduplication and server-side drain guardrails
// A supervisor cannot unpark a leaked-credential bead, which would drop
// needs-human and resolve its sev1 card: without a card a person approved for
// it (one settled under a blanket grant does not count) the unblock is refused
// 409 approval-required, the gating label cannot be removed first, and the
// card stays open. A person's approval, or an admin, unblocks it.
func TestBeadUnblockOfASecretLeakBeadNeedsAPerson(t *testing.T) {
	ctx := context.Background()
	writer := newFakeBeadWriter(parkedBead("rp-1", "security-secret-leak"), parkedBead("rp-2", "security-secret-leak"))
	h := startUnblockHub(t, writer, true)
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeHub()
	sup := newFakeSupervisor(t, h.srv, hub, supHello("sup-1"), ackAll)
	sup.pushState(&hubpb.SupervisorRuntimeState{Escalations: []*hubpb.SupervisorEscalation{
		{Id: "esc-1", Kind: "security-secret-leak", Repo: actionRepo, BeadId: "rp-1", Severity: "sev1", Summary: "leak"},
	}})
	waitFor(t, func() bool { _, err := h.srv.reg.SupervisorRuntime("sup-1"); return err == nil })
	approve := func(decidedBy, note string) string {
		a, err := h.st.PutApproval(ctx, hubstore.Approval{HubRepoID: actionRepo, Kind: "deploy", TargetRef: "rp-1", Summary: "?", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: a.ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: decidedBy, Note: note, Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return a.ApprovalID
	}

	settled := approve(ActorHubSupervisor, "approved under blanket deploy authorization (grant g)")
	for _, body := range []string{`{"reason":"go"}`, `{"reason":"go","approvalId":"` + settled + `"}`} {
		if code, resp := h.unblock(t, h.sup, "rp-1", body); code != http.StatusConflict || resp["error"] != "approval-required" {
			t.Fatalf("supervisor unblock %s = %d %v, want 409 approval-required", body, code, resp)
		}
	}
	if code, resp := apiJSON(t, http.MethodPatch, h.base+actionRepoURL+"/beads/rp-1", h.sup, `{"removeLabels":["security-secret-leak"]}`); code != http.StatusConflict || resp["error"] != "guardrail-label" {
		t.Fatalf("supervisor removing the leak label = %d %v, want 409 guardrail-label", code, resp)
	}
	if rec, _ := writer.Show("rp-1"); rec.Status != beads.StatusBlocked || !slices.Contains(rec.Labels, "needs-human") || !slices.Contains(rec.Labels, "security-secret-leak") {
		t.Fatalf("bead = %+v, want unchanged", rec)
	}
	select {
	case cmd := <-sup.commands:
		t.Fatalf("supervisor command = %v, want the leak card left open", cmd)
	default:
	}

	if code, resp := h.unblock(t, testToken, "rp-2", `{"reason":"rotated"}`); code != http.StatusOK {
		t.Fatalf("admin unblock = %d %v, want 200", code, resp)
	}
	approve("ops", "rotated")
	if code, resp := h.unblock(t, h.sup, "rp-1", `{"reason":"rotated"}`); code != http.StatusOK || resp["escalationsResolved"] != float64(1) {
		t.Fatalf("unblock a person approved = %d %v, want 200 with the card resolved", code, resp)
	}
}

func TestReleasePRListFiltersAndScopesSupervisorTokens(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	const other = "org/other"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: other, RepoName: other}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []hubstore.ReleasePR{
		{HubRepoID: actionRepo, PRNumber: 1, HeadRef: "release-please--branches--main", State: hubstore.ReleasePRAwaitingCI, Version: "1.0.1", BumpKind: hubstore.ReleasePRBumpPatch},
		{HubRepoID: actionRepo, PRNumber: 2, HeadRef: "release-please--branches--main--b", State: hubstore.ReleasePRHeld},
		{HubRepoID: actionRepo, PRNumber: 3, HeadRef: "release-please--branches--main--c", State: hubstore.ReleasePRFailed, LastError: "boom"},
		{HubRepoID: other, PRNumber: 9, HeadRef: "release-please--branches--main", State: hubstore.ReleasePRAwaitingCI},
	} {
		if err := st.UpsertReleasePR(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

	numbers := func(tok, query string) []int {
		t.Helper()
		code, body := apiJSON(t, http.MethodGet, base+"/api/v1/release-prs"+query, tok, "")
		if code != http.StatusOK {
			t.Fatalf("GET /release-prs%s = %d %v", query, code, body)
		}
		var out []int
		for _, e := range body["releasePrs"].([]any) {
			out = append(out, int(e.(map[string]any)["prNumber"].(float64)))
		}
		return out
	}
	for _, tc := range []struct {
		tok, query string
		want       []int
	}{
		{testToken, "", []int{9, 1, 2, 3}},
		{testToken, "?repo=" + url.QueryEscape(actionRepo), []int{1, 2, 3}},
		{testToken, "?repo=" + url.QueryEscape(actionRepo) + "&state=held,failed", []int{2, 3}},
		{testToken, "?repo=" + url.QueryEscape(actionRepo) + "&state=held&state=failed", []int{2, 3}},
		{testToken, "?state=awaiting_ci", []int{9, 1}},
		// A scoped supervisor sees only its repository, named or not.
		{sup, "", []int{1, 2, 3}},
		{sup, "?repo=" + url.QueryEscape(actionRepo) + "&state=failed", []int{3}},
	} {
		if got := numbers(tc.tok, tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("GET /release-prs%s = %v, want %v", tc.query, got, tc.want)
		}
	}
	code, body := apiJSON(t, http.MethodGet, base+"/api/v1/release-prs?repo="+url.QueryEscape(actionRepo)+"&state=failed", testToken, "")
	row := body["releasePrs"].([]any)[0].(map[string]any)
	if code != http.StatusOK || row["lastError"] != "boom" || row["state"] != "failed" || row["hubRepoId"] != actionRepo {
		t.Fatalf("release PR row = %d %v", code, row)
	}
	if code, body := apiJSON(t, http.MethodGet, base+"/api/v1/release-prs?state=bogus", testToken, ""); code != http.StatusBadRequest || body["error"] != "bad-request" {
		t.Fatalf("unknown state = %d %v, want 400 bad-request", code, body)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/release-prs?repo="+url.QueryEscape(other), sup, ""); code != http.StatusForbidden {
		t.Fatalf("supervisor naming another repo = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodGet, base+"/api/v1/release-prs", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d, want 401", code)
	}
}

func TestReleasePRsSSEEvent(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	events := sseReader{bufio.NewScanner(resp.Body)}
	for range 3 { // hub, clients, supervisors snapshots
		events.next(t)
	}
	srv.Registry().PublishHubChange(ChangeReleasePRs, actionRepo)
	if ev, data := events.next(t); ev != "release-prs" || data != `{"hubRepoId":"`+actionRepo+`"}` {
		t.Fatalf("event = %s %s, want release-prs for %s", ev, data, actionRepo)
	}
}

func TestReleasePRMergeApprovalDecideFailsClosedThenMerges(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)

	putTracked := func(number int, sha, state string) string {
		t.Helper()
		id := supervisorflows.ReleasePRApprovalID(actionRepo, number, sha)
		raw, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
			Repo: actionRepo, PRNumber: number, HeadSHA: sha, MergeMethod: "squash",
			Version: "2.0.0", BumpKind: "major", Gate: "major-release",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: id, HubRepoID: actionRepo, Kind: supervisorflows.ReleasePRMergeApprovalKind,
			TargetRef: "#" + strconv.Itoa(number), Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: actionRepo, PRNumber: number, HeadRef: "release-please--branches--main", HeadSHA: sha,
			State: state, ApprovalID: id,
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	decide := func(base, id string) (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+id+"/decide", testToken, `{"decision":"approve","note":"ship"}`)
	}
	wantPending := func(id, why string) {
		t.Helper()
		if a, err := st.GetApproval(ctx, id); err != nil || a.Status != hubstore.ApprovalPending {
			t.Fatalf("card after %s = %+v, %v; want pending (retryable)", why, a, err)
		}
	}
	id10 := putTracked(10, "sha10", hubstore.ReleasePRAwaitingApproval)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 10, Title: "chore(main): release 2.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha10", Labels: []string{"autorelease: pending"}, ChecksState: "PENDING", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 11, Title: "chore(main): release 2.1.0", HeadRef: "release-please--branches--main--b", HeadSHA: "sha11", ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
	}}
	allowNoChecks := false
	srv, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs,
		ReleaseAllowNoChecks: func(hubstore.Repo) bool { return allowNoChecks },
	})

	// Another release already merging in the repo -> 409 release-in-flight.
	id11 := putTracked(11, "sha11", hubstore.ReleasePRMerging)
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "release-in-flight" {
		t.Fatalf("approve while #11 merging = %d %v, want 409 release-in-flight", code, body)
	}
	wantPending(id10, "release-in-flight")
	if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{HubRepoID: actionRepo, PRNumber: 11, HeadRef: "release-please--branches--main--b", HeadSHA: "sha11", State: hubstore.ReleasePRAwaitingApproval, ApprovalID: id11}); err != nil {
		t.Fatal(err)
	}

	// Checks pending -> 409 ci-pending.
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "ci-pending" {
		t.Fatalf("approve while ci-pending = %d %v, want 409 ci-pending", code, body)
	}
	wantPending(id10, "ci-pending")

	// Head moved -> 409 head-moved.
	prs.updatePR(10, func(pr *supervisorforge.PRSummary) { pr.ChecksState = "SUCCESS"; pr.HeadSHA = "sha10-new" })
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "head-moved" {
		t.Fatalf("approve after head moved = %d %v, want 409 head-moved", code, body)
	}
	wantPending(id10, "head-moved")

	// Release hold -> 409 release-train-blocked.
	prs.updatePR(10, func(pr *supervisorforge.PRSummary) { pr.HeadSHA = "sha10" })
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":true,"reason":"freeze"}`); code != http.StatusOK {
		t.Fatalf("set releaseHold = %d", code)
	}
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "release-train-blocked" {
		t.Fatalf("approve under release_hold = %d %v, want 409 release-train-blocked", code, body)
	}
	wantPending(id10, "release_hold")
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"releaseHold":false}`); code != http.StatusOK {
		t.Fatalf("clear releaseHold = %d", code)
	}

	// No checks reported: refused unless the trusted release policy allows it.
	prs.updatePR(10, func(pr *supervisorforge.PRSummary) { pr.ChecksState = "" })
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "ci-unknown" {
		t.Fatalf("approve with no checks = %d %v, want 409 ci-unknown", code, body)
	}
	wantPending(id10, "ci-unknown")
	allowNoChecks = true

	events, cancel := srv.Registry().Subscribe()
	defer cancel()
	if code, body := decide(base, id10); code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve with allow_no_checks = %d %v, want 200 approved", code, body)
	}
	if got := prs.merges(); len(got) != 1 || got[0].Number != 10 || got[0].HeadSHA != "sha10" || got[0].Method != supervisorforge.MergeSquash {
		t.Fatalf("merges = %+v, want #10 at sha10 squash", got)
	}
	row, err := st.GetReleasePR(ctx, actionRepo, 10)
	if err != nil || row.State != hubstore.ReleasePRVerifyingRelease || row.MergedAt == nil {
		t.Fatalf("row after merge = %+v, %v; want verifying_release with merged_at", row, err)
	}
	seen := map[ChangeKind]bool{}
	for range 4 { // approvals, release-prs (merging), release-train, release-prs
		select {
		case ev := <-events:
			seen[ev.Kind] = true
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE events; saw %v", seen)
		}
	}
	if !seen[ChangeApprovals] || !seen[ChangeReleaseTrain] || !seen[ChangeReleasePRs] {
		t.Fatalf("SSE events = %v, want approvals, release-train and release-prs", seen)
	}
	if code, body := decide(base, id10); code != http.StatusConflict || body["error"] != "already-decided" {
		t.Fatalf("second approve = %d %v, want 409 already-decided", code, body)
	}

	// A forge merge failure marks the tracked row failed with the error (the
	// first release has finished verifying, so #11 is no longer held back).
	row.State = hubstore.ReleasePRReleased
	if err := st.UpsertReleasePR(ctx, row); err != nil {
		t.Fatal(err)
	}
	prs.setMergeErr(errors.New("forge exploded"))
	if code, body := decide(base, id11); code != http.StatusBadGateway || body["error"] != "forge-error" {
		t.Fatalf("approve with merge failure = %d %v, want 502 forge-error", code, body)
	}
	if row, err := st.GetReleasePR(ctx, actionRepo, 11); err != nil || row.State != hubstore.ReleasePRFailed || !strings.Contains(row.LastError, "forge exploded") {
		t.Fatalf("row after failed merge = %+v, %v; want failed with last_error", row, err)
	}

	decideRows := auditRows(t, base, testToken, "action=approval.decide")
	if !hasAudit(decideRows, "approval.decide", "ok", RoleAdmin, id10) {
		t.Fatalf("approval.decide audit = %v, want ok row for %s", decideRows, id10)
	}
	mergeRows := auditRows(t, base, testToken, "action=pr.merge")
	if !hasAudit(mergeRows, "pr.merge", "denied", RoleAdmin, "#10") || !hasAudit(mergeRows, "pr.merge", "ok", RoleAdmin, "#10") || !hasAudit(mergeRows, "pr.merge", "failed", RoleAdmin, "#11") {
		t.Fatalf("pr.merge audit = %v, want denied+ok for #10 and failed for #11", mergeRows)
	}
}

type failingReleasePRStore struct {
	hubstore.Store
	listErr error
}

func (f *failingReleasePRStore) ListReleasePRs(ctx context.Context, filter hubstore.ReleasePRFilter) ([]hubstore.ReleasePR, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Store.ListReleasePRs(ctx, filter)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Pending release-pr-merge approval views report queued state
func TestApprovalListReportsQueuedStateForPendingReleasePRMerge(t *testing.T) {
	ctx := context.Background()
	baseStore := openTestStore(t)
	seedRepo(t, baseStore)
	const otherRepo = "other/repo"
	if err := baseStore.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	st := &failingReleasePRStore{Store: baseStore}

	putReleaseCard := func(repo string, number int, sha string) string {
		t.Helper()
		id := supervisorflows.ReleasePRApprovalID(repo, number, sha)
		raw, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
			Repo: repo, PRNumber: number, HeadSHA: sha, MergeMethod: "squash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: id, HubRepoID: repo, Kind: supervisorflows.ReleasePRMergeApprovalKind,
			TargetRef: "#" + strconv.Itoa(number), Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	id10 := putReleaseCard(actionRepo, 10, "sha10")
	id11 := putReleaseCard(actionRepo, 11, "sha11")
	id12 := putReleaseCard(actionRepo, 12, "sha12")
	idOther := putReleaseCard(otherRepo, 20, "sha20")
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "deploy-1", HubRepoID: actionRepo, Kind: approvalKindDeploy,
		TargetRef: "prod", Summary: "Deploy", DetailsJSON: `{"commit":"abc"}`, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: actionRepo, PRNumber: 11, HeadRef: "release-please--branches--main--b", HeadSHA: "sha11",
		State: hubstore.ReleasePRVerifyingRelease, ApprovalID: id11,
	}); err != nil {
		t.Fatal(err)
	}

	_, base := startServer(t, Options{AuthToken: testToken, Store: st})

	listByID := func() map[string]map[string]any {
		t.Helper()
		code, body := apiJSON(t, http.MethodGet, base+"/api/v1/approvals", testToken, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/v1/approvals = %d %v, want 200", code, body)
		}
		out := map[string]map[string]any{}
		for _, raw := range body["approvals"].([]any) {
			m := raw.(map[string]any)
			out[m["approvalId"].(string)] = m
		}
		return out
	}
	wantNotQueued := func(label string, m map[string]any) {
		t.Helper()
		if _, ok := m["queued"]; ok {
			t.Fatalf("%s unexpectedly has queued=%v", label, m["queued"])
		}
		if _, ok := m["queuedReason"]; ok {
			t.Fatalf("%s unexpectedly has queuedReason=%v", label, m["queuedReason"])
		}
	}

	// PR #11 verifying_release queues #10 and #12 in actionRepo, but not #11
	// itself, not deploy-1, and not #20 in otherRepo.
	cards := listByID()
	for _, id := range []string{id10, id12} {
		if cards[id]["queued"] != true || cards[id]["queuedReason"] != "queued behind release PR #11 (verifying_release)" {
			t.Fatalf("card %s = %v, want queued=true reason verifying_release", id, cards[id])
		}
	}
	wantNotQueued("self #11", cards[id11])
	wantNotQueued("deploy-1", cards["deploy-1"])
	wantNotQueued("otherRepo #20", cards[idOther])

	// Rejecting #12 returns a decided view with queued/queuedReason omitted,
	// and subsequent list responses omit queued on the non-pending card.
	code, decided := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+id12+"/decide", testToken, `{"decision":"reject","note":"defer"}`)
	if code != http.StatusOK || decided["status"] != hubstore.ApprovalRejected {
		t.Fatalf("reject #12 = %d %v, want 200 rejected", code, decided)
	}
	wantNotQueued("decide response #12", decided)
	cards = listByID()
	wantNotQueued("rejected #12", cards[id12])

	// Merging state reports (merging).
	if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: actionRepo, PRNumber: 11, HeadRef: "release-please--branches--main--b", HeadSHA: "sha11",
		State: hubstore.ReleasePRMerging, ApprovalID: id11,
	}); err != nil {
		t.Fatal(err)
	}
	cards = listByID()
	if cards[id10]["queued"] != true || cards[id10]["queuedReason"] != "queued behind release PR #11 (merging)" {
		t.Fatalf("card #10 while merging = %v, want queued behind #11 (merging)", cards[id10])
	}

	// Store error computing queued state fails open (200 OK, fields omitted).
	st.listErr = errors.New("db hiccup")
	cards = listByID()
	wantNotQueued("#10 on store error", cards[id10])
	st.listErr = nil

	// Once #11 reaches released, #10 is no longer queued.
	if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: actionRepo, PRNumber: 11, HeadRef: "release-please--branches--main--b", HeadSHA: "sha11",
		State: hubstore.ReleasePRReleased, ApprovalID: id11,
	}); err != nil {
		t.Fatal(err)
	}
	cards = listByID()
	wantNotQueued("#10 after release finished", cards[id10])
}

// TestApprovalRoutesFollowAdminTokenRepoScope: an admin token scoped to
// another repository is refused deciding a card of any kind, exactly like the
// other repo-scoped routes, and leaves the card and its plan untouched; the
// approvals list hides the cards it does not cover; an all-repositories token
// still decides every kind.
func TestApprovalRoutesFollowAdminTokenRepoScope(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	const otherRepo = "other/repo"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: &fakePullRequests{},
		DeployCommitCheck: onDefaultBranch, ReleasePipelineEnabled: enableReleasePipeline,
	})
	scopedTok := mint(t, st, "scoped", RoleAdmin, otherRepo)
	allTok := mint(t, st, "all", RoleAdmin)

	putPlan := func(id, state string) {
		t.Helper()
		if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
			PlanID: id, HubRepoID: actionRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
			TrainKind: hubstore.ReleaseTrainKindBatchable, State: state, RequiresPlanApproval: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	putPlan("plan-a", hubstore.ReleasePlanAwaitingPlanApproval)
	putPlan("plan-p", hubstore.ReleasePlanPromoting)
	planDetails, _ := json.Marshal(releaseplan.PlanApprovalDetails{Repo: actionRepo, PlanID: "plan-a", TrainKind: releaseplan.TrainBatchable})
	renovateDetails, _ := json.Marshal(supervisorflows.RenovateApprovalDetails{Repo: actionRepo, PRNumber: 7, HeadSHA: "sha7", MergeMethod: "squash"})
	releasePRDetails, _ := json.Marshal(supervisorflows.ReleasePRApprovalDetails{Repo: actionRepo, PRNumber: 8, HeadSHA: "sha8", MergeMethod: "squash"})
	cards := []hubstore.Approval{
		{ApprovalID: "c-deploy", Kind: approvalKindDeploy, TargetRef: "prod", DetailsJSON: `{"adapter":"prod","commit":"abc1234"}`},
		{ApprovalID: "c-renovate", Kind: approvalKindRenovateMerge, TargetRef: "#7", DetailsJSON: string(renovateDetails)},
		{ApprovalID: "c-release-pr", Kind: approvalKindReleasePRMerge, TargetRef: "#8", DetailsJSON: string(releasePRDetails)},
		{ApprovalID: "c-train", Kind: approvalKindReleaseTrain, TargetRef: actionRepo},
		{ApprovalID: "c-plan", Kind: releaseplan.PlanApproveKind, TargetRef: "plan-a", DetailsJSON: string(planDetails)},
		{ApprovalID: "c-promote", Kind: releaseplan.PromoteKind, TargetRef: "plan-p"},
	}
	for _, c := range cards {
		c.HubRepoID, c.Summary = actionRepo, c.Kind
		if _, err := st.PutApproval(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.PutApproval(ctx, hubstore.Approval{ApprovalID: "c-other", HubRepoID: otherRepo, Kind: approvalKindDeploy, TargetRef: "prod", Summary: "other"}); err != nil {
		t.Fatal(err)
	}

	// A card the token may not see answers exactly like an unknown id: no
	// repository in the refusal, so it is no existence oracle.
	unknownCode, unknownBody := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/c-unknown/decide", scopedTok, `{"decision":"approve"}`)
	if unknownCode != http.StatusNotFound || unknownBody["error"] != "approval-not-found" {
		t.Fatalf("decide of an unknown card = %d %v, want 404 approval-not-found", unknownCode, unknownBody)
	}
	plansBefore := map[string]hubstore.ReleasePlan{}
	for _, id := range []string{"plan-a", "plan-p"} {
		plansBefore[id], _ = st.GetReleasePlan(ctx, id)
	}
	for _, c := range cards {
		for _, decision := range []string{"approve", "reject"} {
			t.Run(c.Kind+"/"+decision, func(t *testing.T) {
				code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+c.ApprovalID+"/decide", scopedTok, `{"decision":"`+decision+`"}`)
				if msg, _ := body["message"].(string); msg != "" {
					body["message"] = strings.ReplaceAll(msg, c.ApprovalID, "c-unknown")
				}
				if code != unknownCode || !maps.Equal(body, unknownBody) {
					t.Fatalf("decide = %d %v, want the unknown-id answer %d %v", code, body, unknownCode, unknownBody)
				}
				if a, _ := st.GetApproval(ctx, c.ApprovalID); a.Status != hubstore.ApprovalPending || a.DecidedBy != "" {
					t.Fatalf("card after refusal = %s by %q, want pending", a.Status, a.DecidedBy)
				}
			})
		}
	}
	for id, before := range plansBefore {
		if after, _ := st.GetReleasePlan(ctx, id); !reflect.DeepEqual(after, before) {
			t.Fatalf("plan %s changed after refusals:\n got %+v\nwant %+v", id, after, before)
		}
	}
	if rows := auditRows(t, base, testToken, "action="+actionApprovalDecide); !hasAudit(rows, actionApprovalDecide, AuditDenied, RoleAdmin, "c-promote") {
		t.Fatalf("no denied approval.decide audit row for the out-of-scope token: %v", rows)
	}

	listIDs := func(tok, query string) []string {
		t.Helper()
		code, body := apiJSON(t, http.MethodGet, base+"/api/v1/approvals"+query, tok, "")
		if code != http.StatusOK {
			t.Fatalf("GET /approvals%s = %d %v", query, code, body)
		}
		var ids []string
		for _, a := range body["approvals"].([]any) {
			ids = append(ids, a.(map[string]any)["approvalId"].(string))
		}
		slices.Sort(ids)
		return ids
	}
	if got := listIDs(scopedTok, ""); !slices.Equal(got, []string{"c-other"}) {
		t.Fatalf("scoped list = %v, want only c-other", got)
	}
	if got := listIDs(scopedTok, "?hub_repo_id="+url.QueryEscape(actionRepo)); len(got) != 0 {
		t.Fatalf("scoped list of out-of-scope repo = %v, want none", got)
	}
	if got := listIDs(allTok, ""); len(got) != len(cards)+1 {
		t.Fatalf("all-repo list = %v, want all %d cards", got, len(cards)+1)
	}

	for _, c := range cards {
		code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+c.ApprovalID+"/decide", allTok, `{"decision":"reject"}`)
		if code != http.StatusOK || body["status"] != hubstore.ApprovalRejected {
			t.Fatalf("all-repo reject %s = %d %v, want 200 rejected", c.Kind, code, body)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Renovate merge approvals and server-side execution
func TestRenovateMergeRefusedDuringRolloutSoakDeployHoldAndForFixOrMajorBypass(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	now := time.Now().UTC()

	const upstreamRepo = "tehomio/lotan"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: upstreamRepo, RepoName: upstreamRepo}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-up", HubRepoID: upstreamRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	prs := &fakePullRequestsWithFiles{
		fakePullRequests: &fakePullRequests{open: []supervisorforge.PRSummary{
			{
				Number: 51, Title: "chore(deps): update module github.com/spf13/cobra to v2",
				Body: "| github.com/spf13/cobra | `1.8.0` -> `2.0.0` | major |", HeadRef: "renovate/cobra-2.x",
				HeadSHA: "sha51", Author: "renovate[bot]",
				ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
			},
			{
				Number: 52, Title: "fix(deps): update left-pad to 1.2.4",
				Body: "| left-pad | `1.2.3` -> `1.2.4` | patch |", HeadRef: "renovate/left-pad-1.x",
				HeadSHA: "sha52", Author: "renovate[bot]",
				ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
			},
		}},
		files: map[int][]string{
			51: {"go.mod", "go.sum"},
			52: {"package.json"},
		},
	}
	bw := newFakeBeadWriter()
	bw.records["b-rfix"] = beads.Record{
		ID: "b-rfix", Title: "fix(deps): repair failing checks on Renovate PR #51",
		Status: beads.StatusInProgress, IssueType: "bug",
		Labels: []string{"no-spec", supervisorflows.RenovateFixLabel, "gate:ready-pr"},
	}
	bw.records["b-rfix-case"] = beads.Record{
		ID: "b-rfix-case", Title: "fix(deps): repair failing checks on Renovate PR #52",
		Status: beads.StatusInProgress, IssueType: "bug",
		Labels: []string{"no-spec", " Renovate-Fix ", "gate:ready-pr"},
	}

	supTok := mint(t, st, "sup-ren", RoleSupervisor, actionRepo)
	_, base := startServer(t, Options{
		AuthToken:      testToken,
		Store:          st,
		PullRequests:   prs,
		BeadWriters:    func(hubstore.Repo) (BeadWriter, error) { return bw, nil },
		DeploysOnMerge: func(r hubstore.Repo) bool { return r.HubRepoID == actionRepo },
		RolloutRepoFor: func(id string) string {
			if id == upstreamRepo {
				return actionRepo
			}
			return ""
		},
	})
	// Open capability mode so only our new guards decide.
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Merging on behalf of a renovate-fix bead (including case/space variants) is refused.
	for _, beadID := range []string{"b-rfix", "b-rfix-case"} {
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/52/merge", supTok,
			fmt.Sprintf(`{"headSha":"sha52","beadId":%q}`, beadID)); code != http.StatusConflict || body["error"] != "renovate-fix-no-merge" {
			t.Fatalf("merge with renovate-fix bead %s = %d %v, want 409 renovate-fix-no-merge", beadID, code, body)
		}
	}

	// 2. Non-admin direct merge of a library-only major Renovate PR on a DeploysOnMerge repo is refused.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/51/merge", supTok,
		`{"headSha":"sha51"}`); code != http.StatusConflict || body["error"] != "major-approval-required" {
		t.Fatalf("supervisor merge of major on deploys-on-merge repo = %d %v, want 409 major-approval-required", code, body)
	}

	// Put a pending renovate-merge approval card for #51.
	detailsRaw, _ := json.Marshal(supervisorflows.RenovateApprovalDetails{
		Repo: actionRepo, PRNumber: 51, HeadSHA: "sha51", MergeMethod: "squash",
		Gate: supervisorflows.RenovateWakeMajorApproval, Reason: "major",
	})
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ren-51", HubRepoID: actionRepo, Kind: supervisorflows.RenovateMergeApprovalKind,
		TargetRef: "#51", Summary: "Merge major PR #51", DetailsJSON: string(detailsRaw), CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// 3a. deploy_hold refuses renovate-merge approval and keeps card pending.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":true,"reason":"maint"}`); code != http.StatusOK {
		t.Fatalf("set deployHold = %d, want 200", code)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-51/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "rollout-in-progress" {
		t.Fatalf("approve under deploy_hold = %d %v, want 409 rollout-in-progress", code, body)
	}
	if a, _ := st.GetApproval(ctx, "ren-51"); a.Status != hubstore.ApprovalPending {
		t.Fatalf("card after deploy_hold = %s, want pending", a.Status)
	}
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("clear deployHold = %d, want 200", code)
	}

	// 3b. Active deploy soak refuses renovate-merge approval and keeps card pending.
	if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-51", HubRepoID: actionRepo, Adapter: "k8s", Status: "soaking",
		StartedAt: now, SoakEndsAt: now.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-51/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "rollout-in-progress" {
		t.Fatalf("approve under deploy soak = %d %v, want 409 rollout-in-progress", code, body)
	}
	done := now.Add(time.Minute)
	if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-51", HubRepoID: actionRepo, Adapter: "k8s", Status: "healthy",
		StartedAt: now, SoakEndsAt: now.Add(15 * time.Minute), CompletedAt: &done,
	}); err != nil {
		t.Fatal(err)
	}

	// 3c. Upstream release run in post-merge non-terminal states targeting
	// actionRepo refuses both renovate-merge card approval and direct Renovate PR merge.
	run, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		RunID: "run-up-1", PlanID: "plan-up", HubRepoID: upstreamRepo, State: hubstore.ReleaseRunRollingOut,
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{
		hubstore.ReleaseRunRollingOut,
		hubstore.ReleaseRunUpdatingFleet,
		hubstore.ReleaseRunRollingBack,
		hubstore.ReleaseRunNeedsHuman,
	} {
		run.State, run.UpdatedAt = state, now.Add(time.Minute)
		if err := st.UpdateReleaseRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-51/decide", testToken, `{"decision":"approve"}`); code != http.StatusConflict || body["error"] != "rollout-in-progress" {
			t.Fatalf("approve during upstream %s = %d %v, want 409 rollout-in-progress", state, code, body)
		}
		if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/52/merge", supTok, `{"headSha":"sha52"}`); code != http.StatusConflict || body["error"] != "rollout-in-progress" {
			t.Fatalf("direct renovate merge during upstream %s = %d %v, want 409 rollout-in-progress", state, code, body)
		}
	}
	if len(prs.merges()) != 0 {
		t.Fatalf("merges while held = %+v, want none", prs.merges())
	}

	// 4. Hand-filed renovate-fix beads auto-add gate:ready-pr and refuse gate:merged-pr.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok,
		`{"title":"fix renovate #51","labels":["no-spec","renovate-fix"]}`); code != http.StatusCreated {
		t.Fatalf("create renovate-fix bead = %d %v, want 201", code, body)
	} else {
		beadObj, _ := body["bead"].(map[string]any)
		rawLabels, _ := beadObj["labels"].([]any)
		var gotLabels []string
		for _, l := range rawLabels {
			if s, ok := l.(string); ok {
				gotLabels = append(gotLabels, s)
			}
		}
		if !slices.Contains(gotLabels, "gate:ready-pr") {
			t.Fatalf("hand-filed renovate-fix labels = %v, want gate:ready-pr added automatically", gotLabels)
		}
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok,
		`{"title":"bad renovate fix","labels":["no-spec","renovate-fix","gate:merged-pr"]}`); code != http.StatusBadRequest {
		t.Fatalf("create renovate-fix bead with gate:merged-pr = %d %v, want 400", code, body)
	}
	for _, variant := range []string{"Gate:ready-pr", " gate:ready-pr", "GATE:READY-PR"} {
		payload := fmt.Sprintf(`{"title":"fix renovate variant","labels":["no-spec","renovate-fix",%q]}`, variant)
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok, payload)
		if code != http.StatusCreated {
			t.Fatalf("create renovate-fix bead with %q = %d %v, want 201", variant, code, body)
		}
		beadObj, _ := body["bead"].(map[string]any)
		rawLabels, _ := beadObj["labels"].([]any)
		var gotLabels []string
		for _, l := range rawLabels {
			if s, ok := l.(string); ok {
				gotLabels = append(gotLabels, s)
			}
		}
		if !slices.Contains(gotLabels, "gate:ready-pr") {
			t.Fatalf("renovate-fix with %q labels = %v, want canonical gate:ready-pr added", variant, gotLabels)
		}
	}

	// Once the upstream run finishes, approving the pending card succeeds and merges.
	run.State, run.UpdatedAt = hubstore.ReleaseRunReleased, now.Add(2*time.Minute)
	if err := st.UpdateReleaseRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/ren-51/decide", testToken, `{"decision":"approve"}`); code != http.StatusOK || body["status"] != hubstore.ApprovalApproved {
		t.Fatalf("approve after rollout finished = %d %v, want 200 approved", code, body)
	}
	if len(prs.merges()) != 1 || prs.merges()[0].Number != 51 {
		t.Fatalf("merges after approval = %+v, want PR #51", prs.merges())
	}
}

type fakePullRequestsWithFiles struct {
	*fakePullRequests
	files    map[int][]string
	filesErr error
}

func (f *fakePullRequestsWithFiles) PRFiles(_ context.Context, _ hubstore.Repo, number int) ([]string, error) {
	if f.filesErr != nil {
		return nil, f.filesErr
	}
	return f.files[number], nil
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Renovate merge approvals and server-side execution
func TestSupervisorDirectMergeMajorRenovateFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	livePR := supervisorforge.PRSummary{
		Number: 61, Title: "chore(deps): update helm release ingress-nginx to v5",
		Body: "| ingress-nginx | `4.11.0` -> `5.0.0` | major |", HeadRef: "renovate/ingress-nginx-5.x",
		HeadSHA: "sha61", Author: "renovate[bot]",
		ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	}
	libPR := supervisorforge.PRSummary{
		Number: 62, Title: "chore(deps): update module github.com/spf13/cobra to v2",
		Body: "| github.com/spf13/cobra | `1.8.0` -> `2.0.0` | major |", HeadRef: "renovate/cobra-2.x",
		HeadSHA: "sha62", Author: "renovate[bot]",
		ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	}
	supTok := mint(t, st, "sup-direct", RoleSupervisor, actionRepo)

	// 1. Without PRFileLister, direct non-admin merge refuses every major (fail closed).
	noFilesPRs := &fakePullRequests{open: []supervisorforge.PRSummary{livePR, libPR}}
	_, baseNoFiles := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: noFilesPRs,
	})
	if code, body := apiJSON(t, http.MethodPost, baseNoFiles+actionRepoURL+"/prs/61/merge", supTok, `{"headSha":"sha61"}`); code != http.StatusConflict || body["error"] != "major-approval-required" {
		t.Fatalf("live-path major without file lister = %d %v, want 409 major-approval-required", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, baseNoFiles+actionRepoURL+"/prs/62/merge", supTok, `{"headSha":"sha62"}`); code != http.StatusConflict || body["error"] != "major-approval-required" {
		t.Fatalf("lib major without file lister = %d %v, want 409 major-approval-required", code, body)
	}

	// 2. With PRFileLister, live path is refused, unreadable files fail closed,
	// and a pure library manifest major in a non-deploying repo succeeds.
	withFiles := &fakePullRequestsWithFiles{
		fakePullRequests: &fakePullRequests{open: []supervisorforge.PRSummary{livePR, libPR}},
		files: map[int][]string{
			61: {"clusters/prod/ingress/helmrelease.yaml"},
			62: {"go.mod", "go.sum"},
		},
	}
	_, baseFiles := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: withFiles,
	})
	if code, body := apiJSON(t, http.MethodPost, baseFiles+actionRepoURL+"/prs/61/merge", supTok, `{"headSha":"sha61"}`); code != http.StatusConflict || body["error"] != "major-approval-required" {
		t.Fatalf("live-path major with file lister = %d %v, want 409 major-approval-required", code, body)
	}
	withFiles.filesErr = errors.New("forge 500")
	if code, body := apiJSON(t, http.MethodPost, baseFiles+actionRepoURL+"/prs/62/merge", supTok, `{"headSha":"sha62"}`); code != http.StatusConflict || body["error"] != "major-approval-required" {
		t.Fatalf("unreadable files major = %d %v, want 409 major-approval-required", code, body)
	}
	withFiles.filesErr = nil
	if code, body := apiJSON(t, http.MethodPost, baseFiles+actionRepoURL+"/prs/62/merge", supTok, `{"headSha":"sha62"}`); code != http.StatusOK {
		t.Fatalf("pure library major on non-deploying repo = %d %v, want 200", code, body)
	}
}

func TestDeployPreflightVaultMergeAndConflictMapping(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)

	dep := &fakeDeployer{}
	_, base := startServer(t, Options{
		AuthToken:         testToken,
		Store:             st,
		Deployer:          dep,
		DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
		RepoPreflightVault: func(repo hubstore.Repo) []hubdeploy.VaultPreflightSpec {
			return []hubdeploy.VaultPreflightSpec{{SecretID: "repo-declarative-secret"}}
		},
	})

	// 1. Repo-level declarative specs merge additively ahead of per-request specs.
	var gotReq hubdeploy.Request
	dep.fn = func(req hubdeploy.Request) (hubdeploy.Result, error) {
		gotReq = req
		return hubdeploy.Result{
			Adapter: req.Adapter,
			Preflight: []hubdeploy.VaultPreflightResult{
				{SecretID: "repo-declarative-secret", Verdict: hubdeploy.PreflightVerdictPresent, SecretExists: true},
				{SecretID: "req-extra-secret", Verdict: hubdeploy.PreflightVerdictPresent, SecretExists: true},
			},
		}, nil
	}
	code, okBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", testToken,
		`{"adapter":"prod","deploySha":"1234567","preflightVault":[{"secretId":"req-extra-secret","autoSeedMechanical":true}]}`)
	if code != http.StatusOK {
		t.Fatalf("deploy with preflight = %d %v, want 200", code, okBody)
	}
	if len(gotReq.PreflightVault) != 2 ||
		gotReq.PreflightVault[0].SecretID != "repo-declarative-secret" ||
		gotReq.PreflightVault[1].SecretID != "req-extra-secret" ||
		!gotReq.PreflightVault[1].AutoSeedMechanical {
		t.Fatalf("merged PreflightVault = %+v, want [repo-declarative-secret, req-extra-secret(autoSeed)]", gotReq.PreflightVault)
	}

	// 2. ErrVaultPreflightFailed maps to 409 vault-preflight-failed with preflight results and AuditDenied.
	dep.fn = func(req hubdeploy.Request) (hubdeploy.Result, error) {
		return hubdeploy.Result{}, &hubdeploy.VaultPreflightError{
			Results: []hubdeploy.VaultPreflightResult{
				{SecretID: "repo-declarative-secret", Verdict: "policy-denied", DeniedActor: "reader", Detail: "reader policy denies read"},
			},
		}
	}
	code, failBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", testToken,
		`{"adapter":"prod","deploySha":"1234567"}`)
	if code != http.StatusConflict || failBody["error"] != "vault-preflight-failed" {
		t.Fatalf("deploy preflight failed = %d %v, want 409 vault-preflight-failed", code, failBody)
	}
	pfList, ok := failBody["preflight"].([]any)
	if !ok || len(pfList) != 1 {
		t.Fatalf("preflight results = %v, want 1 item", failBody["preflight"])
	}
	first, _ := pfList[0].(map[string]any)
	if first["secretId"] != "repo-declarative-secret" || first["verdict"] != "policy-denied" {
		t.Fatalf("preflight[0] = %v, want secretId=repo-declarative-secret verdict=policy-denied", first)
	}
	rows := auditRows(t, base, testToken, "action="+actionDeploy+"&hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, actionDeploy, AuditDenied, RoleAdmin, "prod") {
		t.Fatalf("missing denied deploy.exec audit row in %v", rows)
	}

	// 3. Invalid per-request preflight spec is refused 400 before executing.
	code, badBody := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", testToken,
		`{"adapter":"prod","deploySha":"1234567","preflightVault":[{}]}`)
	if code != http.StatusBadRequest || badBody["error"] != "bad-request" {
		t.Fatalf("invalid preflightVault = %d %v, want 400 bad-request", code, badBody)
	}
}

func TestHandleDeployPostPreflightRecheck(t *testing.T) {
	newHarness := func(t *testing.T, onPreflight func(ctx context.Context, st *unreadableStore)) (
		string, string, string, *hubdeploy.FakeVault, *fakeBeadWriter, func() int,
	) {
		t.Helper()
		raw := openTestStore(t)
		seedRepo(t, raw)
		ust := &unreadableStore{Store: raw}
		vault := &hubdeploy.FakeVault{Token: "s.never-minted"}
		pf := &hubdeploy.FakeVaultPreflighter{
			Fn: func(pctx context.Context, _ string, specs []hubdeploy.VaultPreflightSpec) ([]hubdeploy.VaultPreflightResult, error) {
				if onPreflight != nil {
					onPreflight(pctx, ust)
				}
				res := make([]hubdeploy.VaultPreflightResult, len(specs))
				for i, s := range specs {
					res[i] = hubdeploy.VaultPreflightResult{SecretID: s.SecretID, Verdict: hubdeploy.PreflightVerdictPresent, SecretExists: true}
				}
				return res, nil
			},
		}
		marker := filepath.Join(t.TempDir(), "deploys")
		prog := filepath.Join(t.TempDir(), "deploy.sh")
		if err := os.WriteFile(prog, []byte("#!/bin/sh\necho shipped >> "+marker+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
			t.Fatal(err)
		}
		runs := func() int {
			b, _ := os.ReadFile(marker)
			return strings.Count(string(b), "shipped")
		}
		executor := &hubdeploy.Executor{
			Adapters: map[string]hubdeploy.DeployAdapterConfig{
				"prod": {
					Command:         []string{prog},
					RequireApproval: true,
					VaultPolicy:     "lotan-deploy",
					PreflightVault:  []hubdeploy.VaultPreflightSpec{{SecretID: "s1"}},
				},
			},
			Vault:          vault,
			VaultPreflight: pf,
		}

		writer := newFakeBeadWriter(beads.Bead("rp-recheck", "deploy", beads.WithLabels([]string{"deploy"})))
		_, base := startServer(t, Options{
			AuthToken:         testToken,
			Store:             ust,
			Deployer:          executor,
			DeployCommitCheck: func(context.Context, hubstore.Repo, string) error { return nil },
			BeadWriters:       func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		})
		sup := mint(t, ust, "sup", RoleSupervisor, actionRepo)
		// Activate a blanket grant before the deploy starts.
		code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/deploy-auth", testToken, `{"duration":"1h","note":"recheck test"}`)
		if code != http.StatusOK {
			t.Fatalf("put deploy-auth = %d %v", code, body)
		}
		grantID, _ := field(t, jsonOf(t, body), "grant", "grantId").(string)
		if grantID == "" {
			t.Fatalf("put deploy-auth missing grant.grantId: %v", body)
		}
		return base, sup, grantID, vault, writer, runs
	}

	assertNoExecutionOrAttestation := func(t *testing.T, vault *hubdeploy.FakeVault, writer *fakeBeadWriter, runs func() int) {
		t.Helper()
		if got := len(vault.Minted()); got != 0 {
			t.Fatalf("vault minted %d token(s), want 0", got)
		}
		if got := runs(); got != 0 {
			t.Fatalf("adapter ran %d time(s), want 0", got)
		}
		rec, _ := writer.Show("rp-recheck")
		if len(rec.Metadata) != 0 {
			t.Fatalf("blanket attestation written (%s), want none", rec.Metadata)
		}
		writer.mu.Lock()
		notes := slices.Clone(writer.notes["rp-recheck"])
		writer.mu.Unlock()
		if len(notes) != 0 {
			t.Fatalf("bead notes = %v, want none", notes)
		}
	}

	t.Run("unchanged live grant during preflight succeeds with 200, one run, and grantId in audit and attestation", func(t *testing.T) {
		base, sup, grantID, vault, writer, runs := newHarness(t, nil)
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusOK {
			t.Fatalf("deploy = %d %v, want 200", code, body)
		}
		if got := runs(); got != 1 {
			t.Fatalf("adapter ran %d time(s), want 1", got)
		}
		if got, rev := len(vault.Minted()), len(vault.Revoked()); got != 1 || rev != 1 {
			t.Fatalf("vault minted=%d revoked=%d, want 1/1", got, rev)
		}
		rows := auditRows(t, base, testToken, "action="+actionDeploy+"&hub_repo_id="+url.QueryEscape(actionRepo))
		if len(rows) != 1 {
			t.Fatalf("deploy.exec audit rows = %d, want 1 (%v)", len(rows), rows)
		}
		if rows[0]["outcome"] != AuditOK ||
			field(t, jsonOf(t, rows[0]), "detail", "decidedBy") != supervisorflows.DeployDecidedByBlanket ||
			field(t, jsonOf(t, rows[0]), "detail", "grantId") != grantID {
			t.Fatalf("audit row = %v, want outcome=ok decidedBy=blanket grantId=%s", rows[0], grantID)
		}
		rec, err := writer.Show("rp-recheck")
		if err != nil {
			t.Fatalf("Show(rp-recheck): %v", err)
		}
		if got := field(t, string(rec.Metadata), supervisorflows.DeployAttestationMetadataKey, "grant_id"); got != grantID {
			t.Fatalf("attestation metadata = %s, want grant_id=%s", rec.Metadata, grantID)
		}
		if got := field(t, string(rec.Metadata), supervisorflows.DeployAttestationMetadataKey, "decided_by"); got != supervisorflows.DeployDecidedByBlanket {
			t.Fatalf("attestation metadata = %s, want decided_by=%s", rec.Metadata, supervisorflows.DeployDecidedByBlanket)
		}
	})

	t.Run("deploy_hold set during preflight returns 409 deploy-hold with fresh reason", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(pctx context.Context, st *unreadableStore) {
			if err := st.UpsertReleaseTrain(pctx, hubstore.ReleaseTrain{
				HubRepoID: actionRepo, DeployHold: true, HoldReason: "incident during preflight", UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Errorf("UpsertReleaseTrain: %v", err)
			}
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusConflict || body["error"] != "deploy-hold" {
			t.Fatalf("deploy = %d %v, want 409 deploy-hold", code, body)
		}
		if msg, _ := body["message"].(string); !strings.Contains(msg, "incident during preflight") {
			t.Fatalf("message = %q, want fresh HoldReason", msg)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})

	t.Run("blanket grant revoked during preflight returns 409 approval-required with zero attestation", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(pctx context.Context, st *unreadableStore) {
			if _, _, err := st.RevokeDeployAuth(pctx, actionRepo, "admin", "revoked mid-preflight", time.Now().UTC()); err != nil {
				t.Errorf("RevokeDeployAuth: %v", err)
			}
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusConflict || body["error"] != "approval-required" {
			t.Fatalf("deploy = %d %v, want 409 approval-required", code, body)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
		rows := auditRows(t, base, testToken, "action="+actionDeploy+"&hub_repo_id="+url.QueryEscape(actionRepo))
		if len(rows) == 0 {
			t.Fatal("expected at least one deploy.exec audit row")
		}
		for _, r := range rows {
			if field(t, jsonOf(t, r), "detail", "decidedBy") == supervisorflows.DeployDecidedByBlanket {
				t.Fatalf("audit row still carries decidedBy=blanket after drop: %v", r)
			}
		}
	})

	t.Run("release_hold set during preflight drops blanket grant and returns 409 approval-required", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(pctx context.Context, st *unreadableStore) {
			if err := st.UpsertReleaseTrain(pctx, hubstore.ReleaseTrain{
				HubRepoID: actionRepo, ReleaseHold: true, HoldReason: "frozen mid-preflight", UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Errorf("UpsertReleaseTrain: %v", err)
			}
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusConflict || body["error"] != "approval-required" {
			t.Fatalf("deploy = %d %v, want 409 approval-required", code, body)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})

	t.Run("store read error during preflight fails closed with 500 without echoing DB error", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(_ context.Context, st *unreadableStore) {
			st.trains.Store(true)
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusInternalServerError || body["error"] != "internal" {
			t.Fatalf("deploy = %d %v, want 500 internal", code, body)
		}
		if msg, _ := body["message"].(string); strings.Contains(msg, errUnreadable.Error()) {
			t.Fatalf("500 response leaked DB error %q: %q", errUnreadable.Error(), msg)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})

	t.Run("owner read error during preflight fails closed with 503 without echoing DB error", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(_ context.Context, st *unreadableStore) {
			st.owner.Store(true)
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusServiceUnavailable || body["error"] != "unavailable" {
			t.Fatalf("deploy = %d %v, want 503 unavailable", code, body)
		}
		if msg, _ := body["message"].(string); strings.Contains(msg, errUnreadable.Error()) {
			t.Fatalf("503 response leaked DB error %q: %q", errUnreadable.Error(), msg)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})

	t.Run("grant read error during preflight fails closed with 500 without echoing DB error", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(_ context.Context, st *unreadableStore) {
			st.deployAuth.Store(true)
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusInternalServerError || body["error"] != "internal" {
			t.Fatalf("deploy = %d %v, want 500 internal", code, body)
		}
		if msg, _ := body["message"].(string); strings.Contains(msg, errUnreadable.Error()) {
			t.Fatalf("500 response leaked DB error %q: %q", errUnreadable.Error(), msg)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})

	t.Run("admin taking release ownership during preflight stops non-admin deploy with 409", func(t *testing.T) {
		base, sup, _, vault, writer, runs := newHarness(t, func(pctx context.Context, st *unreadableStore) {
			if _, err := st.SetReleaseOwner(pctx, hubstore.ReleaseOwnerUpdate{
				HubRepoID: actionRepo, OwnerRole: RoleAdmin, OwnerName: "alice", Note: "taking over",
				Now: time.Now().UTC(),
			}); err != nil {
				t.Errorf("SetReleaseOwner: %v", err)
			}
		})
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", sup,
			`{"adapter":"prod","beadId":"rp-recheck","deploySha":"1234567","changedFiles":["svc/main.go"]}`)
		if code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
			t.Fatalf("deploy = %d %v, want 409 %s", code, body, codeReleaseOwnedByOther)
		}
		assertNoExecutionOrAttestation(t, vault, writer, runs)
	})
}

type deployElevTestBroker struct {
	minted atomic.Int32
}

func (b *deployElevTestBroker) PolicyFor(_, workflow string) string {
	if workflow == events.WorkflowDeploy {
		return "deploy-policy"
	}
	return "worker-policy"
}

func (b *deployElevTestBroker) Endpoint() (string, string) {
	return "https://vault.test", "ns"
}

func (b *deployElevTestBroker) MintForLease(_ context.Context, _, hubRepoID, workflow string) (*hubvault.LeaseToken, error) {
	n := b.minted.Add(1)
	now := time.Now().UTC()
	return &hubvault.LeaseToken{
		Token:     fmt.Sprintf("tok-%d", n),
		Accessor:  fmt.Sprintf("acc-%d", n),
		Policy:    b.PolicyFor(hubRepoID, workflow),
		Address:   "https://vault.test",
		Namespace: "ns",
		MintedAt:  now,
		ExpiresAt: now.Add(time.Hour),
	}, nil
}

func (b *deployElevTestBroker) RevokeAccessor(context.Context, string) error { return nil }

func TestApprovalDecideTriggersDeployVaultElevation(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: actionRepo, DoltHost: "dolt", DoltDatabase: "db"}); err != nil {
		t.Fatal(err)
	}

	tracker := beads.NewFake()
	tracker.ReadyBeads = []beads.Record{beads.Bead("b-deploy", "deploy work", beads.WithLabels([]string{"deploy"}))}
	broker := &deployElevTestBroker{}
	disp, err := hubdispatch.New(hubdispatch.Options{
		Store:       st,
		Trackers:    func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Repos:       hubdispatch.DefaultReposConfig(),
		VaultBroker: broker,
	})
	if err != nil {
		t.Fatalf("hubdispatch.New: %v", err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: actionRepo, BeadID: "b-deploy", Kind: "bead", SetAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	msgs := make(chan *hubpb.ConnectResponse, 8)
	disp.Attach(hubdispatch.Worker{
		ClientID: "w1", SessionID: "s1", HubRepoID: actionRepo,
		Capabilities: &hubpb.WorkerCapabilities{Os: "linux", MaxSlots: 2},
		Send: func(r *hubpb.ConnectResponse) error {
			msgs <- r
			return nil
		},
	})
	disp.Capacity(ctx, "w1", "s1", &hubpb.WorkerCapacity{FreeSlots: 1})
	if err := disp.Tick(ctx); err != nil {
		t.Fatalf("disp.Tick: %v", err)
	}
	first := <-msgs
	dl := first.GetDispatchLease()
	if dl == nil || dl.GetWorkflow() != events.WorkflowDeploy || dl.GetVaultToken().GetToken() != "tok-1" {
		t.Fatalf("initial dispatch = %v, want deploy lease with tok-1", first)
	}
	disp.LeaseAck(ctx, "w1", "s1", &hubpb.LeaseAck{
		LeaseId: dl.GetLeaseId(), FencingToken: dl.GetFencingToken(), Accepted: true,
	})

	srv, base := startServer(t, Options{
		AuthToken:         testToken,
		Store:             st,
		Dispatcher:        disp,
		DeployCommitCheck: onDefaultBranch,
	})

	putCard := func(id, kind, target, details string) {
		t.Helper()
		if _, err := st.PutApproval(ctx, hubstore.Approval{
			ApprovalID: id, HubRepoID: actionRepo, Kind: kind,
			TargetRef: target, Summary: id, DetailsJSON: details, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("PutApproval(%s): %v", id, err)
		}
	}

	// 1. Rejecting a deploy card does not elevate.
	putCard("c-reject", approvalKindDeploy, "b-deploy", `{"bead":"b-deploy","commit":"abc1234"}`)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/c-reject/decide", testToken, `{"decision":"reject","note":"no"}`); code != http.StatusOK {
		t.Fatalf("reject = %d %v, want 200", code, body)
	}
	srv.waitElevations()
	if len(msgs) != 0 {
		t.Fatalf("reject unexpectedly pushed %v", <-msgs)
	}

	// 2. Approving a deploy card without DetailsJSON.bead does not elevate.
	putCard("c-nobead", approvalKindDeploy, "b-deploy", `{"adapter":"prod","commit":"abc1234"}`)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/c-nobead/decide", testToken, `{"decision":"approve","note":"ok"}`); code != http.StatusOK {
		t.Fatalf("approve adapter card = %d %v, want 200", code, body)
	}
	srv.waitElevations()
	if len(msgs) != 0 {
		t.Fatalf("adapter-only card unexpectedly pushed %v", <-msgs)
	}

	// 3. Approving a non-deploy card does not elevate.
	putCard("c-nondeploy", approvalKindReleaseTrain, "b-deploy", `{"bead":"b-deploy"}`)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/c-nondeploy/decide", testToken, `{"decision":"approve","note":"open"}`); code != http.StatusOK {
		t.Fatalf("approve non-deploy card = %d %v, want 200", code, body)
	}
	srv.waitElevations()
	if len(msgs) != 0 {
		t.Fatalf("non-deploy card unexpectedly pushed %v", <-msgs)
	}

	// 4. Approving a deploy card with DetailsJSON.bead triggers async elevation.
	putCard("c-approve", approvalKindDeploy, "b-deploy", `{"bead":"b-deploy","commit":"abc1234"}`)
	if code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/c-approve/decide", testToken, `{"decision":"approve","note":"ship"}`); code != http.StatusOK {
		t.Fatalf("approve deploy card = %d %v, want 200", code, body)
	}
	srv.waitElevations()
	select {
	case msg := <-msgs:
		ren := msg.GetLeaseRenewed()
		if ren == nil || !ren.GetValid() || ren.GetVaultToken().GetToken() != "tok-2" {
			t.Fatalf("elevation message = %v, want valid LeaseRenewed with tok-2", msg)
		}
	default:
		t.Fatal("expected unsolicited LeaseRenewed with elevated deploy token")
	}
	if v, err := st.GetVaultLease(ctx, dl.GetLeaseId()); err != nil || v.PolicyName != "deploy-policy" {
		t.Fatalf("stored vault lease = %+v, %v; want deploy-policy", v, err)
	}
}
