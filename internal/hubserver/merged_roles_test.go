package hubserver

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
)

// The tests in this file pin the route x role matrix that results from
// merging main's defect, webhook and deploy-commit checks with the epic's
// supervisor identities and release ownership: no route is open to a role
// neither side allowed, and no identity deploys without a default-branch
// commit.

const (
	mergedAlertSecret  = "wh-merged-alert-0123456789abcdef0123456789abcdef"
	mergedDefectSecret = "wh-merged-defect-fedcba9876543210fedcba9876543210"
	// mergedGoodSHA is the only commit the hub's commit check finds on the
	// default branch; mergedEpicSHA is a valid commit that is not on it.
	mergedGoodSHA = "abc1234"
	mergedEpicSHA = "2222222222222222222222222222222222222222"
)

// mergedIdentity is one caller in the matrix, by the request headers it sends.
type mergedIdentity struct {
	name string
	hdr  map[string]string
}

type mergedHub struct {
	base     string
	st       hubstore.Store
	writer   *fakeBeadWriter
	backend  *fakeDefectsBackend
	deployer *fakeDeployer
	alerts   *fakeAlertWebhookHandler
	defects  *fakeDefectWebhooks

	admin, adminAsSupervisor, owner, sup, supOther, worker, alertSecret, defectSecret, none mergedIdentity
}

func bearerIdentity(name, tok string) mergedIdentity {
	return mergedIdentity{name: name, hdr: map[string]string{"Authorization": "Bearer " + tok}}
}

// startMergedHub starts a hub wired with every merged surface: the defects
// flow, both push-webhook routes, a deployer behind the default-branch commit
// check, and a bead writer holding epic e1.
func startMergedHub(t *testing.T) *mergedHub {
	t.Helper()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	epic := beads.Bead("e1", "Epic one")
	epic.IssueType = "epic"
	h := &mergedHub{
		st:       st,
		writer:   newFakeBeadWriter(epic),
		backend:  &fakeDefectsBackend{status: DefectsStatus{StormPaused: true, MaxOpenDefects: 5}},
		deployer: &fakeDeployer{},
		alerts:   newFakeAlertWebhookHandler(map[string]string{"grafana": mergedAlertSecret}, map[string][]string{"grafana": {actionRepo}}),
		defects:  newFakeDefectWebhooks(st),
	}
	h.defects.add("sentry-prod", mergedDefectSecret, defects.SourceSentry, actionRepo)
	_, h.base = startServer(t, Options{
		AuthToken:      testToken,
		Store:          st,
		BeadWriters:    func(hubstore.Repo) (BeadWriter, error) { return h.writer, nil },
		Defects:        h.backend,
		AlertWebhooks:  h.alerts,
		DefectWebhooks: h.defects,
		Deployer:       h.deployer,
		DeployCommitCheck: func(_ context.Context, _ hubstore.Repo, commit string) error {
			if commitSHAsMatch(commit, mergedGoodSHA) {
				return nil
			}
			return hubdeploy.ErrCommitNotOnDefaultBranch
		},
	})
	h.admin = bearerIdentity("admin token file", testToken)
	h.adminAsSupervisor = mergedIdentity{name: "supervisor runtime on the admin token", hdr: map[string]string{
		"Authorization": "Bearer " + testToken, HeaderLotanActor: "supervisor/sup-fallback",
	}}
	h.owner = bearerIdentity("named admin aaron", mint(t, st, "aaron", RoleAdmin))
	h.sup = bearerIdentity("in-scope supervisor", mint(t, st, "sup", RoleSupervisor, actionRepo))
	h.supOther = bearerIdentity("out-of-scope supervisor", mint(t, st, "sup-other", RoleSupervisor, "org/other"))
	h.worker = bearerIdentity("worker", mint(t, st, "w1", hubstore.RoleWorker, actionRepo))
	h.alertSecret = bearerIdentity("alert webhook secret", mergedAlertSecret)
	h.defectSecret = bearerIdentity("defect webhook secret", mergedDefectSecret)
	h.none = mergedIdentity{name: "no credential", hdr: map[string]string{}}
	return h
}

func (h *mergedHub) call(t *testing.T, id mergedIdentity, method, path, body string) (int, map[string]any) {
	t.Helper()
	hdr := map[string]string{"Content-Type": "application/json"}
	for k, v := range id.hdr {
		hdr[k] = v
	}
	return apiJSONWithHeaders(t, method, h.base+path, body, hdr)
}

