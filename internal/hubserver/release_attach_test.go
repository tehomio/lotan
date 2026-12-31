package hubserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
// @spec-drift-reviewed: lotan-cxpa7.19
func TestTheAttachRouteIsScopedOwnedStrictAndAuditsEveryOutcome(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRepo(t, st)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "org/other", RepoName: "org/other"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []hubstore.ReleasePlan{
		{PlanID: "plan-1", HubRepoID: actionRepo},
		{PlanID: "plan-other", HubRepoID: "org/other"},
	} {
		p.Archetype, p.TrainKind, p.State = hubstore.ReleaseArchetypeVersionedArtifact, hubstore.ReleaseTrainKindBatchable, hubstore.ReleasePlanActive
		p.CreatedAt, p.UpdatedAt = time.Now(), time.Now()
		if _, err := st.PutReleasePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	runs := &fakeReleaseRuns{}
	_, base := startServer(t, Options{
		AuthToken: testToken, Store: st, ReleaseRuns: runs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	sup := mint(t, st, "sup", RoleSupervisor, actionRepo)
	supOther := mint(t, st, "sup-other", RoleSupervisor, "org/other")
	worker := mint(t, st, "w", RoleWorker, actionRepo)
	plans := base + actionRepoURL + "/release-plans/"
	attachURL := plans + "plan-1/control"
	doc := `{"control":` + testPlannedControl + `}`

	if code, _ := apiJSON(t, http.MethodPost, attachURL, worker, doc); code != http.StatusForbidden {
		t.Fatalf("worker attach = %d, want 403", code)
	}
	if code, _ := apiJSON(t, http.MethodPost, attachURL, supOther, doc); code != http.StatusForbidden {
		t.Fatalf("supervisor of another repository = %d, want 403", code)
	}
	for _, bad := range []string{"", `{}`, `{"control":null}`, `{"control":{},"plan":"x"}`, doc + `{}`} {
		if code, body := apiJSON(t, http.MethodPost, attachURL, sup, bad); code != http.StatusBadRequest {
			t.Fatalf("attach body %q = %d %v, want 400", bad, code, body)
		}
	}
	codeForeign, foreign := apiJSON(t, http.MethodPost, plans+"plan-other/control", sup, doc)
	codeUnknown, unknown := apiJSON(t, http.MethodPost, plans+"plan-nope/control", sup, doc)
	if codeForeign != http.StatusNotFound || codeUnknown != http.StatusNotFound || foreign["error"] != unknown["error"] {
		t.Fatalf("foreign plan = %d %v, unknown = %d %v; want the same 404", codeForeign, foreign, codeUnknown, unknown)
	}

	code, body := apiJSON(t, http.MethodPost, attachURL, sup, doc)
	view, _ := body["run"].(map[string]any)
	if code != http.StatusOK || body["created"] != true || view["runId"] != "run-of-plan-1" {
		t.Fatalf("supervisor attach = %d %v, want 200 with the created run", code, body)
	}
	if got := runs.recorded(); !slices.Equal(got, []string{"attach plan-1 by sup"}) {
		t.Fatalf("controller calls = %v, want the one accepted attach", got)
	}

	// A store failure is a 500 without its text.
	runs.mu.Lock()
	runs.err = errors.New("pq: relation hub_release_runs: disk I/O secret-detail")
	runs.mu.Unlock()
	if code, body := apiJSON(t, http.MethodPost, attachURL, sup, doc); code != http.StatusInternalServerError || strings.Contains(jsonOf(t, body), "secret-detail") {
		t.Fatalf("failing attach = %d %v, want 500 without the store's text", code, body)
	}
	runs.mu.Lock()
	runs.err = nil
	runs.mu.Unlock()

	// While an admin owns the release, the supervisor is refused.
	if code, body := apiJSON(t, http.MethodPut, base+actionRepoURL+"/release-owner", testToken, `{"note":"mine"}`); code != http.StatusOK {
		t.Fatalf("take release = %d %v", code, body)
	}
	if code, body := apiJSON(t, http.MethodPost, attachURL, sup, doc); code != http.StatusConflict || body["error"] != codeReleaseOwnedByOther {
		t.Fatalf("supervisor attach while owned = %d %v, want 409 %s", code, body, codeReleaseOwnedByOther)
	}

	rows := auditRows(t, base, testToken, "action="+actionReleaseRunAttach)
	count := map[string]int{}
	for _, r := range rows {
		count[r["outcome"].(string)]++
		if strings.Contains(jsonOf(t, r), "secret-detail") {
			t.Fatalf("audit row %v carries the store's text", r)
		}
	}
	// 5 bad bodies, 2 missing plans and the owner refusal are denied; the
	// store failure failed; one attach applied.
	if count[AuditDenied] != 8 || count[AuditFailed] != 1 || count[AuditOK] != 1 {
		t.Fatalf("attach audit outcomes = %v from %v, want 8 denied, 1 failed, 1 ok", count, rows)
	}
	scopeRows, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: actionRepo})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(scopeRows, func(e hubstore.AuditEntry) bool {
		return e.ActorName == "sup-other" && e.Outcome == AuditDenied
	}) {
		t.Fatalf("audit = %+v, want the other repository's supervisor denied", scopeRows)
	}
}
