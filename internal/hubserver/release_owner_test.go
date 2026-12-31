package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func apiJSONWithHeaders(t *testing.T, method, rawURL, body string, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Every audited action names its actor
func TestActorNamesReservedAndDeclaredActor(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	writer := newFakeBeadWriter()
	_, base := startServer(t, Options{
		AuthToken:   testToken,
		Store:       st,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})

	// POST /api/v1/tokens (via MintToken) and LoadAuthConfig refuse the reserved built-in and hub actor names.
	for _, reserved := range []string{
		ActorAdminTokenFile, ActorDashboard, ActorInsecureNoAuth, ActorUnauthenticated,
		ActorHubServer, ActorHubSupervisor, ActorHubCloseout, ActorHubServerReconcile,
		"Dashboard", "Unauthenticated", "Lotan-Server", "HubSupervisor",
	} {
		code, _ := apiJSON(t, http.MethodPost, base+"/api/v1/tokens", testToken, `{"name":"`+reserved+`","role":"admin"}`)
		if code != http.StatusBadRequest {
			t.Fatalf("POST /tokens %q = %d, want 400", reserved, code)
		}
		cfgPath := filepath.Join(t.TempDir(), "auth.toml")
		cfg := "[[workers]]\nname = \"" + reserved + "\"\nrepos = [\"*\"]\ntoken_hash = \"" + strings.Repeat("a", 64) + "\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadAuthConfig(cfgPath, nil); err == nil {
			t.Fatalf("LoadAuthConfig(%q) succeeded, want error", reserved)
		}
	}

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	supTok := mint(t, st, "sup-arinn-desktop", RoleSupervisor, actionRepo)

	// Dashboard session cookie.
	sessResp := doReq(t, http.DefaultClient, http.MethodPost, base+"/api/v1/auth/session", `{"token":"`+testToken+`"}`, nil)
	if sessResp.StatusCode != http.StatusNoContent || len(sessResp.Cookies()) == 0 {
		t.Fatalf("session login = %d", sessResp.StatusCode)
	}
	cookieHdr := sessResp.Cookies()[0].Name + "=" + sessResp.Cookies()[0].Value

	// 1. Named supervisor token.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok, `{"title":"from sup"}`); code != http.StatusCreated {
		t.Fatalf("sup bead create = %d %v", code, body)
	}
	// 2. Named admin token.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", aaronTok, `{"title":"from aaron"}`); code != http.StatusCreated {
		t.Fatalf("aaron bead create = %d %v", code, body)
	}
	// 3. Admin token file with valid X-Lotan-Actor hint.
	if code, body := apiJSONWithHeaders(t, http.MethodPost, base+actionRepoURL+"/beads", `{"title":"from admin file"}`, map[string]string{
		"Authorization":  "Bearer " + testToken,
		HeaderLotanActor: "supervisor/sup-1",
	}); code != http.StatusCreated {
		t.Fatalf("admin file bead create = %d %v", code, body)
	}
	// 4. Dashboard session cookie with invalid X-Lotan-Actor (must be dropped).
	if code, body := apiJSONWithHeaders(t, http.MethodPost, base+actionRepoURL+"/beads", `{"title":"from dashboard"}`, map[string]string{
		"Cookie":         cookieHdr,
		"Origin":         base, // a cookie-authenticated change is same-origin
		HeaderLotanActor: "INVALID/bad space",
	}); code != http.StatusCreated {
		t.Fatalf("dashboard bead create = %d %v", code, body)
	}

	rows := auditRows(t, base, testToken, "action=bead.create")
	if len(rows) < 4 {
		t.Fatalf("audit rows = %d, want >= 4", len(rows))
	}
	byTitle := map[string]map[string]any{}
	for _, row := range rows {
		detail, _ := row["detail"].(map[string]any)
		if title, ok := detail["title"].(string); ok {
			byTitle[title] = row
		}
	}
	if r := byTitle["from sup"]; r["actorName"] != "sup-arinn-desktop" || r["actorRole"] != RoleSupervisor || r["actorTokenId"] == "" {
		t.Fatalf("sup audit row = %v", r)
	}
	if r := byTitle["from aaron"]; r["actorName"] != "aaron" || r["actorRole"] != RoleAdmin || r["actorTokenId"] == "" {
		t.Fatalf("aaron audit row = %v", r)
	}
	if r := byTitle["from admin file"]; r["actorName"] != ActorAdminTokenFile || r["actorRole"] != RoleAdmin {
		t.Fatalf("admin-file audit row = %v", r)
	} else if d, _ := r["detail"].(map[string]any); d["declaredActor"] != "supervisor/sup-1" {
		t.Fatalf("admin-file declaredActor = %v, want supervisor/sup-1", d["declaredActor"])
	}
	if r := byTitle["from dashboard"]; r["actorName"] != ActorDashboard || r["actorRole"] != RoleAdmin {
		t.Fatalf("dashboard audit row = %v", r)
	} else if d, _ := r["detail"].(map[string]any); d["declaredActor"] != nil {
		t.Fatalf("invalid X-Lotan-Actor should be dropped, got %v", d["declaredActor"])
	}

	// --insecure-no-auth records ActorInsecureNoAuth.
	stNoAuth := openTestStore(t)
	seedRepo(t, stNoAuth)
	_, noAuthBase := startServer(t, Options{
		AllowUnauthenticated: true,
		Store:                stNoAuth,
		BeadWriters:          func(hubstore.Repo) (BeadWriter, error) { return newFakeBeadWriter(), nil },
	})
	if code, body := apiJSON(t, http.MethodPost, noAuthBase+actionRepoURL+"/beads", "", `{"title":"no auth"}`); code != http.StatusCreated {
		t.Fatalf("insecure-no-auth bead create = %d %v", code, body)
	}
	noAuthRows := auditRows(t, noAuthBase, "", "action=bead.create")
	if len(noAuthRows) != 1 || noAuthRows[0]["actorName"] != ActorInsecureNoAuth {
		t.Fatalf("insecure-no-auth audit rows = %v", noAuthRows)
	}
}