func (h *mergedHub) pendingDeployCard(t *testing.T, target string) string {
	t.Helper()
	a, err := h.st.PutApproval(context.Background(), hubstore.Approval{
		HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: target, Summary: "Deploy " + target,
		DetailsJSON: `{"adapter":"prod","commit":"` + mergedGoodSHA + `"}`, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.ApprovalID
}

func TestMergedHumanOnlyRoutesStayAdminOnlyForEveryOtherIdentity(t *testing.T) {
	h := startMergedHub(t)
	waiveBody := `{"headSha":"1111111111111111111111111111111111111111","reason":"accepted by hand"}`
	card := h.pendingDeployCard(t, "b-denied")

	routes := []struct {
		name, method, path, body string
		// allowed runs once per admin identity and returns the path it posts
		// to, so each admin decides its own approval card.
		allowedPath func(t *testing.T) string
		wantOK      int
	}{
		{name: "defect resume", method: http.MethodPost, path: defectsURL("defects", "resume"), wantOK: http.StatusOK},
		{name: "acceptance waiver", method: http.MethodPost, path: actionRepoURL + "/epics/e1/acceptance/waive", body: waiveBody, wantOK: http.StatusOK},
		{name: "release-owner take", method: http.MethodPut, path: actionRepoURL + "/release-owner", body: `{"note":"by hand"}`, wantOK: http.StatusOK},
		{name: "release-owner return", method: http.MethodDelete, path: actionRepoURL + "/release-owner", wantOK: http.StatusOK},
		{
			name: "deploy approval decide", method: http.MethodPost, path: "/api/v1/approvals/" + card + "/decide",
			body: `{"decision":"reject","note":"not now"}`, wantOK: http.StatusOK,
			allowedPath: func(t *testing.T) string {
				return "/api/v1/approvals/" + h.pendingDeployCard(t, "b-"+t.Name()) + "/decide"
			},
		},
	}
	denied := []struct {
		id   mergedIdentity
		want int
	}{
		{h.sup, http.StatusForbidden},
		{h.supOther, http.StatusForbidden},
		{h.worker, http.StatusForbidden},
		{h.alertSecret, http.StatusUnauthorized},
		{h.defectSecret, http.StatusUnauthorized},
		{h.none, http.StatusUnauthorized},
	}

	for _, rt := range routes {
		for _, d := range denied {
			if code, body := h.call(t, d.id, rt.method, rt.path, rt.body); code != d.want {
				t.Fatalf("%s as %s = %d %v, want %d", rt.name, d.id.name, code, body, d.want)
			}
		}
	}

	// Nothing the refused callers asked for happened.
	if got := h.backend.resumes(); len(got) != 0 {
		t.Fatalf("refused callers resumed the defects flow: %v", got)
	}
	if code, body := h.call(t, h.sup, http.MethodGet, actionRepoURL+"/release-owner", ""); code != http.StatusOK || body["ownerRole"] != RoleSupervisor {
		t.Fatalf("release owner after refused takes = %d %v, want the supervisor default", code, body)
	}
	if a, err := h.st.GetApproval(context.Background(), card); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("deploy card after refused decides = %+v, %v; want pending", a, err)
	}
	if rec, _ := h.writer.Show("e1"); strings.Contains(string(rec.Metadata), acceptance.MetadataKey) {
		t.Fatalf("refused waivers wrote acceptance metadata: %s", rec.Metadata)
	}

	// Supervisor and worker refusals are audited against a named actor.
	rows := auditRows(t, h.base, testToken, "action=api.request")
	for _, rt := range routes {
		target := rt.method + " " + rt.path
		for _, role := range []string{RoleSupervisor, RoleWorker} {
			found := false
			for _, r := range rows {
				if r["target"] == target && r["outcome"] == AuditDenied && r["actorRole"] == role && r["actorName"] != "" {
					found = true
				}
			}
			if !found {
				t.Fatalf("no denied api.request audit row by a named %s for %q: %v", role, target, rows)
			}
		}
	}

	// Both admin identities, including the supervisor runtime on an admin
	// token, are admitted.
	for _, rt := range routes {
		for _, id := range []mergedIdentity{h.admin, h.adminAsSupervisor} {
			path := rt.path
			if rt.allowedPath != nil {
				path = rt.allowedPath(t)
			}
			if code, body := h.call(t, id, rt.method, path, rt.body); code != rt.wantOK {
				t.Fatalf("%s as %s = %d %v, want %d", rt.name, id.name, code, body, rt.wantOK)
			}
		}
	}
	if got := h.backend.resumes(); len(got) != 2 {
		t.Fatalf("admin resumes reached the defects flow %d times, want 2", len(got))
	}
}

func TestMergedDeployRequiresADefaultBranchCommitForEveryIdentity(t *testing.T) {
	ctx := context.Background()
	h := startMergedHub(t)
	deploy := func(id mergedIdentity, target, sha string) (int, map[string]any) {
		body := `{"adapter":"prod","beadId":"` + target + `"}`
		if sha != "" {
			body = `{"adapter":"prod","beadId":"` + target + `","deploySha":"` + sha + `"}`
		}
		return h.call(t, id, http.MethodPost, actionRepoURL+"/deploy", body)
	}
	refuseCommit := func(phase string, ids ...mergedIdentity) {
		t.Helper()
		for _, id := range ids {
			for _, sha := range []string{"", mergedEpicSHA} {
				code, body := deploy(id, "b-"+phase, sha)
				if code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" {
					t.Fatalf("%s: deploy as %s with commit %q = %d %v, want 409 commit-not-on-default-branch", phase, id.name, sha, code, body)
				}
			}
		}
	}
	allowed := []mergedIdentity{h.admin, h.adminAsSupervisor, h.owner, h.sup}

	// No release owner: every admitted identity still needs a default-branch commit.
	refuseCommit("unowned", allowed...)
	for _, d := range []struct {
		id   mergedIdentity
		want int
	}{
		{h.supOther, http.StatusForbidden},
		{h.worker, http.StatusForbidden},
		{h.alertSecret, http.StatusUnauthorized},
		{h.defectSecret, http.StatusUnauthorized},
		{h.none, http.StatusUnauthorized},
	} {
		if code, body := deploy(d.id, "b-outsider", mergedGoodSHA); code != d.want {
			t.Fatalf("deploy as %s = %d %v, want %d", d.id.name, code, body, d.want)
		}
	}
	if n := h.deployer.count(); n != 0 {
		t.Fatalf("deployer ran %d time(s) for refused deploys, want 0", n)
	}
	if cards, err := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: actionRepo, Kind: approvalKindDeploy}); err != nil || len(cards) != 0 {
		t.Fatalf("refused deploys opened cards = %v, %v; want none", cards, err)
	}
	rows := auditRows(t, h.base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action="+actionDeploy)
	for _, role := range []string{RoleAdmin, RoleSupervisor} {
		found := false
		for _, r := range rows {
			if r["outcome"] == AuditDenied && r["actorRole"] == role && r["target"] == "b-unowned" && r["actorName"] != "" {
				found = true
			}
		}
		if !found {
			t.Fatalf("no denied deploy audit row by a named %s: %v", role, rows)
		}
	}

	// An admin owns the release: the supervisor is refused by the owner gate,
	// and no admin, owner included, deploys without a default-branch commit.
	if code, body := h.call(t, h.owner, http.MethodPut, actionRepoURL+"/release-owner", `{"note":"by hand"}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}
	for _, sha := range []string{"", mergedGoodSHA} {
		if code, body := deploy(h.sup, "b-owned", sha); code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
			t.Fatalf("supervisor deploy with commit %q under an admin owner = %d %v, want 409 %s", sha, code, body, codeReleaseOwnedByOther)
		}
	}
	refuseCommit("owned", h.admin, h.adminAsSupervisor, h.owner)
	if n := h.deployer.count(); n != 0 {
		t.Fatalf("deployer ran %d time(s) for refused deploys, want 0", n)
	}

	// With a default-branch commit the owner deploys and a non-owner admin is
	// warned.
	if code, body := deploy(h.owner, "b-ship", mergedGoodSHA); code != http.StatusOK || body["warnings"] != nil {
		t.Fatalf("owner deploy = %d %v, want 200 without warnings", code, body)
	}
	if code, body := deploy(h.admin, "b-ship", mergedGoodSHA); code != http.StatusOK || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("non-owner admin deploy = %d %v, want 200 warning release-owned-by:aaron", code, body)
	}
	if n := h.deployer.count(); n != 2 {
		t.Fatalf("deployer ran %d time(s), want 2", n)
	}
}

func TestMergedWebhookSecretsAuthenticateOnlyTheirOwnRouteAndSource(t *testing.T) {
	h := startMergedHub(t)
	alertRoute, defectRoute := "/api/v1/alerts/webhook/grafana", "/api/v1/defects/ingest/sentry-prod"

	// Each secret opens its own route and source.
	if code, body := h.call(t, h.alertSecret, http.MethodPost, alertRoute, sampleGrafanaFiring); code != http.StatusOK {
		t.Fatalf("alert secret on its route = %d %v, want 200", code, body)
	}
	if code, body := h.call(t, h.defectSecret, http.MethodPost, defectRoute, sentryDelivery); code != http.StatusOK {
		t.Fatalf("defect secret on its route = %d %v, want 200", code, body)
	}
	alertsBefore := len(h.alerts.recorded())
	ingestsBefore := countAuditOK(auditRows(t, h.base, testToken, "action=defect.ingest"))

	card := h.pendingDeployCard(t, "b-webhook")
	elsewhere := []struct{ method, path, body string }{
		{http.MethodPost, defectRoute, sentryDelivery},
		{http.MethodPost, alertRoute, sampleGrafanaFiring},
		{http.MethodPost, "/api/v1/alerts/webhook/sentry-prod", sampleGrafanaFiring},
		{http.MethodPost, "/api/v1/defects/ingest/grafana", sentryDelivery},
		{http.MethodGet, "/api/v1/repos", ""},
		{http.MethodGet, defectsURL("defects"), ""},
		{http.MethodPost, defectsURL("defects", "resume"), ""},
		{http.MethodGet, actionRepoURL + "/release-owner", ""},
		{http.MethodPut, actionRepoURL + "/release-owner", `{}`},
		{http.MethodPost, actionRepoURL + "/deploy", `{"adapter":"prod","deploySha":"` + mergedGoodSHA + `"}`},
		{http.MethodPost, "/api/v1/approvals/" + card + "/decide", `{"decision":"approve"}`},
		{http.MethodPost, actionRepoURL + "/epics/e1/acceptance/waive", `{"headSha":"1111111111111111111111111111111111111111","reason":"x"}`},
	}
	for _, sec := range []struct {
		id        mergedIdentity
		ownMethod string
		ownPath   string
	}{
		{h.alertSecret, http.MethodPost, alertRoute},
		{h.defectSecret, http.MethodPost, defectRoute},
	} {
		for _, r := range elsewhere {
			if r.method == sec.ownMethod && r.path == sec.ownPath {
				continue
			}
			if code, body := h.call(t, sec.id, r.method, r.path, r.body); code != http.StatusUnauthorized {
				t.Fatalf("%s on %s %s = %d %v, want 401", sec.id.name, r.method, r.path, code, body)
			}
		}
		ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", sec.id.hdr["Authorization"]))
		if _, err := dial(t, h.base).Register(ctx, registerRequest("tevel")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("gRPC Register with the %s = %v, want Unauthenticated", sec.id.name, err)
		}
	}

	// The refused deliveries reached neither ingest backend nor any action.
	if got := len(h.alerts.recorded()); got != alertsBefore {
		t.Fatalf("alert deliveries = %d after cross-route posts, want %d", got, alertsBefore)
	}
	if got := countAuditOK(auditRows(t, h.base, testToken, "action=defect.ingest")); got != ingestsBefore {
		t.Fatalf("defect.ingest ok rows = %d after cross-route posts, want %d", got, ingestsBefore)
	}
	if len(h.backend.resumes()) != 0 || h.deployer.count() != 0 {
		t.Fatalf("webhook secrets reached actions: resumes=%v deploys=%d", h.backend.resumes(), h.deployer.count())
	}
	if a, err := h.st.GetApproval(context.Background(), card); err != nil || a.Status != hubstore.ApprovalPending {
		t.Fatalf("deploy card after webhook-secret decide = %+v, %v; want pending", a, err)
	}
}

// countAuditOK counts the ok rows in rows.
func countAuditOK(rows []map[string]any) int {
	ok := 0
	for _, r := range rows {
		if r["outcome"] == AuditOK {
			ok++
		}
	}
	return ok
}
