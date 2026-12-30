package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// incidentHub is a hub with OIDC sign-in, two repositories (ownRepo and
// actionRepo) each holding one incident, and the fake incident engine behind
// the incident routes. Tokens: an all-repo admin, an admin and a supervisor
// scoped to ownRepo, and a worker.
type incidentHub struct {
	*oidcHub
	ns                     *NotifyStore
	fake                   *fakeIncidentBackend
	own, foreign           hubstore.Incident
	adminTok, scopedAdmin  string
	scopedSup, workerToken string
}

const incidentCheck = "api-health"

func startIncidentHub(t *testing.T) incidentHub {
	t.Helper()
	ctx := context.Background()
	ns := NewNotifyStore(openTestStore(t))
	fake := newFakeIncidentBackend(ns)
	h := incidentHub{ns: ns, fake: fake}
	h.oidcHub = startOIDCHub(t, "", Options{Store: ns, Incidents: fake})
	for _, repo := range []string{ownRepo, actionRepo} {
		if err := ns.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repo, RepoName: repo}); err != nil {
			t.Fatal(err)
		}
	}
	upsert := func(repo, fp string) hubstore.Incident {
		up, err := ns.UpsertIncident(ctx, hubstore.Incident{
			LastSeenAt: time.Now().UTC(), HubRepoID: repo, Fingerprint: fp, Source: "patrol", SourceKind: "probe", Service: "api", CheckName: incidentCheck,
			Severity: "sev2", Title: "api down", Summary: "probe failing", EvidenceJSON: `{"recent_changes":[{"kind":"deploy"}]}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		return up.Incident
	}
	h.own, h.foreign = upsert(ownRepo, "check:api"), upsert(actionRepo, "check:api")
	fake.checks[incidentCheck] = ownRepo
	fake.checks["foreign-check"] = actionRepo
	h.adminTok = mint(t, ns, "all-admin", RoleAdmin)
	h.scopedAdmin = mint(t, ns, "scoped-admin", RoleAdmin, ownRepo)
	h.scopedSup = mint(t, ns, "scoped-sup", RoleSupervisor, ownRepo)
	h.workerToken = mint(t, ns, "worker", RoleWorker, ownRepo)
	return h
}

func bearerHdr(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}
}

func incidentsURL(repo string) string { return "/api/v1/repos/" + url.PathEscape(repo) }

// do sends the request and returns the status and body.
func (h incidentHub) do(method, path, body string, hdr map[string]string) (int, string) {
	h.t.Helper()
	resp, b := h.call(method, hostA, path, body, hdr)
	return resp.StatusCode, b
}

func (h incidentHub) auditRows(action string) []hubstore.AuditEntry {
	h.t.Helper()
	rows, err := h.ns.ListAudit(context.Background(), hubstore.AuditFilter{Action: action})
	if err != nil {
		h.t.Fatal(err)
	}
	return rows
}

func TestIncidentRoutesEnforceRolesStepUpAndWriteAuditRows(t *testing.T) {
	h := startIncidentHub(t)
	viewerCookie, opCookie := h.session(hostA, viewer), h.session(hostA, ada)
	adminCookie := h.session(hostA, boss)

	repo := incidentsURL(ownRepo)
	inc := repo + "/incidents/" + h.own.IncidentID
	routes := []struct {
		name, method, path, body string
		// want is the status per principal, in who's order.
		want []int
	}{
		{"list", http.MethodGet, repo + "/incidents", "", []int{200, 200, 200, 200, 200, 200, 403}},
		{"detail", http.MethodGet, inc, "", []int{200, 200, 200, 200, 200, 200, 403}},
		{"checks", http.MethodGet, repo + "/watcher/checks", "", []int{200, 200, 200, 200, 200, 200, 403}},
		{"runners", http.MethodGet, "/api/v1/watcher/runners", "", []int{200, 200, 200, 200, 200, 200, 403}},
		{"resolve", http.MethodPost, inc + "/resolve", `{"note":"fixed"}`, []int{403, 200, 200, 200, 200, 200, 403}},
		{"suppress", http.MethodPost, inc + "/suppress", `{"note":"noisy"}`, []int{403, 200, 200, 200, 200, 200, 403}},
		{"run-check", http.MethodPost, repo + "/watcher/run-check", `{"check":"` + incidentCheck + `"}`, []int{403, 202, 202, 202, 202, 202, 403}},
		{"remediate", http.MethodPost, inc + "/remediate", `{"params":{"download_id":"0123456789abcdef"}}`, []int{403, 403, 202, 202, 202, 403, 403}},
	}
	who := []struct {
		name string
		hdr  map[string]string
	}{
		{"viewer", as(viewerCookie, hostA)}, {"operator", as(opCookie, hostA)}, {"oidc admin", as(adminCookie, hostA)},
		{"admin token", bearerHdr(h.adminTok)}, {"scoped admin", bearerHdr(h.scopedAdmin)}, {"scoped supervisor", bearerHdr(h.scopedSup)},
		{"worker", bearerHdr(h.workerToken)},
	}
	for _, rt := range routes {
		for i, w := range who {
			if got, body := h.do(rt.method, rt.path, rt.body, w.hdr); got != rt.want[i] {
				t.Errorf("%s as %s = %d %s, want %d", rt.name, w.name, got, body, rt.want[i])
			}
		}
	}

	// The refused mutations changed nothing; the permitted ones reached the
	// engine with the caller as actor.
	calls := h.fake.recorded()
	for _, want := range []string{
		"resolve " + h.own.IncidentID + " by oidc:ada: fixed", "resolve " + h.own.IncidentID + " by oidc:boss: fixed",
		"suppress " + h.own.IncidentID + " by scoped-sup: noisy", "remediate " + h.own.IncidentID + " by scoped-admin",
		"run-check " + incidentCheck,
	} {
		if !slices.Contains(calls, want) {
			t.Errorf("engine calls = %v, want %q", calls, want)
		}
	}
	for _, c := range calls {
		if strings.Contains(c, "oidc:vic") || strings.Contains(c, "worker") || (strings.HasPrefix(c, "remediate") && (strings.Contains(c, "scoped-sup") || strings.Contains(c, "oidc:ada"))) {
			t.Errorf("engine call %q came from a refused principal", c)
		}
	}

	// hub_action_audit: one ok row per permitted action; the human-only and
	// role refusals are recorded as denied.
	for action, ok := range map[string]int{actionIncidentResolve: 5, actionIncidentSuppress: 5, actionIncidentRunCheck: 5, actionIncidentRemediate: 3} {
		n := 0
		for _, row := range h.auditRows(action) {
			if row.Outcome == hubstore.AuditOK && row.HubRepoID == ownRepo && row.Target != "" {
				n++
			}
		}
		if n != ok {
			t.Errorf("%s audit rows ok = %d, want %d", action, n, ok)
		}
	}
	var denied []string
	for _, row := range h.auditRows("api.request") {
		if row.Outcome == hubstore.AuditDenied && strings.Contains(row.Target, "remediate") {
			denied = append(denied, row.ActorName)
		}
	}
	for _, want := range []string{"oidc:vic", "oidc:ada", "scoped-sup", "worker"} {
		if !slices.Contains(denied, want) {
			t.Errorf("denied remediate rows by %v, want one by %s", denied, want)
		}
	}
	for _, row := range h.auditRows(actionIncidentRemediate) {
		if row.ActorName == "" || row.ActorRole == "" {
			t.Errorf("remediate audit row %+v names no actor", row)
		}
	}

	// Manual remediation needs a recent sign-in, like the other dangerous
	// admin actions.
	h.clock.advance(2 * time.Hour)
	if got, body := h.do(http.MethodPost, inc+"/remediate", `{}`, as(adminCookie, hostA)); got != http.StatusForbidden || !strings.Contains(body, codeStepUpRequired) {
		t.Fatalf("remediate by a stale OIDC admin = %d %s, want 403 %s", got, body, codeStepUpRequired)
	}
	resp, body := h.signIn(hostA, boss, "?reauth=1", adminCookie)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("re-authentication = %d %s", resp.StatusCode, body)
	}
	var fresh string
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie {
			fresh = c.Name + "=" + c.Value
		}
	}
	if got, body := h.do(http.MethodPost, inc+"/remediate", `{}`, as(fresh, hostA)); got != http.StatusAccepted {
		t.Fatalf("remediate after signing in again = %d %s, want 202", got, body)
	}
}

func TestIncidentRoutesAreRepositoryScoped(t *testing.T) {
	h := startIncidentHub(t)
	h.fake.runners = []IncidentRunner{
		{ClientID: "r-own", Mode: "watcher-runner", RepoName: ownRepo, Plugins: []string{"http"}, Tags: []string{"in-cluster"}, MaxConcurrent: 4, ConnectedAt: time.Now()},
		{ClientID: "r-foreign", Mode: "watcher-runner", RepoName: actionRepo, Plugins: []string{"http"}},
	}
	foreign := incidentsURL(actionRepo)
	finc := foreign + "/incidents/" + h.foreign.IncidentID
	// A token scoped to ownRepo is refused every route of the foreign
	// repository, whatever its role.
	for name, tok := range map[string]string{"scoped supervisor": h.scopedSup, "scoped admin": h.scopedAdmin} {
		for _, c := range []struct{ method, path, body string }{
			{http.MethodGet, foreign + "/incidents", ""},
			{http.MethodGet, finc, ""},
			{http.MethodGet, foreign + "/watcher/checks", ""},
			{http.MethodPost, finc + "/resolve", `{}`},
			{http.MethodPost, finc + "/suppress", `{}`},
			{http.MethodPost, foreign + "/watcher/run-check", `{"check":"foreign-check"}`},
			{http.MethodPost, finc + "/remediate", `{}`},
		} {
			if got, body := h.do(c.method, c.path, c.body, bearerHdr(tok)); got != http.StatusForbidden {
				t.Errorf("%s %s %s = %d %s, want 403", name, c.method, c.path, got, body)
			}
		}
	}
	if calls := h.fake.recorded(); len(calls) != 0 {
		t.Fatalf("a foreign-repository request reached the engine: %v", calls)
	}

	// GET /watcher/runners is a collection: each caller sees the runners of
	// the repositories its token covers.
	runnersFor := func(hdr map[string]string) []string {
		t.Helper()
		code, body := h.do(http.MethodGet, "/api/v1/watcher/runners", "", hdr)
		if code != http.StatusOK {
			t.Fatalf("GET /watcher/runners = %d %s", code, body)
		}
		var out struct {
			Runners []struct{ ClientID, RepoName string } `json:"runners"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range out.Runners {
			ids = append(ids, r.ClientID)
		}
		return ids
	}
	for name, c := range map[string]struct {
		hdr  map[string]string
		want []string
	}{
		"scoped supervisor": {bearerHdr(h.scopedSup), []string{"r-own"}},
		"scoped admin":      {bearerHdr(h.scopedAdmin), []string{"r-own"}},
		"all-repo admin":    {bearerHdr(h.adminTok), []string{"r-own", "r-foreign"}},
		"oidc viewer":       {as(h.session(hostA, viewer), hostA), []string{"r-own", "r-foreign"}},
	} {
		if got := runnersFor(c.hdr); !slices.Equal(got, c.want) {
			t.Errorf("%s sees runners %v, want %v", name, got, c.want)
		}
	}

	// An incident of another repository answers like an unknown id, as does a
	// check the repository does not own.
	admin := bearerHdr(h.adminTok)
	own := incidentsURL(ownRepo)
	for _, c := range []struct{ method, path, body, code string }{
		{http.MethodGet, own + "/incidents/" + h.foreign.IncidentID, "", "incident-not-found"},
		{http.MethodGet, own + "/incidents/nope", "", "incident-not-found"},
		{http.MethodPost, own + "/incidents/" + h.foreign.IncidentID + "/resolve", `{}`, "incident-not-found"},
		{http.MethodPost, own + "/incidents/" + h.foreign.IncidentID + "/suppress", `{}`, "incident-not-found"},
		{http.MethodPost, own + "/incidents/" + h.foreign.IncidentID + "/remediate", `{}`, "incident-not-found"},
		{http.MethodPost, own + "/watcher/run-check", `{"check":"foreign-check"}`, "check-not-found"},
		{http.MethodPost, own + "/watcher/run-check", `{"check":"missing"}`, "check-not-found"},
	} {
		if got, body := h.do(c.method, c.path, c.body, admin); got != http.StatusNotFound || !strings.Contains(body, c.code) {
			t.Errorf("%s %s = %d %s, want 404 %s", c.method, c.path, got, body, c.code)
		}
	}
	if calls := h.fake.recorded(); len(calls) != 0 {
		t.Fatalf("a cross-repository request reached the engine: %v", calls)
	}
	if got, _ := h.do(http.MethodGet, incidentsURL("no/such")+"/incidents", "", admin); got != http.StatusNotFound {
		t.Errorf("incidents of an unknown repository = %d, want 404", got)
	}
}

func TestIncidentReadsFilterAndProjectTheLedger(t *testing.T) {
	h := startIncidentHub(t)
	ctx := context.Background()
	child, err := h.ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: ownRepo, Fingerprint: "check:db", Source: "patrol", SourceKind: "probe", Service: "db", Severity: "sev3", Title: "db slow"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ns.LinkIncidentParent(ctx, child.Incident.IncidentID, h.own.IncidentID, "lotan-watcher", "under api", time.Now()); err != nil {
		t.Fatal(err)
	}
	done, err := h.ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: ownRepo, Fingerprint: "alert:x", Source: "am", SourceKind: "webhook", Service: "web", Severity: "sev3", Title: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ns.ResolveIncident(ctx, done.Incident.IncidentID, "op", "gone", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := h.ns.UpsertIncidentAction(ctx, hubstore.IncidentAction{
		ActionID: "act-1", IncidentID: h.own.IncidentID, HubRepoID: ownRepo, Playbook: "sync", Plugin: "http", TargetRef: "api", Tier: 1,
		Status: "pending_approval", ApprovalID: "ap-1", Actor: "lotan-watcher", ParamsJSON: `{"download_id":"x"}`, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	for i, status := range []string{"ok", "failing"} {
		if err := h.ns.AppendIncidentCheck(ctx, hubstore.IncidentCheck{
			CheckRunID: "run-" + status, HubRepoID: ownRepo, CheckName: incidentCheck, Plugin: "http", Status: status,
			ConsecutiveFailures: i, DurationMS: 12, Summary: status, CheckedAt: time.Now().Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	admin := bearerHdr(h.adminTok)
	repo := incidentsURL(ownRepo)
	ids := func(query string) []string {
		t.Helper()
		code, body := h.do(http.MethodGet, repo+"/incidents"+query, "", admin)
		if code != http.StatusOK {
			t.Fatalf("GET incidents%s = %d %s", query, code, body)
		}
		var out struct {
			Incidents []struct{ IncidentID, ParentIncidentID, Status string } `json:"incidents"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, in := range out.Incidents {
			got = append(got, in.IncidentID)
		}
		slices.Sort(got)
		return got
	}
	sorted := func(v ...string) []string { slices.Sort(v); return v }
	all := sorted(h.own.IncidentID, child.Incident.IncidentID, done.Incident.IncidentID)
	for query, want := range map[string][]string{
		"":                            all,
		"?active=1":                   sorted(h.own.IncidentID, child.Incident.IncidentID),
		"?status=resolved":            {done.Incident.IncidentID},
		"?roots=true&active=1":        {h.own.IncidentID},
		"?parent=" + h.own.IncidentID: {child.Incident.IncidentID},
		"?service=db":                 {child.Incident.IncidentID},
		"?sourceKind=webhook":         {done.Incident.IncidentID},
	} {
		if got := ids(query); !slices.Equal(got, want) {
			t.Errorf("incidents%s = %v, want %v", query, got, want)
		}
	}
	if got := ids("?limit=2"); len(got) != 2 {
		t.Errorf("limit=2 returned %v", got)
	}
	for _, bad := range []string{"?status=bogus", "?limit=0", "?limit=9999", "?active=maybe"} {
		if code, _ := h.do(http.MethodGet, repo+"/incidents"+bad, "", admin); code != http.StatusBadRequest {
			t.Errorf("incidents%s = %d, want 400", bad, code)
		}
	}

	code, body := h.do(http.MethodGet, repo+"/incidents/"+h.own.IncidentID, "", admin)
	if code != http.StatusOK {
		t.Fatalf("detail = %d %s", code, body)
	}
	var detail struct {
		Incident struct {
			IncidentID string
			Evidence   struct {
				RecentChanges []struct{ Kind string } `json:"recent_changes"`
			}
		}
		Events  []struct{ Kind string }
		Actions []struct {
			ActionID, Status, ApprovalID string
			Params                       map[string]any
		}
		Children []struct{ IncidentID, ParentIncidentID string }
	}
	if err := json.Unmarshal([]byte(body), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Incident.IncidentID != h.own.IncidentID || len(detail.Incident.Evidence.RecentChanges) != 1 {
		t.Errorf("detail incident = %+v, want its evidence", detail.Incident)
	}
	kinds := make([]string, 0, len(detail.Events))
	for _, e := range detail.Events {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Contains(kinds, "detected") {
		t.Errorf("detail events = %v, want the timeline", kinds)
	}
	if len(detail.Actions) != 1 || detail.Actions[0].ApprovalID != "ap-1" || detail.Actions[0].Params["download_id"] != "x" {
		t.Errorf("detail actions = %+v", detail.Actions)
	}
	if len(detail.Children) != 1 || detail.Children[0].IncidentID != child.Incident.IncidentID || detail.Children[0].ParentIncidentID != h.own.IncidentID {
		t.Errorf("detail children = %+v, want the blast-radius child", detail.Children)
	}

	checks := func(query string) []string {
		t.Helper()
		code, body := h.do(http.MethodGet, repo+"/watcher/checks"+query, "", admin)
		if code != http.StatusOK {
			t.Fatalf("GET checks%s = %d %s", query, code, body)
		}
		var out struct {
			Checks []struct{ CheckRunID string } `json:"checks"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range out.Checks {
			got = append(got, c.CheckRunID)
		}
		return got
	}
	if got := checks(""); !slices.Equal(got, []string{"run-failing"}) {
		t.Errorf("latest checks = %v, want the newest run of each check", got)
	}
	if got := checks("?check=" + incidentCheck); !slices.Equal(got, []string{"run-failing", "run-ok"}) {
		t.Errorf("check history = %v, want newest first", got)
	}
	if code, _ := h.do(http.MethodGet, repo+"/watcher/checks?check=x&limit=0", "", admin); code != http.StatusBadRequest {
		t.Errorf("checks with limit=0 = %d, want 400", code)
	}
}

func TestIncidentActionsMapEngineRefusalsToStatuses(t *testing.T) {
	h := startIncidentHub(t)
	admin := bearerHdr(h.adminTok)
	repo := incidentsURL(ownRepo)
	inc := repo + "/incidents/" + h.own.IncidentID

	h.fake.runCheckErr = ErrIncidentCheckInFlight
	if code, body := h.do(http.MethodPost, repo+"/watcher/run-check", `{"check":"`+incidentCheck+`"}`, admin); code != http.StatusConflict || !strings.Contains(body, "check-in-flight") {
		t.Errorf("run-check in flight = %d %s, want 409 check-in-flight", code, body)
	}
	h.fake.runCheckErr = ErrIncidentNoRunner
	if code, body := h.do(http.MethodPost, repo+"/watcher/run-check", `{"check":"`+incidentCheck+`"}`, admin); code != http.StatusServiceUnavailable || !strings.Contains(body, "no-runner") {
		t.Errorf("run-check without a runner = %d %s, want 503 no-runner", code, body)
	}
	for _, bad := range []string{``, `{}`, `{"check":""}`, `{"check":"a","extra":1}`} {
		if code, _ := h.do(http.MethodPost, repo+"/watcher/run-check", bad, admin); code != http.StatusBadRequest {
			t.Errorf("run-check body %q = %d, want 400", bad, code)
		}
	}

	for _, c := range []struct {
		err  error
		code int
		text string
	}{
		{ErrIncidentParams, http.StatusBadRequest, "invalid-params"},
		{ErrIncidentNotRemediable, http.StatusConflict, "not-remediable"},
		{ErrIncidentRemediationHeld, http.StatusConflict, "remediation-held"},
		{ErrIncidentNoRunner, http.StatusServiceUnavailable, "no-runner"},
		{hubstore.ErrNotFound, http.StatusNotFound, "incident-not-found"},
		{context.DeadlineExceeded, http.StatusBadGateway, "incident-error"},
	} {
		h.fake.remediateErr = c.err
		if code, body := h.do(http.MethodPost, inc+"/remediate", `{"params":{"download_id":"0123456789abcdef","token":"s3cr3t-value"}}`, admin); code != c.code || !strings.Contains(body, c.text) {
			t.Errorf("remediate refused with %v = %d %s, want %d %s", c.err, code, body, c.code, c.text)
		}
	}
	// A refused remediation is audited failed, and only parameter names are
	// recorded.
	failed := 0
	for _, row := range h.auditRows(actionIncidentRemediate) {
		if row.Outcome == hubstore.AuditFailed {
			failed++
		}
		if strings.Contains(row.DetailJSON, "s3cr3t-value") || strings.Contains(row.DetailJSON, "0123456789abcdef") || !strings.Contains(row.DetailJSON, "download_id") {
			t.Errorf("remediate audit detail %s, want parameter names only", row.DetailJSON)
		}
	}
	if failed != 6 {
		t.Errorf("failed remediate audit rows = %d, want 6", failed)
	}
	if code, _ := h.do(http.MethodPost, inc+"/resolve", `{"note":"`+strings.Repeat("x", maxActionReasonBytes+1)+`"}`, admin); code != http.StatusBadRequest {
		t.Errorf("resolve with an oversized note = %d, want 400", code)
	}

	// Without an incident engine the actions are unavailable, reads still work
	// and no runners are listed.
	bare := startOIDCHub(t, "", Options{Store: h.ns})
	if code, body := bare.call(http.MethodPost, hostA, inc+"/resolve", `{}`, bearerHdr(h.adminTok)); code.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("resolve without an engine = %d %s, want 503", code.StatusCode, body)
	}
	if code, body := bare.call(http.MethodGet, hostA, repo+"/incidents", "", bearerHdr(h.adminTok)); code.StatusCode != http.StatusOK {
		t.Errorf("list without an engine = %d %s, want 200", code.StatusCode, body)
	}
	if code, body := bare.call(http.MethodGet, hostA, "/api/v1/watcher/runners", "", bearerHdr(h.adminTok)); code.StatusCode != http.StatusOK || !strings.Contains(body, `"runners":[]`) {
		t.Errorf("runners without an engine = %d %s, want an empty list", code.StatusCode, body)
	}
}

func TestIncidentRemediateApprovalsNeedAdminStepUpAndReachTheEngineHook(t *testing.T) {
	var decided []hubstore.Approval
	ns := NewNotifyStore(openTestStore(t))
	h := startOIDCHub(t, "", Options{Store: ns, ApprovalDecided: func(_ context.Context, a hubstore.Approval) { decided = append(decided, a) }})
	ctx := context.Background()
	if err := ns.UpsertRepo(ctx, hubstore.Repo{HubRepoID: ownRepo, RepoName: ownRepo}); err != nil {
		t.Fatal(err)
	}
	card := func(target string) string {
		a, err := ns.PutApproval(ctx, hubstore.Approval{
			HubRepoID: ownRepo, Kind: approvalKindIncidentRemediate, TargetRef: target, Summary: "Restart api",
			DetailsJSON: `{"playbook":"sync"}`, CreatedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return "/api/v1/approvals/" + a.ApprovalID + "/decide"
	}
	status := func(decide string) string {
		a, err := ns.GetApproval(ctx, strings.TrimSuffix(strings.TrimPrefix(decide, "/api/v1/approvals/"), "/decide"))
		if err != nil {
			t.Fatal(err)
		}
		return a.Status
	}
	vic, op, admin := h.session(hostA, viewer), h.session(hostA, ada), h.session(hostA, boss)
	sup, worker := mint(t, ns, "scoped-sup", RoleSupervisor, ownRepo), mint(t, ns, "worker", RoleWorker, ownRepo)
	approve, reject := `{"decision":"approve"}`, `{"decision":"reject","note":"no"}`

	first := card("inc-1:sync:1")
	for name, hdr := range map[string]map[string]string{
		"viewer": as(vic, hostA), "operator": as(op, hostA), "supervisor": bearerHdr(sup), "worker": bearerHdr(worker),
	} {
		if r, b := h.call(http.MethodPost, hostA, first, approve, hdr); r.StatusCode != http.StatusForbidden {
			t.Errorf("%s approving an incident-remediate card = %d %s, want 403", name, r.StatusCode, b)
		}
	}
	for name, hdr := range map[string]map[string]string{"supervisor": bearerHdr(sup), "worker": bearerHdr(worker), "viewer": as(vic, hostA)} {
		if r, b := h.call(http.MethodPost, hostA, first, reject, hdr); r.StatusCode != http.StatusForbidden {
			t.Errorf("%s rejecting an incident-remediate card = %d %s, want 403", name, r.StatusCode, b)
		}
	}
	if status(first) != hubstore.ApprovalPending || len(decided) != 0 {
		t.Fatalf("card %s with %d decisions queued after the refusals, want pending and none", status(first), len(decided))
	}

	// An OIDC admin needs a recent sign-in to approve.
	h.clock.advance(time.Hour)
	if r, b := h.call(http.MethodPost, hostA, first, approve, as(admin, hostA)); r.StatusCode != http.StatusForbidden || !strings.Contains(b, codeStepUpRequired) {
		t.Fatalf("stale admin approval = %d %s, want 403 %s", r.StatusCode, b, codeStepUpRequired)
	}
	if status(first) != hubstore.ApprovalPending || len(decided) != 0 {
		t.Fatal("a stale-session approval decided the card")
	}

	// An operator may reject: the engine hook gets the rejected card.
	if r, b := h.call(http.MethodPost, hostA, first, reject, as(h.session(hostA, ada), hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("operator rejection = %d %s, want 200", r.StatusCode, b)
	}
	if len(decided) != 1 || decided[0].Kind != approvalKindIncidentRemediate || decided[0].Status != hubstore.ApprovalRejected || decided[0].DecidedBy != "oidc:ada" {
		t.Fatalf("decisions queued = %+v, want the rejected card decided by oidc:ada", decided)
	}

	// A signed-in-again admin approves; the hook gets the approved card.
	second := card("inc-1:sync:2")
	if r, b := h.call(http.MethodPost, hostA, second, approve, as(h.session(hostA, boss), hostA)); r.StatusCode != http.StatusOK {
		t.Fatalf("fresh admin approval = %d %s, want 200", r.StatusCode, b)
	}
	if len(decided) != 2 || decided[1].Status != hubstore.ApprovalApproved || decided[1].DecidedBy != "oidc:boss" {
		t.Fatalf("decisions queued = %+v, want the approved card decided by oidc:boss", decided)
	}
	// The first decision wins.
	if r, b := h.call(http.MethodPost, hostA, second, approve, bearerHdr(testToken)); r.StatusCode != http.StatusConflict {
		t.Fatalf("second approval = %d %s, want 409", r.StatusCode, b)
	}
	if len(decided) != 2 {
		t.Fatalf("a repeated decision was queued again: %+v", decided)
	}
	rows, _ := ns.ListAudit(ctx, hubstore.AuditFilter{Action: actionApprovalDecide})
	ok := 0
	for _, row := range rows {
		if row.Outcome == hubstore.AuditOK {
			ok++
		}
	}
	if ok != 2 {
		t.Fatalf("approval.decide ok audit rows = %d, want 2", ok)
	}
}

func TestIncidentWritesAreStreamedAsSSEToTheCoveredRepositories(t *testing.T) {
	ctx := context.Background()
	ns := NewNotifyStore(openTestStore(t))
	fake := newFakeIncidentBackend(ns)
	_, base := startServer(t, Options{AuthToken: testToken, Store: ns, Incidents: fake})
	for _, repo := range []string{ownRepo, actionRepo} {
		if err := ns.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repo, RepoName: repo}); err != nil {
			t.Fatal(err)
		}
	}
	scoped := mint(t, ns, "scoped-admin", RoleAdmin, ownRepo)
	all, _ := openEvents(t, base, "/api/v1/events", testToken)
	own, _ := openEvents(t, base, "/api/v1/events", scoped)

	// Every incident ledger write publishes one `incidents` event for its repo.
	for repo, want := range map[string]string{actionRepo: actionRepo, ownRepo: ownRepo} {
		up, err := ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: repo, Fingerprint: "fp", Source: "patrol", SourceKind: "probe", Severity: "sev2", Title: "t"})
		if err != nil {
			t.Fatal(err)
		}
		inc := up.Incident
		awaitEvent(t, all, "incidents", want)
		if repo == ownRepo {
			awaitEvent(t, own, "incidents", want)
		}
		writes := map[string]func() error{
			"update": func() error { inc.Diagnosis = "d"; return ns.UpdateIncident(ctx, inc) },
			"event": func() error {
				return ns.AppendIncidentEvent(ctx, hubstore.IncidentEvent{IncidentID: inc.IncidentID, Kind: "comment", Summary: "x", OccurredAt: time.Now()})
			},
			"check": func() error {
				return ns.AppendIncidentCheck(ctx, hubstore.IncidentCheck{CheckRunID: "c-" + repo, HubRepoID: repo, CheckName: "c", Plugin: "http", Status: "ok", CheckedAt: time.Now()})
			},
			"action": func() error {
				return ns.UpsertIncidentAction(ctx, hubstore.IncidentAction{ActionID: "a-" + repo, IncidentID: inc.IncidentID, HubRepoID: repo, Playbook: "p", Plugin: "http", TargetRef: "t", Tier: 1, Status: "pending_approval", StartedAt: time.Now()})
			},
			"circuit": func() error {
				return ns.TripIncidentCircuit(ctx, inc.IncidentID, time.Now().Add(time.Hour), "w", "trip", time.Now())
			},
			"resolve": func() error { _, err := ns.ResolveIncident(ctx, inc.IncidentID, "op", "ok", time.Now()); return err },
		}
		for _, name := range []string{"update", "event", "check", "action", "circuit", "resolve"} {
			if err := writes[name](); err != nil {
				t.Fatalf("%s write: %v", name, err)
			}
			awaitEvent(t, all, "incidents", want)
			if repo == ownRepo {
				awaitEvent(t, own, "incidents", want)
			}
		}
	}
	// An operator action over HTTP resolves through the engine and publishes.
	up, err := ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: ownRepo, Fingerprint: "fp-http", Source: "patrol", SourceKind: "probe", Severity: "sev3", Title: "t2"})
	if err != nil {
		t.Fatal(err)
	}
	awaitEvent(t, own, "incidents", ownRepo)
	code, body := apiJSON(t, http.MethodPost, base+incidentsURL(ownRepo)+"/incidents/"+up.Incident.IncidentID+"/resolve", testToken, `{"note":"done"}`)
	if code != http.StatusOK || body["status"] != "resolved" {
		t.Fatalf("resolve = %d %v, want 200 resolved", code, body)
	}
	awaitEvent(t, own, "incidents", ownRepo)
}

func TestScopedStreamNeverSeesAnotherRepositorysIncidentEvents(t *testing.T) {
	ctx := context.Background()
	ns := NewNotifyStore(openTestStore(t))
	_, base := startServer(t, Options{AuthToken: testToken, Store: ns})
	for _, repo := range []string{ownRepo, actionRepo} {
		if err := ns.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repo, RepoName: repo}); err != nil {
			t.Fatal(err)
		}
	}
	own, _ := openEvents(t, base, "/api/v1/events", mint(t, ns, "scoped", RoleAdmin, ownRepo))
	for _, repo := range []string{actionRepo, ownRepo} {
		if _, err := ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: repo, Fingerprint: "fp", Source: "patrol", SourceKind: "probe", Severity: "sev2", Title: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	for {
		ev, data := own.next(t)
		if ev != "incidents" {
			continue
		}
		if got := field(t, data, "hubRepoId"); got != ownRepo {
			t.Fatalf("scoped stream got an incidents event for %v, want only %s", got, ownRepo)
		}
		return
	}
}

func TestIncidentLedgerIsPrunedAtStartAndOnEveryTick(t *testing.T) {
	ctx := context.Background()
	ns := NewNotifyStore(openTestStore(t))
	clock := &testClock{now: time.Now().UTC()}
	ticks := make(chan time.Time)
	resolved := func(fp string, seen time.Time) string {
		t.Helper()
		up, err := ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: seen, HubRepoID: ownRepo, Fingerprint: fp, Source: "patrol", SourceKind: "probe", Severity: "sev3", Title: fp})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ns.ResolveIncident(ctx, up.Incident.IncidentID, "op", "done", clock.Now()); err != nil {
			t.Fatal(err)
		}
		return up.Incident.IncidentID
	}
	// Already expired before the server starts: only the startup pass can remove it.
	atStart := resolved("old-start", clock.Now().Add(-2*time.Hour))
	startServer(t, Options{
		AuthToken: testToken, Store: ns, Now: clock.Now, IncidentPruneTicks: ticks,
		IncidentRetention: hubstore.IncidentRetention{Incidents: time.Hour},
	})
	gone := func(id string) bool {
		_, err := ns.GetIncident(ctx, id)
		return err != nil
	}
	// A send completes only once the prune loop finished a pass and waits
	// for the next tick.
	ticks <- time.Time{}
	if !gone(atStart) {
		t.Fatal("a resolved incident past its retention survived the startup prune")
	}
	first := resolved("old-1", clock.Now())
	live, err := ns.UpsertIncident(ctx, hubstore.Incident{LastSeenAt: time.Now().UTC(), HubRepoID: ownRepo, Fingerprint: "live", Source: "patrol", SourceKind: "probe", Severity: "sev3", Title: "live"})
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(2 * time.Hour)
	ticks <- time.Time{} // runs the pass at +2h
	ticks <- time.Time{} // returns once that pass is done
	if !gone(first) {
		t.Fatal("a resolved incident past its retention survived the daily prune")
	}
	if gone(live.Incident.IncidentID) {
		t.Fatal("the daily prune removed an open incident")
	}
}