func TestSupervisorInfoCredentialRole(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st})
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)

	hubSup, closeSup, err := dialAs(base, supTok)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSup()
	_ = newFakeSupervisor(t, srv, hubSup, &hubpb.SupervisorHello{SupervisorId: "sup-scoped", Host: "box-a"}, ackAll)

	hubAdmin, closeAdmin, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAdmin()
	_ = newFakeSupervisor(t, srv, hubAdmin, &hubpb.SupervisorHello{SupervisorId: "sup-admin", Host: "box-b"}, ackAll)

	code, body := apiJSON(t, http.MethodGet, base+"/api/v1/supervisors", testToken, "")
	if code != http.StatusOK {
		t.Fatalf("GET /supervisors = %d %v", code, body)
	}
	raw, _ := body["supervisors"].([]any)
	roles := map[string]string{}
	for _, item := range raw {
		m, _ := item.(map[string]any)
		id, _ := m["supervisorId"].(string)
		role, _ := m["credentialRole"].(string)
		roles[id] = role
	}
	if roles["sup-scoped"] != RoleSupervisor || roles["sup-admin"] != RoleAdmin {
		t.Fatalf("credential roles = %v, want sup-scoped=supervisor sup-admin=admin", roles)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One recorded release owner per repository
func TestReleaseOwnerRoutesAuthGenerationsAndWake(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: "other/repo", RepoName: "other/repo"}); err != nil {
		t.Fatal(err)
	}
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)

	hubSup, closeSup, err := dialAs(base, supTok)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSup()
	sup := newFakeSupervisor(t, srv, hubSup, &hubpb.SupervisorHello{SupervisorId: "sup-1", Host: "box"}, ackAll)

	// Default owner is supervisor; readable by admin and scoped supervisor.
	for _, tok := range []string{aaronTok, supTok} {
		code, body := apiJSON(t, http.MethodGet, base+actionRepoURL+"/release-owner", tok, "")
		if code != http.StatusOK || body["schema"] != hubstore.ReleaseOwnerSchema || body["ownerRole"] != RoleSupervisor || body["generation"] != float64(0) {
			t.Fatalf("GET default release-owner = %d %v", code, body)
		}
	}
	// Out-of-scope repo is 403 for scoped supervisor.
	otherURL := "/api/v1/repos/" + url.PathEscape("other/repo") + "/release-owner"
	if code, _ := apiJSON(t, http.MethodGet, base+otherURL, supTok, ""); code != http.StatusForbidden {
		t.Fatalf("GET out-of-scope release-owner = %d, want 403", code)
	}
	// Supervisor cannot PUT or DELETE; both are 403 and audited denied.
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		if code, _ := apiJSON(t, method, base+actionRepoURL+"/release-owner", supTok, `{}`); code != http.StatusForbidden {
			t.Fatalf("%s release-owner as supervisor = %d, want 403", method, code)
		}
	}
	apiRows := auditRows(t, base, testToken, "action=api.request")
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		wantTarget := method + " " + actionRepoURL + "/release-owner"
		if !hasAudit(apiRows, "api.request", AuditDenied, RoleSupervisor, wantTarget) {
			t.Fatalf("expected denied api.request audit row for %q: %v", wantTarget, apiRows)
		}
	}

	expectWake := func(label string) {
		t.Helper()
		select {
		case cmd := <-sup.commands:
			w := cmd.GetWake()
			if w == nil || w.GetKind() != WakeKindReleaseOwnerChanged || w.GetHubRepoId() != actionRepo {
				t.Fatalf("wake on %s = %v", label, w)
			}
			var details map[string]any
			if err := json.Unmarshal([]byte(w.GetDetailsJson()), &details); err != nil {
				t.Fatalf("wake %s details json %q: %v", label, w.GetDetailsJson(), err)
			}
			if details["severity"] != string(supervisorflows.WakeActionable) {
				t.Fatalf("wake %s severity = %v, want %s", label, details["severity"], supervisorflows.WakeActionable)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for release-owner-changed wake on %s", label)
		}
	}

	// Admin takes over.
	code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok,
		`{"prs":[510],"epics":["lotan-lgw5"],"note":"0.17.0 by hand","expectedGeneration":0}`)
	if code != http.StatusOK || body["ownerName"] != "aaron" || body["ownerRole"] != RoleAdmin || body["generation"] != float64(1) {
		t.Fatalf("PUT take = %d %v", code, body)
	}
	expectWake("take")

	// Stale expectedGeneration -> 409 owner-changed.
	code, body = apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok,
		`{"prs":[511],"expectedGeneration":0}`)
	if code != http.StatusConflict || body["error"] != codeOwnerChanged {
		t.Fatalf("stale PUT = %d %v, want 409 owner-changed", code, body)
	}
	// Matching expectedGeneration -> 200 generation 2.
	code, body = apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok,
		`{"prs":[510,511],"epics":["lotan-lgw5"],"expectedGeneration":1}`)
	if code != http.StatusOK || body["generation"] != float64(2) {
		t.Fatalf("matching PUT = %d %v, want 200 gen 2", code, body)
	}
	expectWake("update")

	// Admin returns ownership to supervisor.
	code, body = apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, "")
	if code != http.StatusOK || body["ownerRole"] != RoleSupervisor || body["generation"] != float64(0) {
		t.Fatalf("DELETE return = %d %v", code, body)
	}
	expectWake("return")

	rows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	if !hasAudit(rows, actionReleaseOwnerTake, AuditOK, RoleAdmin, actionRepo) ||
		!hasAudit(rows, actionReleaseOwnerTake, AuditDenied, RoleAdmin, actionRepo) ||
		!hasAudit(rows, actionReleaseOwnerReturn, AuditOK, RoleAdmin, actionRepo) {
		t.Fatalf("missing expected release-owner audit rows: %v", rows)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
// @spec-drift-reviewed: lotan-xc5p6.20
func TestReleaseOwnerEnforcementSupervisorRefusalsAndAdminWarnings(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	const goodSHA, offBranchSHA = "abc1234", "2222222222222222222222222222222222222222"
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, UpdatedBy: "aaron", UpdatedAt: getNow(),
	}); err != nil {
		t.Fatal(err)
	}
	child := beads.Bead("lotan-child", "child task")
	child.Parent = "lotan-lgw5"
	other := beads.Bead("lotan-other", "unrelated task")
	epic := beads.Bead("lotan-lgw5", "release epic")
	epic.IssueType = "epic"
	writer := newFakeBeadWriter(epic, child, other)

	prs := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 510, Title: "fix: owned pr", HeadRef: "fix/owned", BaseRef: "main", HeadSHA: "sha510", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			{Number: 600, Title: "chore(main): release 0.17.0", HeadRef: "release-please--branches--main", BaseRef: "main", HeadSHA: "sha600", Labels: []string{"autorelease: pending"}, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
			{Number: 777, Title: "fix: unrelated pr", HeadRef: "fix/unrelated", BaseRef: "main", HeadSHA: "sha777", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
	}
	closeout := &fakeCloseoutTrigger{}
	deployer := &fakeDeployer{}

	_, base := startServer(t, Options{
		AuthToken:    testToken,
		Store:        st,
		Now:          getNow,
		BeadWriters:  func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
		PullRequests: prs,
		Closeout:     closeout,
		Deployer:     deployer,
		// Every deploy, an admin's included, needs a default-branch commit
		// (#610); only goodSHA is on it.
		DeployCommitCheck: func(_ context.Context, _ hubstore.Repo, commit string) error {
			if commitSHAsMatch(commit, goodSHA) {
				return nil
			}
			return hubdeploy.ErrCommitNotOnDefaultBranch
		},
	})

	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)

	// Aaron takes ownership of PR 510 and epic lotan-lgw5.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok,
		`{"prs":[510],"epics":["lotan-lgw5"],"note":"0.17.0 by hand"}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	// Supervisor refusals: listed PR (510) and Release Please PR (600) on merge, closeout, update-branch.
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"merge listed", "/prs/510/merge", `{"headSha":"sha510"}`},
		{"closeout listed", "/prs/510/closeout", `{"headSha":"sha510"}`},
		{"update-branch listed", "/prs/510/update-branch", `{"headSha":"sha510"}`},
		{"merge release-please", "/prs/600/merge", `{"headSha":"sha600"}`},
		{"closeout release-please", "/prs/600/closeout", `{"headSha":"sha600"}`},
		{"update-branch release-please", "/prs/600/update-branch", `{"headSha":"sha600"}`},
		{"fix bead for epic", "/beads", `{"title":"fix epic","fixesBead":"lotan-lgw5"}`},
		{"fix bead for child", "/beads", `{"title":"fix child","fixesBead":"lotan-child"}`},
		{"deploy", "/deploy", `{"adapter":"prod"}`},
	} {
		code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+tc.path, supTok, tc.body)
		if code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
			t.Fatalf("%s: got %d %v, want 409 %s", tc.name, code, body, codeReleaseOwnedByOther)
		}
		if msg, _ := body["message"].(string); !strings.Contains(msg, "aaron") {
			t.Fatalf("%s: message %q does not name owner aaron", tc.name, msg)
		}
	}
	writer.mu.Lock()
	createdBeads := writer.next
	writer.mu.Unlock()
	if prs.mergeAttempts() != 0 || len(closeout.calls()) != 0 || len(prs.updates()) != 0 || deployer.count() != 0 || createdBeads != 0 {
		t.Fatalf("refused supervisor actions must not execute backends: merges=%d closeout=%d updates=%d deploy=%d beads=%d",
			prs.mergeAttempts(), len(closeout.calls()), len(prs.updates()), deployer.count(), createdBeads)
	}
	refusalRows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	for _, wantAction := range []string{actionPRMerge, actionPRCloseout, actionPRUpdateBranch, actionBeadCreate, actionDeploy} {
		found := false
		for _, r := range refusalRows {
			if r["action"] == wantAction && r["outcome"] == AuditDenied && r["actorRole"] == RoleSupervisor {
				if d, _ := r["detail"].(map[string]any); d["ownerName"] == "aaron" {
					found = true
					break
				}
			}
		}
		if !found {
			t.Fatalf("expected denied audit row from %s for %s with ownerName=aaron: %v", RoleSupervisor, wantAction, refusalRows)
		}
	}

	// Supervisor fix bead whose fixesBead cannot be looked up -> 503.
	if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok, `{"title":"fix missing","fixesBead":"lotan-missing"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("fixesBead lookup failure = %d, want 503", code)
	}

	// Unrelated supervisor work still succeeds.
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/777/merge", supTok, `{"headSha":"sha777"}`); code != http.StatusOK {
		t.Fatalf("unrelated PR merge = %d %v, want 200", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok, `{"title":"fix other","fixesBead":"lotan-other"}`); code != http.StatusCreated {
		t.Fatalf("unrelated fix bead = %d %v, want 201", code, body)
	}

	// Non-owner admin (bob) is warned, not refused, with ownerConflict: true in audit.
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/510/merge", bobTok, `{"headSha":"sha510"}`)
	if code != http.StatusOK {
		t.Fatalf("bob merge = %d %v, want 200", code, body)
	}
	if !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob merge warnings = %v, want release-owned-by:aaron", body["warnings"])
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/510/closeout", bobTok, `{"headSha":"sha510"}`)
	if code != http.StatusAccepted || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob closeout = %d %v, want 202 with release-owned-by:aaron", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/510/update-branch", bobTok, `{"headSha":"sha510"}`)
	if code != http.StatusAccepted || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob update-branch = %d %v, want 202 with release-owned-by:aaron", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", bobTok, `{"title":"bob fix","fixesBead":"lotan-lgw5"}`)
	if code != http.StatusCreated || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob fix bead = %d %v", code, body)
	}
	// No admin, owner or not, deploys without a default-branch commit.
	for _, admin := range []struct{ name, tok string }{{"aaron", aaronTok}, {"bob", bobTok}} {
		for _, req := range []string{`{"adapter":"prod"}`, `{"adapter":"prod","deploySha":"` + offBranchSHA + `"}`} {
			code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", admin.tok, req)
			if code != http.StatusConflict || body["error"] != "commit-not-on-default-branch" {
				t.Fatalf("%s deploy %s = %d %v, want 409 commit-not-on-default-branch", admin.name, req, code, body)
			}
		}
	}
	if n := deployer.count(); n != 0 {
		t.Fatalf("deployer ran %d time(s) without a default-branch commit, want 0", n)
	}
	deployRows := auditRows(t, base, testToken, "action="+actionDeploy)
	for _, name := range []string{"aaron", "bob"} {
		denied := 0
		for _, r := range deployRows {
			if r["actorName"] == name && r["actorRole"] == RoleAdmin && r["outcome"] == AuditDenied {
				denied++
			}
		}
		if denied != 2 {
			t.Fatalf("denied deploy audit rows by admin %s = %d, want 2: %v", name, denied, deployRows)
		}
	}

	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", bobTok, `{"adapter":"prod","deploySha":"`+goodSHA+`"}`)
	if code != http.StatusOK || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob deploy = %d %v", code, body)
	}
	mergeRows := auditRows(t, base, testToken, "action=pr.merge")
	foundConflict := false
	for _, r := range mergeRows {
		if r["actorName"] == "bob" && r["outcome"] == AuditOK {
			if d, _ := r["detail"].(map[string]any); d["ownerConflict"] == true {
				foundConflict = true
			}
		}
	}
	if !foundConflict {
		t.Fatalf("expected ownerConflict=true in bob's pr.merge audit row: %v", mergeRows)
	}

	// Owner (aaron) acts with no warning and advances lastActiveAt.
	advance(15 * time.Minute)
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", aaronTok, `{"adapter":"prod","deploySha":"`+goodSHA+`"}`)
	if code != http.StatusOK || body["warnings"] != nil {
		t.Fatalf("owner deploy = %d %v, want 200 with no warnings", code, body)
	}
	rec, err := st.GetReleaseOwner(ctx, actionRepo)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt = %v, want %v", rec.LastActiveAt, getNow())
	}

	// Supervisor acting on admin-token-file (with X-Lotan-Actor: supervisor/...) is warned even if admin-token-file owns.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", testToken, `{"prs":[510]}`); code != http.StatusOK {
		t.Fatalf("admin-token-file take = %d %v", code, body)
	}
	code, body = apiJSONWithHeaders(t, http.MethodPost, base+actionRepoURL+"/deploy", `{"adapter":"prod","deploySha":"`+goodSHA+`"}`, map[string]string{
		"Authorization":  "Bearer " + testToken,
		HeaderLotanActor: "supervisor/sup-fallback",
	})
	if code != http.StatusOK || !hasWarning(body, "release-owned-by:"+ActorAdminTokenFile) {
		t.Fatalf("supervisor-on-admin-token deploy = %d %v, want warning", code, body)
	}
}

