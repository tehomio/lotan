package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/oidcrp/oidcrptest"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// securityOIDCHub starts an OIDC hub with security rotation, audit and forge
// seams, seeds actionRepo, and returns the hub with its fakes.
func securityOIDCHub(t *testing.T) (*oidcHub, *fakeSecurityRotator, *fakeSecurityAuditor, *fakePullRequests) {
	t.Helper()
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	rot := &fakeSecurityRotator{}
	aud := &fakeSecurityAuditor{store: st}
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{{
		Number: 77, Title: "fix(deps): update golang.org/x/net to v0.38.0", HeadRef: "renovate/x-net",
		HeadSHA: "sha77", ChecksState: "success", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	}}}
	h := startOIDCHub(t, "", Options{Store: st, SecurityRotator: rot, SecurityAuditor: aud, PullRequests: prs})
	return h, rot, aud, prs
}

// putSecurityRotateCard stores a pending rotation and its security-rotate card.
func putSecurityRotateCard(t *testing.T, st hubstore.Store, id, rotationID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
		RotationID: rotationID, HubRepoID: actionRepo, RuleName: "api-key", TriggerKind: security.RotationTriggerSecretLeak,
		ApprovalID: id, Backend: security.RotationBackendAdapter, Status: security.RotationPendingApproval, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	details, err := json.Marshal(supervisorflows.SecurityRotateApprovalDetails{
		Repo: actionRepo, HubRepoID: actionRepo, Rule: "api-key", RotationID: rotationID,
		Trigger: security.RotationTriggerSecretLeak, Backend: security.RotationBackendAdapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: actionRepo, Kind: approvalKindSecurityRotate,
		TargetRef: "api-key", Summary: "Rotate api-key", DetailsJSON: string(details), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// putSecurityCVEMergeCard stores a security-cve-merge card for PR #77.
func putSecurityCVEMergeCard(t *testing.T, st hubstore.Store, id string) {
	t.Helper()
	details, err := security.SecurityCVEMergeApprovalDetails{
		Repo: actionRepo, PRNumber: 77, HeadSHA: "sha77", MergeMethod: "squash",
		Gate: security.GateMajor, AdvisoryID: "CVE-2026-0001",
	}.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutApproval(context.Background(), hubstore.Approval{
		ApprovalID: id, HubRepoID: actionRepo, Kind: approvalKindSecurityCVEMerge,
		TargetRef: "#77", Summary: "Merge CVE fix #77", DetailsJSON: details, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func (h *oidcHub) securityAudits() []hubstore.SecurityAudit {
	h.t.Helper()
	out, err := h.st.ListSecurityAudits(context.Background(), actionRepo)
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *oidcHub) approvalStatus(id string) string {
	h.t.Helper()
	a, err := h.st.GetApproval(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return a.Status
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human roles are denied by default
func TestOIDCSecurityReadsAreViewerTheAuditIsOperatorAndRotateIsAdmin(t *testing.T) {
	h, rot, _, _ := securityOIDCHub(t)
	vic := h.session(hostA, viewer)
	op := h.session(hostA, ada)
	sec := "/api/v1/repos/" + strings.ReplaceAll(actionRepo, "/", "%2F") + "/security/"

	for _, read := range []string{"summary", "findings", "rotations"} {
		if r, b := h.call(http.MethodGet, hostA, sec+read, "", as(vic, hostA)); r.StatusCode != http.StatusOK {
			t.Errorf("viewer GET security %s = %d %s, want 200", read, r.StatusCode, b)
		}
	}
	// The single-finding read passes the role table: an unknown id is the
	// handler's own 404, not a 403.
	if r, b := h.call(http.MethodGet, hostA, sec+"findings/no-such-finding", "", as(vic, hostA)); r.StatusCode != http.StatusNotFound {
		t.Errorf("viewer GET an unknown finding = %d %s, want the handler's 404", r.StatusCode, b)
	}

	if r, b := h.call(http.MethodPost, hostA, sec+"audit", `{}`, as(vic, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Fatalf("viewer POST security audit = %d %s, want 403 %s", r.StatusCode, b, codeForbiddenRole)
	}
	denied := false
	for _, row := range h.audit("api.request") {
		if row.ActorName == "oidc:vic" && row.Outcome == AuditDenied && strings.HasSuffix(row.Target, "/security/audit") {
			denied = true
		}
	}
	if !denied {
		t.Fatalf("api.request audit = %+v, want the viewer's denied security audit", h.audit("api.request"))
	}
	if audits := h.securityAudits(); len(audits) != 0 {
		t.Fatalf("auditor ran for a viewer: %+v", audits)
	}

	if r, b := h.call(http.MethodPost, hostA, sec+"audit", `{}`, as(op, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("operator POST security audit = %d %s, want 200", r.StatusCode, b)
	}
	if audits := h.securityAudits(); len(audits) != 1 {
		t.Fatalf("security audits after the operator's trigger = %+v, want one", audits)
	}
	if rows := h.audit(actionSecurityAudit); len(rows) != 1 || rows[0].ActorName != "oidc:ada" || rows[0].Outcome != AuditOK {
		t.Fatalf("security.audit audit = %+v, want one ok row for oidc:ada", rows)
	}

	if r, b := h.call(http.MethodPost, hostA, sec+"rotate", `{"rule":"db-pass"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
		t.Fatalf("operator POST security rotate = %d %s, want 403 %s", r.StatusCode, b, codeForbiddenRole)
	}
	if n := len(rot.calls()); n != 0 {
		t.Fatalf("rotator called %d times for an operator", n)
	}
}

// @spec-drift-reviewed: supervisor-release-control
// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Dangerous actions need a recent sign-in
func TestOIDCStaleAdminMustReauthenticateToRotateACredential(t *testing.T) {
	h, rot, _, _ := securityOIDCHub(t)
	admin := h.session(hostA, boss)
	rotate := "/api/v1/repos/" + strings.ReplaceAll(actionRepo, "/", "%2F") + "/security/rotate"

	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, rotate, `{"rule":"db-pass"}`, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("rotate two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if n := len(rot.calls()); n != 0 {
		t.Fatalf("rotator called %d times for a stale admin", n)
	}

	fresh := h.session(hostA, boss)
	if r, b := h.call(http.MethodPost, hostA, rotate, `{"rule":"db-pass"}`, as(fresh, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("rotate after signing in again = %d %s, want 200", r.StatusCode, b)
	}
	if calls := rot.calls(); len(calls) != 1 || calls[0].Rule != "db-pass" {
		t.Fatalf("rotator calls = %+v, want one db-pass rotation", calls)
	}
}

func TestOIDCStaleAdminMustReauthenticateToSeedVault(t *testing.T) {
	st := NewNotifyStore(openTestStore(t))
	seedRepo(t, st)
	var seedCalls int
	vault := &fakeVaultService{
		seedFn: func(context.Context, hubstore.Repo, hubvault.SeedRequest) (hubvault.SeedResult, error) {
			seedCalls++
			return hubvault.SeedResult{Mount: "kv", Path: "app/sec", Mode: hubvault.SeedModeCreateOnly, Version: 1}, nil
		},
	}
	h := startOIDCHub(t, "", Options{AuthToken: testToken, Store: st, Vault: vault})
	seedPath := "/api/v1/repos/" + strings.ReplaceAll(actionRepo, "/", "%2F") + "/vault/seed"
	body := `{"secretId":"app-sec"}`

	admin := h.session(hostA, boss)
	h.clock.advance(2 * time.Hour)
	if r, b := h.call(http.MethodPost, hostA, seedPath, body, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("vault/seed two hours after sign-in = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if seedCalls != 0 {
		t.Fatalf("vault seed called %d times for a stale OIDC admin, want 0", seedCalls)
	}

	fresh := h.session(hostA, boss)
	if r, b := h.call(http.MethodPost, hostA, seedPath, body, as(fresh, hostA)); r.StatusCode != http.StatusCreated {
		t.Fatalf("vault/seed after signing in again = %d %s, want 201", r.StatusCode, b)
	}
	if seedCalls != 1 {
		t.Fatalf("vault seed calls = %d after fresh sign-in, want 1", seedCalls)
	}

	// Admin bearer token succeeds without OIDC reauth.
	if r, b := h.call(http.MethodPost, hostA, seedPath, body, map[string]string{"Authorization": "Bearer " + testToken}); r.StatusCode != http.StatusCreated {
		t.Fatalf("vault/seed with admin bearer token = %d %s, want 201", r.StatusCode, b)
	}
	if seedCalls != 2 {
		t.Fatalf("vault seed calls = %d after bearer token call, want 2", seedCalls)
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Dangerous actions need a recent sign-in
func TestOIDCApprovingASecurityCardIsAdminOnlyWithARecentSignIn(t *testing.T) {
	h, rot, _, prs := securityOIDCHub(t)
	op := h.session(hostA, ada)
	admin := h.session(hostB, boss)
	putSecurityRotateCard(t, h.st, "sec-rot-1", "rot-1")
	putSecurityCVEMergeCard(t, h.st, "sec-cve-77")

	for _, id := range []string{"sec-rot-1", "sec-cve-77"} {
		decide := "/api/v1/approvals/" + id + "/decide"
		if r, b := h.call(http.MethodPost, hostA, decide, `{"decision":"approve"}`, as(op, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) {
			t.Fatalf("operator approving %s = %d %s, want 403 %s", id, r.StatusCode, b, codeForbiddenRole)
		}
	}
	h.clock.advance(2 * time.Hour)
	for _, id := range []string{"sec-rot-1", "sec-cve-77"} {
		decide := "/api/v1/approvals/" + id + "/decide"
		if r, b := h.call(http.MethodPost, hostB, decide, `{"decision":"approve"}`, as(admin, hostB)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
			t.Fatalf("stale admin approving %s = %d %s, want 403 %s", id, r.StatusCode, b, codeStepUpRequired)
		}
		if got := h.approvalStatus(id); got != hubstore.ApprovalPending {
			t.Fatalf("%s after the refusals = %s, want pending", id, got)
		}
	}
	if n := len(rot.calls()); n != 0 {
		t.Fatalf("rotator called %d times before a fresh admin approved", n)
	}
	if n := len(prs.merges()); n != 0 {
		t.Fatalf("%d merges before a fresh admin approved", n)
	}

	fresh := h.session(hostB, boss)
	for _, id := range []string{"sec-rot-1", "sec-cve-77"} {
		decide := "/api/v1/approvals/" + id + "/decide"
		if r, b := h.call(http.MethodPost, hostB, decide, `{"decision":"approve"}`, as(fresh, hostB)); r.StatusCode != http.StatusOK {
			t.Fatalf("fresh admin approving %s = %d %s, want 200", id, r.StatusCode, b)
		}
		if got := h.approvalStatus(id); got != hubstore.ApprovalApproved {
			t.Fatalf("%s after the fresh approval = %s, want approved", id, got)
		}
	}
	if calls := rot.calls(); len(calls) != 1 || calls[0].Rule != "api-key" {
		t.Fatalf("rotator calls = %+v, want the api-key rotation", calls)
	}
	if merges := prs.merges(); len(merges) != 1 || merges[0].Number != 77 {
		t.Fatalf("merges = %+v, want #77", merges)
	}
}

// A person's refused or failed change on a repo the store does not know leaves
// no raw path segment in the api.request row, in the repo column or the target.
func TestOIDCAuditRowsCarryNoRawPathRepo(t *testing.T) {
	h, _, _, _ := securityOIDCHub(t)
	const raw = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	for _, u := range []oidcrptest.User{viewer, boss} {
		cookie := h.session(hostA, u)
		r, b := h.call(http.MethodPost, hostA, "/api/v1/repos/"+raw+"/security/rotate", `{"rule":"x"}`, as(cookie, hostA))
		if r.StatusCode != http.StatusForbidden && r.StatusCode != http.StatusNotFound {
			t.Fatalf("%s rotate on an unknown repo = %d %s, want 403 or 404", u.Username, r.StatusCode, b)
		}
		// The same secret as unescaped segments and as a trailing segment.
		for _, p := range []string{"/api/v1/repos/wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY/security/rotate", "/api/v1/repos/qa%2Falpha/drains/" + raw + "/allow"} {
			if r, b := h.call(http.MethodPost, hostA, p, `{"rule":"x"}`, as(cookie, hostA)); r.StatusCode < 400 {
				t.Fatalf("%s POST %s = %d %s, want a refusal", u.Username, p, r.StatusCode, b)
			}
		}
	}
	rows := h.audit("api.request")
	if len(rows) < 2 {
		t.Fatalf("api.request rows = %+v, want one per person", rows)
	}
	dump, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{raw, "wJalrXUtnFEMI", "K7MDENG", "bPxRfiCYEXAMPLEKEY"} {
		if strings.Contains(string(dump), leak) {
			t.Fatalf("api.request rows hold the raw path text %q: %s", leak, dump)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Cookie-authenticated changes are bound to an allowed origin
func TestOIDCSecurityIngestWithoutWebhooksIsBoundToAnAllowedOrigin(t *testing.T) {
	h, _, _, _ := securityOIDCHub(t)
	admin := h.session(hostA, boss)
	ingest := "/api/v1/security/ingest/ci?format=generic&hub_repo_id=" + url.QueryEscape(actionRepo)
	finding := fmt.Sprintf(`{"schema":%q,"repo":%q,"findings":[{"kind":"cve","severity":"high","title":"x","advisory_id":"CVE-2026-0002","package_name":"example/pkg"}]}`,
		security.SchemaFinding, actionRepo)

	evil := as(admin, hostA)
	evil["Origin"] = "https://evil.example"
	if r, b := h.call(http.MethodPost, hostA, ingest, finding, evil); r.StatusCode != http.StatusForbidden || !strings.Contains(b, "forbidden-origin") {
		t.Fatalf("cross-origin cookie ingest = %d %s, want 403 forbidden-origin", r.StatusCode, b)
	}
	if rows := h.securityFindings(); len(rows) != 0 {
		t.Fatalf("cross-origin cookie ingest stored %+v", rows)
	}

	if r, b := h.call(http.MethodPost, hostA, ingest, finding, as(admin, hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("same-origin cookie ingest = %d %s, want 200", r.StatusCode, b)
	}
	if rows := h.securityFindings(); len(rows) != 1 {
		t.Fatalf("same-origin cookie ingest stored %d rows, want 1", len(rows))
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human roles are denied by default
func TestOIDCViewerAndOperatorSecurityIngestIsARoleDenial(t *testing.T) {
	h, _, _, _ := securityOIDCHub(t)
	ingest := "/api/v1/security/ingest/ci?format=generic&hub_repo_id=" + url.QueryEscape(actionRepo)
	finding := fmt.Sprintf(`{"schema":%q,"repo":%q,"findings":[]}`, security.SchemaFinding, actionRepo)

	for _, c := range []struct {
		user oidcrptest.User
		role string
	}{{viewer, RoleViewer}, {ada, RoleOperator}} {
		r, b := h.call(http.MethodPost, hostA, ingest, finding, as(h.session(hostA, c.user), hostA))
		want := "the " + c.role + " role cannot use this route"
		if r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeForbiddenRole) || !strings.Contains(b, want) {
			t.Fatalf("%s security ingest = %d %s, want 403 %s %q", c.role, r.StatusCode, b, codeForbiddenRole, want)
		}
	}
}

func (h *oidcHub) securityFindings() []hubstore.SecurityFinding {
	h.t.Helper()
	out, err := h.st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{HubRepoID: actionRepo})
	if err != nil {
		h.t.Fatal(err)
	}
	return out
}