func TestReleaseOwnerUnreadableRecordFailureMode(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.PutFlowState(ctx, hubstore.FlowState{
		FlowName: hubstore.ReleaseOwnerFlowName, StateKey: actionRepo, StateJSON: "{corrupt", UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	deployer := &fakeDeployer{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, Deployer: deployer, DeployCommitCheck: onDefaultBranch})
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", supTok, `{"adapter":"prod","deploySha":"abc1234"}`)
	if msg, _ := body["message"].(string); code != http.StatusServiceUnavailable || !strings.Contains(msg, "release owner record is unreadable") {
		t.Fatalf("supervisor deploy with corrupt owner = %d %v, want 503 naming the unreadable owner record", code, body)
	}
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/deploy", testToken, `{"adapter":"prod","deploySha":"abc1234"}`)
	if code != http.StatusOK || !hasWarning(body, "release-owner-unreadable") {
		t.Fatalf("admin deploy with corrupt owner = %d %v, want 200 with release-owner-unreadable warning", code, body)
	}
}

// TestManualRollbackRespectsTheReleaseOwnerButSoakRollbackDoesNot: a manual
// POST /rollback changes what is deployed, so while an admin owns the release
// a supervisor is refused and a non-owner admin is warned; with the supervisor
// as owner nothing changes, and the hub's own rollback of a failed soak runs
// whoever owns the release.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestManualRollbackRespectsTheReleaseOwnerButSoakRollbackDoesNot(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	deploy, verify, rollback, marker := deployScripts(t, "900d01d", true)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"soak": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
	}}
	backend := &fakeDefectsBackend{}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, DeployCommitCheck: onDefaultBranch, Deployer: executor, Defects: backend})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)
	seed := func(id string) hubstore.DeploySoak {
		t.Helper()
		sk := hubstore.DeploySoak{
			SoakID: id, HubRepoID: actionRepo, Adapter: "soak", DeploySHA: "bad0e11", PreviousSHA: "900d01d", Status: "soaking",
			StartedAt: time.Now(), SoakEndsAt: time.Now().Add(time.Hour), ErrorThreshold: 1,
		}
		if err := st.UpsertDeploySoak(ctx, sk); err != nil {
			t.Fatal(err)
		}
		return sk
	}
	clearHolds := func() {
		t.Helper()
		if code, _ := apiJSON(t, http.MethodPost, base+actionRepoURL+"/release-train/holds", testToken, `{"deployHold":false,"releaseHold":false}`); code != http.StatusOK {
			t.Fatalf("admin clear holds = %d, want 200", code)
		}
	}
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"rolling 0.17 by hand"}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	// The supervisor is refused before anything runs: no rollback command, no
	// holds, no defects hand-off, the soak untouched, the refusal audited.
	seed("soak-sup")
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", supTok, `{"soakId":"soak-sup"}`)
	if msg, _ := body["message"].(string); code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther || !strings.Contains(msg, "aaron") {
		t.Fatalf("supervisor rollback = %d %v, want 409 %s naming aaron", code, body, codeReleaseOwnedByOther)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("rollback command ran for a refused supervisor rollback (marker stat err %v)", err)
	}
	if sk, err := st.GetDeploySoak(ctx, "soak-sup"); err != nil || sk.Status != "soaking" {
		t.Fatalf("soak after a refused rollback = %+v, %v; want it still soaking", sk, err)
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err == nil && (rt.DeployHold || rt.ReleaseHold) {
		t.Fatalf("release train after a refused rollback = %+v, want no holds", rt)
	}
	if got := backend.regressed(); len(got) != 0 {
		t.Fatalf("regressions after a refused rollback = %+v, want none", got)
	}
	denied := false
	for _, r := range auditRows(t, base, testToken, "action="+actionDeployRoll) {
		if d, _ := r["detail"].(map[string]any); r["outcome"] == AuditDenied && r["actorRole"] == RoleSupervisor && d["ownerName"] == "aaron" {
			denied = true
		}
	}
	if !denied {
		t.Fatalf("no denied %s audit row from the supervisor naming aaron", actionDeployRoll)
	}

	// A non-owner admin is warned, not refused, and the audit row records the
	// conflict.
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", bobTok, `{"soakId":"soak-sup"}`)
	if code != http.StatusOK || body["soak"].(map[string]any)["status"] != "rolled_back" || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob rollback = %d %v, want 200 rolled_back with release-owned-by:aaron", code, body)
	}
	conflict := false
	for _, r := range auditRows(t, base, testToken, "action="+actionDeployRoll) {
		if d, _ := r["detail"].(map[string]any); r["outcome"] == AuditOK && r["actorName"] == "bob" && d["ownerConflict"] == true {
			conflict = true
		}
	}
	if !conflict {
		t.Fatalf("no ok %s audit row from bob with ownerConflict true", actionDeployRoll)
	}
	clearHolds()

	// The hub's own rollback of a failed soak is not gated by the admin owner.
	rolled, rr, err := (&PostDeploy{Exec: executor, Store: st}).Rollback(ctx, seed("soak-auto"), "error threshold breached")
	if err != nil || rr == nil || !rr.RolledBack || rolled.Status != "rolled_back" {
		t.Fatalf("automatic soak rollback while aaron owns = %+v, %+v, %v; want rolled_back", rolled, rr, err)
	}
	if rt, err := st.GetReleaseTrain(ctx, actionRepo); err != nil || !rt.DeployHold || !rt.ReleaseHold {
		t.Fatalf("release train after the automatic rollback = %+v, %v; want both holds", rt, err)
	}
	clearHolds()

	// With the release returned to the supervisor, its rollback runs as
	// before, with no warning.
	if code, body := apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, ""); code != http.StatusOK {
		t.Fatalf("return = %d %v", code, body)
	}
	seed("soak-free")
	code, body = apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", supTok, `{"soakId":"soak-free"}`)
	if code != http.StatusOK || body["soak"].(map[string]any)["status"] != "rolled_back" || body["warnings"] != nil {
		t.Fatalf("supervisor rollback with the supervisor owning = %d %v, want 200 rolled_back and no warnings", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// P2-3(a): When a person already holds release_hold, PostDeploy.Rollback's
// setHolds sets deploy_hold while keeping updated_by as the person (and no
// hold_run_id), so a subsequent release run never mistakes the hold for the
// hub's.
func TestPostDeployRollbackKeepsPersonsHoldTheirs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: actionRepo, Mode: hubstore.ModeAcceptingCapabilities, LastMajorTag: "v1.3.0",
		ReleaseHold: true, HoldReason: "incident in progress", UpdatedBy: "aaron", UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	soak := hubstore.DeploySoak{
		SoakID: "soak-person-hold", HubRepoID: actionRepo, Adapter: "soak",
		DeploySHA: "bad0e11", PreviousSHA: "900d01d", Status: "soaking",
		StartedAt: now, SoakEndsAt: now.Add(time.Hour), ErrorThreshold: 1,
	}
	if err := st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}
	deploy, verify, rollback, _ := deployScripts(t, "900d01d", true)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"soak": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
	}}
	pd := PostDeploy{
		Exec:  executor,
		Store: st,
		Now:   func() time.Time { return now.Add(time.Minute) },
	}
	if _, _, err := pd.Rollback(ctx, soak, "soak breached"); err != nil {
		t.Fatalf("PostDeploy.Rollback: %v", err)
	}
	rt, err := st.GetReleaseTrain(ctx, actionRepo)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.DeployHold || !rt.ReleaseHold || rt.UpdatedBy != "aaron" {
		t.Fatalf("release train after PostDeploy.Rollback = %+v, want both holds set with UpdatedBy == aaron", rt)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, actionRepo); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want empty", id, err)
	}
}

// TestReleaseCardApprovalsRespectReleaseOwner covers release-owner warnings,
// audit conflict details, and owner LastActiveAt refresh on POST
// /api/v1/approvals/{id}/decide for release-pr-merge and deploy cards.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleaseCardApprovalsRespectReleaseOwner(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 101, Title: "chore(main): release 2.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha101", Labels: []string{"autorelease: pending"}, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
			{Number: 103, Title: "chore(main): release 4.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha103", Labels: []string{"autorelease: pending"}, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
			{Number: 104, Title: "chore(main): release 5.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha104", Labels: []string{"autorelease: pending"}, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
			{Number: 105, Title: "chore(main): release 6.0.0", HeadRef: "release-please--branches--main", HeadSHA: "sha105", Labels: []string{"autorelease: pending"}, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		},
	}
	_, base := startServer(t, Options{
		AuthToken:         testToken,
		Store:             st,
		Now:               getNow,
		PullRequests:      prs,
		DeployCommitCheck: onDefaultBranch,
	})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)

	putReleaseCard := func(number int, sha string) string {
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
			TargetRef: "#" + strconv.Itoa(number), Summary: "Merge release PR", DetailsJSON: string(raw), CreatedAt: getNow(),
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	putDeployCard := func(target string) string {
		t.Helper()
		a, err := st.PutApproval(ctx, hubstore.Approval{
			HubRepoID: actionRepo, Kind: approvalKindDeploy, TargetRef: target, Summary: "Deploy prod",
			DetailsJSON: `{"adapter":"prod","commit":"abc1234"}`, CreatedAt: getNow(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return a.ApprovalID
	}
	hasConflictAudit := func(action, target, actorName, wantOwner string) bool {
		t.Helper()
		for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(action)) {
			if r["target"] == target && r["actorName"] == actorName && r["outcome"] == AuditOK {
				d, _ := r["detail"].(map[string]any)
				if d["ownerConflict"] == true && d["ownerName"] == wantOwner {
					return true
				}
			}
		}
		return false
	}
	hasAnyConflictAudit := func(action, target string) bool {
		t.Helper()
		for _, r := range auditRows(t, base, testToken, "action="+url.QueryEscape(action)) {
			if r["target"] == target {
				d, _ := r["detail"].(map[string]any)
				if d["ownerConflict"] != nil {
					return true
				}
			}
		}
		return false
	}

	// Aaron takes ownership of the release.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"note":"rolling release"}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	// Non-owner admin (bob) approving a release-pr-merge card: 200, PR merges,
	// warning release-owned-by:aaron, and both approval.decide and pr.merge
	// audit rows carry ownerConflict: true and ownerName: aaron.
	rpCard101 := putReleaseCard(101, "sha101")
	code, body := apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+rpCard101+"/decide", bobTok, `{"decision":"approve","note":"ship"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob approve release-pr-merge = %d %v, want 200 approved with release-owned-by:aaron", code, body)
	}
	if got := prs.mergeAttempts(); got != 1 {
		t.Fatalf("merge attempts after bob approve = %d, want 1", got)
	}
	if !hasConflictAudit(actionApprovalDecide, rpCard101, "bob", "aaron") {
		t.Fatalf("missing ownerConflict=true approval.decide audit row for bob on %s", rpCard101)
	}
	if !hasConflictAudit(actionPRMerge, "#101", "bob", "aaron") {
		t.Fatalf("missing ownerConflict=true pr.merge audit row for bob on #101")
	}

	// Owner (aaron) approving a release-pr-merge card: no warning, PR merges,
	// and LastActiveAt moves.
	advance(10 * time.Minute)
	rpCard103 := putReleaseCard(103, "sha103")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+rpCard103+"/decide", aaronTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("owner approve release-pr-merge = %d %v, want 200 approved with no warnings", code, body)
	}
	if got := prs.mergeAttempts(); got != 2 {
		t.Fatalf("merge attempts after owner approve = %d, want 2", got)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after release-pr-merge approve = %+v, %v; want %v", rec, err, getNow())
	}

	// Non-owner admin (bob) approving a deploy card: 200, warning, audit ownerConflict true.
	depCard1 := putDeployCard("b-dep-1")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+depCard1+"/decide", bobTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || !hasWarning(body, "release-owned-by:aaron") {
		t.Fatalf("bob approve deploy = %d %v, want 200 approved with release-owned-by:aaron", code, body)
	}
	if !hasConflictAudit(actionApprovalDecide, depCard1, "bob", "aaron") {
		t.Fatalf("missing ownerConflict=true approval.decide audit row for bob on deploy card %s", depCard1)
	}

	// Owner (aaron) approving a deploy card: no warning, LastActiveAt moves.
	advance(15 * time.Minute)
	depCard2 := putDeployCard("b-dep-2")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+depCard2+"/decide", aaronTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("owner approve deploy = %d %v, want 200 approved with no warnings", code, body)
	}
	if rec, err := st.GetReleaseOwner(ctx, actionRepo); err != nil || !rec.LastActiveAt.Equal(getNow()) {
		t.Fatalf("owner lastActiveAt after deploy approve = %+v, %v; want %v", rec, err, getNow())
	}

	// Reject decisions by a non-owner admin: no warning, no ownerConflict, no merge.
	rpCard104 := putReleaseCard(104, "sha104")
	depCard3 := putDeployCard("b-dep-3")
	for _, id := range []string{rpCard104, depCard3} {
		code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+id+"/decide", bobTok, `{"decision":"reject","note":"hold"}`)
		if code != http.StatusOK || body["status"] != hubstore.ApprovalRejected || body["warnings"] != nil {
			t.Fatalf("bob reject %s = %d %v, want 200 rejected with no warnings", id, code, body)
		}
		if hasAnyConflictAudit(actionApprovalDecide, id) {
			t.Fatalf("reject %s should not record ownerConflict in audit", id)
		}
	}
	if got := prs.mergeAttempts(); got != 2 {
		t.Fatalf("merge attempts after reject = %d, want 2", got)
	}

	// Without an admin owner, approving release-pr-merge and deploy cards
	// produces no warning and no ownerConflict.
	if code, body := apiJSON(t, http.MethodDelete, base+actionRepoURL+"/release-owner", aaronTok, ""); code != http.StatusOK {
		t.Fatalf("return = %d %v", code, body)
	}
	rpCard105 := putReleaseCard(105, "sha105")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+rpCard105+"/decide", bobTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("bob approve release-pr-merge without admin owner = %d %v, want 200 with no warnings", code, body)
	}
	if got := prs.mergeAttempts(); got != 3 {
		t.Fatalf("merge attempts without admin owner = %d, want 3", got)
	}
	if hasAnyConflictAudit(actionApprovalDecide, rpCard105) || hasAnyConflictAudit(actionPRMerge, "#105") {
		t.Fatalf("release-pr-merge without admin owner should not record ownerConflict")
	}
	depCard4 := putDeployCard("b-dep-4")
	code, body = apiJSON(t, http.MethodPost, base+"/api/v1/approvals/"+depCard4+"/decide", bobTok, `{"decision":"approve"}`)
	if code != http.StatusOK || body["status"] != hubstore.ApprovalApproved || body["warnings"] != nil {
		t.Fatalf("bob approve deploy without admin owner = %d %v, want 200 with no warnings", code, body)
	}
	if hasAnyConflictAudit(actionApprovalDecide, depCard4) {
		t.Fatalf("deploy approve without admin owner should not record ownerConflict")
	}
}

func hasWarning(body map[string]any, want string) bool {
	raw, _ := body["warnings"].([]any)
	var strs []string
	for _, v := range raw {
		if s, ok := v.(string); ok {
			strs = append(strs, s)
		}
	}
	return slices.Contains(strs, want)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Every audited action names its actor
func TestHubAuditActorNeverEmptyAndUsesReservedHubName(t *testing.T) {
	ctx := context.Background()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	deploy, verify, rollback, _ := deployScripts(t, "900d01d", true)
	executor := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{
		"soak": {Command: []string{deploy}, VerifyCommand: []string{verify}, RollbackCommand: []string{rollback}, SoakWindow: time.Hour},
	}}
	backend := &fakeDefectsBackend{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, DeployCommitCheck: onDefaultBranch, Deployer: executor, Defects: backend,
	})
	adminTok := mint(t, st, "aaron", RoleAdmin)
	seedSoak := func(id string) hubstore.DeploySoak {
		t.Helper()
		sk := hubstore.DeploySoak{
			SoakID: id, HubRepoID: actionRepo, Adapter: "soak", DeploySHA: "bad0e11", PreviousSHA: "900d01d",
			Status: "soaking", StartedAt: time.Now().UTC(), SoakEndsAt: time.Now().UTC().Add(time.Hour), ErrorThreshold: 1,
		}
		if err := st.UpsertDeploySoak(ctx, sk); err != nil {
			t.Fatal(err)
		}
		return sk
	}

	// Path 1 (HTTP route -> Server.postDeploy -> PostDeploy.Rollback -> setHolds -> WithHubActor):
	// The rollback itself is audited to the admin, while the hub-initiated
	// release_train.hold row is attributed to ActorHubServer ("lotan-server"),
	// role "system", never empty and never "unauthenticated".
	seedSoak("soak-http")
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/rollback", adminTok, `{"soakId":"soak-http","reason":"canary regression"}`)
	if code != http.StatusOK {
		t.Fatalf("POST rollback = %d %v, want 200", code, body)
	}

	// Path 2 (hub-initiated PostDeploy.Rollback entrypoint with bare background context):
	// Autonomous soak-breach rollback also writes a release_train.hold audit row
	// attributed to ActorHubServer ("lotan-server"), never empty or "unauthenticated".
	if _, _, err := (&PostDeploy{Exec: executor, Store: st}).Rollback(ctx, seedSoak("soak-auto"), "error threshold breached"); err != nil {
		t.Fatalf("PostDeploy.Rollback: %v", err)
	}

	allRows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo))
	if len(allRows) == 0 {
		t.Fatal("expected audit rows, got none")
	}
	for _, r := range allRows {
		name, _ := r["actorName"].(string)
		if strings.TrimSpace(name) == "" {
			t.Fatalf("audit row has empty actorName: %v", r)
		}
	}

	holdRows := auditRows(t, base, testToken, "hub_repo_id="+url.QueryEscape(actionRepo)+"&action="+actionReleaseTrainHold)
	if len(holdRows) != 2 {
		t.Fatalf("release_train.hold audit rows = %d (%v), want 2", len(holdRows), holdRows)
	}
	for _, r := range holdRows {
		if r["actorName"] != ActorHubServer || r["actorRole"] != "system" || r["actorName"] == ActorUnauthenticated {
			t.Fatalf("hub-initiated hold audit row = %v, want actorName=%q actorRole=system", r, ActorHubServer)
		}
		if r["outcome"] != AuditOK {
			t.Fatalf("hub-initiated hold audit row outcome = %v, want %q", r["outcome"], AuditOK)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestReleaseOwnerScopeLookupFailureAdminWarnsSupervisorRefused(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	writer := newFakeBeadWriter(beads.Bead("lotan-lgw5", "release epic"))
	_, base := startServer(t, Options{
		AuthToken:   testToken,
		Store:       st,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	supTok := mint(t, st, "sup-1", RoleSupervisor, actionRepo)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"epics":["lotan-lgw5"]}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	// lotan-missing cannot be looked up, so the owner's scope is unknown.
	const req = `{"title":"fix missing","fixesBead":"lotan-missing"}`
	if code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", supTok, req); code != http.StatusServiceUnavailable {
		t.Fatalf("supervisor with unchecked scope = %d %v, want 503", code, body)
	}
	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", bobTok, req)
	if code != http.StatusCreated || !hasWarning(body, "release-owner-scope-unchecked") {
		t.Fatalf("admin with unchecked scope = %d %v, want 201 with release-owner-scope-unchecked", code, body)
	}
}

// failingDrainStore fails PutDrain, so a drained bead is created but never queued.
type failingDrainStore struct{ hubstore.Store }

func (failingDrainStore) PutDrain(context.Context, hubstore.Drain) error { return os.ErrInvalid }

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestNonOwnerAdminFailedDrainRowRecordsOwnerConflict(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	epic := beads.Bead("lotan-lgw5", "release epic")
	epic.IssueType = "epic"
	writer := newFakeBeadWriter(epic)
	_, base := startServer(t, Options{
		AuthToken:   testToken,
		Store:       failingDrainStore{st},
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"epics":["lotan-lgw5"]}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/beads", bobTok, `{"title":"fix epic","fixesBead":"lotan-lgw5","drain":true}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("drain failure = %d %v, want 500", code, body)
	}
	for _, row := range auditRows(t, base, testToken, "action="+actionBeadCreateDrain) {
		if row["actorName"] != "bob" || row["outcome"] != AuditFailed {
			continue
		}
		if d, _ := row["detail"].(map[string]any); d["ownerConflict"] == true && d["ownerName"] == "aaron" {
			return
		}
	}
	t.Fatalf("no failed %s row by bob with ownerConflict and ownerName=aaron", actionBeadCreateDrain)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestNonOwnerAdminForgeFailedMergeRowKeepsDetailAndOwnerConflict(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{
		open: []supervisorforge.PRSummary{
			{Number: 510, Title: "fix: owned pr", HeadRef: "fix/owned", BaseRef: "main", HeadSHA: "sha510", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"},
		},
		mergeErr: os.ErrInvalid,
	}
	_, base := startServer(t, Options{AuthToken: testToken, Store: st, PullRequests: prs})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"prs":[510]}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/510/merge", bobTok, `{"headSha":"sha510"}`)
	if code != http.StatusBadGateway {
		t.Fatalf("forge failure = %d %v, want 502", code, body)
	}
	for _, row := range auditRows(t, base, testToken, "action="+actionPRMerge) {
		if row["actorName"] != "bob" || row["outcome"] != AuditFailed {
			continue
		}
		d, _ := row["detail"].(map[string]any)
		if d["ownerConflict"] != true || d["ownerName"] != "aaron" || d["headSha"] != "sha510" || d["classification"] == nil || d["method"] == nil {
			t.Fatalf("failed pr.merge detail = %v, want ownerConflict, ownerName and the merge keys", d)
		}
		return
	}
	t.Fatalf("no failed %s row by bob", actionPRMerge)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release actions respect the recorded owner
func TestNonOwnerAdminAcceptanceBlockedMergeRowKeepsOwnerConflict(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"
	st := openTestStore(t)
	seedRepo(t, st)
	epic := beads.Bead("e1", "Epic one")
	epic.IssueType = "epic"
	epic.Metadata = json.RawMessage(`{"openspec_change":"chg","terminal_gate":"merged-pr"}`)
	writer := newFakeBeadWriter(epic)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 9, Title: "fix: epic one", HeadRef: "epic/e1", BaseRef: "main", HeadSHA: head},
	}}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, PullRequests: prs,
		BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil },
	})
	aaronTok := mint(t, st, "aaron", RoleAdmin)
	bobTok := mint(t, st, "bob", RoleAdmin)
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", aaronTok, `{"prs":[9]}`); code != http.StatusOK {
		t.Fatalf("take = %d %v", code, body)
	}

	code, body := apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/9/merge", bobTok, `{"headSha":"`+head+`"}`)
	if code != http.StatusConflict || body["error"] != "acceptance-blocked" {
		t.Fatalf("merge without acceptance = %d %v, want 409 acceptance-blocked", code, body)
	}
	for _, row := range auditRows(t, base, testToken, "action="+actionPRMerge) {
		if row["actorName"] != "bob" || row["outcome"] != AuditDenied {
			continue
		}
		d, _ := row["detail"].(map[string]any)
		if d["ownerConflict"] != true || d["ownerName"] != "aaron" || d["reason"] == nil || d["headSha"] == nil {
			t.Fatalf("denied pr.merge detail = %v, want ownerConflict, ownerName, reason and headSha", d)
		}
		return
	}
	t.Fatalf("no denied %s row by bob", actionPRMerge)
}

// An OIDC admin owns a release as the provider's subject, not the username: a
// second person signed in under a reused username is a non-owner admin and is
// warned, while the owner acts without a warning.
func TestReleaseOwnerOIDCAdminIsMatchedBySubjectNotUsername(t *testing.T) {
	epic := beads.Bead("lotan-lgw5", "release epic")
	epic.IssueType = "epic"
	writer := newFakeBeadWriter(epic)
	h := startOIDCHub(t, "", Options{BeadWriters: func(hubstore.Repo) (BeadWriter, error) { return writer, nil }})
	seedRepo(t, h.st)

	owner := h.session(hostA, boss)
	resp, body := h.call(http.MethodPut, hostA, actionRepoURL+"/release-owner", `{"epics":["lotan-lgw5"]}`, as(owner, hostA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC admin take = %d %s, want 200", resp.StatusCode, body)
	}

	fixBead := func(cookie string) (int, map[string]any) {
		t.Helper()
		resp, raw := h.call(http.MethodPost, hostA, actionRepoURL+"/beads", `{"title":"fix","fixesBead":"lotan-lgw5"}`, as(cookie, hostA))
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("bead create body %q: %v", raw, err)
		}
		return resp.StatusCode, out
	}
	if code, got := fixBead(owner); code != http.StatusCreated || hasWarning(got, "release-owned-by:oidc:boss") {
		t.Fatalf("owner fix bead = %d %v, want 201 without an owner warning", code, got)
	}

	namesake := oidcrptest.User{Subject: "sub-boss-namesake", Username: boss.Username, Groups: boss.Groups}
	other := h.session(hostA, namesake)
	if code, got := fixBead(other); code != http.StatusCreated || !hasWarning(got, "release-owned-by:oidc:boss") {
		t.Fatalf("namesake admin fix bead = %d %v, want 201 with release-owned-by:oidc:boss", code, got)
	}
}
